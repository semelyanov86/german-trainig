package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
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

// fakeFFmpeg copies its input to its output (prefixed, so the test can tell
// the OGG from the WAV) or fails when FAKE_FFMPEG writes so.
func fakeFFmpeg(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if script == "" {
		script = "#!/bin/sh\nfor last; do :; done\nin=''\nwhile [ $# -gt 0 ]; do [ \"$1\" = -i ] && in=\"$2\"; shift; done\n" +
			"{ printf OGG; cat \"$in\"; } > \"$last\"\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":/usr/bin:/bin")
	t.Setenv("TMPDIR", t.TempDir())
}

func env(t *testing.T, base string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("WEBHOOK_URL="+base+"\nNOTIFY_WEBHOOK_TOKEN=token-123\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func recordingAt(t *testing.T, dir, content string) string {
	t.Helper()
	path := filepath.Join(dir, "2026.08.19_10-00_call.wav")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func leftovers(t *testing.T) []string {
	t.Helper()
	entries, _ := os.ReadDir(os.Getenv("TMPDIR"))
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestRecordingIsDeliveredAndNothingIsLeftBehind(t *testing.T) {
	fakeFFmpeg(t, "")
	var got []byte
	var name, auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		part, err := multipart.NewReader(r.Body, params["boundary"]).NextPart()
		if err != nil || part.FormName() != "voice" || r.URL.Path != "/webhooks/voice" || r.ContentLength <= 0 {
			t.Errorf("form: %v %q %s %d", err, part.FormName(), r.URL.Path, r.ContentLength)
			return
		}
		name = part.FileName()
		got, _ = io.ReadAll(part)
		w.WriteHeader(204)
	}))
	defer srv.Close()
	wav := recordingAt(t, t.TempDir(), "RIFF audio")
	if err := run([]string{wav}, env(t, srv.URL+"/")); err != nil {
		t.Fatal(err)
	}
	if string(got) != "OGGRIFF audio" || name != "2026.08.19_10-00_call.ogg" || auth != "Bearer token-123" {
		t.Fatalf("delivered %q as %q with %q", got, name, auth)
	}
	if left := leftovers(t); len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
	if _, err := os.Stat(wav); err != nil {
		t.Fatal("the source recording must stay: MixMonitor owns it")
	}
}

func TestFailuresCleanUpAndNameNoSecrets(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ffmpeg string
		status int
	}{
		{"rejected", "", 400},
		{"unauthorized", "", 401},
		{"server error", "", 503},
		{"conversion failed", "#!/bin/sh\nfor last; do :; done\nprintf partial > \"$last\"\necho \"cannot read $3 token-123\" >&2\nexit 1\n", 204},
		{"conversion hangs", "#!/bin/sh\nfor last; do :; done\nprintf partial > \"$last\"\nexec sleep 30\n", 204},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeFFmpeg(t, tc.ffmpeg)
			if tc.name == "conversion hangs" {
				saved := convertTimeout
				convertTimeout = 300 * time.Millisecond
				defer func() { convertTimeout = saved }()
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()
			start := time.Now()
			err := run([]string{recordingAt(t, t.TempDir(), "RIFF")}, env(t, srv.URL+"/secret-path"))
			if err == nil || time.Since(start) > 10*time.Second {
				t.Fatalf("%v after %v", err, time.Since(start))
			}
			if left := leftovers(t); len(left) != 0 {
				t.Fatalf("left behind: %v", left)
			}
			if msg := err.Error(); strings.Contains(msg, "secret-path") || strings.Contains(msg, "token-123") || !strings.Contains(msg, "not delivered") {
				t.Fatalf("error %q", msg)
			}
		})
	}
}

func TestRedirectIsNotADelivery(t *testing.T) {
	fakeFFmpeg(t, "")
	for _, status := range []int{301, 302, 307, 308} {
		elsewhere := 0
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { elsewhere++ }))
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/login", status)
		}))
		err := run([]string{recordingAt(t, t.TempDir(), "RIFF")}, env(t, srv.URL))
		srv.Close()
		target.Close()
		if err == nil || elsewhere != 0 {
			t.Fatalf("HTTP %d: %v, %d requests elsewhere", status, err, elsewhere)
		}
	}
}

func TestParallelJobsWithTheSameFileNameStayApart(t *testing.T) {
	fakeFFmpeg(t, "")
	var mu sync.Mutex
	received := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		part, err := multipart.NewReader(r.Body, params["boundary"]).NextPart()
		if err != nil {
			t.Error(err)
			return
		}
		data, _ := io.ReadAll(part)
		mu.Lock()
		received[fmt.Sprintf("%x", sha256.Sum256(data))]++
		mu.Unlock()
		w.WriteHeader(204)
	}))
	defer srv.Close()
	cfg := env(t, srv.URL)
	var wg sync.WaitGroup
	want := map[string]int{}
	for i := 0; i < 8; i++ {
		content := fmt.Sprintf("RIFF call %d %s", i, strings.Repeat("x", i*1000))
		want[fmt.Sprintf("%x", sha256.Sum256([]byte("OGG"+content)))]++
		wav := recordingAt(t, t.TempDir(), content) // the same base name in different directories
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := run([]string{wav}, cfg); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if fmt.Sprint(received) != fmt.Sprint(want) {
		t.Fatalf("recordings mixed up:\n got %v\nwant %v", received, want)
	}
	if left := leftovers(t); len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
}

func TestArgumentsAndConfigAreChecked(t *testing.T) {
	if err := run(nil, ""); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Fatal("missing argument accepted")
	}
	fakeFFmpeg(t, "")
	if run([]string{"relative.wav"}, env(t, "http://127.0.0.1:1")) == nil {
		t.Fatal("relative path accepted")
	}
	if run([]string{filepath.Join(t.TempDir(), "missing.wav")}, env(t, "http://127.0.0.1:1")) == nil {
		t.Fatal("missing recording accepted")
	}
	path := filepath.Join(t.TempDir(), ".env")
	_ = os.WriteFile(path, []byte("WEBHOOK_URL=\n"), 0600)
	if run([]string{"/x.wav"}, path) == nil {
		t.Fatal("missing webhook accepted")
	}
}

func BenchmarkSendVoice(b *testing.B) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(204)
	}))
	defer srv.Close()
	ogg := filepath.Join(b.TempDir(), "r.ogg")
	if err := os.WriteFile(ogg, make([]byte, 8<<20), 0600); err != nil { // ~17 min of call
		b.Fatal(err)
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if err := sendVoice(context.Background(), srv.URL, "t", ogg, "r.ogg"); err != nil {
			b.Fatal(err)
		}
	}
}
