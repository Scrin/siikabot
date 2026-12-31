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
	"maunium.net/go/mautrix/id"
)

// Handle handles the !stats command: the message statistics of its sender, or of the one it names
func Handle(ctx context.Context, roomID, sender, msg, formattedBody string) {
	userID, problem := target(ctx, roomID, sender, msg, formattedBody)
	if problem != "" {
		matrix.SendNotice(ctx, roomID, problem)
		return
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

// target finds whose stats a message asks for: its sender's, when it names nobody. Otherwise it names someone with
// a mention, a full user ID, or the name of someone in the room. When it can't tell who is meant, it returns what
// to answer instead.
func target(ctx context.Context, roomID, sender, msg, formattedBody string) (userID, problem string) {
	args := strings.Fields(msg)
	if len(args) < 2 {
		return sender, ""
	}
	if mentioned := matrix.PillUserIDs(matrix.StripMxReply(formattedBody)); len(mentioned) > 0 {
		return mentioned[0], ""
	}
	// Someone who has left the room still has stats, and goes by their user ID
	if _, _, err := id.UserID(args[1]).Parse(); err == nil {
		return args[1], ""
	}

	name := strings.Join(args[1:], " ")
	members, err := db.GetJoinedMembers(ctx, roomID)
	if err != nil {
		// Already logged
		return "", "Failed to look up who is in this room"
	}
	switch matches := membersNamed(members, name); len(matches) {
	case 1:
		return matches[0], ""
	case 0:
		return "", fmt.Sprintf("I don't recognise %q in this room. Mention them, or give their display name or their full user ID, such as @alice:example.org.", name)
	default:
		return "", fmt.Sprintf("More than one person in this room goes by %q: %s. Mention the one you mean, or give their user ID.",
			name, strings.Join(matches, ", "))
	}
}

// membersNamed returns the user IDs of the members with a display name, or of the ones with it as the name in their
// user ID when nobody has it as their display name. Neither case nor an @ in front matters.
func membersNamed(members []db.RoomMember, name string) []string {
	plain := func(s string) string {
		return strings.ToLower(strings.TrimPrefix(strings.Join(strings.Fields(s), " "), "@"))
	}
	var byDisplayName, byLocalpart []string
	for _, member := range members {
		if member.DisplayName != nil && plain(*member.DisplayName) == plain(name) {
			byDisplayName = append(byDisplayName, member.UserID)
		}
		if plain(id.UserID(member.UserID).Localpart()) == plain(name) {
			byLocalpart = append(byLocalpart, member.UserID)
		}
	}
	if len(byDisplayName) > 0 {
		return byDisplayName
	}
	return byLocalpart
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
