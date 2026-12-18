package tts

import (
	"context"
	"log"
	"net/url"
	"time"
)

const elevenLabsEndpoint = "https://api.elevenlabs.io/v1/text-to-speech/"

type ElevenLabsSynth struct {
	cfg      Config
	logger   *log.Logger
	endpoint string // empty: elevenLabsEndpoint; set by tests
}

func (e *ElevenLabsSynth) Synthesize(ctx context.Context, text string) (string, []string, error) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, fileEngineTimeout)
	defer cancel()

	endpoint := e.endpoint
	if endpoint == "" {
		endpoint = elevenLabsEndpoint
	}
	// xi-api-key is not a header net/http strips on a cross-host redirect;
	// requestAudio refuses redirects, so it only ever reaches this host.
	body, _, err := requestAudio(ctx, "elevenlabs", endpoint+url.PathEscape(e.cfg.ElevenVoiceID),
		map[string]string{"xi-api-key": e.cfg.ElevenAPIKey, "Accept": "audio/mpeg"},
		map[string]string{"text": text, "model_id": e.cfg.ElevenModel})
	if err != nil {
		return "", nil, err
	}
	base := e.cfg.audioBase()
	mp3File, out8k := base+".mp3", base+"_8k.wav"
	files := []string{mp3File, out8k}
	if err := writeNew(mp3File, body); err != nil {
		return "", files, err
	}
	if err := toPhoneWAV(ctx, "elevenlabs", mp3File, out8k, nil); err != nil {
		return "", files, err
	}
	e.logger.Printf("ElevenLabs TTS took %v", time.Since(start))
	return out8k, files, nil
}
