package chat

import (
	"context"
	"strconv"
	"time"

	"github.com/Scrin/siikabot/db"
	"github.com/Scrin/siikabot/llm"
	"github.com/Scrin/siikabot/metrics"
	"github.com/Scrin/siikabot/tracing"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// Phase names for the turn duration breakdown
const (
	phaseModel  = "model"
	phaseTools  = "tools"
	phaseImages = "images"
)

// Prompt component names for the composition breakdown
const (
	componentSystem  = "system"
	componentTools   = "tools"
	componentHistory = "history"
	componentCurrent = "current"
)

// outcomeSilent is a turn that ended without an answer because none was needed: the model stayed
// silent on a reply that didn't call for one. Unlike every other outcome but "ok", it isn't a
// failure.
const outcomeSilent = "silent"

// turnStats accumulates what happened during a single chat turn.
//
// A turn can span several API calls and several rounds of tool execution, and until now the only
// record of it was a scattering of debug lines. Collecting it in one place lets a turn be summarised
// in a single log entry and its time attributed between the model, the tools and its images.
type turnStats struct {
	iterations    int
	modelDuration time.Duration
	toolDuration  time.Duration
	// imageDuration is the time spent getting the trigger's images ready for the model: downloading
	// and preparing them
	imageDuration time.Duration
	// turnImages are how many images the trigger showed the model, its own and those of the messages
	// it refers to, and historyImages how many the replayed history showed
	turnImages    int
	historyImages int
	// roomMemories is how many of the bot's memories of the room the system prompt held, userMemories how
	// many of the memories the people in it asked for, and noticedMemories how many it formed about them on
	// its own
	roomMemories     int
	userMemories     int
	noticedMemories  int
	promptTokens     int
	completionTokens int
	cachedTokens     int
	cacheWriteTokens int
	reasoningTokens  int
	cost             costTotal
	// modelCalls is how many calls to the model there were, and failedModelCalls how many of them gave no
	// response in any of their attempts
	modelCalls       int
	failedModelCalls int
	// toolsCalled is the tools the model called within the limits on tool calls, by the names it gave
	toolsCalled []string
	// toolCallsRefused is how many calls weren't run because they were over those limits
	toolCallsRefused int
	// toolsRun and toolsFailed are the tool of each call that was run, and of each that failed
	toolsRun    []string
	toolsFailed []string
	// answerCharacters is how long the answer was
	answerCharacters int
	outcome          string
}

// recordModelCall adds the cost and duration of one API call to the turn
func (s *turnStats) recordModelCall(resp *llm.ChatResponse, elapsed time.Duration) {
	s.modelDuration += elapsed
	s.modelCalls++
	if resp == nil {
		s.failedModelCalls++
		return
	}
	s.cost.add(resp.Usage)
	if resp.Usage == nil {
		return
	}
	s.promptTokens += resp.Usage.PromptTokens
	s.completionTokens += resp.Usage.CompletionTokens
	s.cachedTokens += resp.Usage.CachedPromptTokens()
	s.cacheWriteTokens += resp.Usage.CacheWriteTokens()
	s.reasoningTokens += resp.Usage.ReasoningTokens()
}

// costTotal adds up what the model calls of a turn or a pass cost, as the API reported it in each
// response. The total is known only when every call that answered reported its cost, all in one
// currency: a call without one has an unknown cost, never a cost of 0.
type costTotal struct {
	amount   float64
	currency string
	// priced is how many calls reported their cost, and unpriced how many answered without one
	priced   int
	unpriced int
	// mixed is whether the calls reported their costs in more than one currency, which don't add up
	mixed bool
}

// add adds a call's cost, from the usage of its response
func (c *costTotal) add(usage *llm.Usage) {
	amount, currency, ok := usage.CallCost()
	if !ok {
		c.unpriced++
		return
	}
	if c.priced > 0 && currency != c.currency {
		c.mixed = true
	}
	c.amount += amount
	c.currency = currency
	c.priced++
}

// known reports whether the total is what the calls cost
func (c costTotal) known() bool {
	return c.priced > 0 && c.unpriced == 0 && !c.mixed
}

// addTo puts the costs in a usage record: the sum of those reported, and how many calls answered without a cost
// that's in it. Costs in more than one currency have no sum, so none of those calls is in it.
func (c costTotal) addTo(usage *db.ChatUsage) {
	if c.priced == 0 || c.mixed {
		usage.UnpricedCalls = c.priced + c.unpriced
		return
	}
	usage.Cost, usage.CostCurrency, usage.UnpricedCalls = &c.amount, &c.currency, c.unpriced
}

// logTo adds the total to a log entry when it's known. When some calls reported a cost but the total
// still isn't known, it says why. An API that reports no costs at all adds nothing.
func (c costTotal) logTo(event *zerolog.Event) *zerolog.Event {
	switch {
	case c.known():
		return event.Float64("cost", c.amount).Str("cost_currency", c.currency)
	case c.mixed:
		return event.Str("cost_unknown", "mixed_currencies")
	case c.priced > 0:
		return event.Str("cost_unknown", "partly_reported")
	}
	return event
}

// spanAttributes are the total as attributes under the prefix, none when it isn't known
func (c costTotal) spanAttributes(prefix string) []attribute.KeyValue {
	if !c.known() {
		return nil
	}
	return []attribute.KeyValue{
		attribute.Float64(prefix+".cost", c.amount),
		attribute.String(prefix+".cost_currency", c.currency),
	}
}

// recordToolExecution adds a round of tool execution to the turn
func (s *turnStats) recordToolExecution(toolCalls []llm.ToolCall, responses []llm.ToolResponse, elapsed time.Duration) {
	s.toolDuration += elapsed
	for _, call := range toolCalls {
		s.toolsCalled = append(s.toolsCalled, call.Function.Name)
	}
	for _, response := range responses {
		s.toolsRun = append(s.toolsRun, response.Tool)
		if response.Failed {
			s.toolsFailed = append(s.toolsFailed, response.Tool)
		}
	}
}

// toolCallsLeft is how many more tool calls the turn may run
func (s *turnStats) toolCallsLeft() int {
	return max(maxToolCallsPerTurn-len(s.toolsCalled), 0)
}

// cacheHitRate returns the share of prompt tokens served from the provider's cache
func (s *turnStats) cacheHitRate() float64 {
	if s.promptTokens == 0 {
		return 0
	}
	return float64(s.cachedTokens) / float64(s.promptTokens)
}

// finish records everything a completed turn produced: the phase metrics, the per-room usage row,
// and the single summary log entry.
//
// Unlike the metrics, neither the database nor the logs are publicly readable, so these are the
// places where a turn can be tied back to the room and user it belonged to.
func (s *turnStats) finish(ctx context.Context, roomID, sender, model string, totalDuration time.Duration) {
	metrics.RecordChatTurnPhase(model, phaseModel, s.modelDuration.Seconds())
	metrics.RecordChatTurnPhase(model, phaseTools, s.toolDuration.Seconds())
	metrics.RecordChatTurnPhase(model, phaseImages, s.imageDuration.Seconds())

	// Written on a context that outlives a cancelled turn: a turn that timed out is precisely the
	// one whose cost is worth recording
	persistCtx, cancel := persistContext(ctx)
	defer cancel()

	usage := db.ChatUsage{
		Kind:               db.UsageTurn,
		RoomID:             roomID,
		UserID:             sender,
		Model:              model,
		PromptTokens:       s.promptTokens,
		CompletionTokens:   s.completionTokens,
		CachedPromptTokens: s.cachedTokens,
		CacheWriteTokens:   s.cacheWriteTokens,
		ReasoningTokens:    s.reasoningTokens,
		ToolIterations:     s.iterations,
		ModelCalls:         s.modelCalls,
		FailedModelCalls:   s.failedModelCalls,
		ToolsCalled:        s.toolsRun,
		ToolsFailed:        s.toolsFailed,
		Images:             s.turnImages,
		AnswerCharacters:   s.answerCharacters,
		DurationMS:         int(totalDuration.Milliseconds()),
		ModelDurationMS:    int(s.modelDuration.Milliseconds()),
		ToolDurationMS:     int(s.toolDuration.Milliseconds()),
		Outcome:            s.outcome,
	}
	s.cost.addTo(&usage)
	if err := db.SaveChatUsage(persistCtx, usage); err != nil {
		// Already logged. Accounting is best-effort and must never fail a turn.
		_ = err
	}

	s.cost.logTo(log.Info().Ctx(ctx)).
		Str("room_id", roomID).
		Str("sender", sender).
		Str("model", model).
		Str("outcome", s.outcome).
		Int("tool_iterations", s.iterations).
		Strs("tools_called", s.toolsCalled).
		Int("refused_tool_calls", s.toolCallsRefused).
		Int("turn_image_count", s.turnImages).
		Int("history_image_count", s.historyImages).
		Int("room_memory_count", s.roomMemories).
		Int("user_memory_count", s.userMemories).
		Int("noticed_memory_count", s.noticedMemories).
		Int("prompt_tokens", s.promptTokens).
		Int("completion_tokens", s.completionTokens).
		Int("cached_prompt_tokens", s.cachedTokens).
		Float64("cache_hit_rate", s.cacheHitRate()).
		Float64("model_duration_sec", s.modelDuration.Seconds()).
		Float64("tool_duration_sec", s.toolDuration.Seconds()).
		Float64("image_duration_sec", s.imageDuration.Seconds()).
		Float64("total_duration_sec", totalDuration.Seconds()).
		Msg("Chat turn completed")
}

// promptComposition is the estimated token cost of each part of a built prompt.
//
// The parts are exhaustive by construction: system covers the system prompt, history the replayed
// window with its images, current everything added for this turn (the timestamp, any reply context,
// the user's message and its images), and tools the definitions sent alongside. They therefore sum
// to the whole prompt, which is what makes total comparable against the token count the API reports.
type promptComposition struct {
	system  int
	tools   int
	history int
	current int
}

// total is the estimated size of the entire prompt.
//
// Tool definitions have to be included: they are a field of the request rather than a message, but
// the provider counts them in prompt_tokens all the same. Leaving them out was what made the drift
// ratio read as though the estimate were three times too low.
func (c promptComposition) total() int {
	return c.system + c.tools + c.history + c.current
}

// record reports the composition, so trimming effort can be aimed at whichever part actually
// dominates rather than at whichever part is easiest to shrink
func (c promptComposition) record(ctx context.Context) {
	metrics.RecordChatPromptComponent(componentSystem, c.system)
	metrics.RecordChatPromptComponent(componentTools, c.tools)
	metrics.RecordChatPromptComponent(componentHistory, c.history)
	metrics.RecordChatPromptComponent(componentCurrent, c.current)

	log.Debug().Ctx(ctx).
		Int("system_tokens", c.system).
		Int("tools_tokens", c.tools).
		Int("history_tokens", c.history).
		Int("current_tokens", c.current).
		Msg("Prompt composition")
}

// estimateToolDefinitionTokens approximates the cost of the tool definitions sent with a request.
// They are re-sent on every call of every turn, so they are worth measuring separately.
func estimateToolDefinitionTokens(tools []llm.ToolDefinition) int {
	total := 0
	for _, tool := range tools {
		total += estimateTokens(tool.Function.Name)
		total += estimateTokens(tool.Function.Description)
		total += estimateTokens(string(tool.Function.Parameters))
	}
	return total
}

// recordOnSpan copies the turn's totals onto its span, so a trace answers the same questions the
// summary log line does without needing the log
func (s *turnStats) recordOnSpan(span trace.Span) {
	span.SetAttributes(
		attribute.String("siikabot.chat.outcome", s.outcome),
		attribute.Int("siikabot.chat.tool_iterations", s.iterations),
		attribute.StringSlice("siikabot.chat.tools_called", s.toolsCalled),
		attribute.Int("siikabot.chat.refused_tool_call_count", s.toolCallsRefused),
		attribute.Int("siikabot.chat.prompt_tokens", s.promptTokens),
		attribute.Int("siikabot.chat.completion_tokens", s.completionTokens),
		attribute.Int("siikabot.chat.cached_prompt_tokens", s.cachedTokens),
		attribute.Int("siikabot.chat.room_memory_count", s.roomMemories),
		attribute.Int("siikabot.chat.user_memory_count", s.userMemories),
		attribute.Int("siikabot.chat.noticed_memory_count", s.noticedMemories),
		attribute.Float64("siikabot.chat.cache_hit_rate", s.cacheHitRate()),
	)
	span.SetAttributes(s.cost.spanAttributes("siikabot.chat")...)
	if s.outcome != "ok" && s.outcome != outcomeSilent {
		span.SetStatus(codes.Error, s.outcome)
	}
}

// requestLabels say what a turn's model request is for: its room, its sender, and which of the turn's
// calls it is. They're never sent, only handed to the end-to-end tests' stand-in for the model, which
// scripts the model per room (llm.ChatRequest.Labels).
func requestLabels(roomID, sender string, iteration int) map[string]string {
	return map[string]string{
		"room_id":   roomID,
		"user_id":   sender,
		"iteration": strconv.Itoa(iteration),
	}
}

// failureDebugData is the debug blob attached to a failure reply: what failed, the trace to find
// the turn by, and the configuration the turn ran on, which says what limit it ran into if it ran
// into one.
//
// Failures previously carried none at all, which meant the one reply you would most want to
// investigate was the only one with no trace id attached to it.
func failureDebugData(ctx context.Context, model, outcome string, cfg db.ChatConfig) map[string]any {
	debugData := map[string]any{
		"model":   model,
		"outcome": outcome,
	}
	if traceID := tracing.TraceID(ctx); traceID != "" {
		debugData["trace_id"] = traceID
	}
	// A turn that couldn't read its configuration has none to give
	if cfg.ID != 0 {
		values := make(map[string]string, len(settings))
		for _, s := range settings {
			values[s.key] = s.show(cfg)
		}
		debugData["config_id"] = cfg.ID
		debugData["config"] = values
	}
	return debugData
}
