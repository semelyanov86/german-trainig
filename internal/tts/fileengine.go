package tts

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"german-trainer/internal/httpx"
	"german-trainer/internal/proc"
)

// The file engines share one shape: a JSON request, an audio reply (or a link
// to one), ffmpeg down to the 8 kHz WAV Asterisk plays. The rules they share
// live here.
const (
	// fileEngineTimeout bounds one synthesis, download and conversion
	// included. The caller waits on hold music throughout.
	fileEngineTimeout = 60 * time.Second
	// maxAudioBytes bounds a synthesized reply. Five minutes of 24 kHz PCM
	// is 14 MB; an mp3 of the same is a fraction of that.
	maxAudioBytes = 32 << 20
	// maxErrorDetail bounds the provider message kept in an error.
	maxErrorDetail = 512
	// maxDownloadRedirects bounds the hops of an audio link.
	maxDownloadRedirects = 3
)

// apiClient talks to the providers' own endpoints. It refuses redirects: a
// redirect would carry the request body, and with ElevenLabs its xi-api-key
// header, to wherever the reply points.
var apiClient = httpx.NewClient()

// requestAudio posts a JSON payload and returns the body of a 200 reply. A
// failed reply's body is read only for a bounded diagnostic message.
func requestAudio(ctx context.Context, engine, endpoint string, headers map[string]string, payload interface{}) ([]byte, string, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, "", fmt.Errorf("%s tts encode request: %w", engine, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, "", fmt.Errorf("%s tts create request: %w", engine, httpx.StripURL(err))
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := apiClient.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("%s tts request: %w", engine, httpx.StripURL(err))
	}
	defer httpx.Close(resp.Body)
	if resp.StatusCode != http.StatusOK {
		detail, readErr := io.ReadAll(io.LimitReader(resp.Body, maxErrorDetail))
		msg := httpx.Excerpt(string(detail), maxErrorDetail)
		if readErr != nil {
			msg = "error body unreadable: " + readErr.Error()
		}
		return nil, "", fmt.Errorf("%s tts HTTP %d: %s", engine, resp.StatusCode, msg)
	}
	data, err := httpx.ReadLimited(resp.Body, maxAudioBytes)
	if err != nil {
		return nil, "", fmt.Errorf("%s tts read response: %w", engine, err)
	}
	return data, resp.Header.Get("Content-Type"), nil
}

// createFile creates a new file readable by this user only. A name that
// already exists is an error rather than a file to overwrite.
func createFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
}

// writeNew writes data to a new private file and reports a failed close,
// which on a full disk is where a short write shows up.
func writeNew(path string, data []byte) error {
	f, err := createFile(path)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

// audioLink is a reply that points at the audio instead of carrying it. The
// link comes from the provider's JSON, so it is checked before it is fetched:
// https only, a host name that is plain ASCII and of DNS length, no
// credentials, no port other than 443 — and the address it resolves to, on
// every hop, must be a public one, so a reply cannot point the server at its
// own loopback or private network.
func checkAudioLink(raw string) (*url.URL, error) {
	if len(raw) > 2048 {
		return nil, errors.New("audio link too long")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New("audio link unparsable")
	}
	host := u.Hostname()
	switch {
	case u.Scheme != "https":
		return nil, errors.New("audio link is not https")
	case u.User != nil:
		return nil, errors.New("audio link carries credentials")
	case host == "" || len(host) > 253:
		return nil, errors.New("audio link host invalid")
	case u.Port() != "" && u.Port() != "443":
		return nil, errors.New("audio link uses a non-standard port")
	}
	for _, r := range host {
		// IDNA conversion of arbitrary Unicode host names is where the
		// current net/http advisories sit; the providers' CDNs use ASCII.
		if r > 0x7e || r <= 0x20 {
			return nil, errors.New("audio link host is not plain ASCII")
		}
	}
	if ip := net.ParseIP(host); ip != nil && !publicIP(ip) {
		return nil, errors.New("audio link points at a non-public address")
	}
	return u, nil
}

func publicIP(ip net.IP) bool {
	return !ip.IsLoopback() && !ip.IsPrivate() && !ip.IsUnspecified() && !ip.IsLinkLocalUnicast() &&
		!ip.IsLinkLocalMulticast() && !ip.IsInterfaceLocalMulticast() && !ip.IsMulticast()
}

// downloadClient fetches audio links. Its dialer refuses non-public addresses
// after DNS resolution, so a public name resolving to 127.0.0.1 is refused as
// well; each redirect is checked like the first link.
var downloadClient = &http.Client{
	Transport: &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout: 10 * time.Second,
			Control: func(_, address string, _ syscall.RawConn) error {
				host, _, err := net.SplitHostPort(address)
				if err != nil {
					return err
				}
				if ip := net.ParseIP(host); ip == nil || !publicIP(ip) {
					return errors.New("audio link resolves to a non-public address")
				}
				return nil
			},
		}).DialContext,
		ForceAttemptHTTP2:   true,
		TLSHandshakeTimeout: 10 * time.Second,
	},
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > maxDownloadRedirects {
			return errors.New("audio link redirects too often")
		}
		_, err := checkAudioLink(req.URL.String())
		return err
	},
}

// downloadAudio fetches an audio link into a new private file.
func downloadAudio(ctx context.Context, engine, raw, path string) error {
	u, err := checkAudioLink(raw)
	if err != nil {
		return fmt.Errorf("%s tts: %w", engine, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return fmt.Errorf("%s tts download: %w", engine, httpx.StripURL(err))
	}
	resp, err := downloadClient.Do(req)
	if err != nil {
		return fmt.Errorf("%s tts download: %w", engine, httpx.StripURL(err))
	}
	defer httpx.Close(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s tts download HTTP %d", engine, resp.StatusCode)
	}
	data, err := httpx.ReadLimited(resp.Body, maxAudioBytes)
	if err != nil {
		return fmt.Errorf("%s tts download: %w", engine, err)
	}
	if err := writeNew(path, data); err != nil {
		return fmt.Errorf("%s tts write audio: %w", engine, err)
	}
	return nil
}

// toPhoneWAV converts src to the 8 kHz mono 16-bit WAV Asterisk plays. The
// output file is created first so it gets private permissions; ffmpeg then
// writes into it. Its output is kept out of the error: it names the paths.
func toPhoneWAV(ctx context.Context, engine, src, dst string, inputArgs []string) error {
	if err := writeNew(dst, nil); err != nil {
		return fmt.Errorf("%s tts create wav: %w", engine, err)
	}
	args := append([]string{"-nostdin", "-hide_banner", "-loglevel", "error", "-y"}, inputArgs...)
	args = append(args, "-i", src, "-ar", "8000", "-ac", "1", "-acodec", "pcm_s16le", "-f", "wav", dst)
	if _, err := proc.Run(ctx, exec.Command("ffmpeg", args...), nil, 1<<20); err != nil {
		return fmt.Errorf("%s tts ffmpeg: %w", engine, err)
	}
	return nil
}

// rawPCM describes a headerless PCM reply for ffmpeg, from its media type.
// "audio/L16" is the registered type, big-endian by definition (RFC 2586);
// "audio/pcm" is the little-endian raw PCM Gemini TTS sends. Media types are
// case-insensitive. A rate or channel count left out means the Gemini
// default of 24 kHz mono; one that is given but out of range is an error: the
// audio would be decoded at the wrong speed or as noise.
func rawPCM(contentType string) ([]string, bool, error) {
	media, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil, false, nil
	}
	var format string
	switch media {
	case "audio/l16":
		format = "s16be"
	case "audio/pcm":
		format = "s16le"
	default:
		return nil, false, nil
	}
	rate, channels := "24000", "1"
	if v, ok := params["rate"]; ok {
		n, err := strconv.Atoi(v)
		if err != nil || n < 8000 || n > 192000 {
			return nil, true, errors.New("raw PCM reply with an unsupported rate")
		}
		rate = strconv.Itoa(n)
	}
	if v, ok := params["channels"]; ok {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 8 {
			return nil, true, errors.New("raw PCM reply with an unsupported channel count")
		}
		channels = strconv.Itoa(n)
	}
	return []string{"-f", format, "-ar", rate, "-ac", channels}, true, nil
}

// linkOrData resolves the {"audio": <base64|https link>} reply shape of the
// aggregators into a file.
func linkOrData(ctx context.Context, engine string, body []byte, path string) error {
	var result struct {
		Audio string `json:"audio"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return fmt.Errorf("%s tts parse response: %w", engine, err)
	}
	if result.Audio == "" {
		return fmt.Errorf("%s tts: empty audio in response", engine)
	}
	lower := strings.ToLower(result.Audio)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return downloadAudio(ctx, engine, result.Audio, path)
	}
	decoded, err := base64.StdEncoding.DecodeString(result.Audio)
	if err != nil {
		return fmt.Errorf("%s tts decode base64 audio: %w", engine, err)
	}
	if err := writeNew(path, decoded); err != nil {
		return fmt.Errorf("%s tts write audio: %w", engine, err)
	}
	return nil
}
