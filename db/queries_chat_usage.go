package db

import (
	"context"
	"time"

	pgx "github.com/jackc/pgx/v5"
	"github.com/rs/zerolog/log"
)

// The kinds of model use chat_usage records
const (
	// UsageTurn is a chat turn, answering someone
	UsageTurn = "turn"
	// UsageReflection is the bot thinking back over a room's conversations, to update its memories of
	// the room. Its user is the bot.
	UsageReflection = "reflection"
)

// ChatUsage is the record of the cost of a single chat turn, or of a reflection
type ChatUsage struct {
	ID                 int64     `db:"id"`
	Timestamp          time.Time `db:"timestamp"`
	Kind               string    `db:"kind"`
	RoomID             string    `db:"room_id"`
	UserID             string    `db:"user_id"`
	Model              string    `db:"model"`
	PromptTokens       int       `db:"prompt_tokens"`
	CompletionTokens   int       `db:"completion_tokens"`
	CachedPromptTokens int       `db:"cached_prompt_tokens"`
	ToolIterations     int       `db:"tool_iterations"`
	DurationMS         int       `db:"duration_ms"`
	Outcome            string    `db:"outcome"`

	// CacheWriteTokens are the prompt tokens written to the provider's cache, and ReasoningTokens the
	// completion tokens the model reasoned with
	CacheWriteTokens int `db:"cache_write_tokens"`
	ReasoningTokens  int `db:"reasoning_tokens"`
	// ModelCalls are the calls to the model, and FailedModelCalls those that gave no response, whose cost is
	// never known
	ModelCalls       int `db:"model_call_count"`
	FailedModelCalls int `db:"failed_model_call_count"`
	// Cost is what the calls that reported a cost add up to, nil when it's unknown, and UnpricedCalls the ones
	// that answered without a cost that's in it
	Cost          *float64 `db:"cost"`
	CostCurrency  *string  `db:"cost_currency"`
	UnpricedCalls int      `db:"unpriced_call_count"`
	// ToolsCalled is the tool of each call that was run, and ToolsFailed of each that failed
	ToolsCalled []string `db:"tools_called"`
	ToolsFailed []string `db:"tools_failed"`
	// Images are the ones the message and those it refers to showed the model
	Images int `db:"image_count"`
	// AnswerCharacters is how long the answer was
	AnswerCharacters int `db:"answer_character_count"`
	ModelDurationMS  int `db:"model_duration_ms"`
	ToolDurationMS   int `db:"tool_duration_ms"`
}

// ChatUsageSummary aggregates chat usage over a period, grouped by room and model. The tokens cover
// turns and reflections alike, since both are what the room costs, while the counts of failed and
// silent turns are of turns only.
type ChatUsageSummary struct {
	RoomID             string `db:"room_id"`
	Model              string `db:"model"`
	Turns              int    `db:"turns"`
	Reflections        int    `db:"reflections"`
	FailedReflections  int    `db:"failed_reflections"`
	PromptTokens       int    `db:"prompt_tokens"`
	CompletionTokens   int    `db:"completion_tokens"`
	CachedPromptTokens int    `db:"cached_prompt_tokens"`
	ToolIterations     int    `db:"tool_iterations"`
	Failures           int    `db:"failures"`
	// Silent are the turns that ended without an answer because none was needed
	Silent int `db:"silent"`
}

// ChatUsageFailures is how many of a room and model's turns failed with one outcome
type ChatUsageFailures struct {
	RoomID  string `db:"room_id"`
	Model   string `db:"model"`
	Outcome string `db:"outcome"`
	Turns   int    `db:"turns"`
}

// SaveChatUsage records the cost of a completed chat turn
func SaveChatUsage(ctx context.Context, usage ChatUsage) error {
	_, err := pool.Exec(ctx,
		`INSERT INTO chat_usage
			(kind, room_id, user_id, model, prompt_tokens, completion_tokens, cached_prompt_tokens,
			 tool_iterations, duration_ms, outcome, cache_write_tokens, reasoning_tokens, model_call_count,
			 failed_model_call_count, cost, cost_currency, unpriced_call_count, tools_called, tools_failed,
			 image_count, answer_character_count, model_duration_ms, tool_duration_ms)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17,
			COALESCE($18::text[], '{}'), COALESCE($19::text[], '{}'), $20, $21, $22, $23)`,
		usage.Kind, usage.RoomID, usage.UserID, usage.Model, usage.PromptTokens, usage.CompletionTokens,
		usage.CachedPromptTokens, usage.ToolIterations, usage.DurationMS, usage.Outcome, usage.CacheWriteTokens,
		usage.ReasoningTokens, usage.ModelCalls, usage.FailedModelCalls, usage.Cost, usage.CostCurrency,
		usage.UnpricedCalls, usage.ToolsCalled, usage.ToolsFailed, usage.Images, usage.AnswerCharacters,
		usage.ModelDurationMS, usage.ToolDurationMS)
	if err != nil {
		log.Error().Ctx(ctx).Err(err).
			Str("kind", usage.Kind).
			Str("room_id", usage.RoomID).
			Str("model", usage.Model).
			Msg("Failed to save chat usage")
		return err
	}
	return nil
}

// GetChatUsageSummary aggregates chat usage since the given time, grouped by room and model,
// most expensive first
func GetChatUsageSummary(ctx context.Context, since time.Time) ([]ChatUsageSummary, error) {
	rows, err := pool.Query(ctx,
		`SELECT room_id, model,
			COUNT(*) FILTER (WHERE kind = 'turn')::int AS turns,
			COUNT(*) FILTER (WHERE kind = 'reflection')::int AS reflections,
			COUNT(*) FILTER (WHERE kind = 'reflection' AND outcome <> 'ok')::int AS failed_reflections,
			COALESCE(SUM(prompt_tokens), 0)::int AS prompt_tokens,
			COALESCE(SUM(completion_tokens), 0)::int AS completion_tokens,
			COALESCE(SUM(cached_prompt_tokens), 0)::int AS cached_prompt_tokens,
			COALESCE(SUM(tool_iterations), 0)::int AS tool_iterations,
			COUNT(*) FILTER (WHERE kind = 'turn' AND outcome NOT IN ('ok', 'silent'))::int AS failures,
			COUNT(*) FILTER (WHERE kind = 'turn' AND outcome = 'silent')::int AS silent
		FROM chat_usage
		WHERE timestamp >= $1
		GROUP BY room_id, model
		ORDER BY SUM(prompt_tokens + completion_tokens) DESC`,
		since)
	if err != nil {
		log.Error().Ctx(ctx).Err(err).
			Time("since", since).
			Msg("Failed to query chat usage summary")
		return nil, err
	}

	summaries, err := pgx.CollectRows(rows, pgx.RowToStructByName[ChatUsageSummary])
	if err != nil {
		log.Error().Ctx(ctx).Err(err).Msg("Failed to collect chat usage summary rows")
		return nil, err
	}
	return summaries, nil
}

// GetChatUsageFailures counts the failed turns since the given time by room, model and outcome, so
// that a failure count can say how the turns failed. The outcomes that aren't failures, ok and
// silent, are left out, as GetChatUsageSummary leaves them out of its failures, and so are
// reflections, which it counts apart.
func GetChatUsageFailures(ctx context.Context, since time.Time) ([]ChatUsageFailures, error) {
	rows, err := pool.Query(ctx,
		`SELECT room_id, model, outcome, COUNT(*)::int AS turns
		FROM chat_usage
		WHERE timestamp >= $1 AND kind = 'turn' AND outcome NOT IN ('ok', 'silent')
		GROUP BY room_id, model, outcome
		ORDER BY room_id, model, outcome`,
		since)
	if err != nil {
		log.Error().Ctx(ctx).Err(err).
			Time("since", since).
			Msg("Failed to query chat usage failures")
		return nil, err
	}

	failures, err := pgx.CollectRows(rows, pgx.RowToStructByName[ChatUsageFailures])
	if err != nil {
		log.Error().Ctx(ctx).Err(err).Msg("Failed to collect chat usage failure rows")
		return nil, err
	}
	return failures, nil
}

// UpdateDailyChatUsage works out the days' totals of the usage records, for every day that all of the records are
// still there of when those older than retention are removed. Working a day out again gives the same totals, or
// newer ones for a day that has gone on, so it can run at any time.
func UpdateDailyChatUsage(ctx context.Context, retention time.Duration) error {
	// The day the cutoff falls on may have lost records already. Its totals were worked out while it was whole.
	first := StatDayStart(StatDate(time.Now().Add(-retention)).AddDate(0, 0, 1))
	zone := statLocation().String()

	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO chat_daily_usage (stat_date, room_id, user_id, kind, model, outcome, cost_currency, turn_count,
				unknown_cost_count, cost, prompt_tokens, cached_prompt_tokens, cache_write_tokens, completion_tokens,
				reasoning_tokens, model_call_count, failed_model_call_count, tool_iterations, tool_call_count,
				failed_tool_call_count, image_count, answer_character_count, duration_ms, model_duration_ms,
				tool_duration_ms)
			SELECT (timestamp AT TIME ZONE $1)::date, room_id, user_id, kind, model, outcome, COALESCE(cost_currency, ''),
				COUNT(*),
				-- A turn that never got to call the model cost nothing
				COUNT(*) FILTER (WHERE model_call_count IS DISTINCT FROM 0
					AND (cost IS NULL OR unpriced_call_count > 0 OR failed_model_call_count > 0)),
				SUM(cost), SUM(prompt_tokens), SUM(cached_prompt_tokens), SUM(cache_write_tokens), SUM(completion_tokens),
				SUM(reasoning_tokens), SUM(model_call_count), SUM(failed_model_call_count), SUM(tool_iterations),
				SUM(cardinality(tools_called)), SUM(cardinality(tools_failed)), SUM(image_count),
				SUM(answer_character_count), SUM(duration_ms), SUM(model_duration_ms), SUM(tool_duration_ms)
			FROM chat_usage
			WHERE timestamp >= $2
			GROUP BY 1, 2, 3, 4, 5, 6, 7
			ON CONFLICT (stat_date, room_id, user_id, kind, model, outcome, cost_currency) DO UPDATE SET
				turn_count = excluded.turn_count,
				unknown_cost_count = excluded.unknown_cost_count,
				cost = excluded.cost,
				prompt_tokens = excluded.prompt_tokens,
				cached_prompt_tokens = excluded.cached_prompt_tokens,
				cache_write_tokens = excluded.cache_write_tokens,
				completion_tokens = excluded.completion_tokens,
				reasoning_tokens = excluded.reasoning_tokens,
				model_call_count = excluded.model_call_count,
				failed_model_call_count = excluded.failed_model_call_count,
				tool_iterations = excluded.tool_iterations,
				tool_call_count = excluded.tool_call_count,
				failed_tool_call_count = excluded.failed_tool_call_count,
				image_count = excluded.image_count,
				answer_character_count = excluded.answer_character_count,
				duration_ms = excluded.duration_ms,
				model_duration_ms = excluded.model_duration_ms,
				tool_duration_ms = excluded.tool_duration_ms`,
			zone, first); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO chat_daily_tool_usage (stat_date, tool, call_count, failed_call_count)
			SELECT (timestamp AT TIME ZONE $1)::date, tool, COUNT(*) FILTER (WHERE NOT failed), COUNT(*) FILTER (WHERE failed)
			FROM (
				SELECT timestamp, unnest(tools_called) AS tool, false AS failed FROM chat_usage WHERE timestamp >= $2
				UNION ALL
				SELECT timestamp, unnest(tools_failed), true FROM chat_usage WHERE timestamp >= $2
			) AS calls
			GROUP BY 1, 2
			ON CONFLICT (stat_date, tool) DO UPDATE SET
				call_count = excluded.call_count,
				failed_call_count = excluded.failed_call_count`,
			zone, first)
		return err
	})
	if err != nil {
		log.Error().Ctx(ctx).Err(err).Time("first_day", first).Msg("Failed to update the daily chat usage")
	}
	return err
}

// CleanupOldChatUsage removes usage records older than the specified duration
func CleanupOldChatUsage(ctx context.Context, olderThan time.Duration) (int64, error) {
	cutoffTime := time.Now().Add(-olderThan)

	tag, err := pool.Exec(ctx,
		"DELETE FROM chat_usage WHERE timestamp < $1",
		cutoffTime)
	if err != nil {
		log.Error().Ctx(ctx).Err(err).
			Time("cutoff_time", cutoffTime).
			Msg("Failed to cleanup old chat usage")
		return 0, err
	}

	return tag.RowsAffected(), nil
}
