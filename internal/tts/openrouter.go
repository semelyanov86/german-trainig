package tts

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"
)

const openRouterTTSEndpoint = "https://openrouter.ai/api/v1/audio/speech"

type OpenRouterSynth struct {
	cfg      Config
	logger   *log.Logger
	endpoint string // empty: openRouterTTSEndpoint; set by tests
}

func (o *OpenRouterSynth) Synthesize(ctx context.Context, text string) (string, []string, error) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, fileEngineTimeout)
	defer cancel()

	format := o.cfg.OpenRouterTTSFormat
	if format == "" {
		format = "mp3"
	}
	endpoint := o.endpoint
	if endpoint == "" {
		endpoint = openRouterTTSEndpoint
	}
	body, contentType, err := requestAudio(ctx, "openrouter", endpoint,
		map[string]string{"Authorization": "Bearer " + o.cfg.OpenRouterAPIKey},
		map[string]string{"model": o.cfg.OpenRouterTTSModel, "input": text, "voice": o.cfg.OpenRouterTTSVoice, "response_format": format})
	if err != nil {
		return "", nil, err
	}

	// The endpoint returns one of three shapes depending on the model:
	//   * JSON {"audio": <base64|url>}                  (polza-style aggregators)
	//   * a container audio file with a header (mp3/…)  (OpenAI-style TTS)
	//   * raw headerless PCM, e.g. Gemini TTS returns
	//     Content-Type: audio/pcm;rate=24000;channels=1
	// Resolve each to a source file plus the ffmpeg input args needed to
	// decode it, then resample to 8kHz mono WAV for Asterisk.
	base := o.cfg.audioBase()
	src, out8k := base+".audio", base+"_8k.wav"
	files := []string{src, out8k} // partial output is cleaned up too
	var inputArgs []string
	pcm, isPCM, err := rawPCM(contentType)
	if err != nil {
		return "", files, fmt.Errorf("openrouter tts: %w", err)
	}
	switch {
	case strings.Contains(strings.ToLower(contentType), "application/json"):
		if err := linkOrData(ctx, "openrouter", body, src); err != nil {
			return "", files, err
		}
	case isPCM:
		inputArgs = pcm
		if err := writeNew(src, body); err != nil {
			return "", files, err
		}
	default:
		// Container audio with a header (mp3/wav/ogg); ffmpeg autodetects.
		if err := writeNew(src, body); err != nil {
			return "", files, err
		}
	}
	if err := toPhoneWAV(ctx, "openrouter", src, out8k, inputArgs); err != nil {
		return "", files, err
	}
	o.logger.Printf("OpenRouter TTS took %v", time.Since(start))
	return out8k, files, nil
}
