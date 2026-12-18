package httpx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestReadLimited(t *testing.T) {
	data, err := ReadLimited(strings.NewReader("12345"), 5)
	if err != nil || string(data) != "12345" {
		t.Fatalf("%q %v", data, err)
	}
	data, err = ReadLimited(strings.NewReader("123456"), 5)
	if !errors.Is(err, ErrTooLarge) || string(data) != "12345" {
		t.Fatalf("%q %v", data, err)
	}
}

func TestClientRefusesRedirects(t *testing.T) {
	hits := 0
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	defer target.Close()
	for _, status := range []int{301, 302, 303, 307, 308} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL, status)
		}))
		resp, err := NewClient().Post(srv.URL, "text/plain", strings.NewReader("secret"))
		srv.Close()
		if err == nil {
			Close(resp.Body)
		}
		if !errors.Is(err, ErrRedirect) || hits != 0 {
			t.Fatalf("HTTP %d: %v, %d requests elsewhere", status, err, hits)
		}
	}
}

type countingCloser struct {
	io.Reader
	closed int
}

func (c *countingCloser) Close() error { c.closed++; return errors.New("already closed") }

func TestDrainAndClose(t *testing.T) {
	body := &countingCloser{Reader: strings.NewReader(strings.Repeat("x", 100))}
	Drain(body, 10)
	rest, _ := io.ReadAll(body)
	if len(rest) != 90 {
		t.Fatalf("drained %d bytes, want 10", 100-len(rest))
	}
	Close(body)
	if body.closed != 1 {
		t.Fatal("body not closed")
	}
}

func TestStripURLKeepsTheCauseAndDropsTheURL(t *testing.T) {
	cause := context.DeadlineExceeded
	err := StripURL(&url.Error{Op: "Get", URL: "https://cdn.example/a.mp3?sig=SENTINEL", Err: cause})
	if strings.Contains(err.Error(), "SENTINEL") || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("%v", err)
	}
	// net/http quotes a Location it cannot parse inside the cause.
	parse := fmt.Errorf("failed to parse Location header %q: %v", "/bad%zz?sig=SENTINEL", errors.New(`parse "/bad%zz?sig=SENTINEL": invalid URL escape "%zz"`))
	err = StripURL(&url.Error{Op: "Get", URL: "https://api.example/v1", Err: parse})
	if strings.Contains(err.Error(), "SENTINEL") || !strings.Contains(err.Error(), "failed to parse Location header") || !errors.Is(err, parse) {
		t.Fatalf("%v", err)
	}
	plain := errors.New("plain")
	if StripURL(plain) != plain || StripURL(nil) != nil {
		t.Fatal("an error without a URL changed")
	}
}

func TestExcerptIsOneBoundedLine(t *testing.T) {
	got := Excerpt("  bad\nINFO forged line\r\x00\x1b[31m\xff ok  ", 512)
	if got != "bad INFO forged line   [31m? ok" {
		t.Fatalf("%q", got)
	}
	long := Excerpt(strings.Repeat("ж", 400), 101)
	if !strings.HasSuffix(long, "… (truncated)") || !utf8.ValidString(long) || len(long) > 101+len("… (truncated)") {
		t.Fatalf("%q", long)
	}
}
