package llm

import (
	"encoding/json"
	"testing"
)

// The breakdown of the tokens is read where the API gives one, and is 0 where it doesn't
func TestUsageBreakdown(t *testing.T) {
	for body, want := range map[string][3]int{
		`{"prompt_tokens":10,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":4,"cache_write_tokens":3},"completion_tokens_details":{"reasoning_tokens":2}}`: {4, 3, 2},
		`{"prompt_tokens":10,"completion_tokens":5,"prompt_tokens_details":null,"completion_tokens_details":{"reasoning_tokens":null}}`:                                    {0, 0, 0},
		`{"prompt_tokens":10,"completion_tokens":5}`: {0, 0, 0},
		`null`: {0, 0, 0},
	} {
		var usage *Usage
		if err := json.Unmarshal([]byte(body), &usage); err != nil {
			t.Fatal(err)
		}
		if got := [3]int{usage.CachedPromptTokens(), usage.CacheWriteTokens(), usage.ReasoningTokens()}; got != want {
			t.Errorf("%s: cached, written and reasoning tokens = %v, want %v", body, got, want)
		}
	}
}
