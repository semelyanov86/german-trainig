package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	"german-trainer/internal/agi"
	"german-trainer/internal/config"
	"german-trainer/internal/diaglog"
	"german-trainer/internal/llm"
	"german-trainer/internal/session"
	"german-trainer/internal/skill"
	"german-trainer/internal/stt"
	"german-trainer/internal/summary"
	"german-trainer/internal/theme"
	"german-trainer/internal/tts"
)

const (
	maxTurns   = 25
	silenceSec = 5
	envFile    = "/etc/german-trainer/.env"
	// Dedicated Asterisk MOH class for the "thinking" pause. It holds a pool of
	// AI-generated calm instrumental tracks with sort=random, so each hold plays
	// different music. Scoped to this app — the global "default" class is untouched.
	mohClass = "german-thinking"

	// Samples per second on a standard Asterisk channel; endpos is in samples.
	recordSampleRate = 8000
	// A recording holding less speech than this counts as "the caller said
	// nothing", and the STT round trip is skipped. Asterisk trims the trailing
	// silence, so endpos is roughly the speech it heard: every dead turn of the
	// 2026-08-19 call came back with ~1.02s (8160 samples) of line noise, out of
	// which the STT engine then invented words.
	minSpeechSamples = 9600 // 1.2s
	// After this many technical failures in a row the call ends with a spoken
	// apology instead of looping through turns nobody can answer.
	maxConsecutiveErrors = 3
	// postCallTimeout bounds everything after the hangup: the last
	// transcription, the report (a CLI report may take ten minutes) and its
	// delivery. Only SIGTERM cuts it shorter.
	postCallTimeout = 20 * time.Minute
)

// Retry profiles per task. A dialog turn is retried with the caller waiting on
// hold music, so it gives up quickly and lets the spoken fallback take over;
// the post-call report has no listener and can sit out a longer outage.
var (
	dialogRetry = llm.RetryPolicy{
		BaseDelay: 400 * time.Millisecond,
		MaxDelay:  2 * time.Second,
		Timeout:   20 * time.Second,
	}
	summaryRetry = llm.RetryPolicy{
		BaseDelay: 2 * time.Second,
		MaxDelay:  20 * time.Second,
		Timeout:   180 * time.Second,
	}
)

func main() {
	os.Exit(run(os.Args[1:], envFile))
}

func run(args []string, envPath string) int {
	validateOnly := len(args) == 2 && args[0] == "--check-profile"
	if validateOnly {
		args = args[1:]
	}
	profileID, err := selectedProfile(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	cfg, err := config.LoadProfile(envPath, profileID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config: %v\n", err)
		if !validateOnly {
			noteStartupFailure(startupLog, err)
		}
		return 1
	}
	if validateOnly {
		if err := checkConfig(cfg); err != nil {
			fmt.Fprintf(os.Stderr, "profile validation: %v\n", err)
			return 1
		}
		fmt.Printf("profile=%s language=%s max_record_seconds=%d summary_mode=%s dialog=%s summary=%s stt=%s tts=%s\n",
			cfg.ProfileID, cfg.Language, cfg.MaxRecordSeconds, cfg.SummaryMode,
			cfg.LLMDialogEngine, reportEngine(cfg), sttName(cfg.STTEngine), ttsName(cfg.TTSEngine))
		return 0
	}

	lf, err := openLog(cfg.LogFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "cannot open log: %v\n", err)
		return 1
	}
	defer func() {
		if err := lf.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "cannot close log: %v\n", err)
		}
	}()
	var logger *log.Logger
	if cfg.LogUtterances {
		logger = log.New(lf, "", log.LstdFlags)
	} else {
		logger = log.New(diaglog.Writer{Output: lf, ProfileID: cfg.ProfileID}, "", log.LstdFlags)
	}

	ch := agi.NewChannel(agiInput(), os.Stdout, logger)
	life, stop := watchSignals(ch, logger)
	defer stop()
	runCall(life, cfg, logger, ch)
	return 0
}

// startupLog receives a configuration that cannot be loaded at all. Its
// LOG_FILE is unknown then, so the line goes to the default log, where
// `task logs` looks: Asterisk keeps nothing of an AGI's stderr.
var startupLog = config.DefaultLogFile

// noteStartupFailure records why a call could not start. The error names keys
// and files, never a value.
func noteStartupFailure(path string, cause error) {
	f, err := openLog(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "cannot open log: %v\n", err)
		return
	}
	_, werr := fmt.Fprintf(f, "%s ERROR configuration, the call was not answered: %v\n", time.Now().Format("2006/01/02 15:04:05"), cause)
	if err := f.Close(); werr == nil {
		werr = err
	}
	if werr != nil {
		fmt.Fprintf(os.Stderr, "cannot write the log: %v\n", werr)
	}
}

// openLog opens the log for appending, readable by the service user only. A
// file that already exists is narrowed to 0600 too, and a symlink planted in
// place of the log is refused rather than followed. A file others can read
// that this user cannot narrow (it belongs to someone else) is refused as
// well: the log holds the caller's speech, and a call that cannot keep it
// private does not start.
func openLog(path string) (*os.File, error) {
	return openLogWith(path, func(f *os.File) error { return f.Chmod(0600) })
}

// openLogWith is openLog with the narrowing step given, so that a test can
// stand in for a file this user does not own.
func openLogWith(path string, narrowLog func(*os.File) error) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		if err := f.Close(); err != nil {
			return nil, fmt.Errorf("%s is not a regular file, and closing it failed: %w", path, err)
		}
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		if err := narrowLog(f); err != nil {
			if perm&0077 == 0 {
				// Narrower than 0600 already: nobody else can read it.
				return f, nil
			}
			if cerr := f.Close(); cerr != nil {
				return nil, fmt.Errorf("%s cannot be restricted to its owner (%v), and closing it failed: %w", path, err, cerr)
			}
			return nil, fmt.Errorf("%s is readable by others and cannot be restricted to its owner: %w", path, err)
		}
	}
	return f, nil
}

// agiInput returns stdin as a pollable file, so that the AGI channel can bound
// its wait for a reply and a termination can interrupt it. Asterisk hands the
// process a blocking pipe; switching its read end to non-blocking mode affects
// this process alone. Where that fails, stdin is read as before.
func agiInput() *os.File {
	if err := syscall.SetNonblock(int(os.Stdin.Fd()), true); err != nil {
		return os.Stdin
	}
	return os.NewFile(os.Stdin.Fd(), "/dev/stdin")
}

// lifetime holds the two lifetimes of a call process. live ends at the
// hangup, reported by SIGHUP (AGISIGHUP=yes) or by termination; it bounds the
// voice part of the call. all ends only at termination (SIGTERM, SIGINT) and
// bounds the post-call work as well.
type lifetime struct {
	live context.Context
	all  context.Context
}

// hangupReplyGrace is how long a reply may still take after SIGHUP.
var hangupReplyGrace = 5 * time.Second

// watchSignals turns the process signals into the call's lifetimes. SIGPIPE is
// caught so that a write to a closed stdout returns EPIPE to the AGI channel
// instead of killing the process before its cleanup and report: Go kills a
// program on a broken stdout unless the signal is handled.
func watchSignals(ch *agi.Channel, logger *log.Logger) (lifetime, func()) {
	all, terminate := context.WithCancel(context.Background())
	live, hangup := context.WithCancel(all)
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, syscall.SIGPIPE, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			case s := <-signals:
				switch s {
				case syscall.SIGPIPE:
					// The failed write reports it; nothing to do here.
				case syscall.SIGHUP:
					logger.Println("SIGHUP: the caller hung up")
					hangup()
					// A RECORD FILE in progress gets its final reply at
					// once; one that never comes must not hold the report
					// for the length of the recording.
					ch.Hurry(hangupReplyGrace)
				default:
					logger.Printf("%v: terminating the call", s)
					terminate()
					// A command waiting for its reply is released now; the
					// channel then counts as gone and every stage returns.
					ch.Interrupt()
				}
			}
		}
	}()
	return lifetime{live: live, all: all}, func() {
		signal.Stop(signals)
		close(done)
		terminate()
	}
}

// runCall builds the call's providers and runs it: the voice part, then the
// hangup, then the post-call report.
func runCall(life lifetime, cfg *config.Config, logger *log.Logger, ch *agi.Channel) {
	varsErr := ch.ReadVars()
	call := newCallDiagnostics(logger, ch.Vars["agi_uniqueid"])
	if varsErr != nil {
		call.reason = "agi_error"
		logger.Printf("ERROR AGI environment: %v", varsErr)
		call.finish(ch)
		return
	}
	logger.Printf("AGI started, channel=%s callerid=%s tts=%s stt=%s",
		ch.Vars["agi_channel"], ch.Vars["agi_callerid"], cfg.TTSEngine, cfg.STTEngine)

	// The configuration is checked before the call is answered: a call that
	// cannot work rings out instead of being answered into silence, and a
	// typo never routes audio to a provider nobody chose.
	prompts, err := checkedPrompts(cfg)
	if err != nil {
		call.reason = "config_error"
		logger.Printf("ERROR configuration: %v", err)
		call.finish(ch)
		return
	}
	sess, err := session.New(cfg.HistoryDir, logger)
	if err != nil {
		call.reason = "session_error"
		logger.Printf("ERROR starting the session: %v", err)
		call.finish(ch)
		return
	}
	defer sess.Cleanup()
	if !cfg.LogUtterances {
		logger.Println("Private session started")
	}
	if cfg.SummaryMode == "transcript_advice" {
		sess.SpokenRole = cfg.HistoryRole
	}
	logger.Printf("Session %s, history: %s", sess.ID, sess.HistoryFile)
	// Log the engine and model per task, and resolve the model the way the
	// backend will: on the claude engine the per-task ids are ignored in favour
	// of CLAUDE_MODEL, and printing them anyway used to suggest otherwise.
	logger.Printf("LLM dialog: engine=%s model=%s%s | summary: engine=%s model=%s%s",
		cfg.LLMDialogEngine, effectiveModel(cfg.LLMDialogEngine, cfg.LLMModel, cfg.ClaudeModel),
		fallbackSuffix(cfg.LLMDialogFallbackModels),
		cfg.LLMSummaryEngine, effectiveModel(cfg.LLMSummaryEngine, cfg.LLMSummaryModel, cfg.ClaudeModel),
		fallbackSuffix(cfg.LLMSummaryFallbackModels))

	// System prompts come from files shipped with the app (not from
	// server-side Claude skills), with YAML frontmatter stripped; checkedPrompts
	// has read and checked them before the call was answered.
	summarizer := newSummarizer(cfg, prompts.summary, logger)

	transcriber := stt.New(cfg.STTEngine, sttConfig(cfg), logger)
	voice, dialect := tts.Open(cfg.TTSEngine, ttsConfig(cfg, sess, ch.Vars["agi_uniqueid"]), logger)
	// The tutor writes the expression tags itself, so the vocabulary of the
	// voice that will read the reply is appended to its system prompt. Which
	// vocabulary that is depends on the TTS model, and the model is a vault
	// setting: the prompt has to follow it instead of naming one set of tags.
	if dialect.Supported() {
		logger.Printf("TTS style tags: %s dialect", dialect.Name)
		prompts.tutor += "\n\n" + dialect.GuideFor(cfg.Language)
	} else {
		logger.Printf("TTS style tags: none, %s speaks plain text", cfg.TTSEngine)
	}
	dialog := llm.NewConversationForLanguage(llm.New(dialogSpec(cfg), logger), prompts.tutor, cfg.Language)

	c := &conversation{
		ch: ch, sess: sess, cfg: cfg, logger: logger, call: call, life: life,
		transcriber: transcriber, voice: voice, dialog: dialog,
	}
	c.complete(pickTheme(cfg, logger), summarizer)
}

// pickTheme returns the greeting prompt, built around a random theme when the
// profile has a themes file.
func pickTheme(cfg *config.Config, logger *log.Logger) string {
	if cfg.ThemesFile == "" {
		return cfg.GreetingPrompt
	}
	t, err := theme.RandomTheme(cfg.ThemesFile)
	if err != nil {
		logger.Printf("WARN loading theme: %v, using default prompt", err)
		return cfg.GreetingPrompt
	}
	if cfg.LogUtterances {
		logger.Printf("Selected theme: %s", t)
	}
	return strings.ReplaceAll(cfg.ThemePrompt, "{theme}", t)
}

func sttConfig(cfg *config.Config) stt.Config {
	return stt.Config{
		Language:           cfg.STTLanguage,
		GroqAPIKey:         cfg.GroqAPIKey,
		PolzaAPIKey:        cfg.PolzaAPIKey,
		PolzaSTTModel:      cfg.PolzaSTTModel,
		OpenRouterAPIKey:   cfg.OpenRouterAPIKey,
		OpenRouterSTTModel: cfg.OpenRouterSTTModel,
		CustomSTTURLs:      cfg.CustomSTTURLs,
		CustomSTTToken:     cfg.CustomSTTToken,
		CustomSTTLanguage:  cfg.CustomSTTLanguage,
		CustomSTTTimeout:   cfg.CustomSTTTimeout,
		CustomSTTParallel:  cfg.CustomSTTMaxParallel,
		LockDir:            cfg.HistoryDir,
		FallbackEngine:     cfg.STTFallbackEngine,
		FallbackTimeout:    cfg.STTFallbackTimeout,
	}
}

func ttsConfig(cfg *config.Config, sess *session.Session, callID string) tts.Config {
	return tts.Config{
		SessionID:           sess.ID,
		TempDir:             sess.TempDir,
		ElevenAPIKey:        cfg.ElevenAPIKey,
		ElevenVoiceID:       cfg.ElevenVoiceID,
		ElevenModel:         cfg.ElevenModel,
		OpenAIAPIKey:        cfg.OpenAITTSAPIKey,
		OpenAIModel:         cfg.OpenAIModel,
		OpenAIVoice:         cfg.OpenAIVoice,
		PiperModel:          cfg.PiperModel,
		PolzaAPIKey:         cfg.PolzaAPIKey,
		PolzaTTSModel:       cfg.PolzaTTSModel,
		PolzaTTSVoice:       cfg.PolzaTTSVoice,
		OpenRouterAPIKey:    cfg.OpenRouterAPIKey,
		OpenRouterTTSModel:  cfg.OpenRouterTTSModel,
		OpenRouterTTSVoice:  cfg.OpenRouterTTSVoice,
		OpenRouterTTSFormat: cfg.OpenRouterTTSFormat,
		YandexToken:         cfg.YandexToken,
		YandexAuthType:      cfg.YandexAuthType,
		YandexFolderID:      cfg.YandexFolderID,
		YandexTTSModel:      cfg.YandexTTSModel,
		YandexTTSVoice:      cfg.YandexTTSVoice,
		YandexTTSRole:       cfg.YandexTTSRole,
		StyleTags:           cfg.TTSStyleTags,
		LogUtterances:       cfg.LogUtterances,
		CallID:              callID,
		CustomURL:           cfg.CustomTTSURL,
		CustomToken:         cfg.CustomTTSToken,
		CustomVoice:         cfg.CustomTTSVoice,
		CustomLanguage:      cfg.CustomTTSLanguage,
		CustomParallel:      cfg.CustomTTSMaxParallel,
		LockDir:             cfg.HistoryDir,
		FallbackEngine:      cfg.TTSFallbackEngine,
	}
}

// soundName admits the Asterisk sound names FAILURE_SOUND may hold: AGI splits
// its arguments on whitespace and quotes.
var soundName = regexp.MustCompile(`^[A-Za-z0-9_/+-]+$`)

// historyDir admits the directories the recordings can live under: their
// paths go into AGI commands, which cannot quote.
var historyDir = regexp.MustCompile(`^[A-Za-z0-9._/+:-]*$`)

// checkConfig is the one validation of a profile, run by --check-profile and
// again before a call is answered: engine names after inheritance, the task
// each engine may serve, the prompts, and the values that end up in AGI
// commands. Errors name keys and engines, never values that could be secret.
func checkConfig(cfg *config.Config) error {
	_, err := checkedPrompts(cfg)
	return err
}

// checkedPrompts runs every check of checkConfig and returns the profile's
// prompts, so that a call reads its prompt files once.
func checkedPrompts(cfg *config.Config) (prompts, error) {
	var problems []string
	add := func(format string, args ...interface{}) { problems = append(problems, fmt.Sprintf(format, args...)) }
	if !stt.KnownEngine(cfg.STTEngine) {
		add("unknown STT_ENGINE")
	}
	if !stt.KnownEngine(cfg.STTFallbackEngine) {
		add("unknown STT_FALLBACK_ENGINE")
	}
	if !tts.KnownEngine(cfg.TTSEngine) {
		add("unknown TTS_ENGINE")
	}
	if !tts.KnownFallbackEngine(cfg.TTSFallbackEngine) {
		add("unknown TTS_FALLBACK_ENGINE (a file engine or empty)")
	}
	if !tts.KnownStyleTags(cfg.TTSStyleTags) {
		add("unknown TTS_STYLE_TAGS")
	}
	for key, engine := range map[string]string{"LLM_ENGINE": cfg.LLMEngine, "LLM_DIALOG_ENGINE": cfg.LLMDialogEngine, "LLM_SUMMARY_ENGINE": cfg.LLMSummaryEngine} {
		if !llm.KnownEngine(engine) {
			add("unknown %s", key)
		}
	}
	if cfg.SummaryEnabled && cfg.LLMSummaryEngine == llm.EngineOpenAI {
		add("LLM_SUMMARY_ENGINE resolves to openai, which serves the dialog only")
	}
	if cfg.FailureSound != "" && !soundName.MatchString(cfg.FailureSound) {
		add("FAILURE_SOUND must be an Asterisk sound name without spaces, quotes or extension")
	}
	dir := cfg.HistoryDir
	if dir == "" {
		dir = os.TempDir() // where the session directory goes without one
	}
	if !historyDir.MatchString(dir) {
		add("HISTORY_DIR (or TMPDIR without it) must not contain spaces, quotes or commas")
	}
	p, err := loadPrompts(cfg)
	if err != nil {
		add("%v", err)
	}
	if len(problems) > 0 {
		return prompts{}, errors.New(strings.Join(problems, "; "))
	}
	return p, nil
}

func reportEngine(cfg *config.Config) string {
	if !cfg.SummaryEnabled {
		return "off"
	}
	return cfg.LLMSummaryEngine
}

func sttName(engine string) string {
	if engine == "" {
		return "groq"
	}
	return engine
}

func ttsName(engine string) string {
	if engine == "" {
		return "piper"
	}
	return engine
}

// prompts are the system prompts of the profile, frontmatter stripped.
type prompts struct{ tutor, summary string }

// loadPrompts reads the prompt files of the profile: the tutor's always, the
// report's when the report is on. Each must hold a prompt.
func loadPrompts(cfg *config.Config) (prompts, error) {
	var p prompts
	var err error
	if p.tutor, err = readPrompt("SKILL_FILE", cfg.SkillFile); err != nil {
		return p, err
	}
	if cfg.SummaryEnabled {
		if p.summary, err = readPrompt("SUMMARY_SKILL_FILE", cfg.SummarySkillFile); err != nil {
			return p, err
		}
	}
	return p, nil
}

func readPrompt(key, path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("%s is not set", key)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("%s: %w", key, err)
	}
	text := skill.ExtractContent(string(content))
	if strings.TrimSpace(text) == "" {
		return "", fmt.Errorf("%s holds no prompt", key)
	}
	return text, nil
}

func selectedProfile(args []string) (string, error) {
	if len(args) > 1 {
		return "", fmt.Errorf("expected at most one profile ID")
	}
	if len(args) == 0 {
		return "", nil
	}
	return args[0], nil
}

// A disabled profile never constructs a report provider or sends a webhook.
func newSummarizer(cfg *config.Config, prompt string, logger *log.Logger) *summary.Summarizer {
	if !cfg.SummaryEnabled {
		return nil
	}
	if cfg.LLMSummaryEngine == llm.EngineOpenAI {
		logger.Print("ERROR openai is supported for dialog only; set LLM_SUMMARY_ENGINE to the report provider")
		return nil
	}
	provider := llm.New(summarySpec(cfg), logger)
	return summary.NewWithReportPolicy(provider, prompt, cfg.NotifyWebhookURL, cfg.NotifyWebhookToken,
		summary.Policy{Mode: cfg.SummaryMode, Prefix: cfg.SummaryPrefix, LogContent: cfg.LogUtterances}, logger)
}

func baseLLMSpec(cfg *config.Config) llm.Spec {
	return llm.Spec{
		ClaudeModel:             cfg.ClaudeModel,
		PolzaAPIKey:             cfg.PolzaAPIKey,
		OpenRouterAPIKey:        cfg.OpenRouterAPIKey,
		ClaudeBin:               cfg.ClaudeBin,
		CodexBin:                cfg.CodexBin,
		CodexRunner:             cfg.CodexRunner,
		WorkDir:                 cfg.HistoryDir,
		ClaudeMaxOutputTokens:   cfg.ClaudeMaxOutputTokens,
		ClaudeMaxThinkingTokens: cfg.ClaudeMaxThinkingTokens,
		ClaudeEffort:            cfg.ClaudeEffort,
	}
}

func dialogSpec(cfg *config.Config) llm.Spec {
	s := baseLLMSpec(cfg)
	s.Engine = cfg.LLMDialogEngine
	s.OpenAIAPIKey = cfg.OpenAIAPIKey
	s.Model = cfg.LLMModel
	s.Temperature = cfg.LLMDialogTemperature
	s.Reasoning = cfg.LLMDialogReasoning
	s.MaxTokens = cfg.LLMDialogMaxTokens
	s.FallbackModels = cfg.LLMDialogFallbackModels
	s.Retry = withAttempts(dialogRetry, cfg.LLMDialogRetries)
	return s
}

func summarySpec(cfg *config.Config) llm.Spec {
	s := baseLLMSpec(cfg)
	s.Engine = cfg.LLMSummaryEngine
	s.Model = cfg.LLMSummaryModel
	s.Temperature = cfg.LLMSummaryTemperature
	s.Reasoning = cfg.LLMSummaryReasoning
	s.MaxTokens = cfg.LLMSummaryMaxTokens
	s.FallbackModels = cfg.LLMSummaryFallbackModels
	s.Retry = withAttempts(summaryRetry, cfg.LLMSummaryRetries)
	if s.Engine == llm.EngineCodex || s.Engine == llm.EngineClaude {
		// A full translated dialog and analysis can exceed the HTTP deadline.
		// The caller has already hung up, so allow the CLI time to finish.
		s.Retry.Timeout = 10 * time.Minute
	}
	return s
}

// withAttempts fills in the attempt count of a retry profile from the config.
func withAttempts(p llm.RetryPolicy, attempts int) llm.RetryPolicy {
	p.Attempts = attempts
	return p
}

// fallbackSuffix renders a fallback chain for the startup log line, so the log
// shows which models a turn could land on and not just the one it asked for.
func fallbackSuffix(models []string) string {
	if len(models) == 0 {
		return ""
	}
	return " (fallback: " + strings.Join(models, ", ") + ")"
}

// effectiveModel names the model a task will actually run on: the claude
// backend takes its model from CLAUDE_MODEL and ignores the per-task ids.
func effectiveModel(engine, model, claudeModel string) string {
	if engine == llm.EngineClaude {
		return claudeModel
	}
	return model
}
