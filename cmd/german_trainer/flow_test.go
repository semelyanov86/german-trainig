package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"german-trainer/internal/agi"
	"german-trainer/internal/config"
	"german-trainer/internal/diaglog"
	"german-trainer/internal/llm"
	"german-trainer/internal/session"
	"german-trainer/internal/summary"
	"german-trainer/internal/tts"
)

func testLifetime() lifetime {
	return lifetime{live: context.Background(), all: context.Background()}
}

// writeWAV writes a recording of n samples, as Asterisk would.
func writeWAV(t *testing.T, path string, n int) {
	t.Helper()
	var wav bytes.Buffer
	wav.WriteString("RIFF")
	_ = binary.Write(&wav, binary.LittleEndian, uint32(36+n*2))
	wav.WriteString("WAVEfmt ")
	_ = binary.Write(&wav, binary.LittleEndian, uint32(16))
	_ = binary.Write(&wav, binary.LittleEndian, []uint16{1, 1}) // PCM, mono
	_ = binary.Write(&wav, binary.LittleEndian, []uint32{8000, 16000})
	_ = binary.Write(&wav, binary.LittleEndian, []uint16{2, 16})
	wav.WriteString("data")
	_ = binary.Write(&wav, binary.LittleEndian, uint32(n*2))
	wav.Write(make([]byte, n*2))
	if err := os.WriteFile(path, wav.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
}

// take is one RECORD FILE outcome of the fake Asterisk.
type take struct {
	reply   string // the reply line(s), without the final newline
	samples int    // the WAV to leave behind; 0 leaves none
}

func speech(samples int) take {
	return take{reply: fmt.Sprintf("200 result=0 (timeout) endpos=%d", samples), samples: samples}
}

// asterisk is a scripted Asterisk on the other end of the AGI pipes. Every
// command's reply is queued when the command is written, as Asterisk would
// answer it.
type asterisk struct {
	t        *testing.T
	mu       sync.Mutex
	out      bytes.Buffer
	commands []string
	takes    []take
	// status answers CHANNEL STATUS; play answers STREAM FILE (n counts
	// playbacks from 1).
	status func() string
	play   func(n int, cmd string) string
	plays  int
}

func newAsterisk(t *testing.T, takes ...take) *asterisk {
	return &asterisk{t: t, takes: takes, status: func() string { return "200 result=6" },
		play: func(int, string) string { return "200 result=0 endpos=8000" }}
}

func (a *asterisk) Read(p []byte) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.out.Read(p)
}

func (a *asterisk) Write(p []byte) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	cmd := strings.TrimSuffix(string(p), "\n")
	a.commands = append(a.commands, cmd)
	reply := "200 result=0"
	switch {
	case strings.HasPrefix(cmd, "RECORD FILE "):
		if len(a.takes) == 0 {
			reply = "200 result=-1 (hangup) endpos=0"
			break
		}
		tk := a.takes[0]
		a.takes = a.takes[1:]
		if tk.samples > 0 {
			writeWAV(a.t, strings.Fields(cmd)[2]+".wav", tk.samples)
		}
		reply = tk.reply
	case strings.HasPrefix(cmd, "STREAM FILE "):
		a.plays++
		reply = a.play(a.plays, cmd)
	case cmd == "CHANNEL STATUS":
		reply = a.status()
	}
	a.out.WriteString(reply + "\n")
	return len(p), nil
}

func (a *asterisk) sent() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.commands...)
}

func (a *asterisk) count(prefix string) int {
	n := 0
	for _, c := range a.sent() {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// fakeVoice speaks every text as one file in the session directory, or fails
// for the texts in fail.
type fakeVoice struct {
	mu     sync.Mutex
	dir    string
	fail   func(text string) error
	spoken []string
	closed int
	// blockAt makes the Speak call with this many texts already spoken wait
	// for its context instead of answering; 0 never blocks.
	blockAt int
}

func (v *fakeVoice) Speak(ctx context.Context, text string) (tts.Audio, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.blockAt > 0 && len(v.spoken) == v.blockAt {
		v.mu.Unlock()
		<-ctx.Done()
		v.mu.Lock()
		return &clipAudio{}, ctx.Err()
	}
	if v.fail != nil {
		if err := v.fail(text); err != nil {
			return &clipAudio{}, err
		}
	}
	v.spoken = append(v.spoken, text)
	path := filepath.Join(v.dir, fmt.Sprintf("reply_%d.wav", len(v.spoken)))
	if err := os.WriteFile(path, []byte("audio"), 0600); err != nil {
		return &clipAudio{}, err
	}
	return &clipAudio{paths: []string{path}, files: []string{path}}, nil
}

func (v *fakeVoice) Close() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.closed++
}

func (v *fakeVoice) said() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]string(nil), v.spoken...)
}

type clipAudio struct {
	paths, files []string
	stopped      bool
}

func (a *clipAudio) Next() (string, error) {
	if a.stopped || len(a.paths) == 0 {
		return "", nil
	}
	p := a.paths[0]
	a.paths = a.paths[1:]
	return p, nil
}
func (a *clipAudio) Files() []string { return a.files }
func (a *clipAudio) Stop()           { a.stopped = true }

// model answers every dialog call, or fails while err is set.
type model struct {
	mu     sync.Mutex
	calls  []string
	err    error
	answer func(ctx context.Context, content string) (string, error)
}

func (m *model) Complete(ctx context.Context, _ string, messages []llm.Message) (string, error) {
	m.mu.Lock()
	m.calls = append(m.calls, messages[len(messages)-1].Content)
	err, answer := m.err, m.answer
	m.mu.Unlock()
	if answer != nil {
		return answer(ctx, messages[len(messages)-1].Content)
	}
	if err != nil {
		return "", err
	}
	return "Antwort.", nil
}

func (m *model) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.calls)
}

type ears struct {
	mu    sync.Mutex
	calls int
	text  string
	err   error
	block bool
}

func (e *ears) Transcribe(ctx context.Context, _ string) (string, error) {
	e.mu.Lock()
	e.calls++
	text, err, block := e.text, e.err, e.block
	e.mu.Unlock()
	if block {
		<-ctx.Done()
		return "", ctx.Err()
	}
	return text, err
}

func (e *ears) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls
}

type flow struct {
	c     *conversation
	ast   *asterisk
	voice *fakeVoice
	model *model
	ears  *ears
	log   *syncBuffer
	sess  *session.Session
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func testConfig() *config.Config {
	return &config.Config{Scenario: config.Scenario{
		ProfileID: "german", Language: "de", HistoryRole: "Tutor", MaxRecordSeconds: 150, SummaryMode: "analysis",
		SilencePrompt: "Sag was.", SilenceLine: "SILENCE", GlitchLine: "GLITCH", OutageLine: "OUTAGE", LogUtterances: true,
	}}
}

func newFlow(t *testing.T, cfg *config.Config, ast *asterisk, private bool) *flow {
	t.Helper()
	out := &syncBuffer{}
	var logger *log.Logger
	if private {
		logger = log.New(diaglog.Writer{Output: out, ProfileID: "psychologist"}, "", log.LstdFlags)
	} else {
		logger = log.New(out, "", 0)
	}
	sess, err := session.New(t.TempDir(), logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sess.Cleanup)
	if cfg.SummaryMode == "transcript_advice" {
		sess.SpokenRole = cfg.HistoryRole
	}
	ast.out.WriteString("agi_uniqueid: 1790507489.16\n\n")
	ch := agi.NewChannel(ast, ast, logger)
	if err := ch.ReadVars(); err != nil {
		t.Fatal(err)
	}
	f := &flow{ast: ast, voice: &fakeVoice{dir: sess.TempDir}, model: &model{}, ears: &ears{text: "Ich bin heute müde."}, log: out, sess: sess}
	f.c = &conversation{ch: ch, sess: sess, cfg: cfg, logger: logger, call: newCallDiagnostics(logger, ch.Vars["agi_uniqueid"]),
		life: testLifetime(), transcriber: f.ears, voice: f.voice, dialog: llm.NewConversation(f.model, "system")}
	return f
}

func (f *flow) history(t *testing.T) string {
	t.Helper()
	h, err := f.sess.ReadHistory()
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestCallPlaysGreetingAndRepliesUntilTheCallerHangsUp(t *testing.T) {
	f := newFlow(t, testConfig(), newAsterisk(t, speech(16000), speech(16000)), false)
	f.c.complete("Begrüße.", nil)
	said := f.voice.said()
	if len(said) != 3 || said[0] != "Antwort." || f.ears.count() != 2 || f.model.count() != 3 {
		t.Fatalf("said=%v stt=%d model=%d", said, f.ears.count(), f.model.count())
	}
	if f.ast.count("HANGUP") != 0 || !strings.Contains(f.log.String(), "disconnect=reply_hangup") || f.voice.closed != 1 {
		t.Fatalf("hangup handling: %v\n%s", f.ast.sent(), f.log.String())
	}
	// Each utterance reaches the model once: the history before it, then it.
	if strings.Count(f.model.calls[1], "Ich bin heute müde.") != 1 {
		t.Fatalf("utterance sent twice: %q", f.model.calls[1])
	}
	if entries, _ := os.ReadDir(f.sess.TempDir); len(entries) != 1 {
		t.Fatalf("played and transcribed audio left on disk: %v", entries)
	}
}

func TestSynthesisFailureOnALiveLineIsNeverSilence(t *testing.T) {
	t.Run("the glitch line covers a failed reply", func(t *testing.T) {
		f := newFlow(t, testConfig(), newAsterisk(t, speech(16000)), false)
		f.voice.fail = func(text string) error {
			if text == "Antwort." && len(f.voice.spoken) == 1 { // the first reply after the greeting
				return errors.New("tts down")
			}
			return nil
		}
		f.c.complete("Begrüße.", nil)
		if said := f.voice.said(); len(said) != 2 || said[1] != "GLITCH" {
			t.Fatalf("said %v", said)
		}
		if strings.Contains(f.history(t), "Tutor: Antwort.\nUser") && strings.Count(f.history(t), "Tutor: Antwort.") != 1 {
			t.Fatalf("an unspoken reply entered the history: %q", f.history(t))
		}
	})
	t.Run("primary and fallback voice both fail", func(t *testing.T) {
		cfg := testConfig()
		cfg.FailureSound = "custom/tts-down"
		f := newFlow(t, cfg, newAsterisk(t, speech(16000), speech(16000)), false)
		f.voice.fail = func(text string) error {
			if text == "Begrüße." || len(f.voice.spoken) >= 1 {
				return errors.New("both voices failed")
			}
			return nil
		}
		f.c.complete("Begrüße.", nil)
		sent := f.ast.sent()
		if f.ast.count("RECORD FILE") != 1 || f.ast.count("STREAM FILE custom/tts-down") != 1 || sent[len(sent)-1] != "HANGUP" {
			t.Fatalf("no clean end after the voice failed: %v", sent)
		}
		if !strings.Contains(f.log.String(), "reason=tts_failed") || strings.Count(f.history(t), "Tutor:") != 1 {
			t.Fatalf("log=%s history=%q", f.log.String(), f.history(t))
		}
	})
}

func TestPlaybackResultsAreClassified(t *testing.T) {
	for _, tc := range []struct {
		name, play, status string
		hangup             bool // the call ended at the greeting, as a hangup
		glitch             bool // the caller heard the glitch line after the failure
	}{
		{"-1 on a live channel is a failure", "200 result=-1 endpos=0", "200 result=6", false, true},
		{"-1 and a dead channel is a hangup", "200 result=-1 endpos=0", "511 Command Not Permitted on a dead channel", true, false},
		{"a reply without a status", "garbage", "200 result=6", true, false},
		{"511", "511 Command Not Permitted on a dead channel", "200 result=6", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ast := newAsterisk(t, speech(16000))
			ast.play = func(n int, _ string) string {
				if n == 1 {
					return tc.play
				}
				return "200 result=0"
			}
			ast.status = func() string { return tc.status }
			f := newFlow(t, testConfig(), ast, false)
			f.c.complete("Begrüße.", nil)
			said := f.voice.said()
			if tc.glitch != (len(said) > 1 && said[1] == "GLITCH") || tc.hangup != (ast.count("RECORD FILE") == 0) || ast.count("HANGUP") != 0 {
				t.Fatalf("said=%v sent=%v", said, ast.sent())
			}
			if tc.hangup && f.history(t) != "" {
				t.Fatalf("a greeting nobody heard entered the history: %q", f.history(t))
			}
		})
	}
}

func TestRecordingOutcomes(t *testing.T) {
	t.Run("hangup label ends the call without HANGUP", func(t *testing.T) {
		f := newFlow(t, testConfig(), newAsterisk(t, take{reply: "200 result=-1 (hangup) endpos=16000", samples: 16000}), true)
		f.c.complete("Begrüße.", nil)
		got := f.log.String()
		if f.ast.count("HANGUP") != 0 || !strings.Contains(got, "disconnect=reply_hangup") || !strings.Contains(got, "hangup_requested=false") {
			t.Fatalf("%v\n%s", f.ast.sent(), got)
		}
	})
	t.Run("missing WAV is a spoken failure and three end the call", func(t *testing.T) {
		ok := take{reply: "200 result=0 (timeout) endpos=16000"} // no file written
		f := newFlow(t, testConfig(), newAsterisk(t, ok, ok, ok, ok), false)
		f.c.complete("Begrüße.", nil)
		said := f.voice.said()
		if strings.Join(said, ",") != "Antwort.,GLITCH,GLITCH,OUTAGE" || f.ast.count("RECORD FILE") != 3 || f.ears.count() != 0 {
			t.Fatalf("said=%v records=%d stt=%d", said, f.ast.count("RECORD FILE"), f.ears.count())
		}
		if !strings.Contains(f.log.String(), "reason=record_errors") {
			t.Fatal(f.log.String())
		}
	})
	t.Run("missing endpos falls back to the WAV length", func(t *testing.T) {
		f := newFlow(t, testConfig(), newAsterisk(t, take{reply: "200 result=0 (timeout)", samples: 4000}, take{reply: "200 result=0 (timeout)", samples: 16000}), false)
		f.c.complete("Begrüße.", nil)
		if f.ears.count() != 1 {
			t.Fatalf("short noise without endpos reached STT: %d calls", f.ears.count())
		}
	})
	t.Run("a failed recording on a live line is not a hangup", func(t *testing.T) {
		f := newFlow(t, testConfig(), newAsterisk(t, take{reply: "200 result=-1 (writefile) endpos=0"}, speech(16000)), false)
		f.c.complete("Begrüße.", nil)
		if said := f.voice.said(); len(said) < 3 || said[1] != "GLITCH" || f.ears.count() != 1 {
			t.Fatalf("said=%v stt=%d", said, f.ears.count())
		}
	})
}

func TestHangupBetweenStagesStopsPaidRequests(t *testing.T) {
	for _, tc := range []struct {
		name        string
		deadAfter   int // CHANNEL STATUS answers 511 from this probe on
		stt, models int // requests made in total
		voices      int
	}{
		// Probes: after the greeting's LLM (1), after STT (2), after the reply's LLM (3).
		{"during STT", 2, 1, 1, 1},
		{"during the model", 3, 1, 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ast := newAsterisk(t, speech(16000), speech(16000))
			probes := 0
			ast.status = func() string {
				probes++
				if probes >= tc.deadAfter {
					return "511 Command Not Permitted on a dead channel"
				}
				return "200 result=6"
			}
			cfg := testConfig()
			cfg.SummaryMode = "transcript_advice"
			f := newFlow(t, cfg, ast, false)
			f.c.complete("Begrüße.", nil)
			if f.ears.count() != tc.stt || f.model.count() != tc.models || len(f.voice.said()) != tc.voices || ast.count("HANGUP") != 0 {
				t.Fatalf("stt=%d model=%d voice=%d sent=%v", f.ears.count(), f.model.count(), len(f.voice.said()), ast.sent())
			}
			// The utterance transcribed before the hangup is in the report.
			if !strings.Contains(f.history(t), "User: Ich bin heute müde.") {
				t.Fatalf("history %q", f.history(t))
			}
		})
	}
	t.Run("during synthesis and playback", func(t *testing.T) {
		ast := newAsterisk(t, speech(16000))
		ast.play = func(n int, _ string) string {
			if n == 2 {
				return "200 result=-1 endpos=100"
			}
			return "200 result=0"
		}
		ast.status = func() string {
			if ast.plays >= 2 {
				return "511 Command Not Permitted on a dead channel"
			}
			return "200 result=6"
		}
		f := newFlow(t, testConfig(), ast, false)
		f.c.complete("Begrüße.", nil)
		if said := f.voice.said(); len(said) != 2 || ast.count("HANGUP") != 0 || ast.count("RECORD FILE") != 1 {
			t.Fatalf("said=%v sent=%v", said, ast.sent())
		}
	})
}

// A nudge the model worded and the caller heard breaks a run of failures,
// like a heard reply: two failures, a nudge, and one more failure is not the
// third in a row.
func TestAHeardNudgeBreaksARunOfFailures(t *testing.T) {
	noFile := take{reply: "200 result=0 (timeout) endpos=16000"} // the WAV is missing
	f := newFlow(t, testConfig(), newAsterisk(t, noFile, noFile, speech(2000), noFile, speech(16000)), false)
	f.c.complete("Begrüße.", nil)
	if said := strings.Join(f.voice.said(), ","); said != "Antwort.,GLITCH,GLITCH,Antwort.,GLITCH,Antwort." {
		t.Fatalf("said=%s", said)
	}
}

// A stage whose request failed is a network stage too: a caller who hung up
// during it costs no glitch or outage synthesis.
func TestHangupDuringAFailedRequestStopsPaidRequests(t *testing.T) {
	dead := "511 Command Not Permitted on a dead channel"
	for _, tc := range []struct {
		name      string
		deadAfter int // CHANNEL STATUS answers 511 from this probe on
		setup     func(f *flow)
		voices    int
	}{
		{"greeting model", 1, func(f *flow) { f.model.err = errors.New("HTTP 429") }, 0},
		{"STT", 2, func(f *flow) { f.ears.err = errors.New("stt down") }, 1},
		{"dialog model", 3, func(f *flow) {
			f.model.answer = func(_ context.Context, content string) (string, error) {
				if strings.Contains(content, "müde") {
					return "", errors.New("HTTP 503")
				}
				return "Antwort.", nil
			}
		}, 1},
		// Probes: greeting model (1), STT (2), dialog model (3), failed voice (4).
		{"voice", 4, func(f *flow) {
			f.voice.fail = func(text string) error {
				if text == "Antwort." && len(f.voice.spoken) > 0 { // the reply; the glitch line would work
					return errors.New("tts down")
				}
				return nil
			}
		}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ast := newAsterisk(t, speech(16000), speech(16000))
			probes := 0
			ast.status = func() string {
				probes++
				if probes >= tc.deadAfter {
					return dead
				}
				return "200 result=6"
			}
			cfg := testConfig()
			cfg.SummaryMode = "transcript_advice"
			f := newFlow(t, cfg, ast, false)
			tc.setup(f)
			f.c.complete("Begrüße.", nil)
			if said := f.voice.said(); len(said) != tc.voices || ast.count("HANGUP") != 0 || ast.count("RECORD FILE") > 1 {
				t.Fatalf("said=%v sent=%v", said, ast.sent())
			}
			// The recording STT could not transcribe stays for the report.
			if tc.name == "STT" && (f.c.final == nil || f.c.final.samples != 16000) {
				t.Fatalf("final recording lost: %+v", f.c.final)
			}
		})
	}
}

// Whatever mix of failures comes three in a row, the third ends the call with
// the spoken outage line: never one more turn, and never without an apology
// while the voice can still speak.
func TestEveryThirdFailureInARowEndsWithTheOutageLine(t *testing.T) {
	noFile := take{reply: "200 result=0 (timeout) endpos=16000"} // the WAV is missing
	failReplies := func(f *flow) {
		f.voice.fail = func(text string) error {
			if text == "Antwort." && len(f.voice.spoken) > 0 { // every reply after the greeting
				return errors.New("tts down")
			}
			return nil
		}
	}
	for _, tc := range []struct {
		name   string
		takes  []take
		setup  func(f *flow)
		said   string
		reason string
	}{
		{"three replies the voice could not say", []take{speech(16000), speech(16000), speech(16000), speech(16000)},
			failReplies, "Antwort.,GLITCH,GLITCH,OUTAGE", "tts_errors"},
		{"two recordings then a reply", []take{noFile, noFile, speech(16000), speech(16000)},
			failReplies, "Antwort.,GLITCH,GLITCH,OUTAGE", "tts_errors"},
		{"two dialog failures then a nudge", []take{speech(16000), speech(16000), speech(2000), speech(16000)},
			func(f *flow) {
				calls := 0
				f.model.answer = func(context.Context, string) (string, error) {
					calls++
					if calls == 1 {
						return "Hallo!", nil
					}
					return "", errors.New("HTTP 429")
				}
			}, "Hallo!,GLITCH,GLITCH,OUTAGE", "dialog_errors"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.FailureSound = "custom/tts-down"
			f := newFlow(t, cfg, newAsterisk(t, tc.takes...), true)
			tc.setup(f)
			f.c.complete("Begrüße.", nil)
			if said := strings.Join(f.voice.said(), ","); said != tc.said || f.ast.count("RECORD FILE") != 3 {
				t.Fatalf("said=%s records=%d sent=%v\n%s", said, f.ast.count("RECORD FILE"), f.ast.sent(), f.log.String())
			}
			// The outage line was spoken, so the failure sound is not needed.
			if f.ast.count("STREAM FILE custom/tts-down") != 0 || !strings.Contains(f.log.String(), "reason="+tc.reason) {
				t.Fatalf("sent=%v\n%s", f.ast.sent(), f.log.String())
			}
		})
	}
}

func TestSignalledHangupCancelsTheStageInFlight(t *testing.T) {
	for _, stage := range []string{"stt", "model", "voice"} {
		t.Run(stage, func(t *testing.T) {
			cfg := testConfig()
			cfg.SummaryMode = "transcript_advice"
			f := newFlow(t, cfg, newAsterisk(t, speech(16000)), false)
			live, hangup := context.WithCancel(context.Background())
			f.c.life = lifetime{live: live, all: context.Background()}
			switch stage {
			case "stt":
				f.ears.block = true
			case "model":
				f.model.answer = func(ctx context.Context, content string) (string, error) {
					if strings.Contains(content, "müde") {
						<-ctx.Done()
						return "", ctx.Err()
					}
					return "Antwort.", nil
				}
			case "voice":
				f.voice.blockAt = 1
			}
			time.AfterFunc(100*time.Millisecond, hangup)
			done := make(chan struct{})
			go func() { f.c.complete("Begrüße.", nil); close(done) }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("the stage in flight was not cancelled")
			}
			if f.ast.count("HANGUP") != 0 || !strings.Contains(f.log.String(), "disconnect=signal_hangup") {
				t.Fatalf("%v\n%s", f.ast.sent(), f.log.String())
			}
		})
	}
}

func TestFinalUtteranceIsTranscribedOnlyForAReportThatQuotesIt(t *testing.T) {
	hangup := take{reply: "200 result=-1 (hangup) endpos=16000", samples: 16000}
	for _, tc := range []struct {
		name    string
		enabled bool
		mode    string
		samples int
		want    int // STT calls after the hangup
	}{
		{"report off", false, "transcript_advice", 16000, 0},
		{"analysis report", true, "analysis", 16000, 0},
		{"transcript report", true, "transcript_advice", 16000, 1},
		{"transcript report, noise only", true, "transcript_advice", 4000, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.SummaryEnabled, cfg.SummaryMode = tc.enabled, tc.mode
			hangup.samples = tc.samples
			hangup.reply = fmt.Sprintf("200 result=-1 (hangup) endpos=%d", tc.samples)
			f := newFlow(t, cfg, newAsterisk(t, hangup), false)
			var s *summary.Summarizer
			if tc.enabled {
				s = summary.NewWithReportPolicy(&model{}, "report", "", "", summary.Policy{Mode: tc.mode}, f.c.logger)
			}
			f.c.complete("Begrüße.", s)
			if f.ears.count() != tc.want {
				t.Fatalf("final STT calls %d, want %d", f.ears.count(), tc.want)
			}
			if tc.want == 1 && !strings.Contains(f.history(t), "User: Ich bin heute müde.") {
				t.Fatalf("final utterance missing: %q", f.history(t))
			}
		})
	}
}

func TestNudgesUseTheFixedLineOnceTheModelFails(t *testing.T) {
	silent := speech(2000)
	f := newFlow(t, testConfig(), newAsterisk(t, silent, silent, silent, silent), false)
	calls := 0
	f.model.answer = func(_ context.Context, content string) (string, error) {
		calls++
		if calls == 1 {
			return "Hallo!", nil
		}
		return "", errors.New("HTTP 401")
	}
	f.c.complete("Begrüße.", nil)
	if f.model.count() != 2 || strings.Join(f.voice.said(), ",") != "Hallo!,SILENCE,SILENCE,SILENCE,SILENCE" {
		t.Fatalf("model calls=%d said=%v", f.model.count(), f.voice.said())
	}
}

func TestStreamedReplyBreaksAreRepeatedWithHoldMusic(t *testing.T) {
	f := newFlow(t, testConfig(), newAsterisk(t), false)
	broken := &brokenVoice{dir: f.sess.TempDir}
	f.c.voice = broken
	f.c.complete("Begrüße.", nil)
	sent := strings.Join(f.ast.sent(), "|")
	if broken.calls != 2 || !strings.Contains(sent, "STREAM FILE "+f.sess.TempDir+"/a_01 \"\"|CHANNEL STATUS|EXEC StartMusicOnHold "+mohClass+"|EXEC StopMusicOnHold|STREAM FILE "+f.sess.TempDir+"/b_00") {
		t.Fatalf("calls=%d sent=%s", broken.calls, sent)
	}
	if strings.Count(f.history(t), "Tutor: Antwort.") != 1 {
		t.Fatalf("history %q", f.history(t))
	}
}

// brokenVoice breaks its first reply off after two pieces.
type brokenVoice struct {
	dir   string
	calls int
}

func (b *brokenVoice) Speak(context.Context, string) (tts.Audio, error) {
	b.calls++
	prefix := "b"
	var err error
	if b.calls == 1 {
		prefix, err = "a", errors.New("reply incomplete")
	}
	var paths []string
	for i := 0; i < 2; i++ {
		p := filepath.Join(b.dir, fmt.Sprintf("%s_%02d.sln", prefix, i))
		_ = os.WriteFile(p, []byte("pcm"), 0600)
		paths = append(paths, p)
	}
	return &breakingAudio{clipAudio: clipAudio{paths: paths, files: paths}, err: err}, nil
}

func (b *brokenVoice) Close() {}

type breakingAudio struct {
	clipAudio
	err error
}

func (a *breakingAudio) Next() (string, error) {
	p, _ := a.clipAudio.Next()
	if p == "" {
		return "", a.err
	}
	return p, nil
}

func TestPrivateLogHoldsNoSpeechOrSecrets(t *testing.T) {
	cfg := testConfig()
	cfg.LogUtterances = false
	f := newFlow(t, cfg, newAsterisk(t, speech(16000)), true)
	f.ears.text = "Mein Geheimnis ist geheim-4711."
	// The greeting works; the caller's turn reaches STT and the model, and
	// the model's error echoes the utterance and a key.
	f.model.answer = func(_ context.Context, content string) (string, error) {
		if strings.Contains(content, "geheim-4711") {
			return "", errors.New("HTTP 500: upstream echoed geheim-4711 and sk-live-secret")
		}
		return "Hallo!", nil
	}
	f.c.complete("Begrüße.", nil)
	if f.ears.count() == 0 || f.model.count() < 2 {
		t.Fatalf("the turn did not reach STT and the model: stt=%d model=%d", f.ears.count(), f.model.count())
	}
	got := f.log.String()
	for _, leak := range []string{"geheim-4711", "sk-live-secret", "Geheimnis", "/session_"} {
		if strings.Contains(got, leak) {
			t.Fatalf("%q in the private log:\n%s", leak, got)
		}
	}
	if !strings.Contains(got, "Call ended") {
		t.Fatalf("diagnostics lost: %s", got)
	}
}

func TestParallelCallsWithCancellationsLeaveNoGoroutines(t *testing.T) {
	before := runtime.NumGoroutine()
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			f := newFlow(t, testConfig(), newAsterisk(t, speech(16000), speech(16000)), false)
			live, hangup := context.WithCancel(context.Background())
			f.c.life = lifetime{live: live, all: context.Background()}
			f.ears.block = i%2 == 0
			time.AfterFunc(time.Duration(i)*5*time.Millisecond, hangup)
			f.c.complete("Begrüße.", nil)
		}(i)
	}
	wg.Wait()
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > before+2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > before+2 {
		t.Fatalf("%d goroutines left, %d before", n, before)
	}
}

func TestWAVLengthReader(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.wav")
	writeWAV(t, path, 12000)
	if n := wavSamples(path); n != 12000 {
		t.Fatalf("samples %d", n)
	}
	// A header that claims more data than the file holds counts what is there.
	data, _ := os.ReadFile(path)
	_ = os.WriteFile(path, data[:len(data)-1000], 0600)
	if n := wavSamples(path); n != 11500 {
		t.Fatalf("truncated samples %d", n)
	}
	for _, junk := range [][]byte{nil, []byte("RIFF"), []byte("RIFF\x00\x00\x00\x00WAVEjunk\xff\xff\xff\x7f")} {
		_ = os.WriteFile(path, junk, 0600)
		if n := wavSamples(path); n != 0 {
			t.Fatalf("junk %q: %d samples", junk, n)
		}
	}
	if wavSamples(filepath.Join(dir, "missing.wav")) != 0 {
		t.Fatal("missing file has samples")
	}
}

func FuzzWAVSamples(f *testing.F) {
	f.Add([]byte("RIFF\x24\x00\x00\x00WAVEdata\x04\x00\x00\x00\x00\x00\x00\x00"))
	f.Fuzz(func(t *testing.T, data []byte) {
		path := filepath.Join(t.TempDir(), "f.wav")
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		if n := wavSamples(path); n < 0 || n > len(data)/2 {
			t.Fatalf("%d samples from %d bytes", n, len(data))
		}
	})
}

func TestConfigCheckRejectsTyposAndDialogOnlyReport(t *testing.T) {
	dir := t.TempDir()
	prompt := filepath.Join(dir, "p.md")
	if err := os.WriteFile(prompt, []byte("Prompt."), 0600); err != nil {
		t.Fatal(err)
	}
	valid := func() *config.Config {
		cfg := testConfig()
		cfg.SkillFile, cfg.SummarySkillFile, cfg.SummaryEnabled = prompt, prompt, true
		cfg.LLMEngine, cfg.LLMDialogEngine, cfg.LLMSummaryEngine = "openrouter", "openai", "claude"
		cfg.STTEngine, cfg.STTFallbackEngine, cfg.TTSEngine, cfg.TTSFallbackEngine = "custom", "openrouter", "custom", "openrouter"
		return cfg
	}
	if err := checkConfig(valid()); err != nil {
		t.Fatalf("valid profile rejected: %v", err)
	}
	for name, mutate := range map[string]func(*config.Config){
		"STT_ENGINE":          func(c *config.Config) { c.STTEngine = "Custom" },
		"STT_FALLBACK_ENGINE": func(c *config.Config) { c.STTFallbackEngine = "openruter" },
		"TTS_ENGINE":          func(c *config.Config) { c.TTSEngine = "pipr" },
		"TTS_FALLBACK_ENGINE": func(c *config.Config) { c.TTSFallbackEngine = "custom" },
		"TTS_STYLE_TAGS":      func(c *config.Config) { c.TTSStyleTags = "grokk" },
		"LLM_DIALOG_ENGINE":   func(c *config.Config) { c.LLMDialogEngine = "openrouterr" },
		"openai":              func(c *config.Config) { c.LLMSummaryEngine = "openai" },
		"FAILURE_SOUND":       func(c *config.Config) { c.FailureSound = "a b" },
		"HISTORY_DIR":         func(c *config.Config) { c.HistoryDir = "/var/lib/my dir" },
		"SUMMARY_SKILL_FILE":  func(c *config.Config) { c.SummarySkillFile = filepath.Join(dir, "missing.md") },
		"SKILL_FILE":          func(c *config.Config) { c.SkillFile = "" },
	} {
		cfg := valid()
		mutate(cfg)
		if err := checkConfig(cfg); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A report that is off may name any engine for it.
	cfg := valid()
	cfg.SummaryEnabled, cfg.LLMSummaryEngine = false, "openai"
	if err := checkConfig(cfg); err != nil {
		t.Fatalf("disabled report rejected: %v", err)
	}
}

// A closing line the voice cannot say ends the call as tts_failed, whatever
// failure led to it: the reason must not promise a spoken line nobody heard.
func TestAnUnsaidClosingLineEndsAsTTSFailed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		takes   []take
		setup   func(f *flow)
		said    string
		records int
	}{
		{"third failure", []take{speech(16000), speech(16000), speech(16000), speech(16000)}, func(f *flow) {
			f.voice.fail = func(text string) error {
				if text == "OUTAGE" || (text == "Antwort." && len(f.voice.spoken) > 0) {
					return errors.New("tts down")
				}
				return nil
			}
		}, "Antwort.,GLITCH,GLITCH", 3},
		{"greeting model", nil, func(f *flow) {
			f.model.err = errors.New("HTTP 503")
			f.voice.fail = func(string) error { return errors.New("tts down") }
		}, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.FailureSound = "custom/tts-down"
			f := newFlow(t, cfg, newAsterisk(t, tc.takes...), false)
			tc.setup(f)
			f.c.complete("Begrüße.", nil)
			if said := strings.Join(f.voice.said(), ","); said != tc.said || f.ast.count("RECORD FILE") != tc.records {
				t.Fatalf("said=%s records=%d\n%s", said, f.ast.count("RECORD FILE"), f.log.String())
			}
			if f.ast.count("STREAM FILE custom/tts-down") != 1 || !strings.Contains(f.log.String(), "reason=tts_failed") {
				t.Fatalf("sent=%v\n%s", f.ast.sent(), f.log.String())
			}
		})
	}
}

// The greeting model failing on a live line: the caller hears the outage line
// instead of the greeting, and nothing is recorded.
func TestGreetingModelFailureSpeaksTheOutageLine(t *testing.T) {
	f := newFlow(t, testConfig(), newAsterisk(t, speech(16000)), false)
	f.model.err = errors.New("HTTP 503")
	f.c.complete("Begrüße.", nil)
	if said := strings.Join(f.voice.said(), ","); said != "OUTAGE" || f.ast.count("RECORD FILE") != 0 ||
		!strings.Contains(f.log.String(), "reason=greeting_llm_error") {
		t.Fatalf("said=%s sent=%v\n%s", said, f.ast.sent(), f.log.String())
	}
}

// A failed synthesis leaves the hold music playing while the glitch line is
// prepared: one start and one stop between the recording and the next one,
// and one probe after each network stage (STT, model, the failed voice).
func TestFailedSynthesisKeepsTheHoldMusic(t *testing.T) {
	f := newFlow(t, testConfig(), newAsterisk(t, speech(16000), speech(16000)), false)
	failed := false
	f.voice.fail = func(text string) error {
		if text == "Antwort." && len(f.voice.spoken) > 0 && !failed {
			failed = true
			return errors.New("tts down")
		}
		return nil
	}
	f.c.complete("Begrüße.", nil)
	sent := strings.Join(f.ast.sent(), "|")
	first := strings.Index(sent, "RECORD FILE")
	turn := sent[first+1:]
	turn = turn[:strings.Index(turn, "RECORD FILE")]
	if strings.Count(turn, "StartMusicOnHold") != 1 || strings.Count(turn, "StopMusicOnHold") != 1 || strings.Count(turn, "CHANNEL STATUS") != 3 {
		t.Fatalf("turn commands: %s", turn)
	}
	if said := strings.Join(f.voice.said(), ","); said != "Antwort.,GLITCH,Antwort." {
		t.Fatalf("said=%s", said)
	}
}

// stallingVoice hands out one piece and then waits for a next one that
// never comes until the reply is stopped.
type stallingVoice struct {
	dir   string
	nexts int32
}

func (v *stallingVoice) Speak(context.Context, string) (tts.Audio, error) {
	p := filepath.Join(v.dir, "piece_00.sln")
	if err := os.WriteFile(p, []byte("pcm"), 0600); err != nil {
		return &clipAudio{}, err
	}
	return &stallingAudio{voice: v, first: p, stop: make(chan struct{})}, nil
}

func (v *stallingVoice) Close() {}

type stallingAudio struct {
	voice *stallingVoice
	first string
	stop  chan struct{}
	once  sync.Once
}

func (a *stallingAudio) Next() (string, error) {
	if atomic.AddInt32(&a.voice.nexts, 1) == 1 {
		return a.first, nil
	}
	select {
	case <-a.stop:
		return "", errors.New("stopped")
	case <-time.After(3 * time.Second):
		return "", errors.New("stalled")
	}
}

func (a *stallingAudio) Files() []string { return []string{a.first} }
func (a *stallingAudio) Stop()           { a.once.Do(func() { close(a.stop) }) }

// Asterisk can announce the hangup with a bare HANGUP line before the
// successful reply of the playback it interrupted: the next piece is then
// not awaited.
func TestHangupLineBeforeAPlaybackReplyEndsTheReply(t *testing.T) {
	ast := newAsterisk(t, speech(16000))
	ast.play = func(int, string) string { return "HANGUP\n200 result=0 endpos=8000" }
	f := newFlow(t, testConfig(), ast, false)
	v := &stallingVoice{dir: f.sess.TempDir}
	f.c.voice = v
	start := time.Now()
	f.c.complete("Begrüße.", nil)
	if took := time.Since(start); took > time.Second || atomic.LoadInt32(&v.nexts) != 1 || f.ast.count("RECORD FILE") != 0 {
		t.Fatalf("took %v, nexts=%d, sent=%v", took, atomic.LoadInt32(&v.nexts), f.ast.sent())
	}
}

// The recording the call ended on is deleted before the report is written,
// in both modes: the report may take minutes, and only transcript_advice
// reads the recording, before the report starts.
func TestTheFinalRecordingDoesNotWaitOutTheReport(t *testing.T) {
	for _, mode := range []string{"analysis", "transcript_advice"} {
		t.Run(mode, func(t *testing.T) {
			cfg := testConfig()
			cfg.SummaryEnabled, cfg.SummaryMode = true, mode
			hangup := take{reply: "200 result=-1 (hangup) endpos=16000", samples: 16000}
			f := newFlow(t, cfg, newAsterisk(t, hangup), false)
			var reported, leaked bool
			reporter := &model{answer: func(context.Context, string) (string, error) {
				reported = true
				_, err := os.Stat(filepath.Join(f.sess.TempDir, "user_0.wav"))
				leaked = err == nil
				return "Bericht.", nil
			}}
			f.c.complete("Begrüße.", summary.NewWithReportPolicy(reporter, "report", "", "", summary.Policy{Mode: mode}, f.c.logger))
			if !reported || leaked {
				t.Fatalf("reported=%v recording still there=%v\n%s", reported, leaked, f.log.String())
			}
		})
	}
}

// A recording that failed without naming a hangup, on a channel the probe
// finds down, is a hangup: no glitch line is synthesized, and the recording
// stays for a report that quotes it.
func TestARecordingFailureOnADownChannelIsAHangup(t *testing.T) {
	cfg := testConfig()
	cfg.SummaryEnabled, cfg.SummaryMode = true, "transcript_advice"
	ast := newAsterisk(t, take{reply: "200 result=-1 endpos=16000", samples: 16000})
	probes := 0
	ast.status = func() string {
		probes++
		if probes > 1 { // the first probe is after the greeting
			return "200 result=0"
		}
		return "200 result=6"
	}
	f := newFlow(t, cfg, ast, false)
	f.c.complete("Begrüße.", summary.NewWithReportPolicy(&model{}, "report", "", "", summary.Policy{Mode: "transcript_advice"}, f.c.logger))
	if said := strings.Join(f.voice.said(), ","); said != "Antwort." || f.ears.count() != 1 ||
		!strings.Contains(f.log.String(), "disconnect=channel_down") {
		t.Fatalf("said=%s stt=%d sent=%v\n%s", said, f.ears.count(), f.ast.sent(), f.log.String())
	}
}
