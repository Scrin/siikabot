package llm

import (
	"context"
	"net/http"
	"testing"

	"github.com/Scrin/siikabot/config"
	"go.opentelemetry.io/otel/trace"
)

// ctxWithSpan builds a context carrying a valid span context, without needing a tracer provider
func ctxWithSpan(t *testing.T, traceHex, spanHex string) context.Context {
	t.Helper()

	traceID, err := trace.TraceIDFromHex(traceHex)
	if err != nil {
		t.Fatalf("bad trace id: %v", err)
	}
	spanID, err := trace.SpanIDFromHex(spanHex)
	if err != nil {
		t.Fatalf("bad span id: %v", err)
	}

	return trace.ContextWithSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    traceID,
		SpanID:     spanID,
		TraceFlags: trace.FlagsSampled,
	}))
}

// TestChatCompletionsURL verifies chat completions go to OpenAI's path under the configured base URL
func TestChatCompletionsURL(t *testing.T) {
	config.LLMBaseURL = "https://llm.example.org/v1"

	want := "https://llm.example.org/v1/chat/completions"
	if got := chatCompletionsURL(); got != want {
		t.Errorf("chatCompletionsURL() = %q, want %q", got, want)
	}
}

// TestAuthUsesTheBearerHeader verifies the key goes where OpenAI-compatible APIs read it
func TestAuthUsesTheBearerHeader(t *testing.T) {
	config.LLMAPIKey = "llm-key"

	req, _ := http.NewRequest("POST", "https://llm.example.org/v1/chat/completions", nil)
	setAuthHeader(req)

	if got := req.Header.Get("Authorization"); got != "Bearer llm-key" {
		t.Errorf("Authorization = %q", got)
	}
}

// TestProviderFromModel verifies the provider is the model's first segment, which names an aigw
// backend, and aigw's backends are named after their providers. OpenRouter model ids hold a slash
// of their own, so only the first segment counts.
func TestProviderFromModel(t *testing.T) {
	for model, want := range map[string]string{
		"openai/gpt-4o-mini":                  "openai",
		"google-ai-studio/gemini-3-flash":     "google-ai-studio",
		"deepseek/deepseek-v4-pro":            "deepseek",
		"openrouter/deepseek/deepseek-v4-pro": "openrouter",
		"bare-model-name":                     "bare-model-name",
	} {
		if got := providerFromModel(model); got != want {
			t.Errorf("providerFromModel(%q) = %q, want %q", model, got, want)
		}
	}
}
