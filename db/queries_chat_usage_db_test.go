package db

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	pgx "github.com/jackc/pgx/v5"
)

// Usage older than its retention leaves, the passes' with the turns', and newer usage stays
func TestCleanupOldChatUsage(t *testing.T) {
	useTestDatabase(t)
	ctx := context.Background()
	for _, kind := range []string{"turn", "reflection"} {
		for _, room := range []string{"!old:example.org", "!new:example.org"} {
			if err := SaveChatUsage(ctx, ChatUsage{Kind: kind, RoomID: room, UserID: "@alice:example.org", Model: "m",
				Outcome: "ok"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := pool.Exec(ctx, "UPDATE chat_usage SET timestamp = now() - interval '91 days' WHERE room_id = '!old:example.org'"); err != nil {
		t.Fatal(err)
	}

	if n, err := CleanupOldChatUsage(ctx, 90*24*time.Hour); err != nil || n != 2 {
		t.Errorf("CleanupOldChatUsage() = %d, %v, want the 2 old rows", n, err)
	}
	var rooms []string
	rows, err := pool.Query(ctx, "SELECT room_id || ' ' || kind FROM chat_usage ORDER BY kind")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var room string
		if err := rows.Scan(&room); err != nil {
			t.Fatal(err)
		}
		rooms = append(rooms, room)
	}
	if got := strings.Join(rooms, ", "); got != "!new:example.org reflection, !new:example.org turn" {
		t.Errorf("left %s, want the new turn and pass", got)
	}
}

// useStatZone counts days in a time zone until the test ends
func useStatZone(t *testing.T, name string) {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	previous := statLocation
	statLocation = func() *time.Location { return loc }
	t.Cleanup(func() { statLocation = previous })
}

// texts reads a query's rows of one text column
func texts(t *testing.T, query string) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(), query)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// The days' totals add up each person's turns by the bot's day, say when a cost isn't known, and outlive the records
// they come from
func TestUpdateDailyChatUsage(t *testing.T) {
	useTestDatabase(t)
	useStatZone(t, "Europe/Helsinki")
	ctx := context.Background()
	const retention = 90 * 24 * time.Hour
	day := StatDate(time.Now()).AddDate(0, 0, -10)
	at := func(day time.Time, hour int) time.Time { return StatDayStart(day).Add(time.Duration(hour) * time.Hour) }
	save := func(sent time.Time, usage ChatUsage) {
		t.Helper()
		usage.RoomID, usage.Model = "!room:x", "m"
		if usage.Kind == "" {
			usage.Kind = UsageTurn
		}
		if usage.Outcome == "" {
			usage.Outcome = "ok"
		}
		if err := SaveChatUsage(ctx, usage); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, "UPDATE chat_usage SET timestamp = $1 WHERE id = (SELECT MAX(id) FROM chat_usage)", sent); err != nil {
			t.Fatal(err)
		}
	}
	update := func() {
		t.Helper()
		if err := UpdateDailyChatUsage(ctx, retention); err != nil {
			t.Fatal(err)
		}
	}
	cost, usd := 0.25, "USD"

	// The first is before midnight in UTC, but on the bot's day
	save(at(day, 1), ChatUsage{UserID: "@alice:x", PromptTokens: 100, CachedPromptTokens: 50, CompletionTokens: 10, ReasoningTokens: 4,
		CacheWriteTokens: 3, ModelCalls: 2, Cost: &cost, CostCurrency: &usd, ToolsCalled: []string{"get_time", "get_time"},
		ToolsFailed: []string{"get_time"}, Images: 1, AnswerCharacters: 20, DurationMS: 900, ModelDurationMS: 700, ToolDurationMS: 100})
	save(at(day, 23), ChatUsage{UserID: "@alice:x", PromptTokens: 100, ModelCalls: 2, FailedModelCalls: 1, Cost: &cost, CostCurrency: &usd})
	save(at(day, 12), ChatUsage{UserID: "@alice:x", ModelCalls: 1, UnpricedCalls: 1})
	save(at(day, 12), ChatUsage{UserID: "@bob:x", Outcome: "config_unavailable"})
	save(at(day, 12), ChatUsage{UserID: "@bot:x", Kind: UsageReflection, ModelCalls: 1, Cost: &cost, CostCurrency: &usd})
	save(at(day.AddDate(0, 0, 1), 0), ChatUsage{UserID: "@alice:x", ModelCalls: 1, Cost: &cost, CostCurrency: &usd, ToolsCalled: []string{"calculate"}})
	// One from before costs were stored
	if _, err := pool.Exec(ctx, `INSERT INTO chat_usage (timestamp, kind, room_id, user_id, model, prompt_tokens, completion_tokens,
		cached_prompt_tokens, tool_iterations, duration_ms, outcome) VALUES ($1, 'turn', '!room:x', '@old:x', 'm', 7, 1, 0, 0, 5, 'ok')`,
		at(day, 12)); err != nil {
		t.Fatal(err)
	}
	// And one on the day the cutoff is on, which may have lost others already
	save(time.Now().Add(-retention+time.Minute), ChatUsage{UserID: "@partial:x", ModelCalls: 1})

	const totals = `SELECT concat_ws(' ', stat_date - (SELECT MIN(stat_date) FROM chat_daily_usage), user_id, kind, outcome, cost_currency || ':',
		turn_count, unknown_cost_count, COALESCE(cost::text, '?'), prompt_tokens, COALESCE(model_call_count::text, '?'), COALESCE(tool_call_count::text, '?'))
		FROM chat_daily_usage ORDER BY stat_date, user_id COLLATE "C", cost_currency`
	want := []string{
		"0 @alice:x turn ok : 1 1 ? 0 1 0",
		"0 @alice:x turn ok USD: 2 1 0.5 200 4 2",
		"0 @bob:x turn config_unavailable : 1 0 ? 0 0 0",
		"0 @bot:x reflection ok USD: 1 0 0.25 0 1 0",
		"0 @old:x turn ok : 1 1 ? 7 ? ?",
		"1 @alice:x turn ok USD: 1 0 0.25 0 1 1",
	}
	const tools = "SELECT concat_ws(' ', tool, call_count, failed_call_count) FROM chat_daily_tool_usage ORDER BY stat_date, tool"
	wantTools := []string{"get_time 2 1", "calculate 1 0"}
	check := func(when string) {
		t.Helper()
		if got := texts(t, totals); !slices.Equal(got, want) {
			t.Errorf("%s the totals are\n%s\nwant\n%s", when, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		if got := texts(t, tools); !slices.Equal(got, wantTools) {
			t.Errorf("%s the tools are %q, want %q", when, got, wantTools)
		}
	}
	update()
	check("at first")
	if first := texts(t, "SELECT MIN(stat_date)::text FROM chat_daily_usage"); first[0] != day.Format(time.DateOnly) {
		t.Errorf("the first day is %s, want %s", first[0], day.Format(time.DateOnly))
	}
	const rest = `SELECT concat_ws(' ', cached_prompt_tokens, cache_write_tokens, completion_tokens, reasoning_tokens, failed_model_call_count,
		failed_tool_call_count, image_count, answer_character_count, duration_ms, model_duration_ms, tool_duration_ms)
		FROM chat_daily_usage WHERE turn_count = 2`
	if got := texts(t, rest); !slices.Equal(got, []string{"50 3 10 4 1 1 1 20 900 700 100"}) {
		t.Errorf("the rest of Alice's totals are %q", got)
	}

	// Once more adds nothing, a new turn is added to its day, and the totals stay when the records leave
	update()
	check("worked out again,")
	save(at(day.AddDate(0, 0, 1), 5), ChatUsage{UserID: "@alice:x", ModelCalls: 1, Cost: &cost, CostCurrency: &usd})
	want[5] = "1 @alice:x turn ok USD: 2 0 0.5 0 2 1"
	update()
	check("with a new turn")
	if _, err := pool.Exec(ctx, "DELETE FROM chat_usage"); err != nil {
		t.Fatal(err)
	}
	update()
	check("without the records")
}
