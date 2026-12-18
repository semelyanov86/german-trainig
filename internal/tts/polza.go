package tts

import (
	"context"
	"log"
	"time"
)

const polzaTTSEndpoint = "https://polza.ai/api/v1/audio/speech"

type PolzaSynth struct {
	cfg      Config
	logger   *log.Logger
	endpoint string // empty: polzaTTSEndpoint; set by tests
}

func (p *PolzaSynth) Synthesize(ctx context.Context, text string) (string, []string, error) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, fileEngineTimeout)
	defer cancel()

	endpoint := p.endpoint
	if endpoint == "" {
		endpoint = polzaTTSEndpoint
	}
	body, _, err := requestAudio(ctx, "polza", endpoint,
		map[string]string{"Authorization": "Bearer " + p.cfg.PolzaAPIKey},
		map[string]string{"model": p.cfg.PolzaTTSModel, "input": text, "voice": p.cfg.PolzaTTSVoice, "response_format": "mp3"})
	if err != nil {
		return "", nil, err
	}
	base := p.cfg.audioBase()
	mp3File, out8k := base+".mp3", base+"_8k.wav"
	files := []string{mp3File, out8k}
	if err := linkOrData(ctx, "polza", body, mp3File); err != nil {
		return "", files, err
	}
	if err := toPhoneWAV(ctx, "polza", mp3File, out8k, nil); err != nil {
		return "", files, err
	}
	p.logger.Printf("Polza TTS took %v", time.Since(start))
	return out8k, files, nil
}
