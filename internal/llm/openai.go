package llm

import "log"

func newOpenAI(s Spec, logger *log.Logger) *openAIChatProvider {
	return newOpenAIChat(chatBackend{
		name:         "OpenAI",
		endpoint:     "https://api.openai.com/v1/chat/completions",
		apiKey:       s.OpenAIAPIKey,
		nativeOpenAI: true,
	}, s, logger)
}
