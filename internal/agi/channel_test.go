package agi

import (
	"bytes"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type brokenIO struct{}

func (brokenIO) Read([]byte) (int, error)  { return 0, errors.New("private read error") }
func (brokenIO) Write([]byte) (int, error) { return 0, errors.New("private write error") }

// readGuard fails the test when the channel reads stdin: after a failed write
// no reply can be on its way.
type readGuard struct{ t *testing.T }

func (r readGuard) Read([]byte) (int, error) {
	r.t.Error("reply read after a failed write")
	return 0, io.EOF
}

type shortWriter struct{}

func (shortWriter) Write(p []byte) (int, error) { return len(p) / 2, nil }

func quiet() *log.Logger { return log.New(io.Discard, "", 0) }

func TestChannelDiagnosticsPreserveProtocolBehavior(t *testing.T) {
	for _, tc := range []struct {
		name, input, disconnect string
		alive                   bool
		status, result          int
		resultKnown             bool
	}{
		{"normal numeric collision", "200 result=25119 endpos=511040\n", "none", true, 200, 25119, true},
		{"silence ended the recording", "200 result=25119 (timeout) endpos=967040\n", "none", true, 200, 25119, true},
		{"record failure", "200 result=-1 endpos=16000\n", "none", true, 200, -1, true},
		{"record write failure", "200 result=-1 (writefile)\n", "none", true, 200, -1, true},
		{"record hangup", "200 result=-1 (hangup) endpos=16000\n", "reply_hangup", false, 200, -1, true},
		{"Asterisk hangup with reply", "HANGUP\n200 result=-1 endpos=16000\n", "asterisk_hangup", false, 200, -1, true},
		{"Asterisk hangup then EOF", "HANGUP\n", "asterisk_hangup", false, 0, 0, false},
		{"dead channel", "511 Command Not Permitted on a dead channel\n", "dead_channel", false, 511, 0, false},
		{"EOF", "", "input_eof", false, 0, 0, false},
		{"truncated reply at EOF", "200 result=0", "input_eof", false, 0, 0, false},
		{"garbage instead of a reply", "agi_request: stray\n", "protocol_error", false, 0, 0, false},
		{"CRLF reply", "200 result=0 endpos=8000\r\n", "none", true, 200, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent bytes.Buffer
			ch := NewChannel(strings.NewReader(tc.input), &sent, quiet())
			ch.Record("/private/session/audio", 150000, 5)
			got := ch.Diagnostics()
			if ch.IsAlive() != tc.alive || got.Command != "record" || got.Disconnect != tc.disconnect || got.Status != tc.status || got.Result != tc.result || got.ResultKnown != tc.resultKnown {
				t.Fatalf("alive=%v diagnostics=%+v", ch.IsAlive(), got)
			}
			if !tc.alive {
				before := sent.String()
				ch.Cmd("HANGUP")
				if sent.String() != before || ch.Diagnostics() != got {
					t.Fatal("dead channel sent another command or lost its terminal diagnostics")
				}
			}
		})
	}
}

func TestChannelDiagnosticsClassifyIOFailuresWithoutPayloads(t *testing.T) {
	for _, tc := range []struct {
		reader io.Reader
		writer io.Writer
		want   string
	}{
		{brokenIO{}, io.Discard, "input_error"},
		{readGuard{t}, brokenIO{}, "write_error"},
		{readGuard{t}, shortWriter{}, "write_error"},
	} {
		ch := NewChannel(tc.reader, tc.writer, quiet())
		if r := ch.PlayAudio("/private/audio.sln"); r.Status != 0 {
			t.Fatalf("reply without a reply: %+v", r)
		}
		if got := ch.Diagnostics(); got.Disconnect != tc.want || got.Command != "playback" || ch.IsAlive() {
			t.Fatalf("incorrect I/O diagnostic: %+v, alive=%v", got, ch.IsAlive())
		}
	}
}

func TestChannelDiagnosticsResetResultForNextCommand(t *testing.T) {
	ch := NewChannel(strings.NewReader("200 result=25119\n510 Invalid or unknown command\n"), io.Discard, quiet())
	ch.PlayAudio("/private/audio")
	ch.Cmd("SECRET argument")
	if got := ch.Diagnostics(); got.Command != "other" || got.Status != 510 || got.Result != 0 || got.ResultKnown || got.Disconnect != "none" {
		t.Fatalf("stale playback result: %+v", got)
	}
}

func TestMultiLineReplyKeepsCommandsInStep(t *testing.T) {
	usage := "520-Invalid command syntax.  Proper usage follows:\n" +
		" Usage: STREAM FILE <filename> <escape_digits> [sample offset]\n" +
		"\n" +
		"200 result=0 looks like a reply but is help text\n" +
		"520 End of proper usage.\n"
	ch := NewChannel(strings.NewReader(usage+"200 result=0 endpos=8000\n"), io.Discard, quiet())
	if r := ch.Cmd("STREAM FILE"); r.Status != 520 || r.OK() || !ch.IsAlive() {
		t.Fatalf("usage reply: %+v alive=%v", r, ch.IsAlive())
	}
	if r := ch.PlayAudio("/tmp/next.sln"); !r.OK() || r.Result != 0 || !r.EndposKnown || r.Endpos != 8000 {
		t.Fatalf("next command got another command's reply: %+v", r)
	}
}

func TestMultiLineReplyIsBounded(t *testing.T) {
	for name, input := range map[string]string{
		"endless": "520-Usage follows:\n" + strings.Repeat("help\n", maxContinuationLines+1) + "520 End of proper usage.\n",
		"eof":     "520-Usage follows:\nhelp\n",
	} {
		ch := NewChannel(strings.NewReader(input), io.Discard, quiet())
		if r := ch.Cmd("STREAM FILE"); r.Status != 0 || ch.IsAlive() {
			t.Fatalf("%s: framing failure accepted: %+v", name, r)
		}
		want := map[string]string{"endless": "protocol_error", "eof": "input_eof"}[name]
		if got := ch.Diagnostics().Disconnect; got != want {
			t.Fatalf("%s: disconnect=%s, want %s", name, got, want)
		}
	}
}

func TestReadVarsRequiresTheClosingBlankLine(t *testing.T) {
	ch := NewChannel(strings.NewReader("agi_uniqueid: 1.2\nagi_channel: PJSIP/x\n\n200 result=0\n"), io.Discard, quiet())
	if err := ch.ReadVars(); err != nil || ch.Vars["agi_uniqueid"] != "1.2" || !ch.IsAlive() {
		t.Fatalf("complete environment: %v %v", err, ch.Vars)
	}
	if r := ch.Cmd("ANSWER"); !r.OK() {
		t.Fatalf("first reply lost: %+v", r)
	}
	ch = NewChannel(strings.NewReader("agi_uniqueid: 1.2\n"), io.Discard, quiet())
	if err := ch.ReadVars(); err == nil || ch.IsAlive() || ch.Diagnostics().Disconnect != "input_eof" {
		t.Fatalf("truncated environment accepted: err=%v alive=%v", err, ch.IsAlive())
	}
}

func TestUnsafeCommandsAreNotSent(t *testing.T) {
	var sent bytes.Buffer
	ch := NewChannel(readGuard{t}, &sent, quiet())
	ch.Cmd("STREAM FILE a \"\"\nHANGUP")
	ch.Record("/tmp/with space/rec", 1000, 5)
	ch.PlayAudio("/tmp/quote\"d.sln")
	if sent.Len() != 0 || !ch.IsAlive() {
		t.Fatalf("unsafe command sent: %q", sent.String())
	}
}

func TestProbeDetectsADeadChannel(t *testing.T) {
	var sent bytes.Buffer
	ch := NewChannel(strings.NewReader("200 result=6\n511 Command Not Permitted on a dead channel or intercept routine\n"), &sent, quiet())
	if !ch.Probe() {
		t.Fatal("live channel reported dead")
	}
	if ch.Probe() || ch.Diagnostics().Disconnect != "dead_channel" || ch.Diagnostics().Command != "status" {
		t.Fatalf("hangup not detected: %+v", ch.Diagnostics())
	}
	if sent.String() != "CHANNEL STATUS\nCHANNEL STATUS\n" {
		t.Fatalf("probe commands: %q", sent.String())
	}
}

// A state other than Up means the caller is gone; a reply without a state
// proves nothing and leaves the channel as it was.
func TestProbeReadsTheChannelState(t *testing.T) {
	for _, tc := range []struct {
		reply      string
		alive      bool
		disconnect string
	}{
		{"200 result=6", true, "none"},
		{"200 result=0", false, "channel_down"},
		{"200 result=-1", false, "channel_down"},
		{"200 result=4", false, "channel_down"},
		{"200", true, "none"},
		{"510 Invalid or unknown command", true, "none"},
		{"511 Command Not Permitted on a dead channel or intercept routine", false, "dead_channel"},
	} {
		ch := NewChannel(strings.NewReader(tc.reply+"\n"), io.Discard, quiet())
		if ch.Probe() != tc.alive || ch.IsAlive() != tc.alive || ch.Diagnostics().Disconnect != tc.disconnect {
			t.Errorf("%q: alive=%v disconnect=%s", tc.reply, ch.IsAlive(), ch.Diagnostics().Disconnect)
		}
	}
}

func TestAbandonKeepsTheFirstReason(t *testing.T) {
	ch := NewChannel(strings.NewReader(""), io.Discard, quiet())
	ch.Abandon("signal_hangup")
	ch.Abandon("terminated")
	if ch.IsAlive() || ch.Diagnostics().Disconnect != "signal_hangup" {
		t.Fatalf("abandon: %+v", ch.Diagnostics())
	}
}

func TestParseReplyReadsWholeTokens(t *testing.T) {
	for _, tc := range []struct {
		line string
		want Reply
	}{
		{"200 result=0 endpos=8000", Reply{Status: 200, ResultKnown: true, Endpos: 8000, EndposKnown: true}},
		{"200 result=-1 (hangup) endpos=0", Reply{Status: 200, Result: -1, ResultKnown: true, EndposKnown: true, Note: "hangup"}},
		{"200 result=35 (dtmf) endpos=12000", Reply{Status: 200, Result: 35, ResultKnown: true, Endpos: 12000, EndposKnown: true, Note: "dtmf"}},
		{"200 xresult=5 notendpos=7", Reply{Status: 200}},
		{"200 result=abc endpos=-3", Reply{Status: 200}},
		{"511 Command Not Permitted on a dead channel", Reply{Status: 511}},
		{"20", Reply{}},
		{"abc result=0", Reply{}},
	} {
		if got := ParseReply(tc.line); got != tc.want {
			t.Errorf("ParseReply(%q) = %+v, want %+v", tc.line, got, tc.want)
		}
	}
}

// FuzzChannelFraming feeds arbitrary bytes as Asterisk's side of the pipe. The
// channel may give up on garbage, but it must never panic, never answer a
// command with a status outside 100-599, and never report a reply once dead.
func FuzzChannelFraming(f *testing.F) {
	for _, seed := range []string{
		"200 result=0\n", "HANGUP\n200 result=-1\n", "520-x\ny\n520 End\n", "511 dead\n",
		"200 result=-1 (hangup) endpos=5\n", "200 result=0", "\r\n", "999 x\n", "200-a\n200 b\n",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, input string) {
		ch := NewChannel(strings.NewReader(input), io.Discard, quiet())
		for i := 0; i < 4; i++ {
			wasAlive := ch.IsAlive()
			r := ch.PlayAudio("/tmp/piece.sln")
			if r.Status != 0 && (r.Status < 100 || r.Status > 599) {
				t.Fatalf("impossible status %d", r.Status)
			}
			if !wasAlive && r.Status != 0 {
				t.Fatal("reply on a dead channel")
			}
		}
	})
}

func TestReplyThatNeverComesEndsTheChannel(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	defer func() { _ = w.Close() }() // Asterisk keeps its end open but never answers
	ch := NewChannel(r, io.Discard, log.New(io.Discard, "", 0))
	if ch.input == nil {
		t.Skip("pipe without read deadlines on this platform")
	}
	ch.wait(time.Millisecond) // proves deadlines work before relying on them
	start := time.Now()
	reply := ch.cmd("ANSWER", 50*time.Millisecond)
	if reply.Status != 0 || ch.IsAlive() || ch.Diagnostics().Disconnect != "reply_timeout" {
		t.Fatalf("reply=%+v alive=%v diag=%+v", reply, ch.IsAlive(), ch.Diagnostics())
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("waited %v", took)
	}
	if ch.Cmd("HANGUP").Status != 0 {
		t.Fatal("command sent after a lost reply")
	}
}

// After SIGHUP a recording's reply has only the grace left, whether Hurry
// comes while the command waits or before it starts.
func TestHurryShortensAWaitForAReplyThatNeverComes(t *testing.T) {
	for _, early := range []bool{false, true} {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		ch := NewChannel(r, io.Discard, log.New(io.Discard, "", 0))
		if ch.input == nil {
			t.Skip("pipe without read deadlines on this platform")
		}
		if early {
			ch.Hurry(50 * time.Millisecond)
		} else {
			time.AfterFunc(50*time.Millisecond, func() { ch.Hurry(50 * time.Millisecond) })
		}
		start := time.Now()
		reply := ch.Record("/tmp/user_0", 900000, 5) // waits 930s without Hurry
		took := time.Since(start)
		_ = r.Close()
		_ = w.Close()
		if reply.Status != 0 || ch.IsAlive() || ch.Diagnostics().Disconnect != "signal_hangup" || took > 2*time.Second {
			t.Fatalf("early=%v reply=%+v diag=%+v after %v", early, reply, ch.Diagnostics(), took)
		}
	}
}

// A second SIGHUP does not extend the wait the first one set.
func TestRepeatedHurryKeepsTheFirstLimit(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	defer func() { _ = w.Close() }()
	ch := NewChannel(r, io.Discard, log.New(io.Discard, "", 0))
	if ch.input == nil {
		t.Skip("pipe without read deadlines on this platform")
	}
	ch.Hurry(100 * time.Millisecond)
	time.AfterFunc(50*time.Millisecond, func() { ch.Hurry(5 * time.Second) })
	start := time.Now()
	reply := ch.Record("/tmp/user_0", 900000, 5)
	if took := time.Since(start); reply.Status != 0 || took > 2*time.Second {
		t.Fatalf("reply=%+v after %v", reply, took)
	}
}

// A reply that does come in time is read as usual after Hurry.
func TestHurryKeepsAReplyThatComes(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	defer func() { _ = w.Close() }()
	ch := NewChannel(r, io.Discard, log.New(io.Discard, "", 0))
	ch.Hurry(time.Second)
	go func() {
		time.Sleep(20 * time.Millisecond)
		_, _ = io.WriteString(w, "200 result=-1 (hangup) endpos=16000\n")
	}()
	reply := ch.Record("/tmp/user_0", 900000, 5)
	if !reply.EndposKnown || reply.Endpos != 16000 || ch.Diagnostics().Disconnect != "reply_hangup" {
		t.Fatalf("reply=%+v diag=%+v", reply, ch.Diagnostics())
	}
}

func TestMediaWaitFollowsTheMediaLength(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	defer func() { _ = w.Close() }()
	go func() {
		time.Sleep(150 * time.Millisecond) // longer than nothing, shorter than the slack
		_, _ = io.WriteString(w, "200 result=0 endpos=16000\n")
	}()
	ch := NewChannel(r, io.Discard, log.New(io.Discard, "", 0))
	path := filepath.Join(t.TempDir(), "reply_00.sln")
	if err := os.WriteFile(path, make([]byte, 32000), 0600); err != nil {
		t.Fatal(err)
	}
	if reply := ch.PlayAudio(path); !reply.OK() || !ch.IsAlive() {
		t.Fatalf("playback reply %+v", reply)
	}
}
