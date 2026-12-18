package tts

import (
	"context"
	"log"
	"time"
)

const openAITTSEndpoint = "https://api.openai.com/v1/audio/speech"

type OpenAISynth struct {
	cfg      Config
	logger   *log.Logger
	endpoint string // empty: openAITTSEndpoint; set by tests
}

func (o *OpenAISynth) Synthesize(ctx context.Context, text string) (string, []string, error) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, fileEngineTimeout)
	defer cancel()

	endpoint := o.endpoint
	if endpoint == "" {
		endpoint = openAITTSEndpoint
	}
	// OpenAIAPIKey here is OPENAI_TTS_API_KEY: the dialog's OpenAI key never
	// reaches the voice.
	body, _, err := requestAudio(ctx, "openai", endpoint,
		map[string]string{"Authorization": "Bearer " + o.cfg.OpenAIAPIKey},
		map[string]string{"model": o.cfg.OpenAIModel, "input": text, "voice": o.cfg.OpenAIVoice, "response_format": "mp3"})
	if err != nil {
		return "", nil, err
	}
	base := o.cfg.audioBase()
	mp3File, out8k := base+".mp3", base+"_8k.wav"
	files := []string{mp3File, out8k}
	if err := writeNew(mp3File, body); err != nil {
		return "", files, err
	}
	if err := toPhoneWAV(ctx, "openai", mp3File, out8k, nil); err != nil {
		return "", files, err
	}
	o.logger.Printf("OpenAI TTS took %v", time.Since(start))
	return out8k, files, nil
}
