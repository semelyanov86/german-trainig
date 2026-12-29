package tts

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

var fast = customTimings{header: 300 * time.Millisecond, idle: 300 * time.Millisecond, total: 5 * time.Second,
	endGrace: 300 * time.Millisecond, errorBody: 300 * time.Millisecond,
	retryPause: 5 * time.Millisecond, retryAfterMax: 3 * time.Second, retryBudget: 3 * time.Second,
	slotWait: 3 * time.Second, keepalive: time.Minute}

// fastTimings shortens the stream timers of the clients one test creates.
// Only clients built afterwards, in the test's own goroutine, read the
// defaults: a stream another test left running keeps its own copy.
func fastTimings(t *testing.T) {
	t.Helper()
	saved := customDefaultTimings
	customDefaultTimings = fast
	t.Cleanup(func() { customDefaultTimings = saved })
}

// minuteClock is a stream clock that never fires during a test.
func minuteClock() *streamClock {
	return newStreamClock(func() {}, customTimings{header: time.Minute, idle: time.Minute, total: time.Minute})
}

// speakOnce streams one reply from a fake server through a client without a
// session and returns the error of the first Speak and of the reply's end.
func speakOnce(t *testing.T, reply func(w http.ResponseWriter, r *http.Request)) (Audio, error, error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(reply))
	t.Cleanup(srv.Close)
	client := newCustomClient(customConfig(t, srv.URL), log.New(io.Discard, "", 0))
	a, err := client.stream(context.Background(), "Hallo.")
	if err != nil {
		return a, err, nil
	}
	t.Cleanup(a.Stop)
	for {
		path, end := a.Next()
		if path == "" {
			return a, nil, end
		}
	}
}

func codeOf(err error) string {
	var failure *customError
	if errors.As(err, &failure) {
		return failure.code + "|" + failure.msg
	}
	if err == nil {
		return ""
	}
	return "other|" + err.Error()
}

func TestStalledAndCorruptStreams(t *testing.T) {
	fastTimings(t)
	second := tone(1.2, 440)
	for _, tc := range []struct {
		name  string
		reply func(w http.ResponseWriter, r *http.Request)
		want  string
	}{
		{"no audio after the headers", func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, startLine)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}, "stalled|"},
		{"blank lines are not audio", func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, startLine)
			for i := 0; i < 40; i++ {
				_, _ = io.WriteString(w, "\n")
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
					return
				case <-time.After(50 * time.Millisecond):
				}
			}
		}, "stalled|"},
		{"stall after the first second", func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, startLine+audioLine(second))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}, "stalled|"},
		{"invalid line", func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, startLine+"{not json\n")
		}, "|invalid stream line"},
		{"odd PCM", func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, startLine+`{"type":"audio","pcm":"AAEC"}`+"\n")
		}, "|odd PCM length"},
		{"audio before start", func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, audioLine(second))
		}, "|audio before the start line"},
		{"second start", func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, startLine+audioLine(second[:6000])+startLine+audioLine(second[6000:]))
		}, "|second start line"},
		{"unsupported rate", func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"type":"start","protocol":1,"encoding":"pcm_s16le","sample_rate":800000,"channels":1}`+"\n")
		}, "|unsupported sample rate 800000"},
		{"hostile encoding", func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"type":"start","protocol":1,"encoding":"secret text","sample_rate":24000,"channels":1}`+"\n")
		}, "|unsupported audio unknown/1 channels"},
		{"end without start", func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, endLine(true, "eos", 0))
		}, "|end line without a start line"},
		// The count of the first end line matches, but audio follows it: the
		// reply did not arrive as the server described it.
		{"audio after the end line", func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, startLine+audioLine(second)+endLine(true, "eos", len(second))+audioLine(second[:2400]))
		}, "|data after the end line"},
		{"an event hidden behind padding", func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, startLine+audioLine(second)+endLine(true, "eos", len(second))+
				strings.Repeat("\n", customMaxLine+1)+audioLine(second[:2400]))
		}, "|data after the end line"},
		{"a body cut short after the end line", func(w http.ResponseWriter, r *http.Request) {
			body := startLine + audioLine(second) + endLine(true, "eos", len(second))
			w.Header().Set("Content-Length", strconv.Itoa(len(body)+100))
			_, _ = io.WriteString(w, body)
		}, "read_error|"},
		{"a compressed body whose checksum fails", func(w http.ResponseWriter, r *http.Request) {
			var z bytes.Buffer
			gz := gzip.NewWriter(&z)
			_, _ = io.WriteString(gz, startLine+audioLine(second)+endLine(true, "eos", len(second)))
			_ = gz.Close()
			corrupt := z.Bytes()
			corrupt[len(corrupt)-8] ^= 0xff // the CRC-32 of the trailer
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(corrupt)
		}, "read_error|"},
		{"second end line on an open stream", func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, startLine+audioLine(second)+endLine(true, "eos", len(second))+endLine(true, "eos", len(second)))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}, "|data after the end line"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			_, speakErr, endErr := speakOnce(t, tc.reply)
			err := speakErr
			if err == nil {
				err = endErr
			}
			if got := codeOf(err); !strings.HasPrefix(got, tc.want) {
				t.Fatalf("got %q, want prefix %q", got, tc.want)
			}
			if took := time.Since(start); took > 3*time.Second {
				t.Fatalf("detected after %v", took)
			}
		})
	}
}

func TestErrorBodyIsReadWithinItsBudget(t *testing.T) {
	fastTimings(t)
	start := time.Now()
	_, err, _ := speakOnce(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	// The status survives a body that never comes; the code names the cause.
	var failure *customError
	if !errors.As(err, &failure) || failure.status != 503 || failure.code != "unreadable_error" || time.Since(start) > 2*time.Second {
		t.Fatalf("err=%v after %v", err, time.Since(start))
	}
}

func TestCompleteReplyIsNotHeldByAnOpenConnection(t *testing.T) {
	fastTimings(t)
	audio := tone(1.5, 440)
	start := time.Now()
	_, err, end := speakOnce(t, func(w http.ResponseWriter, r *http.Request) {
		wholeReply(audio)(1, w)
		w.(http.Flusher).Flush()
		<-r.Context().Done() // the server never closes the stream
	})
	if err != nil || end != nil {
		t.Fatalf("complete reply failed: %v %v", err, end)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("waited %v for the server to close", took)
	}
}

func TestNewDecimatorRejectsUnsafeRates(t *testing.T) {
	for _, rate := range []int{0, -8000, 22050, 44100, 56000, 96000, 800000} {
		if _, err := newDecimator(rate); err == nil {
			t.Errorf("rate %d accepted", rate)
		}
	}
	for rate := range customRates {
		d, err := newDecimator(rate)
		if err != nil {
			t.Fatalf("rate %d: %v", rate, err)
		}
		out := d.push(make([]int16, rate/10))
		out = append(out, d.flush()...)
		if len(out) != phoneRate/10 {
			t.Fatalf("rate %d: %d samples out", rate, len(out))
		}
	}
}

// testLive builds a liveAudio fed by the test instead of a server.
func testLive(t *testing.T, maxQueued int) *liveAudio {
	ctx, cancel := context.WithCancel(context.Background())
	a := &liveAudio{ctx: ctx, base: t.TempDir() + "/tts", cancel: cancel, maxQueued: maxQueued,
		clock: newStreamClock(cancel, fast)}
	a.cond = sync.NewCond(&a.mu)
	t.Cleanup(a.clock.stop)
	t.Cleanup(cancel)
	return a
}

// A short first batch followed by one as large as the whole queue must not
// leave the producer waiting for room while playback waits for the
// prebuffer: the batch goes in as far as there is room.
func TestALargeBatchAfterAShortOneStillStartsPlayback(t *testing.T) {
	fastTimings(t)
	a := testLive(t, customMaxQueued)
	produced := make(chan error, 1)
	go func() {
		if err := a.add(make([]int16, 1000)); err != nil {
			produced <- err
			return
		}
		produced <- a.add(make([]int16, customMaxQueued))
	}()
	ready := make(chan error, 1)
	go func() { ready <- a.waitReady() }()
	select {
	case err := <-ready:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("playback never became ready: producer and consumer wait on each other")
	}
	// The queue holds exactly its limit; the rest goes in as it plays.
	a.mu.Lock()
	queued := len(a.pcm)
	a.mu.Unlock()
	if queued > customMaxQueued {
		t.Fatalf("queue grew to %d samples, limit %d", queued, customMaxQueued)
	}
	if _, err := a.Next(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-produced:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the producer did not go on once a piece was taken")
	}
}

// Cancelling the request releases a producer waiting on a full queue, even
// though the paused clock will never fire.
func TestCancelReleasesAProducerOnAFullQueue(t *testing.T) {
	fastTimings(t)
	for i := 0; i < 20; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		a := &liveAudio{ctx: ctx, base: t.TempDir() + "/tts", cancel: cancel, maxQueued: 4000,
			clock: newStreamClock(cancel, fast)}
		a.cond = sync.NewCond(&a.mu)
		a.watch()
		if err := a.add(make([]int16, 4000)); err != nil {
			t.Fatal(err)
		}
		blocked := make(chan error, 1)
		go func() { blocked <- a.add(make([]int16, 4000)) }()
		time.Sleep(5 * time.Millisecond)
		cancel()
		select {
		case err := <-blocked:
			if got := codeOf(err); got != "read_error|stream cancelled" {
				t.Fatalf("producer woke with %q", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("producer still blocked after the request was cancelled")
		}
		a.clock.stop()
	}
}

func TestSlowCallerHoldsTheQueueAtItsLimit(t *testing.T) {
	fastTimings(t)
	const limit, batch = 8000, 2000
	a := testLive(t, limit)
	peak := 0
	var peakMu sync.Mutex
	produced := make(chan error, 1)
	go func() {
		for i := 0; i < 40; i++ { // 10s of audio
			a.clock.heard()
			if err := a.add(make([]int16, batch)); err != nil {
				produced <- err
				return
			}
			a.mu.Lock()
			peakMu.Lock()
			if len(a.pcm) > peak {
				peak = len(a.pcm)
			}
			peakMu.Unlock()
			a.mu.Unlock()
		}
		a.clock.stop() // as produce's caller does once the stream ends
		a.finish(nil)
		produced <- nil
	}()
	total := 0
	for {
		path, err := a.Next()
		if err != nil {
			t.Fatal(err)
		}
		if path == "" {
			break
		}
		info, _ := os.Stat(path)
		total += int(info.Size()) / 2
		// Slower than the idle timeout: a paused reader must not stall.
		time.Sleep(fast.idle + 100*time.Millisecond)
		if total > 40*batch {
			t.Fatal("more audio out than in")
		}
	}
	if err := <-produced; err != nil {
		t.Fatalf("producer: %v", err)
	}
	// The queue reached the limit (the producer waited) and never passed it,
	// and the waits did not count as a stall.
	if total != 40*batch || peak > limit || peak <= limit-batch || a.clock.reason() != "" {
		t.Fatalf("total=%d peak=%d limit=%d clock=%q", total, peak, limit, a.clock.reason())
	}
}

func TestStopReleasesABlockedProducerAndConsumer(t *testing.T) {
	for i := 0; i < 20; i++ {
		a := testLive(t, 4000)
		if err := a.add(make([]int16, 4000)); err != nil {
			t.Fatal(err)
		}
		blocked := make(chan error, 1)
		go func() { blocked <- a.add(make([]int16, 4000)) }()
		consumer := make(chan error, 1)
		b := testLive(t, 4000) // a consumer waiting for audio that never comes
		go func() { _, err := b.Next(); consumer <- err }()
		time.Sleep(10 * time.Millisecond)
		a.Stop()
		b.Stop()
		for name, ch := range map[string]chan error{"producer": blocked, "consumer": consumer} {
			select {
			case err := <-ch:
				if !errors.Is(err, errStopped) {
					t.Fatalf("%s woke with %v", name, err)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("%s still blocked after Stop", name)
			}
		}
		if path, err := a.Next(); path != "" || !errors.Is(err, errStopped) {
			t.Fatalf("stopped reply reads as finished: %q %v", path, err)
		}
	}
}

func TestSessionIsReleasedExactlyOnce(t *testing.T) {
	h := &higgsServer{t: t, reply: func(int, http.ResponseWriter) {}}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	client := newCustomClient(customConfig(t, srv.URL), log.New(io.Discard, "", 0))
	s, err := client.openSession("gt-1.1")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); s.close() }()
	}
	wg.Wait()
	if got := strings.Count(strings.Join(h.log(), "\n"), "DELETE"); got != 1 {
		t.Fatalf("%d DELETEs", got)
	}
}

func TestPermanentFallbackReleasesThePlaceDuringTheCall(t *testing.T) {
	h := &higgsServer{t: t, reply: func(_ int, w http.ResponseWriter) {
		w.WriteHeader(503)
		_, _ = io.WriteString(w, `{"error":{"code":"engine_unavailable"}}`)
	}}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	cfg := customConfig(t, srv.URL)
	logger := log.New(io.Discard, "", 0)
	client := newCustomClient(cfg, logger)
	session, err := client.openSession(sessionID(cfg))
	if err != nil {
		t.Fatal(err)
	}
	client.session = session
	backup := &fakeSpeaker{}
	v := &Voice{primary: &customSpeaker{client: client, dialect: higgsDialect(), logger: logger}, fallback: backup,
		primaryName: "custom", backupName: "openrouter", logger: logger, session: session}
	if _, err := v.Speak(context.Background(), "Hallo."); err != nil || !v.onFallback {
		t.Fatalf("no switch: %v", err)
	}
	v.releasing.Wait()
	if got := strings.Count(strings.Join(h.log(), "\n"), "DELETE"); got != 1 {
		t.Fatalf("place not given back at the switch: %v", h.log())
	}
	v.Close()
	v.Close()
	if got := strings.Count(strings.Join(h.log(), "\n"), "DELETE"); got != 1 {
		t.Fatalf("place given back twice: %v", h.log())
	}
}

// scriptedSpeaker breaks the replies it is told to, once each.
type scriptedSpeaker struct {
	breaks map[string]int
	// steps scripts one text attempt by attempt: "break" (mid-playback),
	// "reject" (400, the fallback says it), "ok".
	steps map[string][]string
}

func (s *scriptedSpeaker) speak(_ context.Context, text string) (Audio, error) {
	if steps := s.steps[text]; len(steps) > 0 {
		s.steps[text] = steps[1:]
		switch steps[0] {
		case "break":
			return &brokenAudio{err: &customError{code: "engine_error", broke: true}}, nil
		case "reject":
			return &fileAudio{}, &customError{status: 400, code: "unsupported_tag", phrase: true}
		}
		return &fileAudio{path: "ok.sln"}, nil
	}
	if s.breaks[text] > 0 {
		s.breaks[text]--
		return &brokenAudio{err: &customError{code: "engine_error", broke: true}}, nil
	}
	return &fileAudio{path: "ok.sln"}, nil
}

func playAll(a Audio) error {
	for {
		path, err := a.Next()
		if path == "" {
			return err
		}
	}
}

// The audited sequence: a reply breaks, its repeat is rejected as a phrase
// and the fallback says it. That reply is over: the first break of the next
// one, or of the same fixed line asked for again later, gets its repeat on
// the primary voice.
func TestAReplyHandedToTheFallbackTakesItsBreakCountAlong(t *testing.T) {
	backup := &fakeSpeaker{}
	primary := &scriptedSpeaker{steps: map[string][]string{"GLITCH": {"break", "reject", "break", "ok"}, "Zwei.": {"break", "ok"}}}
	v := &Voice{primary: primary, fallback: backup, primaryName: "custom", backupName: "openrouter", logger: log.New(io.Discard, "", 0)}
	speak := func(text string) error {
		a, err := v.Speak(context.Background(), text)
		if err != nil {
			t.Fatal(err)
		}
		return playAll(a)
	}
	// GLITCH breaks, its repeat is rejected and the fallback says it.
	if speak("GLITCH") == nil || speak("GLITCH") != nil || backup.calls != 1 {
		t.Fatalf("script: backup=%d", backup.calls)
	}
	// The same fixed line later: one break, then its repeat on the primary.
	if speak("GLITCH") == nil || speak("GLITCH") != nil || backup.calls != 1 || v.onFallback {
		t.Fatalf("a later GLITCH inherited the old break: backup=%d fallback=%v", backup.calls, v.onFallback)
	}
	// Another reply: the same.
	if speak("Zwei.") == nil || speak("Zwei.") != nil || backup.calls != 1 || v.onFallback {
		t.Fatalf("the next reply inherited a break: backup=%d fallback=%v", backup.calls, v.onFallback)
	}
}

func TestBreaksOfDifferentRepliesDoNotAddUp(t *testing.T) {
	backup := &fakeSpeaker{}
	primary := &scriptedSpeaker{breaks: map[string]int{"Eins.": 1, "Zwei.": 1, "Drei.": 2}}
	v := &Voice{primary: primary, fallback: backup, primaryName: "custom", backupName: "openrouter", logger: log.New(io.Discard, "", 0)}
	speak := func(text string) error {
		a, err := v.Speak(context.Background(), text)
		if err != nil {
			t.Fatal(err)
		}
		return playAll(a)
	}
	// "Eins." breaks, is repeated and plays; "Zwei." breaks once: two breaks
	// in a row, but of two replies.
	if speak("Eins.") == nil || speak("Eins.") != nil || speak("Zwei.") == nil {
		t.Fatal("script")
	}
	if err := speak("Zwei."); err != nil || backup.calls != 0 || v.onFallback {
		t.Fatalf("breaks of two replies moved the call: err=%v backup=%d", err, backup.calls)
	}
	// "Drei." breaks twice: its third attempt goes to the fallback.
	if first, second := speak("Drei."), speak("Drei."); first == nil || second == nil {
		t.Fatal("script")
	}
	if err := speak("Drei."); err != nil || backup.calls != 1 || !v.onFallback {
		t.Fatalf("twice-broken reply stayed: err=%v backup=%d", err, backup.calls)
	}
}

func TestLocalDiskFailureIsNotAServiceBreak(t *testing.T) {
	audio := tone(2, 440)
	// Each reply holds back its second part until the directory is gone, so
	// a later piece is always still to be written: without the gate the
	// whole reply could arrive before the first piece is cut and leave
	// nothing to fail.
	release := make(chan struct{}, 3)
	held := func(_ int, w http.ResponseWriter) {
		_, _ = io.WriteString(w, startLine+audioLine(audio[:28800])) // 1.2s: playback starts
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-time.After(5 * time.Second):
		}
		_, _ = io.WriteString(w, audioLine(audio[28800:])+endLine(true, "eos", len(audio)))
	}
	srv := httptest.NewServer(&higgsServer{t: t, reply: held})
	t.Cleanup(srv.Close)
	cfg := customConfig(t, srv.URL)
	cfg.TempDir = t.TempDir()
	logger := log.New(io.Discard, "", 0)
	client := newCustomClient(cfg, logger)
	v := &Voice{primary: &customSpeaker{client: client, dialect: higgsDialect(), logger: logger}, fallback: &fakeSpeaker{},
		primaryName: "custom", backupName: "openrouter", logger: logger}
	for i := 0; i < 3; i++ {
		a, err := v.Speak(context.Background(), "Hallo.")
		if err != nil {
			t.Fatal(err)
		}
		_ = os.RemoveAll(cfg.TempDir) // the disk goes away after the first piece
		release <- struct{}{}
		if err := playAll(a); err == nil {
			t.Fatal("write failure went unnoticed")
		}
		if err := os.MkdirAll(cfg.TempDir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if v.onFallback || v.broken != 0 {
		t.Fatalf("local failures counted against the voice: broken=%d fallback=%v", v.broken, v.onFallback)
	}
}

// A first piece that cannot be written (the session directory is gone, the
// disk is full) fails inside Speak. That is this host's failure: the reply
// fails, but the call keeps its voice and its place on the server.
func TestLocalFailureBeforeTheFirstPieceKeepsTheVoice(t *testing.T) {
	srv := httptest.NewServer(&higgsServer{t: t, reply: wholeReply(tone(2, 440))})
	t.Cleanup(srv.Close)
	cfg := customConfig(t, srv.URL)
	cfg.TempDir = filepath.Join(t.TempDir(), "gone")
	logger := log.New(io.Discard, "", 0)
	backup := &fakeSpeaker{}
	v := &Voice{primary: &customSpeaker{client: newCustomClient(cfg, logger), dialect: higgsDialect(), logger: logger}, fallback: backup,
		primaryName: "custom", backupName: "openrouter", logger: logger}
	for i := 0; i < 3; i++ {
		if _, err := v.Speak(context.Background(), "Hallo."); err == nil {
			t.Fatal("the first piece was written to a missing directory")
		}
	}
	if backup.calls != 0 || v.onFallback || v.broken != 0 {
		t.Fatalf("a local failure moved the call: backup=%d fallback=%v broken=%d", backup.calls, v.onFallback, v.broken)
	}
}

func TestRepeatedCancellationLeavesNoGoroutines(t *testing.T) {
	fastTimings(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, startLine+audioLine(tone(1.2, 440)))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	client := newCustomClient(customConfig(t, srv.URL), log.New(io.Discard, "", 0))
	before := runtime.NumGoroutine()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := newCustomClient(client.cfg, client.logger)
			ctx, cancel := context.WithCancel(context.Background())
			a, err := c.stream(ctx, "Hallo.")
			if err == nil {
				go a.Stop()
				_, _ = a.Next()
			}
			cancel()
		}()
	}
	wg.Wait()
	deadline := time.Now().Add(3 * time.Second)
	for runtime.NumGoroutine() > before+4 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > before+4 {
		buf := make([]byte, 1<<16)
		t.Fatalf("%d goroutines left (was %d):\n%s", n, before, buf[:runtime.Stack(buf, true)])
	}
}

// failingSpeaker fails every reply, leaving a partial file behind.
type failingSpeaker struct{ dir string }

func (f *failingSpeaker) speak(context.Context, string) (Audio, error) {
	path := f.dir + "/fallback_partial.mp3"
	_ = os.WriteFile(path, []byte("partial"), 0600)
	return &fileAudio{files: []string{path}}, errors.New("fallback down")
}

func TestPrimaryAndFallbackVoiceBothFail(t *testing.T) {
	fastTimings(t)
	h := &higgsServer{t: t, reply: func(_ int, w http.ResponseWriter) {
		w.WriteHeader(503)
		_, _ = io.WriteString(w, `{"error":{"code":"engine_unavailable"}}`)
	}}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	cfg := customConfig(t, srv.URL)
	logger := log.New(io.Discard, "", 0)
	v := &Voice{primary: &customSpeaker{client: newCustomClient(cfg, logger), dialect: higgsDialect(), logger: logger},
		fallback: &failingSpeaker{dir: cfg.TempDir}, primaryName: "custom", backupName: "openrouter", logger: logger}
	a, err := v.Speak(context.Background(), "Hallo.")
	if err == nil || a == nil {
		t.Fatalf("both voices failed, got audio %v err %v", a, err)
	}
	if files := a.Files(); len(files) != 1 || !strings.HasSuffix(files[0], "fallback_partial.mp3") {
		t.Fatalf("partial files not handed over for cleanup: %v", files)
	}
	if path, _ := a.Next(); path != "" {
		t.Fatalf("failed reply hands out %q", path)
	}
}

func FuzzStreamProtocol(f *testing.F) {
	f.Add([]byte(startLine + audioLine(make([]int16, 300)) + endLine(true, "eos", 300)))
	f.Add([]byte(`{"type":"start","protocol":1,"encoding":"pcm_s16le","sample_rate":48000,"channels":1}` + "\n" + `{"type":"audio","pcm":"AAAA"}` + "\n"))
	f.Add([]byte(`{"type":"end","complete":false,"reason":"<script>"}`))
	// More than the playback queue holds (120 s), at 8 kHz in one line: the
	// harness has no listener, so its queue must take the longest reply the
	// parser accepts.
	f.Add([]byte(`{"type":"start","protocol":1,"encoding":"pcm_s16le","sample_rate":8000,"channels":1}` + "\n" +
		audioLine(make([]int16, customMaxQueued+1)) + endLine(true, "eos", customMaxQueued+1)))
	f.Fuzz(func(t *testing.T, stream []byte) {
		a := &liveAudio{ctx: context.Background(), base: t.TempDir() + "/f", cancel: func() {},
			maxQueued: customMaxReplySeconds * phoneRate, clock: minuteClock()}
		a.cond = sync.NewCond(&a.mu)
		defer a.clock.stop()
		err := a.produce(bufio.NewReader(bytes.NewReader(stream)))
		if err == nil && a.produced() == 0 {
			t.Fatal("a reply without audio was accepted")
		}
		var failure *customError
		if err != nil && errors.As(err, &failure) && strings.ContainsAny(failure.code+failure.msg, "<>\"") {
			t.Fatalf("raw stream text in the error: %v", err)
		}
	})
}

func FuzzRawPCM(f *testing.F) {
	f.Add("audio/L16; rate=16000; channels=1")
	f.Add("audio/pcm;rate=99999999999999999999")
	f.Fuzz(func(t *testing.T, contentType string) {
		args, ok, err := rawPCM(contentType)
		if !ok || err != nil {
			return
		}
		if len(args) != 6 || (args[1] != "s16le" && args[1] != "s16be") {
			t.Fatalf("args %v", args)
		}
		for _, a := range args {
			if strings.HasPrefix(a, "-") && a != "-f" && a != "-ar" && a != "-ac" {
				t.Fatalf("option injected: %v", args)
			}
		}
	})
}

func BenchmarkDecimatorPush(b *testing.B) {
	in := tone(1, 440) // 1s at 24 kHz, the size of a few stream lines
	d, _ := newDecimator(24000)
	b.ReportAllocs()
	b.SetBytes(int64(2 * len(in)))
	for i := 0; i < b.N; i++ {
		d.push(in)
	}
}

func BenchmarkLiveAudioReply(b *testing.B) {
	// A 20s reply at 8 kHz, added in stream-sized batches and handed out in
	// pieces, as a caller would play it.
	batch := make([]int16, 4000)
	for i := range batch {
		batch[i] = int16(i)
	}
	dir := b.TempDir()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		a := &liveAudio{ctx: context.Background(), base: dir + "/b", cancel: func() {}, maxQueued: customMaxQueued,
			clock: minuteClock()}
		a.cond = sync.NewCond(&a.mu)
		for j := 0; j < 40; j++ {
			_ = a.add(batch)
		}
		a.finish(nil)
		a.clock.stop()
		for {
			path, err := a.Next()
			if path == "" || err != nil {
				break
			}
			_ = os.Remove(path)
		}
	}
}
