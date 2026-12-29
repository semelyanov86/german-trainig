package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The tests below run a whole call process: this test binary, re-executed
// with GT_CALL_HELPER set, plays the AGI program, and the test plays Asterisk
// on real pipes. Signals and a closed stdout behave as they do in production
// only in a separate process.

func TestCallProcessHelper(t *testing.T) {
	dir := os.Getenv("GT_CALL_HELPER")
	if dir == "" {
		t.Skip("run by the process tests")
	}
	original := http.DefaultTransport
	http.DefaultTransport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if strings.HasPrefix(req.URL.Host, "127.0.0.1") {
			return original.RoundTrip(req) // the test's webhook
		}
		body, _ := io.ReadAll(req.Body)
		reply := `{"choices":[{"message":{"content":"Antwort."},"finish_reason":"stop"}]}`
		switch {
		case req.URL.Path == "/api/v1/transcribe":
			reply = `{"text":"Ich bin heute müde."}`
		case bytes.Contains(body, []byte("REPORT PROMPT")):
			reply = `{"choices":[{"message":{"content":"Bericht."},"finish_reason":"stop"}]}`
		case bytes.Contains(body, []byte("müde")):
			<-req.Context().Done() // the model is slow; the caller hangs up
			return nil, req.Context().Err()
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(reply)), Request: req}, nil
	})
	if grace, err := time.ParseDuration(os.Getenv("GT_HANGUP_GRACE")); err == nil {
		hangupReplyGrace = grace
	}
	code := run(nil, filepath.Join(dir, ".env"))
	_ = os.WriteFile(filepath.Join(dir, "exited"), []byte(fmt.Sprint(code)), 0600)
	os.Exit(code)
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// callProcess is a running call process and the Asterisk end of its pipes.
type callProcess struct {
	t        *testing.T
	dir      string
	cmd      *exec.Cmd
	stdin    *os.File
	stdout   *os.File
	lines    chan string
	mu       sync.Mutex
	commands []string
	webhook  chan string
	stderr   bytes.Buffer
}

func startCall(t *testing.T, summary bool, extraEnv ...string) *callProcess {
	t.Helper()
	p := launchCall(t, summary, extraEnv...)
	p.sendVars()
	return p
}

// sendVars hands the process its AGI environment; it sends its first command
// once it has read it.
func (p *callProcess) sendVars() {
	_, _ = io.WriteString(p.stdin, "agi_uniqueid: 1790507489.16\nagi_channel: PJSIP/test\n\n")
}

// launchCall starts the call process without its AGI environment yet.
func launchCall(t *testing.T, summary bool, extraEnv ...string) *callProcess {
	t.Helper()
	dir := t.TempDir()
	history := filepath.Join(dir, "history")
	if err := os.Mkdir(history, 0700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"tutor.md":  "Respond.",
		"report.md": "REPORT PROMPT",
		// Speech binaries that write an empty output file and exit.
		"bin/piper":  "#!/bin/sh\nfor output; do :; done\n: > \"$output\"\n",
		"bin/ffmpeg": "#!/bin/sh\nfor output; do :; done\n: > \"$output\"\n",
	} {
		path := filepath.Join(dir, name)
		_ = os.MkdirAll(filepath.Dir(path), 0700)
		if err := os.WriteFile(path, []byte(content), 0700); err != nil {
			t.Fatal(err)
		}
	}
	p := &callProcess{t: t, dir: dir, lines: make(chan string, 64), webhook: make(chan string, 1)}
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		p.webhook <- string(body)
		w.WriteHeader(204)
	}))
	t.Cleanup(hook.Close)
	env := fmt.Sprintf("HISTORY_DIR=%s\nLOG_FILE=%s\nSKILL_FILE=%s\nSUMMARY_SKILL_FILE=%s\nSUMMARY_ENABLED=%t\n"+
		"NOTIFY_WEBHOOK_URL=%s\nLLM_ENGINE=openrouter\nLLM_SUMMARY_RETRIES=1\nSTT_ENGINE=custom\nCUSTOM_STT_URLS=https://stt.invalid\nCUSTOM_STT_TOKEN=test\nTTS_ENGINE=piper\n",
		history, filepath.Join(dir, "call.log"), filepath.Join(dir, "tutor.md"), filepath.Join(dir, "report.md"), summary, hook.URL)
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(env), 0600); err != nil {
		t.Fatal(err)
	}

	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	p.cmd = exec.Command(os.Args[0], "-test.run=^TestCallProcessHelper$")
	p.cmd.Env = append(append(os.Environ(), "GT_CALL_HELPER="+dir, "PATH="+filepath.Join(dir, "bin")+":/usr/bin:/bin"), extraEnv...)
	p.cmd.Stdin, p.cmd.Stdout, p.cmd.Stderr = inR, outW, &p.stderr
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = inR.Close()
	_ = outW.Close()
	p.stdin, p.stdout = inW, outR
	t.Cleanup(func() {
		_ = p.cmd.Process.Kill()
		_ = inW.Close()
		_ = outR.Close()
	})
	go func() {
		sc := bufio.NewScanner(outR)
		for sc.Scan() {
			p.mu.Lock()
			p.commands = append(p.commands, sc.Text())
			p.mu.Unlock()
			p.lines <- sc.Text()
		}
		close(p.lines)
	}()
	return p
}

// expect waits for the next command and checks its start.
func (p *callProcess) expect(prefix string) string {
	p.t.Helper()
	select {
	case line, ok := <-p.lines:
		if !ok || !strings.HasPrefix(line, prefix) {
			p.t.Fatalf("got %q (open=%v), want %q\n%s", line, ok, prefix, p.log())
		}
		return line
	case <-time.After(10 * time.Second):
		p.t.Fatalf("no %q\n%s", prefix, p.log())
	}
	return ""
}

func (p *callProcess) reply(line string) {
	if _, err := io.WriteString(p.stdin, line+"\n"); err != nil {
		p.t.Fatal(err)
	}
}

func (p *callProcess) wait() *os.ProcessState {
	p.t.Helper()
	done := make(chan error, 1)
	go func() { done <- p.cmd.Wait() }()
	select {
	case err := <-done:
		// A non-zero exit is an ExitError, which the callers judge from the
		// returned state; any other error means the process never ran.
		var exit *exec.ExitError
		if err != nil && !errors.As(err, &exit) {
			p.t.Fatalf("wait: %v", err)
		}
	case <-time.After(15 * time.Second):
		p.t.Fatalf("call process did not exit\n%s", p.log())
	}
	return p.cmd.ProcessState
}

func (p *callProcess) log() string {
	data, _ := os.ReadFile(filepath.Join(p.dir, "call.log"))
	return string(data) + "\n--- stderr ---\n" + p.stderr.String()
}

// finished checks the process ended through its own cleanup.
func (p *callProcess) finished(state *os.ProcessState) {
	p.t.Helper()
	if status, ok := state.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		p.t.Fatalf("killed by %v\n%s", status.Signal(), p.log())
	}
	if code, err := os.ReadFile(filepath.Join(p.dir, "exited")); err != nil || string(code) != "0" {
		p.t.Fatalf("no orderly exit (%q, %v)\n%s", code, err, p.log())
	}
	entries, _ := os.ReadDir(filepath.Join(p.dir, "history"))
	for _, e := range entries {
		// The lock files of the request limit stay, and hold nothing.
		if info, err := e.Info(); err == nil && strings.HasSuffix(e.Name(), ".lock") && info.Size() == 0 {
			continue
		}
		p.t.Fatalf("session files left: %v", entries)
	}
	if !strings.Contains(p.log(), "Cleanup complete") {
		p.t.Fatalf("cleanup did not run\n%s", p.log())
	}
	info, err := os.Stat(filepath.Join(p.dir, "call.log"))
	if err != nil || info.Mode().Perm() != 0600 {
		p.t.Fatalf("log mode %v %v", info, err)
	}
}

func TestClosedStdoutEndsTheCallThroughItsCleanup(t *testing.T) {
	p := launchCall(t, false)
	// Asterisk is gone before the process can write anything: its first
	// command hits a broken pipe, whatever the scheduling.
	_ = p.stdout.Close()
	p.sendVars()
	state := p.wait()
	p.finished(state)
	if !strings.Contains(p.log(), "disconnect=write_error") {
		t.Fatalf("broken pipe not recorded\n%s", p.log())
	}
}

func TestSIGTERMReleasesACommandWaitingForItsReply(t *testing.T) {
	p := startCall(t, true)
	p.expect("ANSWER")
	p.reply("200 result=0")
	p.expect("EXEC StartMusicOnHold")
	// Asterisk never answers; the process is told to stop.
	time.Sleep(100 * time.Millisecond)
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	state := p.wait()
	p.finished(state)
	got := p.log()
	if !strings.Contains(got, "reason=terminated") || !strings.Contains(got, "disconnect=terminated") {
		t.Fatalf("termination not recorded\n%s", got)
	}
	if strings.Contains(got, "Summary: generating") {
		t.Fatalf("report started after SIGTERM\n%s", got)
	}
}

func TestSIGHUPCancelsTheTurnAndStillDeliversTheReport(t *testing.T) {
	p := startCall(t, true)
	p.expect("ANSWER")
	p.reply("200 result=0")
	p.expect("EXEC StartMusicOnHold")
	p.reply("200 result=0")
	p.expect("CHANNEL STATUS")
	p.reply("200 result=6")
	p.expect("EXEC StopMusicOnHold")
	p.reply("200 result=0")
	p.expect("STREAM FILE")
	p.reply("200 result=0 endpos=8000")
	record := p.expect("RECORD FILE")
	writeWAV(t, strings.Fields(record)[2]+".wav", 16000)
	p.reply("200 result=0 (timeout) endpos=16000")
	p.expect("EXEC StartMusicOnHold")
	p.reply("200 result=0")
	p.expect("CHANNEL STATUS") // after STT; the model now hangs
	p.reply("200 result=6")
	time.Sleep(200 * time.Millisecond)
	if err := p.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	select {
	case report := <-p.webhook:
		if !strings.Contains(report, "Bericht.") {
			t.Fatalf("report %q", report)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("no report after SIGHUP\n%s", p.log())
	}
	state := p.wait()
	p.finished(state)
	p.mu.Lock()
	last := p.commands[len(p.commands)-1]
	p.mu.Unlock()
	if last != "CHANNEL STATUS" || !strings.Contains(p.log(), "disconnect=signal_hangup") {
		t.Fatalf("commands after SIGHUP (last %q)\n%s", last, p.log())
	}
}

// With AGISIGHUP=yes the hangup arrives as SIGHUP. Asterisk answers a RECORD
// FILE on a hung-up channel at once; if that reply never comes, the call still
// ends after a short grace instead of the recording's full length, through its
// cleanup, and the recording made so far is measured from the WAV.
func TestSIGHUPDuringARecordingWithoutItsReply(t *testing.T) {
	p := startCall(t, false, "GT_HANGUP_GRACE=300ms")
	p.expect("ANSWER")
	p.reply("200 result=0")
	p.expect("EXEC StartMusicOnHold")
	p.reply("200 result=0")
	p.expect("CHANNEL STATUS")
	p.reply("200 result=6")
	p.expect("EXEC StopMusicOnHold")
	p.reply("200 result=0")
	p.expect("STREAM FILE")
	p.reply("200 result=0 endpos=8000")
	record := p.expect("RECORD FILE")
	writeWAV(t, strings.Fields(record)[2]+".wav", 16000)
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	if err := p.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	state := p.wait() // the recording alone would hold it for 180s
	p.finished(state)
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("exited %v after SIGHUP", took)
	}
	p.mu.Lock()
	last := p.commands[len(p.commands)-1]
	p.mu.Unlock()
	if !strings.HasPrefix(last, "RECORD FILE") || !strings.Contains(p.log(), "disconnect=signal_hangup") {
		t.Fatalf("commands after SIGHUP (last %q)\n%s", last, p.log())
	}
}

func TestReplyBodyOfAProcessTestIsJSON(t *testing.T) {
	// Guards the fixture above: the fake model reply must parse as the
	// client expects, or every process test fails for the wrong reason.
	var v struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
		}
	}
	if err := json.Unmarshal([]byte(`{"choices":[{"message":{"content":"Antwort."},"finish_reason":"stop"}]}`), &v); err != nil || v.Choices[0].FinishReason != "stop" {
		t.Fatal(err)
	}
}
