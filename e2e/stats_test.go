//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// The statistics by person and day, and by the hour

// React reacts to a message, and returns the reaction's event ID
func (u *User) React(t *testing.T, room *Room, to id.EventID, key string) id.EventID {
	t.Helper()
	resp, err := u.SendMessageEvent(context.Background(), room.ID, event.EventReaction, map[string]any{
		"m.relates_to": map[string]any{"rel_type": "m.annotation", "event_id": to, "key": key},
	})
	if err != nil {
		t.Fatalf("reacting: %v", err)
	}
	return resp.EventID
}

// sendStickerIn sends a sticker, which is an event of a type of its own
func (u *User) sendStickerIn(t *testing.T, room *Room, body string) {
	t.Helper()
	if _, err := u.SendMessageEvent(context.Background(), room.ID, event.EventSticker,
		map[string]any{"body": body, "url": "mxc://localhost/sticker", "info": map[string]any{}}); err != nil {
		t.Fatalf("sending a sticker: %v", err)
	}
}

// waitForCounts waits until someone's counts in a room, in the order of columns, are the wanted ones
func waitForCounts(t *testing.T, e *environment, room *Room, u *User, columns, want string) {
	t.Helper()
	var got []string
	eventually(t, fmt.Sprintf("%s to have the %s %s", u.ID, columns, want), func() bool {
		got = e.Query(t, "SELECT concat_ws(' ', "+columns+") FROM person_daily_stats WHERE room_id = $1 AND user_id = $2",
			room.ID.String(), u.ID.String())
		return len(got) == 1 && got[0] == want
	})
}

// What people send is counted by kind, and nothing of what it says is kept
func TestDetailedStats(t *testing.T) {
	e := setUp(t)
	t.Parallel()
	alice, bob := e.User(t, "alice"), e.User(t, "bob")
	room := e.Room(t, alice, []*User{bob})
	secret := marker(t, "secret")

	first := bob.Say(t, room, "seen https://"+secret+".example.org yet?")
	reply := alice.Reply(t, room, first, "no "+secret)
	alice.Edit(t, room, reply, "not yet "+secret, nil)
	alice.Send(t, room, map[string]any{"msgtype": "m.image", "body": secret + ".png", "url": "mxc://localhost/image",
		"m.relates_to": map[string]any{"rel_type": "m.thread", "event_id": first}})
	alice.sendStickerIn(t, room, secret)
	alice.Send(t, room, map[string]any{"msgtype": "m.emote", "body": "waves at " + secret})
	alice.Say(t, room, "👍🏽🎆")
	alice.React(t, room, first, secret)
	// A reaction to a message of one's own isn't received from anyone
	bob.React(t, room, first, "👍")

	waitForCounts(t, e, room, alice, "message_count, word_count, reply_count, thread_count, image_count, sticker_count, reaction_count, "+
		"reaction_received_count, edit_count, emote_count, emoji_count, bot_message_count", "2 3 1 1 1 1 1 0 1 1 2 0")
	waitForCounts(t, e, room, bob, "message_count, link_count, question_count, reaction_count, reaction_received_count, reply_received_count", "1 1 1 1 1 1")
	eventually(t, "the room's hours to have every text message", func() bool {
		return e.Query(t, "SELECT coalesce(sum(message_count), 0)::text FROM room_hourly_stats WHERE room_id = $1", room.ID.String())[0] == "3"
	})

	// Counts only: not a word, an address or a reaction, nor which message or whom any of it was about
	for _, row := range e.Query(t, "SELECT row_to_json(s)::text FROM person_daily_stats s WHERE room_id = $1", room.ID.String()) {
		if strings.Contains(row, secret) || strings.Contains(row, "👍") || strings.Contains(row, "🎆") || strings.Contains(row, first.String()) {
			t.Errorf("the stats hold what was sent: %s", row)
		}
		if strings.Contains(row, alice.ID.String()) && strings.Contains(row, bob.ID.String()) {
			t.Errorf("the stats hold who reacted to whom: %s", row)
		}
	}

	// The dashboard and !stats show them
	dashboard := e.Login(t, alice, room)
	var stats struct {
		Details struct {
			Sent struct {
				Replies   int `json:"replies"`
				Reactions int `json:"reactions"`
			} `json:"sent"`
			Leaders []struct {
				Kind   string `json:"kind"`
				UserID string `json:"user_id"`
			} `json:"leaders"`
		} `json:"details"`
	}
	if code := dashboard.Call(t, http.MethodGet, "/api/rooms/"+room.ID.String()+"/stats", nil, &stats); code != http.StatusOK {
		t.Fatalf("the room's stats gave %d", code)
	}
	if stats.Details.Sent.Replies != 1 || stats.Details.Sent.Reactions != 2 {
		t.Errorf("the dashboard has %+v", stats.Details)
	}
	for _, leader := range stats.Details.Leaders {
		if leader.Kind == "reactions_received" && leader.UserID != bob.ID.String() {
			t.Errorf("%s leads the reactions received, want Bob", leader.UserID)
		}
	}
	if own := room.WaitForBot(t, bob.Say(t, room, "!stats")); !strings.Contains(own.Body, "1 with a question") {
		t.Errorf("Bob's !stats answered %q", own.Body)
	}
}

// The first message after hours of silence starts a conversation, and the ones after it don't
func TestConversationStarts(t *testing.T) {
	e := setUp(t)
	t.Parallel()
	alice, bob := e.User(t, "alice"), e.User(t, "bob")
	room := e.Room(t, alice, []*User{bob})
	// The bot reads when the room last had a message at the first one it sees there
	e.Query(t, `INSERT INTO message_stats (room_id, user_id, first_seen, last_seen, message_count)
		VALUES ($1, $2, now() - interval '9 hours', now() - interval '5 hours', 1) RETURNING room_id`, room.ID.String(), alice.ID.String())

	bob.Say(t, room, "good morning")
	alice.Say(t, room, "morning")
	bob.Say(t, room, "sleep well?")
	waitForCounts(t, e, room, bob, "message_count, conversation_start_count, longest_message", "2 1 12")
	waitForCounts(t, e, room, alice, "message_count, conversation_start_count", "1 0")
}

// !stats has its own message in it even when that's the first one counted in the room
func TestStatsAsTheFirstMessage(t *testing.T) {
	e := setUp(t)
	t.Parallel()
	alice := e.User(t, "alice")
	for range 5 {
		room := e.Room(t, alice, nil)
		if answer := room.WaitForBot(t, alice.Say(t, room, "!stats")); strings.Count(answer.Body, "Messages: 1") != 2 {
			t.Errorf("!stats as the first message answered %q", answer.Body)
		}
	}
}

// Someone who has only sent pictures has stats too
func TestStatsOfSomeoneWithoutTextMessages(t *testing.T) {
	e := setUp(t)
	t.Parallel()
	alice, bob := e.User(t, "alice"), e.User(t, "bob")
	room := e.Room(t, alice, []*User{bob})
	bob.Send(t, room, map[string]any{"msgtype": "m.image", "body": "a.png", "url": "mxc://localhost/image"})
	waitForCounts(t, e, room, bob, "message_count, image_count", "0 1")

	if answer := room.WaitForBot(t, alice.Say(t, room, "!stats "+bob.ID.String())); !strings.Contains(answer.Body, "1 image") {
		t.Errorf("Bob's stats are %q", answer.Body)
	}
}

// In an encrypted room a sticker is encrypted too, and a reaction isn't
func TestDetailedStatsInAnEncryptedRoom(t *testing.T) {
	e := setUp(t)
	t.Parallel()
	alice := e.User(t, "alice").Encrypted(t)
	room := e.Room(t, alice, nil, WithEncryption())

	said := alice.Say(t, room, "is this counted?")
	alice.sendStickerIn(t, room, "a cat")
	alice.React(t, room, said, "👍")
	waitForCounts(t, e, room, alice, "message_count, question_count, sticker_count, reaction_count", "1 1 1 1")
	assertNothingInTheClear(t, alice, room)
}

// Messages to the bot count for who sent them, commands aside, and reactions to its messages for the room alone.
// The bot has no counts of its own.
func TestDetailedStatsLeaveTheBotOut(t *testing.T) {
	e := setUp(t)
	t.Parallel()
	alice := e.User(t, "alice")
	room := e.Room(t, alice, nil)

	answer := room.WaitForBot(t, alice.Ask(t, room, "hello"))
	alice.React(t, room, answer.ID, "👍")
	alice.Reply(t, room, answer.ID, "thanks")
	alice.Say(t, room, "nothing to do with it")
	room.WaitForBot(t, alice.Say(t, room, "!stats"))
	waitForCounts(t, e, room, alice, "message_count, reaction_count, bot_message_count, command_count", "4 1 2 1")
	eventually(t, "the reaction to count for the room", func() bool {
		return e.Query(t, "SELECT coalesce(sum(bot_reaction_count), 0)::text FROM room_daily_stats WHERE room_id = $1", room.ID.String())[0] == "1"
	})
	settle(t, e, room, alice)
	if rows := e.Query(t, "SELECT count(*) FROM person_daily_stats WHERE room_id = $1 AND user_id = $2", room.ID.String(), e.botID.String())[0]; rows != "0" {
		t.Error("the bot has stats of its own")
	}
}

// Every turn is recorded with what it cost and did, for whoever asked, and the days' totals have it once the bot has
// worked them out, as it does when it starts
func TestChatUsageIsRecorded(t *testing.T) {
	e := setUp(t)
	alice := e.User(t, "alice")
	room := e.Room(t, alice, nil)
	e.Model.Script(t, room.ID.String(), toolThenAnswer("get_time", `{"timezone":"Europe/Helsinki"}`, "noon"))
	room.WaitForBot(t, alice.Ask(t, room, "what time is it?"))

	recorded := func(what, query, want string) {
		t.Helper()
		var got []string
		eventually(t, what, func() bool {
			got = e.Query(t, query, room.ID.String())
			return len(got) == 1
		})
		if got[0] != want {
			t.Errorf("%s: %q, want %q", what, got[0], want)
		}
	}
	recorded("the turn's usage", `SELECT concat_ws(' ', user_id, model_call_count, failed_model_call_count, round(cost::numeric, 6), cost_currency,
		unpriced_call_count, tools_called::text, tools_failed::text, answer_character_count) FROM chat_usage WHERE room_id = $1`,
		alice.ID.String()+" 2 0 0.000200 USD 0 {get_time} {} 4")

	e.StopBot(t)
	e.StartBot(t)
	recorded("the day's usage", `SELECT concat_ws(' ', user_id, kind, outcome, cost_currency, turn_count, unknown_cost_count,
		round(cost::numeric, 6), prompt_tokens, tool_call_count) FROM chat_daily_usage WHERE room_id = $1`,
		alice.ID.String()+" turn ok USD 1 0 0.000200 200 1")
	if calls := e.Query(t, "SELECT SUM(call_count)::text FROM chat_daily_tool_usage WHERE tool = 'get_time'"); len(calls) != 1 || calls[0] == "0" {
		t.Errorf("the day's calls of get_time are %q", calls)
	}
}
