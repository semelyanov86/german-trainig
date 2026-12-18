package stt

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func quietLogger() *log.Logger { return log.New(io.Discard, "", 0) }

// testWAV writes seconds of 8 kHz audio with a recognisable sample pattern.
func testWAV(t testing.TB, seconds int) (string, []byte) {
	t.Helper()
	var buf bytes.Buffer
	data := seconds * 16000
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(36+data))
	buf.WriteString("WAVEfmt ")
	_ = binary.Write(&buf, binary.LittleEndian, []uint32{16})
	_ = binary.Write(&buf, binary.LittleEndian, []uint16{1, 1})
	_ = binary.Write(&buf, binary.LittleEndian, []uint32{8000, 16000})
	_ = binary.Write(&buf, binary.LittleEndian, []uint16{2, 16})
	buf.WriteString("data")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(data))
	for i := 0; i < data/2; i++ {
		_ = binary.Write(&buf, binary.LittleEndian, int16(i%997))
	}
	path := filepath.Join(t.TempDir(), "user_1_0.wav")
	if err := os.WriteFile(path, buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	return path, buf.Bytes()
}

type sttServer struct {
	mu       sync.Mutex
	requests int
	files    [][]byte
}

func (s *sttServer) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests
}

func newSTTServer(t *testing.T, reply func(n int, w http.ResponseWriter)) (*sttServer, string) {
	t.Helper()
	s := &sttServer{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil {
			t.Error(err)
			return
		}
		reader := multipart.NewReader(r.Body, params["boundary"])
		var file []byte
		for {
			part, err := reader.NextPart()
			if err != nil {
				break
			}
			if part.FormName() == "file" {
				file, _ = io.ReadAll(part)
			}
		}
		s.mu.Lock()
		s.requests++
		n := s.requests
		s.files = append(s.files, file)
		s.mu.Unlock()
		reply(n, w)
	}))
	t.Cleanup(server.Close)
	return s, server.URL
}

func customTranscriber(url string) *httpTranscriber {
	spec := customSpec(Config{CustomSTTURL: url, CustomSTTLanguage: "de", CustomSTTTimeout: 5 * time.Second})
	return newHTTPTranscriber(spec, quietLogger())
}

func TestTranscriptReplies(t *testing.T) {
	wav, _ := testWAV(t, 1)
	for _, tc := range []struct {
		name, body string
		want       string
		fails      bool
	}{
		{"speech", `{"text":" Guten\n Tag "}`, "Guten Tag", false},
		{"silence", `{"text":""}`, "", false},
		{"null", `{"text":null}`, "", true},
		{"missing field", `{"transcript":"Hallo"}`, "", true},
		{"html page", `<html>proxy</html>`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, url := newSTTServer(t, func(_ int, w http.ResponseWriter) { _, _ = io.WriteString(w, tc.body) })
			got, err := customTranscriber(url).Transcribe(context.Background(), wav)
			if (err != nil) != tc.fails || got != tc.want {
				t.Fatalf("got %q err=%v", got, err)
			}
		})
	}
}

func TestStatusMatrixForTheCustomEngine(t *testing.T) {
	wav, _ := testWAV(t, 1)
	for _, tc := range []struct {
		status, requests int
	}{
		{http.StatusUnauthorized, 1},
		{http.StatusBadRequest, 1},
		{http.StatusRequestTimeout, 2},
		{http.StatusTooManyRequests, 2},
		{http.StatusInternalServerError, 2},
		{http.StatusServiceUnavailable, 2},
	} {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			server, url := newSTTServer(t, func(_ int, w http.ResponseWriter) {
				w.Header().Set("Retry-After", "30")
				http.Error(w, `{"detail":"at capacity"}`, tc.status)
			})
			_, err := customTranscriber(url).Transcribe(context.Background(), wav)
			var apiErr *sttError
			if !errors.As(err, &apiErr) || apiErr.status != tc.status || apiErr.message != "at capacity" {
				t.Fatalf("status lost: %v", err)
			}
			if server.count() != tc.requests {
				t.Fatalf("%d requests, want %d", server.count(), tc.requests)
			}
		})
	}
}

func TestFallbackAnswersAfterAPrimaryFailure(t *testing.T) {
	wav, _ := testWAV(t, 1)
	primary, primaryURL := newSTTServer(t, func(_ int, w http.ResponseWriter) { http.Error(w, "down", http.StatusBadGateway) })
	secondary, secondaryURL := newSTTServer(t, func(_ int, w http.ResponseWriter) { _, _ = io.WriteString(w, `{"text":"Hallo"}`) })
	tr := New("custom", Config{CustomSTTURL: primaryURL, FallbackEngine: "groq"}, quietLogger()).(*fallbackTranscriber)
	tr.fallback.(*httpTranscriber).spec.endpoint = secondaryURL
	got, err := tr.Transcribe(context.Background(), wav)
	if err != nil || got != "Hallo" || primary.count() != 2 || secondary.count() != 1 {
		t.Fatalf("got %q %v, primary=%d fallback=%d", got, err, primary.count(), secondary.count())
	}

	// Both down: both errors stay reachable.
	tr.fallback.(*httpTranscriber).spec.endpoint = primaryURL
	_, err = tr.Transcribe(context.Background(), wav)
	var apiErr *sttError
	if !errors.As(err, &apiErr) || apiErr.status != http.StatusBadGateway || !strings.Contains(err.Error(), "fallback") {
		t.Fatalf("combined error: %v", err)
	}
}

func TestCancelledCallSkipsRetryAndFallback(t *testing.T) {
	wav, _ := testWAV(t, 1)
	ctx, cancel := context.WithCancel(context.Background())
	primary, primaryURL := newSTTServer(t, func(_ int, w http.ResponseWriter) {
		cancel()
		http.Error(w, "busy", http.StatusServiceUnavailable)
	})
	secondary, secondaryURL := newSTTServer(t, func(_ int, w http.ResponseWriter) { _, _ = io.WriteString(w, `{"text":"erfunden"}`) })
	tr := New("custom", Config{CustomSTTURL: primaryURL, FallbackEngine: "openrouter"}, quietLogger()).(*fallbackTranscriber)
	tr.fallback.(*httpTranscriber).spec.endpoint = secondaryURL
	if _, err := tr.Transcribe(ctx, wav); err == nil {
		t.Fatal("cancelled transcription succeeded")
	}
	if primary.count() != 1 || secondary.count() != 0 {
		t.Fatalf("work after cancellation: primary=%d fallback=%d", primary.count(), secondary.count())
	}
}

func TestUnknownEngineNeverReachesGroq(t *testing.T) {
	wav, _ := testWAV(t, 1)
	tr := New("costum", Config{}, quietLogger())
	if _, ok := tr.(misconfigured); !ok {
		t.Fatalf("unknown engine resolved to %T", tr)
	}
	if _, err := tr.Transcribe(context.Background(), wav); err == nil || !strings.Contains(err.Error(), "unknown STT_ENGINE") {
		t.Fatalf("err=%v", err)
	}
	if !KnownEngine("") || !KnownEngine("custom") || KnownEngine("costum") {
		t.Fatal("KnownEngine")
	}
	if spec, ok := specFor("", Config{}); ok || spec.name != "Groq" {
		t.Fatal("empty STT_ENGINE lost its Groq default")
	}
}

func TestUploadIsTheRecordingByteForByte(t *testing.T) {
	wav, data := testWAV(t, 3)
	server, url := newSTTServer(t, func(n int, w http.ResponseWriter) {
		if n == 1 {
			http.Error(w, "retry me", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, `{"text":"ok"}`)
	})
	if _, err := customTranscriber(url).Transcribe(context.Background(), wav); err != nil {
		t.Fatal(err)
	}
	if len(server.files) != 2 || !bytes.Equal(server.files[0], data) || !bytes.Equal(server.files[1], data) {
		t.Fatal("uploaded audio differs from the recording")
	}
}

func TestRedirectAndOversizedRepliesAreRefused(t *testing.T) {
	wav, _ := testWAV(t, 1)
	for _, status := range []int{301, 302, 307, 308} {
		target, targetURL := newSTTServer(t, func(_ int, w http.ResponseWriter) { _, _ = io.WriteString(w, `{"text":"Hallo"}`) })
		origin, url := newSTTServer(t, func(_ int, w http.ResponseWriter) {
			w.Header().Set("Location", targetURL)
			w.WriteHeader(status)
		})
		// The custom engine retries once, but not this: the recording is
		// uploaded once.
		if _, err := customTranscriber(url).Transcribe(context.Background(), wav); err == nil || target.count() != 0 || origin.count() != 1 {
			t.Fatalf("HTTP %d followed or retried: %v, origin=%d", status, err, origin.count())
		}
	}
	origin, url := newSTTServer(t, func(_ int, w http.ResponseWriter) {
		_, _ = io.WriteString(w, `{"text":"`+strings.Repeat("a", maxReplyBytes)+`"}`)
	})
	if _, err := customTranscriber(url).Transcribe(context.Background(), wav); err == nil || origin.count() != 1 {
		t.Fatalf("oversized reply accepted or retried: %v, origin=%d", err, origin.count())
	}
}

func TestErrorMessagesAreBounded(t *testing.T) {
	long := strings.Repeat("ж", 2000)
	for _, body := range []string{`{"detail":"` + long + `"}`, `{"error":{"message":"` + long + `"}}`, long} {
		msg := errorMessage([]byte(body))
		if len(msg) > 600 || !strings.HasSuffix(msg, "(truncated)") || !strings.HasPrefix(msg, "ж") {
			t.Fatalf("unbounded or broken message of %d bytes", len(msg))
		}
	}
	// A provider's text cannot start log lines of its own.
	if msg := errorMessage([]byte(`{"detail":"bad\nERROR forged"}`)); msg != "bad ERROR forged" {
		t.Fatalf("%q", msg)
	}
}

// BenchmarkUploadForm measures what one transcription costs in memory before
// the network: building the multipart body and reading it out, for a
// recording of the psychologist line's maximum length (420s).
func BenchmarkUploadForm(b *testing.B) {
	wav, _ := testWAV(b, 420)
	spec := customSpec(Config{CustomSTTLanguage: "ru"})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		f, err := buildForm(wav, spec)
		if err != nil {
			b.Fatal(err)
		}
		r, err := f.open()
		if err != nil {
			b.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, r); err != nil {
			b.Fatal(err)
		}
		_ = r.Close()
	}
}
