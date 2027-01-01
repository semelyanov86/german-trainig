package config

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestCodexTaskConfiguration(t *testing.T) {
	for _, tc := range []struct{ env, dialog, summary, dialogModel, summaryModel, bin string }{
		{"LLM_ENGINE=codex\n", "codex", "codex", "gpt-6-luna", "gpt-6-luna", "/usr/local/bin/codex"},
		{"LLM_ENGINE=openrouter\nLLM_SUMMARY_ENGINE=codex\nCODEX_BIN=/custom/codex\n", "openrouter", "codex", defaultOpenRouterModel, "gpt-6-luna", "/custom/codex"},
		{"LLM_ENGINE=codex\nLLM_DIALOG_ENGINE=claude\nLLM_SUMMARY_MODEL=custom-model\n", "claude", "codex", "openai/gpt-5.4-mini", "custom-model", "/usr/local/bin/codex"},
	} {
		path := filepath.Join(t.TempDir(), ".env")
		write(t, path, tc.env)
		cfg, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.LLMDialogEngine != tc.dialog || cfg.LLMSummaryEngine != tc.summary || cfg.LLMModel != tc.dialogModel || cfg.LLMSummaryModel != tc.summaryModel || cfg.CodexBin != tc.bin {
			t.Fatalf("unexpected engines/models for %q: %+v", tc.env, cfg)
		}
		if tc.dialog == "codex" && len(cfg.LLMDialogFallbackModels) != 0 || tc.summary == "codex" && len(cfg.LLMSummaryFallbackModels) != 0 {
			t.Fatal("OpenRouter fallback models leaked into Codex")
		}
	}
}

func TestLegacyCallAndNamedProfile(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, ".env")
	write(t, base, "PROFILE_IDS=support\nSKILL_FILE=/legacy/skill.md\nSUMMARY_SKILL_FILE=/legacy/summary.md\nTHEMES_FILE=/legacy/themes.txt\nCUSTOM_STT_LANGUAGE=auto\nLLM_MODEL=legacy-model\nOPENROUTER_TTS_VOICE=legacy-voice\nNOTIFY_WEBHOOK_URL=https://legacy.invalid/hook\n")
	legacy, err := LoadProfile(base, "")
	if err != nil {
		t.Fatal(err)
	}
	if explicit, err := LoadProfile(base, "german"); err != nil || explicit.SkillFile != legacy.SkillFile || explicit.SummaryEnabled != legacy.SummaryEnabled {
		t.Fatalf("explicit German differs from no-argument call: %+v %v", explicit, err)
	}
	if legacy.ProfileID != "german" || legacy.SkillFile != "/legacy/skill.md" || legacy.ThemesFile != "/legacy/themes.txt" || legacy.CustomSTTLanguage != "auto" || legacy.STTLanguage != "de" || legacy.LLMModel != "legacy-model" || legacy.OpenRouterTTSVoice != "legacy-voice" || !legacy.SummaryEnabled || !legacy.LogUtterances {
		t.Fatalf("legacy settings changed: %+v", legacy)
	}
	if legacy.GreetingPrompt != "Starte ein neues Gespräch. Begrüße den Anrufer und schlage ein Thema vor." || legacy.SilenceLine != "Ich höre nichts. Sag bitte etwas!" {
		t.Fatalf("legacy German lines changed: %+v", legacy)
	}
	if _, err := LoadProfile(base, "../../etc/passwd"); err == nil {
		t.Fatal("path traversal accepted")
	}
	if _, err := LoadProfile(base, "unknown"); err == nil {
		t.Fatal("unlisted profile accepted")
	}
	if _, err := LoadProfile(base, "support"); err == nil {
		t.Fatal("listed profile without a file accepted")
	}

	profile := filepath.Join(dir, "profiles", "support.env")
	write(t, profile, "LANGUAGE=ru\nSKILL_FILE=/private/support.md\nGREETING_PROMPT=Начни разговор.\nSILENCE_PROMPT=Попроси собеседника говорить.\nSILENCE_LINE=Я вас не слышу.\nGLITCH_LINE=Повторите, пожалуйста.\nOUTAGE_LINE=Позвоните позже.\nHISTORY_ROLE=Собеседник\nLLM_MODEL=private-model\nOPENROUTER_TTS_VOICE=private-voice\n")
	private, err := LoadProfile(base, "support")
	if err != nil {
		t.Fatal(err)
	}
	if private.Language != "ru" || private.STTLanguage != "ru" || private.CustomSTTLanguage != "ru" || private.LLMModel != "private-model" || private.OpenRouterTTSVoice != "private-voice" {
		t.Fatalf("profile overrides ignored: %+v", private)
	}
	if private.SkillFile != "/private/support.md" || private.ThemesFile != "" || private.SummarySkillFile != "" || private.NotifyWebhookURL != "" || private.SummaryEnabled || private.LogUtterances {
		t.Fatalf("private profile inherited German scenario or report: %+v", private)
	}
	write(t, profile, "LANGUAGE=ru\nSKILL_FILE=/private/support.md\nSUMMARY_ENABLED=true\n")
	if _, err := LoadProfile(base, "support"); err == nil || !strings.Contains(err.Error(), "required scenario") {
		t.Fatalf("incomplete profile accepted: %v", err)
	}
}

func write(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestPsychologistConfigurationIsIndependent(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, ".env")
	write(t, base, "PROFILE_IDS=psychologist\nLLM_ENGINE=codex\nLLM_MODEL=trainer-model\nLLM_SUMMARY_MODEL=trainer-summary\nMAX_RECORD_SECONDS=120\nTTS_ENGINE=openrouter\nOPENROUTER_TTS_MODEL=x-ai/grok-voice-tts-1.0\n")
	example, err := os.ReadFile("../../profiles/psychologist.env.example")
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "profiles", "psychologist.env"), string(example)+"\nLLM_MODEL=psychologist-model\nLLM_SUMMARY_MODEL=psychologist-summary\nTTS_ENGINE=yandex\nYANDEX_TOKEN=private-key\nYANDEX_AUTH_TYPE=api-key\nYANDEX_FOLDER_ID=private-folder\nYANDEX_TTS_MODEL=livetts\nYANDEX_TTS_VOICE=sofia\nYANDEX_TTS_ROLE=casual\n")
	psychologist, err := LoadProfile(base, "psychologist")
	if err != nil {
		t.Fatal(err)
	}
	if psychologist.MaxRecordSeconds != 420 || psychologist.SummaryMode != "transcript_advice" || psychologist.Language != "ru" || psychologist.STTLanguage != "ru" || psychologist.CustomSTTLanguage != "ru" {
		t.Fatalf("incorrect psychologist behavior: %+v", psychologist.Scenario)
	}
	if psychologist.LogUtterances || !psychologist.SummaryEnabled || psychologist.GreetingNotice == "" || psychologist.TTSStyleTags != "auto" || psychologist.LLMModel != "psychologist-model" || psychologist.LLMSummaryModel != "psychologist-summary" {
		t.Fatal("independent model, notice, style or reporting policy ignored")
	}
	if psychologist.TTSEngine != "yandex" || psychologist.YandexToken != "private-key" || psychologist.YandexAuthType != "api-key" || psychologist.YandexFolderID != "private-folder" || psychologist.YandexTTSModel != "livetts" || psychologist.YandexTTSVoice != "sofia" || psychologist.YandexTTSRole != "casual" {
		t.Fatal("independent Yandex settings ignored")
	}
	trainer, err := Load(base)
	if err != nil {
		t.Fatal(err)
	}
	if trainer.LLMModel != "trainer-model" || trainer.LLMSummaryModel != "trainer-summary" || trainer.MaxRecordSeconds != 120 || trainer.SummaryMode != "analysis" {
		t.Fatal("psychologist configuration affected the German trainer")
	}
	if trainer.TTSEngine != "openrouter" || trainer.OpenRouterTTSModel != "x-ai/grok-voice-tts-1.0" || trainer.YandexToken != "" {
		t.Fatal("psychologist TTS configuration affected the German trainer")
	}
	write(t, base, "")
	legacy, err := Load(base)
	if err != nil || legacy.MaxRecordSeconds != 150 {
		t.Fatalf("legacy recording limit changed: %v", err)
	}
}

// The German psychologist (extension 333) is the Russian one (777) in another
// language: production derives its settings from those of 777, so the examples
// may differ in the language, the prompt and the spoken lines only.
func TestGermanPsychologistDiffersOnlyInLanguage(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, ".env")
	write(t, base, "PROFILE_IDS=psychologist,psychologist_de\n")
	load := func(id string) *Config {
		example, err := os.ReadFile("../../profiles/" + id + ".env.example")
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dir, "profiles", id+".env"), string(example))
		cfg, err := LoadProfile(base, id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat("../../" + filepath.Base(cfg.SkillFile)); err != nil {
			t.Errorf("profile %s: %v", id, err)
		}
		return cfg
	}
	russian, german := load("psychologist"), load("psychologist_de")
	if german.Language != "de" || german.STTLanguage != "de" || german.CustomSTTLanguage != "de" || german.CustomTTSLanguage != "de-DE" {
		t.Fatalf("German psychologist languages: %+v", german.Scenario)
	}
	for name, lines := range map[string][2]string{
		"SKILL_FILE":      {russian.SkillFile, german.SkillFile},
		"GREETING_NOTICE": {russian.GreetingNotice, german.GreetingNotice},
		"GREETING_PROMPT": {russian.GreetingPrompt, german.GreetingPrompt},
		"SILENCE_PROMPT":  {russian.SilencePrompt, german.SilencePrompt},
		"SILENCE_LINE":    {russian.SilenceLine, german.SilenceLine},
		"GLITCH_LINE":     {russian.GlitchLine, german.GlitchLine},
		"OUTAGE_LINE":     {russian.OutageLine, german.OutageLine},
		"HISTORY_ROLE":    {russian.HistoryRole, german.HistoryRole},
	} {
		if lines[1] == "" || lines[0] == lines[1] {
			t.Errorf("%s is not translated: %q", name, lines[1])
		}
	}
	german.ProfileID, german.Language, german.STTLanguage, german.CustomSTTLanguage = russian.ProfileID, "ru", "ru", "ru"
	german.SkillFile, german.HistoryRole = russian.SkillFile, russian.HistoryRole
	german.GreetingNotice, german.GreetingPrompt = russian.GreetingNotice, russian.GreetingPrompt
	german.SilencePrompt, german.SilenceLine = russian.SilencePrompt, russian.SilenceLine
	german.GlitchLine, german.OutageLine = russian.GlitchLine, russian.OutageLine
	if !reflect.DeepEqual(russian, german) {
		t.Errorf("the profiles differ in more than the language:\n777: %+v\n333: %+v", russian, german)
	}
}

func TestRejectInvalidConversationPolicy(t *testing.T) {
	for _, env := range []string{"MAX_RECORD_SECONDS=0", "MAX_RECORD_SECONDS=-1", "MAX_RECORD_SECONDS=901", "MAX_RECORD_SECONDS=9999999999999999999999999", "MAX_RECORD_SECONDS=seven", "SUMMARY_MODE=unknown"} {
		path := filepath.Join(t.TempDir(), ".env")
		write(t, path, env)
		if _, err := Load(path); err == nil {
			t.Errorf("accepted invalid configuration: %s", env)
		}
	}
}

func TestCustomTTSSettingsAreSharedWithProfiles(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, ".env")
	write(t, base, "PROFILE_IDS=psychologist\nTTS_ENGINE=custom\nTTS_FALLBACK_ENGINE=openrouter\nCUSTOM_TTS_URL=https://tts.invalid\nCUSTOM_TTS_TOKEN=secret\n")
	if err := os.Mkdir(filepath.Join(dir, "profiles"), 0700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "profiles", "psychologist.env"), "LANGUAGE=ru\nSKILL_FILE=/p.md\nGREETING_PROMPT=a\nSILENCE_PROMPT=b\nSILENCE_LINE=c\nGLITCH_LINE=d\nOUTAGE_LINE=e\nHISTORY_ROLE=f\nTTS_FALLBACK_ENGINE=elevenlabs\n")
	german, err := LoadProfile(base, "")
	if err != nil {
		t.Fatal(err)
	}
	if german.TTSEngine != "custom" || german.TTSFallbackEngine != "openrouter" || german.CustomTTSVoice != "female" || german.CustomTTSLanguage != "de-DE" {
		t.Fatalf("custom TTS defaults: %+v", german)
	}
	named, err := LoadProfile(base, "psychologist")
	if err != nil {
		t.Fatal(err)
	}
	if named.CustomTTSURL != "https://tts.invalid" || named.CustomTTSToken != "secret" || named.TTSFallbackEngine != "elevenlabs" {
		t.Fatalf("profile lost the shared TTS server or its own fallback: %+v", named)
	}
}

func TestCustomSTTSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	write(t, path, "CUSTOM_STT_URLS=https://stt1.invalid, https://stt2.invalid,\nCUSTOM_STT_TOKEN=stt-secret\nCUSTOM_TTS_TOKEN=tts-secret\n")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(cfg.CustomSTTURLs, "|") != "https://stt1.invalid|https://stt2.invalid" || cfg.CustomSTTToken != "stt-secret" || cfg.CustomTTSToken != "tts-secret" {
		t.Fatalf("%+v", cfg)
	}
	if cfg.CustomSTTMaxParallel != 4 || cfg.CustomTTSMaxParallel != 2 || cfg.CustomSTTTimeout != 30*time.Second || cfg.CustomSTTLanguage != "de" {
		t.Fatalf("defaults: %+v", cfg)
	}
	write(t, path, "CUSTOM_STT_MAX_PARALLEL=3\nCUSTOM_TTS_MAX_PARALLEL=1\n")
	if cfg, err = Load(path); err != nil || cfg.CustomSTTMaxParallel != 3 || cfg.CustomTTSMaxParallel != 1 {
		t.Fatalf("%+v %v", cfg, err)
	}
	// Settings of the replaced server are ignored, not an error: production
	// keeps both sets while the binary is switched over.
	write(t, path, "CUSTOM_STT_URL=https://old.invalid/transcribe\nCUSTOM_STT_API_KEY=old\nCUSTOM_STT_MODEL=\n")
	if cfg, err = Load(path); err != nil || len(cfg.CustomSTTURLs) != 0 || cfg.CustomSTTToken != "" {
		t.Fatalf("%+v %v", cfg, err)
	}
}

func TestNumericAndBooleanSettingsAreParsedStrictly(t *testing.T) {
	for _, tc := range []struct {
		env, key string
	}{
		{"LLM_DIALOG_RETRIES=9223372036854775808\n", "LLM_DIALOG_RETRIES"},
		{"LLM_DIALOG_RETRIES=9223372036854775807\n", "LLM_DIALOG_RETRIES"},
		{"LLM_SUMMARY_RETRIES=-1\n", "LLM_SUMMARY_RETRIES"},
		{"LLM_DIALOG_MAX_TOKENS=1k\n", "LLM_DIALOG_MAX_TOKENS"},
		{"LLM_SUMMARY_MAX_TOKENS=-5\n", "LLM_SUMMARY_MAX_TOKENS"},
		{"CLAUDE_MAX_OUTPUT_TOKENS=lots\n", "CLAUDE_MAX_OUTPUT_TOKENS"},
		{"CLAUDE_MAX_THINKING_TOKENS=99999999999\n", "CLAUDE_MAX_THINKING_TOKENS"},
		{"CUSTOM_STT_TIMEOUT=30s\n", "CUSTOM_STT_TIMEOUT"},
		{"CUSTOM_STT_MAX_PARALLEL=0\n", "CUSTOM_STT_MAX_PARALLEL"},
		{"CUSTOM_TTS_MAX_PARALLEL=two\n", "CUSTOM_TTS_MAX_PARALLEL"},
		{"STT_FALLBACK_TIMEOUT=9223372036854775807\n", "STT_FALLBACK_TIMEOUT"},
		{"MAX_RECORD_SECONDS=1\n", "MAX_RECORD_SECONDS"},
		{"MAX_RECORD_SECONDS=901\n", "MAX_RECORD_SECONDS"},
		{"SUMMARY_ENABLED=yes\n", "SUMMARY_ENABLED"},
		{"LOG_UTTERANCES=1\n", "LOG_UTTERANCES"},
		// Read as false before; true now would turn logging or the report
		// on behind the operator's back.
		{"LOG_UTTERANCES=TRUE\n", "LOG_UTTERANCES"},
		{"SUMMARY_ENABLED=True\n", "SUMMARY_ENABLED"},
		{"SUMMARY_ENABLED=False\n", "SUMMARY_ENABLED"},
	} {
		path := filepath.Join(t.TempDir(), ".env")
		write(t, path, "OPENROUTER_API_KEY=sk-secret\n"+tc.env)
		_, err := Load(path)
		if err == nil || !strings.Contains(err.Error(), tc.key) {
			t.Errorf("%q: %v", tc.env, err)
			continue
		}
		if strings.Contains(err.Error(), "sk-secret") || strings.Contains(err.Error(), strings.TrimSpace(strings.SplitN(tc.env, "=", 2)[1])) {
			t.Errorf("value in the error: %v", err)
		}
	}
}

func TestExistingValuesKeepTheirMeaning(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	write(t, path, "LLM_DIALOG_RETRIES=0\nLLM_SUMMARY_RETRIES=5\nLLM_DIALOG_MAX_TOKENS=1000\nLLM_SUMMARY_MAX_TOKENS=0\n"+
		"CUSTOM_STT_TIMEOUT=0\nSTT_FALLBACK_TIMEOUT=20\nMAX_RECORD_SECONDS=420\nSUMMARY_ENABLED=true\nLOG_UTTERANCES=false\n")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LLMDialogRetries != 2 || cfg.LLMSummaryRetries != 5 || cfg.LLMDialogMaxTokens != 1000 || cfg.LLMSummaryMaxTokens != 0 ||
		cfg.CustomSTTTimeout != 30*time.Second || cfg.STTFallbackTimeout != 20*time.Second || cfg.MaxRecordSeconds != 420 ||
		!cfg.SummaryEnabled || cfg.LogUtterances || cfg.LogFile != "/tmp/german_trainer.log" {
		t.Fatalf("%+v", cfg)
	}
}

func TestShippedExamplesStillLoad(t *testing.T) {
	// .env.example and the documented profile must keep loading as they are.
	example, err := os.ReadFile(filepath.Join("..", "..", ".env.example"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), ".env")
	write(t, path, string(example))
	if _, err := Load(path); err != nil {
		t.Fatalf(".env.example: %v", err)
	}
	// The optional assignments shown commented out must load once
	// uncommented, too: an explanation on the value's line would become part
	// of the value.
	optional := regexp.MustCompile(`(?m)^# ?([A-Z][A-Z0-9_]*=.*)$`)
	write(t, path, optional.ReplaceAllString(string(example), "$1"))
	if _, err := Load(path); err != nil {
		t.Fatalf(".env.example with its optional settings: %v", err)
	}
}
