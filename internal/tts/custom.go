package tts

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"german-trainer/internal/httpx"
)

// The custom engine is our own Higgs TTS server (contract:
// docs/integrations/tts-higgs.md in its repository). Three rules shape it:
//
//   - A call holds a place on the server from its first reply to its hangup
//     (PUT/DELETE /api/v1/sessions/{id}). A call that gets no place speaks
//     entirely through the fallback; a call that has one is never refused
//     for load.
//   - Audio streams as NDJSON: a start line, base64 PCM lines, an end line.
//     A reply counts as delivered only if the end line says complete with
//     reason "eos" and its sample count matches what arrived; anything else
//     broke off and is requested again, once.
//   - HTTP 200 arrives together with the first audio, so every failure before
//     the caller hears anything is a plain HTTP error the fallback can absorb.
//
// The server's own Go decoder lives in an internal package of its repository
// and cannot be imported from this module, so the same rules are implemented
// here.
const (
	// Asterisk starts playing once this much audio is buffered. The server
	// generates about twice as fast as real time, so while one piece plays
	// the next one grows to roughly twice its length.
	customPrebuffer = phoneRate // 1s
	// A later piece waits for at least this much audio unless the reply is
	// over: a server stall is better heard as one pause than as many seams.
	customMinPiece       = phoneRate / 2
	customSessionTimeout = 3 * time.Second
	// The server forgets a place after 5 minutes without a request; one caller
	// utterance on the psychologist line can take seven.
	customKeepaliveEvery = time.Minute
	customKeepaliveIdle  = 2 * time.Minute
	customMaxLine        = 4 << 20
	// customMaxQueued bounds the 8 kHz audio waiting to be played, 1.9 MB.
	// The server runs at about twice real time, so a reply queues about as
	// much audio as it has played: only a reply over four minutes reaches the
	// limit, and then the reader waits for the caller instead of buffering.
	customMaxQueued = 120 * phoneRate
	// customMaxReplySeconds bounds the audio of one reply. The longest
	// psychologist reply is well under a minute.
	customMaxReplySeconds = 600
)

// customTimings are the stream's timers. Each client keeps its own copy, so a
// test can shorten them without touching a stream another test left running.
type customTimings struct {
	// The server sends its first audio within 3s or answers engine_timeout,
	// and replies of a session wait at most 5s in its queue. The same budget
	// covers the response headers and the first audio after them.
	header time.Duration
	// The server ends a reply with engine_stall after 3s without audio. Only
	// lines that carry audio count: a stream of empty lines is a stall too.
	idle time.Duration
	// total bounds the time spent waiting for the server. The time the reader
	// stays paused because the caller has not caught up with the audio is not
	// counted: that wait is ours, not the server's.
	total time.Duration
	// After the end line the reply is complete and delivered; the rest of the
	// body is only checked for stray data, and not waited for longer than this.
	endGrace time.Duration
	// An error reply's body is read for its code alone, within this time.
	errorBody time.Duration
}

var customDefaultTimings = customTimings{
	header:    15 * time.Second,
	idle:      10 * time.Second,
	total:     2 * time.Minute,
	endGrace:  2 * time.Second,
	errorBody: 5 * time.Second,
}

// customRates are the sample rates the stream may declare: the phone rate
// and its multiples a voice model produces.
var customRates = map[int]bool{8000: true, 16000: true, 24000: true, 48000: true}

// errStopped reports a reply abandoned by Stop: the caller hung up or the call
// is ending. It is neither a success nor a failure of the service.
var errStopped = errors.New("tts reply stopped")

// customError is a failure of the custom TTS service. phrase marks a problem
// of one reply (a rejected request, a reply the model broke off twice) as
// opposed to a failure of the service, which ends its use for the call.
type customError struct {
	status int    // HTTP status, 0 when the failure came without one
	code   string // service error code or end reason, identifier characters only
	phrase bool
	broke  bool // the reply was streaming when it failed: request it again
	msg    string
}

func (e *customError) Error() string {
	var parts []string
	if e.status != 0 {
		parts = append(parts, fmt.Sprintf("HTTP %d", e.status))
	}
	if e.code != "" {
		parts = append(parts, e.code)
	}
	if e.msg != "" {
		parts = append(parts, e.msg)
	}
	return "custom tts " + strings.Join(parts, " ")
}

// phraseReasons are end reasons that blame the text, not the service.
var phraseReasons = map[string]bool{"too_long": true, "too_short": true, "silence": true}

var identifier = regexp.MustCompile(`^[a-z0-9_]{1,40}$`)

// errorCode reads the service's error code without echoing anything else of
// the body: the message may quote the reply, and a non-JSON body (an nginx
// page) has no business in the log.
func errorCode(body []byte) string {
	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) != nil || !identifier.MatchString(e.Error.Code) {
		return "non_json_error"
	}
	return e.Error.Code
}

type customClient struct {
	cfg     Config
	logger  *log.Logger
	http    *http.Client
	timing  customTimings
	session *customSession // nil when the call holds no place
	replies int
}

func newCustomClient(cfg Config, logger *log.Logger) *customClient {
	cfg.CustomURL = strings.TrimRight(strings.TrimSpace(cfg.CustomURL), "/")
	return &customClient{cfg: cfg, logger: logger, http: httpx.NewClient(), timing: customDefaultTimings}
}

var callIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)

// sessionID names the call's place after the Asterisk uniqueid, which the
// server's log then shares with the CDR.
func sessionID(cfg Config) string {
	if id := "gt-" + cfg.CallID; cfg.CallID != "" && callIDPattern.MatchString(id) {
		return id
	}
	return "gt-" + cfg.SessionID
}

func (c *customClient) request(ctx context.Context, method, path string, body []byte) (*http.Request, error) {
	if c.cfg.CustomURL == "" {
		return nil, &customError{msg: "CUSTOM_TTS_URL is not set"}
	}
	req, err := http.NewRequestWithContext(ctx, method, c.cfg.CustomURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, &customError{msg: "invalid CUSTOM_TTS_URL"}
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.CustomToken)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

// sessionCall sends one PUT or DELETE for the call's place.
func (c *customClient) sessionCall(method, id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), customSessionTimeout)
	defer cancel()
	req, err := c.request(ctx, method, "/api/v1/sessions/"+id, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return &customError{msg: transportError(err)}
	}
	defer httpx.Close(resp.Body)
	if resp.StatusCode/100 == 2 {
		// A reservation needs no body; one that breaks off changes nothing.
		httpx.Drain(resp.Body, 64<<10)
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	code := errorCode(body)
	if err != nil {
		code = "unreadable_error"
	}
	return &customError{status: resp.StatusCode, code: code}
}

func transportError(err error) string {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return "timeout"
	}
	return httpx.StripURL(err).Error()
}

// customSession is the call's place on the server.
type customSession struct {
	client  *customClient
	id      string
	mu      sync.Mutex
	lastUse time.Time
	done    chan struct{}
	wg      sync.WaitGroup
	once    sync.Once
}

func (c *customClient) openSession(id string) (*customSession, error) {
	start := time.Now()
	if err := c.sessionCall(http.MethodPut, id); err != nil {
		return nil, err
	}
	c.logger.Printf("Custom TTS session %s opened in %v", id, time.Since(start).Round(time.Millisecond))
	s := &customSession{client: c, id: id, lastUse: time.Now(), done: make(chan struct{})}
	s.wg.Add(1)
	go s.keepalive()
	return s, nil
}

func (s *customSession) touch() {
	s.mu.Lock()
	s.lastUse = time.Now()
	s.mu.Unlock()
}

// keepalive renews the place while the caller talks for a long time. Every
// reply renews it as well, so on an ordinary call this never sends anything.
func (s *customSession) keepalive() {
	defer s.wg.Done()
	ticker := time.NewTicker(customKeepaliveEvery)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
			s.mu.Lock()
			idle := time.Since(s.lastUse)
			s.mu.Unlock()
			if idle < customKeepaliveIdle {
				continue
			}
			if err := s.client.sessionCall(http.MethodPut, s.id); err != nil {
				s.client.logger.Printf("WARN Custom TTS session renewal failed: %v", err)
				continue
			}
			s.touch()
		}
	}
}

// close gives the place back, once however often it is called.
func (s *customSession) close() {
	s.once.Do(func() {
		close(s.done)
		s.wg.Wait()
		if err := s.client.sessionCall(http.MethodDelete, s.id); err != nil {
			s.client.logger.Printf("WARN Custom TTS session %s not released: %v", s.id, err)
			return
		}
		s.client.logger.Printf("Custom TTS session %s released", s.id)
	})
}

// customSpeaker filters a reply and streams it, requesting it once more if it
// broke off before the caller heard any of it.
type customSpeaker struct {
	client        *customClient
	dialect       Dialect
	logger        *log.Logger
	logUtterances bool
}

func (s *customSpeaker) speak(ctx context.Context, text string) (Audio, error) {
	clean, err := cleanReply(s.dialect, text, s.logger, s.logUtterances)
	if err != nil {
		return &fileAudio{}, err
	}
	for attempt := 1; ; attempt++ {
		audio, err := s.client.stream(ctx, clean)
		if err == nil {
			return audio, nil
		}
		if ctx.Err() != nil {
			return &fileAudio{files: filesOf(audio)}, err
		}
		var failure *customError
		// Only a reply that started streaming is requested again: an HTTP
		// or connection error before the first audio is the service's
		// answer, and the caller is waiting on hold music for the fallback.
		if attempt == 2 || !errors.As(err, &failure) || !failure.broke {
			return &fileAudio{files: filesOf(audio)}, err
		}
		s.logger.Printf("WARN Custom TTS reply broke off before playback (%v), requesting it again", err)
	}
}

func filesOf(a Audio) []string {
	if a == nil {
		return nil
	}
	return a.Files()
}

// stream sends one reply and returns once enough of it has arrived to start
// playback, or the whole reply if it is shorter than that. The first piece is
// already on disk then: the caller stops the hold music right after, and must
// not wait for a file to be written in silence. A failed stream returns the
// files it wrote, if any, for cleanup.
func (c *customClient) stream(ctx context.Context, text string) (Audio, error) {
	start := time.Now()
	c.replies++
	payload, err := json.Marshal(map[string]string{
		"text": text, "voice": c.cfg.CustomVoice, "language": c.cfg.CustomLanguage,
	})
	if err != nil {
		return nil, &customError{msg: "encode request"}
	}
	ctx, cancel := context.WithCancel(ctx)
	req, err := c.request(ctx, http.MethodPost, "/api/v1/speech", payload)
	if err != nil {
		cancel()
		return nil, err
	}
	if c.session != nil {
		c.session.touch()
		req.Header.Set("X-TTS-Session", c.session.id)
		req.Header.Set("X-Request-Id", fmt.Sprintf("%s-%d", c.session.id, c.replies))
	}
	clock := newStreamClock(cancel, c.timing)
	resp, err := c.http.Do(req)
	if err != nil {
		clock.stop()
		cancel()
		return nil, &customError{msg: transportError(err)}
	}
	if resp.StatusCode != http.StatusOK {
		// The code is all that is read of an error reply, and not for long:
		// a server that sends headers and then nothing must not hold the
		// caller beyond the error-body budget.
		clock.stop()
		guard := time.AfterFunc(c.timing.errorBody, cancel)
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		guard.Stop()
		httpx.Close(resp.Body)
		cancel()
		status, code := resp.StatusCode, errorCode(body)
		if readErr != nil {
			code = "unreadable_error"
		}
		return nil, &customError{status: status, code: code, phrase: status == 400 || status == 413}
	}
	a := &liveAudio{ctx: ctx, base: c.cfg.audioBase(), cancel: cancel, clock: clock, maxQueued: customMaxQueued}
	a.cond = sync.NewCond(&a.mu)
	a.watch()
	go func() {
		reader := bufio.NewReaderSize(resp.Body, 64<<10)
		err := a.produce(reader)
		clock.stop()
		// What follows the end line is read, for a bounded time, before the
		// reply counts as whole: audio after it means the server's account
		// of the reply is not what arrived.
		if err == nil {
			err = trailingData(ctx, reader, cancel, c.timing.endGrace)
		}
		var failure *customError
		if errors.As(err, &failure) {
			failure.broke = true
			// A timer cancelled the read: name the cause, not its symptom.
			if cause := clock.reason(); cause != "" && failure.code == "read_error" {
				failure.code, failure.msg = cause, map[string]string{
					"stalled": "no audio for too long", "too_slow": "stream took too long",
				}[cause]
			}
		}
		a.finish(err)
		if err == nil {
			c.logger.Printf("Custom TTS took %v for %.1fs of audio", time.Since(start).Round(time.Millisecond), float64(a.produced())/phoneRate)
		}
		httpx.Close(resp.Body)
		cancel()
	}()
	if err := a.waitReady(); err != nil {
		a.Stop()
		return a, err
	}
	first, err := a.Next()
	if err != nil {
		a.Stop()
		return a, err
	}
	a.mu.Lock()
	a.pending = first
	a.mu.Unlock()
	c.logger.Printf("Custom TTS ready to play in %v", time.Since(start).Round(time.Millisecond))
	return a, nil
}

// trailingData reads what follows the end line, for at most grace. The reply
// counts as whole when the stream ends (EOF) or the grace runs out with
// nothing but whitespace read. More than whitespace, more whitespace than a
// stream line may hold, or a read error (a body cut short, a broken
// transfer encoding) breaks it: the server's account of the reply is then not
// all that arrived, or not all that arrived was checked.
func trailingData(ctx context.Context, r *bufio.Reader, cancel context.CancelFunc, grace time.Duration) error {
	guard := time.AfterFunc(grace, cancel)
	defer guard.Stop()
	buf := make([]byte, 4096)
	for total := 0; total < customMaxLine; {
		n, err := r.Read(buf)
		total += n
		if len(bytes.TrimSpace(buf[:n])) > 0 {
			return &customError{msg: "data after the end line"}
		}
		switch {
		case err == nil:
		case err == io.EOF || ctx.Err() != nil:
			// The end of the stream, the grace running out, or the
			// reply stopped by its listener.
			return nil
		default:
			return &customError{code: "read_error", msg: transportError(err)}
		}
	}
	return &customError{msg: "data after the end line"}
}

// streamClock cancels a stream the server stopped feeding. The idle budget
// restarts with every piece of audio; the total budget counts only time spent
// waiting for the server, so it is paused while the reader waits for the
// caller (backpressure). Timer callbacks carry a generation number: a timer
// that fires after it was re-armed or paused changes nothing.
type streamClock struct {
	mu        sync.Mutex
	cancel    context.CancelFunc
	idle      *time.Timer
	total     *time.Timer
	idleGen   int
	totalGen  int
	left      time.Duration
	started   time.Time
	cause     string
	done      bool
	paused    bool
	idleAfter time.Duration
}

func newStreamClock(cancel context.CancelFunc, t customTimings) *streamClock {
	c := &streamClock{cancel: cancel, left: t.total, idleAfter: t.idle}
	c.mu.Lock()
	c.armIdle(t.header)
	c.armTotal()
	c.mu.Unlock()
	return c
}

// armIdle and armTotal are called with mu held.
func (c *streamClock) armIdle(d time.Duration) {
	if c.idle != nil {
		c.idle.Stop()
	}
	c.idleGen++
	gen := c.idleGen
	c.idle = time.AfterFunc(d, func() { c.expire(&c.idleGen, gen, "stalled") })
}

func (c *streamClock) armTotal() {
	if c.total != nil {
		c.total.Stop()
	}
	c.totalGen++
	gen := c.totalGen
	c.started = time.Now()
	c.total = time.AfterFunc(c.left, func() { c.expire(&c.totalGen, gen, "too_slow") })
}

func (c *streamClock) expire(current *int, gen int, cause string) {
	c.mu.Lock()
	if c.done || c.paused || *current != gen || c.cause != "" {
		c.mu.Unlock()
		return
	}
	c.cause = cause
	c.mu.Unlock()
	c.cancel()
}

// heard restarts the idle budget: audio arrived.
func (c *streamClock) heard() {
	c.mu.Lock()
	if !c.done && !c.paused {
		c.armIdle(c.idleAfter)
	}
	c.mu.Unlock()
}

// pause stops both budgets while the reader waits for the caller.
func (c *streamClock) pause() {
	c.mu.Lock()
	if !c.done && !c.paused {
		c.paused = true
		c.idleGen++
		c.totalGen++
		c.idle.Stop()
		c.total.Stop()
		c.left -= time.Since(c.started)
		if c.left < 0 {
			c.left = 0
		}
	}
	c.mu.Unlock()
}

// resume restarts them once the reader goes back to the server.
func (c *streamClock) resume() {
	c.mu.Lock()
	if !c.done && c.paused {
		c.paused = false
		c.armIdle(c.idleAfter)
		c.armTotal()
	}
	c.mu.Unlock()
}

func (c *streamClock) stop() {
	c.mu.Lock()
	c.done = true
	c.idleGen++
	c.totalGen++
	c.idle.Stop()
	c.total.Stop()
	c.mu.Unlock()
}

func (c *streamClock) reason() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cause
}

// liveAudio is a reply that is still arriving. A single growing file cannot
// be played: Asterisk's STREAM FILE reports the end position as the file size
// at the start of the command, so resuming after a stall would replay audio.
// The reply is therefore cut into pieces, each one finished before it plays,
// and every cut sits in the quietest 20ms of the audio waiting to be cut, so
// the few milliseconds between two pieces fall into a pause between words.
type liveAudio struct {
	ctx       context.Context // the request's; done once the stream is over
	mu        sync.Mutex
	cond      *sync.Cond
	pcm       []int16 // 8 kHz samples not handed out yet
	total     int     // 8 kHz samples produced so far
	done      bool
	err       error
	stopped   bool
	base      string
	files     []string
	pending   string // first piece, written before playback starts
	maxQueued int    // backpressure threshold for pcm, in samples
	cancel    context.CancelFunc
	clock     *streamClock
}

type customLine struct {
	Type       string `json:"type"`
	Encoding   string `json:"encoding"`
	SampleRate int    `json:"sample_rate"`
	Channels   int    `json:"channels"`
	PCM        []byte `json:"pcm"` // base64, decoded by encoding/json
	Complete   bool   `json:"complete"`
	Reason     string `json:"reason"`
	Samples    int    `json:"samples"`
}

// produce reads the NDJSON stream up to its end line and checks that the reply
// arrived whole: exactly one start line before any audio, an end line,
// complete with reason "eos", and exactly as many samples as the end line
// counts. It returns at the end line, so the reply is delivered without
// waiting for the server to close the stream.
func (a *liveAudio) produce(reader *bufio.Reader) error {
	var resampler *decimator
	received, limit := 0, 0
	for {
		line, err := readLine(reader)
		if err == io.EOF {
			return &customError{msg: "stream ended without an end line"}
		}
		if err != nil {
			return &customError{code: "read_error", msg: transportError(err)}
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var m customLine
		if err := json.Unmarshal(line, &m); err != nil {
			return &customError{msg: "invalid stream line"}
		}
		switch m.Type {
		case "start":
			if resampler != nil {
				// A second start would restart the filter mid-reply and drop
				// the samples it holds back: a click and a gap.
				return &customError{msg: "second start line"}
			}
			if m.Encoding != "pcm_s16le" || m.Channels != 1 {
				encoding := m.Encoding
				if !identifier.MatchString(encoding) {
					encoding = "unknown"
				}
				return &customError{msg: fmt.Sprintf("unsupported audio %s/%d channels", encoding, m.Channels)}
			}
			if !customRates[m.SampleRate] {
				return &customError{msg: fmt.Sprintf("unsupported sample rate %d", m.SampleRate)}
			}
			if resampler, err = newDecimator(m.SampleRate); err != nil {
				return &customError{msg: err.Error()}
			}
			limit = customMaxReplySeconds * m.SampleRate
		case "audio":
			if resampler == nil {
				return &customError{msg: "audio before the start line"}
			}
			if len(m.PCM)%2 != 0 {
				return &customError{msg: "odd PCM length"}
			}
			if len(m.PCM) == 0 {
				continue
			}
			received += len(m.PCM) / 2
			if received > limit {
				return &customError{msg: "reply longer than the audio limit"}
			}
			a.clock.heard()
			if err := a.add(resampler.push(decodePCM(m.PCM))); err != nil {
				return err
			}
		case "end":
			if !m.Complete || m.Reason != "eos" {
				reason := m.Reason
				if !identifier.MatchString(reason) {
					reason = "unknown"
				}
				return &customError{code: reason, phrase: phraseReasons[reason], msg: "reply incomplete"}
			}
			if resampler == nil {
				return &customError{msg: "end line without a start line"}
			}
			if m.Samples != received {
				return &customError{msg: fmt.Sprintf("received %d of %d samples", received, m.Samples)}
			}
			if received == 0 {
				return &customError{msg: "reply without audio"}
			}
			return a.add(resampler.flush())
		}
	}
}

func decodePCM(raw []byte) []int16 {
	samples := make([]int16, len(raw)/2)
	for i := range samples {
		samples[i] = int16(binary.LittleEndian.Uint16(raw[2*i:]))
	}
	return samples
}

func readLine(r *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > customMaxLine {
			return nil, errors.New("stream line too long")
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err == io.EOF && len(line) > 0 {
			return line, nil
		}
		return line, err
	}
}

// add queues resampled audio for playback, as much of the batch as there is
// room for at a time. While maxQueued samples wait it blocks until the caller
// has played some of them, with the stream clock paused: the server's stream
// is not read meanwhile, and TCP holds it back. It never waits with room in
// the queue, so a large batch cannot hold back the prebuffer that playback
// waits for.
func (a *liveAudio) add(samples []int16) error {
	for len(samples) > 0 {
		a.mu.Lock()
		if a.full() {
			a.mu.Unlock()
			a.clock.pause()
			a.mu.Lock()
			for a.full() {
				a.cond.Wait()
			}
			a.mu.Unlock()
			a.clock.resume()
			a.mu.Lock()
		}
		if a.stopped {
			a.mu.Unlock()
			return errStopped
		}
		if a.ctx.Err() != nil {
			// A timer or the caller cancelled the request; the clock names
			// which, as for a read the cancellation broke.
			a.mu.Unlock()
			return &customError{code: "read_error", msg: "stream cancelled"}
		}
		n := a.maxQueued - len(a.pcm)
		if n > len(samples) {
			n = len(samples)
		}
		a.pcm = append(a.pcm, samples[:n]...)
		a.total += n
		samples = samples[n:]
		a.mu.Unlock()
		a.cond.Broadcast()
	}
	return nil
}

// full reports, with mu held, whether the producer must wait for room.
func (a *liveAudio) full() bool {
	return !a.stopped && a.ctx.Err() == nil && len(a.pcm) >= a.maxQueued
}

// watch wakes every waiter once the request is over, so a producer waiting
// for room sees a cancellation the paused clock would never report. The
// request's context is always cancelled when its stream ends.
func (a *liveAudio) watch() {
	go func() {
		<-a.ctx.Done()
		// Taking the lock orders the wake-up after any waiter's last check.
		a.mu.Lock()
		a.mu.Unlock() //nolint:staticcheck // an empty critical section is the point: see above
		a.cond.Broadcast()
	}()
}

func (a *liveAudio) produced() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.total
}

func (a *liveAudio) finish(err error) {
	a.mu.Lock()
	a.done, a.err = true, err
	a.mu.Unlock()
	a.cond.Broadcast()
}

// waitReady blocks until playback can start. Audio that arrived before a
// failure is discarded with it: nobody has heard it, and the reply is
// requested again.
func (a *liveAudio) waitReady() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	for !a.done && !a.stopped && len(a.pcm) < customPrebuffer {
		a.cond.Wait()
	}
	switch {
	case a.stopped:
		return errStopped
	case a.done && a.err != nil:
		return a.err
	}
	return nil
}

// Next hands out the next piece. After Stop it returns errStopped: a stopped
// reply must never read as one that played to its end.
func (a *liveAudio) Next() (string, error) {
	a.mu.Lock()
	if a.pending != "" && !a.stopped {
		path := a.pending
		a.pending = ""
		a.mu.Unlock()
		return path, nil
	}
	for !a.done && !a.stopped && len(a.pcm) < customMinPiece {
		a.cond.Wait()
	}
	if a.stopped {
		a.mu.Unlock()
		return "", errStopped
	}
	if len(a.pcm) == 0 {
		err := a.err
		a.mu.Unlock()
		return "", err
	}
	n := len(a.pcm)
	if !a.done {
		n = quietCut(a.pcm)
	}
	piece := a.pcm[:n]
	a.pcm = append([]int16(nil), a.pcm[n:]...)
	path := fmt.Sprintf("%s_%02d.sln", a.base, len(a.files))
	a.files = append(a.files, path)
	a.mu.Unlock()
	// The queue shrank: a producer waiting on backpressure may go on.
	a.cond.Broadcast()

	buf := make([]byte, 2*len(piece))
	for i, s := range piece {
		binary.LittleEndian.PutUint16(buf[2*i:], uint16(s))
	}
	if err := writeNew(path, buf); err != nil {
		// A local disk failure is not a failure of the voice service: it
		// stops this reply, but must not move the call to the fallback.
		a.Stop()
		return "", fmt.Errorf("write tts audio: %w", err)
	}
	return path, nil
}

func (a *liveAudio) Files() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.files...)
}

// Stop abandons the reply: the request is cancelled, and a producer or a
// consumer waiting on the other is woken.
func (a *liveAudio) Stop() {
	a.mu.Lock()
	a.stopped = true
	a.mu.Unlock()
	a.cancel()
	a.cond.Broadcast()
}

// quietCut picks where the next piece ends: in the middle of the quietest 20ms
// frame of the second half of the buffered audio. The second half keeps the
// pieces long, and so the seams few; a later frame wins a tie for the same
// reason.
func quietCut(pcm []int16) int {
	const frame = phoneRate / 50
	frames := len(pcm) / frame
	if frames < 2 {
		return len(pcm)
	}
	best, bestEnergy := frames-1, -1.0
	for f := frames / 2; f < frames; f++ {
		energy := 0.0
		for _, s := range pcm[f*frame : (f+1)*frame] {
			energy += float64(s) * float64(s)
		}
		if bestEnergy < 0 || energy <= bestEnergy {
			best, bestEnergy = f, energy
		}
	}
	return best*frame + frame/2
}
