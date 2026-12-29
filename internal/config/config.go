package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Scenario holds the conversation and privacy policy of one profile. The
// provider configuration below is shared machinery, layered from .env files.
type Scenario struct {
	ProfileID        string
	Language         string // de or ru: service prompts, transcript guard and TTS guide
	STTLanguage      string // hosted STT; custom uses CUSTOM_STT_LANGUAGE when set
	GreetingPrompt   string
	GreetingNotice   string // fixed caller disclosure, spoken before generated greeting
	ThemePrompt      string // {theme} is replaced with the selected theme
	SilencePrompt    string
	SilenceLine      string
	GlitchLine       string
	OutageLine       string
	HistoryRole      string
	SummaryEnabled   bool
	SummaryPrefix    string
	LogUtterances    bool
	MaxRecordSeconds int    // maximum length of one caller utterance
	SummaryMode      string // analysis or transcript_advice
	// FailureSound is an Asterisk sound (a name such as "custom/tts-down",
	// no extension) played when the voice cannot speak at all, right before
	// the call ends. Empty: the call ends without it.
	FailureSound string
}

type Config struct {
	Scenario
	ProfileIDs          []string // explicit allowlist for named profiles
	LogFile             string   // LOG_FILE, created 0600; default /tmp/german_trainer.log
	GroqAPIKey          string
	ElevenAPIKey        string
	ElevenVoiceID       string
	ElevenModel         string
	OpenAITTSAPIKey     string
	OpenAIAPIKey        string // direct dialog API
	OpenAIModel         string
	OpenAIVoice         string
	TTSEngine           string
	STTEngine           string
	ClaudeModel         string
	PiperModel          string
	SkillFile           string
	SummarySkillFile    string
	ClaudeBin           string
	CodexBin            string
	CodexRunner         string
	HistoryDir          string
	NotifyWebhookURL    string
	NotifyWebhookToken  string
	WebhookBaseURL      string
	PolzaAPIKey         string
	PolzaSTTModel       string
	PolzaTTSModel       string
	PolzaTTSVoice       string
	OpenRouterAPIKey    string
	OpenRouterSTTModel  string
	OpenRouterTTSModel  string
	OpenRouterTTSVoice  string
	OpenRouterTTSFormat string
	YandexToken         string
	YandexAuthType      string // auto (API key or t1. IAM token), api-key, iam
	YandexFolderID      string // required for a user IAM token; optional for service accounts
	YandexTTSModel      string // livetts or general
	YandexTTSVoice      string
	YandexTTSRole       string
	TTSStyleTags        string // grok|gemini|elevenlabs|yandex|higgs|off|auto (see tts.DialectFor)
	ThemesFile          string

	// The "custom" TTS engine: our own server, which streams PCM as NDJSON and
	// reserves a place per call (see internal/tts/custom.go).
	CustomTTSURL         string // CUSTOM_TTS_URL, base URL without the /api path
	CustomTTSToken       string // CUSTOM_TTS_TOKEN, bearer token
	CustomTTSVoice       string // CUSTOM_TTS_VOICE, female (default) or male
	CustomTTSLanguage    string // CUSTOM_TTS_LANGUAGE, de-DE (default, the only one served)
	CustomTTSMaxParallel int    // CUSTOM_TTS_MAX_PARALLEL, requests at once across all calls

	// TTS fallback. When the custom engine has no place for a call or fails in
	// the middle of one, the rest of the call speaks through this engine.
	TTSFallbackEngine string // TTS_FALLBACK_ENGINE, empty: no fallback

	// The "custom" STT engine: our own two recognition servers, equal and
	// updated one at a time (see internal/stt/custom.go).
	CustomSTTURLs        []string      // CUSTOM_STT_URLS (comma-separated), base URLs without the /api path
	CustomSTTToken       string        // CUSTOM_STT_TOKEN, one bearer token for both; not the TTS one
	CustomSTTLanguage    string        // CUSTOM_STT_LANGUAGE, "auto": field not sent
	CustomSTTTimeout     time.Duration // CUSTOM_STT_TIMEOUT, whole seconds for one recording
	CustomSTTMaxParallel int           // CUSTOM_STT_MAX_PARALLEL, requests at once across all calls

	// STT fallback: a failed transcription can be retried on a hosted engine
	// instead of costing the turn.
	STTFallbackEngine  string        // STT_FALLBACK_ENGINE, empty: no fallback
	STTFallbackTimeout time.Duration // STT_FALLBACK_TIMEOUT, whole seconds

	// LLM provider selection and per-task model settings. LLM_ENGINE sets the
	// baseline; LLM_DIALOG_ENGINE / LLM_SUMMARY_ENGINE override it per task, so
	// the dialog can run on one provider and the post-call report on another.
	LLMEngine             string // "polza" (default), "openrouter", "claude" or "codex"
	LLMDialogEngine       string // optional override for the dialog, also supports "openai"
	LLMSummaryEngine      string // optional override for the summary
	LLMModel              string // dialog model id
	LLMSummaryModel       string // post-call summary model id
	LLMDialogTemperature  string // optional; omit for models that reject it
	LLMDialogReasoning    string // optional reasoning effort (reasoning models only)
	LLMDialogMaxTokens    int
	LLMSummaryTemperature string
	LLMSummaryReasoning   string
	LLMSummaryMaxTokens   int

	// Resilience knobs. A provider outage used to end a turn in silence: on
	// 2026-08-19 OpenRouter's shared pool for the dialog model answered 429 for
	// several minutes and the call degraded into a loop of empty turns. The
	// fallback lists let OpenRouter answer from another model inside the same
	// request; the retry counts cover a short-lived blip.
	LLMDialogFallbackModels  []string // LLM_DIALOG_FALLBACK_MODELS (comma-separated)
	LLMSummaryFallbackModels []string // LLM_SUMMARY_FALLBACK_MODELS (comma-separated)
	LLMDialogRetries         int      // LLM_DIALOG_RETRIES, attempts per turn
	LLMSummaryRetries        int      // LLM_SUMMARY_RETRIES, attempts per report

	// Claude CLI run settings, passed per invocation via --settings so the AGI
	// runs neither depend on nor disturb the interactive settings of the user
	// the CLI runs as. The output cap matters most: a full post-call analysis
	// is ~25k output tokens and the CLI's own 32k default used to cut the
	// reply in two.
	ClaudeMaxOutputTokens   int    // CLAUDE_MAX_OUTPUT_TOKENS
	ClaudeMaxThinkingTokens int    // CLAUDE_MAX_THINKING_TOKENS
	ClaudeEffort            string // CLAUDE_EFFORT: low|medium|high|xhigh
}

// Built-in model for the openrouter backend. Pinned to an exact version on
// purpose: OpenRouter's floating "~vendor/model-latest" aliases silently swap in
// whatever is newest, and latency is part of the requirement here — a call turn
// has to come back in about a second. Measured against SKILL.md, this model
// answers in ~0.7s and keeps to the persona's format rules.
const defaultOpenRouterModel = "mistralai/mistral-medium-3-5"

// Built-in fallback chain for the openrouter backend, in order. The entries must
// sit behind a *different* upstream vendor than the default model (Mistral): a
// shared-pool rate limit hits one vendor at a time, and that is exactly what
// took the dialog down on 2026-08-19.
//
// Measured on a tutor-sized German turn against ~0.6s for the primary:
// google/gemini-3.5-flash-lite 0.6-1.1s at $0.00017 (Google, half the primary's
// cost per turn), openai/gpt-5.4-mini 0.9-1.7s, anthropic/claude-haiku-4.5
// 1.7-2.5s. Latency is the requirement here, hence the order. Also verified:
// flash-lite reports reasoning_tokens=0, i.e. it does not silently think — a
// real hazard on gemini-3.x, where thinking costs seconds per turn.
var defaultOpenRouterFallbacks = []string{
	"google/gemini-3.5-flash-lite",
}

// defaultModel picks the built-in model id for an engine. The claude backend
// ignores it (it runs CLAUDE_MODEL); Codex uses the per-task model ids.
func defaultModel(engine, polzaModel string) string {
	if engine == "codex" || engine == "openai" {
		return "gpt-6-luna"
	}
	if engine == "openrouter" {
		return defaultOpenRouterModel
	}
	return polzaModel
}

// splitList parses a comma-separated list, dropping blanks.
func splitList(v string) []string {
	var out []string
	for _, part := range strings.Split(v, ",") {
		if m := strings.TrimSpace(part); m != "" {
			out = append(out, m)
		}
	}
	return out
}

// resolveFallbacks settles the fallback chain for one task. Only the openrouter
// engine can use one (it is sent as that API's "models" array), and the primary
// model is filtered out: it is always tried first anyway, and OpenRouter
// validates every id in the list, so a duplicate is pointless noise.
func resolveFallbacks(engine string, configured []string, primary string) []string {
	if engine != "openrouter" {
		return nil
	}
	if configured == nil {
		configured = defaultOpenRouterFallbacks
	}
	out := make([]string, 0, len(configured))
	for _, m := range configured {
		if m != primary {
			out = append(out, m)
		}
	}
	return out
}

// Numeric settings are parsed strictly: a value that is not a whole number, or
// that falls outside its range, is a configuration error naming the key. A
// typo used to read as zero and silently select a default, and an overflow
// turned a retry count into an unbounded one.
func intIn(key, val string, min, max int) (int, error) {
	n, err := strconv.Atoi(val)
	if err != nil || n < min || n > max {
		return 0, fmt.Errorf("%s must be a whole number between %d and %d", key, min, max)
	}
	return n, nil
}

// seconds parses a timeout written as whole seconds, the unit every timeout
// key in the .env uses. 0 keeps meaning "the built-in default", as it always
// has; the upper bound keeps the conversion to a Duration far from overflow.
func seconds(key, val string) (time.Duration, error) {
	n, err := intIn(key, val, 0, 600)
	return time.Duration(n) * time.Second, err
}

// flag parses a boolean setting. Only true and false, in lowercase, are
// accepted. Every other value, "TRUE" included, used to read as false without
// a word; reading "TRUE" as true now would silently turn on what a profile had
// off (LOG_UTTERANCES puts the caller's speech into the log), so such a value
// stops the load instead and names the key.
func flag(key, val string) (bool, error) {
	switch val {
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	return false, fmt.Errorf("%s must be true or false, in lowercase", key)
}

func Load(path string) (*Config, error) { return LoadProfile(path, "") }

var profileIDPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// LoadProfile layers a named profile over the existing .env. The AGI argument
// is only an ID from PROFILE_IDS; it can never supply a path. Profile files
// always live next to the base .env, under profiles/<id>.env.
func LoadProfile(path, id string) (*Config, error) {
	cfg := &Config{Scenario: Scenario{SummaryEnabled: true, LogUtterances: true}}
	if err := applyFile(cfg, path); err != nil {
		return nil, err
	}
	if id == "" || id == "german" {
		cfg.ProfileID = "german"
		defaults(cfg)
		return cfg, nil
	}
	if !profileIDPattern.MatchString(id) || !contains(cfg.ProfileIDs, id) {
		return nil, fmt.Errorf("unknown profile %q", id)
	}
	// Scenario fields must be supplied by the named profile. In particular, a
	// missing prompt must never silently turn a private call into the tutor.
	cfg.SkillFile, cfg.SummarySkillFile, cfg.ThemesFile = "", "", ""
	cfg.Language, cfg.STTLanguage = "", ""
	cfg.CustomSTTLanguage = ""
	cfg.NotifyWebhookURL, cfg.NotifyWebhookToken, cfg.SummaryPrefix = "", "", ""
	cfg.GreetingPrompt, cfg.ThemePrompt, cfg.SilencePrompt = "", "", ""
	cfg.GreetingNotice = ""
	cfg.SilenceLine, cfg.GlitchLine, cfg.OutageLine = "", "", ""
	cfg.HistoryRole = ""
	cfg.FailureSound = ""
	cfg.SummaryEnabled = false
	cfg.LogUtterances = false
	cfg.MaxRecordSeconds = 0
	cfg.SummaryMode = ""
	profilePath := filepath.Join(filepath.Dir(path), "profiles", id+".env")
	if err := applyFile(cfg, profilePath); err != nil {
		return nil, err
	}
	cfg.ProfileID = id
	if cfg.Language == "" {
		return nil, fmt.Errorf("profile %q: LANGUAGE is required", id)
	}
	defaults(cfg)
	if cfg.Language != "ru" && cfg.Language != "de" {
		return nil, fmt.Errorf("profile %q: LANGUAGE must be de or ru", id)
	}
	if cfg.SkillFile == "" || cfg.GreetingPrompt == "" || cfg.SilencePrompt == "" || cfg.SilenceLine == "" || cfg.GlitchLine == "" || cfg.OutageLine == "" || cfg.HistoryRole == "" {
		return nil, fmt.Errorf("profile %q: required scenario settings are missing", id)
	}
	if cfg.ThemesFile != "" && cfg.ThemePrompt == "" {
		return nil, fmt.Errorf("profile %q: THEME_PROMPT required when THEMES_FILE is set", id)
	}
	if cfg.SummaryEnabled && cfg.SummarySkillFile == "" {
		return nil, fmt.Errorf("profile %q: SUMMARY_SKILL_FILE required when summary is enabled", id)
	}
	return cfg, nil
}

func contains(items []string, item string) bool {
	for _, candidate := range items {
		if candidate == item {
			return true
		}
	}
	return false
}

func applyFile(cfg *Config, path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("open env file %s: %w", path, err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}
		if err := set(cfg, strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])); err != nil {
			return fmt.Errorf("%s: %w", filepath.Base(path), err)
		}
	}
	return nil
}

// set applies one key. Values are never part of an error: a key can hold a
// secret.
func set(cfg *Config, key, val string) error {
	var err error
	switch key {
	case "PROFILE_IDS":
		cfg.ProfileIDs = splitList(val)
	case "LANGUAGE":
		cfg.Language = val
	case "STT_LANGUAGE":
		cfg.STTLanguage = val
	case "GREETING_PROMPT":
		cfg.GreetingPrompt = val
	case "GREETING_NOTICE":
		cfg.GreetingNotice = val
	case "THEME_PROMPT":
		cfg.ThemePrompt = val
	case "SILENCE_PROMPT":
		cfg.SilencePrompt = val
	case "SILENCE_LINE":
		cfg.SilenceLine = val
	case "GLITCH_LINE":
		cfg.GlitchLine = val
	case "OUTAGE_LINE":
		cfg.OutageLine = val
	case "HISTORY_ROLE":
		cfg.HistoryRole = val
	case "FAILURE_SOUND":
		cfg.FailureSound = val
	case "LOG_FILE":
		cfg.LogFile = val
	case "SUMMARY_ENABLED":
		cfg.SummaryEnabled, err = flag(key, val)
	case "SUMMARY_PREFIX":
		cfg.SummaryPrefix = val
	case "LOG_UTTERANCES":
		cfg.LogUtterances, err = flag(key, val)
	case "MAX_RECORD_SECONDS":
		// Two seconds is the shortest recording that can hold the 1.2s
		// of speech a turn needs before it is sent to STT.
		cfg.MaxRecordSeconds, err = intIn(key, val, 2, 900)
	case "SUMMARY_MODE":
		if val != "analysis" && val != "transcript_advice" {
			return fmt.Errorf("SUMMARY_MODE must be analysis or transcript_advice")
		}
		cfg.SummaryMode = val
	case "GROQ_API_KEY":
		cfg.GroqAPIKey = val
	case "ELEVENLABS_API_KEY":
		cfg.ElevenAPIKey = val
	case "ELEVENLABS_VOICE_ID":
		cfg.ElevenVoiceID = val
	case "ELEVENLABS_MODEL":
		cfg.ElevenModel = val
	case "OPENAI_TTS_API_KEY":
		cfg.OpenAITTSAPIKey = val
	case "OPENAI_API_KEY":
		cfg.OpenAIAPIKey = val
	case "OPENAI_TTS_MODEL":
		cfg.OpenAIModel = val
	case "OPENAI_TTS_VOICE":
		cfg.OpenAIVoice = val
	case "TTS_ENGINE":
		cfg.TTSEngine = val
	case "TTS_STYLE_TAGS":
		cfg.TTSStyleTags = val
	case "TTS_FALLBACK_ENGINE":
		cfg.TTSFallbackEngine = val
	case "CUSTOM_TTS_URL":
		cfg.CustomTTSURL = val
	case "CUSTOM_TTS_TOKEN":
		cfg.CustomTTSToken = val
	case "CUSTOM_TTS_VOICE":
		cfg.CustomTTSVoice = val
	case "CUSTOM_TTS_LANGUAGE":
		cfg.CustomTTSLanguage = val
	case "CUSTOM_TTS_MAX_PARALLEL":
		cfg.CustomTTSMaxParallel, err = intIn(key, val, 1, maxParallel)
	case "YANDEX_TOKEN":
		cfg.YandexToken = val
	case "YANDEX_AUTH_TYPE":
		cfg.YandexAuthType = val
	case "YANDEX_FOLDER_ID":
		cfg.YandexFolderID = val
	case "YANDEX_TTS_MODEL":
		cfg.YandexTTSModel = val
	case "YANDEX_TTS_VOICE":
		cfg.YandexTTSVoice = val
	case "YANDEX_TTS_ROLE":
		cfg.YandexTTSRole = val
	case "CLAUDE_MODEL":
		cfg.ClaudeModel = val
	case "PIPER_MODEL":
		cfg.PiperModel = val
	case "SKILL_FILE":
		cfg.SkillFile = val
	case "SUMMARY_SKILL_FILE":
		cfg.SummarySkillFile = val
	case "CLAUDE_BIN":
		cfg.ClaudeBin = val
	case "CODEX_BIN":
		cfg.CodexBin = val
	case "CODEX_RUNNER":
		cfg.CodexRunner = val
	case "HISTORY_DIR":
		cfg.HistoryDir = val
	case "NOTIFY_WEBHOOK_URL":
		cfg.NotifyWebhookURL = val
	case "NOTIFY_WEBHOOK_TOKEN":
		cfg.NotifyWebhookToken = val
	case "WEBHOOK_URL":
		cfg.WebhookBaseURL = val
	case "STT_ENGINE":
		cfg.STTEngine = val
	case "POLZA_API_KEY":
		cfg.PolzaAPIKey = val
	case "POLZA_STT_MODEL":
		cfg.PolzaSTTModel = val
	case "POLZA_TTS_MODEL":
		cfg.PolzaTTSModel = val
	case "POLZA_TTS_VOICE":
		cfg.PolzaTTSVoice = val
	case "OPENROUTER_API_KEY":
		cfg.OpenRouterAPIKey = val
	case "OPENROUTER_STT_MODEL":
		cfg.OpenRouterSTTModel = val
	case "OPENROUTER_TTS_MODEL":
		cfg.OpenRouterTTSModel = val
	case "OPENROUTER_TTS_VOICE":
		cfg.OpenRouterTTSVoice = val
	case "OPENROUTER_TTS_FORMAT":
		cfg.OpenRouterTTSFormat = val
	case "CUSTOM_STT_URLS":
		cfg.CustomSTTURLs = splitList(val)
	case "CUSTOM_STT_TOKEN":
		cfg.CustomSTTToken = val
	case "CUSTOM_STT_MAX_PARALLEL":
		cfg.CustomSTTMaxParallel, err = intIn(key, val, 1, maxParallel)
	case "CUSTOM_STT_LANGUAGE":
		cfg.CustomSTTLanguage = val
	case "CUSTOM_STT_TIMEOUT":
		cfg.CustomSTTTimeout, err = seconds(key, val)
	case "STT_FALLBACK_ENGINE":
		cfg.STTFallbackEngine = val
	case "STT_FALLBACK_TIMEOUT":
		cfg.STTFallbackTimeout, err = seconds(key, val)
	case "THEMES_FILE":
		cfg.ThemesFile = val
	case "LLM_ENGINE":
		cfg.LLMEngine = val
	case "LLM_DIALOG_ENGINE":
		cfg.LLMDialogEngine = val
	case "LLM_SUMMARY_ENGINE":
		cfg.LLMSummaryEngine = val
	case "LLM_MODEL":
		cfg.LLMModel = val
	case "LLM_SUMMARY_MODEL":
		cfg.LLMSummaryModel = val
	case "LLM_DIALOG_TEMPERATURE":
		cfg.LLMDialogTemperature = val
	case "LLM_DIALOG_REASONING":
		cfg.LLMDialogReasoning = val
	case "LLM_DIALOG_MAX_TOKENS":
		cfg.LLMDialogMaxTokens, err = intIn(key, val, 0, maxTokens)
	case "LLM_SUMMARY_TEMPERATURE":
		cfg.LLMSummaryTemperature = val
	case "LLM_SUMMARY_REASONING":
		cfg.LLMSummaryReasoning = val
	case "LLM_SUMMARY_MAX_TOKENS":
		cfg.LLMSummaryMaxTokens, err = intIn(key, val, 0, maxTokens)
	case "LLM_DIALOG_FALLBACK_MODELS":
		// A present-but-empty key means "no fallback", which is why this is
		// a non-nil empty slice: nil selects the built-in chain below.
		cfg.LLMDialogFallbackModels = append([]string{}, splitList(val)...)
	case "LLM_SUMMARY_FALLBACK_MODELS":
		cfg.LLMSummaryFallbackModels = append([]string{}, splitList(val)...)
	case "LLM_DIALOG_RETRIES":
		cfg.LLMDialogRetries, err = intIn(key, val, 0, maxRetries)
	case "LLM_SUMMARY_RETRIES":
		cfg.LLMSummaryRetries, err = intIn(key, val, 0, maxRetries)
	case "CLAUDE_MAX_OUTPUT_TOKENS":
		cfg.ClaudeMaxOutputTokens, err = intIn(key, val, 0, maxTokens)
	case "CLAUDE_MAX_THINKING_TOKENS":
		cfg.ClaudeMaxThinkingTokens, err = intIn(key, val, 0, maxTokens)
	case "CLAUDE_EFFORT":
		cfg.ClaudeEffort = val
	}
	return err
}

// Upper bounds of the numeric keys. 0 keeps its historical meaning, "use the
// built-in default" (or, for MAX_TOKENS, "do not send the field").
const (
	maxTokens   = 1000000
	maxRetries  = 10
	maxParallel = 64
)

// DefaultLogFile is the log without LOG_FILE.
const DefaultLogFile = "/tmp/german_trainer.log"

func defaults(cfg *Config) {
	if cfg.LogFile == "" {
		cfg.LogFile = DefaultLogFile
	}
	if cfg.MaxRecordSeconds == 0 {
		cfg.MaxRecordSeconds = 150
	}
	if cfg.SummaryMode == "" {
		cfg.SummaryMode = "analysis"
	}
	if cfg.CodexBin == "" {
		cfg.CodexBin = "/usr/local/bin/codex"
	}
	if cfg.CodexRunner == "" {
		cfg.CodexRunner = "/usr/local/libexec/german-trainer-codex"
	}
	// Defaults so the app runs with a minimal .env.
	if cfg.LLMEngine == "" {
		cfg.LLMEngine = "polza"
	}
	// An unset per-task engine inherits the shared one.
	if cfg.LLMDialogEngine == "" {
		cfg.LLMDialogEngine = cfg.LLMEngine
	}
	if cfg.LLMSummaryEngine == "" {
		cfg.LLMSummaryEngine = cfg.LLMEngine
	}
	if cfg.LLMModel == "" {
		cfg.LLMModel = defaultModel(cfg.LLMDialogEngine, "openai/gpt-5.4-mini")
	}
	if cfg.LLMSummaryModel == "" {
		cfg.LLMSummaryModel = defaultModel(cfg.LLMSummaryEngine, "google/gemini-3.5-flash")
	}
	// A dialog turn is retried while the caller waits on hold music, so it gets
	// fewer attempts than the post-call report, which nobody is listening to.
	if cfg.LLMDialogRetries == 0 {
		cfg.LLMDialogRetries = 2
	}
	if cfg.LLMSummaryRetries == 0 {
		cfg.LLMSummaryRetries = 3
	}
	// Fallback chains depend on the model ids resolved just above.
	cfg.LLMDialogFallbackModels = resolveFallbacks(cfg.LLMDialogEngine, cfg.LLMDialogFallbackModels, cfg.LLMModel)
	cfg.LLMSummaryFallbackModels = resolveFallbacks(cfg.LLMSummaryEngine, cfg.LLMSummaryFallbackModels, cfg.LLMSummaryModel)

	// STT defaults. The language is spelled out rather than left to the server;
	// CUSTOM_STT_LANGUAGE=auto omits the field.
	if cfg.Language == "" {
		cfg.Language = "de"
	}
	if cfg.STTLanguage == "" {
		cfg.STTLanguage = cfg.Language
	}
	if cfg.CustomSTTLanguage == "" {
		cfg.CustomSTTLanguage = cfg.STTLanguage
	}
	// Two requests of 15s: one server that swallows the recording still leaves
	// the other its full time.
	if cfg.CustomSTTTimeout == 0 {
		cfg.CustomSTTTimeout = 30 * time.Second
	}
	// What was agreed with the services, which also carry live calls of others.
	if cfg.CustomSTTMaxParallel == 0 {
		cfg.CustomSTTMaxParallel = 4
	}
	if cfg.CustomTTSMaxParallel == 0 {
		cfg.CustomTTSMaxParallel = 2
	}
	// The fallback engine runs after the primary already spent its budget, so it
	// gets a tighter cap than its own default (60s on openrouter/polza): measured
	// p99 there is 4.9s, and a caller who has listened to 50s of hold music has
	// lost the turn either way.
	if cfg.STTFallbackTimeout == 0 {
		cfg.STTFallbackTimeout = 20 * time.Second
	}
	// The server serves one language and two voices; the language is still sent
	// explicitly so a server that learns more of them gets told.
	if cfg.CustomTTSVoice == "" {
		cfg.CustomTTSVoice = "female"
	}
	if cfg.CustomTTSLanguage == "" {
		cfg.CustomTTSLanguage = "de-DE"
	}

	// 64k is the model ceiling and twice the CLI default; the analysis plus its
	// thinking must fit in one reply. CLAUDE_EFFORT is left unset (the CLI's own
	// setting applies) — set it to low/medium to spend fewer tokens per report.
	if cfg.ClaudeMaxOutputTokens == 0 {
		cfg.ClaudeMaxOutputTokens = 64000
	}
	if cfg.ClaudeMaxThinkingTokens == 0 {
		cfg.ClaudeMaxThinkingTokens = 8192
	}
	if cfg.ProfileID == "german" {
		if cfg.GreetingPrompt == "" {
			cfg.GreetingPrompt = "Starte ein neues Gespräch. Begrüße den Anrufer und schlage ein Thema vor."
		}
		if cfg.ThemePrompt == "" {
			cfg.ThemePrompt = "Starte ein neues Gespräch. Begrüße den Anrufer kurz und stelle ihm folgende Frage als Gesprächseinstieg: {theme}"
		}
		if cfg.SilencePrompt == "" {
			cfg.SilencePrompt = "Der Nutzer hat nichts gesagt. Fordere ihn auf, etwas zu sagen."
		}
		if cfg.SilenceLine == "" {
			cfg.SilenceLine = "Ich höre nichts. Sag bitte etwas!"
		}
		if cfg.GlitchLine == "" {
			cfg.GlitchLine = "Entschuldigung, ich habe gerade ein technisches Problem. Sag das bitte noch einmal."
		}
		if cfg.OutageLine == "" {
			cfg.OutageLine = "Es tut mir leid, mein System antwortet im Moment nicht. Ruf bitte später noch einmal an. Tschüss!"
		}
		if cfg.HistoryRole == "" {
			cfg.HistoryRole = "Tutor"
		}
		if cfg.SummaryPrefix == "" {
			cfg.SummaryPrefix = "Вот транскрипт разговора:\n\n"
		}
	}
}
