package db

import (
	"context"
	"slices"
	"testing"
	"time"
)

// noonOn is noon on a date in the bot's time zone, given the way a stat_date is
func noonOn(date string) time.Time {
	day, err := time.Parse(time.DateOnly, date)
	if err != nil {
		panic(err)
	}
	return StatDayStart(day).Add(12 * time.Hour)
}

func dateOf(date string) time.Time { return StatDate(noonOn(date)) }

// What people send adds up over a period, and nothing from another room or another day gets in
func TestPeriodStats(t *testing.T) {
	useTestDatabase(t)
	ctx := context.Background()
	add := func(room, user, date string, counts StatCounts) {
		t.Helper()
		if err := AddPersonStats(ctx, room, user, noonOn(date), counts); err != nil {
			t.Fatal(err)
		}
	}
	// Every count differs, so that one stored in another's column shows
	all := StatCounts{Messages: 1, Words: 2, Characters: 3, Replies: 4, ThreadMessages: 5, Links: 6, Questions: 7, Images: 8,
		Videos: 9, Audio: 10, Files: 11, Stickers: 12, Reactions: 13, ReactionsReceived: 14, Edits: 15,
		Emoji: 16, Emotes: 17, BotMessages: 18, Commands: 23, LongestMessage: 19, ConversationStarts: 20,
		RepliesReceived: 21}
	add("!room:x", "@alice:x", "2026-12-31", all)
	add("!room:x", "@alice:x", "2027-01-01", all)
	add("!room:x", "@alice:x", "2027-01-01", all)
	add("!room:x", "@bob:x", "2027-01-02", StatCounts{Reactions: 1})
	add("!other:x", "@alice:x", "2027-01-01", all)

	people, err := GetPeriodStats(ctx, "!room:x", dateOf("2027-01-01"), dateOf("2027-01-31"))
	if err != nil {
		t.Fatal(err)
	}
	twice := all
	twice.Add(all)
	want := []PersonPeriodStats{
		{UserID: "@alice:x", ActiveDays: 1, LongestStreak: 1, StatCounts: twice},
		// A day on which someone only reacted isn't an active one
		{UserID: "@bob:x", StatCounts: StatCounts{Reactions: 1}},
	}
	if len(people) != len(want) {
		t.Fatalf("the period has %+v", people)
	}
	for i := range want {
		if people[i] != want[i] {
			t.Errorf("person %d is %+v, want %+v", i+1, people[i], want[i])
		}
	}
	if twice.Edits != 30 || twice.Emoji != 32 || twice.Emotes != 34 || twice.BotMessages != 36 || twice.Commands != 46 ||
		twice.ConversationStarts != 40 || twice.RepliesReceived != 42 || twice.LongestMessage != 19 || twice.Media() != 2*(8+9+10+11) {
		t.Errorf("the counts add up to %+v", twice)
	}

	if first, err := GetFirstDetailedStatDate(ctx, "!room:x"); err != nil || first == nil || !first.Equal(dateOf("2026-12-31")) {
		t.Errorf("the first day is %v, %v", first, err)
	}
	if first, err := GetFirstDetailedStatDate(ctx, "!quiet:x"); err != nil || first != nil {
		t.Errorf("a room with nothing counted has the first day %v, %v", first, err)
	}
}

// A streak is of days in a row, over a change of year too, and only as far as the period goes
func TestLongestStreak(t *testing.T) {
	useTestDatabase(t)
	ctx := context.Background()
	for _, date := range []string{"2026-12-29", "2026-12-30", "2026-12-31", "2027-01-01", "2027-01-03", "2027-01-04", "2027-01-08"} {
		if err := AddPersonStats(ctx, "!room:x", "@alice:x", noonOn(date), StatCounts{Images: 1}); err != nil {
			t.Fatal(err)
		}
	}
	// A reaction on the day between doesn't join two streaks
	if err := AddPersonStats(ctx, "!room:x", "@alice:x", noonOn("2027-01-02"), StatCounts{Reactions: 1}); err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		from, to       string
		active, streak int
	}{
		{"2026-12-01", "2027-01-31", 7, 4},
		{"2027-01-01", "2027-01-31", 4, 2},
		{"2027-01-08", "2027-01-08", 1, 1},
	} {
		people, err := GetPeriodStats(ctx, "!room:x", dateOf(tt.from), dateOf(tt.to))
		if err != nil || len(people) != 1 {
			t.Fatalf("from %s: %+v, %v", tt.from, people, err)
		}
		if people[0].ActiveDays != tt.active || people[0].LongestStreak != tt.streak {
			t.Errorf("from %s to %s: %d active days and a streak of %d, want %d and %d", tt.from, tt.to,
				people[0].ActiveDays, people[0].LongestStreak, tt.active, tt.streak)
		}
	}
}

// The longest message is the period's longest, not all of them together
func TestLongestMessage(t *testing.T) {
	useTestDatabase(t)
	ctx := context.Background()
	for date, texts := range map[string][]string{"2027-01-01": {"four", "a longer one", "ä"}, "2027-01-02": {"shorter"}} {
		for _, text := range texts {
			if err := AddPersonStats(ctx, "!room:x", "@alice:x", noonOn(date), TextCounts(text)); err != nil {
				t.Fatal(err)
			}
		}
	}
	people, err := GetPeriodStats(ctx, "!room:x", dateOf("2027-01-01"), dateOf("2027-01-31"))
	if err != nil || len(people) != 1 || people[0].LongestMessage != len("a longer one") || people[0].Messages != 4 {
		t.Errorf("the period has %+v, %v", people, err)
	}
}

// The hours are those of the bot's time zone, and add up over the days
func TestRoomHours(t *testing.T) {
	useTestDatabase(t)
	ctx := context.Background()
	for _, at := range []time.Time{noonOn("2027-01-01"), noonOn("2027-01-01").Add(59 * time.Minute), noonOn("2027-01-02"),
		noonOn("2027-01-02").Add(-12 * time.Hour), noonOn("2027-02-01")} {
		if err := AddRoomHour(ctx, "!room:x", at); err != nil {
			t.Fatal(err)
		}
	}
	if err := AddRoomHour(ctx, "!other:x", noonOn("2027-01-01")); err != nil {
		t.Fatal(err)
	}

	wrote := func(userID, date string, counts StatCounts) {
		t.Helper()
		if err := AddPersonStats(ctx, "!room:x", userID, noonOn(date), counts); err != nil {
			t.Fatal(err)
		}
	}
	hoursOf := func(from, to string) []int {
		t.Helper()
		hours, err := GetRoomHours(ctx, "!room:x", dateOf(from), dateOf(to))
		if err != nil {
			t.Fatal(err)
		}
		return hours
	}

	// Two people's hours are each other's, and someone who only reacted doesn't hide them
	wrote("@alice:x", "2027-01-01", StatCounts{Messages: 2})
	wrote("@bob:x", "2027-01-02", StatCounts{Messages: 1})
	wrote("@carol:x", "2027-01-02", StatCounts{Reactions: 1})
	wrote("@dave:x", "2027-02-01", StatCounts{Messages: 1})
	if hours := hoursOf("2027-01-01", "2027-01-31"); hours != nil {
		t.Errorf("with two people writing, the hours are %v", hours)
	}

	wrote("@carol:x", "2027-01-02", StatCounts{Messages: 1})
	want := make([]int, 24)
	want[0], want[12] = 1, 3
	if hours := hoursOf("2027-01-01", "2027-01-31"); !slices.Equal(hours, want) {
		t.Errorf("the hours are %v, want %v", hours, want)
	}
	// Nor can they be had a day at a time
	if hours := hoursOf("2027-01-01", "2027-01-01"); hours != nil {
		t.Errorf("on a day when one person wrote, the hours are %v", hours)
	}
}

// Reactions to the bot are counted for the room's day, whether or not anything was said on it
func TestBotReactions(t *testing.T) {
	useTestDatabase(t)
	ctx := context.Background()
	if err := UpdateRoomDailyStats(ctx, "!room:x", "hello there"); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, at := range []time.Time{now, now, now.AddDate(0, 0, -3)} {
		if err := AddBotReaction(ctx, "!room:x", at); err != nil {
			t.Fatal(err)
		}
	}

	days, err := GetRoomDailyStats(ctx, "!room:x", StatDate(now).AddDate(0, 0, -7), StatDate(now))
	if err != nil || len(days) != 2 {
		t.Fatalf("the days are %+v, %v", days, err)
	}
	if days[0].MessageCount != 0 || days[0].BotReactionCount != 1 || days[1].MessageCount != 1 || days[1].WordCount != 2 || days[1].BotReactionCount != 2 {
		t.Errorf("the days are %+v", days)
	}
	if all, err := GetAllRoomsDailyStats(ctx, StatDate(now), StatDate(now)); err != nil || len(all) != 1 || all[0].BotReactionCount != 2 {
		t.Errorf("across the rooms, today is %+v, %v", all, err)
	}
}

func TestRankPeople(t *testing.T) {
	people := []PersonPeriodStats{
		{UserID: "@alice:x", ActiveDays: 9, StatCounts: StatCounts{Replies: 2, Images: 1, Files: 2}},
		{UserID: "@bob:x", StatCounts: StatCounts{Replies: 5}},
		{UserID: "@carol:x", StatCounts: StatCounts{Replies: 5}},
		{UserID: "@dave:x", StatCounts: StatCounts{Messages: 3}},
	}

	// Those with the same count share a place, and those with none have no place
	ranked := RankPeople(people, RankByReplies)
	want := []struct {
		userID string
		rank   int
	}{{"@bob:x", 1}, {"@carol:x", 1}, {"@alice:x", 3}}
	if len(ranked) != len(want) {
		t.Fatalf("ranked %+v", ranked)
	}
	for i := range want {
		if ranked[i].UserID != want[i].userID || ranked[i].Rank != want[i].rank {
			t.Errorf("place %d is %s, #%d, want %s, #%d", i+1, ranked[i].UserID, ranked[i].Rank, want[i].userID, want[i].rank)
		}
	}
	if media := RankPeople(people, RankByMedia); len(media) != 1 || media[0].Count(RankByMedia) != 3 {
		t.Errorf("ranked by media: %+v", media)
	}

	// Every ranking counts something of its own
	everything := PersonPeriodStats{ActiveDays: 1, LongestStreak: 2, StatCounts: StatCounts{Messages: 3, Words: 4, Replies: 5,
		ThreadMessages: 6, Links: 7, Questions: 8, Videos: 9, Stickers: 10, Reactions: 11, ReactionsReceived: 12, Edits: 13, Emoji: 14, Emotes: 15, BotMessages: 16, LongestMessage: 17,
		ConversationStarts: 18, RepliesReceived: 19}}
	seen := map[int]string{}
	for _, rankBy := range PeriodRankings {
		n := everything.Count(rankBy)
		if other, taken := seen[n]; n == 0 || taken {
			t.Errorf("ranking by %s counts %d, as %q does", rankBy, n, other)
		}
		seen[n] = rankBy
	}
}
