package bot

import (
	"context"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Scrin/siikabot/config"
	"github.com/Scrin/siikabot/db"
	"github.com/Scrin/siikabot/matrix"
	"go.opentelemetry.io/otel/attribute"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// countDetails counts a message, a sticker or a reaction in the statistics by person and day, and a
// text message in the room's by the hour. Only counts are kept of it. The bot's own don't count. It
// counts on the day of the given time, when the event arrived.
func countDetails(ctx context.Context, evt *event.Event, attrs []attribute.KeyValue, arrived time.Time) <-chan struct{} {
	sender := evt.Sender.String()
	counts := statCounts(evt)
	if sender == config.UserID || counts == (db.StatCounts{}) {
		return nil
	}
	roomID := evt.RoomID.String()
	// Worked out here in the sync loop, where messages come in their order
	if counts.IsMessage() && roomActivity.startsConversation(ctx, roomID, arrived) {
		counts.ConversationStarts = 1
	}

	return traced(ctx, "stats.details", attrs, func(ctx context.Context) {
		// Failures are already logged, and one count going missing is no reason to skip the others
		_ = db.AddPersonStats(ctx, roomID, sender, arrived, counts)
		if counts.Messages > 0 {
			_ = db.AddRoomHour(ctx, roomID, arrived)
		}

		// What it reacts or replies to, for counting it to whoever sent that. Who that was is all that's
		// asked, and it isn't kept who reacted or replied to whom.
		var target id.EventID
		var received db.StatCounts
		switch {
		case counts.Reactions > 0:
			target, received = evt.Content.AsReaction().RelatesTo.GetAnnotationID(), db.StatCounts{ReactionsReceived: 1}
		case counts.Replies > 0:
			target, received = evt.Content.AsMessage().RelatesTo.GetNonFallbackReplyTo(), db.StatCounts{RepliesReceived: 1}
		default:
			return
		}
		receiver, err := matrix.EventSender(ctx, roomID, target.String())
		switch {
		case err != nil || receiver == sender:
		case receiver != config.UserID:
			_ = db.AddPersonStats(ctx, roomID, receiver, arrived, received)
		case counts.Reactions > 0:
			// A reply to the bot is among the messages to it (see countToBot)
			_ = db.AddBotReaction(ctx, roomID, arrived)
		}
	})
}

// countTimeout is how long an answer about the statistics waits for the message that asked for it to be counted
const countTimeout = 5 * time.Second

// waitUntilCounted waits until the counting of a message is done, so that an answer about the statistics has the
// message in it. It gives up after countTimeout: an answer short of one message is better than none.
func waitUntilCounted(ctx context.Context, counting ...<-chan struct{}) {
	ctx, cancel := context.WithTimeout(ctx, countTimeout)
	defer cancel()
	for _, done := range counting {
		if done == nil {
			// There was nothing to count
			continue
		}
		select {
		case <-done:
		case <-ctx.Done():
			return
		}
	}
}

// conversationGap is how long a room has to have been quiet for the next message to start a conversation
const conversationGap = 4 * time.Hour

// lastMessages keeps when the latest message from a person arrived in each room. The bot's own don't end
// a silence: a reminder or an alert isn't a conversation.
type lastMessages struct {
	mu sync.Mutex
	at map[string]time.Time
	// before gives when the latest message counted before the bot started was, nil if there is none
	before func(ctx context.Context, roomID string) (*time.Time, error)
}

var roomActivity = &lastMessages{at: make(map[string]time.Time), before: db.GetLastMessageTime}

// startsConversation records a message that arrived in a room, and reports whether the room had been quiet
// for conversationGap before it. It isn't known of the first message ever counted in a room.
func (l *lastMessages) startsConversation(ctx context.Context, roomID string, arrived time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	last, known := l.at[roomID]
	if !known {
		// A failure is already logged
		if before, err := l.before(ctx, roomID); err == nil && before != nil {
			last, known = *before, true
		}
	}
	l.at[roomID] = arrived
	return known && arrived.Sub(last) >= conversationGap
}

// countCommand counts a message that was a command, besides what countDetails counts of it
func countCommand(ctx context.Context, evt *event.Event, attrs []attribute.KeyValue, arrived time.Time) {
	traced(ctx, "stats.command", attrs, func(ctx context.Context) {
		_ = db.AddPersonStats(ctx, evt.RoomID.String(), evt.Sender.String(), arrived, db.StatCounts{Commands: 1})
	})
}

// countToBot counts a message that the chat took as addressed to the bot, besides what countDetails
// counts of it
func countToBot(ctx context.Context, evt *event.Event, attrs []attribute.KeyValue, arrived time.Time) {
	traced(ctx, "stats.to_bot", attrs, func(ctx context.Context) {
		_ = db.AddPersonStats(ctx, evt.RoomID.String(), evt.Sender.String(), arrived, db.StatCounts{BotMessages: 1})
	})
}

// statCounts is what an event adds to its sender's statistics: nothing, for one that isn't counted
func statCounts(evt *event.Event) db.StatCounts {
	if evt.Type == event.EventReaction {
		if evt.Content.AsReaction().RelatesTo.GetAnnotationID() == "" {
			return db.StatCounts{}
		}
		return db.StatCounts{Reactions: 1}
	}

	rel := evt.Content.AsMessage().RelatesTo
	var counts db.StatCounts
	msgtype, _ := evt.Content.Raw["msgtype"].(string)
	switch {
	case evt.Type == event.EventSticker:
		counts.Stickers = 1
	case msgtype == "m.text":
		// Anyone in a room can send a message without a body, or with one that isn't text
		body, ok := evt.Content.Raw["body"].(string)
		if !ok {
			return db.StatCounts{}
		}
		counts = db.TextCounts(body)
		// A link, a question or an emoji in what they quote isn't theirs
		formattedBody, _ := evt.Content.Raw["formatted_body"].(string)
		own, ownFormatted := ownText(body, formattedBody, rel)
		counts.Emoji = countEmoji(own) + strings.Count(ownFormatted, customEmoji)
		if hasLink(own) {
			counts.Links = 1
		}
		if hasQuestion(own) {
			counts.Questions = 1
		}
	case msgtype == "m.emote":
		counts.Emotes = 1
	case msgtype == "m.image":
		counts.Images = 1
	case msgtype == "m.video":
		counts.Videos = 1
	case msgtype == "m.audio":
		counts.Audio = 1
	case msgtype == "m.file":
		counts.Files = 1
	default:
		return db.StatCounts{}
	}

	// An edit changes a message that was already counted
	if rel.GetReplaceID() != "" {
		return db.StatCounts{Edits: 1}
	}
	if rel.GetNonFallbackReplyTo() != "" {
		counts.Replies = 1
	}
	if rel.GetThreadParent() != "" {
		counts.ThreadMessages = 1
	}
	return counts
}

// webLink matches a link in a message's text
var webLink = regexp.MustCompile(`(?i)https?://[^\s<>"]+`)

// hasLink reports whether a text has a link in it. One to a person, a room or a message in Matrix is how
// some clients write a mention, so it doesn't count.
func hasLink(text string) bool {
	for _, link := range webLink.FindAllString(text, -1) {
		if !strings.HasPrefix(strings.ToLower(link), "https://matrix.to/") {
			return true
		}
	}
	return false
}

// hasQuestion reports whether a text has a word that ends in a question mark. One in a link is part of
// its address.
func hasQuestion(text string) bool {
	for _, word := range strings.Fields(webLink.ReplaceAllString(text, " ")) {
		word = strings.TrimRight(word, `!.,:;"'”’)]}*_~`)
		if strings.HasSuffix(word, "?") || strings.HasSuffix(word, "？") {
			return true
		}
	}
	return false
}

// customEmoji marks an image in a message's formatted text as an emoji of the room's or the sender's own
const customEmoji = "data-mx-emoticon"

const (
	zeroWidthJoiner = '\u200d'
	emojiSelector   = '\ufe0f'
)

// emojiSymbols are the characters that are shown as emoji on their own. The rest of Unicode's emoji are
// plain symbols, such as ❤ and ™, unless an emoji selector follows them.
var emojiSymbols = &unicode.RangeTable{
	R16: []unicode.Range16{
		{Lo: 0x231a, Hi: 0x231b, Stride: 1}, {Lo: 0x23e9, Hi: 0x23ec, Stride: 1}, {Lo: 0x23f0, Hi: 0x23f3, Stride: 3},
		{Lo: 0x25fd, Hi: 0x25fe, Stride: 1}, {Lo: 0x2614, Hi: 0x2615, Stride: 1}, {Lo: 0x2648, Hi: 0x2653, Stride: 1},
		{Lo: 0x267f, Hi: 0x267f, Stride: 1}, {Lo: 0x2693, Hi: 0x2693, Stride: 1}, {Lo: 0x26a1, Hi: 0x26a1, Stride: 1},
		{Lo: 0x26aa, Hi: 0x26ab, Stride: 1}, {Lo: 0x26bd, Hi: 0x26be, Stride: 1}, {Lo: 0x26c4, Hi: 0x26c5, Stride: 1},
		{Lo: 0x26ce, Hi: 0x26ce, Stride: 1}, {Lo: 0x26d4, Hi: 0x26d4, Stride: 1}, {Lo: 0x26ea, Hi: 0x26ea, Stride: 1},
		{Lo: 0x26f2, Hi: 0x26f3, Stride: 1}, {Lo: 0x26f5, Hi: 0x26f5, Stride: 1}, {Lo: 0x26fa, Hi: 0x26fa, Stride: 1},
		{Lo: 0x26fd, Hi: 0x26fd, Stride: 1}, {Lo: 0x2705, Hi: 0x2705, Stride: 1}, {Lo: 0x270a, Hi: 0x270b, Stride: 1},
		{Lo: 0x2728, Hi: 0x2728, Stride: 1}, {Lo: 0x274c, Hi: 0x274e, Stride: 2}, {Lo: 0x2753, Hi: 0x2755, Stride: 1},
		{Lo: 0x2757, Hi: 0x2757, Stride: 1}, {Lo: 0x2795, Hi: 0x2797, Stride: 1}, {Lo: 0x27b0, Hi: 0x27bf, Stride: 15},
		{Lo: 0x2b1b, Hi: 0x2b1c, Stride: 1}, {Lo: 0x2b50, Hi: 0x2b55, Stride: 5},
	},
	R32: []unicode.Range32{
		{Lo: 0x1f004, Hi: 0x1f004, Stride: 1}, {Lo: 0x1f0cf, Hi: 0x1f0cf, Stride: 1}, {Lo: 0x1f18e, Hi: 0x1f18e, Stride: 1},
		{Lo: 0x1f191, Hi: 0x1f19a, Stride: 1}, {Lo: 0x1f201, Hi: 0x1f201, Stride: 1}, {Lo: 0x1f21a, Hi: 0x1f21a, Stride: 1},
		{Lo: 0x1f22f, Hi: 0x1f22f, Stride: 1}, {Lo: 0x1f232, Hi: 0x1f236, Stride: 1}, {Lo: 0x1f238, Hi: 0x1f23a, Stride: 1},
		{Lo: 0x1f250, Hi: 0x1f251, Stride: 1}, {Lo: 0x1f300, Hi: 0x1f3fa, Stride: 1}, {Lo: 0x1f400, Hi: 0x1f64f, Stride: 1},
		{Lo: 0x1f680, Hi: 0x1f6ff, Stride: 1}, {Lo: 0x1f7e0, Hi: 0x1f7f0, Stride: 1}, {Lo: 0x1f90c, Hi: 0x1f9ff, Stride: 1},
		{Lo: 0x1fa70, Hi: 0x1faff, Stride: 1},
	},
}

// countEmoji counts the emoji in a text. One made of several characters counts once: a flag, a family, or
// one with a skin tone.
func countEmoji(text string) int {
	count := 0
	var previous rune
	// inEmoji says the previous character was part of an emoji, joined that the next one is part of the
	// same one, and halfFlag that it was the first letter of a flag's two
	var inEmoji, joined, halfFlag bool
	for _, r := range text {
		switch {
		case r == zeroWidthJoiner:
			joined = inEmoji
		case r == emojiSelector || (r >= 0x1f3fb && r <= 0x1f3ff && !joined):
			// The selector and a skin tone make an emoji of the symbol before them, if it isn't one already
			if !inEmoji && previous != 0 && !unicode.IsLetter(previous) && !unicode.IsSpace(previous) {
				count++
				inEmoji = true
			}
		case joined:
			joined = false
		case r >= 0x1f1e6 && r <= 0x1f1ff:
			if halfFlag {
				count++
			}
			halfFlag, inEmoji = !halfFlag, true
			previous = r
			continue
		case unicode.Is(emojiSymbols, r):
			count++
			inEmoji = true
		default:
			inEmoji = false
		}
		halfFlag = false
		previous = r
	}
	return count
}
