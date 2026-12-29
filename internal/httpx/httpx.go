// Package httpx holds the HTTP rules every provider client of a call shares.
package httpx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// ErrRedirect is returned for a reply that asked to be redirected. No endpoint
// this application talks to redirects on its own, and following one would send
// a request body (a caller's audio, a transcript, a report) and any
// vendor-specific key header to wherever the reply points: net/http strips
// only Authorization and Cookie on a cross-host redirect, and replays the body
// on a 307/308.
var ErrRedirect = errors.New("redirect refused")

// NoRedirects is an http.Client CheckRedirect that refuses every redirect.
func NoRedirects(req *http.Request, _ []*http.Request) error {
	return fmt.Errorf("%w (HTTP %d to another location)", ErrRedirect, req.Response.StatusCode)
}

// NewClient returns a client that refuses redirects. Deadlines come from the
// request's context, so one client can serve requests with different budgets
// and keep its connections alive between the turns of a call.
func NewClient() *http.Client {
	return &http.Client{CheckRedirect: NoRedirects}
}

// NewIPv4Client returns a client for our own speech servers. They admit callers
// by IPv4 address, so a connection over IPv6 could only be turned away; connect
// bounds the time to establish one, the TLS handshake counted separately.
func NewIPv4Client(connect time.Duration) *http.Client {
	client := NewClient()
	shared, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		// A program that replaced the default transport (the call tests do)
		// makes its own connections, or none.
		return client
	}
	transport := shared.Clone()
	dialer := &net.Dialer{Timeout: connect, KeepAlive: 30 * time.Second}
	transport.DialContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
		return dialer.DialContext(ctx, "tcp4", addr)
	}
	transport.TLSHandshakeTimeout = connect
	client.Transport = transport
	return client
}

// NotConnected reports whether a request failed before a connection existed.
// For a server that admits callers by address, the likeliest reason is an
// address missing from its list.
func NotConnected(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

// AllowListHint is added to the error of a connection that was never made.
const AllowListHint = "no connection, is this machine's IPv4 address on the server's allow-list?"

// Close closes a body the caller is done with: a response, or a file streamed
// as a request. Its error carries nothing to act on: the reply has been judged
// on what was read, or the request has already failed or been abandoned.
func Close(body io.Closer) {
	_ = body.Close() //nolint:errcheck // closing a consumed or abandoned body cannot change the outcome
}

// Drain reads up to limit bytes of a body the caller does not need, so the
// keep-alive connection under it can serve the next request. A drain that
// fails only costs that reuse.
func Drain(body io.Reader, limit int64) {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, limit)) //nolint:errcheck // only connection reuse depends on it
}

// StripURL drops the URL net/http puts in front of a transport error. The URL
// is the request's, or for a refused redirect the Location the server sent,
// and either can carry a token or a signed query; the error reaches the call
// log. A Location net/http cannot parse is also quoted inside the cause
// ("failed to parse Location header %q"), so every quoted string of the cause
// is blanked too. The cause stays in the chain for errors.Is and errors.As.
func StripURL(err error) error {
	var u *url.Error
	if errors.As(err, &u) {
		return &strippedError{cause: u.Err}
	}
	return err
}

var quoted = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)

type strippedError struct{ cause error }

func (e *strippedError) Error() string {
	return quoted.ReplaceAllString(e.cause.Error(), `"…"`)
}

func (e *strippedError) Unwrap() error { return e.cause }

// ErrTooLarge reports a body longer than the reader accepts.
var ErrTooLarge = errors.New("response body exceeds its limit")

// ReadLimited reads all of r, failing once it exceeds limit bytes.
func ReadLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return data, err
	}
	if int64(len(data)) > limit {
		return data[:limit], fmt.Errorf("%w (%d bytes)", ErrTooLarge, limit)
	}
	return data, nil
}

// Excerpt turns a provider's error text into something fit for one log line:
// valid UTF-8, every control character (a line break included) replaced by a
// space, at most limit bytes, cut on a rune boundary. An error body is the
// provider's text, not ours; written raw, it could pass for log lines of its
// own.
func Excerpt(text string, limit int) string {
	s := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(text, "?"))
	s = strings.TrimSpace(s)
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "… (truncated)"
}
