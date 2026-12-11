package chat

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Scrin/siikabot/db"
	"github.com/Scrin/siikabot/llm"
)

// TestTruncateForReplayLeavesSmallResultsAlone verifies a result within the cap is replayed verbatim
func TestTruncateForReplayLeavesSmallResultsAlone(t *testing.T) {
	response := strings.Repeat("a", maxReplayedToolResponseBytes)

	if got := truncateForReplay(response, "web"); got != response {
		t.Error("a result at the cap should be replayed unchanged")
	}
}

// TestTruncateForReplayShortensLargeResults verifies an oversized result is cut and labelled, so a
// single web fetch cannot occupy a large share of the context window for the rest of its life
func TestTruncateForReplayShortensLargeResults(t *testing.T) {
	response := strings.Repeat("a", maxReplayedToolResponseBytes*3)

	got := truncateForReplay(response, "web")

	if len(got) >= len(response) {
		t.Errorf("expected the result to shrink, got %d bytes from %d", len(got), len(response))
	}
	if !strings.Contains(got, "truncated") {
		t.Errorf("expected the result to say it was truncated, got %q", got[len(got)-100:])
	}
	if !strings.Contains(got, "web") {
		t.Error("expected the marker to name the tool")
	}
}

// TestTruncateForReplayKeepsValidUTF8 verifies the cut lands on a rune boundary. Slicing bytes
// blindly would split a multi-byte character and produce invalid UTF-8, which the database layer
// then has to scrub.
func TestTruncateForReplayKeepsValidUTF8(t *testing.T) {
	// Three-byte runes, so the cap lands mid-character for at least one offset
	for _, filler := range []string{"€", "ä", "😀"} {
		response := strings.Repeat(filler, maxReplayedToolResponseBytes)

		got := truncateForReplay(response, "web")

		if !utf8.ValidString(got) {
			t.Errorf("truncating a string of %q produced invalid UTF-8", filler)
		}
	}
}

// TestReplayableToolResponseTruncatesUnexpiredResults verifies truncation and the expiry marker
// cooperate rather than one masking the other
func TestReplayableToolResponseTruncatesUnexpiredResults(t *testing.T) {
	now := time.Date(2026, 8, 7, 12, 0, 0, 0, time.UTC)
	future := now.Add(time.Hour)
	toolName := "web"
	large := strings.Repeat("a", maxReplayedToolResponseBytes*2)

	got := replayableToolResponse(db.ChatMessage{Message: large, ToolName: &toolName, Expiry: &future}, now)

	if !strings.Contains(got, "truncated") {
		t.Error("expected a large unexpired result to be truncated")
	}
	if strings.Contains(got, "expired") {
		t.Error("an unexpired result should not be marked expired")
	}
}

// TestReplayableToolResponseExpiryBeatsTruncation verifies an expired result becomes a marker rather
// than a truncated copy of stale data
func TestReplayableToolResponseExpiryBeatsTruncation(t *testing.T) {
	now := time.Date(2026, 8, 7, 12, 0, 0, 0, time.UTC)
	past := now.Add(-time.Hour)
	toolName := "web"
	large := strings.Repeat("a", maxReplayedToolResponseBytes*2)

	got := replayableToolResponse(db.ChatMessage{Message: large, ToolName: &toolName, Expiry: &past}, now)

	if !strings.Contains(got, "expired") {
		t.Error("expected an expired result to be replaced by the expiry marker")
	}
	if len(got) > 500 {
		t.Errorf("expected the expiry marker to replace the content entirely, got %d bytes", len(got))
	}
}

// TestPromptPrefixIsStableAcrossTurns is the B1 regression test, extended to several speakers.
// Providers cache the longest unchanging prefix of a request, so every element that varies between
// requests has to sit after every element that does not. The current time used to be in the system
// prompt's second sentence, which changed the prefix on every request. The speaker's memories used
// to be in the system prompt as well, so a change of speaker made the whole history miss the cache.
// The memories of everyone in the room are there now, which are the same whoever speaks.
func TestPromptPrefixIsStableAcrossTurns(t *testing.T) {
	room := testRoom("Siika HQ", alice, bob, botSelf)
	memories := []db.UserMemory{{ID: 1, UserID: alice.UserID, Memory: "likes tea"}}
	earlier := time.Date(2026, 8, 7, 11, 0, 0, 0, time.UTC)
	history := []db.ChatMessage{
		textMsg("user", "earlier question", earlier),
		textMsg("assistant", "earlier answer", earlier.Add(time.Minute)),
	}

	// Assembled the way buildInitialMessages does it, for a given speaker at a given time
	stable := 0
	buildPrompt := func(now time.Time, question string) []string {
		messages := []llm.Message{{Role: "system", Content: systemPrompt("Siikabot", room, nil, memories)}}
		processHistoryMessages(context.Background(), history, "low", now, &messages)
		stable = len(messages)
		messages = append(messages, llm.Message{Role: "system", Content: turnContext(now, "", nil)})

		prompt := make([]string, 0, len(messages)+1)
		for _, msg := range messages {
			content, _ := msg.Content.(string)
			prompt = append(prompt, msg.Role+":"+content)
		}
		return append(prompt, "user:"+question)
	}

	first := buildPrompt(time.Date(2026, 8, 7, 12, 0, 0, 0, time.UTC), "Alice's question")
	second := buildPrompt(time.Date(2026, 8, 7, 12, 30, 0, 0, time.UTC), "Bob's question")

	// Everything up to and including the history must match, so it can be served from cache
	if shared := sharedMessages(first, second); shared < stable {
		t.Errorf("only %d messages of prefix are stable across speakers, expected the system prompt and history's %d to be", shared, stable)
	}
	if strings.Contains(first[0], "as you answer this message") {
		t.Error("the volatile timestamp is back in the system prompt, which breaks prefix caching")
	}
	if !strings.Contains(first[0], "likes tea") {
		t.Error("the memories of the people in the room aren't in the system prompt, whoever speaks")
	}
}

// sharedMessages counts the messages at the start of two prompts that are the same
func sharedMessages[T comparable](a, b []T) int {
	shared := 0
	for shared < len(a) && shared < len(b) && a[shared] == b[shared] {
		shared++
	}
	return shared
}

// sentAs is each message of a request as it is sent to the model
func sentAs(t *testing.T, messages []llm.Message) []string {
	t.Helper()
	sent := make([]string, len(messages))
	for i, msg := range messages {
		encoded, err := json.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		sent[i] = string(encoded)
	}
	return sent
}

// lastRequestAndNext builds the last request of a turn in which Alice's question had a tool call
// answered with result, the way buildInitialMessages and processToolCalls send it, and the first
// request of the next turn, whose history holds that turn as it was stored
func lastRequestAndNext(t *testing.T, result string) ([]string, []string) {
	t.Helper()
	ctx := context.Background()
	system := systemPrompt("Siikabot", testRoom("Siika HQ", alice, bob, botSelf), nil, nil)
	earlier := time.Date(2026, 8, 7, 11, 0, 0, 0, time.UTC)
	history := []db.ChatMessage{
		textMsg("user", "earlier question", earlier),
		textMsg("assistant", "earlier answer", earlier.Add(time.Minute)),
	}

	question := aliceTurn("what's in the news?")
	question.Context = turnContext(earlier.Add(time.Hour), "", nil)
	call := llm.ToolCall{ID: "call-1", Type: "function", Function: llm.ToolFunction{Name: "get_news", Arguments: "{}"}}
	last := []llm.Message{{Role: "system", Content: system}}
	processHistoryMessages(ctx, history, "low", testNow, &last)
	last = append(last,
		llm.Message{Role: "system", Content: question.Context},
		llm.Message{Role: "user", Content: userContent(question, "low")},
		llm.Message{Role: "assistant", Content: "", ToolCalls: []llm.ToolCall{call}},
		llm.Message{Role: "tool", Content: result, ToolCallID: call.ID},
	)

	stored := append(slices.Clone(history),
		storedRow(question),
		callMsg(call.ID, call.Function.Name, call.Function.Arguments, earlier.Add(time.Hour)),
		responseMsg(call.ID, call.Function.Name, result, earlier.Add(time.Hour)),
		textMsg("assistant", "Here's the news.", earlier.Add(time.Hour)),
	)
	next := []llm.Message{{Role: "system", Content: system}}
	processHistoryMessages(ctx, stored, "low", testNow, &next)
	bobs := aliceTurn("and the weather?")
	bobs.UserID, bobs.SenderName = bob.UserID, "Bob"
	next = append(next,
		llm.Message{Role: "system", Content: turnContext(testNow, "", nil)},
		llm.Message{Role: "user", Content: userContent(bobs, "low")},
	)
	return sentAs(t, last), sentAs(t, next)
}

// Each request of a conversation begins with the last request of the turn before it, message for
// message, so the provider's cache can serve all of that turn: its question, the turn context it was
// shown with, and its tool calls and results. The turn context used to be left out of the history,
// which made each turn miss the cache from the question before it on.
func TestEachTurnBeginsWithThePrevious(t *testing.T) {
	last, next := lastRequestAndNext(t, "Fish prices fell.")

	if shared := sharedMessages(last, next); shared != len(last) {
		t.Errorf("the next turn's request shares %d of the previous turn's last request's %d messages; the first that differs:\n%s\n%s",
			shared, len(last), last[min(shared, len(last)-1)], next[min(shared, len(next)-1)])
	}
}

// A tool result too large to be replayed whole is replayed cut short, so the next turn's request stops
// matching there. Everything before it still matches.
func TestATurnStopsMatchingAtAResultCutShort(t *testing.T) {
	last, next := lastRequestAndNext(t, strings.Repeat("a", maxReplayedToolResponseBytes+1))

	if shared := sharedMessages(last, next); shared != len(last)-1 {
		t.Errorf("the next turn's request shares %d of the previous turn's last request's %d messages, want all but the result cut short",
			shared, len(last))
	}
}

// TestRequestImageDetail verifies "auto" is sent as an omitted field, which is what leaves the
// choice to the provider, while an explicit level is passed through as configured
func TestRequestImageDetail(t *testing.T) {
	for configured, want := range map[string]string{
		"low":  "low",
		"high": "high",
		"auto": "",
	} {
		if got := requestImageDetail(configured); got != want {
			t.Errorf("requestImageDetail(%q) = %q, want %q", configured, got, want)
		}
	}
}
