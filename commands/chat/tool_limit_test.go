package chat

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/siikabot/llm"
)

func TestAsksOnlyForTools(t *testing.T) {
	toolCall := llm.ToolCall{ID: "call_1", Type: "function",
		Function: llm.ToolFunction{Name: "web_search", Arguments: `{"query":"letsencrypt"}`}}

	tests := []struct {
		name      string
		content   any
		toolCalls []llm.ToolCall
		want      bool
	}{
		{"an answer", "It's sunny.", nil, false},
		{"no answer and no calls", "", nil, false},
		{"a tool call", "", []llm.ToolCall{toolCall}, true},
		{"a tool call with no content", nil, []llm.ToolCall{toolCall}, true},
		{"an answer with a tool call", "It's sunny.", []llm.ToolCall{toolCall}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := responseWith(tt.content)
			resp.Choices[0].Message.ToolCalls = tt.toolCalls
			if got := asksOnlyForTools(resp); got != tt.want {
				t.Errorf("asksOnlyForTools() = %v, want %v", got, tt.want)
			}
		})
	}
}

// The last request of a turn out of tool iterations still offers the tools, so the provider keeps
// parsing tool calls rather than passing them on as the answer, but doesn't let the model call them,
// and tells it why
func TestToolLimitRequest(t *testing.T) {
	tools := []llm.ToolDefinition{{Type: "function",
		Function: llm.FunctionSchema{Name: "web_search", Parameters: json.RawMessage(`{"type":"object"}`)}}}
	messages := make([]llm.Message, 2, 8)
	messages[0] = llm.Message{Role: "system", Content: "You are a bot."}
	messages[1] = llm.Message{Role: "tool", Content: "Results", ToolCallID: "call_1"}

	cfg := seededConfig()
	req := toolLimitRequest(cfg, messages, tools, map[string]string{"iteration": "5"})

	if req.Model != cfg.Model || req.Timeout != 45*time.Second || req.Attempts != 3 {
		t.Errorf("the request is for %s with %s and %d attempts, want the turn's model and limits",
			req.Model, req.Timeout, req.Attempts)
	}
	if len(req.Tools) != 1 {
		t.Errorf("the request offers %d tools, want the turn's tools", len(req.Tools))
	}
	if req.ToolChoice != "none" {
		t.Errorf("tool_choice = %q, want none", req.ToolChoice)
	}
	if req.MaxTokens == nil || *req.MaxTokens != 2048 {
		t.Errorf("max_tokens = %v, want 2048", req.MaxTokens)
	}

	if len(req.Messages) != 3 {
		t.Fatalf("the request has %d messages, want the turn's two and the notice", len(req.Messages))
	}
	if last := req.Messages[2]; last.Role != "system" || last.Content != toolLimitNotice {
		t.Errorf("the last message is %+v, want the tool limit notice", last)
	}

	// The turn's own messages are left as they were, even with room to append in place
	if extended := messages[:3]; extended[2].Content != nil {
		t.Errorf("the turn's messages were written to: %+v", extended[2])
	}
}

// A round runs no more calls than it and the turn may, and of the rest only the first is shown to the
// model, with a response that speaks for all of them
func TestLimitToolCalls(t *testing.T) {
	tests := []struct {
		name                   string
		calls, left            int
		wantRun, wantShown     int
		wantRefused            int
		wantResponse, dontWant string
	}{
		{"a few", 3, maxToolCallsPerTurn, 3, 3, 0, "", ""},
		{"as many as a round runs", maxToolCallsPerRound, maxToolCallsPerTurn, maxToolCallsPerRound, maxToolCallsPerRound, 0, "", ""},
		{"one too many", maxToolCallsPerRound + 1, maxToolCallsPerTurn, maxToolCallsPerRound, maxToolCallsPerRound + 1, 1,
			"This call wasn't run: ", "calls you made after it"},
		{"one for every day of a year", 365, maxToolCallsPerTurn, maxToolCallsPerRound, maxToolCallsPerRound + 1,
			365 - maxToolCallsPerRound, fmt.Sprintf("nor were the %d calls you made after it", 364-maxToolCallsPerRound), ""},
		{"as many as the turn has left", 2, 2, 2, 2, 0, "", ""},
		{"more than the turn has left", 5, 2, 2, 3, 3, "nor were the 2 calls you made after it", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := make([]llm.ToolCall, tt.calls)
			for i := range calls {
				calls[i] = llm.ToolCall{ID: fmt.Sprintf("call_%d", i), Type: "function", Function: llm.ToolFunction{Name: "get_time"}}
			}

			limited := limitToolCalls(calls, tt.left)
			if len(limited.run) != tt.wantRun || len(limited.shown) != tt.wantShown || limited.refused != tt.wantRefused {
				t.Fatalf("%d calls are run, %d shown and %d refused, want %d, %d and %d",
					len(limited.run), len(limited.shown), limited.refused, tt.wantRun, tt.wantShown, tt.wantRefused)
			}

			// Every call that is shown has exactly one response: its own, or the refusal
			refusals := limited.refusals()
			if len(limited.run)+len(refusals) != len(limited.shown) {
				t.Fatalf("%d calls are run and %d refused with a response, but %d are shown", len(limited.run), len(refusals), len(limited.shown))
			}
			if tt.wantRefused == 0 {
				return
			}
			if want := fmt.Sprintf("call_%d", tt.wantRun); refusals[0].ToolCallID != want {
				t.Errorf("the refusal answers %s, want the first call that wasn't run, %s", refusals[0].ToolCallID, want)
			}
			if !strings.Contains(refusals[0].Response, tt.wantResponse) {
				t.Errorf("the refusal is %q, want it to contain %q", refusals[0].Response, tt.wantResponse)
			}
			if tt.dontWant != "" && strings.Contains(refusals[0].Response, tt.dontWant) {
				t.Errorf("the refusal is %q, which speaks of calls there weren't", refusals[0].Response)
			}
		})
	}
}

// What a turn has left goes down with every call it runs, never below none
func TestToolCallsLeft(t *testing.T) {
	stats := &turnStats{}
	round := make([]llm.ToolCall, maxToolCallsPerRound)
	for ran := 0; ran < maxToolCallsPerTurn; ran += len(round) {
		if got, want := stats.toolCallsLeft(), maxToolCallsPerTurn-ran; got != want {
			t.Fatalf("after %d calls, %d are left, want %d", ran, got, want)
		}
		stats.recordToolExecution(round, nil, 0)
	}
	if got := stats.toolCallsLeft(); got != 0 {
		t.Errorf("after all of the turn's calls, %d are left", got)
	}
}
