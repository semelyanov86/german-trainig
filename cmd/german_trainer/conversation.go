package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"german-trainer/internal/agi"
	"german-trainer/internal/config"
	"german-trainer/internal/llm"
	"german-trainer/internal/session"
	"german-trainer/internal/stt"
	"german-trainer/internal/summary"
	"german-trainer/internal/tts"
)

// conversation runs one call over its AGI channel. runCall builds everything it
// needs, so the call flow can be exercised with fakes for every provider.
//
// Every step ends in one of three ways, and they are never confused: the
// caller heard what was meant (played), a technical failure on a live line
// (failed: the caller is told so), or the caller is gone (hungUp: nothing more
// is sent to Asterisk). A live channel alone proves nothing about the audio.
type conversation struct {
	ch          *agi.Channel
	sess        *session.Session
	cfg         *config.Config
	logger      *log.Logger
	transcriber stt.Transcriber
	voice       voice
	dialog      *llm.Conversation
	call        *callDiagnostics
	life        lifetime

	// failures counts technical failures in a row (recording, STT, dialog
	// model, voice); maxConsecutiveErrors of them end the call. A reply the
	// caller heard resets it.
	failures int
	// holding is set while the hold music plays, so that a failed synthesis
	// keeps it going instead of stopping and restarting it.
	holding bool
	// nudgeFailed is set once the model could not word a nudge: the fixed
	// line is used from then on instead of asking a failing model every turn.
	nudgeFailed bool
	// final is the recording the call ended on, for the post-call report.
	final *recording
}

// voice is the call's TTS: it speaks replies and, at the end of the voice
// part, gives back whatever it holds on the TTS server.
type voice interface {
	tts.Speaker
	Close()
}

type outcome int

const (
	played outcome = iota
	failed
	hungUp
)

// recording is one caller utterance on disk.
type recording struct {
	path    string
	samples int // speech length: endpos, or the WAV's data without one
}

var errPlayback = errors.New("playback failed")

// alive reports whether the call can go on. A signalled hangup or termination
// ends it without another word to Asterisk.
func (c *conversation) alive() bool {
	if c.life.live.Err() != nil {
		reason := "signal_hangup"
		if c.life.all.Err() != nil {
			reason = "terminated"
			c.call.reason = "terminated"
		}
		c.ch.Abandon(reason)
	}
	return c.ch.IsAlive()
}

// probe asks Asterisk whether the caller is still there. With AGISIGHUP=no a
// local AGI hears of a hangup only through the next command, so this runs
// after every network stage: a reply for a caller who left costs a paid model
// or voice request, and its hold music would never stop.
func (c *conversation) probe() bool {
	return c.alive() && c.ch.Probe()
}

// hold starts the hold music. A class that fails to start is logged and the
// call goes on: silence while the reply is prepared is better than no reply.
func (c *conversation) hold() bool {
	if !c.alive() {
		return false
	}
	if !c.holding {
		if reply := c.ch.Cmd("EXEC StartMusicOnHold " + mohClass); reply.Status == 200 && reply.Result != 0 {
			c.logger.Printf("WARN hold music did not start (result %d)", reply.Result)
		}
		c.holding = true
	}
	return c.alive()
}

func (c *conversation) stopHold() {
	if c.holding && c.alive() {
		c.ch.Cmd("EXEC StopMusicOnHold")
	}
	c.holding = false
}

func (c *conversation) discard(files []string) {
	for _, f := range files {
		c.sess.Discard(f)
	}
}

// complete runs the call to its end: the voice part, then the hangup (the
// call's exit is recorded first, so the slow report cannot blur it), then the
// release of the TTS place, then the report under its own bounded lifetime.
func (c *conversation) complete(themePrompt string, summarizer *summary.Summarizer) {
	c.run(themePrompt)
	c.logger.Println("Session ending")
	c.call.hangupRequested = c.alive()
	c.call.finish(c.ch)
	if c.call.hangupRequested {
		if reply := c.ch.Cmd("HANGUP"); reply.Status != 200 && c.ch.IsAlive() {
			c.logger.Printf("WARN HANGUP answered with status %d", reply.Status)
		}
	}
	c.voice.Close()

	post, cancel := context.WithTimeout(c.life.all, postCallTimeout)
	defer cancel()
	c.postCall(post, summarizer)
}

// run is the voice part of the call: greeting, then turns until the caller
// hangs up, the turn limit is reached or the call has to give up.
func (c *conversation) run(themePrompt string) {
	c.call.stage = "answer"
	if reply := c.ch.Cmd("ANSWER"); !c.alive() || !reply.OK() || reply.Result != 0 {
		if c.alive() {
			c.call.reason = "answer_failed"
		}
		return
	}
	c.call.stage = "greeting_hold"
	if !c.hold() {
		return
	}
	if !c.greet(themePrompt) {
		return
	}
	for turn := 0; turn < maxTurns; turn++ {
		if !c.turn(turn) {
			return
		}
	}
	c.call.reason = "turn_limit"
}

func (c *conversation) greet(themePrompt string) bool {
	c.logger.Println("Generating initial greeting...")
	c.call.stage = "greeting_llm"
	greeting, err := c.dialog.Call(c.life.live, "", themePrompt)
	if err != nil {
		// A failed request is a network stage like any other: a caller who
		// hung up meanwhile must not cost a synthesis.
		if !c.probe() {
			return false
		}
		c.call.reason = "greeting_llm_error"
		c.logger.Printf("ERROR initial LLM call: %v", err)
		// The caller is on hold music waiting to be greeted: they hear that
		// the system is down instead of silence.
		c.call.stage = "outage_playback"
		c.sayFixed(c.cfg.OutageLine)
		return false
	}
	if c.cfg.GreetingNotice != "" {
		greeting = c.cfg.GreetingNotice + " " + greeting
	}
	if c.cfg.LogUtterances {
		c.logger.Printf("Greeting: %s", greeting)
	}
	if !c.probe() {
		return false
	}
	c.call.stage = "greeting_playback"
	goOn, _ := c.speak(greeting)
	return goOn
}

// turn records one caller utterance and answers it.
func (c *conversation) turn(n int) bool {
	c.call.startTurn(n + 1)
	c.logger.Printf("--- Turn %d ---", n+1)

	rec, ok := c.record(n)
	if !ok {
		if !c.alive() {
			return false
		}
		c.call.stage = "record_fallback_playback"
		return c.hold() && c.fault("record_errors")
	}
	if !c.alive() {
		c.final = &rec
		return false
	}

	// Hold music starts the moment the caller stops talking: it covers STT,
	// the model and the synthesis, and stops right before the reply plays.
	c.call.stage = "thinking_hold"
	if !c.hold() {
		c.final = &rec
		return false
	}

	// A recording with no speech skips the STT round trip: on a silent line
	// the engine invents short phrases ("다섯", "Jeg heter"), and each one used
	// to become a real conversation turn.
	if rec.samples < minSpeechSamples {
		c.logger.Printf("Recording holds only %.1fs of speech, treating as silence", speechSeconds(rec.samples))
		c.sess.Discard(rec.path)
		return c.nudge()
	}

	c.call.stage = "stt"
	text, err := c.transcriber.Transcribe(c.life.live, rec.path)
	if err != nil {
		if !c.probe() {
			c.final = &rec // the report may still transcribe it
			return false
		}
		c.logger.Printf("ERROR transcribing: %v", err)
		c.sess.Discard(rec.path)
		c.call.stage = "stt_fallback_playback"
		return c.fault("stt_errors")
	}
	c.sess.Discard(rec.path)
	text = strings.TrimSpace(text)
	if text == "" || !hasSpeechScript(text, c.cfg.Language) {
		if c.cfg.LogUtterances {
			c.logger.Printf("No usable transcription (%q), asking the caller to speak", text)
		} else {
			c.logger.Println("No usable transcription, asking the caller to speak")
		}
		if !c.probe() {
			return false
		}
		return c.nudge()
	}
	if c.cfg.LogUtterances {
		c.logger.Printf("User said: %s", text)
	}

	// The model gets the conversation so far and the new utterance once
	// each; the history file gets the utterance right away, so the report
	// has it even if the caller hangs up now.
	history, err := c.sess.ReadHistory()
	if err != nil {
		if !c.probe() {
			return false
		}
		c.call.stage = "history_fallback_playback"
		return c.fault("history_errors")
	}
	if err := c.sess.WriteHistory("User", text); err != nil {
		c.logger.Println("WARN the utterance is missing from the history")
	}
	if !c.probe() {
		return false
	}

	c.call.stage = "dialog_llm"
	reply, err := c.dialog.Call(c.life.live, history, text)
	if err != nil {
		if !c.probe() {
			return false
		}
		c.logger.Printf("ERROR dialog LLM (%d in a row): %v", c.failures+1, err)
		c.call.stage = "dialog_fallback_playback"
		return c.fault("dialog_errors")
	}
	if c.cfg.LogUtterances {
		c.logger.Printf("%s: %s", c.cfg.HistoryRole, reply)
	}
	if !c.probe() {
		return false
	}
	c.call.stage = "reply_playback"
	goOn, heard := c.speak(reply)
	if heard {
		c.failures = 0
	}
	return goOn
}

// record records one utterance. It fails when the channel is gone (the
// recording made up to the hangup stays available for the report) or when
// Asterisk could not record on a live channel.
func (c *conversation) record(turn int) (recording, bool) {
	c.call.stage = "record"
	base := filepath.Join(c.sess.TempDir, fmt.Sprintf("user_%d", turn))
	rec := recording{path: base + ".wav"}
	reply := c.ch.Record(base, c.cfg.MaxRecordSeconds*1000, silenceSec)
	if reply.EndposKnown {
		rec.samples = reply.Endpos
	} else {
		rec.samples = wavSamples(rec.path)
	}
	if !c.alive() {
		c.logger.Println("Hangup during recording")
		c.final = &rec
		return rec, false
	}
	if !reply.OK() || reply.Result < 0 {
		// -1 without "(hangup)" is a failed recording or a hangup the reply
		// did not name: only the channel can tell.
		if !c.probe() {
			c.final = &rec
			return rec, false
		}
		c.logger.Printf("ERROR recording failed (status %d, result %d)", reply.Status, reply.Result)
		return rec, false
	}
	if info, err := os.Stat(rec.path); err != nil || !info.Mode().IsRegular() {
		c.logger.Println("ERROR recording reported success but left no file")
		return rec, false
	}
	return rec, true
}

// fail counts a technical failure on a live line. Below maxConsecutiveErrors
// in a row the call goes on; at the limit the caller hears the outage line and
// the call ends with reason. Every kind of failure (recording, STT, history,
// dialog model, nudge, voice) goes through here, so the limit is the same for
// all of them. Hold music is running on entry.
func (c *conversation) fail(reason string) (goOn bool) {
	c.failures++
	if c.failures < maxConsecutiveErrors {
		return true
	}
	c.call.reason = reason
	c.logger.Printf("Giving up after %d failures in a row", c.failures)
	c.call.stage = "outage_playback"
	c.sayFixed(c.cfg.OutageLine)
	return false
}

// fault is a failure the caller is told about with the glitch line.
func (c *conversation) fault(reason string) bool {
	return c.fail(reason) && c.sayFixed(c.cfg.GlitchLine)
}

// sayFixed says one of the fixed technical lines. A voice that cannot say even
// that ends the call: the failure sound, if configured, is the last thing the
// caller hears.
func (c *conversation) sayFixed(line string) bool {
	switch c.say(line, false) {
	case played:
		return true
	case failed:
		if c.alive() {
			c.giveUp()
		}
	}
	return false
}

// nudge asks a silent caller to speak. The wording comes from the model so it
// fits the conversation; once the model fails, the fixed line serves for the
// rest of the call, and the failure counts like any other.
func (c *conversation) nudge() bool {
	c.call.stage = "silence_prompt"
	line, worded := c.cfg.SilenceLine, false
	if !c.nudgeFailed {
		history, err := c.sess.ReadHistory()
		if err == nil {
			var text string
			text, err = c.dialog.Call(c.life.live, history, c.cfg.SilencePrompt)
			if err == nil && strings.TrimSpace(text) == "" {
				err = errors.New("empty nudge")
			}
			if err == nil {
				line, worded = text, true
			}
		}
		if !c.probe() {
			return false
		}
		if err != nil {
			c.logger.Printf("WARN nudge unavailable (%v), using the fixed line from now on", err)
			c.nudgeFailed = true
			if !c.fail("dialog_errors") {
				return false
			}
		}
	}
	goOn, heard := c.speak(line)
	if heard && worded {
		// The model and the voice both worked: like a heard reply, this
		// breaks a run of failures. The fixed line proves nothing of the
		// kind and leaves the count alone.
		c.failures = 0
	}
	return goOn
}

// speak says a reply (the greeting, an answer, a nudge) and reports whether
// the call goes on and whether the reply itself was heard; a heard reply
// enters the history. Hold music is running on entry. A reply the voice cannot
// produce or Asterisk cannot play is a failure like any other: the glitch line
// below the limit, the outage line at it.
func (c *conversation) speak(text string) (goOn, heard bool) {
	switch c.say(text, true) {
	case played:
		return true, true
	case hungUp:
		return false, false
	}
	// say has probed the channel after the failure, so the glitch line's
	// synthesis is not paid for a caller who left; the hold music is back on
	// (or never stopped) while it is prepared.
	if !c.hold() {
		return false, false
	}
	return c.fault("tts_errors"), false
}

// giveUp ends a call its voice cannot speak on. The reason becomes tts_failed
// whatever ended the call before: the last thing the caller got was not the
// spoken line that reason would promise.
func (c *conversation) giveUp() {
	if c.call.reason != "unexpected_exit" && c.call.reason != "tts_failed" {
		c.logger.Printf("ERROR the voice could not say the closing line (call ending with %s)", c.call.reason)
	}
	c.call.reason = "tts_failed"
	c.logger.Println("ERROR the voice is unavailable, ending the call")
	if c.cfg.FailureSound == "" {
		return
	}
	c.stopHold()
	if reply := c.ch.PlayAudio(c.cfg.FailureSound); c.ch.IsAlive() && (!reply.OK() || reply.Result < 0) {
		c.logger.Println("ERROR the failure sound did not play")
	}
}

// say synthesizes text and plays it. Hold music is running on entry; it stops
// right before the first audio, so the caller never waits in silence for a
// network round trip. A reply that breaks off while it plays (only a streaming
// voice can do that) is requested again from the start with the hold music
// back on: a repeat is better than half an answer. After a second break the
// Voice hands the reply to its fallback. failed is reported only after a
// channel probe, so the caller of say may start another request; after a
// failed synthesis the hold music is still playing.
func (c *conversation) say(text string, reply bool) outcome {
	for attempt := 1; ; attempt++ {
		if !c.alive() {
			return hungUp
		}
		audio, err := c.voice.Speak(c.life.live, text)
		if err != nil {
			c.discard(audio.Files())
			// The request was a network stage: probe before the caller of
			// say pays for another one. The hold music keeps playing.
			if !c.probe() {
				return hungUp
			}
			c.logger.Printf("ERROR synthesizing: %v", err)
			return failed
		}
		result, err := c.play(audio)
		c.discard(audio.Files())
		switch {
		case result == played:
			if reply || c.sess.SpokenRole != "" {
				if err := c.sess.WriteHistory(c.cfg.HistoryRole, tts.PlainText(text)); err != nil {
					c.logger.Println("WARN a reply is missing from the history")
				}
			}
			return played
		case result == hungUp:
			return hungUp
		case errors.Is(err, errPlayback):
			return failed
		case attempt < 3:
			c.logger.Printf("WARN TTS reply broke off during playback (%v), repeating it", err)
			if !c.probe() || !c.hold() {
				return hungUp
			}
			continue
		}
		c.logger.Printf("ERROR TTS reply broke off during playback again: %v", err)
		if !c.probe() {
			return hungUp
		}
		return failed
	}
}

// play streams every piece of a reply in order. The hold music stops right
// before the first piece. Each piece is deleted once it played.
func (c *conversation) play(audio tts.Audio) (outcome, error) {
	started := false
	for {
		path, err := audio.Next()
		if path == "" {
			if !started {
				c.stopHold()
			}
			switch {
			case !c.alive():
				return hungUp, nil
			case err != nil:
				return failed, err
			case !started:
				return failed, fmt.Errorf("%w: the reply has no audio", errPlayback)
			}
			return played, nil
		}
		if !started {
			c.stopHold()
			started = true
		}
		if !c.alive() {
			audio.Stop()
			return hungUp, nil
		}
		reply := c.ch.PlayAudio(path)
		c.sess.Discard(path)
		if !c.alive() {
			// A HANGUP line can come before a successful reply: no next
			// piece is awaited for a caller who left.
			audio.Stop()
			return hungUp, nil
		}
		if !reply.OK() || reply.Result < 0 {
			audio.Stop()
			// -1 is a failed playback or a hangup: only the channel can tell.
			if !c.ch.IsAlive() || !c.probe() {
				return hungUp, nil
			}
			c.logger.Printf("ERROR playing a reply (status %d, result %d)", reply.Status, reply.Result)
			return failed, errPlayback
		}
	}
}

// postCall writes the report. It runs after the hangup, with its own bounded
// context. The last utterance is transcribed only for a report that quotes the
// transcript, and only when it holds speech.
func (c *conversation) postCall(ctx context.Context, summarizer *summary.Summarizer) {
	if summarizer == nil {
		return
	}
	if c.cfg.SummaryMode == "transcript_advice" {
		c.captureFinal(ctx)
	}
	// The recording is of no further use: it does not wait out the report.
	if c.final != nil {
		c.sess.Discard(c.final.path)
		c.final = nil
	}
	history, err := c.sess.ReadHistory()
	if err != nil {
		c.logger.Println("ERROR the history cannot be read, no report")
		return
	}
	if err := summarizer.Run(ctx, history); err != nil {
		c.logger.Printf("ERROR generating summary: %v", err)
		// A fixed event, so a private profile's log shows the loss too.
		c.logger.Println("Summary: report not delivered")
	}
}

// captureFinal adds the recording the call ended on to the history, under the
// same guards as a live turn: enough speech, and a transcript in the profile's
// script.
func (c *conversation) captureFinal(ctx context.Context) {
	rec := c.final
	if rec == nil || rec.samples < minSpeechSamples {
		return
	}
	if info, err := os.Stat(rec.path); err != nil || !info.Mode().IsRegular() {
		return
	}
	text, err := c.transcriber.Transcribe(ctx, rec.path)
	if err != nil {
		c.logger.Printf("ERROR transcribing final recording: %v", err)
		return
	}
	text = strings.TrimSpace(text)
	if text != "" && hasSpeechScript(text, c.cfg.Language) {
		if err := c.sess.WriteHistory("User", text); err != nil {
			c.logger.Println("WARN the final utterance is missing from the history")
		}
	}
}

// wavSamples reads the length of a WAV's data from its chunk headers, for a
// recording whose reply carried no endpos. Asterisk records 8 kHz mono signed
// 16-bit PCM.
func wavSamples(path string) int {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	n := wavDataSamples(f)
	if err := f.Close(); err != nil {
		return 0
	}
	return n
}

func wavDataSamples(f *os.File) int {
	var header [12]byte
	if _, err := io.ReadFull(f, header[:]); err != nil || string(header[:4]) != "RIFF" || string(header[8:]) != "WAVE" {
		return 0
	}
	info, err := f.Stat()
	if err != nil {
		return 0
	}
	position := int64(len(header))
	for {
		var chunk [8]byte
		if _, err := io.ReadFull(f, chunk[:]); err != nil {
			return 0
		}
		position += int64(len(chunk))
		size := int64(binary.LittleEndian.Uint32(chunk[4:]))
		if string(chunk[:4]) == "data" {
			if available := info.Size() - position; size > available {
				size = available
			}
			return int(size / 2)
		}
		position += size + size%2
		if _, err := f.Seek(position, io.SeekStart); err != nil || position > info.Size() {
			return 0
		}
	}
}

// speechSeconds converts an endpos sample count into seconds.
func speechSeconds(samples int) float64 {
	return float64(samples) / recordSampleRate
}

// hasSpeechScript keeps the line-noise guard while admitting Cyrillic for a
// Russian profile. Punctuation or speech in unrelated scripts is discarded.
func hasSpeechScript(s, language string) bool {
	for _, r := range s {
		if (language == "ru" && unicode.Is(unicode.Cyrillic, r)) || (language != "ru" && unicode.Is(unicode.Latin, r)) {
			return true
		}
	}
	return false
}
