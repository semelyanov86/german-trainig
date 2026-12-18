package llm

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestOpenAIChatDialects(t *testing.T) {
	for _, tc := range []struct {
		engine, endpoint, key string
		fields                map[string]interface{}
	}{
		{EngineOpenAI, "https://api.openai.com/v1/chat/completions", "dialog-key", map[string]interface{}{
			"reasoning_effort": "high", "max_completion_tokens": float64(800),
		}},
		{EngineOpenRouter, openRouterChatEndpoint, "router-key", map[string]interface{}{
			"reasoning": map[string]interface{}{"effort": "high"}, "max_tokens": float64(800),
			"models": []interface{}{"primary", "backup"}, "usage": map[string]interface{}{"include": true},
		}},
		{EnginePolza, polzaChatEndpoint, "polza-key", map[string]interface{}{
			"reasoning": map[string]interface{}{"effort": "high"}, "max_tokens": float64(800),
		}},
	} {
		t.Run(tc.engine, func(t *testing.T) {
			p := New(Spec{
				Engine: tc.engine, Model: "primary", Reasoning: "high", MaxTokens: 800, FallbackModels: []string{"backup"},
				OpenAIAPIKey: "dialog-key", PolzaAPIKey: "polza-key", OpenRouterAPIKey: "router-key",
				Retry: RetryPolicy{Attempts: 1},
			}, log.New(io.Discard, "", 0)).(*openAIChatProvider)
			if p.backend.endpoint != tc.endpoint {
				t.Fatalf("unexpected endpoint %q", p.backend.endpoint)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer "+tc.key {
					t.Error("incorrect request method or credential")
				}
				var fields map[string]interface{}
				if err := json.NewDecoder(r.Body).Decode(&fields); err != nil {
					t.Error(err)
				}
				want := tc.fields
				want["model"] = "primary"
				want["messages"] = []interface{}{
					map[string]interface{}{"role": "system", "content": "Tutor"},
					map[string]interface{}{"role": "user", "content": "Hallo"},
				}
				if !reflect.DeepEqual(fields, want) {
					t.Errorf("request = %v, want %v", fields, want)
				}
				_, _ = io.WriteString(w, `{"choices":[{"message":{"content":" Guten Tag! "}}]}`)
			}))
			defer server.Close()
			p.backend.endpoint = server.URL
			got, err := p.Complete(context.Background(), "Tutor", []Message{{Role: RoleUser, Content: "Hallo"}})
			if err != nil || got != "Guten Tag!" {
				t.Fatalf("got %q, %v", got, err)
			}
		})
	}
}

func TestOpenAIAuthFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "Incorrect API key provided: sensitive-value", http.StatusUnauthorized)
	}))
	defer server.Close()
	p := newOpenAI(Spec{}, log.New(io.Discard, "", 0))
	p.backend.endpoint = server.URL
	if _, err := p.Complete(context.Background(), "", nil); err == nil || !strings.Contains(err.Error(), "OPENAI_API_KEY") {
		t.Fatalf("missing key: %v", err)
	}
	p.backend.apiKey = "rejected-key"
	if _, err := p.Complete(context.Background(), "", nil); err == nil || !strings.Contains(err.Error(), "401") || strings.Contains(err.Error(), "sensitive-value") {
		t.Fatalf("unexpected authentication error: %v", err)
	}
}
