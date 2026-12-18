// Command send_recording converts a finished call recording to OGG/Opus and
// posts it to the notification webhook. MixMonitor runs it after the call,
// with the recording's path as its only argument.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"german-trainer/internal/config"
	"german-trainer/internal/httpx"
	"german-trainer/internal/proc"
)

const envFile = "/etc/german-trainer/.env"

// Time limits of one job. The conversion of an hour-long call takes seconds;
// the upload of its ~30 MB at 64 kbit/s takes well under a minute on the
// server's link. The job as a whole can never outlive jobTimeout.
var (
	convertTimeout = 5 * time.Minute
	jobTimeout     = 10 * time.Minute
)

var client = httpx.NewClient()

func main() {
	if err := run(os.Args[1:], envFile); err != nil {
		fmt.Fprintf(os.Stderr, "send_recording: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("OK")
}

// run does the job; every exit goes through it, so the temporary OGG is
// removed on every path. Its errors name what failed but never the webhook URL
// (it can hold a token) or ffmpeg's output (it repeats paths).
func run(args []string, envPath string) error {
	if len(args) != 1 {
		return errors.New("usage: send_recording <path/to/recording.wav>")
	}
	cfg, err := config.Load(envPath)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if cfg.WebhookBaseURL == "" || cfg.NotifyWebhookToken == "" {
		return errors.New("WEBHOOK_URL and NOTIFY_WEBHOOK_TOKEN must be set")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, jobTimeout)
	defer cancel()

	endpoint := strings.TrimRight(cfg.WebhookBaseURL, "/") + "/webhooks/voice"
	if err := deliver(ctx, endpoint, cfg.NotifyWebhookToken, args[0]); err != nil {
		return fmt.Errorf("%w, recording not delivered", err)
	}
	return nil
}

// deliver converts the recording into a private directory of its own and
// sends it. The directory is unique to the job, so two recordings with the
// same file name never share, overwrite or delete each other's OGG.
func deliver(ctx context.Context, endpoint, token, wavPath string) error {
	if !filepath.IsAbs(wavPath) {
		return errors.New("the recording path must be absolute")
	}
	info, err := os.Stat(wavPath)
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("the recording is not a readable file")
	}
	dir, err := os.MkdirTemp("", "send_recording_")
	if err != nil {
		return fmt.Errorf("create work directory: %w", err)
	}
	defer func() {
		// The job's result stands either way; a leftover copy of the call
		// must still be visible to whoever reads the MixMonitor log.
		if err := os.RemoveAll(dir); err != nil {
			fmt.Fprintf(os.Stderr, "send_recording: WARN cannot remove the work directory: %v\n", err)
		}
	}()

	ogg := filepath.Join(dir, "recording.ogg")
	if err := convert(ctx, wavPath, ogg); err != nil {
		return err
	}
	name := strings.TrimSuffix(filepath.Base(wavPath), filepath.Ext(wavPath)) + ".ogg"
	return sendVoice(ctx, endpoint, token, ogg, name)
}

func convert(ctx context.Context, wavPath, oggPath string) error {
	ctx, cancel := context.WithTimeout(ctx, convertTimeout)
	defer cancel()
	cmd := exec.Command("ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error", "-y",
		"-i", wavPath, "-c:a", "libopus", "-b:a", "64k", oggPath)
	if _, err := proc.Run(ctx, cmd, nil, 64<<10); err != nil {
		return fmt.Errorf("ffmpeg: %w", err)
	}
	return nil
}

// sendVoice posts the OGG as the "voice" field of a multipart form. The body
// streams from the file: nothing of the recording is buffered in memory.
func sendVoice(ctx context.Context, endpoint, token, oggPath, name string) error {
	f, err := os.Open(oggPath)
	if err != nil {
		return fmt.Errorf("open ogg: %w", err)
	}
	defer httpx.Close(f)
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat ogg: %w", err)
	}
	head, tail, contentType, err := formParts(name)
	if err != nil {
		return err
	}
	body := io.MultiReader(strings.NewReader(head), f, strings.NewReader(tail))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return errors.New("invalid WEBHOOK_URL")
	}
	req.ContentLength = int64(len(head)) + info.Size() + int64(len(tail))
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("http post: %w", httpx.StripURL(err)) // the URL can hold a token
	}
	defer httpx.Close(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("webhook returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// formParts renders the multipart framing around the file's bytes.
func formParts(name string) (head, tail, contentType string, err error) {
	var b strings.Builder
	mw := multipart.NewWriter(&b)
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="voice"; filename=%q`, sanitizeName(name)))
	h.Set("Content-Type", "application/octet-stream")
	if _, err := mw.CreatePart(h); err != nil {
		return "", "", "", fmt.Errorf("build form: %w", err)
	}
	head = b.String()
	b.Reset()
	if err := mw.Close(); err != nil {
		return "", "", "", fmt.Errorf("build form: %w", err)
	}
	return head, b.String(), mw.FormDataContentType(), nil
}

// sanitizeName keeps a file name to characters a header carries safely.
func sanitizeName(name string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', strings.ContainsRune("._-+", r):
			return r
		}
		return '_'
	}, name)
}
