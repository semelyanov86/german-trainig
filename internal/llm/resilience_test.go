package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func testProvider(t *testing.T, engine string, handler http.HandlerFunc, attempts int, fallbacks ...string) (*openAIChatProvider, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var models []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		models = append(models, string(body))
		mu.Unlock()
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	p := New(Spec{
		Engine: engine, Model: "vendor/primary:free", FallbackModels: fallbacks,
		OpenRouterAPIKey: "router-key", PolzaAPIKey: "polza-key", OpenAIAPIKey: "openai-key",
		Retry: RetryPolicy{Attempts: attempts, BaseDelay: time.Millisecond, MaxDelay: 5 * time.Millisecond, Timeout: 2 * time.Second},
	}, log.New(io.Discard, "", 0)).(*openAIChatProvider)
	p.backend.endpoint = server.URL
	return p, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), models...)
	}
}

const okReply = `{"choices":[{"message":{"content":"Antwort"},"finish_reason":"stop"}]}`

func TestRetryMatrix(t *testing.T) {
	for _, tc := range []struct {
		status       int
		wantAttempts int
	}{
		{http.StatusUnauthorized, 1},
		{http.StatusPaymentRequired, 1},
		{http.StatusForbidden, 1},
		{http.StatusRequestTimeout, 3},
		{http.StatusTooManyRequests, 3},
		{http.StatusInternalServerError, 3},
		{http.StatusServiceUnavailable, 3},
	} {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			p, requests := testProvider(t, EngineOpenRouter, func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, `{"error":{"message":"upstream says no"}}`, tc.status)
			}, 3)
			_, err := p.Complete(context.Background(), "", []Message{{Role: RoleUser, Content: "Hallo"}})
			var apiErr *apiError
			if !errors.As(err, &apiErr) || apiErr.status != tc.status {
				t.Fatalf("status lost from the error chain: %v", err)
			}
			if len(requests()) != tc.wantAttempts {
				t.Fatalf("%d attempts, want %d", len(requests()), tc.wantAttempts)
			}
		})
	}
}

func TestTransientFailureThenSuccess(t *testing.T) {
	calls := 0
	p, _ := testProvider(t, EnginePolza, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		_, _ = io.WriteString(w, okReply)
	}, 2)
	start := time.Now()
	got, err := p.Complete(context.Background(), "", []Message{{Role: RoleUser, Content: "Hallo"}})
	if err != nil || got != "Antwort" {
		t.Fatalf("got %q %v", got, err)
	}
	// Retry-After asked for 1s; MaxDelay caps it at 5ms for a live caller.
	if took := time.Since(start); took > time.Second {
		t.Fatalf("Retry-After not clamped: %v", took)
	}
}

func TestRetryAfterIsClampedAndParsed(t *testing.T) {
	p := &openAIChatProvider{retry: RetryPolicy{BaseDelay: 100 * time.Millisecond, MaxDelay: 2 * time.Second}}
	for _, tc := range []struct {
		header string
		want   time.Duration
	}{{"", 100 * time.Millisecond}, {"1", time.Second}, {"60", 2 * time.Second}, {"-5", 100 * time.Millisecond}, {"Wed, 21 Oct 2026 07:28:00 GMT", 100 * time.Millisecond}} {
		if got := p.backoff(1, &apiError{retryAfter: parseRetryAfter(tc.header)}); got != tc.want {
			t.Errorf("Retry-After %q: %v, want %v", tc.header, got, tc.want)
		}
	}
}

func TestCancelDuringRequestAndBetweenRetries(t *testing.T) {
	t.Run("between retries", func(t *testing.T) {
		p, requests := testProvider(t, EngineOpenRouter, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "busy", http.StatusServiceUnavailable)
		}, 3)
		p.retry.BaseDelay, p.retry.MaxDelay = 10*time.Second, 10*time.Second
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := p.Complete(ctx, "", []Message{{Role: RoleUser, Content: "Hallo"}})
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second || len(requests()) != 1 {
			t.Fatalf("err=%v after %v, %d requests", err, time.Since(start), len(requests()))
		}
	})
	t.Run("during the request", func(t *testing.T) {
		release := make(chan struct{})
		var once sync.Once
		stop := func() { once.Do(func() { close(release) }) }
		t.Cleanup(stop)
		p, requests := testProvider(t, EngineOpenRouter, func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}, 3)
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(50*time.Millisecond, cancel)
		_, err := p.Complete(ctx, "", []Message{{Role: RoleUser, Content: "Hallo"}})
		stop()
		if !errors.Is(err, context.Canceled) || len(requests()) != 1 {
			t.Fatalf("cancelled request retried or misreported: %v, %d requests", err, len(requests()))
		}
	})
}

func TestTruncatedReplyIsAFailure(t *testing.T) {
	p, requests := testProvider(t, EngineOpenAI, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"Das ist der Anfang von"},"finish_reason":"length"}],"usage":{"total_tokens":300}}`)
	}, 3)
	got, err := p.Complete(context.Background(), "", []Message{{Role: RoleUser, Content: "Hallo"}})
	if !errors.Is(err, ErrTruncated) || got != "" || len(requests()) != 1 {
		t.Fatalf("truncated reply: %q %v after %d requests", got, err, len(requests()))
	}
	if strings.Contains(err.Error(), "Anfang") {
		t.Fatal("reply text leaked into the error")
	}
}

func TestReplyTextStaysOutOfErrors(t *testing.T) {
	for name, body := range map[string]string{
		"unparsable": `{"choices":[{"message":{"content":"Geheimnis"`,
		"empty":      `{"choices":[{"message":{"content":"  "},"finish_reason":"stop"}],"note":"Geheimnis"}`,
		"no choices": `{"choices":[],"note":"Geheimnis"}`,
	} {
		p, _ := testProvider(t, EnginePolza, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, body) }, 1)
		_, err := p.Complete(context.Background(), "", []Message{{Role: RoleUser, Content: "Hallo"}})
		if err == nil || strings.Contains(err.Error(), "Geheimnis") {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestInvalidModelIDKeepsSuffixes(t *testing.T) {
	configured := []string{"vendor/primary:free", "google/model:nitro", "model:nitro"}
	for _, tc := range []struct {
		body, want string
		ok         bool
	}{
		{`{"error":{"message":"google/model:nitro is not a valid model ID","code":400}}`, "google/model:nitro", true},
		{`{"error":{"message":"model:nitro is not a valid model ID"}}`, "model:nitro", true},
		{`{"error":{"message":"other/google/model:nitro is not a valid model ID"}}`, "", true},
		{`plain "vendor/primary:free is not a valid model ID"`, "vendor/primary:free", true},
		{`{"error":{"message":"rate limited"}}`, "", false},
	} {
		got, ok := (&apiError{status: http.StatusBadRequest, body: tc.body}).invalidModelID(configured)
		if got != tc.want || ok != tc.ok {
			t.Errorf("%s: got %q,%v want %q,%v", tc.body, got, ok, tc.want, tc.ok)
		}
	}
}

func TestRejectedSuffixedFallbackIsPrunedAlone(t *testing.T) {
	calls := 0
	p, requests := testProvider(t, EngineOpenRouter, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			http.Error(w, `{"error":{"message":"google/typo:free is not a valid model ID","code":400}}`, http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, okReply)
	}, 1, "google/typo:free", "google/good:nitro")
	if got, err := p.Complete(context.Background(), "", []Message{{Role: RoleUser, Content: "Hallo"}}); err != nil || got != "Antwort" {
		t.Fatalf("got %q %v", got, err)
	}
	if len(p.fallbackModels) != 1 || p.fallbackModels[0] != "google/good:nitro" || !strings.Contains(requests()[1], `"models":["vendor/primary:free","google/good:nitro"]`) {
		t.Fatalf("chain=%v second request=%s", p.fallbackModels, requests()[1])
	}
}

func TestPrimaryModelRejectionFailsFast(t *testing.T) {
	p, requests := testProvider(t, EngineOpenRouter, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"message":"vendor/primary:free is not a valid model ID"}}`, http.StatusBadRequest)
	}, 3, "google/good")
	if _, err := p.Complete(context.Background(), "", nil); err == nil || len(requests()) != 1 {
		t.Fatalf("bad primary: %v after %d requests", err, len(requests()))
	}
}

func TestRedirectsAreRefused(t *testing.T) {
	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		leaked := false
		elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			leaked = true
			_, _ = io.WriteString(w, okReply)
		}))
		// Three attempts allowed: a refusal is final, the endpoint is
		// asked once.
		p, requests := testProvider(t, EngineOpenRouter, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, elsewhere.URL, status)
		}, 3)
		_, err := p.Complete(context.Background(), "", []Message{{Role: RoleUser, Content: "Transkript"}})
		elsewhere.Close()
		if err == nil || leaked || len(requests()) != 1 {
			t.Fatalf("HTTP %d followed or retried: err=%v leaked=%v requests=%d", status, err, leaked, len(requests()))
		}
	}
}

func TestOversizedReplyIsRejected(t *testing.T) {
	p, _ := testProvider(t, EnginePolza, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"`)
		chunk := strings.Repeat("a", 1<<20)
		for i := 0; i < 9; i++ {
			_, _ = io.WriteString(w, chunk)
		}
		_, _ = io.WriteString(w, `"}}]}`)
	}, 3)
	if _, err := p.Complete(context.Background(), "", nil); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversized reply: %v", err)
	}
}

func TestUnknownEngineIsRefused(t *testing.T) {
	if KnownEngine("polzaa") || !KnownEngine("") || !KnownEngine(EngineCodex) {
		t.Fatal("engine names")
	}
	p := New(Spec{Engine: "polzaa"}, log.New(io.Discard, "", 0))
	if _, err := p.Complete(context.Background(), "", nil); err == nil || !strings.Contains(err.Error(), "unknown LLM engine") {
		t.Fatalf("typo routed to a provider: %v", err)
	}
	if _, ok := New(Spec{}, log.New(io.Discard, "", 0)).(*openAIChatProvider); !ok {
		t.Fatal("empty engine lost its polza default")
	}
}

// fakeSudo installs a sudo that records its arguments and stdin and prints
// the given Claude event stream.
func fakeSudo(t *testing.T, stream string) string {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"" + dir + "/args\"\ncat > \"" + dir + "/input\"\ncat \"" + dir + "/output\"\n"
	if err := os.WriteFile(filepath.Join(dir, "sudo"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "output"), []byte(stream), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	return dir
}

func TestClaudeReadsTheConversationFromStdin(t *testing.T) {
	dir := fakeSudo(t, `{"type":"assistant","message":{"content":[{"type":"text","text":"Bericht"}]}}
{"type":"result","subtype":"success","is_error":false}
`)
	p := New(Spec{Engine: EngineClaude, ClaudeBin: "/test/claude", ClaudeModel: "sonnet", Retry: RetryPolicy{Timeout: 5 * time.Second}}, log.New(io.Discard, "", 0))
	got, err := p.Complete(context.Background(), "System", []Message{{Role: RoleUser, Content: "privates Transkript"}})
	if err != nil || got != "Bericht" {
		t.Fatalf("got %q %v", got, err)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	input, _ := os.ReadFile(filepath.Join(dir, "input"))
	if strings.Contains(string(args), "privates Transkript") || string(input) != "privates Transkript" {
		t.Fatalf("transcript in argv or missing from stdin: args=%q input=%q", args, input)
	}
	if !strings.Contains(string(args), "-n\n-u\nsergey\n-H\n/test/claude\n-p\n") {
		t.Fatalf("sudo invocation changed: %q", args)
	}
}

func TestClaudeStreamMustFinish(t *testing.T) {
	c := newClaude(Spec{}, log.New(io.Discard, "", 0))
	for name, stream := range map[string]string{
		"no result":       `{"type":"assistant","message":{"content":[{"type":"text","text":"Anfang"}]}}`,
		"error result":    `{"type":"assistant","message":{"content":[{"type":"text","text":"x"}]}}` + "\n" + `{"type":"result","is_error":true}`,
		"max turns":       `{"type":"assistant","message":{"content":[{"type":"text","text":"x"}]}}` + "\n" + `{"type":"result","subtype":"error_max_turns","is_error":false}`,
		"result, no text": `{"type":"result","subtype":"success"}`,
	} {
		if got, err := c.parseStream([]byte(stream)); err == nil || got != "" {
			t.Errorf("%s accepted: %q", name, got)
		}
	}
	stitched := `{"type":"assistant","message":{"content":[{"type":"text","text":"Erster Teil."}]}}
{"type":"assistant","message":{"content":[{"type":"text","text":"Zweiter Teil."}]}}
{"type":"result","subtype":"success"}`
	if got, err := c.parseStream([]byte(stitched)); err != nil || got != "Erster Teil.\nZweiter Teil." {
		t.Fatalf("stitching broke: %q %v", got, err)
	}
}

// A 401 whose body breaks off is still a permanent 401: the status decides,
// and the log says the detail is incomplete.
func TestBrokenErrorBodyKeepsAPermanentStatus(t *testing.T) {
	for _, engine := range []string{EngineOpenRouter, EngineOpenAI} {
		p, requests := testProvider(t, engine, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "1000")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "partial")
		}, 3)
		_, err := p.Complete(context.Background(), "system", []Message{{Role: "user", Content: "Hallo"}})
		var api *apiError
		if !errors.As(err, &api) || api.status != 401 || !strings.Contains(err.Error(), "error body unreadable") || len(requests()) != 1 {
			t.Fatalf("%s: err=%v requests=%d", engine, err, len(requests()))
		}
	}
}
