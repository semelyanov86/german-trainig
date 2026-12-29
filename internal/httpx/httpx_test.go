package httpx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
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

func TestIPv4ClientStaysOnIPv4AndRefusesRedirects(t *testing.T) {
	client := NewIPv4Client(time.Second)
	// "localhost" may resolve to ::1 first; the server sees where we came from.
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.RemoteAddr, "[") {
			t.Errorf("connected from %s", r.RemoteAddr)
		}
		if r.URL.Path == "/away" {
			http.Redirect(w, r, "/", http.StatusTemporaryRedirect)
		}
	}))
	_ = srv.Listener.Close()
	srv.Listener = l
	srv.Start()
	defer srv.Close()
	_, port, err := net.SplitHostPort(l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Get("http://localhost:" + port)
	if err != nil {
		t.Fatal(err)
	}
	Close(resp.Body)
	if resp, err := client.Get(srv.URL + "/away"); !errors.Is(err, ErrRedirect) {
		if err == nil {
			Close(resp.Body)
		}
		t.Fatalf("redirect: %v", err)
	}
	// An IPv6 address has no IPv4 connection to offer.
	resp, err = client.Get("http://[::1]:" + port)
	if err == nil {
		Close(resp.Body)
		t.Fatal("connected over IPv6")
	}
}

func TestNotConnected(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	resp, err := NewIPv4Client(time.Second).Get("http://" + addr)
	if err == nil {
		Close(resp.Body)
	}
	if !NotConnected(err) || !NotConnected(StripURL(err)) || NotConnected(io.ErrUnexpectedEOF) || NotConnected(nil) {
		t.Fatalf("%v", err)
	}
}
