package stats

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/siikabot/db"
	"github.com/Scrin/siikabot/testutil/dbtest"
	"maunium.net/go/mautrix/event"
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

// Someone can be named by a mention, by their user ID or by their name in the room, and an answer says when it
// isn't clear who is meant
func TestTarget(t *testing.T) {
	dbtest.Use(t)
	ctx := context.Background()
	for userID, name := range map[string]string{
		"@juho:x": "Juho_", "@alice:x": "Alice  in Wonderland", "@sam:x": "Sam", "@sam2:x": "sam", "@at:x": "@home", "@nameless:x": "",
		"@bob:x": "alice", "@invited:x": "Ivy",
	} {
		member := db.RoomMember{RoomID: "!room:x", UserID: userID, Membership: event.MembershipJoin, Since: time.Now()}
		if name != "" {
			member.DisplayName = &name
		}
		if name == "Ivy" {
			member.Membership = event.MembershipInvite
		}
		if err := db.SetRoomMembership(ctx, member); err != nil {
			t.Fatal(err)
		}
	}
	const pill = `!stats <a href="https://matrix.to/#/@juho:x">Juho_</a>`

	for _, tt := range []struct{ name, msg, formatted, want, problem string }{
		{"nobody", "!stats", "", "@me:x", ""},
		{"nobody, with a space", "!stats ", "", "@me:x", ""},
		{"a user ID", "!stats @gone:example.org", "", "@gone:example.org", ""},
		{"a user ID and more", "!stats @gone:example.org please", "", "@gone:example.org", ""},
		{"a mention", "!stats Juho_", pill, "@juho:x", ""},
		{"a mention by another name", "!stats whoever", pill, "@juho:x", ""},
		{"a display name", "!stats Juho_", "", "@juho:x", ""},
		{"with an @ and in another case", "!stats @juho_", "", "@juho:x", ""},
		{"a name of many words", "!stats alice in wonderland", "", "@alice:x", ""},
		{"a name with an @ of its own", "!stats home", "", "@at:x", ""},
		{"the name in a user ID", "!stats nameless", "", "@nameless:x", ""},
		{"a display name before a user ID's", "!stats alice", "", "@bob:x", ""},
		{"a name of two", "!stats Sam", "", "", `More than one person in this room goes by "Sam": @sam2:x, @sam:x.`},
		{"a stranger", "!stats @Nobody", "", "", `I don't recognise "@Nobody" in this room.`},
		{"part of a name", "!stats Juh", "", "", `I don't recognise "Juh" in this room.`},
		{"someone only invited", "!stats Ivy", "", "", `I don't recognise "Ivy" in this room.`},
	} {
		got, problem := target(ctx, "!room:x", "@me:x", tt.msg, tt.formatted)
		if got != tt.want || !strings.HasPrefix(problem, tt.problem) || (tt.problem == "") != (problem == "") {
			t.Errorf("%s: target() = %q, %q, want %q, %q", tt.name, got, problem, tt.want, tt.problem)
		}
	}
	// In another room the same name is nobody's
	if got, problem := target(ctx, "!other:x", "@me:x", "!stats Juho_", ""); got != "" || problem == "" {
		t.Errorf("in another room = %q, %q", got, problem)
	}
}
