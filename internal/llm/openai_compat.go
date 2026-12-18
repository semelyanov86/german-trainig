package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"german-trainer/internal/httpx"
)

// maxResponseBytes bounds a chat completion body. A long post-call analysis is
// tens of kilobytes; anything near this limit is not a reply we can use.
const maxResponseBytes = 8 << 20

// maxErrorDetail bounds the provider message kept in an error.
const maxErrorDetail = 512

// chatBackend describes a Chat Completions provider and its wire format.
type chatBackend struct {
	name         string // label used in log lines
	endpoint     string // full chat completions URL
	apiKey       string
	nativeOpenAI bool // OpenAI's own reasoning and token-limit fields
	includeUsage bool // ask the API to report cost (OpenRouter needs the opt-in)
	// supportsModelFallback marks a backend that understands the "models" array
	// (OpenRouter): the request carries a list of model ids and the router moves
	// down it when one errors out. polza has no such field, so the list is
	// simply not sent there.
	supportsModelFallback bool
}

// openAIChatProvider talks to any OpenAI-compatible /chat/completions endpoint.
type openAIChatProvider struct {
	backend        chatBackend
	model          string
	fallbackModels []string
	temperature    string
	reasoning      string
	maxTokens      int
	retry          RetryPolicy
	http           *http.Client
	logger         *log.Logger
}

func newOpenAIChat(b chatBackend, s Spec, logger *log.Logger) *openAIChatProvider {
	return &openAIChatProvider{
		backend:        b,
		model:          s.Model,
		fallbackModels: s.FallbackModels,
		temperature:    s.Temperature,
		reasoning:      s.Reasoning,
		maxTokens:      s.MaxTokens,
		retry:          s.Retry.withDefaults(),
		http:           httpx.NewClient(),
		logger:         logger,
	}
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// errPermanent marks a failure that cannot be fixed by trying again (a
// malformed request of our own making, a reply cut off at the token limit), so
// the retry loop gives up at once.
var errPermanent = errors.New("permanent error")

// ErrTruncated reports a reply the provider cut off at its token limit.
var ErrTruncated = errors.New("reply truncated at the token limit")

// permanent marks err as not worth retrying while keeping it unwrappable.
type permanent struct{ err error }

func (p permanent) Error() string        { return p.err.Error() }
func (p permanent) Unwrap() error        { return p.err }
func (p permanent) Is(target error) bool { return target == errPermanent }

// apiError is a non-2xx reply. It keeps the status code so the retry loop can
// tell a temporary failure (429/5xx — worth another attempt) from a permanent
// one (400/401/402 — retrying it only makes the caller wait longer).
type apiError struct {
	backend    string
	status     int
	body       string
	retryAfter time.Duration // from the Retry-After header, 0 when absent
}

func (e *apiError) Error() string {
	return fmt.Sprintf("%s chat HTTP %d: %s", e.backend, e.status, e.body)
}

// transient reports whether another attempt could plausibly succeed. 408, 429
// and every 5xx are the codes documented as temporary (429 and 503 even carry
// Retry-After); a 400/401/402 means the request itself is wrong.
func (e *apiError) transient() bool {
	return e.status == http.StatusRequestTimeout ||
		e.status == http.StatusTooManyRequests ||
		e.status >= 500
}

// invalidModelIDMarker is OpenRouter's up-front validation error for an unknown
// model id. Verified against the live API: it rejects the whole request even
// when only a *fallback* entry is misspelled and the primary model is fine, so
// a single typo in LLM_*_FALLBACK_MODELS would otherwise break every call.
const invalidModelIDMarker = " is not a valid model ID"

// invalidModelID returns which of the configured model ids the API rejected,
// when that is why the request failed. Knowing *which* id is bad is what lets
// the retry keep the rest of the fallback chain instead of discarding all of
// it. The ids are matched whole, against the provider's own message: OpenRouter
// ids carry variant suffixes ("vendor/model:free", ":nitro"), and cutting the
// message at the last delimiter used to turn "vendor/model:free" into "free".
func (e *apiError) invalidModelID(configured []string) (string, bool) {
	if e.status != http.StatusBadRequest {
		return "", false
	}
	message := e.body
	var parsed struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(e.body), &parsed) == nil && parsed.Error.Message != "" {
		message = parsed.Error.Message
	}
	if !strings.Contains(message, invalidModelIDMarker) {
		return "", false
	}
	best := ""
	for _, id := range configured {
		at := strings.Index(message, id+invalidModelIDMarker)
		if id == "" || at < 0 || len(id) <= len(best) {
			continue
		}
		// "x/vendor/model is not…" must not blame a configured "vendor/model".
		if at > 0 && !strings.ContainsRune(" \t\"'`(,:{[", rune(message[at-1])) {
			continue
		}
		best = id
	}
	return best, true
}

func (p *openAIChatProvider) Complete(ctx context.Context, system string, messages []Message) (string, error) {
	if p.backend.nativeOpenAI && p.backend.apiKey == "" {
		return "", errors.New("OpenAI chat: OPENAI_API_KEY is not set")
	}
	start := time.Now()
	msgs := p.buildMessages(system, messages)

	var lastErr error
	attempt := 0
	for {
		attempt++
		content, usedModel, usage, err := p.do(ctx, msgs, p.sendsFallbackList())
		if err == nil {
			p.logResult(usedModel, usage, time.Since(start))
			return content, nil
		}
		lastErr = err

		if errors.Is(err, errPermanent) || ctx.Err() != nil {
			return "", err
		}

		var apiErr *apiError
		if errors.As(err, &apiErr) {
			// A rejected id means the request never reached a model at all, so
			// drop just that id and go again with the rest of the chain — a typo
			// in one entry must not cost the working fallbacks (and with them the
			// turn). Bounded: every pass removes one entry. It also does not
			// spend a retry, which is why attempt is rolled back.
			if bad, ok := apiErr.invalidModelID(p.fallbackModels); ok {
				if bad == "" || !p.pruneFallback(bad) {
					// Not one of ours: the primary model itself is invalid, and
					// no retry can fix a bad id in the config.
					return "", err
				}
				p.logger.Printf("WARN %s rejected fallback model %q, dropping it; chain is now [%s]",
					p.backend.name, bad, strings.Join(p.fallbackModels, ", "))
				attempt--
				continue
			}
			if !apiErr.transient() {
				return "", err
			}
		}

		if attempt >= p.retry.Attempts {
			break
		}
		delay := p.backoff(attempt, apiErr)
		p.logger.Printf("WARN %s attempt %d/%d failed, retrying in %v: %v",
			p.backend.name, attempt, p.retry.Attempts, delay, err)
		// The wait is cut short by the call's end: a caller who hung up, or a
		// process asked to stop, has nobody left to retry for.
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", fmt.Errorf("%s chat cancelled while waiting to retry: %w", p.backend.name, ctx.Err())
		case <-timer.C:
		}
	}
	return "", fmt.Errorf("%s chat failed after %d attempts: %w", p.backend.name, p.retry.Attempts, lastErr)
}

// sendsFallbackList reports whether this request should carry the "models"
// array: only a backend that understands it, and only while the chain is
// non-empty (pruning can empty it).
func (p *openAIChatProvider) sendsFallbackList() bool {
	return p.backend.supportsModelFallback && len(p.fallbackModels) > 0
}

// pruneFallback drops one rejected model id from the fallback chain and reports
// whether it was there. A false means the rejected id is the primary model, i.e.
// a broken LLM_MODEL that retrying cannot rescue. The chain stays pruned for the
// rest of the call (one AGI process serves one call, single-threaded), so a bad
// id in the config costs one round trip rather than one per turn.
func (p *openAIChatProvider) pruneFallback(model string) bool {
	for i, m := range p.fallbackModels {
		if m == model {
			// Full copy: the configured slice may be shared with another task.
			pruned := make([]string, 0, len(p.fallbackModels)-1)
			pruned = append(pruned, p.fallbackModels[:i]...)
			p.fallbackModels = append(pruned, p.fallbackModels[i+1:]...)
			return true
		}
	}
	return false
}

// buildMessages prepends the system prompt, when there is one.
func (p *openAIChatProvider) buildMessages(system string, messages []Message) []chatMessage {
	msgs := make([]chatMessage, 0, len(messages)+1)
	if strings.TrimSpace(system) != "" {
		msgs = append(msgs, chatMessage{Role: RoleSystem, Content: system})
	}
	for _, m := range messages {
		msgs = append(msgs, chatMessage(m))
	}
	return msgs
}

// backoff waits out a temporary failure: exponential from BaseDelay, never
// longer than MaxDelay. A Retry-After hint wins when it is longer than the
// computed delay but still under the cap — during a live call we would rather
// fail over to the spoken fallback line than hold the caller for the full
// minute a provider may ask for.
func (p *openAIChatProvider) backoff(attempt int, apiErr *apiError) time.Duration {
	if attempt > 10 {
		attempt = 10 // keep the shift below from overflowing
	}
	delay := p.retry.BaseDelay << (attempt - 1)
	if apiErr != nil && apiErr.retryAfter > delay {
		delay = apiErr.retryAfter
	}
	if delay > p.retry.MaxDelay {
		delay = p.retry.MaxDelay
	}
	return delay
}

// chatUsage is the accounting part of a reply.
type chatUsage struct {
	totalTokens int
	costRub     float64 // polza
	cost        float64 // openrouter, in USD credits
}

// do performs one request. It returns the reply, the model that actually
// answered (which differs from the requested one when a fallback kicked in)
// and the usage figures.
func (p *openAIChatProvider) do(ctx context.Context, msgs []chatMessage, useFallback bool) (string, string, chatUsage, error) {
	var usage chatUsage

	body := map[string]interface{}{
		"model":    p.model,
		"messages": msgs,
	}
	if useFallback {
		// OpenRouter walks this list when a model errors out, so an upstream
		// rate limit on the primary is served by the next entry instead of
		// failing the turn. The primary has to be the first element; sending
		// "model" alongside "models" is accepted (verified on the live API).
		body["models"] = append([]string{p.model}, p.fallbackModels...)
	}
	if p.backend.nativeOpenAI {
		if p.maxTokens > 0 {
			body["max_completion_tokens"] = p.maxTokens
		}
		if p.reasoning != "" {
			body["reasoning_effort"] = p.reasoning
		}
	} else {
		if p.maxTokens > 0 {
			body["max_tokens"] = p.maxTokens
		}
		if p.reasoning != "" {
			body["reasoning"] = map[string]string{"effort": p.reasoning}
		}
	}
	if p.temperature != "" {
		if t, err := strconv.ParseFloat(p.temperature, 64); err == nil {
			body["temperature"] = t
		}
	}
	if p.backend.includeUsage {
		body["usage"] = map[string]bool{"include": true}
	}

	payload, err := json.Marshal(body)
	if err != nil {
		return "", "", usage, permanent{fmt.Errorf("marshal request: %w", err)}
	}

	ctx, cancel := context.WithTimeout(ctx, p.retry.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.backend.endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", "", usage, permanent{fmt.Errorf("create request: %w", httpx.StripURL(err))}
	}
	req.Header.Set("Authorization", "Bearer "+p.backend.apiKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := p.http.Do(req)
	if err != nil {
		err = fmt.Errorf("%s chat request: %w", p.backend.name, httpx.StripURL(err))
		if errors.Is(err, httpx.ErrRedirect) {
			// The endpoint answers every attempt the same way.
			return "", "", usage, permanent{err}
		}
		// Connection reset, DNS hiccup, timeout — all worth another attempt.
		return "", "", usage, err
	}
	defer httpx.Close(resp.Body)

	if resp.StatusCode != http.StatusOK {
		// The status decides what happens next; the body is only detail. A
		// body that breaks off must not turn a permanent 401 into a
		// retriable read error.
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxErrorDetail))
		detail := httpx.Excerpt(string(raw), maxErrorDetail)
		if p.backend.nativeOpenAI {
			// OpenAI authentication errors may echo part of the submitted key.
			detail = http.StatusText(resp.StatusCode)
		}
		if readErr != nil {
			// The detail is incomplete; the status still decides.
			detail = strings.TrimSpace(detail + " (error body unreadable)")
		}
		return "", "", usage, &apiError{
			backend:    p.backend.name,
			status:     resp.StatusCode,
			body:       detail,
			retryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
		}
	}
	respBody, err := httpx.ReadLimited(resp.Body, maxResponseBytes)
	if errors.Is(err, httpx.ErrTooLarge) {
		return "", "", usage, permanent{fmt.Errorf("%s chat: %w", p.backend.name, err)}
	}
	if err != nil {
		return "", "", usage, fmt.Errorf("%s chat read response: %w", p.backend.name, err)
	}

	var result struct {
		Model   string `json:"model"` // the model that actually answered
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			TotalTokens int     `json:"total_tokens"`
			CostRub     float64 `json:"cost_rub"` // polza
			Cost        float64 `json:"cost"`     // openrouter, in USD credits
		} `json:"usage"`
	}
	// The body of a 200 is the reply itself, i.e. the conversation: it stays
	// out of every error message below.
	if err := json.Unmarshal(respBody, &result); err != nil {
		return "", "", usage, fmt.Errorf("%s chat: cannot parse response (%d bytes): %w", p.backend.name, len(respBody), err)
	}
	usage = chatUsage{
		totalTokens: result.Usage.TotalTokens,
		costRub:     result.Usage.CostRub,
		cost:        result.Usage.Cost,
	}
	if len(result.Choices) == 0 {
		return "", result.Model, usage, fmt.Errorf("%s chat: no choices in response", p.backend.name)
	}
	choice := result.Choices[0]

	// A reply cut off at the token limit is not a reply: spoken, it stops
	// mid-sentence; as a report, it loses its end without a trace. Another
	// attempt would be cut at the same limit, so it is not retried.
	if choice.FinishReason == "length" {
		return "", result.Model, usage, permanent{fmt.Errorf("%s chat: %w (finish_reason=length, tokens=%d)",
			p.backend.name, ErrTruncated, result.Usage.TotalTokens)}
	}

	// Reasoning models put their thoughts in a separate field, so an empty
	// content here means the reply itself was lost (usually max_tokens spent on
	// reasoning) — report it instead of playing silence to the caller.
	content := strings.TrimSpace(choice.Message.Content)
	if content == "" {
		return "", result.Model, usage, fmt.Errorf("%s chat: empty content in response (finish_reason=%q, tokens=%d)",
			p.backend.name, choice.FinishReason, result.Usage.TotalTokens)
	}
	return content, result.Model, usage, nil
}

// logResult reports latency and cost, naming the model that actually answered.
// When the router moved on to a fallback, this log line is the only trace of it.
func (p *openAIChatProvider) logResult(usedModel string, u chatUsage, took time.Duration) {
	label := usedModel
	switch {
	case usedModel == "":
		label = p.model
	case usedModel != p.model && p.backend.supportsModelFallback:
		label = fmt.Sprintf("%s, fallback for %s", usedModel, p.model)
	}
	p.logger.Printf("%s LLM (%s) took %v, tokens=%d cost=%s",
		p.backend.name, label, took, u.totalTokens, formatCost(u.costRub, u.cost))
}

// parseRetryAfter reads the delay-seconds form of the header. The HTTP-date
// form is legal but not used by these APIs, and guessing at clock skew is worse
// than falling back to our own backoff.
func parseRetryAfter(v string) time.Duration {
	secs, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || secs < 0 {
		return 0
	}
	return time.Duration(secs) * time.Second
}

// formatCost renders whichever cost field the backend reported.
func formatCost(rub, usd float64) string {
	switch {
	case rub > 0:
		return fmt.Sprintf("%.4f RUB", rub)
	case usd > 0:
		return fmt.Sprintf("%.6f USD", usd)
	default:
		return "n/a"
	}
}
