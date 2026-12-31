package db

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog/log"
)

// StatCounts counts what someone sent: how much and of what kind, never what it said
type StatCounts struct {
	// Messages, Words and Characters are of text messages, as MessageStats and RoomDailyStats count them
	Messages   int `db:"message_count"`
	Words      int `db:"word_count"`
	Characters int `db:"character_count"`
	// LongestMessage is how many characters the longest text message had
	LongestMessage int `db:"longest_message"`
	// ConversationStarts are the messages of any kind sent once the room had been quiet for hours
	ConversationStarts int `db:"conversation_start_count"`
	// Replies and ThreadMessages are messages of any kind that reply to another, and that are in a
	// thread
	Replies        int `db:"reply_count"`
	ThreadMessages int `db:"thread_count"`
	// RepliesReceived are the replies others sent to their messages
	RepliesReceived int `db:"reply_received_count"`
	// Links and Questions are the text messages with a link in them, and with a question
	Links     int `db:"link_count"`
	Questions int `db:"question_count"`
	// Emoji is how many emoji the text messages had
	Emoji int `db:"emoji_count"`
	// Emotes are the messages sent with /me, which aren't among Messages
	Emotes   int `db:"emote_count"`
	Images   int `db:"image_count"`
	Videos   int `db:"video_count"`
	Audio    int `db:"audio_count"`
	Files    int `db:"file_count"`
	Stickers int `db:"sticker_count"`
	// Reactions are the ones they gave, and ReactionsReceived the ones others gave to their messages
	Reactions         int `db:"reaction_count"`
	ReactionsReceived int `db:"reaction_received_count"`
	Edits             int `db:"edit_count"`
	// BotMessages are the messages of any kind the bot's chat took as addressed to it
	BotMessages int `db:"bot_message_count"`
	// Commands are the text messages that were a command to the bot, such as !remind
	Commands int `db:"command_count"`
}

// IsMessage reports whether these count a message of any kind, rather than a reaction or an edit alone
func (c StatCounts) IsMessage() bool {
	return c.Messages+c.Emotes+c.Media()+c.Stickers > 0
}

// Media is the images, videos, audio and other files together
func (c StatCounts) Media() int {
	return c.Images + c.Videos + c.Audio + c.Files
}

// Add adds other counts to these
func (c *StatCounts) Add(other StatCounts) {
	c.Messages += other.Messages
	c.Words += other.Words
	c.Characters += other.Characters
	c.LongestMessage = max(c.LongestMessage, other.LongestMessage)
	c.ConversationStarts += other.ConversationStarts
	c.Replies += other.Replies
	c.RepliesReceived += other.RepliesReceived
	c.ThreadMessages += other.ThreadMessages
	c.Links += other.Links
	c.Questions += other.Questions
	c.Emoji += other.Emoji
	c.Emotes += other.Emotes
	c.Images += other.Images
	c.Videos += other.Videos
	c.Audio += other.Audio
	c.Files += other.Files
	c.Stickers += other.Stickers
	c.Reactions += other.Reactions
	c.ReactionsReceived += other.ReactionsReceived
	c.Edits += other.Edits
	c.BotMessages += other.BotMessages
	c.Commands += other.Commands
}

// TextCounts counts a text message, the way every message statistic does
func TextCounts(messageText string) StatCounts {
	characters := countCharacters(messageText)
	return StatCounts{Messages: 1, Words: countWords(messageText), Characters: characters, LongestMessage: characters}
}

// PersonPeriodStats is what someone sent in a room over a period
type PersonPeriodStats struct {
	UserID string `db:"user_id"`
	// ActiveDays is on how many days they sent anything, and LongestStreak the most of those in a row.
	// A day on which they only reacted or edited isn't one.
	ActiveDays    int `db:"active_days"`
	LongestStreak int `db:"longest_streak"`
	StatCounts
}

// RankedPersonStats is what someone sent over a period, with their place among everyone counted in it
type RankedPersonStats struct {
	PersonPeriodStats
	// Rank is their place in the ranking. People with the same count share a place.
	Rank int
}

// What the people of a room can be ranked by over a period, besides RankByMessages and RankByWords
const (
	RankByActiveDays        = "active_days"
	RankByStreak            = "streak"
	RankByLongestMessage    = "longest_message"
	RankByConversations     = "conversations_started"
	RankByReplies           = "replies"
	RankByRepliesReceived   = "replies_received"
	RankByThreadMessages    = "thread_messages"
	RankByLinks             = "links"
	RankByQuestions         = "questions"
	RankByEmoji             = "emoji"
	RankByEmotes            = "emotes"
	RankByMedia             = "media"
	RankByStickers          = "stickers"
	RankByReactions         = "reactions"
	RankByReactionsReceived = "reactions_received"
	RankByEdits             = "edits"
	RankByBotMessages       = "bot_messages"
)

// PeriodRankings are the rankings of people over a period, in the order they're listed
var PeriodRankings = []string{
	RankByMessages, RankByWords, RankByLongestMessage, RankByActiveDays, RankByStreak, RankByConversations, RankByReplies,
	RankByRepliesReceived, RankByThreadMessages, RankByLinks, RankByQuestions, RankByEmoji, RankByEmotes, RankByMedia, RankByStickers, RankByReactions, RankByReactionsReceived,
	RankByEdits, RankByBotMessages,
}

// Count is someone's count in one of the PeriodRankings, 0 for any other
func (p PersonPeriodStats) Count(rankBy string) int {
	switch rankBy {
	case RankByMessages:
		return p.Messages
	case RankByWords:
		return p.Words
	case RankByActiveDays:
		return p.ActiveDays
	case RankByStreak:
		return p.LongestStreak
	case RankByLongestMessage:
		return p.LongestMessage
	case RankByConversations:
		return p.ConversationStarts
	case RankByReplies:
		return p.Replies
	case RankByRepliesReceived:
		return p.RepliesReceived
	case RankByThreadMessages:
		return p.ThreadMessages
	case RankByLinks:
		return p.Links
	case RankByQuestions:
		return p.Questions
	case RankByEmoji:
		return p.Emoji
	case RankByEmotes:
		return p.Emotes
	case RankByMedia:
		return p.Media()
	case RankByStickers:
		return p.Stickers
	case RankByReactions:
		return p.Reactions
	case RankByReactionsReceived:
		return p.ReactionsReceived
	case RankByEdits:
		return p.Edits
	case RankByBotMessages:
		return p.BotMessages
	}
	return 0
}

// RankPeople ranks the people of a period by one of the PeriodRankings, most first, leaving out those
// with none of it
func RankPeople(people []PersonPeriodStats, rankBy string) []RankedPersonStats {
	var ranked []RankedPersonStats
	for _, person := range people {
		if person.Count(rankBy) > 0 {
			ranked = append(ranked, RankedPersonStats{PersonPeriodStats: person})
		}
	}
	slices.SortFunc(ranked, func(a, b RankedPersonStats) int {
		return cmp.Or(cmp.Compare(b.Count(rankBy), a.Count(rankBy)), cmp.Compare(a.UserID, b.UserID))
	})
	for i := range ranked {
		ranked[i].Rank = i + 1
		if i > 0 && ranked[i].Count(rankBy) == ranked[i-1].Count(rankBy) {
			ranked[i].Rank = ranked[i-1].Rank
		}
	}
	return ranked
}

// AddPersonStats adds to what someone sent in a room on the day of the given time, in the bot's time
// zone
func AddPersonStats(ctx context.Context, roomID, userID string, at time.Time, counts StatCounts) error {
	day := StatDate(at)
	_, err := pool.Exec(ctx, `
		INSERT INTO person_daily_stats AS s (room_id, user_id, stat_date, message_count, word_count, character_count,
			reply_count, thread_count, link_count, question_count, image_count, video_count, audio_count, file_count,
			sticker_count, reaction_count, reaction_received_count, edit_count, emoji_count, emote_count, bot_message_count,
			longest_message, conversation_start_count, reply_received_count, command_count)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25)
		ON CONFLICT (room_id, stat_date, user_id) DO UPDATE SET
			message_count = s.message_count + excluded.message_count,
			word_count = s.word_count + excluded.word_count,
			character_count = s.character_count + excluded.character_count,
			reply_count = s.reply_count + excluded.reply_count,
			thread_count = s.thread_count + excluded.thread_count,
			link_count = s.link_count + excluded.link_count,
			question_count = s.question_count + excluded.question_count,
			image_count = s.image_count + excluded.image_count,
			video_count = s.video_count + excluded.video_count,
			audio_count = s.audio_count + excluded.audio_count,
			file_count = s.file_count + excluded.file_count,
			sticker_count = s.sticker_count + excluded.sticker_count,
			reaction_count = s.reaction_count + excluded.reaction_count,
			reaction_received_count = s.reaction_received_count + excluded.reaction_received_count,
			edit_count = s.edit_count + excluded.edit_count,
			emoji_count = s.emoji_count + excluded.emoji_count,
			emote_count = s.emote_count + excluded.emote_count,
			bot_message_count = s.bot_message_count + excluded.bot_message_count,
			longest_message = GREATEST(s.longest_message, excluded.longest_message),
			conversation_start_count = s.conversation_start_count + excluded.conversation_start_count,
			reply_received_count = s.reply_received_count + excluded.reply_received_count,
			command_count = s.command_count + excluded.command_count
	`, roomID, userID, day, counts.Messages, counts.Words, counts.Characters, counts.Replies, counts.ThreadMessages,
		counts.Links, counts.Questions, counts.Images, counts.Videos, counts.Audio, counts.Files, counts.Stickers,
		counts.Reactions, counts.ReactionsReceived, counts.Edits, counts.Emoji, counts.Emotes, counts.BotMessages,
		counts.LongestMessage, counts.ConversationStarts, counts.RepliesReceived, counts.Commands)
	if err != nil {
		log.Error().Ctx(ctx).Err(err).
			Str("room_id", roomID).
			Str("user_id", userID).
			Time("stat_date", day).
			Msg("Failed to update person daily stats")
		return err
	}
	return nil
}

// AddRoomHour counts a text message in a room in the hour of the given time, in the bot's time zone
func AddRoomHour(ctx context.Context, roomID string, at time.Time) error {
	day, hour := StatDate(at), at.In(statLocation()).Hour()
	_, err := pool.Exec(ctx, `
		INSERT INTO room_hourly_stats AS s (room_id, stat_date, hour, message_count)
		VALUES ($1, $2, $3, 1)
		ON CONFLICT (room_id, stat_date, hour) DO UPDATE SET message_count = s.message_count + 1
	`, roomID, day, hour)
	if err != nil {
		log.Error().Ctx(ctx).Err(err).
			Str("room_id", roomID).
			Time("stat_date", day).
			Int("hour", hour).
			Msg("Failed to update room hourly stats")
		return err
	}
	return nil
}

// GetPeriodStats returns what everyone sent in a room from one date to another, both included, in the
// order of their user IDs. Someone with nothing counted in the period is left out.
func GetPeriodStats(ctx context.Context, roomID string, from, to time.Time) ([]PersonPeriodStats, error) {
	// Days in a row, less their place among someone's active days, are all the same date
	rows, err := pool.Query(ctx, `
		WITH days AS (
			SELECT *, message_count + emote_count + image_count + video_count + audio_count + file_count + sticker_count > 0 AS active
			FROM person_daily_stats
			WHERE room_id = $1 AND stat_date BETWEEN $2 AND $3
		), numbered AS (
			SELECT user_id, stat_date - (ROW_NUMBER() OVER (PARTITION BY user_id ORDER BY stat_date))::int AS streak
			FROM days
			WHERE active
		), streaks AS (
			SELECT user_id, COUNT(*) AS length
			FROM numbered
			GROUP BY user_id, streak
		)
		SELECT user_id,
			COUNT(*) FILTER (WHERE active) AS active_days,
			COALESCE((SELECT MAX(length) FROM streaks WHERE streaks.user_id = days.user_id), 0) AS longest_streak,
			SUM(message_count) AS message_count,
			SUM(word_count) AS word_count,
			SUM(character_count) AS character_count,
			SUM(reply_count) AS reply_count,
			SUM(thread_count) AS thread_count,
			SUM(link_count) AS link_count,
			SUM(question_count) AS question_count,
			SUM(image_count) AS image_count,
			SUM(video_count) AS video_count,
			SUM(audio_count) AS audio_count,
			SUM(file_count) AS file_count,
			SUM(sticker_count) AS sticker_count,
			SUM(reaction_count) AS reaction_count,
			SUM(reaction_received_count) AS reaction_received_count,
			SUM(edit_count) AS edit_count,
			SUM(emoji_count) AS emoji_count,
			SUM(emote_count) AS emote_count,
			SUM(bot_message_count) AS bot_message_count,
			MAX(longest_message) AS longest_message,
			SUM(conversation_start_count) AS conversation_start_count,
			SUM(reply_received_count) AS reply_received_count,
			SUM(command_count) AS command_count
		FROM days
		GROUP BY user_id
		ORDER BY user_id
	`, roomID, from, to)
	if err != nil {
		log.Error().Ctx(ctx).Err(err).Str("room_id", roomID).Time("from", from).Time("to", to).Msg("Failed to query period stats")
		return nil, err
	}
	people, err := pgx.CollectRows(rows, pgx.RowToStructByName[PersonPeriodStats])
	if err != nil {
		log.Error().Ctx(ctx).Err(err).Str("room_id", roomID).Time("from", from).Time("to", to).Msg("Failed to read period stats")
		return nil, err
	}
	return people, nil
}

// MinHourWriters is how many people have to have written in a period for its hours to be told. With
// fewer, they would be the hours at which one person was around, or the other of two.
const MinHourWriters = 3

// GetRoomHours returns how many text messages were sent in a room in each hour of the day, from one
// date to another, both included. It returns nil when nothing was, or when fewer than MinHourWriters
// people wrote in the period.
func GetRoomHours(ctx context.Context, roomID string, from, to time.Time) ([]int, error) {
	rows, err := pool.Query(ctx, `
		SELECT hour, SUM(message_count)
		FROM room_hourly_stats
		WHERE room_id = $1 AND stat_date BETWEEN $2 AND $3 AND $4 <= (
			SELECT COUNT(DISTINCT user_id)
			FROM person_daily_stats
			WHERE room_id = $1 AND stat_date BETWEEN $2 AND $3 AND message_count > 0
		)
		GROUP BY hour
	`, roomID, from, to, MinHourWriters)
	if err != nil {
		log.Error().Ctx(ctx).Err(err).Str("room_id", roomID).Time("from", from).Time("to", to).Msg("Failed to query room hours")
		return nil, err
	}
	var hours []int
	var hour, messages int
	if _, err := pgx.ForEachRow(rows, []any{&hour, &messages}, func() error {
		if hours == nil {
			hours = make([]int, 24)
		}
		hours[hour] = messages
		return nil
	}); err != nil {
		log.Error().Ctx(ctx).Err(err).Str("room_id", roomID).Time("from", from).Time("to", to).Msg("Failed to read room hours")
		return nil, err
	}
	return hours, nil
}

// GetFirstDetailedStatDate returns the first day anything was counted by person and day in a room, nil
// if nothing has been. It's later than GetFirstRoomStatDate in a room that was counted before that began.
func GetFirstDetailedStatDate(ctx context.Context, roomID string) (*time.Time, error) {
	var first *time.Time
	err := pool.QueryRow(ctx, "SELECT MIN(stat_date) FROM person_daily_stats WHERE room_id = $1", roomID).Scan(&first)
	if err != nil {
		log.Error().Ctx(ctx).Err(err).Str("room_id", roomID).Msg("Failed to get the first detailed stat date")
		return nil, err
	}
	return first, nil
}
