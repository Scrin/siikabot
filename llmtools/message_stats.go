package llmtools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Scrin/siikabot/db"
	"github.com/Scrin/siikabot/llm"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"maunium.net/go/mautrix/id"
)

// Kinds of message stats
const (
	statsKindUsers    = "users"
	statsKindTop      = "top"
	statsKindActivity = "activity"
	statsKindTimes    = "times"
)

var statsKinds = []string{statsKindUsers, statsKindTop, statsKindActivity, statsKindTimes}

// Limits on what one call covers. A number outside them is clamped rather than refused.
const (
	statsMaxUsers = 8
	// statsMaxDetailedUsers is how many people both their counts since the beginning and the ones since
	// later are given for in one result. For more, it would be too long to be replayed whole.
	statsMaxDetailedUsers = 5
	statsDefaultTop       = 10
	statsMaxTop           = 20
	statsDefaultDays      = 30
	statsMaxDays          = 366
	// statsMaxDailyDays is the longest period shown day by day. A longer one is shown by month.
	statsMaxDailyDays = 31
)

// statsTimeLayout is how times are shown, the way the headers of the messages the model sees show
// them
const statsTimeLayout = "2006-01-02 15:04"

// noStatsYet is the answer for a room in which nothing has been counted
const noStatsYet = "No messages have been counted in this room yet."

// MessageStatsToolDefinition gives the message stats the bot keeps for the room a chat turn happens
// in: how much people have sent there and of what kind, never what.
//
// It sees the stats of that one room only. The room comes from the context the chat turn sets up,
// and the tool takes none of its own, so that no lookup reaches into another room the bot is in.
var MessageStatsToolDefinition = llm.ToolDefinition{
	Type: "function",
	Function: llm.FunctionSchema{
		Name: "get_message_stats",
		Description: "Message statistics for this room, as counted by the bot. Counts only, never what was said. Kinds: " +
			"users: people's text messages, words, replies, reactions, media and so on, by default the latest message's author's. " +
			"top: the people with the most of something. " +
			"activity: the room's messages per day, or per month over 31 days. " +
			"times: the hours and weekdays the room's messages are sent at. " +
			"users and top cover all time without from, date or days. " +
			"All but messages and words, and any period for people, is counted only since later: the result says when.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"kind": {
					"type": "string",
					"enum": ["users", "top", "activity", "times"]
				},
				"user_ids": {
					"type": "array",
					"items": {"type": "string"},
					"description": "users: Matrix user IDs, such as @alice:example.org, at most 8"
				},
				"order_by": {
					"type": "string",
					"enum": ["messages", "words", "longest_message", "active_days", "streak", "conversations_started", "replies", "replies_received", "thread_messages", "links", "questions", "emoji", "emotes", "media", "stickers", "reactions", "reactions_received", "edits", "bot_messages"],
					"description": "top: what to rank by (default messages). streak: active days in a row. emotes: /me messages. bot_messages: messages to you"
				},
				"limit": {
					"type": "integer",
					"description": "top: how many people, 1-20 (default 10)"
				},
				"from": {
					"type": "string",
					"description": "YYYY-MM-DD, the period's first day, instead of days"
				},
				"date": {
					"type": "string",
					"description": "YYYY-MM-DD, its last day (default today)"
				},
				"days": {
					"type": "integer",
					"description": "Its length up to date, 1-366 (default 30)"
				}
			},
			"required": ["kind"]
		}`),
	},
	Handler: handleMessageStatsToolCall,
	// Every message changes the counts
	ValidityDuration: 5 * time.Minute,
	Trusted:          true,
}

// statsArgs are the arguments of a tool call
type statsArgs struct {
	Kind    string   `json:"kind"`
	UserIDs []string `json:"user_ids"`
	OrderBy string   `json:"order_by"`
	Limit   int      `json:"limit"`
	From    string   `json:"from"`
	Date    string   `json:"date"`
	Days    int      `json:"days"`
}

// statsRequest is a validated tool call, with defaults applied
type statsRequest struct {
	kind    string
	userIDs []string
	rankBy  string
	limit   int
	// from and to are the first and last day of the period, as midnight UTC on those dates, which is
	// how the daily counts read back. Both are zero for people's counts since counting began.
	from, to time.Time
}

func handleMessageStatsToolCall(ctx context.Context, arguments string) (string, error) {
	var args statsArgs

	log.Debug().Ctx(ctx).Str("arguments", arguments).Msg("Received message stats tool call")

	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		log.Error().Ctx(ctx).Err(err).Str("arguments", arguments).Msg("Failed to parse message stats tool arguments")
		return "", fmt.Errorf("failed to parse arguments: %w", err)
	}

	sender, _ := ctx.Value("sender").(string)
	today := db.StatDate(time.Now())
	request, err := parseStatsRequest(args, sender, today)
	if err != nil {
		return "", err
	}
	trace.SpanFromContext(ctx).SetAttributes(attribute.String("siikabot.message_stats.kind", request.kind))

	roomID, ok := ctx.Value("room_id").(string)
	if !ok || roomID == "" {
		log.Error().Ctx(ctx).Msg("No room in the tool context")
		return "", errors.New("the room isn't known")
	}
	// The room's members, when they are known, name the people in the stats
	members, _ := ctx.Value("room_members").([]RoomMember)
	people := newStatsPeople(members)

	switch request.kind {
	case statsKindUsers:
		if !request.from.IsZero() {
			return userPeriodStats(ctx, roomID, request, people, today)
		}
		return userStats(ctx, roomID, request, people, today)
	case statsKindTop:
		// Only messages and words have been counted for people since the beginning
		if !request.from.IsZero() || (request.rankBy != db.RankByMessages && request.rankBy != db.RankByWords) {
			return topPeriodStats(ctx, roomID, request, people, today)
		}
		return topStats(ctx, roomID, request.rankBy, request.limit, people)
	case statsKindTimes:
		return roomTimes(ctx, roomID, request.from, request.to)
	default:
		return roomActivity(ctx, roomID, request.from, request.to, today)
	}
}

// parseStatsRequest validates a tool call and applies the defaults: the people default to the
// author of the latest message, and the period to the days up to today, or for people to everything since
// counting began
func parseStatsRequest(args statsArgs, sender string, today time.Time) (statsRequest, error) {
	request := statsRequest{kind: strings.ToLower(strings.TrimSpace(args.Kind))}
	if !slices.Contains(statsKinds, request.kind) {
		return request, fmt.Errorf("unknown kind %q, use one of: %s", args.Kind, strings.Join(statsKinds, ", "))
	}

	switch request.kind {
	case statsKindUsers:
		for _, userID := range args.UserIDs {
			userID = strings.TrimSpace(userID)
			if _, _, err := id.UserID(userID).Parse(); err != nil {
				return request, fmt.Errorf("%q is not a Matrix user ID, such as @alice:example.org; find_room_members finds someone by name", userID)
			}
			if !slices.Contains(request.userIDs, userID) {
				request.userIDs = append(request.userIDs, userID)
			}
		}
		if len(request.userIDs) > statsMaxUsers {
			return request, fmt.Errorf("at most %d people at a time, got %d", statsMaxUsers, len(request.userIDs))
		}
		if len(request.userIDs) == 0 {
			if sender == "" {
				return request, errors.New("user_ids is required, since the author of the latest message isn't known")
			}
			request.userIDs = []string{sender}
		}
	case statsKindTop:
		request.rankBy = strings.ToLower(strings.TrimSpace(args.OrderBy))
		if request.rankBy == "" {
			request.rankBy = db.RankByMessages
		}
		if !slices.Contains(db.PeriodRankings, request.rankBy) {
			return request, fmt.Errorf("unknown order_by %q, use one of: %s", args.OrderBy, strings.Join(db.PeriodRankings, ", "))
		}
		request.limit = clamp(args.Limit, statsDefaultTop, statsMaxTop)
	}

	dated := strings.TrimSpace(args.From) != "" || strings.TrimSpace(args.Date) != "" || args.Days != 0
	if dated || request.kind == statsKindActivity || request.kind == statsKindTimes {
		var err error
		if request.from, request.to, err = parseStatsPeriod(args, today); err != nil {
			return request, err
		}
	}
	return request, nil
}

// parseStatsPeriod is the first and last day of the period a tool call asks for
func parseStatsPeriod(args statsArgs, today time.Time) (from, to time.Time, err error) {
	parse := func(name, date string) (time.Time, error) {
		parsed, err := time.Parse(time.DateOnly, date)
		if err != nil {
			return parsed, fmt.Errorf("%s must be in YYYY-MM-DD format, got %q", name, date)
		}
		if parsed.After(today) {
			return parsed, fmt.Errorf("%s can't be after today, %s", name, today.Format(time.DateOnly))
		}
		return parsed, nil
	}

	to = today
	if date := strings.TrimSpace(args.Date); date != "" {
		if to, err = parse("date", date); err != nil {
			return from, to, err
		}
	}
	date := strings.TrimSpace(args.From)
	if date == "" {
		return to.AddDate(0, 0, 1-clamp(args.Days, statsDefaultDays, statsMaxDays)), to, nil
	}
	if from, err = parse("from", date); err != nil {
		return from, to, err
	}
	if from.After(to) {
		return from, to, fmt.Errorf("from, %s, can't be after date, %s", date, to.Format(time.DateOnly))
	}
	if earliest := to.AddDate(0, 0, 1-statsMaxDays); from.Before(earliest) {
		from = earliest
	}
	return from, to, nil
}

// userStats gets the message stats of people in the room since counting began, with everything else counted
// of them since that began later
func userStats(ctx context.Context, roomID string, request statsRequest, people statsPeople, today time.Time) (string, error) {
	totals, err := db.GetRoomMessageTotals(ctx, roomID)
	if err != nil {
		return "", fmt.Errorf("failed to get the room's message totals: %w", err)
	}
	stats, err := db.GetRankedMessageStats(ctx, roomID, request.userIDs)
	if err != nil {
		return "", fmt.Errorf("failed to get message stats: %w", err)
	}
	result := formatUserStats(request.userIDs, stats, totals, people, botLocation())

	everyone, period, err := periodStats(ctx, roomID, time.Time{}, time.Time{}, today)
	if err != nil {
		return "", err
	}
	if period.first == nil {
		return result, nil
	}
	if len(request.userIDs) > statsMaxDetailedUsers {
		return result + fmt.Sprintf("\nReplies, reactions, media and more have been counted since %s: give that as from to get them for this many people.",
			period.first.Format(time.DateOnly)), nil
	}
	return result + "\n\nWith everything that has been counted since later:\n" + formatUserPeriodStats(request.userIDs, everyone, period, people), nil
}

// topStats gets the people who have sent the most in the room
func topStats(ctx context.Context, roomID, rankBy string, limit int, people statsPeople) (string, error) {
	totals, err := db.GetRoomMessageTotals(ctx, roomID)
	if err != nil {
		return "", fmt.Errorf("failed to get the room's message totals: %w", err)
	}
	stats, err := db.GetTopMessageStats(ctx, roomID, rankBy, limit)
	if err != nil {
		return "", fmt.Errorf("failed to get the top message stats: %w", err)
	}
	return formatTopStats(stats, totals, rankBy, people, botLocation()), nil
}

// periodStats gets what everyone sent in the room over a period, and the period itself, which starts on the
// first counted day if that's later than from. A zero from and to ask for everything since then.
func periodStats(ctx context.Context, roomID string, from, to, today time.Time) ([]db.PersonPeriodStats, statsPeriod, error) {
	first, err := db.GetFirstDetailedStatDate(ctx, roomID)
	if err != nil {
		return nil, statsPeriod{}, fmt.Errorf("failed to get the first day counted by person: %w", err)
	}
	if to.IsZero() {
		to = today
	}
	period := newStatsPeriod(first, from, to, today)
	if first == nil || to.Before(*first) {
		return nil, period, nil
	}
	everyone, err := db.GetPeriodStats(ctx, roomID, period.from, to)
	if err != nil {
		return nil, period, fmt.Errorf("failed to get the period's stats: %w", err)
	}
	return everyone, period, nil
}

// userPeriodStats gets what people sent in the room over a period
func userPeriodStats(ctx context.Context, roomID string, request statsRequest, people statsPeople, today time.Time) (string, error) {
	everyone, period, err := periodStats(ctx, roomID, request.from, request.to, today)
	if err != nil {
		return "", err
	}
	return formatUserPeriodStats(request.userIDs, everyone, period, people), nil
}

// topPeriodStats gets the people with the most of something in the room over a period
func topPeriodStats(ctx context.Context, roomID string, request statsRequest, people statsPeople, today time.Time) (string, error) {
	everyone, period, err := periodStats(ctx, roomID, request.from, request.to, today)
	if err != nil {
		return "", err
	}
	return formatTopPeriodStats(everyone, period, request.rankBy, request.limit, people), nil
}

// roomTimes gets when the room's messages were sent over a period
func roomTimes(ctx context.Context, roomID string, from, to time.Time) (string, error) {
	first, err := db.GetFirstRoomStatDate(ctx, roomID)
	if err != nil {
		return "", fmt.Errorf("failed to get the first counted day: %w", err)
	}
	firstHours, err := db.GetFirstDetailedStatDate(ctx, roomID)
	if err != nil {
		return "", fmt.Errorf("failed to get the first day counted by the hour: %w", err)
	}
	days, err := db.GetRoomDailyStats(ctx, roomID, from, to)
	if err != nil {
		return "", fmt.Errorf("failed to get the daily counts: %w", err)
	}
	hours, err := db.GetRoomHours(ctx, roomID, from, to)
	if err != nil {
		return "", fmt.Errorf("failed to get the hourly counts: %w", err)
	}
	return formatTimes(days, hours, first, firstHours, from, to, botLocation()), nil
}

// roomActivity gets the room's counts over a period
func roomActivity(ctx context.Context, roomID string, from, to, today time.Time) (string, error) {
	first, err := db.GetFirstRoomStatDate(ctx, roomID)
	if err != nil {
		return "", fmt.Errorf("failed to get the first counted day: %w", err)
	}
	days, err := db.GetRoomDailyStats(ctx, roomID, from, to)
	if err != nil {
		return "", fmt.Errorf("failed to get the daily counts: %w", err)
	}
	return formatActivity(days, first, from, to, today), nil
}

// statsPeople names the people in message stats the way the room knows them
type statsPeople struct {
	// members is nil when the room's members aren't known
	members map[string]RoomMember
}

func newStatsPeople(members []RoomMember) statsPeople {
	if members == nil {
		return statsPeople{}
	}
	byID := make(map[string]RoomMember, len(members))
	for _, member := range members {
		byID[member.UserID] = member
	}
	return statsPeople{members: byID}
}

// label is how someone is shown: the way the room's members are, and by user ID when they aren't
// in the room or its members aren't known
func (p statsPeople) label(userID string) string {
	if p.members == nil {
		return userID
	}
	member, ok := p.members[userID]
	if !ok {
		return userID + " (not in the room)"
	}
	return member.label()
}

// isBot reports whether someone is the bot, whose own messages aren't counted
func (p statsPeople) isBot(userID string) bool {
	return p.members[userID].IsBot
}

// totalsLine sums up what has been counted in the room
func totalsLine(totals db.RoomMessageTotals, loc *time.Location) string {
	return fmt.Sprintf("Counting text messages since %s, %s sent %s, %s and %s in this room.",
		totals.CountedSince.In(loc).Format(time.DateOnly), countOf(totals.PeopleCount, "person has", "people have"),
		countOf(totals.MessageCount, "message", "messages"), countOf(totals.WordCount, "word", "words"),
		countOf(totals.CharacterCount, "character", "characters"))
}

// formatUserStats renders the message stats of people in the room, in the order they were asked
// for. stats holds those of them who have anything counted.
func formatUserStats(userIDs []string, stats []db.RankedMessageStats, totals db.RoomMessageTotals, people statsPeople, loc *time.Location) string {
	if totals.CountedSince == nil {
		return noStatsYet
	}
	byID := make(map[string]db.RankedMessageStats, len(stats))
	for _, s := range stats {
		byID[s.UserID] = s
	}

	var b strings.Builder
	b.WriteString(totalsLine(totals, loc) + "\n")
	for _, userID := range userIDs {
		s, ok := byID[userID]
		switch {
		case ok:
			fmt.Fprintf(&b, "- %s: %s (%s of the room's, #%d of %d), %s and %s, %.1f words and %.1f characters a message. First counted %s, last message %s.\n",
				people.label(userID), countOf(s.MessageCount, "message", "messages"),
				percent(s.MessageCount, totals.MessageCount), s.Rank, totals.PeopleCount,
				countOf(s.WordCount, "word", "words"), countOf(s.CharacterCount, "character", "characters"),
				perMessage(s.WordCount, s.MessageCount), perMessage(s.CharacterCount, s.MessageCount),
				s.FirstSeen.In(loc).Format(statsTimeLayout), s.LastSeen.In(loc).Format(statsTimeLayout))
		case people.isBot(userID):
			fmt.Fprintf(&b, "- %s: your own messages aren't counted.\n", people.label(userID))
		default:
			fmt.Fprintf(&b, "- %s: no messages counted.\n", people.label(userID))
		}
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// formatTopStats renders the people who have sent the most in the room, most first
func formatTopStats(stats []db.RankedMessageStats, totals db.RoomMessageTotals, rankBy string, people statsPeople, loc *time.Location) string {
	if totals.CountedSince == nil {
		return noStatsYet
	}

	var b strings.Builder
	fmt.Fprintf(&b, "%s The ones with the most %s:\n", totalsLine(totals, loc), rankBy)
	for _, s := range stats {
		messages, words := countOf(s.MessageCount, "message", "messages"), countOf(s.WordCount, "word", "words")
		if rankBy == db.RankByWords {
			fmt.Fprintf(&b, "%d. %s: %s (%s), %s\n", s.Rank, people.label(s.UserID), words, percent(s.WordCount, totals.WordCount), messages)
		} else {
			fmt.Fprintf(&b, "%d. %s: %s (%s), %s\n", s.Rank, people.label(s.UserID), messages, percent(s.MessageCount, totals.MessageCount), words)
		}
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// statsPeriod is the days people's counts are given for
type statsPeriod struct {
	from, to, today time.Time
	// first is the first day anything was counted by person in the room, nil if nothing has been, and
	// late says the period was to start before it
	first *time.Time
	late  bool
}

// newStatsPeriod is a period that starts no earlier than the first counted day, and on it when from is zero
func newStatsPeriod(first *time.Time, from, to, today time.Time) statsPeriod {
	period := statsPeriod{from: from, to: to, today: today, first: first}
	if first != nil && from.Before(*first) {
		period.from, period.late = *first, !from.IsZero()
	}
	return period
}

// nothing explains why there are no counts for the period, empty when there may be some
func (p statsPeriod) nothing() string {
	switch {
	case p.first == nil:
		return "Nothing has been counted by day for the people of this room yet."
	case p.to.Before(*p.first):
		return fmt.Sprintf("What people send has been counted by day in this room only since %s. Without a period, "+
			"users and top give the messages and words counted before that too.", p.first.Format(time.DateOnly))
	}
	return ""
}

// label names the period, and says when it starts later than it was asked to
func (p statsPeriod) label() string {
	label := "From " + p.from.Format(time.DateOnly) + " to " + p.to.Format(time.DateOnly)
	if p.from.Equal(p.to) {
		label = "On " + p.from.Format(time.DateOnly)
	}
	if p.to.Equal(p.today) {
		label += " (today, so far)"
	}
	if p.late {
		label = fmt.Sprintf("What people send has been counted by day in this room only since %s, so the period starts then.\n%s",
			p.first.Format(time.DateOnly), label)
	}
	return label
}

// periodTotals sums up what everyone sent over a period, and counts those who sent any text messages
func periodTotals(everyone []db.PersonPeriodStats) (total db.StatCounts, writers int) {
	for _, person := range everyone {
		total.Add(person.StatCounts)
		if person.Messages > 0 {
			writers++
		}
	}
	return total, writers
}

// formatUserPeriodStats renders what people sent in the room over a period, in the order they were asked
// for. everyone holds all who had anything counted in it.
func formatUserPeriodStats(userIDs []string, everyone []db.PersonPeriodStats, period statsPeriod, people statsPeople) string {
	if nothing := period.nothing(); nothing != "" {
		return nothing
	}
	byID := make(map[string]db.PersonPeriodStats, len(everyone))
	for _, person := range everyone {
		byID[person.UserID] = person
	}
	ranks := make(map[string]int, len(everyone))
	for _, person := range db.RankPeople(everyone, db.RankByMessages) {
		ranks[person.UserID] = person.Rank
	}
	total, writers := periodTotals(everyone)

	var b strings.Builder
	fmt.Fprintf(&b, "%s, %s sent %s and %s in this room.\n", period.label(), countOf(writers, "person", "people"),
		countOf(total.Messages, "text message", "text messages"), countOf(total.Words, "word", "words"))
	for _, userID := range userIDs {
		person, ok := byID[userID]
		switch {
		case !ok && people.isBot(userID):
			fmt.Fprintf(&b, "- %s: your own messages aren't counted.\n", people.label(userID))
			continue
		case !ok:
			fmt.Fprintf(&b, "- %s: nothing counted.\n", people.label(userID))
			continue
		}
		fmt.Fprintf(&b, "- %s: ", people.label(userID))
		if person.Messages > 0 {
			fmt.Fprintf(&b, "%s (%s of the room's, #%d of %d), %s. ", countOf(person.Messages, "text message", "text messages"),
				percent(person.Messages, total.Messages), ranks[userID], writers, countOf(person.Words, "word", "words"))
		} else {
			b.WriteString("No text messages. ")
		}
		if person.ActiveDays > 0 {
			fmt.Fprintf(&b, "Active on %s, at most %d in a row. ", countOf(person.ActiveDays, "day", "days"), person.LongestStreak)
		}
		if details := DescribeDetails(person.StatCounts); details != "" {
			fmt.Fprintf(&b, "Also %s. ", details)
		}
		b.WriteString("\n")
	}
	return strings.ReplaceAll(strings.TrimSpace(b.String()), " \n", "\n")
}

// DescribeDetails lists the counts besides text messages, words and characters, leaving out the zeros. It's
// brief, so that a result with statsMaxUsers people in it stays within what later turns replay whole.
func DescribeDetails(counts db.StatCounts) string {
	var parts []string
	for _, count := range []struct {
		n         int
		one, many string
	}{
		{counts.ConversationStarts, "conversation started", "conversations started"},
		{counts.Replies, "reply", "replies"},
		{counts.RepliesReceived, "reply received", "replies received"},
		{counts.ThreadMessages, "in a thread", "in threads"},
		{counts.Links, "with a link", "with links"},
		{counts.Questions, "with a question", "with questions"},
		{counts.Emoji, "emoji", "emoji"},
		{counts.Emotes, "with /me", "with /me"},
		{counts.Images, "image", "images"},
		{counts.Videos, "video", "videos"},
		{counts.Audio, "audio", "audio"},
		{counts.Files, "file", "files"},
		{counts.Stickers, "sticker", "stickers"},
		{counts.Reactions, "reaction given", "reactions given"},
		{counts.ReactionsReceived, "reaction received", "reactions received"},
		{counts.Edits, "edit", "edits"},
		{counts.BotMessages, "to the bot", "to the bot"},
	} {
		if count.n > 0 {
			parts = append(parts, countOf(count.n, count.one, count.many))
		}
	}
	if counts.LongestMessage > 0 {
		parts = append(parts, "a longest message of "+countOf(counts.LongestMessage, "character", "characters"))
	}
	return strings.Join(parts, ", ")
}

// rankingUnits are what each ranking over a period counts, one of it and many
var rankingUnits = map[string][2]string{
	db.RankByMessages:          {"text message", "text messages"},
	db.RankByWords:             {"word", "words"},
	db.RankByActiveDays:        {"active day", "active days"},
	db.RankByStreak:            {"active day in a row", "active days in a row"},
	db.RankByLongestMessage:    {"character in one message", "characters in one message"},
	db.RankByConversations:     {"conversation started", "conversations started"},
	db.RankByReplies:           {"reply", "replies"},
	db.RankByRepliesReceived:   {"reply received", "replies received"},
	db.RankByThreadMessages:    {"thread message", "thread messages"},
	db.RankByLinks:             {"message with a link", "messages with links"},
	db.RankByQuestions:         {"message with a question", "messages with questions"},
	db.RankByEmoji:             {"emoji", "emoji"},
	db.RankByEmotes:            {"/me message", "/me messages"},
	db.RankByMedia:             {"image, video, audio or file", "images, videos, audio and files"},
	db.RankByStickers:          {"sticker", "stickers"},
	db.RankByReactions:         {"reaction given", "reactions given"},
	db.RankByReactionsReceived: {"reaction received", "reactions received"},
	db.RankByEdits:             {"edit", "edits"},
	db.RankByBotMessages:       {"message to you", "messages to you"},
}

// formatTopPeriodStats renders the people with the most of something over a period, most first. everyone
// holds all who had anything counted in it.
func formatTopPeriodStats(everyone []db.PersonPeriodStats, period statsPeriod, rankBy string, limit int, people statsPeople) string {
	if nothing := period.nothing(); nothing != "" {
		return nothing
	}
	unit := rankingUnits[rankBy]
	ranked := db.RankPeople(everyone, rankBy)
	if len(ranked) == 0 {
		return fmt.Sprintf("%s, nobody in this room had any %s.", period.label(), unit[1])
	}

	// Days and longest messages can't be added up across people
	summed := rankBy != db.RankByActiveDays && rankBy != db.RankByStreak && rankBy != db.RankByLongestMessage
	total := 0
	for _, person := range ranked {
		total += person.Count(rankBy)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "%s, the ones with the most %s in this room", period.label(), unit[1])
	if summed {
		fmt.Fprintf(&b, ", of %d in all by %s", total, countOf(len(ranked), "person", "people"))
	}
	b.WriteString(":\n")
	for _, person := range ranked[:min(limit, len(ranked))] {
		n := person.Count(rankBy)
		fmt.Fprintf(&b, "%d. %s: %d", person.Rank, people.label(person.UserID), n)
		if summed {
			fmt.Fprintf(&b, " (%s)", percent(n, total))
		}
		b.WriteString("\n")
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// formatTimes renders when the room's text messages were sent over a period: by the weekday, from the counts
// of its days, and by the hour, nil when too few people wrote for them to be told. first and firstHours are the first days counted by day and by the hour, nil
// if none has been.
func formatTimes(days []db.RoomDailyStats, hours []int, first, firstHours *time.Time, from, to time.Time, loc *time.Location) string {
	if first == nil {
		return noStatsYet
	}
	if to.Before(*first) {
		return fmt.Sprintf("Nothing was counted in this room before %s, the first day anything was counted here.",
			first.Format(time.DateOnly))
	}
	if from.Before(*first) {
		from = *first
	}

	// Each weekday's average, over all of its days in the period, the quiet ones too
	var messages, counted [7]int
	for day := from; !day.After(to); day = day.AddDate(0, 0, 1) {
		counted[day.Weekday()]++
	}
	total := 0
	for _, day := range days {
		messages[day.StatDate.Weekday()] += day.MessageCount
		total += day.MessageCount
	}
	if total == 0 {
		return fmt.Sprintf("No text messages were counted in this room from %s to %s.", from.Format(time.DateOnly), to.Format(time.DateOnly))
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Text messages in this room by weekday, from %s to %s: %s in all.\n", from.Format(time.DateOnly),
		to.Format(time.DateOnly), countOf(total, "message", "messages"))
	for i := range 7 {
		// From Monday on
		weekday := time.Weekday((i + 1) % 7)
		if counted[weekday] == 0 {
			continue
		}
		fmt.Fprintf(&b, "- %s: %d (%s), %.1f a day\n", weekday.String()[:3], messages[weekday], percent(messages[weekday], total),
			float64(messages[weekday])/float64(counted[weekday]))
	}

	if firstHours == nil || to.Before(*firstHours) {
		b.WriteString("Nothing was counted by the hour in this period.")
		return b.String()
	}
	if hours == nil {
		fmt.Fprintf(&b, "The hours are told only for a period in which at least %d people wrote, so that they never show when one person is around.",
			db.MinHourWriters)
		return b.String()
	}
	if from.Before(*firstHours) {
		from = *firstHours
	}
	byHour := 0
	for _, n := range hours {
		byHour += n
	}
	fmt.Fprintf(&b, "By the hour of the day (%s), from %s to %s: %s in all.\n", loc, from.Format(time.DateOnly), to.Format(time.DateOnly),
		countOf(byHour, "message", "messages"))
	for hour, n := range hours {
		if n > 0 {
			fmt.Fprintf(&b, "- %02d-%02d: %d (%s)\n", hour, (hour+1)%24, n, percent(n, byHour))
		}
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// formatActivity renders the room's counts over a period: day by day, or month by month for a
// period longer than statsMaxDailyDays. days holds the days of the period on which anything was
// counted, and first is the first day anything was counted on in the room, nil if nothing has been.
func formatActivity(days []db.RoomDailyStats, first *time.Time, from, to, today time.Time) string {
	if first == nil {
		return noStatsYet
	}
	if to.Before(*first) {
		return fmt.Sprintf("Nothing was counted in this room before %s, the first day anything was counted here.",
			first.Format(time.DateOnly))
	}

	var b strings.Builder
	if from.Before(*first) {
		fmt.Fprintf(&b, "Nothing was counted in this room before %s, so the period starts then.\n", first.Format(time.DateOnly))
		from = *first
	}

	byDate := make(map[string]db.RoomDailyStats, len(days))
	var total, busiest db.RoomDailyStats
	for _, day := range days {
		byDate[day.StatDate.Format(time.DateOnly)] = day
		addCounts(&total, day)
		if day.MessageCount > busiest.MessageCount {
			busiest = day
		}
	}

	if from.Equal(to) {
		fmt.Fprintf(&b, "Text messages in this room on %s: %s.%s", statsDayLabel(from, today), fullCounts(total), botReactions(total))
		return b.String()
	}
	if total.MessageCount == 0 {
		fmt.Fprintf(&b, "No text messages were counted in this room from %s to %s.%s", from.Format(time.DateOnly), to.Format(time.DateOnly),
			botReactions(total))
		return b.String()
	}

	dayCount := int(to.Sub(from)/(24*time.Hour)) + 1
	unit := "day"
	if dayCount > statsMaxDailyDays {
		unit = "month"
	}
	fmt.Fprintf(&b, "Text messages in this room per %s, from %s to %s: %s in all, %.1f messages a day. The busiest day was %s, with %s.%s\n",
		unit, from.Format(time.DateOnly), to.Format(time.DateOnly), fullCounts(total),
		float64(total.MessageCount)/float64(dayCount), statsDayLabel(busiest.StatDate, today),
		countOf(busiest.MessageCount, "message", "messages"), botReactions(total))

	if dayCount <= statsMaxDailyDays {
		for day := from; !day.After(to); day = day.AddDate(0, 0, 1) {
			fmt.Fprintf(&b, "- %s: %s\n", statsDayLabel(day, today), activityCounts(byDate[day.Format(time.DateOnly)]))
		}
		return strings.TrimSuffix(b.String(), "\n")
	}

	// A month the period covers only part of says how much of it
	type month struct {
		start time.Time
		days  int
		stats db.RoomDailyStats
	}
	var months []month
	for day := from; !day.After(to); day = day.AddDate(0, 0, 1) {
		if len(months) == 0 || day.Day() == 1 {
			months = append(months, month{start: time.Date(day.Year(), day.Month(), 1, 0, 0, 0, 0, time.UTC)})
		}
		current := &months[len(months)-1]
		current.days++
		addCounts(&current.stats, byDate[day.Format(time.DateOnly)])
	}
	for _, m := range months {
		label := m.start.Format("2006-01")
		if length := m.start.AddDate(0, 1, -1).Day(); m.days < length {
			label += fmt.Sprintf(" (%d of %d days)", m.days, length)
		}
		fmt.Fprintf(&b, "- %s: %s\n", label, activityCounts(m.stats))
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// botReactions says how many reactions the bot's own messages got, empty when none did
func botReactions(stats db.RoomDailyStats) string {
	if stats.BotReactionCount == 0 {
		return ""
	}
	return fmt.Sprintf(" Your own messages got %s.", countOf(stats.BotReactionCount, "reaction", "reactions"))
}

// addCounts adds a day's counts to a sum
func addCounts(sum *db.RoomDailyStats, day db.RoomDailyStats) {
	sum.MessageCount += day.MessageCount
	sum.WordCount += day.WordCount
	sum.CharacterCount += day.CharacterCount
	sum.BotReactionCount += day.BotReactionCount
}

// statsDayLabel names a day, marking today, whose counts are still growing
func statsDayLabel(day, today time.Time) string {
	label := day.Format("Mon 2006-01-02")
	if day.Equal(today) {
		label += " (today, so far)"
	}
	return label
}

// fullCounts writes out every count of a day or a period
func fullCounts(stats db.RoomDailyStats) string {
	if stats.MessageCount == 0 {
		return "no messages"
	}
	return fmt.Sprintf("%s, %s and %s", countOf(stats.MessageCount, "message", "messages"),
		countOf(stats.WordCount, "word", "words"), countOf(stats.CharacterCount, "character", "characters"))
}

// activityCounts writes out the counts of a day or a month in a list of them
func activityCounts(stats db.RoomDailyStats) string {
	if stats.MessageCount == 0 {
		return "no messages"
	}
	return countOf(stats.MessageCount, "message", "messages") + ", " + countOf(stats.WordCount, "word", "words")
}

// countOf writes out a count of something
func countOf(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// percent is a part's share of a whole
func percent(part, whole int) string {
	if whole == 0 {
		return "0%"
	}
	return fmt.Sprintf("%.1f%%", float64(part)*100/float64(whole))
}

// perMessage averages a count over a number of messages
func perMessage(n, messages int) float64 {
	if messages == 0 {
		return 0
	}
	return float64(n) / float64(messages)
}
