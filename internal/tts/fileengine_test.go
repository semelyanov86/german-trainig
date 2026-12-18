package tts

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// fakeFFmpeg puts an ffmpeg on PATH that records its arguments and writes a
// small WAV to its last argument, or fails when FAKE_FFMPEG_FAIL is set.
func fakeFFmpeg(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"" + dir + "/args\"\n" +
		"[ -n \"$FAKE_FFMPEG_FAIL\" ] && { echo \"cannot read $3\" >&2; exit 1; }\n" +
		"for last; do :; done\nprintf 'RIFF' > \"$last\"\n"
	if err := os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	return dir
}

func TestRawPCMFormats(t *testing.T) {
	for _, tc := range []struct {
		contentType string
		want        []string
		ok          bool
	}{
		{"audio/L16; rate=16000; channels=1", []string{"-f", "s16be", "-ar", "16000", "-ac", "1"}, true},
		{"audio/l16", []string{"-f", "s16be", "-ar", "24000", "-ac", "1"}, true},
		{"AUDIO/PCM;rate=24000;channels=1", []string{"-f", "s16le", "-ar", "24000", "-ac", "1"}, true},
		{"audio/pcm; rate=-5; channels=1", nil, true},
		{"audio/pcm; rate=24000; channels=99", nil, true},
		{"audio/L16; rate=fast", nil, true},
		{"audio/pcm; rate=24000;-i=/etc/passwd", nil, false},
		{"audio/mpeg", nil, false},
		{"application/json", nil, false},
		{"audio/x-pcm-nope", nil, false},
		{";;", nil, false},
	} {
		got, ok, err := rawPCM(tc.contentType)
		if ok != tc.ok || !reflect.DeepEqual(got, tc.want) || (ok && (err != nil) != (got == nil)) {
			t.Errorf("%q: %v %v %v, want %v %v", tc.contentType, got, ok, err, tc.want, tc.ok)
		}
	}
}

func TestAudioLinksAreChecked(t *testing.T) {
	for _, link := range []string{
		"http://cdn.example.com/a.mp3",
		"https://user:pw@cdn.example.com/a.mp3",
		"https://127.0.0.1/a.mp3",
		"https://10.0.0.5/a.mp3",
		"https://[::1]/a.mp3",
		"https://169.254.169.254/latest/meta-data",
		"https://cdn.example.com:8443/a.mp3",
		"https://bücher.example/a.mp3",
		"https://" + strings.Repeat("a", 300) + ".com/a.mp3",
		"ftp://cdn.example.com/a.mp3",
	} {
		if _, err := checkAudioLink(link); err == nil {
			t.Errorf("%s accepted", link)
		}
	}
	if _, err := checkAudioLink("https://cdn.example.com/audio/a.mp3?sig=1"); err != nil {
		t.Fatalf("public https link refused: %v", err)
	}
	// A name that passes the link check but resolves to loopback is refused
	// at dial time, before a connection exists.
	dial := downloadClient.Transport.(*http.Transport).DialContext
	if conn, err := dial(context.Background(), "tcp", "localhost:443"); err == nil || !strings.Contains(err.Error(), "non-public") {
		if conn != nil {
			_ = conn.Close()
		}
		t.Fatalf("loopback dial: %v", err)
	}
}

func TestRequestsAreValidJSONAndRedirectsAreRefused(t *testing.T) {
	fakeFFmpeg(t)
	text := "Er sagte: \"Nein\" \\ \x07\u2028 und ging. Привет <|emotion:joy|>"
	for _, status := range []int{0, 301, 302, 307, 308} {
		leaked := make(chan string, 1)
		elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			leaked <- r.Header.Get("xi-api-key")
		}))
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["text"] != text || body["model_id"] != "eleven_v3\"x" {
				t.Errorf("request body: %v %v", body, err)
			}
			if r.URL.EscapedPath() != "/v1/text-to-speech/voice%2F..%2Fid" {
				t.Errorf("voice id not escaped: %s", r.URL.EscapedPath())
			}
			if status != 0 {
				http.Redirect(w, r, elsewhere.URL+"/steal", status)
				return
			}
			_, _ = io.WriteString(w, "ID3 audio")
		}))
		e := &ElevenLabsSynth{cfg: Config{TempDir: t.TempDir(), SessionID: "1", ElevenAPIKey: "secret-key", ElevenVoiceID: "voice/../id", ElevenModel: "eleven_v3\"x"},
			logger: log.New(io.Discard, "", 0), endpoint: srv.URL + "/v1/text-to-speech/"}
		path, files, err := e.Synthesize(context.Background(), text)
		srv.Close()
		elsewhere.Close()
		select {
		case key := <-leaked:
			t.Fatalf("HTTP %d followed, key %q sent elsewhere", status, key)
		default:
		}
		if status == 0 {
			if err != nil || path == "" || len(files) != 2 {
				t.Fatalf("synthesis: %q %v %v", path, files, err)
			}
			for _, f := range files {
				if info, err := os.Stat(f); err != nil || info.Mode().Perm() != 0600 {
					t.Fatalf("%s: %v %v", f, info, err)
				}
			}
		} else if err == nil || path != "" {
			t.Fatalf("HTTP %d accepted: %q", status, path)
		}
	}
}

func TestFailedConversionReturnsItsFilesAndNoPlayableAudio(t *testing.T) {
	fakeFFmpeg(t)
	t.Setenv("FAKE_FFMPEG_FAIL", "1")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"audio":"`+base64.StdEncoding.EncodeToString([]byte("mp3 bytes"))+`"}`)
	}))
	defer srv.Close()
	dir := t.TempDir()
	p := &PolzaSynth{cfg: Config{TempDir: dir, SessionID: "1"}, logger: log.New(io.Discard, "", 0), endpoint: srv.URL}
	path, files, err := p.Synthesize(context.Background(), "Hallo")
	if err == nil || path != "" || len(files) != 2 {
		t.Fatalf("path=%q files=%v err=%v", path, files, err)
	}
	if strings.Contains(err.Error(), dir) {
		t.Fatalf("ffmpeg output with paths reached the error: %v", err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 2 {
		t.Fatalf("partial files not all reported: %v", entries)
	}
}

func TestPCMReplyIsDecodedWithItsByteOrder(t *testing.T) {
	ffmpeg := fakeFFmpeg(t)
	for contentType, format := range map[string]string{"audio/L16;rate=16000;channels=1": "s16be", "audio/pcm;rate=24000;channels=1": "s16le"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", contentType)
			_, _ = w.Write(make([]byte, 3200))
		}))
		o := &OpenRouterSynth{cfg: Config{TempDir: t.TempDir(), SessionID: "1"}, logger: log.New(io.Discard, "", 0), endpoint: srv.URL}
		_, _, err := o.Synthesize(context.Background(), "Hallo")
		srv.Close()
		args, _ := os.ReadFile(filepath.Join(ffmpeg, "args"))
		if err != nil || !strings.Contains(string(args), "-f\n"+format+"\n") || !strings.Contains(string(args), "-nostdin") {
			t.Fatalf("%s: ffmpeg args %q, err %v", contentType, args, err)
		}
	}
}

func TestOversizedAudioIsRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunk := make([]byte, 1<<20)
		for i := 0; i <= maxAudioBytes>>20; i++ {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	o := &OpenAISynth{cfg: Config{TempDir: t.TempDir(), SessionID: "1"}, logger: log.New(io.Discard, "", 0), endpoint: srv.URL}
	if _, _, err := o.Synthesize(context.Background(), "Hallo"); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversized audio: %v", err)
	}
}

func TestUnknownTTSEngineIsRefused(t *testing.T) {
	synth, _ := New("pipr", Config{}, log.New(io.Discard, "", 0))
	if _, _, err := synth.Synthesize(context.Background(), "Hallo"); err == nil || !strings.Contains(err.Error(), "unknown TTS engine") {
		t.Fatalf("typo synthesized: %v", err)
	}
	if !KnownEngine("") || !KnownEngine("custom") || KnownEngine("pipr") {
		t.Fatal("KnownEngine")
	}
}

func TestBrokenErrorBodyKeepsTheStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, "partial")
		// The handler returns: the connection closes 993 bytes short.
	}))
	defer srv.Close()
	_, _, err := requestAudio(context.Background(), "openai", srv.URL, nil, map[string]string{"input": "Hallo"})
	if err == nil || !strings.Contains(err.Error(), "HTTP 502") || !strings.Contains(err.Error(), "error body unreadable") {
		t.Fatalf("status or cause lost: %v", err)
	}
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A signed audio link, and the signed redirect the CDN answers with, must not
// reach the call log through the error of a refused redirect.
func TestRefusedAudioRedirectNamesNoURL(t *testing.T) {
	saved := downloadClient.Transport
	t.Cleanup(func() { downloadClient.Transport = saved })
	for location, want := range map[string]string{
		"https://cdn.example:8443/a.mp3?sig=REDIRECT-SENTINEL": "non-standard port",        // refused by the link check
		"/bad%zz?sig=REDIRECT-SENTINEL":                        "failed to parse Location", // net/http quotes it in the cause
	} {
		downloadClient.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusFound, Request: r, Body: io.NopCloser(strings.NewReader("")),
				Header: http.Header{"Location": {location}}}, nil
		})
		err := downloadAudio(context.Background(), "openrouter", "https://cdn.example/a.mp3?sig=LINK-SENTINEL", filepath.Join(t.TempDir(), "a.mp3"))
		if err == nil || strings.Contains(err.Error(), "SENTINEL") || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: err=%v", location, err)
		}
	}
}
