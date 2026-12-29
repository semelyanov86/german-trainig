package stt

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testKey = "test-stt-key"

// upload is what one request of the custom engine carried.
type upload struct {
	method, path, auth string
	fields             map[string]string
	wav                []byte
	at                 time.Time
}

// speechServer fakes one of the two recognition servers.
type speechServer struct {
	url     string
	mu      sync.Mutex
	uploads []upload
}

func (s *speechServer) seen() []upload {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]upload(nil), s.uploads...)
}

func newSpeechServer(t *testing.T, reply func(n int, u upload, w http.ResponseWriter)) *speechServer {
	t.Helper()
	s := &speechServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := upload{method: r.Method, path: r.URL.Path, auth: r.Header.Get("Authorization"), fields: map[string]string{}, at: time.Now()}
		reader, err := r.MultipartReader()
		if err != nil {
			t.Errorf("not a multipart request: %v", err)
			return
		}
		for {
			part, err := reader.NextPart()
			if err != nil {
				break
			}
			data, _ := io.ReadAll(part)
			if part.FormName() == "file" {
				if part.FileName() == "" {
					t.Error("the audio part has no file name")
				}
				u.wav = data
				continue
			}
			u.fields[part.FormName()] = string(data)
		}
		s.mu.Lock()
		s.uploads = append(s.uploads, u)
		n := len(s.uploads)
		s.mu.Unlock()
		reply(n, u, w)
	}))
	t.Cleanup(srv.Close)
	s.url = srv.URL
	return s
}

func says(text string) func(int, upload, http.ResponseWriter) {
	return func(_ int, _ upload, w http.ResponseWriter) { _, _ = fmt.Fprintf(w, `{"text":%q}`, text) }
}

func fails(status int) func(int, upload, http.ResponseWriter) {
	return func(_ int, _ upload, w http.ResponseWriter) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"detail":"secret detail"}`)
	}
}

// customEngineFor builds the engine with test-sized pauses. Its first request
// goes to the first server.
func customEngineFor(t *testing.T, logger *log.Logger, servers ...*speechServer) *customTranscriber {
	t.Helper()
	cfg := Config{CustomSTTToken: testKey, CustomSTTLanguage: "de", CustomSTTTimeout: 10 * time.Second,
		CustomSTTParallel: 4, LockDir: t.TempDir()}
	for _, s := range servers {
		cfg.CustomSTTURLs = append(cfg.CustomSTTURLs, s.url)
	}
	c, ok := New("custom", cfg, logger).(*customTranscriber)
	if !ok {
		t.Fatal("STT_ENGINE=custom did not build the custom engine")
	}
	c.timing.pause = 10 * time.Millisecond
	c.turn = 0
	return c
}

// wavHeader reads the fields of the canonical 44-byte header the engine sends.
func wavHeader(t *testing.T, wav []byte) (rate, channels, bits, dataBytes int) {
	t.Helper()
	if len(wav) < 44 || string(wav[:4]) != "RIFF" || string(wav[8:16]) != "WAVEfmt " || string(wav[36:40]) != "data" {
		t.Fatal("the upload is not a canonical WAV")
	}
	if format := binary.LittleEndian.Uint16(wav[20:]); format != 1 {
		t.Fatalf("WAV format %d, want PCM", format)
	}
	if int(binary.LittleEndian.Uint32(wav[4:])) != len(wav)-8 {
		t.Fatal("RIFF size does not match the file")
	}
	return int(binary.LittleEndian.Uint32(wav[24:])), int(binary.LittleEndian.Uint16(wav[22:])),
		int(binary.LittleEndian.Uint16(wav[34:])), int(binary.LittleEndian.Uint32(wav[40:]))
}

// writeWAV stores 16-bit mono samples the way Asterisk records them.
func writeWAV(t testing.TB, rate int, pcm []int16) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "user_1.wav")
	if err := os.WriteFile(path, encodeWAV(pcm, rate), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCustomRequestFollowsTheContract(t *testing.T) {
	server := newSpeechServer(t, says(" Guten\n Tag "))
	wav, _ := testWAV(t, 3)
	got, err := customEngineFor(t, quietLogger(), server).Transcribe(context.Background(), wav)
	if err != nil || got != "Guten Tag" {
		t.Fatalf("%q %v", got, err)
	}
	seen := server.seen()
	if len(seen) != 1 {
		t.Fatalf("%d requests", len(seen))
	}
	u := seen[0]
	if u.method != http.MethodPost || u.path != "/api/v1/transcribe" || u.auth != "Bearer "+testKey {
		t.Fatalf("%s %s", u.method, u.path)
	}
	// vocabulary is mandatory for us: without it every new prompt makes the
	// server compute its whole dictionary again.
	if len(u.fields) != 2 || u.fields["language"] != "de" || u.fields["vocabulary"] != "first" {
		t.Fatalf("fields: %v", u.fields)
	}
	rate, channels, bits, data := wavHeader(t, u.wav)
	if rate != 16000 || channels != 1 || bits != 16 || data != 3*32000 || len(u.wav) != 44+data {
		t.Fatalf("rate=%d channels=%d bits=%d data=%d", rate, channels, bits, data)
	}
}

func TestCustomLanguageField(t *testing.T) {
	wav, _ := testWAV(t, 1)
	for lang, want := range map[string]string{"de": "de", "ru": "ru", "auto": "", "Auto": ""} {
		server := newSpeechServer(t, says("ok"))
		c := customEngineFor(t, quietLogger(), server)
		c.language = customSpec(Config{CustomSTTLanguage: lang}).language
		if _, err := c.Transcribe(context.Background(), wav); err != nil {
			t.Fatal(err)
		}
		// language=auto is answered with 400, so the field is left out.
		if got, sent := server.seen()[0].fields["language"]; got != want || sent != (want != "") {
			t.Errorf("%s: sent %q", lang, got)
		}
	}
}

func TestCustomReplies(t *testing.T) {
	wav, _ := testWAV(t, 1)
	for _, tc := range []struct {
		name, body, want string
		fails            bool
	}{
		{"speech", `{"text":"Hallo","model_used":"m","confidence":{"mean_token_prob":0.4},"new_field":[1]}`, "Hallo", false},
		{"no speech", `{"text":""}`, "", false},
		{"null", `{"text":null}`, "", true},
		{"missing field", `{"transcript":"vertraulich"}`, "", true},
		{"html page", `<html>vertraulich</html>`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := newSpeechServer(t, func(_ int, _ upload, w http.ResponseWriter) { _, _ = io.WriteString(w, tc.body) })
			second := newSpeechServer(t, says("from the second server"))
			got, err := customEngineFor(t, quietLogger(), first, second).Transcribe(context.Background(), wav)
			if (err != nil) != tc.fails || got != tc.want {
				t.Fatalf("got %q err=%v", got, err)
			}
			if err != nil && strings.Contains(err.Error(), "vertraulich") {
				t.Fatalf("reply text in the error: %v", err)
			}
			if len(first.seen()) != 1 || len(second.seen()) != 0 {
				t.Fatalf("an answer was asked for again: %d and %d requests", len(first.seen()), len(second.seen()))
			}
		})
	}
}

func TestCustomMovesToTheOtherServerAtOnce(t *testing.T) {
	wav, _ := testWAV(t, 1)
	drop := func(_ int, _ upload, w http.ResponseWriter) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}
	slow := func(_ int, _ upload, w http.ResponseWriter) { time.Sleep(400 * time.Millisecond) }
	for name, reply := range map[string]func(int, upload, http.ResponseWriter){
		"500": fails(500), "502": fails(502), "503": fails(503), "dropped connection": drop, "timeout": slow,
	} {
		t.Run(name, func(t *testing.T) {
			first, second := newSpeechServer(t, reply), newSpeechServer(t, says("Hallo"))
			c := customEngineFor(t, quietLogger(), first, second)
			c.timing.pause = time.Minute // only a pause between rounds could wait for this
			c.timing.request = 200 * time.Millisecond
			got, err := c.Transcribe(context.Background(), wav)
			if err != nil || got != "Hallo" || len(first.seen()) != 1 || len(second.seen()) != 1 {
				t.Fatalf("%q %v, requests %d and %d", got, err, len(first.seen()), len(second.seen()))
			}
		})
	}
}

func TestCustomUnreachableServer(t *testing.T) {
	wav, _ := testWAV(t, 1)
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := &speechServer{url: "http://" + l.Addr().String()}
	_ = l.Close()
	working := newSpeechServer(t, says("Hallo"))
	if got, err := customEngineFor(t, quietLogger(), closed, working).Transcribe(context.Background(), wav); err != nil || got != "Hallo" {
		t.Fatalf("%q %v", got, err)
	}
	// Nobody reachable: the likeliest cause is named.
	_, err = customEngineFor(t, quietLogger(), closed).Transcribe(context.Background(), wav)
	if err == nil || !strings.Contains(err.Error(), "allow-list") {
		t.Fatalf("err=%v", err)
	}
}

func TestCustomDoesNotRepeatRejectedRequests(t *testing.T) {
	wav, _ := testWAV(t, 1)
	for _, status := range []int{400, 401, 403, 413, 415, 422} {
		first, second := newSpeechServer(t, fails(status)), newSpeechServer(t, says("Hallo"))
		_, err := customEngineFor(t, quietLogger(), first, second).Transcribe(context.Background(), wav)
		var apiErr *sttError
		if !errors.As(err, &apiErr) || apiErr.status != status || strings.Contains(err.Error(), "secret detail") {
			t.Fatalf("HTTP %d: %v", status, err)
		}
		if names := strings.Contains(err.Error(), "CUSTOM_STT_TOKEN"); names != (status == 401 || status == 403) {
			t.Errorf("HTTP %d: %v", status, err)
		}
		if len(first.seen()) != 1 || len(second.seen()) != 0 {
			t.Fatalf("HTTP %d repeated: %d and %d requests", status, len(first.seen()), len(second.seen()))
		}
	}
}

func TestCustomGivesUpAfterThreeRounds(t *testing.T) {
	wav, _ := testWAV(t, 1)
	first, second := newSpeechServer(t, fails(503)), newSpeechServer(t, fails(500))
	c := customEngineFor(t, quietLogger(), first, second)
	c.timing.pause = 60 * time.Millisecond
	_, err := c.Transcribe(context.Background(), wav)
	var apiErr *sttError
	if !errors.As(err, &apiErr) || apiErr.status != 500 {
		t.Fatalf("err=%v", err)
	}
	a, b := first.seen(), second.seen()
	if len(a) != 3 || len(b) != 3 {
		t.Fatalf("%d and %d requests, want 3 rounds", len(a), len(b))
	}
	all := append(a, b...)
	sort.Slice(all, func(i, j int) bool { return all[i].at.Before(all[j].at) })
	gap := func(round int) time.Duration { return all[2*round].at.Sub(all[2*round-1].at) }
	if gap(1) < 60*time.Millisecond || gap(2) < 120*time.Millisecond {
		t.Fatalf("pauses %v and %v do not grow from 60ms", gap(1), gap(2))
	}
}

func TestCustomBudgetCapsEveryRound(t *testing.T) {
	wav, _ := testWAV(t, 1)
	server := newSpeechServer(t, fails(503))
	c := customEngineFor(t, quietLogger(), server)
	c.budget, c.timing.pause = 100*time.Millisecond, time.Minute
	start := time.Now()
	if _, err := c.Transcribe(context.Background(), wav); err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("err=%v after %v", err, time.Since(start))
	}
}

func TestCustomAlternatesAndAvoidsAFailedServer(t *testing.T) {
	wav, _ := testWAV(t, 1)
	down := false
	first := newSpeechServer(t, func(n int, u upload, w http.ResponseWriter) {
		if down {
			fails(503)(n, u, w)
			return
		}
		says("eins")(n, u, w)
	})
	second := newSpeechServer(t, says("zwei"))
	c := customEngineFor(t, quietLogger(), first, second)
	run := func(turns int) {
		for i := 0; i < turns; i++ {
			if _, err := c.Transcribe(context.Background(), wav); err != nil {
				t.Fatal(err)
			}
		}
	}
	run(4)
	if len(first.seen()) != 2 || len(second.seen()) != 2 {
		t.Fatalf("not alternating: %d and %d", len(first.seen()), len(second.seen()))
	}
	// A server that is being updated costs one request, not one per turn.
	down = true
	run(4)
	if len(first.seen()) != 3 || len(second.seen()) != 6 {
		t.Fatalf("the failed server is still asked first: %d and %d", len(first.seen()), len(second.seen()))
	}
	// Once the avoidance runs out it gets its share again.
	down, c.timing.avoid = false, 0
	run(2)
	if len(first.seen()) != 4 || len(second.seen()) != 7 {
		t.Fatalf("the recovered server is not used: %d and %d", len(first.seen()), len(second.seen()))
	}
}

// speechWithPauses is tone with a 400ms pause at each of the given seconds.
func speechWithPauses(rate, seconds int, pauses ...float64) []int16 {
	pcm := make([]int16, rate*seconds)
	for i := range pcm {
		pcm[i] = int16(6000 * math.Sin(2*math.Pi*300*float64(i)/float64(rate)))
	}
	for _, at := range pauses {
		for i := int((at - 0.2) * float64(rate)); i < int((at+0.2)*float64(rate)); i++ {
			pcm[i] = 0
		}
	}
	return pcm
}

func TestLongRecordingIsCutAtPauses(t *testing.T) {
	const rate = 8000
	pcm := speechWithPauses(rate, 75, 9, 26, 31, 50)
	parts := splitAtPauses(pcm, rate)
	var at []float64
	total := 0
	for _, p := range parts {
		if len(p) > 30*rate {
			t.Fatalf("a part of %.1fs", float64(len(p))/rate)
		}
		total += len(p)
		at = append(at, float64(total)/rate)
	}
	if total != len(pcm) || len(parts) != 3 || math.Abs(at[0]-26) > 0.15 || math.Abs(at[1]-50) > 0.15 {
		t.Fatalf("cut at %v", at)
	}
	// Speech without a single pause is still cut, and no scrap is left over.
	for _, seconds := range []int{30, 31, 61, 150} {
		parts := splitAtPauses(speechWithPauses(rate, seconds), rate)
		for _, p := range parts {
			if len(p) > 30*rate || (seconds > 30 && len(p) < 5*rate) {
				t.Fatalf("%ds: a part of %.1fs", seconds, float64(len(p))/rate)
			}
		}
	}
}

func TestLongRecordingIsJoinedInOrderWithinTheLimit(t *testing.T) {
	path := writeWAV(t, 8000, speechWithPauses(8000, 170, 25, 50, 75, 100, 125, 150))
	// The parts differ in length, so a reply can name the part it is for.
	var running, over int32
	reply := func(_ int, u upload, w http.ResponseWriter) {
		if atomic.AddInt32(&running, 1) > 2 {
			atomic.AddInt32(&over, 1)
		}
		time.Sleep(20 * time.Millisecond)
		atomic.AddInt32(&running, -1)
		says(fmt.Sprintf("p%d", len(u.wav)))(0, u, w)
	}
	first, second := newSpeechServer(t, reply), newSpeechServer(t, reply)
	c := customEngineFor(t, quietLogger(), first, second)
	c.slots = newSlots(Config{CustomSTTParallel: 2, LockDir: t.TempDir()}, quietLogger())
	got, err := c.Transcribe(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	pcm, rate, err := readRecording(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range splitAtPauses(pcm, rate) {
		want = append(want, fmt.Sprintf("p%d", 44+4*len(p)))
	}
	if len(want) < 6 || got != strings.Join(want, " ") {
		t.Fatalf("got %q, want %q", got, strings.Join(want, " "))
	}
	if over != 0 {
		t.Fatalf("the limit of 2 requests at once was exceeded %d times", over)
	}
	for _, u := range append(first.seen(), second.seen()...) {
		if len(u.wav) > 8<<20 || len(u.wav) > 44+30*32000 {
			t.Fatalf("a part of %d bytes", len(u.wav))
		}
	}
}

func TestSilentPartsAreSkippedInTheTranscript(t *testing.T) {
	path := writeWAV(t, 8000, speechWithPauses(8000, 80, 25, 50))
	server := newSpeechServer(t, func(n int, u upload, w http.ResponseWriter) {
		says(map[bool]string{true: "", false: "Wort"}[n == 2])(n, u, w)
	})
	c := customEngineFor(t, quietLogger(), server)
	if got, err := c.Transcribe(context.Background(), path); err != nil || got != "Wort Wort" {
		t.Fatalf("%q %v", got, err)
	}
}

func TestOnePartFailingFailsTheRecording(t *testing.T) {
	path := writeWAV(t, 8000, speechWithPauses(8000, 80, 25, 50))
	server := newSpeechServer(t, func(n int, u upload, w http.ResponseWriter) {
		if n == 2 {
			fails(422)(n, u, w)
			return
		}
		says("Wort")(n, u, w)
	})
	// Half a transcript would read as the whole utterance.
	got, err := customEngineFor(t, quietLogger(), server).Transcribe(context.Background(), path)
	var apiErr *sttError
	if got != "" || !errors.As(err, &apiErr) || apiErr.status != 422 {
		t.Fatalf("%q %v", got, err)
	}
}

func TestTruncatedReplyIsAskedForInShorterParts(t *testing.T) {
	path := writeWAV(t, 8000, speechWithPauses(8000, 20, 11))
	server := newSpeechServer(t, func(_ int, u upload, w http.ResponseWriter) {
		if len(u.wav) > 44+15*32000 {
			_, _ = io.WriteString(w, `{"text":"nur der Anfang","truncated":true}`)
			return
		}
		says(fmt.Sprintf("%ds", len(u.wav)/32000))(0, u, w)
	})
	got, err := customEngineFor(t, quietLogger(), server).Transcribe(context.Background(), path)
	if err != nil || (got != "11s 9s" && got != "10s 9s" && got != "11s 8s") || len(server.seen()) != 3 {
		t.Fatalf("%q %v after %d requests", got, err, len(server.seen()))
	}

	// A server that calls everything truncated must not be asked forever.
	stubborn := newSpeechServer(t, func(_ int, _ upload, w http.ResponseWriter) {
		_, _ = io.WriteString(w, `{"text":"Anfang","truncated":true}`)
	})
	if got, err := customEngineFor(t, quietLogger(), stubborn).Transcribe(context.Background(), path); err == nil || len(stubborn.seen()) > 32 {
		t.Fatalf("%q %v after %d requests", got, err, len(stubborn.seen()))
	}
}

func TestCustomLogHoldsNoKeyTextOrErrorBody(t *testing.T) {
	wav, _ := testWAV(t, 1)
	var out bytes.Buffer
	first := newSpeechServer(t, fails(503))
	second := newSpeechServer(t, says("vertrauliche Worte"))
	broken := newSpeechServer(t, func(_ int, _ upload, w http.ResponseWriter) {
		_, _ = io.WriteString(w, `{"note":"vertrauliche Worte"}`)
	})
	logger := log.New(&out, "", 0)
	if _, err := customEngineFor(t, logger, first, second).Transcribe(context.Background(), wav); err != nil {
		t.Fatal(err)
	}
	_, err := customEngineFor(t, logger, broken).Transcribe(context.Background(), wav)
	if err == nil {
		t.Fatal("a reply without text was accepted")
	}
	text := out.String() + err.Error()
	for _, secret := range []string{testKey, "vertraulich", "secret detail", "http://"} {
		if strings.Contains(text, secret) {
			t.Errorf("%q reached the log: %s", secret, text)
		}
	}
	if !strings.Contains(text, "HTTP 503") || !strings.Contains(text, "server 1") || !strings.Contains(text, "Custom STT took") {
		t.Errorf("the log does not explain what happened: %s", text)
	}
}

func TestCustomRefusesRedirects(t *testing.T) {
	wav, _ := testWAV(t, 1)
	target := newSpeechServer(t, says("umgeleitet"))
	origin := newSpeechServer(t, func(_ int, _ upload, w http.ResponseWriter) {
		w.Header().Set("Location", target.url+"/api/v1/transcribe")
		w.WriteHeader(http.StatusTemporaryRedirect)
	})
	_, err := customEngineFor(t, quietLogger(), origin).Transcribe(context.Background(), wav)
	if err == nil || len(target.seen()) != 0 || len(origin.seen()) != 1 {
		t.Fatalf("err=%v, origin=%d target=%d", err, len(origin.seen()), len(target.seen()))
	}
}

func TestCustomStopsWithTheCall(t *testing.T) {
	wav, _ := testWAV(t, 1)
	ctx, cancel := context.WithCancel(context.Background())
	server := newSpeechServer(t, func(n int, u upload, w http.ResponseWriter) {
		cancel()
		fails(503)(n, u, w)
	})
	other := newSpeechServer(t, says("zu spät"))
	if _, err := customEngineFor(t, quietLogger(), server, other).Transcribe(ctx, wav); err == nil {
		t.Fatal("cancelled transcription succeeded")
	}
	if len(server.seen()) != 1 || len(other.seen()) != 0 {
		t.Fatalf("work after the hangup: %d and %d requests", len(server.seen()), len(other.seen()))
	}
}

func TestCustomWithoutAnAddressOrKeyNamesTheSetting(t *testing.T) {
	wav, _ := testWAV(t, 1)
	for _, tc := range []struct {
		cfg  Config
		want string
	}{
		{Config{CustomSTTToken: testKey}, "CUSTOM_STT_URLS"},
		{Config{CustomSTTURLs: []string{"https://stt.invalid"}}, "CUSTOM_STT_TOKEN"},
	} {
		var out bytes.Buffer
		_, err := New("custom", tc.cfg, log.New(&out, "", 0)).Transcribe(context.Background(), wav)
		if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(out.String(), "ERROR") || !strings.Contains(out.String(), tc.want) {
			t.Errorf("err=%v log=%q", err, out.String())
		}
	}
}

func TestCustomAsFallbackAsksEachServerOnce(t *testing.T) {
	wav, _ := testWAV(t, 1)
	first, second := newSpeechServer(t, fails(503)), newSpeechServer(t, fails(503))
	tr := New("groq", Config{CustomSTTURLs: []string{first.url, second.url}, CustomSTTToken: testKey, LockDir: t.TempDir(),
		FallbackEngine: "custom", FallbackTimeout: 7 * time.Second}, quietLogger()).(*fallbackTranscriber)
	c := tr.fallback.(*customTranscriber)
	if c.budget != 7*time.Second {
		t.Fatalf("budget %v", c.budget)
	}
	if _, err := c.Transcribe(context.Background(), wav); err == nil || len(first.seen()) != 1 || len(second.seen()) != 1 {
		t.Fatalf("err=%v, %d and %d requests", err, len(first.seen()), len(second.seen()))
	}
}

func TestUnsupportedRecordingsAreRefusedLocally(t *testing.T) {
	server := newSpeechServer(t, says("x"))
	stereo := encodeWAV(make([]int16, 8000), 8000)
	stereo[22] = 2
	for name, data := range map[string][]byte{
		"not a WAV": []byte("ID3 something else entirely, long enough for a header......"),
		"stereo":    stereo,
		"44.1 kHz":  encodeWAV(make([]int16, 8000), 44100),
		"empty":     encodeWAV(nil, 8000),
	} {
		path := filepath.Join(t.TempDir(), "user.wav")
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := customEngineFor(t, quietLogger(), server).Transcribe(context.Background(), path); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if len(server.seen()) != 0 {
		t.Fatal("unusable audio was sent")
	}
}

func TestReadRecordingToleratesARealHeader(t *testing.T) {
	pcm := []int16{1, -2, 3, -4}
	wav := encodeWAV(pcm, 8000)
	// A LIST chunk before the data, and a data size longer than the file, as
	// an interrupted recording leaves behind.
	var buf bytes.Buffer
	buf.Write(wav[:36])
	buf.WriteString("LIST\x03\x00\x00\x00abc\x00")
	buf.WriteString("data\xff\xff\xff\x7f")
	buf.Write(wav[44:])
	path := filepath.Join(t.TempDir(), "user.wav")
	if err := os.WriteFile(path, buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	got, rate, err := readRecording(path)
	if err != nil || rate != 8000 || fmt.Sprint(got) != fmt.Sprint(pcm) {
		t.Fatalf("%v %d %v", got, rate, err)
	}
}

func TestUpsamplingKeepsSpeechAndAddsNoImage(t *testing.T) {
	// power is the amplitude of one frequency in 16 kHz audio.
	power := func(pcm []int16, freq float64) float64 {
		var re, im float64
		for i, s := range pcm {
			a := 2 * math.Pi * freq * float64(i) / uploadRate
			re += float64(s) * math.Cos(a)
			im += float64(s) * math.Sin(a)
		}
		return 2 * math.Hypot(re, im) / float64(len(pcm))
	}
	for _, freq := range []float64{300, 1000, 3000} {
		in := make([]int16, 8000)
		for i := range in {
			in[i] = int16(10000 * math.Sin(2*math.Pi*freq*float64(i)/8000))
		}
		out, err := toUploadRate(in, 8000)
		if err != nil || len(out) != 16000 {
			t.Fatalf("%d samples, %v", len(out), err)
		}
		if got := power(out, freq); math.Abs(got-10000) > 150 {
			t.Errorf("%v Hz passes at %.0f, want 10000", freq, got)
		}
		if got := power(out, 8000-freq); got > 60 {
			t.Errorf("%v Hz leaves an image of %.0f at %v Hz", freq, got, 8000-freq)
		}
	}
	same := []int16{5, 6, 7}
	if out, err := toUploadRate(same, 16000); err != nil || fmt.Sprint(out) != fmt.Sprint(same) {
		t.Fatalf("%v %v", out, err)
	}
}

// FuzzReadRecording feeds arbitrary files to the WAV reader: whatever is
// accepted must be cut and encoded without a panic or a lost sample.
func FuzzReadRecording(f *testing.F) {
	f.Add(encodeWAV([]int16{1, 2, 3}, 8000))
	f.Add([]byte("RIFF\x24\x00\x00\x00WAVEdata\x04\x00\x00\x00\x00\x00\x00\x00"))
	f.Add([]byte("RIFF\x00\x00\x00\x00WAVEfmt \xff\xff\xff\xff"))
	f.Fuzz(func(t *testing.T, data []byte) {
		path := filepath.Join(t.TempDir(), "f.wav")
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		pcm, rate, err := readRecording(path)
		if err != nil {
			return
		}
		if _, err := toUploadRate(nil, rate); err != nil {
			return // an odd rate never gets as far as the cutting
		}
		total := 0
		for _, p := range splitAtPauses(pcm, rate) {
			total += len(p)
		}
		if total != len(pcm) || len(pcm) == 0 {
			t.Fatalf("%d of %d samples", total, len(pcm))
		}
	})
}

// BenchmarkPrepareRecording measures the local work before the first request
// for the psychologist line's longest recording (420s).
func BenchmarkPrepareRecording(b *testing.B) {
	path := writeWAV(b, 8000, speechWithPauses(8000, 420))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		pcm, rate, err := readRecording(path)
		if err != nil {
			b.Fatal(err)
		}
		for _, p := range splitAtPauses(pcm, rate) {
			up, err := toUploadRate(p, rate)
			if err != nil {
				b.Fatal(err)
			}
			_ = encodeWAV(up, uploadRate)
		}
	}
}
