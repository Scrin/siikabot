package bot

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Scrin/siikabot/db"
	"maunium.net/go/mautrix/event"
)

func TestStatCounts(t *testing.T) {
	const quote = `"> <@bob:x> where? https://example.org\n\nover there"`
	for _, tt := range []struct {
		name, evtType, content string
		want                   db.StatCounts
	}{
		{"text", "m.room.message", `{"msgtype":"m.text","body":"moi kaikki"}`, db.StatCounts{Messages: 1, Words: 2, Characters: 10, LongestMessage: 10}},
		{"a question with a link", "m.room.message", `{"msgtype":"m.text","body":"seen https://example.org yet?"}`,
			db.StatCounts{Messages: 1, Words: 3, Characters: 29, LongestMessage: 29, Links: 1, Questions: 1}},
		{"a reply", "m.room.message", `{"msgtype":"m.text","body":"yes","m.relates_to":{"m.in_reply_to":{"event_id":"$a"}}}`,
			db.StatCounts{Messages: 1, Words: 1, Characters: 3, LongestMessage: 3, Replies: 1}},
		{"a quoted link and question", "m.room.message", `{"msgtype":"m.text","body":` + quote + `,"m.relates_to":{"m.in_reply_to":{"event_id":"$a"}}}`,
			db.StatCounts{Messages: 1, Words: 6, Characters: 49, LongestMessage: 49, Replies: 1}},
		// A thread's messages name the one before them as a fallback, which isn't a reply
		{"a thread message", "m.room.message",
			`{"msgtype":"m.text","body":"yes","m.relates_to":{"rel_type":"m.thread","event_id":"$a","is_falling_back":true,"m.in_reply_to":{"event_id":"$b"}}}`,
			db.StatCounts{Messages: 1, Words: 1, Characters: 3, LongestMessage: 3, ThreadMessages: 1}},
		{"a reply in a thread", "m.room.message",
			`{"msgtype":"m.image","body":"a.png","m.relates_to":{"rel_type":"m.thread","event_id":"$a","m.in_reply_to":{"event_id":"$b"}}}`,
			db.StatCounts{Images: 1, Replies: 1, ThreadMessages: 1}},
		{"an edit", "m.room.message",
			`{"msgtype":"m.text","body":"* why?","m.new_content":{"msgtype":"m.text","body":"why?"},"m.relates_to":{"rel_type":"m.replace","event_id":"$a"}}`,
			db.StatCounts{Edits: 1}},
		{"emoji", "m.room.message", `{"msgtype":"m.text","body":"moi 👍🏽 :blobcat:","format":"org.matrix.custom.html",` +
			`"formatted_body":"moi 👍🏽 <img data-mx-emoticon src=\"mxc://x/y\" alt=\":blobcat:\">"}`,
			db.StatCounts{Messages: 1, Words: 3, Characters: 16, LongestMessage: 16, Emoji: 2}},
		{"an emote", "m.room.message", `{"msgtype":"m.emote","body":"waves? 👋"}`, db.StatCounts{Emotes: 1}},
		{"a video", "m.room.message", `{"msgtype":"m.video","body":"a.mp4"}`, db.StatCounts{Videos: 1}},
		{"a voice message", "m.room.message", `{"msgtype":"m.audio","body":"a.ogg"}`, db.StatCounts{Audio: 1}},
		{"a file", "m.room.message", `{"msgtype":"m.file","body":"a.pdf"}`, db.StatCounts{Files: 1}},
		{"a sticker", "m.sticker", `{"body":"a cat?","url":"mxc://x/y"}`, db.StatCounts{Stickers: 1}},
		{"a reaction", "m.reaction", `{"m.relates_to":{"rel_type":"m.annotation","event_id":"$a","key":"👍"}}`, db.StatCounts{Reactions: 1}},
		{"a reaction to nothing", "m.reaction", `{}`, db.StatCounts{}},
		{"a notice", "m.room.message", `{"msgtype":"m.notice","body":"a bot says?"}`, db.StatCounts{}},
		{"text without a body", "m.room.message", `{"msgtype":"m.text"}`, db.StatCounts{}},
		{"a body that isn't text", "m.room.message", `{"msgtype":"m.text","body":42}`, db.StatCounts{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			evt := &event.Event{Type: event.Type{Type: tt.evtType, Class: event.MessageEventType}}
			if err := json.Unmarshal([]byte(tt.content), &evt.Content); err != nil {
				t.Fatal(err)
			}
			_ = evt.Content.ParseRaw(evt.Type)
			if got := statCounts(evt); got != tt.want {
				t.Errorf("statCounts() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestHasQuestion(t *testing.T) {
	for text, want := range map[string]bool{
		"mitä kuuluu?":                    true,
		"really?!":                        true,
		`did he say "why?" to you`:        true,
		"(or was it?)":                    true,
		"これは何？":                           true,
		"no question here":                false,
		"see https://example.org/?q=what": false,
		"see https://example.org/search?": false,
		"the a?b operator":                false,
		"":                                false,
	} {
		if got := hasQuestion(text); got != want {
			t.Errorf("hasQuestion(%q) = %v", text, got)
		}
	}
}

func TestHasLink(t *testing.T) {
	for text, want := range map[string]bool{
		"look: HTTPS://example.org/a":                          true,
		"[a page](http://example.org)":                         true,
		"[Alice](https://matrix.to/#/@alice:example.org) moi":  false,
		"https://matrix.to/#/@a:x see https://example.org too": true,
		"example.org has no scheme":                            false,
	} {
		if got := hasLink(text); got != want {
			t.Errorf("hasLink(%q) = %v", text, got)
		}
	}
}

// An emoji counts once, however many characters it's made of, and a plain symbol or digit isn't one
func TestCountEmoji(t *testing.T) {
	for text, want := range map[string]int{
		"":                              0,
		"no emoji: 1, #2, *3 (c) ™ → ✓": 0,
		"😀":                             1,
		"nice😀😀work 🚀":                  3,
		"skin tones 👍🏽👋🏿":               2,
		"on plain symbols ✌🏽☝🏿 ✌\ufe0f":                                         3,
		"a skin tone alone 🏽":                                                   0,
		"a handshake 🧑🏽\u200d🤝\u200d🧑🏿":                                         1,
		"a heart ❤\ufe0f, plain ❤":                                              1,
		"a keycap 1\ufe0f\u20e3":                                                1,
		"flags 🇫🇮🇸🇪":                                                            2,
		"England 🏴\U000e0067\U000e0062\U000e0065\U000e006e\U000e0067\U000e007f": 1,
		"a family 👨\u200d👩\u200d👧\u200d👦 and 🏳\ufe0f\u200d🌈":                    2,
		"a shrug 🤷\u200d♀\ufe0f":                                                1,
		"a couple 👩\u200d❤\ufe0f\u200d👨":                                        1,
		"a burning heart ❤\ufe0f\u200d🔥 and ✅⭐☕":                                4,
	} {
		if got := countEmoji(text); got != want {
			t.Errorf("countEmoji(%q) = %d, want %d", text, got, want)
		}
	}
}

// A message starts a conversation once its room has been quiet for hours, before the bot started included
func TestStartsConversation(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	before := map[string]time.Time{"!quiet:x": start.Add(-conversationGap), "!busy:x": start.Add(-time.Hour)}
	lookups := 0
	activity := &lastMessages{at: map[string]time.Time{}, before: func(_ context.Context, roomID string) (*time.Time, error) {
		lookups++
		if roomID == "!failing:x" {
			return nil, errors.New("no database")
		}
		if last, ok := before[roomID]; ok {
			return &last, nil
		}
		return nil, nil
	}}

	for _, tt := range []struct {
		name, roomID string
		after        time.Duration
		want         bool
	}{
		{"after a silence from before the bot started", "!quiet:x", 0, true},
		{"right after it", "!quiet:x", time.Minute, false},
		{"within the gap", "!quiet:x", conversationGap, false},
		{"after another silence", "!quiet:x", 2 * conversationGap, true},
		{"in a room that was busy", "!busy:x", 0, false},
		{"the first ever counted", "!new:x", 0, false},
		{"later in the new room", "!new:x", conversationGap, true},
		{"when the past can't be read", "!failing:x", 0, false},
	} {
		if got := activity.startsConversation(ctx, tt.roomID, start.Add(tt.after)); got != tt.want {
			t.Errorf("%s: startsConversation() = %v, want %v", tt.name, got, tt.want)
		}
	}
	if lookups != 4 {
		t.Errorf("the past was looked up %d times, want once a room", lookups)
	}
}

// An answer about the statistics comes after the message asking for it is counted, unless that takes too long
func TestWaitUntilCounted(t *testing.T) {
	counted := false
	release := make(chan struct{})
	counting := traced(context.Background(), "stats.test", nil, func(context.Context) {
		<-release
		counted = true
	})
	go close(release)
	waitUntilCounted(context.Background(), nil, counting)
	if !counted {
		t.Error("it didn't wait for the counting")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	waitUntilCounted(ctx, make(chan struct{}))
}
