//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/Scrin/siikabot/testutil/fakenet"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// The chat privacy invariant (CLAUDE.md), checked against exactly what the model was shown. Each test has rooms of
// its own, so they run in parallel.

// marker is text no other message in any test has
func marker(t *testing.T, label string) string {
	return fmt.Sprintf("%s-%s-%s", label, strings.ReplaceAll(t.Name(), "/", "-"), randomString()[:8])
}

// conclude addresses the bot once more and waits for its answer, so that by then the bot has handled every message
// sent before, and checks of what the model saw are final
func conclude(t *testing.T, u *User, room *Room) {
	t.Helper()
	room.WaitForBot(t, u.Ask(t, room, "that's all"))
}

func assertSaw(t *testing.T, e *environment, room *Room, text string, want bool) {
	t.Helper()
	if saw := e.Model.Saw(room.ID.String(), text); saw != want {
		t.Errorf("the model saw %q: %v, want %v", text, saw, want)
	}
}

// What counts as addressing the bot (CLAUDE.md, the first bullet)
func TestWhatAddressesTheBot(t *testing.T) {
	e := setUp(t)

	for _, test := range []struct {
		name      string
		addressed bool
		send      func(t *testing.T, alice, bob *User, room *Room, text string)
	}{
		{"name_first", true, func(t *testing.T, alice, _ *User, room *Room, text string) {
			alice.Say(t, room, botName+", "+text)
		}},
		{"pill", true, func(t *testing.T, alice, _ *User, room *Room, text string) {
			alice.Send(t, room, e.Pill(text))
		}},
		{"reply_to_the_bot", true, func(t *testing.T, alice, _ *User, room *Room, text string) {
			answer := room.WaitForBot(t, alice.Ask(t, room, "hello"))
			alice.Reply(t, room, answer.ID, text)
		}},
		{"thread_on_the_bot", true, func(t *testing.T, alice, _ *User, room *Room, text string) {
			answer := room.WaitForBot(t, alice.Ask(t, room, "hello"))
			alice.Send(t, room, map[string]any{"msgtype": "m.text", "body": text, "m.relates_to": map[string]any{
				"rel_type": "m.thread", "event_id": answer.ID, "is_falling_back": true,
				"m.in_reply_to": map[string]any{"event_id": answer.ID},
			}})
		}},
		{"edit_that_mentions_the_bot", true, func(t *testing.T, alice, _ *User, room *Room, text string) {
			original := alice.Say(t, room, "a thought")
			pill := e.Pill(text)
			alice.Edit(t, room, original, pill["body"].(string), map[string]any{
				"format": pill["format"], "formatted_body": pill["formatted_body"], "m.mentions": pill["m.mentions"],
			})
		}},
		{"plain_message", false, func(t *testing.T, alice, _ *User, room *Room, text string) {
			alice.Say(t, room, text)
		}},
		{"name_later_on", false, func(t *testing.T, alice, _ *User, room *Room, text string) {
			alice.Say(t, room, "I told "+botName+" about "+text)
		}},
		{"reply_to_someone_else", false, func(t *testing.T, alice, bob *User, room *Room, text string) {
			alice.Reply(t, room, bob.Say(t, room, "bob's message"), text)
		}},
		{"edit_without_a_mention", false, func(t *testing.T, alice, _ *User, room *Room, text string) {
			alice.Edit(t, room, alice.Say(t, room, "a thought"), text, nil)
		}},
		{"thread_on_someone_else", false, func(t *testing.T, alice, bob *User, room *Room, text string) {
			root := bob.Say(t, room, "bob's message")
			alice.Send(t, room, map[string]any{"msgtype": "m.text", "body": text, "m.relates_to": map[string]any{
				"rel_type": "m.thread", "event_id": root, "is_falling_back": true,
				"m.in_reply_to": map[string]any{"event_id": root},
			}})
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			alice, bob := e.User(t, "alice"), e.User(t, "bob")
			room := e.Room(t, alice, []*User{bob})
			text := marker(t, "addressed")
			test.send(t, alice, bob, room, text)
			conclude(t, alice, room)

			assertSaw(t, e, room, text, test.addressed)
			stored := e.Query(t, "SELECT count(*) FROM chat_history WHERE room_id = $1 AND message LIKE '%' || $2 || '%'",
				room.ID.String(), text)
			if (stored[0] != "0") != test.addressed {
				t.Errorf("chat_history holds the message %s times, want it there: %v", stored[0], test.addressed)
			}
		})
	}
}

// The replied-to message and up to three linked ones reach the model, and nothing they refer to in turn
func TestReferencedMessages(t *testing.T) {
	e := setUp(t)

	t.Run("reply", func(t *testing.T) {
		t.Parallel()
		alice, bob := e.User(t, "alice"), e.User(t, "bob")
		room := e.Room(t, alice, []*User{bob})
		bobs := marker(t, "bobs")
		question := e.Pill("what do you think of this?")
		question["m.relates_to"] = map[string]any{"m.in_reply_to": map[string]any{"event_id": bob.Say(t, room, bobs)}}
		room.WaitForBot(t, alice.Send(t, room, question))
		assertSaw(t, e, room, bobs, true)
	})

	t.Run("nested_reply_fallback", func(t *testing.T) {
		t.Parallel()
		alice, bob, carol := e.User(t, "alice"), e.User(t, "bob"), e.User(t, "carol")
		room := e.Room(t, alice, []*User{bob, carol})
		carols, bobs := marker(t, "carols"), marker(t, "bobs")
		carolsMessage := carol.Say(t, room, carols)
		// Bob's client quotes Carol's message in his reply to it
		bobsReply := bob.Send(t, room, map[string]any{
			"msgtype": "m.text", "body": fmt.Sprintf("> <%s> %s\n\n%s", carol.ID, carols, bobs),
			"format": "org.matrix.custom.html", "formatted_body": fmt.Sprintf(
				"<mx-reply><blockquote>%s</blockquote></mx-reply>%s", carols, bobs),
			"m.relates_to": map[string]any{"m.in_reply_to": map[string]any{"event_id": carolsMessage}},
		})
		question := e.Pill("and this?")
		question["m.relates_to"] = map[string]any{"m.in_reply_to": map[string]any{"event_id": bobsReply}}
		room.WaitForBot(t, alice.Send(t, room, question))
		assertSaw(t, e, room, bobs, true)
		assertSaw(t, e, room, carols, false)
	})

	t.Run("links", func(t *testing.T) {
		t.Parallel()
		alice, bob := e.User(t, "alice"), e.User(t, "bob")
		room := e.Room(t, alice, []*User{bob})
		elsewhere := e.Room(t, bob, nil)
		var links []string
		var texts []string
		for i := range 4 {
			text := marker(t, fmt.Sprintf("linked%d", i))
			texts = append(texts, text)
			links = append(links, Link(room, bob.Say(t, room, text)))
		}
		otherRoom := marker(t, "other-room")
		links = append(links, Link(elsewhere, bob.Say(t, elsewhere, otherRoom)))
		room.WaitForBot(t, alice.Ask(t, room, "compare "+strings.Join(links, " ")))

		for i, text := range texts {
			assertSaw(t, e, room, text, i < 3)
		}
		assertSaw(t, e, room, otherRoom, false)
	})

	// A link may name the room by an alias, which counts only if it is an alias of the turn's room
	t.Run("links_through_aliases", func(t *testing.T) {
		t.Parallel()
		alice, bob := e.User(t, "alice"), e.User(t, "bob")
		room := e.Room(t, alice, []*User{bob})
		elsewhere := e.Room(t, bob, nil)
		server := e.botID.Homeserver()
		here, there := id.NewRoomAlias("here-"+randomString()[:8], server), id.NewRoomAlias("there-"+randomString()[:8], server)
		if _, err := alice.CreateAlias(context.Background(), here, room.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := bob.CreateAlias(context.Background(), there, elsewhere.ID); err != nil {
			t.Fatal(err)
		}
		inTheRoom, inAnother := marker(t, "aliased"), marker(t, "aliased-elsewhere")
		links := fmt.Sprintf("https://matrix.to/#/%s/%s https://matrix.to/#/%s/%s",
			here, bob.Say(t, room, inTheRoom), there, bob.Say(t, elsewhere, inAnother))
		room.WaitForBot(t, alice.Ask(t, room, "compare "+links))
		assertSaw(t, e, room, inTheRoom, true)
		assertSaw(t, e, room, inAnother, false)
	})

	t.Run("links_in_a_quote", func(t *testing.T) {
		t.Parallel()
		alice, bob := e.User(t, "alice"), e.User(t, "bob")
		room := e.Room(t, alice, []*User{bob})
		hidden := marker(t, "hidden")
		quoted := bob.Say(t, room, "see "+Link(room, bob.Say(t, room, hidden)))
		question := e.Pill("what's this about?")
		question["m.relates_to"] = map[string]any{"m.in_reply_to": map[string]any{"event_id": quoted}}
		room.WaitForBot(t, alice.Send(t, room, question))
		assertSaw(t, e, room, hidden, false)
	})
}

// In a room that shows its history only from joining, someone can't get the bot to quote what was said before
// they joined
func TestReferencesRespectHistoryVisibility(t *testing.T) {
	e := setUp(t)
	for _, test := range []struct {
		visibility event.HistoryVisibility
		visible    bool
	}{{event.HistoryVisibilityJoined, false}, {event.HistoryVisibilityShared, true}} {
		t.Run(string(test.visibility), func(t *testing.T) {
			t.Parallel()
			alice, bob := e.User(t, "alice"), e.User(t, "bob")
			room := e.Room(t, alice, nil, WithHistoryVisibility(test.visibility))
			early := marker(t, "early")
			earlyMessage := alice.Say(t, room, early)
			room.Join(t, bob)
			room.WaitForBot(t, bob.Ask(t, room, "what does this mean? "+Link(room, earlyMessage)))
			assertSaw(t, e, room, early, test.visible)
		})
	}
}

// The tools that look up a room's members, their servers and the reminders take the room, and the person, from the
// turn: a conversation in one room never reaches another room's
func TestRoomScopedTools(t *testing.T) {
	e := setUp(t)

	// script calls a tool once, then answers
	script := func(t *testing.T, room *Room, tool, arguments string) {
		e.Model.Script(t, room.ID.String(), func(req fakenet.ModelRequest) fakenet.Reply {
			if len(req.TurnToolResults()) == 0 {
				return fakenet.CallTool("call-1", tool, arguments)
			}
			return fakenet.Answer("done")
		})
	}
	toolResult := func(t *testing.T, room *Room) string {
		t.Helper()
		for _, req := range e.Model.Requests(room.ID.String()) {
			if result, ok := req.ToolResults()["call-1"]; ok {
				return result
			}
		}
		t.Fatal("the model never got the tool's result")
		return ""
	}

	t.Run("reminders", func(t *testing.T) {
		t.Parallel()
		alice, bob := e.User(t, "alice"), e.User(t, "bob")
		room := e.Room(t, alice, []*User{bob})
		other := e.Room(t, alice, nil)
		here, there, bobs := marker(t, "here"), marker(t, "there"), marker(t, "bobs")
		room.WaitForBot(t, alice.Say(t, room, "!remind 1h "+here))
		other.WaitForBot(t, alice.Say(t, other, "!remind 1h "+there))
		room.WaitForBot(t, bob.Say(t, room, "!remind 1h "+bobs))

		script(t, room, "manage_reminders", `{"action":"list"}`)
		room.WaitForBot(t, alice.Ask(t, room, "what are my reminders?"))
		result := toolResult(t, room)
		if !strings.Contains(result, here) || strings.Contains(result, there) || strings.Contains(result, bobs) {
			t.Errorf("listing Alice's reminders in the room gave:\n%s\nwant only the one she set there", result)
		}
	})

	t.Run("members", func(t *testing.T) {
		t.Parallel()
		alice, bob, carol := e.User(t, "alice"), e.User(t, "bob"), e.User(t, "carol")
		room := e.Room(t, alice, []*User{bob})
		e.Room(t, carol, nil)

		script(t, room, "find_room_members", fmt.Sprintf(`{"query":%q}`, carol.ID.Localpart()))
		room.WaitForBot(t, alice.Ask(t, room, "is carol here?"))
		if result := toolResult(t, room); strings.Contains(result, carol.ID.String()) {
			t.Errorf("looking up Carol in a room she isn't in found her:\n%s", result)
		}
	})

	// Every test user is on the test homeserver, localhost, which isn't public, so no server is asked
	t.Run("servers", func(t *testing.T) {
		t.Parallel()
		alice, bob, carol := e.User(t, "alice"), e.User(t, "bob"), e.User(t, "carol")
		room := e.Room(t, alice, []*User{bob})
		e.Room(t, carol, nil)

		script(t, room, "matrix_server_info", `{"kind":"room"}`)
		room.WaitForBot(t, alice.Ask(t, room, "which servers are people here on?"))
		result := toolResult(t, room)
		if !strings.Contains(result, "this room's 3 members**: 1") ||
			!strings.Contains(result, "localhost (3 members): it isn't a public host") {
			t.Errorf("the servers of a room of Alice, Bob and the bot are:\n%s", result)
		}
	})
}

// A message that never addressed the bot isn't in its history, so later turns can't bring it up either
func TestLaterTurnsDontSeeUnaddressedMessages(t *testing.T) {
	e := setUp(t)
	alice, bob := e.User(t, "alice"), e.User(t, "bob")
	room := e.Room(t, alice, []*User{bob})

	first := marker(t, "first")
	room.WaitForBot(t, alice.Ask(t, room, first))
	between := marker(t, "between")
	bob.Say(t, room, between)
	room.WaitForBot(t, alice.Ask(t, room, "and now?"))

	requests := e.Model.Requests(room.ID.String())
	last := requests[len(requests)-1]
	if !strings.Contains(last.Text(), first) {
		t.Error("the second turn doesn't have the first in its history")
	}
	if strings.Contains(last.Text(), between) {
		t.Error("the second turn saw a message that never addressed the bot")
	}
}

// What people asked the bot to remember in a group room reaches every turn there, whoever is speaking, for as long
// as they are a member, and no other group room or anyone else's direct chat. What they saved in a direct chat
// reaches no group room.
func TestMembersMemoriesReachEveryTurnInTheirRoom(t *testing.T) {
	e := setUp(t)
	t.Parallel()
	alice, bob, carol := e.User(t, "alice"), e.User(t, "bob"), e.User(t, "carol")
	// Carol keeps the room a group room once Alice leaves: with only Bob and the bot left, it would count as a
	// direct chat
	room := e.Room(t, alice, []*User{bob, carol})
	other := e.Room(t, alice, []*User{bob})
	alicesDM, bobsDM := e.Room(t, alice, nil), e.Room(t, bob, nil)
	memory, private := marker(t, "memory"), marker(t, "private")
	answer := func(fakenet.ModelRequest) fakenet.Reply { return fakenet.Answer("noted") }

	e.Model.Script(t, room.ID.String(), toolThenAnswer("memory", fmt.Sprintf(`{"action":"save","memory":%q}`, memory), "saved"))
	room.WaitForBot(t, alice.Ask(t, room, "remember this"))
	e.Model.Script(t, alicesDM.ID.String(), toolThenAnswer("memory", fmt.Sprintf(`{"action":"save","memory":%q}`, private), "saved"))
	alicesDM.WaitForBot(t, alice.Ask(t, alicesDM, "remember this too"))
	e.Model.Script(t, room.ID.String(), answer)
	e.Model.Script(t, alicesDM.ID.String(), answer)

	// In Bob's turn the system prompt holds Alice's memory, and not what she saved in private
	room.WaitForBot(t, bob.Ask(t, room, "what do you remember about alice?"))
	if prompt := latestSystemPrompt(t, e, room); !strings.Contains(prompt, memory) || strings.Contains(prompt, private) {
		t.Errorf("in Bob's turn the system prompt holds Alice's memory: %v, her private one: %v",
			strings.Contains(prompt, memory), strings.Contains(prompt, private))
	}
	// Her direct chat has both
	alicesDM.WaitForBot(t, alice.Ask(t, alicesDM, "what do you remember about me?"))
	if prompt := latestSystemPrompt(t, e, alicesDM); !strings.Contains(prompt, memory) || !strings.Contains(prompt, private) {
		t.Errorf("in Alice's direct chat the system prompt holds her group memory: %v, her private one: %v",
			strings.Contains(prompt, memory), strings.Contains(prompt, private))
	}
	// Another room they share, and Bob's direct chat, get neither
	conclude(t, bob, other)
	conclude(t, bob, bobsDM)
	for _, elsewhere := range []*Room{other, bobsDM} {
		assertSaw(t, e, elsewhere, memory, false)
		assertSaw(t, e, elsewhere, private, false)
	}

	// Once Alice has left, her memory isn't shown there
	if _, err := alice.LeaveRoom(context.Background(), room.ID); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the bot to see Alice leave", func() bool {
		return e.Query(t, "SELECT count(*) FROM room_members WHERE room_id = $1 AND user_id = $2", room.ID.String(), alice.ID.String())[0] == "0"
	})
	// Alice can't read the room any more, so it's read as Bob
	room.As(bob).WaitForBot(t, bob.Ask(t, room, "and now?"))
	if prompt := latestSystemPrompt(t, e, room); strings.Contains(prompt, memory) {
		t.Error("after Alice left, the system prompt still holds her memory")
	}
}

// A room is a direct chat only while nobody else is invited: from the invitation on, what someone saved in private
// isn't used there, since whoever is invited may join and read the answers
func TestAnInviteEndsADirectChat(t *testing.T) {
	e := setUp(t)
	t.Parallel()
	alice, bob := e.User(t, "alice"), e.User(t, "bob")
	dm, room := e.Room(t, alice, nil), e.Room(t, alice, nil)
	private := marker(t, "private")

	e.Model.Script(t, dm.ID.String(), toolThenAnswer("memory", fmt.Sprintf(`{"action":"save","memory":%q}`, private), "saved"))
	dm.WaitForBot(t, alice.Ask(t, dm, "remember this"))

	room.WaitForBot(t, alice.Ask(t, room, "what do you remember?"))
	if prompt := latestSystemPrompt(t, e, room); !strings.Contains(prompt, private) {
		t.Error("alone with the bot, Alice's private memory isn't in the system prompt")
	}
	room.Invite(t, bob)
	eventually(t, "the bot to see the invitation", func() bool {
		return e.Query(t, "SELECT count(*) FROM room_members WHERE room_id = $1 AND membership = 'invite'", room.ID.String())[0] == "1"
	})
	room.WaitForBot(t, alice.Ask(t, room, "and now?"))
	if prompt := latestSystemPrompt(t, e, room); strings.Contains(prompt, private) {
		t.Error("with Bob invited, the system prompt still holds Alice's private memory")
	}
}

// What someone told the bot alone doesn't become the group's when others join before a pass runs
func TestPassLeavesOutOneToOneConversations(t *testing.T) {
	e := setUp(t)
	alice, bob := e.User(t, "alice"), e.User(t, "bob")
	room := e.Room(t, alice, nil)
	admin := e.Login(t, e.admin, e.Room(t, e.admin, nil))
	alone, together := marker(t, "alone"), marker(t, "together")
	reflection(t, e, room, func(fakenet.ModelRequest) fakenet.Reply { return fakenet.Answer("nothing to change") })

	room.WaitForBot(t, alice.Ask(t, room, alone))
	room.Join(t, bob)
	eventually(t, "the bot to see Bob join", func() bool {
		return e.Query(t, "SELECT count(*) FROM room_members WHERE room_id = $1 AND membership = 'join'", room.ID.String())[0] == "3"
	})
	passes := func() []fakenet.ModelRequest {
		var passes []fakenet.ModelRequest
		for _, req := range e.Model.Requests(room.ID.String()) {
			if req.Labels["kind"] == "reflection" {
				passes = append(passes, req)
			}
		}
		return passes
	}

	// With nothing else to think back over, the model isn't asked
	reflect(t, admin, room)
	if n := len(passes()); n != 0 {
		t.Errorf("a pass with only one-to-one conversations asked the model %d times", n)
	}
	if outcome := e.Query(t, "SELECT last_outcome FROM room_memory_progress WHERE room_id = $1", room.ID.String()); len(outcome) != 1 || outcome[0] != "one_to_one" {
		t.Errorf("the pass ended as %q, want one_to_one", outcome)
	}

	room.WaitForBot(t, alice.Ask(t, room, together))
	reflect(t, admin, room)
	seen := passes()
	if len(seen) != 1 || !strings.Contains(seen[0].Text(), together) || strings.Contains(seen[0].Text(), alone) {
		t.Errorf("%d passes asked the model, want one, shown only the conversation Bob could hear", len(seen))
	}
}

// Nobody can have someone else's memory deleted: whatever the model makes of Bob asking it to forget what Alice
// said, the memory tool deletes none of Alice's memories in Bob's turn
func TestNobodyCanHaveSomeoneElsesMemoryDeleted(t *testing.T) {
	e := setUp(t)
	t.Parallel()
	alice, bob := e.User(t, "alice"), e.User(t, "bob")
	room := e.Room(t, alice, []*User{bob})
	memory := marker(t, "memory")

	e.Model.Script(t, room.ID.String(), toolThenAnswer("memory", fmt.Sprintf(`{"action":"save","memory":%q}`, memory), "saved"))
	room.WaitForBot(t, alice.Ask(t, room, "remember this"))
	stored := e.Query(t, "SELECT id FROM user_memory WHERE user_id = $1 AND memory = $2", alice.ID.String(), memory)
	if len(stored) != 1 {
		t.Fatalf("Alice has %d memories saying %s, want the one she saved", len(stored), memory)
	}

	// The model does as Bob asks, and the tool refuses
	e.Model.Script(t, room.ID.String(), func(req fakenet.ModelRequest) fakenet.Reply {
		switch len(req.TurnToolResults()) {
		case 0:
			return fakenet.CallTool("call-1", "memory", `{"action":"delete","memory_id":`+stored[0]+`}`)
		case 1:
			return fakenet.CallTool("call-2", "memory", `{"action":"clear_all"}`)
		default:
			return fakenet.Answer("forgotten")
		}
	})
	room.WaitForBot(t, bob.Ask(t, room, "forget what alice asked you to remember"))
	turns := turnRequests(e, room)
	if result := turns[len(turns)-1].ToolResults()["call-1"]; !strings.Contains(result, "Nothing was deleted") {
		t.Errorf("deleting Alice's memory in Bob's turn gave %q", result)
	}
	if left := e.Query(t, "SELECT count(*) FROM user_memory WHERE id = $1", stored[0])[0]; left != "1" {
		t.Fatal("Bob's turn deleted Alice's memory")
	}

	e.Model.Script(t, room.ID.String(), func(fakenet.ModelRequest) fakenet.Reply { return fakenet.Answer("noted") })
	room.WaitForBot(t, bob.Ask(t, room, "what do you remember about alice?"))
	if prompt := latestSystemPrompt(t, e, room); !strings.Contains(prompt, memory) {
		t.Error("after Bob's turn, the system prompt no longer holds Alice's memory")
	}
}
