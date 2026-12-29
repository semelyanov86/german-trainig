package stt

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime/multipart"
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

// sttSpec describes one engine. The hosted ones (groq, polza, openrouter) are
// OpenAI-compatible audio/transcriptions endpoints that share the client in
// this file; the custom engine, our own two servers, has its own (custom.go).
type sttSpec struct {
	name     string        // label in log lines
	endpoint string        // full URL of a hosted engine
	apiKey   string        // bearer token
	model    string        // hosted engines only
	language string        // empty: omit the field (endpoint's own default)
	timeout  time.Duration // budget for the whole engine
	custom   bool          // built by newCustomTranscriber
	// asFallback marks the engine that answers after the primary failed.
	asFallback bool
	// unknown holds an STT_ENGINE value no engine answers to.
	unknown string
}

// defaultTimeout guards against a spec built with no timeout at all, which
// would mean "wait forever" to the deadlines.
const defaultTimeout = 30 * time.Second

// httpTranscriber talks to one endpoint described by an sttSpec.
type httpTranscriber struct {
	spec   sttSpec
	client *http.Client
	logger *log.Logger
}

// newHTTPTranscriber builds a transcriber for one endpoint. The http.Client is
// created once and reused for every turn of the call: keep-alive then saves the
// TLS handshake from the second turn on.
func newHTTPTranscriber(spec sttSpec, logger *log.Logger) *httpTranscriber {
	if spec.timeout <= 0 {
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

	ctx, cancel := context.WithTimeout(ctx, t.spec.timeout)
	defer cancel()

	// One attempt: a hosted provider has its own capacity to absorb a blip, and
	// a retry of ours would add to a turn that is already late.
	text, err := t.attempt(ctx, form)
	if err != nil {
		return "", err
	}

	// An empty transcript is an answer, not a failure: main.go turns it into the
	// spoken "say something" nudge.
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
// request is sent: up to 7 minutes of 8 kHz audio, 6.7 MB, on the psychologist
// line. Only the small head and tail are kept in memory.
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

	// Both optional fields are omitted when unset: a wrong "language" is worse
	// than none.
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

// sttError is a non-2xx reply. The status tells a temporary failure of the
// server (5xx) from a request it rejects (4xx).
type sttError struct {
	engine  string
	status  int
	message string
}

func (e *sttError) Error() string {
	if e.message == "" {
		return fmt.Sprintf("%s stt HTTP %d", e.engine, e.status)
	}
	return fmt.Sprintf("%s stt HTTP %d: %s", e.engine, e.status, e.message)
}

// maxErrorExcerpt bounds a provider's error text in a message: a wrong URL can
// answer with a whole HTML page.
const maxErrorExcerpt = 512

// errorMessage pulls the human-readable part out of a hosted engine's error
// reply: {"error":{"message":"…"}} or {"detail":"…"}. Anything else is passed
// through raw, because a prettified unknown format helps nobody while a call is
// failing.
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

// normalize flattens the transcript to a single line: the history file and the
// LLM prompt take one line per utterance.
func normalize(text string) string {
	return strings.Join(strings.Fields(text), " ")
}
