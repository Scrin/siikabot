package stats

import (
	"context"
	"testing"
	"time"

	"github.com/Scrin/siikabot/db"
	"github.com/Scrin/siikabot/testutil/dbtest"
)

func TestMain(m *testing.M) {
	dbtest.Main(m)
}

func TestFormatYear(t *testing.T) {
	everyone := []db.PersonPeriodStats{
		{UserID: "@alice:x", ActiveDays: 4, LongestStreak: 3, StatCounts: db.StatCounts{Messages: 12, Words: 40, Replies: 2, Stickers: 1}},
		{UserID: "@bob:x", ActiveDays: 9, LongestStreak: 9, StatCounts: db.StatCounts{Messages: 30, Words: 90}},
		{UserID: "@carol:x", StatCounts: db.StatCounts{Reactions: 1}},
	}
	for userID, want := range map[string]string{
		"@alice:x": "\nIn 2027:\n- Messages: 12 (#2 of 2)\n- Words: 40\n- Active days: 4, at most 3 in a row\n- Also: 2 replies, 1 sticker",
		"@bob:x":   "\nIn 2027:\n- Messages: 30 (#1 of 2)\n- Words: 90\n- Active days: 9, at most 9 in a row",
		"@carol:x": "\nIn 2027:\n- Also: 1 reaction given",
		"@dave:x":  "",
	} {
		if got := formatYear("In 2027", userID, everyone); got != want {
			t.Errorf("formatYear(%s) = %q, want %q", userID, got, want)
		}
	}
}

// The year starts on January 1st, or on the first counted day when that's later, which the title says
func TestThisYear(t *testing.T) {
	dbtest.Use(t)
	ctx := context.Background()
	date := func(s string) time.Time {
		day, err := time.Parse(time.DateOnly, s)
		if err != nil {
			t.Fatal(err)
		}
		return day
	}
	if got := thisYear(ctx, "!room:x", "@alice:x", date("2026-12-31")); got != "" {
		t.Errorf("with nothing counted = %q", got)
	}
	for _, day := range []string{"2026-12-31", "2027-01-01"} {
		if err := db.AddPersonStats(ctx, "!room:x", "@alice:x", db.StatDayStart(date(day)).Add(time.Hour), db.TextCounts("moi")); err != nil {
			t.Fatal(err)
		}
	}

	for today, want := range map[string]string{
		"2026-12-31": "\nSince 2026-12-31:\n- Messages: 1 (#1 of 1)\n- Words: 1\n- Active days: 1, at most 1 in a row\n- Also: a longest message of 3 characters",
		"2027-01-01": "\nIn 2027:\n- Messages: 1 (#1 of 1)\n- Words: 1\n- Active days: 1, at most 1 in a row\n- Also: a longest message of 3 characters",
	} {
		if got := thisYear(ctx, "!room:x", "@alice:x", date(today)); got != want {
			t.Errorf("on %s = %q, want %q", today, got, want)
		}
	}
}
