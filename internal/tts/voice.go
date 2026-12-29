package tts

import (
	"context"
	"errors"
	"log"
	"strings"
	"sync"
)

// Audio is a synthesized reply on its way to the caller, handed out as one or
// more files to play in order. A file engine produces one finished file. The
// custom engine produces the reply while it is being spoken: each Next returns
// the next piece, cut at a pause, so playback starts about a second after the
// request instead of after the whole reply has been generated.
type Audio interface {
	// Next returns the next file to play, or "" once the reply is over. A
	// non-nil error with "" reports a reply that broke off (every piece that
	// did arrive has already been handed out) or was stopped.
	Next() (string, error)
	// Files lists the temporary files written so far, for session cleanup.
	// It is meaningful after a failed Speak too, for partial output.
	Files() []string
	// Stop abandons the reply (the caller hung up) and cancels any synthesis
	// still running.
	Stop()
}

// Speaker is what a call talks through.
type Speaker interface {
	// Speak never returns a nil Audio, so its Files can always be collected.
	// It gives up as soon as ctx is done.
	Speak(ctx context.Context, text string) (Audio, error)
}

type speaker interface {
	speak(ctx context.Context, text string) (Audio, error)
}

type fileAudio struct {
	path   string
	files  []string
	handed bool
}

func (a *fileAudio) Next() (string, error) {
	if a.handed || a.path == "" {
		return "", nil
	}
	a.handed = true
	return a.path, nil
}

func (a *fileAudio) Files() []string { return a.files }
func (a *fileAudio) Stop()           {}

// Voice speaks for one call. With the custom engine and TTS_FALLBACK_ENGINE
// set, a failure of the server moves the rest of the call to the fallback —
// once and for good, the rule of our own TTS service: a call keeps one voice whenever it
// can, and a caller who already heard the fallback is not switched back and
// forth between turns. A reply the service rejected (400/413) or that its
// model kept breaking off is a problem of that reply, not of the service: only
// that reply goes through the fallback.
type Voice struct {
	primary, fallback       speaker
	primaryName, backupName string
	onFallback              bool
	session                 *customSession
	logger                  *log.Logger
	// broken counts how often the reply brokenText broke off while it
	// played, the one failure Speak cannot see itself; brokenPhrase tells
	// whether the last break was the text's fault rather than the service's.
	// The count belongs to one reply: a break of an earlier reply says
	// nothing about the next one.
	broken       int
	brokenPhrase bool
	brokenText   string
	// releasing waits for a place given back in the middle of the call.
	releasing sync.WaitGroup
}

// Open prepares the voice of one call and returns the expression-tag dialect
// the call's prompt must use. For the custom engine it reserves the call's
// place on the server first: a call that gets no place speaks entirely through
// the fallback, so the dialog model is given the fallback's tags from the
// start. Close must be called when the call ends.
//
// The fallback belongs to the custom engine only: the file engines have no
// session and no per-reply retry, and one failed ffmpeg run on them must not
// move a whole call to another voice.
func Open(engine string, cfg Config, logger *log.Logger) (*Voice, Dialect) {
	v := &Voice{primaryName: engine, logger: logger}
	if engine != "custom" {
		synth, dialect := newStyled(engine, cfg, logger)
		v.primary = synth
		return v, dialect
	}

	var backupDialect Dialect
	v.backupName, v.fallback, backupDialect = fallbackFor(cfg, logger)
	dialect := DialectFor(engine, cfg, logger)
	client := newCustomClient(cfg, logger)
	v.primary = &customSpeaker{client: client, dialect: dialect, logger: logger, logUtterances: cfg.LogUtterances}
	session, err := client.openSession(sessionID(cfg))
	switch {
	case err == nil:
		v.session = session
		client.session = session
	case v.fallback != nil:
		logger.Printf("WARN TTS custom has no place for this call (%v), the call speaks through %s", err, v.backupName)
		v.onFallback, dialect = true, backupDialect
	default:
		// Without a fallback the service is still the only voice there is;
		// replies without a session are served while it has spare capacity.
		logger.Printf("ERROR custom TTS session not opened (%v) and no TTS_FALLBACK_ENGINE, speaking without a session", err)
	}
	return v, dialect
}

// Speak synthesizes one reply, on the fallback when the primary engine fails.
func (v *Voice) Speak(ctx context.Context, text string) (Audio, error) {
	if v.onFallback {
		return v.fallback.speak(ctx, text)
	}
	if text != v.brokenText {
		v.broken, v.brokenText = 0, ""
	}
	// A reply that broke off during playback is repeated once on the same
	// voice (the caller asks for it again); a second break of the same reply
	// is the same verdict as a failure before the first audio.
	if v.broken >= 2 && v.fallback != nil {
		v.broken, v.brokenText = 0, ""
		if v.brokenPhrase {
			v.logger.Printf("WARN TTS %s rejected this reply (it broke off twice during playback), speaking it through %s", v.primaryName, v.backupName)
		} else {
			v.logger.Printf("WARN TTS %s failed (replies broke off twice during playback), the rest of the call speaks through %s", v.primaryName, v.backupName)
			v.switchToFallback()
		}
		return v.fallback.speak(ctx, text)
	}
	audio, err := v.primary.speak(ctx, text)
	if err == nil {
		return &watchedAudio{Audio: audio, voice: v, text: text}, nil
	}
	var failure *customError
	if v.fallback == nil || ctx.Err() != nil || !errors.As(err, &failure) {
		// Only the service's own failures move a reply: a local one (the
		// disk, an empty reply) says nothing about the voice, and the call
		// keeps it and its place on the server.
		return audio, err
	}
	// The reply leaves the primary here, and with it its count of breaks:
	// the same text asked for later (a fixed line) is a new reply.
	v.broken, v.brokenText = 0, ""
	if failure.phrase {
		v.logger.Printf("WARN TTS %s rejected this reply (%v), speaking it through %s", v.primaryName, err, v.backupName)
	} else {
		v.logger.Printf("WARN TTS %s failed (%v), the rest of the call speaks through %s", v.primaryName, err, v.backupName)
		v.switchToFallback()
	}
	fallback, ferr := v.fallback.speak(ctx, text)
	if ferr != nil {
		// Both voices failed: the partial files of both go to cleanup.
		return &fileAudio{files: append(filesOf(audio), filesOf(fallback)...)}, ferr
	}
	return &fallbackAudio{Audio: fallback, extra: filesOf(audio)}, nil
}

// switchToFallback moves the rest of the call to the fallback and gives the
// place on the primary server back now, not at the hangup: the server has
// few places, and this call will not use its own again.
func (v *Voice) switchToFallback() {
	v.onFallback = true
	if s := v.session; s != nil {
		v.session = nil
		v.releasing.Add(1)
		go func() {
			defer v.releasing.Done()
			s.close()
		}()
	}
}

// watchedAudio tells the Voice how a reply of the primary engine ended.
type watchedAudio struct {
	Audio
	voice *Voice
	text  string
}

func (a *watchedAudio) Next() (string, error) {
	path, err := a.Audio.Next()
	if path == "" {
		a.voice.ended(a.text, err)
	}
	return path, err
}

// fallbackAudio is a fallback reply that also carries the partial files of
// the primary's failed attempt, for cleanup.
type fallbackAudio struct {
	Audio
	extra []string
}

func (a *fallbackAudio) Files() []string { return append(a.Audio.Files(), a.extra...) }

// ended records how a reply of the primary ended. Only a break the service
// reported counts: a stop (the caller hung up) or a local disk error says
// nothing about the voice.
func (v *Voice) ended(text string, err error) {
	var failure *customError
	if err == nil {
		v.broken, v.brokenText = 0, ""
		return
	}
	if !errors.As(err, &failure) || !failure.broke {
		return
	}
	if text != v.brokenText {
		v.broken, v.brokenText = 0, text
	}
	v.broken++
	v.brokenPhrase = failure.phrase
}

// Close gives the call's place on the server back. A forgotten place frees
// itself after five minutes, but a slot held that long after the hangup is
// a slot another call could not get. Close may be called more than once.
func (v *Voice) Close() {
	if v.session != nil {
		v.session.close()
		v.session = nil
	}
	v.releasing.Wait()
}

// fallbackFor builds the fallback engine with its own dialect. It filters the
// reply with that dialect alone; the custom engine's <|…|> tags fall outside
// every other dialect's allowlist, so they are stripped rather than read out
// (a sound tag's onomatopoeia, "Haha,", stays and is spoken).
func fallbackFor(cfg Config, logger *log.Logger) (string, speaker, Dialect) {
	name := strings.ToLower(strings.TrimSpace(cfg.FallbackEngine))
	switch {
	case name == "":
		return "", nil, Dialect{}
	case !fileEngines[name]:
		// A typo must not route the call to an engine nobody chose, and the
		// custom engine cannot stand in for itself.
		logger.Printf("ERROR unknown TTS_FALLBACK_ENGINE %q, no TTS fallback", name)
		return "", nil, Dialect{}
	}
	if strings.EqualFold(strings.TrimSpace(cfg.StyleTags), "higgs") {
		cfg.StyleTags = "auto" // pinned for the primary; the fallback reads its own
	}
	synth, dialect := newStyled(name, cfg, logger)
	return name, synth, dialect
}
