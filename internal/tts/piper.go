package tts

import (
	"context"
	"fmt"
	"log"
	"os/exec"
	"strings"
	"time"

	"german-trainer/internal/proc"
)

type PiperSynth struct {
	cfg    Config
	logger *log.Logger
}

func (p *PiperSynth) Synthesize(ctx context.Context, text string) (string, []string, error) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, fileEngineTimeout)
	defer cancel()

	base := p.cfg.audioBase()
	outFile, out8k := base+".wav", base+"_8k.wav"
	files := []string{outFile, out8k}
	if err := writeNew(outFile, nil); err != nil {
		return "", files, fmt.Errorf("piper create output: %w", err)
	}
	cmd := exec.Command("piper", "--model", p.cfg.PiperModel, "--output_file", outFile)
	if _, err := proc.Run(ctx, cmd, strings.NewReader(text), 1<<20); err != nil {
		return "", files, fmt.Errorf("piper error: %w", err)
	}
	if err := toPhoneWAV(ctx, "piper", outFile, out8k, nil); err != nil {
		return "", files, err
	}
	p.logger.Printf("Piper TTS took %v", time.Since(start))
	return out8k, files, nil
}
