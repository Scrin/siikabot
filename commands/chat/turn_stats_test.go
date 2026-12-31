package chat

import (
	"slices"
	"testing"
	"time"

	"github.com/Scrin/siikabot/db"
	"github.com/Scrin/siikabot/llm"
)

func TestTurnStatsAccumulatesAcrossIterations(t *testing.T) {
	stats := &turnStats{outcome: "ok"}

	resp := func(prompt, completion, cached int) *llm.ChatResponse {
		return &llm.ChatResponse{Usage: &llm.Usage{
			PromptTokens:        prompt,
			CompletionTokens:    completion,
			PromptTokensDetails: &llm.PromptTokensDetails{CachedTokens: cached},
		}}
	}

	stats.recordModelCall(resp(1000, 50, 800), 2*time.Second)
	stats.recordModelCall(resp(1200, 30, 1100), 3*time.Second)

	if stats.promptTokens != 2200 {
		t.Errorf("expected 2200 prompt tokens, got %d", stats.promptTokens)
	}
	if stats.completionTokens != 80 {
		t.Errorf("expected 80 completion tokens, got %d", stats.completionTokens)
	}
	if stats.cachedTokens != 1900 {
		t.Errorf("expected 1900 cached tokens, got %d", stats.cachedTokens)
	}
	if stats.modelDuration != 5*time.Second {
		t.Errorf("expected 5s of model time, got %s", stats.modelDuration)
	}
}

// TestTurnStatsToleratesMissingUsage covers a failed call, where there is a duration to record but
// no response to read usage from
func TestTurnStatsToleratesMissingUsage(t *testing.T) {
	stats := &turnStats{}

	stats.recordModelCall(nil, time.Second)
	stats.recordModelCall(&llm.ChatResponse{}, time.Second)

	if stats.promptTokens != 0 {
		t.Errorf("expected no tokens recorded, got %d", stats.promptTokens)
	}
	if stats.modelDuration != 2*time.Second {
		t.Errorf("expected the duration to still be recorded, got %s", stats.modelDuration)
	}
}

// costed is a response whose usage reports the cost, in the currency when one is given
func costed(amount float64, currency string) *llm.ChatResponse {
	return &llm.ChatResponse{Usage: &llm.Usage{PromptTokens: 10, Cost: &amount, CostCurrency: currency}}
}

// TestTurnStatsAddsUpTheCost verifies a turn's cost is the sum of its calls' costs, and is known only
// when every call that answered reported one, in one currency: an unreported cost is unknown, and
// costs in two currencies don't add up
func TestTurnStatsAddsUpTheCost(t *testing.T) {
	for _, tt := range []struct {
		name         string
		calls        []*llm.ChatResponse
		wantKnown    bool
		wantAmount   float64
		wantCurrency string
	}{
		{"every call priced", []*llm.ChatResponse{costed(0.25, "USD"), costed(0.5, "")}, true, 0.75, "USD"},
		{"a failed call adds nothing", []*llm.ChatResponse{costed(0.25, "EUR"), nil}, true, 0.25, "EUR"},
		{"free is a known cost", []*llm.ChatResponse{costed(0, "USD")}, true, 0, "USD"},
		{"one call unpriced", []*llm.ChatResponse{costed(0.25, "USD"), {Usage: &llm.Usage{}}}, false, 0, ""},
		{"one call without usage", []*llm.ChatResponse{costed(0.25, "USD"), {}}, false, 0, ""},
		{"two currencies", []*llm.ChatResponse{costed(0.25, "USD"), costed(0.25, "EUR")}, false, 0, ""},
		{"no costs reported at all", []*llm.ChatResponse{{Usage: &llm.Usage{}}}, false, 0, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stats := &turnStats{}
			for _, call := range tt.calls {
				stats.recordModelCall(call, time.Second)
			}

			if got := stats.cost.known(); got != tt.wantKnown {
				t.Fatalf("known() = %v, want %v", got, tt.wantKnown)
			}
			attributes := stats.cost.spanAttributes("siikabot.chat")
			if !tt.wantKnown {
				if len(attributes) != 0 {
					t.Errorf("an unknown cost went on the span as %v", attributes)
				}
				return
			}
			if stats.cost.amount != tt.wantAmount || stats.cost.currency != tt.wantCurrency {
				t.Errorf("cost = %v %s, want %v %s", stats.cost.amount, stats.cost.currency, tt.wantAmount, tt.wantCurrency)
			}
			if len(attributes) != 2 || attributes[0].Value.AsFloat64() != tt.wantAmount ||
				attributes[1].Value.AsString() != tt.wantCurrency {
				t.Errorf("span attributes = %v", attributes)
			}
		})
	}
}

func TestTurnStatsRecordsToolExecution(t *testing.T) {
	stats := &turnStats{}

	stats.recordToolExecution([]llm.ToolCall{
		{Function: llm.ToolFunction{Name: "get_weather"}},
		{Function: llm.ToolFunction{Name: "get_time"}},
	}, []llm.ToolResponse{{Tool: "get_weather"}, {Tool: "get_time", Failed: true}}, 4*time.Second)
	stats.recordToolExecution([]llm.ToolCall{
		{Function: llm.ToolFunction{Name: "web_search"}},
	}, []llm.ToolResponse{{Tool: llm.UnknownTool, Failed: true}}, time.Second)

	if stats.toolDuration != 5*time.Second {
		t.Errorf("expected 5s of tool time, got %s", stats.toolDuration)
	}
	if len(stats.toolsCalled) != 3 {
		t.Errorf("expected 3 tools recorded, got %v", stats.toolsCalled)
	}
	if want := []string{"get_weather", "get_time", llm.UnknownTool}; !slices.Equal(stats.toolsRun, want) {
		t.Errorf("the tools run are %v, want %v", stats.toolsRun, want)
	}
	if want := []string{"get_time", llm.UnknownTool}; !slices.Equal(stats.toolsFailed, want) {
		t.Errorf("the tools that failed are %v, want %v", stats.toolsFailed, want)
	}
}

func TestTurnStatsCacheHitRate(t *testing.T) {
	empty := &turnStats{}
	if got := empty.cacheHitRate(); got != 0 {
		t.Errorf("expected 0 for a turn with no prompt tokens, got %v", got)
	}

	stats := &turnStats{promptTokens: 1000, cachedTokens: 750}
	if got := stats.cacheHitRate(); got != 0.75 {
		t.Errorf("expected 0.75, got %v", got)
	}
}

// TestEstimateToolDefinitionTokens verifies the tool payload is measured, since it is re-sent on
// every call of every turn and is the reason the composition breakdown exists
func TestEstimateToolDefinitionTokens(t *testing.T) {
	if got := estimateToolDefinitionTokens(nil); got != 0 {
		t.Errorf("expected 0 for no tools, got %d", got)
	}

	tools := []llm.ToolDefinition{
		{Function: llm.FunctionSchema{
			Name:        "get_weather",
			Description: "Get the weather for a location",
			Parameters:  []byte(`{"type":"object","properties":{"location":{"type":"string"}}}`),
		}},
	}

	single := estimateToolDefinitionTokens(tools)
	if single <= 0 {
		t.Fatalf("expected a positive estimate, got %d", single)
	}
	if double := estimateToolDefinitionTokens(append(tools, tools[0])); double <= single {
		t.Errorf("expected two tools to estimate higher than one, got %d and %d", double, single)
	}
}

// TestPromptCompositionTotalIncludesTools is the regression test for a drift metric that read as
// though the estimator were three times too low.
//
// The estimate was built from the messages alone while the provider counts tool definitions in
// prompt_tokens too, so the two sides were measuring different things. The numbers below are from a
// real turn: 132 system, 469 history, 11 current, 2275 tools, against 2189 reported prompt tokens.
func TestPromptCompositionTotalIncludesTools(t *testing.T) {
	composition := promptComposition{system: 132, history: 469, current: 11, tools: 2275}

	messagesOnly := composition.system + composition.history + composition.current
	if got := composition.total(); got != messagesOnly+composition.tools {
		t.Fatalf("total() = %d, want %d", got, messagesOnly+composition.tools)
	}

	const reportedPromptTokens = 2189

	// What the metric used to compare: messages only against a full-prompt actual
	brokenRatio := float64(reportedPromptTokens) / float64(messagesOnly)
	if brokenRatio < 3 {
		t.Fatalf("expected the messages-only comparison to be wildly off, got %.2f", brokenRatio)
	}

	// What it compares now. The estimator is not perfect, but it has to be in the right region for
	// the ratio to say anything useful about the divisor.
	ratio := float64(reportedPromptTokens) / float64(composition.total())
	if ratio < 0.5 || ratio > 2 {
		t.Errorf("drift ratio %.2f is outside the range where it can inform the estimate", ratio)
	}
}

// TestPromptCompositionCoversEveryPart guards the property total() depends on: the buckets are
// exhaustive. A part of the prompt counted in none of them would silently understate the estimate.
func TestPromptCompositionCoversEveryPart(t *testing.T) {
	empty := promptComposition{}
	if got := empty.total(); got != 0 {
		t.Errorf("expected an empty composition to total 0, got %d", got)
	}

	// Each field has to move the total, or it is not being counted
	for _, tc := range []struct {
		name        string
		composition promptComposition
	}{
		{"system", promptComposition{system: 100}},
		{"tools", promptComposition{tools: 100}},
		{"history", promptComposition{history: 100}},
		{"current", promptComposition{current: 100}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.composition.total(); got != 100 {
				t.Errorf("%s is not counted in the total: got %d", tc.name, got)
			}
		})
	}
}

// What is stored of the costs is the sum of the ones that add up, and how many calls aren't in it
func TestCostsInTheUsageRecord(t *testing.T) {
	for _, tt := range []struct {
		name         string
		calls        []*llm.ChatResponse
		wantCost     float64
		wantCurrency string
		wantUnpriced int
		wantFailed   int
	}{
		{"every call priced", []*llm.ChatResponse{costed(0.25, "EUR"), costed(0.5, "EUR")}, 0.75, "EUR", 0, 0},
		{"free", []*llm.ChatResponse{costed(0, "USD")}, 0, "USD", 0, 0},
		{"partly priced", []*llm.ChatResponse{costed(0.25, "USD"), {}}, 0.25, "USD", 1, 0},
		{"a failed call", []*llm.ChatResponse{costed(0.25, "USD"), nil}, 0.25, "USD", 0, 1},
		{"no costs", []*llm.ChatResponse{{}, {}}, 0, "", 2, 0},
		{"two currencies", []*llm.ChatResponse{costed(0.25, "USD"), costed(0.25, "EUR")}, 0, "", 2, 0},
		{"no calls", nil, 0, "", 0, 0},
	} {
		stats := &turnStats{}
		for _, call := range tt.calls {
			stats.recordModelCall(call, time.Second)
		}
		var usage db.ChatUsage
		stats.cost.addTo(&usage)

		if tt.wantCurrency == "" {
			if usage.Cost != nil || usage.CostCurrency != nil {
				t.Errorf("%s: an unknown cost is stored as %v", tt.name, *usage.Cost)
			}
		} else if usage.Cost == nil || usage.CostCurrency == nil || *usage.Cost != tt.wantCost || *usage.CostCurrency != tt.wantCurrency {
			t.Errorf("%s: stored as %+v, want %v %s", tt.name, usage, tt.wantCost, tt.wantCurrency)
		}
		if usage.UnpricedCalls != tt.wantUnpriced || stats.failedModelCalls != tt.wantFailed || stats.modelCalls != len(tt.calls) {
			t.Errorf("%s: %d unpriced, %d failed of %d calls", tt.name, usage.UnpricedCalls, stats.failedModelCalls, stats.modelCalls)
		}
	}
}
