package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"github.com/Scrin/siikabot/config"
	"github.com/Scrin/siikabot/metrics"
	"github.com/Scrin/siikabot/testhooks"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// MaxCallTimeout is the longest one attempt at a request may be given, which is as far as the
// model_timeout chat setting goes
const MaxCallTimeout = 10 * time.Minute

// httpTimeout is a backstop above the longest attempt a request may be given, for the case where
// the per-attempt context somehow does not fire
const httpTimeout = MaxCallTimeout + 15*time.Second

// The wait before retrying a request that failed for a passing reason: it doubles from the base
// delay with each attempt, up to the ceiling. How long each attempt may take, and how many a request
// gets, is up to the caller.
const retryBaseDelay = 500 * time.Millisecond
const retryMaxDelay = 4 * time.Second

// Instrumented so each attempt produces a client span. The transport sends the span's trace context
// in traceparent, and a gateway that traces, as aigw does, continues the trace under it.
//
// Not the fetch guard's dialer: the API is the operator's own and may well be on a private address.
var httpClient = &http.Client{
	Timeout:   httpTimeout,
	Transport: testhooks.Transport(otelhttp.NewTransport(http.DefaultTransport)),
}

// chatCompletionsURL is where chat completions are sent: OpenAI's path under the configured base URL
// of an OpenAI-compatible API, such as https://aigw.example.org/v1
func chatCompletionsURL() string {
	return config.LLMBaseURL + "/chat/completions"
}

// ImageURL is the image payload of a content part.
//
// Detail selects the fidelity the provider renders the image at, and is the difference between a
// flat handful of tokens and several thousand for the same picture. Omitted when empty, which
// leaves the choice to the provider.
type ImageURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"`
}

// ContentPart represents a part of a message content in the chat API
type ContentPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *ImageURL `json:"image_url,omitempty"`
}

// Message represents a message in the chat API
type Message struct {
	Role       string     `json:"role"`
	Content    any        `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Refusal    any        `json:"refusal,omitempty"`

	// Reasoning and ReasoningContent are what a reasoning model wrote before its answer, under the name
	// its provider uses: OpenRouter's reasoning, or DeepSeek's reasoning_content. They're read from
	// responses only, for logs and traces. The messages of a request are built anew rather than copied
	// from a response, so they never send them back.
	Reasoning        string `json:"reasoning,omitempty"`
	ReasoningContent string `json:"reasoning_content,omitempty"`

	// OwnText is the text in a user message that the bot wrote itself, such as a quote of one of its
	// answers. It's never sent: the chat turn reads it to tell what the model wrote from what the room did.
	OwnText []string `json:"-"`
}

// ReasoningText returns what a reasoning model wrote before its answer, empty if the response has
// none
func (m Message) ReasoningText() string {
	if m.Reasoning != "" {
		return m.Reasoning
	}
	return m.ReasoningContent
}

// ChatRequest represents a request to the chat API
type ChatRequest struct {
	Model     string           `json:"model"`
	Messages  []Message        `json:"messages"`
	Tools     []ToolDefinition `json:"tools,omitempty"`
	MaxTokens *int             `json:"max_tokens,omitempty"`

	// ToolChoice "none" offers the tools without letting the model call them. Left empty, the
	// provider decides, which with tools offered means the model may call them.
	ToolChoice string `json:"tool_choice,omitempty"`

	// Labels say what the request is for, such as its room. They are never sent: an end-to-end test
	// build hands them to the tests' stand-in for the model (testhooks.LabelModelRequest), which
	// scripts the model per room.
	Labels map[string]string `json:"-"`

	// Timeout bounds each attempt at the request, and Attempts is how many it gets when it fails for
	// a passing reason. Neither has a default: like the rest of the request, they come from the chat
	// configuration. Neither goes in the body: an attempt that runs out of time is cancelled, which
	// a gateway such as aigw passes on to the backend.
	Timeout  time.Duration `json:"-"`
	Attempts int           `json:"-"`
}

// Choice represents a choice in the chat API response
type Choice struct {
	Message            Message `json:"message"`
	FinishReason       string  `json:"finish_reason,omitempty"`
	NativeFinishReason string  `json:"native_finish_reason,omitempty"`
	Index              int     `json:"index,omitempty"`
	LogProbs           any     `json:"logprobs"`
}

// PromptTokensDetails breaks down the prompt tokens of a response.
//
// CachedTokens is how much of the prompt the provider served from its cache. It is the only direct
// evidence that the stable-prefix work is doing anything, so it is worth reading even though nothing
// else in the response needs it.
type PromptTokensDetails struct {
	CachedTokens int `json:"cached_tokens"`
	// CacheWriteTokens is how much of the prompt was written to the cache, for providers that report it
	CacheWriteTokens int `json:"cache_write_tokens"`
}

// CompletionTokensDetails breaks down the completion tokens of a response
type CompletionTokensDetails struct {
	ReasoningTokens int `json:"reasoning_tokens"`
}

// Usage represents token usage information in the chat API response
type Usage struct {
	PromptTokens        int                  `json:"prompt_tokens"`
	CompletionTokens    int                  `json:"completion_tokens"`
	TotalTokens         int                  `json:"total_tokens"`
	PromptTokensDetails *PromptTokensDetails `json:"prompt_tokens_details,omitempty"`
	// CompletionTokensDetails is nil from a provider that doesn't break them down
	CompletionTokensDetails *CompletionTokensDetails `json:"completion_tokens_details,omitempty"`

	// Cost is what the call cost, in OpenRouter's shape, which aigw reports too. CostCurrency is the
	// ISO 4217 code aigw adds beside it. Read them through CallCost.
	Cost         *float64 `json:"cost,omitempty"`
	CostCurrency string   `json:"cost_currency,omitempty"`
}

// defaultCostCurrency is the currency of a cost reported without one: OpenRouter's costs are in US
// dollars, and aigw names any other currency
const defaultCostCurrency = "USD"

// CallCost returns what the call cost and in which currency. ok is false when the API reported no
// cost, which means the cost is unknown, never that the call was free.
func (u *Usage) CallCost() (amount float64, currency string, ok bool) {
	if u == nil || u.Cost == nil {
		return 0, "", false
	}
	if u.CostCurrency == "" {
		return *u.Cost, defaultCostCurrency, true
	}
	return *u.Cost, u.CostCurrency, true
}

// CachedPromptTokens returns how many prompt tokens were served from the provider's cache
func (u *Usage) CachedPromptTokens() int {
	if u == nil || u.PromptTokensDetails == nil {
		return 0
	}
	return u.PromptTokensDetails.CachedTokens
}

// CacheWriteTokens returns how many prompt tokens were written to the provider's cache
func (u *Usage) CacheWriteTokens() int {
	if u == nil || u.PromptTokensDetails == nil {
		return 0
	}
	return u.PromptTokensDetails.CacheWriteTokens
}

// ReasoningTokens returns how many of the completion tokens were the model's reasoning
func (u *Usage) ReasoningTokens() int {
	if u == nil || u.CompletionTokensDetails == nil {
		return 0
	}
	return u.CompletionTokensDetails.ReasoningTokens
}

// ChatResponse represents a response from the chat API
type ChatResponse struct {
	ID                string   `json:"id,omitempty"`
	Model             string   `json:"model,omitempty"`
	Object            string   `json:"object,omitempty"`
	Created           int64    `json:"created,omitempty"`
	Choices           []Choice `json:"choices"`
	SystemFingerprint string   `json:"system_fingerprint,omitempty"`
	Usage             *Usage   `json:"usage,omitempty"`
}

// apiError is OpenAI's error object, which OpenAI-compatible APIs answer a failure with.
//
// Its code is a string in OpenAI's shape but may be anything elsewhere, so it is kept as an any for
// logging. Classification doesn't need it: it keys on the HTTP status and the message.
type apiError struct {
	Message string `json:"message"`
	Type    string `json:"type,omitempty"`
	Code    any    `json:"code,omitempty"`
}

// chatCompletionResponse is a chat completion, or the error object an API answers with instead.
//
// There is no success flag, and an error can arrive with HTTP 200 when a gateway did its job but the
// provider behind it did not, so the error object is checked whatever the status.
type chatCompletionResponse struct {
	ChatResponse
	Error *apiError `json:"error,omitempty"`
}

// failed reports whether the response carries an error
func (r chatCompletionResponse) failed() bool {
	return r.Error != nil
}

// errorMessage returns the error's message, empty if there is none
func (r chatCompletionResponse) errorMessage() string {
	if r.Error == nil {
		return ""
	}
	return r.Error.Message
}

// errorCode returns the error's code as a string, for logging only
func (r chatCompletionResponse) errorCode() string {
	if r.Error == nil || r.Error.Code == nil {
		return ""
	}
	return fmt.Sprint(r.Error.Code)
}

// setAuthHeader authenticates a request with the configured key, as a bearer token, the way
// OpenAI-compatible APIs take it
func setAuthHeader(req *http.Request) {
	req.Header.Set("Authorization", "Bearer "+config.LLMAPIKey)
}

// maxBodyMessageLength caps how much of a non-JSON error body is repeated into an error message.
// Provider errors are usually a short sentence, but nothing guarantees it is not an HTML page.
const maxBodyMessageLength = 200

// errorMessageFromBody turns a response body that is not JSON into something worth reporting.
//
// The body is the only description available in that case, and it is often the most useful one:
// "Authentication Fails (governor)" says precisely what went wrong, where a generic "HTTP 401" would
// leave the reader guessing which side rejected the request.
func errorMessageFromBody(body []byte) string {
	message := strings.TrimSpace(string(body))
	if message == "" {
		return ""
	}

	// Truncated by runes rather than bytes, so a multi-byte character is never cut in half
	if runes := []rune(message); len(runes) > maxBodyMessageLength {
		return string(runes[:maxBodyMessageLength]) + "..."
	}
	return message
}

// SendChatRequest sends a request to the chat completions API, in up to req.Attempts attempts of at
// most req.Timeout each
func SendChatRequest(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
	if req.Timeout <= 0 || req.Attempts <= 0 {
		err := fmt.Errorf("chat request needs a timeout and attempts, got %s and %d", req.Timeout, req.Attempts)
		log.Error().Ctx(ctx).Err(err).Str("model", req.Model).Msg("Invalid chat request")
		return nil, err
	}

	// ChatRequest is already OpenAI's request shape, and the fields that aren't part of it are tagged
	// json:"-", so this marshals to exactly the right body
	jsonData, err := json.Marshal(req)
	if err != nil {
		log.Error().Ctx(ctx).Err(err).Str("model", req.Model).Msg("Failed to marshal chat request")
		return nil, fmt.Errorf("failed to marshal chat request: %w", err)
	}

	ctx, span := tracer.Start(ctx, "gen_ai.chat "+req.Model,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String(attrOperationName, operationChat),
			attribute.String(attrProviderName, providerFromModel(req.Model)),
			attribute.String(attrRequestModel, req.Model),
		))
	defer span.End()

	// Retry transient failures. Only the HTTP call is retried, never anything around it: by the
	// time a caller is in a tool loop the tools have already run, and some of them write.
	var lastErr error
	for attempt := 1; attempt <= req.Attempts; attempt++ {
		chatResp, kind, err := sendOnce(ctx, req.Model, req.Labels, jsonData, attempt, req.Timeout)
		if err == nil {
			recordResponseAttributes(span, chatResp)
			return chatResp, nil
		}
		lastErr = err

		if !isRetryable(kind) || attempt == req.Attempts {
			break
		}
		if !waitForRetry(ctx, attempt) {
			// The turn's deadline passed or it was cancelled, so there is nobody left to answer
			break
		}

		metrics.RecordChatAPIRetry(req.Model, string(kind))
		span.AddEvent("retry", trace.WithAttributes(
			attribute.Int(attrAttempt, attempt),
			attribute.String("error_kind", string(kind)),
		))
		log.Warn().Ctx(ctx).
			Str("model", req.Model).
			Str("error_kind", string(kind)).
			Int("attempt", attempt).
			Int("max_attempts", req.Attempts).
			Msg("Retrying chat request after a transient failure")
	}

	span.RecordError(lastErr)
	span.SetStatus(codes.Error, lastErr.Error())
	return nil, lastErr
}

// recordResponseAttributes copies the parts of a successful response worth having on the span
func recordResponseAttributes(span trace.Span, resp *ChatResponse) {
	if resp == nil {
		return
	}
	if resp.Model != "" {
		span.SetAttributes(attribute.String(attrResponseModel, resp.Model))
	}
	if len(resp.Choices) > 0 && resp.Choices[0].FinishReason != "" {
		span.SetAttributes(attribute.StringSlice(attrFinishReason, []string{resp.Choices[0].FinishReason}))
	}
	if resp.Usage != nil {
		span.SetAttributes(
			attribute.Int(attrInputTokens, resp.Usage.PromptTokens),
			attribute.Int(attrOutputTokens, resp.Usage.CompletionTokens),
			attribute.Int(attrCachedInputTokens, resp.Usage.CachedPromptTokens()),
		)
	}
	if amount, currency, ok := resp.Usage.CallCost(); ok {
		span.SetAttributes(
			attribute.Float64(attrCost, amount),
			attribute.String(attrCostCurrency, currency),
		)
	}
}

// isRetryable reports whether a failure is worth another attempt. Anything caused by the request
// itself will fail identically the second time, so only transient conditions qualify.
func isRetryable(kind ErrorKind) bool {
	switch kind {
	case ErrorKindNetwork, ErrorKindTimeout, ErrorKindRateLimited, ErrorKindProviderError:
		return true
	default:
		return false
	}
}

// retryDelay returns the backoff for an attempt: exponential growth up to a ceiling, jittered
// between half and one and a half of the nominal delay so concurrent turns do not retry in lockstep
func retryDelay(attempt int) time.Duration {
	return time.Duration(float64(nominalRetryDelay(attempt)) * (0.5 + rand.Float64()))
}

// nominalRetryDelay is the backoff for an attempt before its jitter: the base delay, doubled for
// every attempt before it, up to the ceiling
func nominalRetryDelay(attempt int) time.Duration {
	delay := retryBaseDelay
	for i := 1; i < attempt && delay < retryMaxDelay; i++ {
		delay *= 2
	}
	return min(delay, retryMaxDelay)
}

// WorstCaseCall is the longest a request can take with the given timeout and attempts: every
// attempt running out of time, with the longest jittered wait before each retry. A caller with a
// deadline of its own has to allow more than this, or the retries would never get to run.
func WorstCaseCall(timeout time.Duration, attempts int) time.Duration {
	total := time.Duration(attempts) * timeout
	for attempt := 1; attempt < attempts; attempt++ {
		total += nominalRetryDelay(attempt) * 3 / 2
	}
	return total
}

// waitForRetry waits before a retry. Tests replace it, so that retrying takes no real time.
var waitForRetry = waitBeforeRetry

// waitBeforeRetry sleeps for the backoff delay, returning false if the context finished first
func waitBeforeRetry(ctx context.Context, attempt int) bool {
	timer := time.NewTimer(retryDelay(attempt))
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// sendOnce performs a single attempt of at most timeout, returning the response or the failure with
// its classification
func sendOnce(ctx context.Context, model string, labels map[string]string, jsonData []byte, attempt int, timeout time.Duration) (*ChatResponse, ErrorKind, error) {
	ctx, span := tracer.Start(ctx, "gen_ai.chat.attempt",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.Int(attrAttempt, attempt)))
	defer span.End()

	// Each attempt gets its own timeout, bounded by the caller's deadline for the whole turn
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(callCtx, "POST", chatCompletionsURL(), bytes.NewBuffer(jsonData))
	if err != nil {
		log.Error().Ctx(ctx).Err(err).Str("model", model).Msg("Failed to create HTTP request")
		return nil, ErrorKindUnknown, fmt.Errorf("failed to create HTTP request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	setAuthHeader(httpReq)
	testhooks.LabelModelRequest(httpReq, labels)

	// Measured around the call itself, so a slow turn can be attributed to the model rather than to
	// tool execution without reading logs
	startTime := time.Now()
	resp, err := httpClient.Do(httpReq)
	if err != nil {
		kind := classifyTransportError(err)
		recordFailure(ctx, model, kind, startTime)
		log.Error().Ctx(ctx).Err(err).Str("model", model).Msg("Failed to send chat request")
		return nil, kind, fmt.Errorf("failed to send chat request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		kind := classifyTransportError(err)
		recordFailure(ctx, model, kind, startTime)
		log.Error().Ctx(ctx).Err(err).Str("model", model).Msg("Failed to read chat response")
		return nil, kind, fmt.Errorf("failed to read chat response: %w", err)
	}

	var parsed chatCompletionResponse
	parseErr := json.Unmarshal(body, &parsed)

	// A failure shows up either in the HTTP status or in an error object in the body. There is no
	// success flag, so an error-shaped body is the only signal when the status itself is 200, which
	// happens when a gateway succeeds but the provider behind it does not.
	//
	// The status is checked before the body is required to parse, because a failed response is not
	// guaranteed to be JSON. Gateways pass some provider errors through verbatim, and not every
	// provider answers in JSON: DeepSeek rejects a bad credential with the bare string
	// "Authentication Fails (governor)". Parsing first would turn that plain 401 into a parse_error,
	// which reports the wrong metric and buries the actual cause.
	if resp.StatusCode >= 400 || (parseErr == nil && parsed.failed()) {
		errorMessage := parsed.errorMessage()
		if parseErr != nil {
			// Nothing structured to read, so the body itself is the best description available
			errorMessage = errorMessageFromBody(body)
		}
		errorKind := classifyResponseError(resp.StatusCode, errorMessage)
		recordFailure(ctx, model, errorKind, startTime)
		log.Error().Ctx(ctx).
			Str("model", model).
			Int("status_code", resp.StatusCode).
			Str("error_code", parsed.errorCode()).
			Str("error_kind", string(errorKind)).
			Str("error_message", errorMessage).
			Str("response", string(body)).
			Msg("Chat API returned error")
		if errorMessage == "" {
			return nil, errorKind, fmt.Errorf("chat API error: HTTP %d", resp.StatusCode)
		}
		return nil, errorKind, fmt.Errorf("chat API error: %s", errorMessage)
	}

	// A successful status with a body that will not parse is a genuine parse error
	if parseErr != nil {
		recordFailure(ctx, model, ErrorKindParseError, startTime)
		log.Error().Ctx(ctx).Err(parseErr).
			Str("model", model).
			Int("status_code", resp.StatusCode).
			Str("response", string(body)).
			Msg("Failed to parse chat response")
		return nil, ErrorKindParseError, fmt.Errorf("failed to parse chat response: %w", parseErr)
	}

	chatResp := parsed.ChatResponse

	log.Trace().Ctx(ctx).
		Str("model", model).
		Str("response", string(body)).
		Msg("Chat API response")

	metrics.RecordChatAPICall(model, true)
	metrics.RecordChatAPICallDuration(model, time.Since(startTime).Seconds())

	if chatResp.Usage != nil {
		cachedTokens := chatResp.Usage.CachedPromptTokens()
		event := log.Debug().Ctx(ctx).
			Str("model", model).
			Int("prompt_tokens", chatResp.Usage.PromptTokens).
			Int("completion_tokens", chatResp.Usage.CompletionTokens).
			Int("cached_prompt_tokens", cachedTokens).
			Int("total_tokens", chatResp.Usage.TotalTokens)
		if amount, currency, ok := chatResp.Usage.CallCost(); ok {
			event = event.Float64("cost", amount).Str("cost_currency", currency)
		}
		event.Msg("Chat API token usage")
		metrics.RecordChatTokens(model, chatResp.Usage.PromptTokens, chatResp.Usage.CompletionTokens)
		metrics.RecordChatCachedTokens(model, cachedTokens, chatResp.Usage.PromptTokens)
	}

	return &chatResp, "", nil
}

// recordFailure records the metrics for a failed chat request
func recordFailure(ctx context.Context, model string, kind ErrorKind, startTime time.Time) {
	metrics.RecordChatAPICall(model, false)
	metrics.RecordChatAPIError(model, string(kind))
	metrics.RecordChatAPICallDuration(model, time.Since(startTime).Seconds())
	log.Debug().Ctx(ctx).
		Str("model", model).
		Str("error_kind", string(kind)).
		Msg("Chat request failed")
}
