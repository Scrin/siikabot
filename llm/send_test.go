package llm

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Scrin/siikabot/config"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
)

// roundTripFunc stands in for the network, so a request can be inspected as it was actually built
// rather than as each helper would have built it in isolation
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// testAttemptTimeout is how long an attempt in these tests may take
const testAttemptTimeout = 37 * time.Second

// useTestAPI points the client at a test API with a test key
func useTestAPI() {
	config.LLMBaseURL = "https://llm.example.org/v1"
	config.LLMAPIKey = "llm-key"
}

// captureRequest runs sendOnce against a canned response and returns the request it produced.
//
// The stand-in sits under the instrumented transport the client really uses, with W3C trace context
// propagation as the bot sets it up, so the request is captured with every header it goes out with.
func captureRequest(t *testing.T, ctx context.Context, body string, status int) (*http.Request, *ChatResponse, error) {
	t.Helper()

	useTestAPI()

	originalPropagator := otel.GetTextMapPropagator()
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() { otel.SetTextMapPropagator(originalPropagator) })

	var captured *http.Request
	original := httpClient
	httpClient = &http.Client{Transport: otelhttp.NewTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		captured = r.Clone(r.Context())
		if r.Body != nil {
			raw, _ := io.ReadAll(r.Body)
			captured.Body = io.NopCloser(strings.NewReader(string(raw)))
		}
		return &http.Response{
			StatusCode: status,
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     make(http.Header),
		}, nil
	}))}
	t.Cleanup(func() { httpClient = original })

	resp, _, err := sendOnce(ctx, "openai/gpt-4o-mini",
		map[string]string{"room_id": "!room:example.org", "user_id": "@someone:example.org"},
		[]byte(`{"model":"openai/gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`), 1, testAttemptTimeout)
	return captured, resp, err
}

const okResponse = `{"id":"chatcmpl-1","model":"gpt-4o-mini-2024-07-18",
	"choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],
	"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12,
	         "prompt_tokens_details":{"cached_tokens":8},"cost":0.000012,"cost_currency":"USD"}}`

// TestSendOnceBuildsTheRequest asserts on the request as it actually goes out. A helper that is
// never called would pass a test of its own and still break everything: without traceparent, for
// one, nothing fails, and the gateway's spans just quietly leave the turn's trace.
func TestSendOnceBuildsTheRequest(t *testing.T) {
	const traceHex = "bad5326e2fca4bafbead818b13dc7111"

	req, resp, err := captureRequest(t, ctxWithSpan(t, traceHex, "d271e004dacacb31"), okResponse, 200)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if req == nil {
		t.Fatal("no request was captured")
	}

	t.Run("targets the configured API", func(t *testing.T) {
		want := "https://llm.example.org/v1/chat/completions"
		if got := req.URL.String(); got != want {
			t.Errorf("URL = %q, want %q", got, want)
		}
		if req.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", req.Method)
		}
	})

	t.Run("sends the trace context for the gateway to continue", func(t *testing.T) {
		// The parent is whichever span is current inside sendOnce, so only the trace is asserted
		got := req.Header.Get("traceparent")
		if !strings.HasPrefix(got, "00-"+traceHex+"-") {
			t.Errorf("traceparent = %q, want one in trace %s", got, traceHex)
		}
	})

	t.Run("authenticates with the key", func(t *testing.T) {
		if got := req.Header.Get("Authorization"); got != "Bearer llm-key" {
			t.Errorf("Authorization = %q", got)
		}
	})

	// What a request is for, such as its room, never leaves the bot outside the end-to-end tests
	t.Run("sends none of the labels", func(t *testing.T) {
		body, _ := io.ReadAll(req.Body)
		for name, values := range req.Header {
			for _, value := range values {
				if strings.Contains(value, "example.org") {
					t.Errorf("header %s carries a room or a user: %q", name, value)
				}
			}
		}
		if strings.Contains(string(body), "!room:example.org") || strings.Contains(string(body), "@someone") {
			t.Errorf("the body carries the labels: %s", body)
		}
	})

	t.Run("reads the response", func(t *testing.T) {
		if resp == nil {
			t.Fatal("expected a response")
		}
		if resp.Model != "gpt-4o-mini-2024-07-18" {
			t.Errorf("expected the resolved model id, got %q", resp.Model)
		}
		if len(resp.Choices) != 1 {
			t.Fatalf("expected 1 choice, got %d", len(resp.Choices))
		}
		if got := resp.Usage.CachedPromptTokens(); got != 8 {
			t.Errorf("expected 8 cached tokens, got %d", got)
		}
		if amount, currency, ok := resp.Usage.CallCost(); !ok || amount != 0.000012 || currency != "USD" {
			t.Errorf("cost = %v %q %v, want 0.000012 USD", amount, currency, ok)
		}
	})
}

// TestSendOnceTreatsAProviderErrorAsAFailure covers a gateway answering 200 because it did its job,
// with the failure only in the body. Read as a success, this would surface to the user as an empty
// reply.
func TestSendOnceTreatsAProviderErrorAsAFailure(t *testing.T) {
	body := `{"error":{"message":"The model does not exist","type":"invalid_request_error","code":"model_not_found"}}`

	_, resp, err := captureRequest(t, ctxWithSpan(t, "bad5326e2fca4bafbead818b13dc7111", "d271e004dacacb31"), body, 200)
	if err == nil {
		t.Fatal("a provider error returned with HTTP 200 was treated as a success")
	}
	if resp != nil {
		t.Errorf("expected no response alongside the error, got %+v", resp)
	}
	if !strings.Contains(err.Error(), "The model does not exist") {
		t.Errorf("the provider's message should reach the caller, got: %v", err)
	}
}

// TestSendOnceClassifiesNonJSONErrorBodies is the regression test for the DeepSeek failure.
//
// Gateways pass some provider errors through verbatim, and not every provider answers in JSON.
// DeepSeek rejects a bad credential with the bare string "Authentication Fails (governor)" and an
// HTTP 401. Parsing the body before checking the status turned that into a parse_error, which
// reported the wrong metric label and hid the real cause behind a misleading message.
func TestSendOnceClassifiesNonJSONErrorBodies(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		body     string
		wantKind ErrorKind
	}{
		{"deepseek auth failure", 401, "Authentication Fails (governor)", ErrorKindAuth},
		{"plain text forbidden", 403, "Forbidden", ErrorKindAuth},
		{"html error page", 502, "<html><body>Bad Gateway</body></html>", ErrorKindProviderError},
		{"empty body", 500, "", ErrorKindProviderError},
		{"plain text rate limit", 429, "rate limit exceeded", ErrorKindRateLimited},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := ctxWithSpan(t, "bad5326e2fca4bafbead818b13dc7111", "d271e004dacacb31")
			_, resp, err := captureRequest(t, ctx, tc.body, tc.status)

			if err == nil {
				t.Fatal("expected an error")
			}
			if resp != nil {
				t.Errorf("expected no response alongside the error")
			}

			// The classification is what reaches the metrics, and what decides whether a retry is
			// even attempted — an auth failure must not be retried three times
			if got := kindOf(t, ctx, tc.body, tc.status); got != tc.wantKind {
				t.Errorf("error kind = %q, want %q", got, tc.wantKind)
			}
		})
	}
}

// kindOf runs sendOnce and returns only the classification
func kindOf(t *testing.T, ctx context.Context, body string, status int) ErrorKind {
	t.Helper()

	useTestAPI()

	original := httpClient
	httpClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: status,
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     make(http.Header),
		}, nil
	})}
	t.Cleanup(func() { httpClient = original })

	_, kind, _ := sendOnce(ctx, "deepseek/deepseek-v4-pro", nil, []byte(`{}`), 1, testAttemptTimeout)
	return kind
}

// TestSendOnceSurfacesTheProviderMessage verifies the provider's own words reach the caller, since
// "Authentication Fails" identifies which side rejected the request where "HTTP 401" does not
func TestSendOnceSurfacesTheProviderMessage(t *testing.T) {
	ctx := ctxWithSpan(t, "bad5326e2fca4bafbead818b13dc7111", "d271e004dacacb31")

	_, _, err := captureRequest(t, ctx, "Authentication Fails (governor)", 401)
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "Authentication Fails (governor)") {
		t.Errorf("the provider's message should reach the caller, got: %v", err)
	}
}

// TestErrorMessageFromBodyTruncatesSafely verifies a large body cannot flood a log line, and that
// truncation never splits a multi-byte character
func TestErrorMessageFromBodyTruncatesSafely(t *testing.T) {
	if got := errorMessageFromBody([]byte("  Authentication Fails (governor)\n")); got != "Authentication Fails (governor)" {
		t.Errorf("expected the message to be trimmed, got %q", got)
	}
	if got := errorMessageFromBody(nil); got != "" {
		t.Errorf("expected an empty message for an empty body, got %q", got)
	}

	long := errorMessageFromBody([]byte(strings.Repeat("ä", 500)))
	if !utf8.ValidString(long) {
		t.Error("truncation split a multi-byte character")
	}
	if len([]rune(long)) > maxBodyMessageLength+3 {
		t.Errorf("message was not truncated: %d runes", len([]rune(long)))
	}
}

// TestSuccessfulStatusWithBadBodyIsStillAParseError verifies the parse error path survives: a 200
// carrying something unreadable is a genuine parse failure, not an upstream error
func TestSuccessfulStatusWithBadBodyIsStillAParseError(t *testing.T) {
	ctx := ctxWithSpan(t, "bad5326e2fca4bafbead818b13dc7111", "d271e004dacacb31")

	if got := kindOf(t, ctx, "this is not json", 200); got != ErrorKindParseError {
		t.Errorf("error kind = %q, want %q", got, ErrorKindParseError)
	}
}

// countRequests stands a fake API answering with the status in for the network, with no wait
// between attempts, and returns how many requests reach it
func countRequests(t *testing.T, status int) *int {
	t.Helper()

	useTestAPI()

	requests := 0
	original := httpClient
	httpClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		requests++
		return &http.Response{
			StatusCode: status,
			Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"the provider failed"}}`)),
			Header:     make(http.Header),
		}, nil
	})}
	t.Cleanup(func() { httpClient = original })

	// The waits between attempts are tested on their own, and here would only make the test slow
	originalWait := waitForRetry
	waitForRetry = func(context.Context, int) bool { return true }
	t.Cleanup(func() { waitForRetry = originalWait })

	return &requests
}

// TestSendChatRequestMakesTheAttemptsItIsGiven verifies a request is tried as many times as it says,
// and only after a failure that may pass: a request the provider rejected is never sent again
func TestSendChatRequestMakesTheAttemptsItIsGiven(t *testing.T) {
	for _, tt := range []struct {
		status, attempts, want int
	}{
		{http.StatusServiceUnavailable, 1, 1},
		{http.StatusServiceUnavailable, 2, 2},
		{http.StatusServiceUnavailable, 5, 5},
		{http.StatusBadRequest, 3, 1},
	} {
		requests := countRequests(t, tt.status)
		_, err := SendChatRequest(context.Background(), ChatRequest{
			Model: "openai/gpt-4o-mini", Timeout: time.Second, Attempts: tt.attempts,
		})
		if err == nil {
			t.Errorf("HTTP %d: the request succeeded, want it to fail", tt.status)
		}
		if *requests != tt.want {
			t.Errorf("HTTP %d with %d attempts: sent %d times, want %d", tt.status, tt.attempts, *requests, tt.want)
		}
	}
}

// TestSendChatRequestNeedsTimeoutAndAttempts verifies a request without them is refused rather than
// sent with limits nobody chose
func TestSendChatRequestNeedsTimeoutAndAttempts(t *testing.T) {
	requests := countRequests(t, http.StatusOK)
	for _, req := range []ChatRequest{
		{Model: "openai/gpt-4o-mini", Attempts: 3},
		{Model: "openai/gpt-4o-mini", Timeout: time.Minute},
	} {
		if _, err := SendChatRequest(context.Background(), req); err == nil {
			t.Errorf("a request with a timeout of %s and %d attempts was taken", req.Timeout, req.Attempts)
		}
	}
	if *requests != 0 {
		t.Errorf("%d requests were sent, want none", *requests)
	}
}
