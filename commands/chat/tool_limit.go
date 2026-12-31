package chat

import (
	"fmt"
	"slices"
	"strings"

	"github.com/Scrin/siikabot/db"
	"github.com/Scrin/siikabot/llm"
)

// How many tool calls the bot runs, however many the model asks for. max_tool_iterations limits only the
// rounds, and a single response can ask for hundreds of calls, such as a reminder for every day of a year.
// Each call may post to the room, fetch a page or fill the prompt of the next request, and the messages it
// posts wait in the one queue that every room's messages go out through.
//
// They're generous enough that a turn looking things up doesn't meet them. A round's calls all run at
// once, so its limit is also how many of a turn's calls ever do.
const (
	maxToolCallsPerRound = 16
	maxToolCallsPerTurn  = 64
)

// limitedToolCalls is a round of tool calls held to the limits
type limitedToolCalls struct {
	// run are the calls to run
	run []llm.ToolCall
	// shown are the calls that go in the messages and the history: those that are run and, when some
	// aren't, the first of the rest, whose response tells the model about all of them. Every call shown
	// needs a response, so showing hundreds would cost more than running a few.
	shown []llm.ToolCall
	// refused is how many calls aren't run
	refused int
}

// limitToolCalls holds the calls the model asked for in one round to the limits, where left is how many
// more the turn may run. The first ones are run.
func limitToolCalls(calls []llm.ToolCall, left int) limitedToolCalls {
	allowed := min(maxToolCallsPerRound, left)
	if len(calls) <= allowed {
		return limitedToolCalls{run: calls, shown: calls}
	}
	return limitedToolCalls{
		run:     calls[:allowed],
		shown:   calls[:allowed+1],
		refused: len(calls) - allowed,
	}
}

// refusals is the response to the call that is shown without having been run, if there is one
func (c limitedToolCalls) refusals() []llm.ToolResponse {
	if c.refused == 0 {
		return nil
	}
	first := c.shown[len(c.shown)-1]
	others := ""
	if c.refused > 1 {
		others = fmt.Sprintf(", nor were the %d calls you made after it, which are left out here", c.refused-1)
	}
	return []llm.ToolResponse{{
		ToolCallID: first.ID,
		Tool:       first.Function.Name,
		Response: fmt.Sprintf("This call wasn't run%s: at most %d tool calls are run in one round, and %d in one turn. "+
			"The calls before it were run. If you need more to answer, make the calls that matter most in the next round. "+
			"If you were doing something many times over, stop, and tell the person what was done and what wasn't.",
			others, maxToolCallsPerRound, maxToolCallsPerTurn),
	}}
}

// toolLimitNotice tells the model that the turn has used up its tool iterations or its tool calls, in
// the last request of such a turn. Without it the model only finds out from tool_choice, which not every
// provider honours, and goes on asking for tools the turn will never run.
//
// It goes in a system message of its own rather than in a tool result: tool results hold text from
// the web, which the model is told never to take instructions from.
const toolLimitNotice = "You have used up the tool calls this turn allows, so no more tools can be called. " +
	"Answer now from what you have found so far, and say what you could not find out."

// toolLimitRequest is the last request of a turn that has used up its tool iterations or its tool calls,
// under the same limits as the rest of the turn's requests.
//
// It still offers the tools, with tool_choice none. Leaving them out used to make the model write
// its tool calls as text, which was then posted to the room as the answer: without tools in the
// request, the provider neither tells the model about them nor parses the calls it makes. Offering
// them also keeps the request on the same cached prefix as the rest of the turn.
func toolLimitRequest(cfg db.ChatConfig, messages []llm.Message, tools []llm.ToolDefinition, labels map[string]string) llm.ChatRequest {
	req := chatRequest(cfg, append(slices.Clip(messages), llm.Message{Role: "system", Content: toolLimitNotice}),
		tools, labels)
	req.ToolChoice = "none"
	return req
}

// asksOnlyForTools says whether a response is nothing but tool calls, with no answer written
// alongside them
func asksOnlyForTools(resp *llm.ChatResponse) bool {
	message := resp.Choices[0].Message
	text, _ := message.Content.(string)
	return len(message.ToolCalls) > 0 && strings.TrimSpace(text) == ""
}
