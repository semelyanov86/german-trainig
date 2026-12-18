package diaglog

import (
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
)

var httpStatus = regexp.MustCompile(`\bHTTP ([1-5][0-9][0-9])\b`)

// The fallback events are recognised only as the whole line the application
// writes, from its timestamp on, and only with engine names from a closed
// list: a provider error that happens to end in "... through x" must neither
// pass as a switch nor smuggle its own words into the fields.
const logStamp = `^(?:\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2} )?`

var sttFallbackAttempt = regexp.MustCompile(logStamp + `WARN (Custom|Groq|Polza|OpenRouter) STT failed [\s\S]*, falling back to (Custom|Groq|Polza|OpenRouter)\n$`)
var sttFallbackAnswered = regexp.MustCompile(logStamp + `(Custom|Groq|Polza|OpenRouter) STT answered instead of (Custom|Groq|Polza|OpenRouter)\n$`)
var ttsFallback = regexp.MustCompile(logStamp + `WARN TTS (custom) (failed|rejected this reply|has no place for this call) \([\s\S]*\),? (?:speaking it|the rest of the call speaks|the call speaks) through (elevenlabs|openai|polza|openrouter|yandex|piper)\n$`)
var ttsFallbackOutcome = map[string]string{"failed": "switch", "rejected this reply": "reply", "has no place for this call": "no_place"}
var safeProgress = regexp.MustCompile(`^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2} (Summary: generated \d+ chars|Summary: webhook sent, status 2\d\d|Summary: report not delivered|Cleanup complete|Private session started)\n$`)

// The complete event must match. An appended transcript, URL or provider error
// must never bypass the private log boundary through a diagnostic prefix.
var safeCallEvent = regexp.MustCompile(`^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2} (` +
	`Call started uniqueid=(?:[0-9]+(?:\.[0-9]+)?|unknown)|` +
	`Call turn uniqueid=(?:[0-9]+(?:\.[0-9]+)?|unknown) turn=[0-9]+|` +
	`Call ended uniqueid=(?:[0-9]+(?:\.[0-9]+)?|unknown) turn=[0-9]+ ` +
	`stage=(?:setup|answer|greeting_hold|greeting_llm|greeting_playback|record|record_fallback_playback|thinking_hold|silence_prompt|stt|stt_fallback_playback|history_fallback_playback|farewell_llm|farewell_playback|dialog_llm|dialog_fallback_playback|outage_playback|reply_playback) ` +
	`reason=(?:unexpected_exit|agi_error|config_error|session_error|prompt_error|answer_failed|channel_closed|greeting_llm_error|record_failed|record_errors|stt_errors|history_errors|tts_errors|tts_failed|terminated|farewell|dialog_errors|turn_limit) ` +
	`alive=(?:true|false) hangup_requested=(?:true|false) ` +
	`disconnect=(?:none|asterisk_hangup|reply_hangup|dead_channel|channel_down|write_error|input_error|input_eof|protocol_error|reply_timeout|signal_hangup|terminated) ` +
	`agi_command=(?:none|answer|hangup|status|record|playback|start_moh|stop_moh|other) ` +
	`agi_status=[0-9]+ agi_result=-?[0-9]+ agi_result_known=(?:true|false) duration_seconds=[0-9]+)\n$`)

// Writer is the final log boundary for a private profile. Provider errors may
// contain response bodies, URLs or CLI stderr, so no original line passes.
type Writer struct {
	Output    io.Writer
	ProfileID string // already validated against config's ID allowlist
}

func (w Writer) Write(p []byte) (int, error) {
	line := string(p)
	if match := safeCallEvent.FindStringSubmatch(line); len(match) == 2 {
		_, err := fmt.Fprintf(w.Output, "%s profile=%s: %s\n", time.Now().Format("2006/01/02 15:04:05"), w.ProfileID, match[1])
		return len(p), err
	}
	if match := safeProgress.FindStringSubmatch(line); len(match) == 2 {
		_, err := fmt.Fprintf(w.Output, "%s profile=%s: %s\n", time.Now().Format("2006/01/02 15:04:05"), w.ProfileID, match[1])
		return len(p), err
	}
	if m := sttFallbackAnswered.FindStringSubmatch(line); len(m) == 3 {
		_, err := fmt.Fprintf(w.Output, "%s profile=%s: STT fallback primary=%s fallback=%s outcome=answered\n", time.Now().Format("2006/01/02 15:04:05"), w.ProfileID, m[2], m[1])
		return len(p), err
	}
	if m := ttsFallback.FindStringSubmatch(line); len(m) == 4 {
		status := statusSuffix(line)
		_, err := fmt.Fprintf(w.Output, "%s profile=%s: TTS fallback primary=%s fallback=%s outcome=%s kind=%s%s\n", time.Now().Format("2006/01/02 15:04:05"), w.ProfileID, m[1], m[3], ttsFallbackOutcome[m[2]], failureKind(line, status), status)
		return len(p), err
	}
	if m := sttFallbackAttempt.FindStringSubmatch(line); len(m) == 3 {
		status := statusSuffix(line)
		_, err := fmt.Fprintf(w.Output, "%s profile=%s: STT fallback primary=%s fallback=%s outcome=attempt kind=%s%s\n", time.Now().Format("2006/01/02 15:04:05"), w.ProfileID, m[1], m[2], failureKind(line, status), status)
		return len(p), err
	}
	severity := ""
	switch {
	case strings.Contains(line, "ERROR"):
		severity = "ERROR"
	case strings.Contains(line, "WARN") || strings.Contains(strings.ToLower(line), "failed"):
		severity = "WARN"
	default:
		return len(p), nil
	}
	provider := "unknown"
	for _, name := range []string{"OpenRouter", "Polza", "Groq", "Custom", "Claude", "ElevenLabs", "OpenAI", "Yandex", "Piper", "ffmpeg"} {
		if strings.Contains(strings.ToLower(line), strings.ToLower(name)) {
			provider = name
			break
		}
	}
	status := statusSuffix(line)
	_, err := fmt.Fprintf(w.Output, "%s profile=%s: %s provider=%s kind=%s%s\n", time.Now().Format("2006/01/02 15:04:05"), w.ProfileID, severity, provider, failureKind(line, status), status)
	return len(p), err
}

// statusSuffix renders the HTTP status a failure line carries, if any.
func statusSuffix(line string) string {
	if m := httpStatus.FindStringSubmatch(line); len(m) == 2 {
		return " HTTP=" + m[1]
	}
	return ""
}

func failureKind(line, status string) string {
	lower := strings.ToLower(line)
	switch {
	case status != "":
		return "http"
	case strings.Contains(lower, "timeout") || strings.Contains(lower, "deadline exceeded") || strings.Contains(lower, "timed out"):
		return "timeout"
	case strings.Contains(lower, "connection refused") || strings.Contains(lower, "connection reset") || strings.Contains(lower, "network is unreachable") || strings.Contains(lower, "no such host"):
		return "network"
	case strings.Contains(lower, "cannot parse") || strings.Contains(lower, "parse response") || strings.Contains(lower, "without a \"text\" field") || strings.Contains(lower, "no choices"):
		return "schema"
	case strings.Contains(lower, "empty content") || strings.Contains(lower, "returned no text"):
		return "empty"
	case strings.Contains(lower, "claude error") || strings.Contains(lower, "claude stderr"):
		return "cli"
	default:
		return "other"
	}
}
