package stt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"german-trainer/internal/httpx"
)

// maxReplyBytes bounds a transcription reply. Seven minutes of speech is a few
// kilobytes of text; a reply near this size is not a transcript.
const maxReplyBytes = 1 << 20

// maxErrorBody bounds how much of an error reply is read for its message.
const maxErrorBody = 64 << 10

// sttSpec describes one OpenAI-compatible audio/transcriptions endpoint. Every
// engine in this package is one of these: the hosted ones (groq, polza,
// openrouter) pin the fields at compile time, while the "custom" engine reads
// all of them from the config — which is what makes a move to another server,
// or another model on the same server, one line in /etc/german-trainer/.env.
type sttSpec struct {
	name     string        // label in log lines
	endpoint string        // full URL, never assembled from host + path
	apiKey   string        // empty: send no Authorization header (local service)
	model    string        // empty: omit the field (endpoint picks its own)
	language string        // empty: omit the field (endpoint's own default)
	timeout  time.Duration // budget for the whole engine, retry included
	// retryOnce allows a single fast second attempt after a transient failure.
	// Only the custom engine sets it: it is the one engine with no provider-side
	// model chain behind it, and an engine serving as *fallback* must fail fast
	// rather than add its own retries to a turn that is already late.
	retryOnce bool
	// unknown holds an STT_ENGINE value no engine answers to.
	unknown string
}

// defaultTimeout outlives the self-hosted server's own 25s cut-off on purpose:
// when that endpoint gives up (queue full, upstream stuck) we want its error
// message in the log rather than our own anonymous timeout. It also guards the
// deadline below against a spec built with no timeout at all.
const defaultTimeout = 30 * time.Second

// retryDelay is the pause before that single retry. STT sits between the caller
// falling silent and the tutor answering, and the whole gap is filled with hold
// music, so the budget is tight: a turn takes 1.7-4.9s today.
const retryDelay = 300 * time.Millisecond

// httpTranscriber talks to one endpoint described by an sttSpec.
type httpTranscriber struct {
	spec   sttSpec
	client *http.Client
	logger *log.Logger
}

// newHTTPTranscriber builds a transcriber for one endpoint. The http.Client is
// created once and reused for every turn of the call: keep-alive then saves the
// TLS handshake (~73ms, measured against our own whisper server) from the
// second turn on.
func newHTTPTranscriber(spec sttSpec, logger *log.Logger) *httpTranscriber {
	if spec.timeout <= 0 {
		// A zero timeout would mean "wait forever" to the deadline below.
		spec.timeout = defaultTimeout
	}
	return &httpTranscriber{spec: spec, client: httpx.NewClient(), logger: logger}
}

func (t *httpTranscriber) Transcribe(ctx context.Context, wavPath string) (string, error) {
	start := time.Now()

	form, err := buildForm(wavPath, t.spec)
	if err != nil {
		return "", err
	}

	// One deadline for the engine as a whole, retry included: a fast first
	// failure followed by a hanging retry must not cost two full timeouts before
	// the fallback engine gets its turn, because the caller is listening to hold
	// music throughout.
	ctx, cancel := context.WithTimeout(ctx, t.spec.timeout)
	defer cancel()

	text, err := t.attempt(ctx, form)
	if err != nil && t.spec.retryOnce && retriable(err) && ctx.Err() == nil {
		t.logger.Printf("WARN %s STT attempt failed (%v), retrying in %v", t.spec.name, err, retryDelay)
		timer := time.NewTimer(retryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", fmt.Errorf("%s stt cancelled before its retry: %w", strings.ToLower(t.spec.name), ctx.Err())
		case <-timer.C:
		}
		text, err = t.attempt(ctx, form)
	}
	if err != nil {
		return "", err
	}

	// An empty transcript is an answer, not a failure: the self-hosted server
	// runs silero VAD ahead of the decoder and returns "" for a dead line, which
	// is the main reason we moved to it. main.go turns that into the spoken "say
	// something" nudge, and no fallback engine is asked to invent words out of
	// the same silence.
	if text == "" {
		t.logger.Printf("%s STT: no speech, %v", t.spec.name, time.Since(start))
		return "", nil
	}

	t.logger.Printf("%s STT took %v", t.spec.name, time.Since(start))
	return text, nil
}

// attempt performs one round trip and returns the normalized transcript.
func (t *httpTranscriber) attempt(ctx context.Context, form *form) (string, error) {
	engine := strings.ToLower(t.spec.name)

	body, err := form.open()
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.spec.endpoint, body)
	if err != nil {
		httpx.Close(body)
		return "", fmt.Errorf("create request: %w", httpx.StripURL(err))
	}
	req.ContentLength = form.length()
	req.GetBody = func() (io.ReadCloser, error) { return form.open() }
	req.Header.Set("Content-Type", form.contentType)
	// An empty key means the endpoint wants no authorization at all (a local
	// service); sending "Bearer " with nothing after it would fail instead.
	if t.spec.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+t.spec.apiKey)
	}

	resp, err := t.client.Do(req)
	if err != nil {
		return "", &transportError{engine: engine, err: httpx.StripURL(err)}
	}
	defer httpx.Close(resp.Body)

	if resp.StatusCode != http.StatusOK {
		// The status decides between retry, fallback and failure; a body
		// that breaks off only costs the message.
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		return "", &sttError{engine: engine, status: resp.StatusCode, message: errorMessage(raw)}
	}
	respBody, err := httpx.ReadLimited(resp.Body, maxReplyBytes)
	if err != nil {
		return "", &transportError{engine: engine, err: err}
	}

	// A *pointer*, so that a present-but-empty "text" (the server reporting "no
	// speech") stays distinguishable from a reply that carries no text at all.
	// Without that distinction a 200 with a foreign schema — a wrong URL, a
	// proxy's error page, {"text":null} — would read as silence and never reach
	// the fallback: every turn would become the spoken "say something" nudge,
	// with nothing in the log to say why.
	var result struct {
		Text *string `json:"text"`
	}
	if err := json.Unmarshal(respBody, &result); err != nil {
		// The body goes into the message: a wrong URL answering 200 with an HTML
		// page is otherwise reported only as "invalid character '<'".
		return "", &replyError{engine: engine, err: err, body: httpx.Excerpt(string(respBody), maxErrorExcerpt)}
	}
	if result.Text == nil {
		return "", fmt.Errorf("%s stt: HTTP 200 without a \"text\" field: %s", engine, errorMessage(respBody))
	}
	return normalize(*result.Text), nil
}

// replyError is a 200 reply that is not a transcript.
type replyError struct {
	engine string
	err    error
	body   string
}

func (e *replyError) Error() string {
	return fmt.Sprintf("%s stt: cannot parse reply (%v): %s", e.engine, e.err, e.body)
}

func (e *replyError) Unwrap() error { return e.err }

// form is a multipart body whose audio part is read from disk while the
// request is sent. Rendering it into memory used to copy every recording —
// up to 7 minutes of 8 kHz audio, 6.7 MB, on the psychologist line — and the
// fallback engine copied it again. Only the small head and tail are kept; a
// retry reopens the file.
type form struct {
	head, tail  []byte
	path        string
	size        int64
	contentType string
}

func buildForm(wavPath string, spec sttSpec) (*form, error) {
	info, err := os.Stat(wavPath)
	if err != nil {
		return nil, fmt.Errorf("open audio: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("open audio: %s is not a regular file", filepath.Base(wavPath))
	}

	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	if _, err := writer.CreateFormFile("file", filepath.Base(wavPath)); err != nil {
		return nil, fmt.Errorf("create form file: %w", err)
	}
	head := append([]byte(nil), buf.Bytes()...)
	buf.Reset()

	// Both optional fields are omitted when unset. An endpoint that chooses its
	// own model ignores "model" anyway, while one that requires it cannot work
	// without it; and a wrong "language" is worse than none — the self-hosted
	// server answers 400 to language=auto.
	fields := [][2]string{{"model", spec.model}, {"language", spec.language}, {"response_format", "json"}}
	for _, f := range fields {
		if f[1] == "" {
			continue
		}
		if err := writer.WriteField(f[0], f[1]); err != nil {
			return nil, fmt.Errorf("write form field: %w", err)
		}
	}
	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("close form: %w", err)
	}
	return &form{head: head, tail: append([]byte(nil), buf.Bytes()...), path: wavPath, size: info.Size(), contentType: writer.FormDataContentType()}, nil
}

func (f *form) length() int64 { return int64(len(f.head)) + f.size + int64(len(f.tail)) }

// open returns the body from its start. A file that changed size since
// buildForm makes the request fail on its Content-Length rather than send a
// part that does not match it.
func (f *form) open() (io.ReadCloser, error) {
	file, err := os.Open(f.path)
	if err != nil {
		return nil, fmt.Errorf("open audio: %w", err)
	}
	return formBody{Reader: io.MultiReader(bytes.NewReader(f.head), io.LimitReader(file, f.size), bytes.NewReader(f.tail)), file: file}, nil
}

type formBody struct {
	io.Reader
	file *os.File
}

func (b formBody) Close() error { return b.file.Close() }

// transportError is a failure of the round trip itself — connection refused or
// reset, DNS, TLS, or our own client-side timeout — as opposed to a reply the
// endpoint actually sent.
type transportError struct {
	engine string
	err    error
}

func (e *transportError) Error() string {
	return fmt.Sprintf("%s stt request: %v", e.engine, e.err)
}

func (e *transportError) Unwrap() error { return e.err }

// timedOut reports whether we gave up waiting, rather than being turned away.
func (e *transportError) timedOut() bool {
	var netErr net.Error
	return errors.As(e.err, &netErr) && netErr.Timeout()
}

// sttError is a non-2xx reply. The status is kept so the retry can tell a
// temporary failure (429/5xx, including the 503 "at capacity" the self-hosted
// server answers when its single-slot queue is full) from a permanent one (401
// with a stale token, 400 with a field the endpoint rejects).
type sttError struct {
	engine  string
	status  int
	message string
}

func (e *sttError) Error() string {
	return fmt.Sprintf("%s stt HTTP %d: %s", e.engine, e.status, e.message)
}

func (e *sttError) transient() bool {
	return e.status == http.StatusRequestTimeout ||
		e.status == http.StatusTooManyRequests ||
		e.status >= 500
}

// retriable reports whether a second attempt could plausibly succeed *soon*. A
// client-side timeout is deliberately excluded: it has already spent the whole
// per-request budget, so the caller is served better by the fallback engine than
// by waiting out the same timeout twice. Our own mistakes (unreadable file,
// unparsable reply) are not retried either, and neither is a refused redirect
// or an oversized reply: the same request gets the same answer again, after a
// second upload of the recording.
func retriable(err error) bool {
	if errors.Is(err, httpx.ErrRedirect) || errors.Is(err, httpx.ErrTooLarge) {
		return false
	}
	var transport *transportError
	if errors.As(err, &transport) {
		return !transport.timedOut()
	}
	var apiErr *sttError
	if errors.As(err, &apiErr) {
		return apiErr.transient()
	}
	return false
}

// maxErrorExcerpt bounds a provider's error text in a message: a wrong URL can
// answer with a whole HTML page.
const maxErrorExcerpt = 512

// errorMessage pulls the human-readable part out of an error reply. The
// self-hosted server answers {"detail":"…"} (FastAPI), the hosted engines answer
// {"error":{"message":"…"}}; anything else is passed through raw, because a
// prettified unknown format helps nobody while a call is failing.
func errorMessage(body []byte) string {
	var parsed struct {
		Detail json.RawMessage `json:"detail"`
		Error  struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &parsed) == nil {
		if len(parsed.Detail) > 0 {
			var detail string
			if json.Unmarshal(parsed.Detail, &detail) == nil && detail != "" {
				return httpx.Excerpt(detail, maxErrorExcerpt)
			}
			// A validation error puts a list here; its raw JSON is still the
			// most useful thing we can show.
			return httpx.Excerpt(string(parsed.Detail), maxErrorExcerpt)
		}
		if parsed.Error.Message != "" {
			return httpx.Excerpt(parsed.Error.Message, maxErrorExcerpt)
		}
	}
	return httpx.Excerpt(string(body), maxErrorExcerpt)
}

// normalize flattens the transcript to a single line. whisper.cpp marks segment
// boundaries with an internal "\n ", which would otherwise reach the history
// file and the LLM prompt verbatim.
func normalize(text string) string {
	return strings.Join(strings.Fields(text), " ")
}
