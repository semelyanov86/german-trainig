package main

import (
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"german-trainer/internal/config"
	"german-trainer/internal/llm"
)

func TestProfileSelectionAndSpeechGuard(t *testing.T) {
	if id, err := selectedProfile(nil); err != nil || id != "" {
		t.Fatalf("legacy AGI: %q %v", id, err)
	}
	if id, err := selectedProfile([]string{"support"}); err != nil || id != "support" {
		t.Fatalf("named AGI: %q %v", id, err)
	}
	if _, err := selectedProfile([]string{"a", "b"}); err == nil {
		t.Fatal("multiple arguments accepted")
	}
	for _, tc := range []struct {
		text, lang string
		want       bool
	}{
		{"Guten Tag!", "de", true},
		{"Привет, как дела?", "de", false},
		{"Привет, как дела?", "ru", true},
		{"OpenAI", "ru", false},
		{"Привет, OpenAI", "ru", true},
		{"다섯", "de", false},
		{"धन्यवाद", "ru", false},
		{"... 123 #", "ru", false},
	} {
		if got := hasSpeechScript(tc.text, tc.lang); got != tc.want {
			t.Errorf("hasSpeechScript(%q,%q)=%v, want %v", tc.text, tc.lang, got, tc.want)
		}
	}
}

func TestDisabledReportBuildsNoSummarizer(t *testing.T) {
	cfg := &config.Config{Scenario: config.Scenario{SummaryEnabled: false}}
	if got := newSummarizer(cfg, "unused", log.New(io.Discard, "", 0)); got != nil {
		t.Fatal("disabled profile constructed report provider")
	}
}

func TestOpenAIKeyIsOnlyUsedForDialog(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	env := "LLM_ENGINE=codex\nLLM_DIALOG_ENGINE=openai\nLLM_DIALOG_REASONING=high\nOPENAI_API_KEY=dialog-key\nOPENAI_TTS_API_KEY=voice-key\n"
	if err := os.WriteFile(path, []byte(env), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	dialog, report := dialogSpec(cfg), summarySpec(cfg)
	if dialog.Engine != llm.EngineOpenAI || dialog.Model != "gpt-6-luna" || dialog.Reasoning != "high" || dialog.OpenAIAPIKey != "dialog-key" || cfg.OpenAITTSAPIKey != "voice-key" {
		t.Fatal("dialog did not receive its own model settings and key")
	}
	if report.Engine != llm.EngineCodex || report.OpenAIAPIKey != "" {
		t.Fatal("OpenAI dialog settings reached the report")
	}
	logger := log.New(io.Discard, "", 0)
	if newSummarizer(cfg, "report", logger) == nil {
		t.Fatal("enabling OpenAI for dialog disabled the Codex report")
	}
	cfg.LLMSummaryEngine = llm.EngineOpenAI
	if newSummarizer(cfg, "report", logger) != nil {
		t.Fatal("report constructed with the dialog-only provider")
	}
}

func TestLLMSpecsKeepSharedSettingsAndTaskOverrides(t *testing.T) {
	cfg := &config.Config{
		LLMDialogEngine: "openrouter", LLMSummaryEngine: "polza",
		LLMModel: "dialog-model", LLMSummaryModel: "summary-model", ClaudeModel: "cli-model",
		LLMDialogTemperature: "0.2", LLMSummaryTemperature: "0.8",
		LLMDialogReasoning: "low", LLMSummaryReasoning: "high",
		LLMDialogMaxTokens: 300, LLMSummaryMaxTokens: 8000,
		LLMDialogFallbackModels: []string{"dialog-backup"}, LLMSummaryFallbackModels: []string{"report-backup"},
		LLMDialogRetries: 2, LLMSummaryRetries: 3,
		PolzaAPIKey: "polza-key", OpenRouterAPIKey: "router-key", ClaudeBin: "/usr/bin/claude", CodexBin: "/usr/bin/codex", CodexRunner: "/test/codex-runner",
		HistoryDir: "/tmp/history", ClaudeMaxOutputTokens: 64000, ClaudeMaxThinkingTokens: 8192, ClaudeEffort: "medium",
	}
	dialog, report := dialogSpec(cfg), summarySpec(cfg)
	if dialog.CodexBin != "/usr/bin/codex" || report.CodexBin != dialog.CodexBin || dialog.CodexRunner != "/test/codex-runner" || report.CodexRunner != dialog.CodexRunner {
		t.Fatalf("Codex entrypoint lost between task specs: dialog=%q report=%q", dialog.CodexBin, report.CodexBin)
	}
	if dialog.Engine != "openrouter" || dialog.Model != "dialog-model" || dialog.Temperature != "0.2" || dialog.Reasoning != "low" || dialog.MaxTokens != 300 || len(dialog.FallbackModels) != 1 || dialog.FallbackModels[0] != "dialog-backup" || dialog.Retry.Attempts != 2 || dialog.Retry.Timeout != dialogRetry.Timeout {
		t.Fatalf("dialog settings changed: %+v", dialog)
	}
	if report.Engine != "polza" || report.Model != "summary-model" || report.Temperature != "0.8" || report.Reasoning != "high" || report.MaxTokens != 8000 || len(report.FallbackModels) != 1 || report.FallbackModels[0] != "report-backup" || report.Retry.Attempts != 3 || report.Retry.Timeout != summaryRetry.Timeout {
		t.Fatalf("summary settings changed: %+v", report)
	}
	if dialog.ClaudeModel != "cli-model" || dialog.PolzaAPIKey != "polza-key" || dialog.OpenRouterAPIKey != "router-key" || dialog.ClaudeBin != "/usr/bin/claude" || dialog.WorkDir != "/tmp/history" || dialog.ClaudeMaxOutputTokens != 64000 || dialog.ClaudeMaxThinkingTokens != 8192 || dialog.ClaudeEffort != "medium" {
		t.Fatalf("shared provider settings changed: %+v", dialog)
	}
	if report.ClaudeModel != dialog.ClaudeModel || report.PolzaAPIKey != dialog.PolzaAPIKey || report.OpenRouterAPIKey != dialog.OpenRouterAPIKey || report.ClaudeBin != dialog.ClaudeBin || report.WorkDir != dialog.WorkDir || report.ClaudeMaxOutputTokens != dialog.ClaudeMaxOutputTokens || report.ClaudeMaxThinkingTokens != dialog.ClaudeMaxThinkingTokens || report.ClaudeEffort != dialog.ClaudeEffort {
		t.Fatalf("task specs diverged on shared settings: dialog=%+v report=%+v", dialog, report)
	}

	cfg.LLMDialogEngine, cfg.LLMSummaryEngine = llm.EngineCodex, llm.EngineCodex
	dialog, report = dialogSpec(cfg), summarySpec(cfg)
	if dialog.Retry.Timeout != 20*time.Second || report.Retry.Timeout != 10*time.Minute {
		t.Fatalf("Codex task deadlines: dialog=%v report=%v", dialog.Retry.Timeout, report.Retry.Timeout)
	}
}

// The log holds the caller's speech: a file others can read and this user
// cannot narrow (someone else owns it) is refused, not written to.
func TestLogThatCannotBeMadePrivateIsRefused(t *testing.T) {
	cannot := func(*os.File) error { return os.ErrPermission }
	for _, tc := range []struct {
		name   string
		mode   os.FileMode
		narrow func(*os.File) error
		ok     bool
		want   os.FileMode
	}{
		{"readable by the group, owned by someone else", 0664, cannot, false, 0664},
		{"already private, owned by someone else", 0200, cannot, true, 0200},
		{"readable by everyone, own file", 0644, nil, true, 0600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "call.log")
			if err := os.WriteFile(path, nil, tc.mode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, tc.mode); err != nil {
				t.Fatal(err)
			}
			var f *os.File
			var err error
			if tc.narrow == nil {
				f, err = openLog(path)
			} else {
				f, err = openLogWith(path, tc.narrow)
			}
			if (err == nil) != tc.ok {
				t.Fatalf("err=%v", err)
			}
			if f != nil {
				_ = f.Close()
			}
			if info, _ := os.Stat(path); tc.narrow == nil && info.Mode().Perm() != tc.want {
				t.Fatalf("mode %v", info.Mode().Perm())
			}
		})
	}
}

// A value the parser refuses stops the call before the AGI is read, and before
// the configured log is known: the reason goes to the default log, naming the
// key and not the value. --check-profile only prints it.
func TestUnloadableConfigurationIsLogged(t *testing.T) {
	dir := t.TempDir()
	env := filepath.Join(dir, ".env")
	if err := os.WriteFile(env, []byte("MAX_RECORD_SECONDS=1k\nOPENROUTER_API_KEY=sk-secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	saved := startupLog
	t.Cleanup(func() { startupLog = saved })
	startupLog = filepath.Join(dir, "call.log")
	if code := run([]string{"--check-profile", "german"}, env); code != 1 {
		t.Fatalf("check exit %d", code)
	}
	if _, err := os.Stat(startupLog); !os.IsNotExist(err) {
		t.Fatalf("--check-profile wrote the call log: %v", err)
	}
	if code := run(nil, env); code != 1 {
		t.Fatalf("call exit %d", code)
	}
	got, err := os.ReadFile(startupLog)
	if err != nil || !strings.Contains(string(got), "MAX_RECORD_SECONDS") || strings.Contains(string(got), "1k") || strings.Contains(string(got), "sk-secret") {
		t.Fatalf("log %q %v", got, err)
	}
}
