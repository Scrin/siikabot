package stats

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Scrin/siikabot/db"
	"github.com/Scrin/siikabot/llmtools"
	"github.com/Scrin/siikabot/matrix"
	"github.com/rs/zerolog/log"
)

func Handle(ctx context.Context, roomID, sender, msg string) {
	args := strings.Fields(msg)

	userID := sender
	if len(args) >= 2 {
		userID = args[1]
	}

	log.Debug().Ctx(ctx).
		Str("room_id", roomID).
		Str("target_user_id", userID).
		Msg("Executing stats command")

	stats, err := db.GetMessageStats(ctx, roomID, userID)
	if err != nil {
		log.Error().Ctx(ctx).Err(err).
			Str("room_id", roomID).
			Str("target_user_id", userID).
			Msg("Failed to get message stats")
		matrix.SendNotice(ctx, roomID, "Failed to retrieve stats: "+err.Error())
		return
	}

	year := thisYear(ctx, roomID, userID, db.StatDate(time.Now()))
	if stats == nil && year == "" {
		matrix.SendNotice(ctx, roomID, fmt.Sprintf("No stats found for user %s in this room", userID))
		return
	}

	displayName := matrix.GetDisplayName(ctx, userID)
	if displayName == "" {
		displayName = userID
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Message statistics for %s:\n", displayName))
	if stats == nil {
		// Someone who has only sent pictures, say, or only reacted
		sb.WriteString("- No text messages")
		stats = &db.MessageStats{}
	} else {
		writeTotals(&sb, stats)
	}
	sb.WriteString(year)

	matrix.SendNotice(ctx, roomID, sb.String())

	log.Debug().Ctx(ctx).
		Str("room_id", roomID).
		Str("target_user_id", userID).
		Int("message_count", stats.MessageCount).
		Msg("Stats command completed")
}

// writeTotals writes someone's text messages in a room since counting began
func writeTotals(sb *strings.Builder, stats *db.MessageStats) {
	sb.WriteString(fmt.Sprintf("- Messages: %d\n", stats.MessageCount))
	sb.WriteString(fmt.Sprintf("- Words: %d\n", stats.WordCount))
	sb.WriteString(fmt.Sprintf("- Characters: %d\n", stats.CharacterCount))
	sb.WriteString(fmt.Sprintf("- Last seen: %s\n", stats.LastSeen.Format("2006-01-02 15:04:05 MST")))

	if stats.MessageCount > 0 {
		avgWords := float64(stats.WordCount) / float64(stats.MessageCount)
		avgChars := float64(stats.CharacterCount) / float64(stats.MessageCount)
		sb.WriteString(fmt.Sprintf("- Avg words/message: %.1f\n", avgWords))
		sb.WriteString(fmt.Sprintf("- Avg chars/message: %.1f", avgChars))
	}
}

// thisYear gets what someone has sent in a room this year, or since it has been counted by day there if that
// began later. It's empty when there's nothing, or when it can't be read, which is already logged: the stats
// since the beginning are still worth showing.
func thisYear(ctx context.Context, roomID, userID string, today time.Time) string {
	first, err := db.GetFirstDetailedStatDate(ctx, roomID)
	if err != nil || first == nil {
		return ""
	}
	from := time.Date(today.Year(), time.January, 1, 0, 0, 0, 0, time.UTC)
	title := fmt.Sprintf("In %d", today.Year())
	if from.Before(*first) {
		from, title = *first, "Since "+first.Format(time.DateOnly)
	}
	everyone, err := db.GetPeriodStats(ctx, roomID, from, today)
	if err != nil {
		return ""
	}
	return formatYear(title, userID, everyone)
}

// formatYear renders what someone sent in a period, given what everyone in the room did
func formatYear(title, userID string, everyone []db.PersonPeriodStats) string {
	i := slices.IndexFunc(everyone, func(person db.PersonPeriodStats) bool { return person.UserID == userID })
	if i < 0 {
		return ""
	}
	person := everyone[i]

	var sb strings.Builder
	fmt.Fprintf(&sb, "\n%s:", title)
	ranked := db.RankPeople(everyone, db.RankByMessages)
	for _, p := range ranked {
		if p.UserID == userID {
			fmt.Fprintf(&sb, "\n- Messages: %d (#%d of %d)\n- Words: %d", p.Messages, p.Rank, len(ranked), p.Words)
		}
	}
	if person.ActiveDays > 0 {
		fmt.Fprintf(&sb, "\n- Active days: %d, at most %d in a row", person.ActiveDays, person.LongestStreak)
	}
	if details := llmtools.DescribeDetails(person.StatCounts); details != "" {
		sb.WriteString("\n- Also: " + details)
	}
	return sb.String()
}
