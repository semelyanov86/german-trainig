package stt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"mime/multipart"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"german-trainer/internal/httpx"
	"german-trainer/internal/slots"
)

// The custom engine is our own recognition service: two equal servers, each
// able to take any request. They are updated one at a time, and the one being
// updated answers 503, so a client has to know both. The rules of the service
// that shape this file:
//
//   - 500, 503, a broken connection and a timeout go to the other server at
//     once; a pause comes only after both failed, it grows, and there are at
//     most three rounds. Any 4xx is final: the same request gets the same
//     answer from either server.
//   - An empty transcript is an answer ("no speech"), never a failure.
//   - A transcript is capped in length. Recordings go out in parts of up to 30
//     seconds, and a part that still comes back truncated is halved.
//   - The servers also carry live phone calls of others, so the requests
//     running at once are limited across all calls of this machine.
//
// Neither a transcript nor an error body is ever part of a log line or an
// error: both can hold what a person said.
const (
	customTranscribePath = "/api/v1/transcribe"
	customConnectTimeout = 5 * time.Second
	customRounds         = 3
	// defaultCustomParallel is the number of requests agreed with the service.
	defaultCustomParallel = 4
	// customVocabulary has the service apply its own dictionary ahead of a
	// prompt. The field is always sent: without it, every new prompt makes a
	// server compute the whole dictionary again.
	customVocabulary = "first"
	// minTruncatedSeconds ends the halving of a truncated part. No two seconds
	// of speech reach the cap; a server that says so is not to be believed.
	minTruncatedSeconds = 2
)

// customTimings are the engine's timers; tests shorten their own copy.
type customTimings struct {
	request time.Duration // one request; an ordinary answer takes 0.1-0.8s
	pause   time.Duration // after the first round, doubled after the next
	avoid   time.Duration // how long a failed server is asked second
}

// customTranscriber is the custom engine of one call.
type customTranscriber struct {
	urls     []string
	token    string
	language string
	budget   time.Duration // the whole recording, every round included
	rounds   int
	timing   customTimings
	client   *http.Client
	slots    *slots.Pool
	logger   *log.Logger

	mu     sync.Mutex
	turn   int         // the server that takes the next request first
	failed []time.Time // when each server last failed
}

// customSpec describes the custom engine. Addresses, key, language, limits and
// timeout all come from the config.
func customSpec(cfg Config) sttSpec {
	spec := sttSpec{
		name:     "Custom",
		apiKey:   strings.TrimSpace(cfg.CustomSTTToken),
		language: strings.TrimSpace(cfg.CustomSTTLanguage),
		timeout:  cfg.CustomSTTTimeout,
		custom:   true,
	}
	// "auto" means "let the server decide", which is expressed by leaving the
	// field out: language=auto is answered with 400.
	if strings.EqualFold(spec.language, "auto") {
		spec.language = ""
	}
	return spec
}

func newSlots(cfg Config, logger *log.Logger) *slots.Pool {
	n := cfg.CustomSTTParallel
	if n <= 0 {
		n = defaultCustomParallel
	}
	return slots.New(cfg.LockDir, "stt", n, logger)
}

// newCustomTranscriber builds the engine. A missing address or key is a
// configuration error that names its setting; the fallback engine, if there is
// one, then carries the call.
func newCustomTranscriber(spec sttSpec, cfg Config, logger *log.Logger) Transcriber {
	var urls []string
	for _, u := range cfg.CustomSTTURLs {
		if u = strings.TrimRight(strings.TrimSpace(u), "/"); u != "" {
			urls = append(urls, u)
		}
	}
	missing := ""
	switch {
	case len(urls) == 0:
		missing = "CUSTOM_STT_URLS"
	case spec.apiKey == "":
		missing = "CUSTOM_STT_TOKEN"
	}
	if missing != "" {
		logger.Printf("ERROR STT engine %s cannot work: %s is not set", spec.name, missing)
		return misconfigured{reason: missing + " is not set"}
	}
	if spec.timeout <= 0 {
		spec.timeout = defaultTimeout
	}
	rounds := customRounds
	if spec.asFallback {
		// The turn is already late: each server is asked once.
		rounds = 1
	}
	return &customTranscriber{
		urls: urls, token: spec.apiKey, language: spec.language, budget: spec.timeout, rounds: rounds,
		timing: customTimings{request: 15 * time.Second, pause: 500 * time.Millisecond, avoid: 30 * time.Second},
		client: httpx.NewIPv4Client(customConnectTimeout),
		slots:  newSlots(cfg, logger),
		logger: logger,
		// Every call is a new process: without a varying start the first
		// server would get the first turn of each of them.
		turn:   int(time.Now().UnixNano() / 1000 % int64(len(urls))),
		failed: make([]time.Time, len(urls)),
	}
}

func (c *customTranscriber) Transcribe(ctx context.Context, wavPath string) (string, error) {
	start := time.Now()
	pcm, rate, err := readRecording(wavPath)
	if err != nil {
		return "", err
	}
	// One deadline for everything, because the caller listens to hold music
	// throughout and the fallback engine still needs its turn.
	ctx, cancel := context.WithTimeout(ctx, c.budget)
	defer cancel()

	parts := splitAtPauses(pcm, rate)
	texts := make([]string, len(parts))
	var wg sync.WaitGroup
	var once sync.Once
	var failure error
	for i := range parts {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			text, err := c.part(ctx, parts[i], rate)
			if err != nil {
				// The first error is the cause; it cancels the other parts,
				// whose errors are only its echo. A transcript with a hole
				// would read as the whole utterance, so there is none.
				once.Do(func() { failure = err; cancel() })
				return
			}
			texts[i] = text
		}(i)
	}
	wg.Wait()
	if failure != nil {
		return "", failure
	}
	text := normalize(strings.Join(texts, " "))
	took := time.Since(start).Round(time.Millisecond)
	if text == "" {
		c.logger.Printf("Custom STT: no speech, %v", took)
		return "", nil
	}
	c.logger.Printf("Custom STT took %v for %.1fs of audio (parts: %d)", took, float64(len(pcm))/float64(rate), len(parts))
	return text, nil
}

// part transcribes one part, halving it as long as its transcript is cut off.
func (c *customTranscriber) part(ctx context.Context, pcm []int16, rate int) (string, error) {
	samples, err := toUploadRate(pcm, rate)
	if err != nil {
		return "", err
	}
	text, truncated, err := c.send(ctx, encodeWAV(samples, uploadRate))
	if err != nil || !truncated {
		return text, err
	}
	if len(pcm) < 2*minTruncatedSeconds*rate {
		return "", errors.New("custom stt: the transcript of a short part is cut off")
	}
	cut := quietestPause(pcm, rate, len(pcm)/4, len(pcm)*3/4)
	c.logger.Printf("Custom STT cut a transcript off, sending %.1fs of audio in two halves", float64(len(pcm))/float64(rate))
	head, err := c.part(ctx, pcm[:cut], rate)
	if err != nil {
		return "", err
	}
	tail, err := c.part(ctx, pcm[cut:], rate)
	if err != nil {
		return "", err
	}
	return head + " " + tail, nil
}

// send gets one part transcribed by whichever server answers.
func (c *customTranscriber) send(ctx context.Context, wav []byte) (string, bool, error) {
	body, contentType, err := c.form(wav)
	if err != nil {
		return "", false, err
	}
	pause := c.timing.pause
	for round := 1; ; round++ {
		var last error
		for _, server := range c.order() {
			text, truncated, err := c.attempt(ctx, server, body, contentType)
			if err == nil {
				return text, truncated, nil
			}
			if ctx.Err() != nil || !worthAnotherServer(err) {
				return "", false, err
			}
			c.markFailed(server)
			c.logger.Printf("WARN Custom STT server %d failed (%v), round %d of %d", server+1, err, round, c.rounds)
			last = err
		}
		if round >= c.rounds {
			return "", false, last
		}
		timer := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", false, last
		case <-timer.C:
		}
		pause *= 2
	}
}

// order lists the servers for one round: they take turns going first, but one
// that failed a moment ago goes last, so that an update of it (or a host that
// swallows connections) does not delay every second turn of the call.
func (c *customTranscriber) order() []int {
	c.mu.Lock()
	defer c.mu.Unlock()
	order := make([]int, len(c.urls))
	for i := range order {
		order[i] = (c.turn + i) % len(c.urls)
	}
	c.turn++
	avoided := func(server int) bool {
		return !c.failed[server].IsZero() && time.Since(c.failed[server]) < c.timing.avoid
	}
	sort.SliceStable(order, func(i, j int) bool { return !avoided(order[i]) && avoided(order[j]) })
	return order
}

func (c *customTranscriber) markFailed(server int) {
	c.mu.Lock()
	c.failed[server] = time.Now()
	c.mu.Unlock()
}

func (c *customTranscriber) form(wav []byte) (body []byte, contentType string, err error) {
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	file, err := writer.CreateFormFile("file", "recording.wav")
	if err == nil {
		_, err = file.Write(wav)
	}
	for _, field := range [][2]string{{"language", c.language}, {"vocabulary", customVocabulary}} {
		if err == nil && field[1] != "" {
			err = writer.WriteField(field[0], field[1])
		}
	}
	if err == nil {
		err = writer.Close()
	}
	if err != nil {
		return nil, "", fmt.Errorf("build form: %w", err)
	}
	return buf.Bytes(), writer.FormDataContentType(), nil
}

// attempt performs one request on one server.
func (c *customTranscriber) attempt(ctx context.Context, server int, body []byte, contentType string) (text string, truncated bool, err error) {
	release, err := c.slots.Acquire(ctx)
	if err != nil {
		return "", false, fmt.Errorf("custom stt: waiting for a free request slot: %w", err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, c.timing.request)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.urls[server]+customTranscribePath, bytes.NewReader(body))
	if err != nil {
		// The parse error would quote the address.
		return "", false, errors.New("custom stt: CUSTOM_STT_URLS holds an invalid address")
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.client.Do(req)
	if err != nil {
		cause := httpx.StripURL(err)
		if httpx.NotConnected(cause) {
			cause = fmt.Errorf("%w (%s)", cause, httpx.AllowListHint)
		}
		return "", false, &transportError{engine: "custom", err: cause}
	}
	defer httpx.Close(resp.Body)
	if resp.StatusCode != http.StatusOK {
		// The status decides; the body is drained only to keep the connection.
		httpx.Drain(resp.Body, maxErrorBody)
		failure := &sttError{engine: "custom", status: resp.StatusCode}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			failure.message = "access refused, check CUSTOM_STT_TOKEN"
		}
		return "", false, failure
	}
	raw, err := httpx.ReadLimited(resp.Body, maxReplyBytes)
	if err != nil {
		return "", false, &transportError{engine: "custom", err: err}
	}
	// A pointer: an empty text is the answer "no speech", a missing one is not
	// an answer at all.
	var reply struct {
		Text      *string `json:"text"`
		Truncated bool    `json:"truncated"`
	}
	if json.Unmarshal(raw, &reply) != nil {
		return "", false, fmt.Errorf("custom stt: cannot parse reply of %d bytes", len(raw))
	}
	if reply.Text == nil {
		return "", false, fmt.Errorf("custom stt: HTTP 200 without a \"text\" field (%d bytes)", len(raw))
	}
	return *reply.Text, reply.Truncated, nil
}

// worthAnotherServer reports a failure of the server rather than of the
// request. A refused redirect or an endless reply is neither: asking elsewhere
// would send the recording once more for the same result.
func worthAnotherServer(err error) bool {
	if errors.Is(err, httpx.ErrRedirect) || errors.Is(err, httpx.ErrTooLarge) {
		return false
	}
	var transport *transportError
	if errors.As(err, &transport) {
		return true
	}
	var status *sttError
	return errors.As(err, &status) && status.status >= 500
}
