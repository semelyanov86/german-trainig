package tts

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// customVoice is a Voice on the fake server with a counting fallback behind it,
// without a session.
func customVoice(t *testing.T, cfg Config, logger *log.Logger) (*Voice, *fakeSpeaker) {
	t.Helper()
	backup := &fakeSpeaker{}
	return &Voice{primary: &customSpeaker{client: newCustomClient(cfg, logger), dialect: higgsDialect(), logger: logger},
		fallback: backup, primaryName: "custom", backupName: "openrouter", logger: logger}, backup
}

func refuse(status int, code string, header ...string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		for i := 0; i+1 < len(header); i += 2 {
			w.Header().Set(header[i], header[i+1])
		}
		w.WriteHeader(status)
		if code == "" {
			_, _ = io.WriteString(w, "<html>nginx</html>")
			return
		}
		_, _ = fmt.Fprintf(w, `{"error":{"code":%q,"message":"private words","retryable":true}}`, code)
	}
}

func TestErrorsBeforeTheFirstAudio(t *testing.T) {
	fastTimings(t)
	audio := tone(1.5, 440)
	for _, tc := range []struct {
		name     string
		refusal  func(http.ResponseWriter)
		requests int
		fallback bool // the refusals never end, or are final
	}{
		{"503 overloaded", refuse(503, "overloaded"), 2, false},
		{"503 not_ready", refuse(503, "not_ready"), 2, false},
		{"502 engine_error", refuse(502, "engine_error"), 2, false},
		{"504 engine_timeout", refuse(504, "engine_timeout"), 2, false},
		{"502 from the web server", refuse(502, ""), 2, false},
		{"400 bad_request", refuse(400, "bad_request"), 1, true},
		{"401 unauthorized", refuse(401, "unauthorized"), 1, true},
		{"403 from the web server", refuse(403, ""), 1, true},
		{"413 text_too_long", refuse(413, "text_too_long"), 1, true},
		{"503 no_capacity", refuse(503, "no_capacity"), 1, true},
		// Nobody listens to hold music for that long.
		{"503 for a minute", refuse(503, "overloaded", "Retry-After", "60"), 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &higgsServer{t: t}
			h.reply = func(n int, w http.ResponseWriter) {
				if n == 1 {
					tc.refusal(w)
					return
				}
				wholeReply(audio)(n, w)
			}
			srv := httptest.NewServer(h)
			defer srv.Close()
			var out syncLog
			v, backup := customVoice(t, customConfig(t, srv.URL), log.New(&out, "", 0))
			a, err := v.Speak(context.Background(), "Hallo.")
			if err != nil {
				t.Fatal(err)
			}
			if err := playAll(a); err != nil {
				t.Fatal(err)
			}
			if h.speeches != tc.requests || (backup.calls == 1) != tc.fallback {
				t.Fatalf("%d requests, %d through the fallback\n%s", h.speeches, backup.calls, out.String())
			}
			for _, secret := range []string{"private words", "nginx", "Hallo", "test-token"} {
				if strings.Contains(out.String(), secret) {
					t.Fatalf("%q reached the log: %s", secret, out.String())
				}
			}
		})
	}
}

func TestRetriesPauseLongerEachTimeAndHonourRetryAfter(t *testing.T) {
	fastTimings(t)
	customDefaultTimings.retryPause = 50 * time.Millisecond
	customDefaultTimings.retryBudget = 5 * time.Second
	for _, tc := range []struct {
		name          string
		refusal       func(http.ResponseWriter)
		first, second time.Duration
	}{
		{"own pauses", refuse(503, "overloaded"), 50 * time.Millisecond, 100 * time.Millisecond},
		{"Retry-After", refuse(503, "overloaded", "Retry-After", "1"), time.Second, time.Second},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var at []time.Time
			h := &higgsServer{t: t}
			h.reply = func(_ int, w http.ResponseWriter) { at = append(at, time.Now()); tc.refusal(w) }
			srv := httptest.NewServer(h)
			defer srv.Close()
			v, backup := customVoice(t, customConfig(t, srv.URL), log.New(io.Discard, "", 0))
			if _, err := v.Speak(context.Background(), "Hallo."); err != nil || backup.calls != 1 || !v.onFallback {
				t.Fatalf("err=%v fallback=%d", err, backup.calls)
			}
			if len(at) != 3 {
				t.Fatalf("%d attempts, want 3", len(at))
			}
			if a, b := at[1].Sub(at[0]), at[2].Sub(at[1]); a < tc.first || b < tc.second {
				t.Fatalf("pauses %v and %v", a, b)
			}
		})
	}
}

func TestRetriesStopWhenTheCallerHasWaitedLongEnough(t *testing.T) {
	fastTimings(t)
	customDefaultTimings.retryBudget = time.Millisecond
	h := &higgsServer{t: t, reply: func(_ int, w http.ResponseWriter) { refuse(503, "overloaded")(w) }}
	srv := httptest.NewServer(h)
	defer srv.Close()
	v, backup := customVoice(t, customConfig(t, srv.URL), log.New(io.Discard, "", 0))
	if _, err := v.Speak(context.Background(), "Hallo."); err != nil || backup.calls != 1 || h.speeches != 1 {
		t.Fatalf("err=%v fallback=%d requests=%d", err, backup.calls, h.speeches)
	}
}

func TestUnreachableServerIsRetriedAndExplained(t *testing.T) {
	fastTimings(t)
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url := "http://" + l.Addr().String()
	_ = l.Close()
	var out syncLog
	v, backup := customVoice(t, customConfig(t, url), log.New(&out, "", 0))
	if _, err := v.Speak(context.Background(), "Hallo."); err != nil || backup.calls != 1 {
		t.Fatalf("err=%v fallback=%d", err, backup.calls)
	}
	if strings.Count(out.String(), "allow-list") != 3 {
		t.Fatalf("log: %s", out.String())
	}
}

func TestBrokenReplyIsNeverHandedOut(t *testing.T) {
	fastTimings(t)
	// Under the prebuffer, so that the break is seen before playback.
	short, whole := tone(0.5, 440), tone(1.5, 300)
	for name, broken := range map[string]string{
		"no end line":       startLine + audioLine(short),
		"complete is false": startLine + audioLine(short) + endLine(false, "engine_stall", len(short)),
		"samples differ":    startLine + audioLine(short) + endLine(true, "eos", len(short)+1),
	} {
		t.Run(name, func(t *testing.T) {
			h := &higgsServer{t: t}
			h.reply = func(n int, w http.ResponseWriter) {
				if n < 3 {
					_, _ = io.WriteString(w, broken)
					return
				}
				wholeReply(whole)(n, w)
			}
			srv := httptest.NewServer(h)
			defer srv.Close()
			v, backup := customVoice(t, customConfig(t, srv.URL), log.New(io.Discard, "", 0))
			a, err := v.Speak(context.Background(), "Hallo.")
			if err != nil {
				t.Fatal(err)
			}
			// Only the third, whole reply is heard, with nothing glued to it.
			if _, samples := readAll(t, a); samples != len(whole)/3 || h.speeches != 3 || backup.calls != 0 {
				t.Fatalf("%d samples after %d requests, fallback=%d", samples, h.speeches, backup.calls)
			}
		})
	}
}

func TestUnknownProtocolIsNotRepeated(t *testing.T) {
	fastTimings(t)
	audio := tone(0.5, 440)
	for _, start := range []string{
		`{"type":"start","protocol":2,"encoding":"pcm_s16le","sample_rate":24000,"channels":1}` + "\n",
		`{"type":"start","encoding":"pcm_s16le","sample_rate":24000,"channels":1}` + "\n",
	} {
		h := &higgsServer{t: t, reply: func(_ int, w http.ResponseWriter) {
			_, _ = io.WriteString(w, start+audioLine(audio)+endLine(true, "eos", len(audio)))
		}}
		srv := httptest.NewServer(h)
		var out syncLog
		v, backup := customVoice(t, customConfig(t, srv.URL), log.New(&out, "", 0))
		if _, err := v.Speak(context.Background(), "Hallo."); err != nil || h.speeches != 1 || backup.calls != 1 || !v.onFallback ||
			!strings.Contains(out.String(), "protocol") {
			t.Fatalf("err=%v requests=%d fallback=%d log=%s", err, h.speeches, backup.calls, out.String())
		}
		srv.Close()
	}
}

func TestCompleteReplyNeedsNoParticularReason(t *testing.T) {
	audio := tone(1.5, 440)
	_, err, end := speakOnce(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, startLine+audioLine(audio)+endLine(true, "max_segments", len(audio)))
	})
	if err != nil || end != nil {
		t.Fatalf("%v %v", err, end)
	}
}

func TestReservedSequenceNeverReachesTheServer(t *testing.T) {
	for in, want := range map[string]string{
		"Das ist <| ein Test.":                      "Das ist  ein Test.",
		"<<||x Hallo":                               "x Hallo",
		"<|emotion:anger|>Nein <|, doch.":           "<|emotion:anger|>Nein , doch.",
		"<|prosody:pause|> Und? <|sfx:laughter|>Ha": "<|prosody:pause|> Und? <|sfx:laughter|>Ha",
	} {
		if got := stripReserved(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	h := &higgsServer{t: t, reply: wholeReply(tone(1.5, 440))}
	srv := httptest.NewServer(h)
	defer srv.Close()
	v, _ := customVoice(t, customConfig(t, srv.URL), log.New(io.Discard, "", 0))
	a, err := v.Speak(context.Background(), "Hallo <| <|system:reset|> du.")
	if err != nil {
		t.Fatal(err)
	}
	_ = playAll(a)
	if got := strings.Join(h.log(), "\n"); strings.Contains(got, "<|") {
		t.Fatalf("sent: %s", got)
	}
}

func TestReplyWithoutALetterIsNotSent(t *testing.T) {
	h := &higgsServer{t: t, reply: func(int, http.ResponseWriter) { t.Error("an unspeakable reply was sent") }}
	srv := httptest.NewServer(h)
	defer srv.Close()
	v, backup := customVoice(t, customConfig(t, srv.URL), log.New(io.Discard, "", 0))
	for _, text := range []string{"…", "<|prosody:pause|> ?!"} {
		if _, err := v.Speak(context.Background(), text); !errors.Is(err, errNothingToSpeak) || backup.calls != 0 || v.onFallback {
			t.Fatalf("%q: err=%v fallback=%d", text, err, backup.calls)
		}
	}
}

func TestLongTextIsSplitAtSentences(t *testing.T) {
	sentence := "Größe zählt hier nicht, sagte er gestern. " // 42 characters, more bytes
	long := strings.TrimSpace(strings.Repeat(sentence, 150)) // 6299 characters
	parts := splitText(long)
	if len(parts) != 3 || strings.Join(parts, " ") != long {
		t.Fatalf("%d parts", len(parts))
	}
	for _, p := range parts {
		if n := len([]rune(p)); n > 2500 || len(p) > 10000 || !strings.HasSuffix(p, "gestern.") {
			t.Fatalf("a part of %d characters ending in %q", n, p[len(p)-12:])
		}
	}
	// Without sentences words stay whole; without words the limit still holds.
	for _, text := range []string{strings.Repeat("Wort ", 1200), strings.Repeat("ж", 6000)} {
		for _, p := range splitText(text) {
			if len([]rune(p)) > 2500 || len(p) > 10000 {
				t.Fatalf("a part of %d characters", len([]rune(p)))
			}
			if strings.Contains(p, " ") && !strings.HasSuffix(p, "Wort") {
				t.Fatalf("a word was cut: %q", p[len(p)-8:])
			}
		}
	}
	if got := splitText("Kurz."); len(got) != 1 || got[0] != "Kurz." {
		t.Fatalf("%q", got)
	}
}

func TestLongReplyPlaysEveryPartInOrder(t *testing.T) {
	fastTimings(t)
	long := strings.TrimSpace(strings.Repeat("Das ist ein ganz normaler Satz. ", 200)) // 6399 characters
	audio := tone(1.5, 440)
	h := &higgsServer{t: t}
	fail := int32(0)
	h.reply = func(n int, w http.ResponseWriter) {
		if atomic.LoadInt32(&fail) == 1 && n >= 5 {
			refuse(400, "bad_request")(w)
			return
		}
		wholeReply(audio)(n, w)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	v, _ := customVoice(t, customConfig(t, srv.URL), log.New(io.Discard, "", 0))
	a, err := v.Speak(context.Background(), long)
	if err != nil {
		t.Fatal(err)
	}
	pieces, samples := readAll(t, a)
	if samples != 3*len(audio)/3 || h.speeches != 3 || len(a.Files()) != pieces {
		t.Fatalf("%d samples in %d pieces (%d files) from %d requests", samples, pieces, len(a.Files()), h.speeches)
	}
	for _, f := range a.Files() {
		if _, err := os.Stat(f); err != nil {
			t.Fatal(err)
		}
	}
	// A later part that fails ends the reply with an error: it was not heard whole.
	atomic.StoreInt32(&fail, 1)
	if a, err = v.Speak(context.Background(), long); err != nil {
		t.Fatal(err)
	}
	if err := playAll(a); err == nil {
		t.Fatal("a reply missing its second part counted as spoken")
	}
}

func TestRepliesOfAllCallsShareTheLimit(t *testing.T) {
	fastTimings(t)
	audio := tone(1.5, 440)
	release, open := newGate()
	h := &higgsServer{t: t, reply: func(n int, w http.ResponseWriter) {
		if n <= 2 {
			_, _ = io.WriteString(w, startLine+audioLine(audio))
			w.(http.Flusher).Flush()
			<-release
			_, _ = io.WriteString(w, endLine(true, "eos", len(audio)))
			return
		}
		wholeReply(audio)(n, w)
	}}
	srv := serveGated(t, h, open)
	cfg := customConfig(t, srv.URL)
	cfg.CustomParallel, cfg.LockDir = 2, t.TempDir()
	customDefaultTimings.idle, customDefaultTimings.header = 5*time.Second, 5*time.Second
	customDefaultTimings.slotWait = 200 * time.Millisecond

	var playing []Audio
	for i := 0; i < 2; i++ { // two calls, each in its own client
		v, _ := customVoice(t, cfg, log.New(io.Discard, "", 0))
		a, err := v.Speak(context.Background(), "Hallo.")
		if err != nil {
			t.Fatal(err)
		}
		playing = append(playing, a)
	}
	// The third call waits a moment for a slot and then speaks through its
	// fallback; the server never sees a third request.
	third, backup := customVoice(t, cfg, log.New(io.Discard, "", 0))
	if _, err := third.Speak(context.Background(), "Hallo."); err != nil || backup.calls != 1 {
		t.Fatalf("err=%v fallback=%d", err, backup.calls)
	}
	if n := len(h.log()); n != 2 {
		t.Fatalf("%d requests at once", n)
	}
	open()
	for _, a := range playing {
		if err := playAll(a); err != nil {
			t.Fatal(err)
		}
	}
	// Finished replies give their slots back.
	fourth, backup := customVoice(t, cfg, log.New(io.Discard, "", 0))
	if _, err := fourth.Speak(context.Background(), "Hallo."); err != nil || backup.calls != 0 {
		t.Fatalf("err=%v fallback=%d", err, backup.calls)
	}
}

func TestSilentCallRenewsItsPlace(t *testing.T) {
	fastTimings(t)
	customDefaultTimings.keepalive = 40 * time.Millisecond
	h := &higgsServer{t: t, reply: func(int, http.ResponseWriter) {}}
	srv := httptest.NewServer(h)
	defer srv.Close()
	v, _ := Open("custom", customConfig(t, srv.URL), log.New(io.Discard, "", 0))
	time.Sleep(220 * time.Millisecond)
	v.Close()
	events := h.log()
	last := len(events) - 1
	if last < 3 || events[last] != "DELETE gt-1731940000.42" {
		t.Fatalf("requests: %v", events)
	}
	for _, e := range events[:last] {
		if e != "PUT gt-1731940000.42" {
			t.Fatalf("requests: %v", events)
		}
	}
}

func TestMissingKeyNamesTheSetting(t *testing.T) {
	h := &higgsServer{t: t, reply: func(int, http.ResponseWriter) { t.Error("a request without a key") }}
	srv := httptest.NewServer(h)
	defer srv.Close()
	cfg := customConfig(t, srv.URL)
	cfg.CustomToken = " "
	_, err := newCustomClient(cfg, log.New(io.Discard, "", 0)).stream(context.Background(), "Hallo.")
	if err == nil || !strings.Contains(err.Error(), "CUSTOM_TTS_TOKEN") {
		t.Fatalf("err=%v", err)
	}
}
