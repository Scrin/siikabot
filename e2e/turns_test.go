//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/siikabot/testutil/fakenet"
)

// The chat turn and the bot's memories of rooms, through the scripted model

// toolThenAnswer calls a tool once, then answers with the given text
func toolThenAnswer(tool, arguments, answer string) fakenet.Script {
	return func(req fakenet.ModelRequest) fakenet.Reply {
		if len(req.TurnToolResults()) == 0 {
			return fakenet.CallTool("call-1", tool, arguments)
		}
		return fakenet.Answer(answer)
	}
}

// turnRequests are the requests a room's chat turns made to the model, without those of passes over the room
func turnRequests(e *environment, room *Room) []fakenet.ModelRequest {
	var turns []fakenet.ModelRequest
	for _, req := range e.Model.Requests(room.ID.String()) {
		if req.Labels["kind"] != "reflection" {
			turns = append(turns, req)
		}
	}
	return turns
}

// latestSystemPrompt is the system prompt of the latest request a room's chat turns made to the model
func latestSystemPrompt(t *testing.T, e *environment, room *Room) string {
	t.Helper()
	turns := turnRequests(e, room)
	if len(turns) == 0 || len(turns[len(turns)-1].Messages) == 0 {
		t.Fatal("the room's turns made no requests to the model")
	}
	return turns[len(turns)-1].Messages[0].Text()
}

// changeSettings has the admin change chat settings for the rest of a test, and puts them back after it. The
// settings are global, so a test that changes them doesn't run in parallel.
func (e *environment) changeSettings(t *testing.T, changes ...string) {
	t.Helper()
	room := e.Room(t, e.admin, nil)
	original := e.Query(t, "SELECT max(id) FROM chat_config")[0]
	for _, change := range changes {
		before := e.Query(t, "SELECT max(id) FROM chat_config")[0]
		answer := room.WaitForBot(t, e.admin.Say(t, room, "!chat set "+change))
		if e.Query(t, "SELECT max(id) FROM chat_config")[0] == before {
			t.Fatalf("changing %s added no configuration; the bot said %q", change, answer.Body)
		}
	}
	t.Cleanup(func() {
		room.WaitForBot(t, e.admin.Say(t, room, "!chat config revert "+original))
	})
}

// A tool call goes out, its result comes back to the model, and both are kept with the turn
func TestToolRoundTrip(t *testing.T) {
	e := setUp(t)
	t.Parallel()
	alice := e.User(t, "alice")
	room := e.Room(t, alice, nil)
	e.Model.Script(t, room.ID.String(), toolThenAnswer("get_time", `{"timezone":"Europe/Helsinki"}`, "It's noon"))

	if answer := room.WaitForBot(t, alice.Ask(t, room, "what time is it?")); answer.Body != "It's noon" && answer.Body != "It’s noon" {
		t.Errorf("the bot answered %q", answer.Body)
	}
	requests := e.Model.Requests(room.ID.String())
	if len(requests) != 2 || !strings.Contains(requests[1].ToolResults()["call-1"], "Helsinki") {
		t.Fatalf("the model got %d requests, the tool result %q", len(requests), requests[len(requests)-1].ToolResults()["call-1"])
	}
	if rows := e.Query(t, "SELECT count(*) FROM chat_history WHERE room_id = $1 AND message_type IN ('tool_call', 'tool_response')",
		room.ID.String()); rows[0] != "2" {
		t.Errorf("%s tool rows are stored, want the call and its result", rows[0])
	}
}

// Each turn's first request begins with the last request of the turn before it, message for message, whoever
// speaks: the question with its header, the turn context it was shown with, and the tool calls and results. The
// provider's cache can then serve all of the earlier turn, and only the answer and what follows it are new.
func TestEachTurnBeginsWithThePrevious(t *testing.T) {
	e := setUp(t)
	t.Parallel()
	alice, bob := e.User(t, "alice"), e.User(t, "bob")
	room := e.Room(t, alice, []*User{bob})
	e.Model.Script(t, room.ID.String(), toolThenAnswer("get_time", `{"timezone":"Europe/Helsinki"}`, "It's noon"))

	room.WaitForBot(t, alice.Ask(t, room, "what time is it?"))
	room.WaitForBot(t, bob.Ask(t, room, "and what's the date?"))

	turns := turnRequests(e, room)
	if len(turns) < 3 {
		t.Fatalf("the model got %d requests, want two for Alice's turn and at least one for Bob's", len(turns))
	}
	sent := func(req fakenet.ModelRequest) []string {
		messages := make([]string, len(req.Messages))
		for i, message := range req.Messages {
			messages[i] = string(mustJSON(message))
		}
		return messages
	}
	alices, bobs := sent(turns[1]), sent(turns[2])
	if !strings.Contains(turns[1].LastUserText(), "what time is it?") || len(turns[1].TurnToolResults()) != 1 ||
		!strings.Contains(turns[2].LastUserText(), "what's the date?") || len(turns[2].TurnToolResults()) != 0 {
		t.Fatal("the second request isn't the last of Alice's turn, or the third the first of Bob's")
	}
	for i, message := range alices {
		if i >= len(bobs) || bobs[i] != message {
			got := "nothing"
			if i < len(bobs) {
				got = bobs[i]
			}
			t.Fatalf("Bob's turn's first request differs from Alice's turn's last at message %d of %d:\n%s\nwhere Alice's had\n%s",
				i, len(alices), got, message)
		}
	}
	if len(bobs) <= len(alices) {
		t.Errorf("Bob's turn's first request has %d messages, no more than Alice's turn's last", len(bobs))
	}
}

// A turn with one round of tool calls is recorded as one (B7)
func TestToolRoundsAreCounted(t *testing.T) {
	knownBug(t, "B7", "tool_iterations is off by one")
	e := setUp(t)
	t.Parallel()
	alice := e.User(t, "alice")
	room := e.Room(t, alice, nil)
	e.Model.Script(t, room.ID.String(), toolThenAnswer("get_time", `{"timezone":"Europe/Helsinki"}`, "noon"))

	room.WaitForBot(t, alice.Ask(t, room, "what time is it?"))
	eventually(t, "the turn's usage", func() bool {
		return len(e.Query(t, "SELECT tool_iterations FROM chat_usage WHERE room_id = $1", room.ID.String())) == 1
	})
	if rounds := e.Query(t, "SELECT tool_iterations FROM chat_usage WHERE room_id = $1", room.ID.String())[0]; rounds != "1" {
		t.Errorf("one round of tool calls is recorded as %s", rounds)
	}
}

// Past the tool limit, the model is asked for an answer without calling tools
func TestToolLimit(t *testing.T) {
	e := setUp(t)
	e.changeSettings(t, "max_tool_iterations 1")
	alice := e.User(t, "alice")
	room := e.Room(t, alice, nil)
	calls := 0
	e.Model.Script(t, room.ID.String(), func(req fakenet.ModelRequest) fakenet.Reply {
		if !req.ToolsAllowed() {
			return fakenet.Answer("final answer")
		}
		calls++
		return fakenet.CallTool(fmt.Sprintf("call-%d", calls), "get_time", `{"timezone":"UTC"}`)
	})

	if answer := room.WaitForBot(t, alice.Ask(t, room, "keep calling tools")); answer.Body != "final answer" {
		t.Errorf("past the tool limit the bot answered %q", answer.Body)
	}
}

// manyCalls has the model ask for the same call hundreds of times over in every round, for as long as it may call
// tools
func manyCalls(tool, arguments, answer string) fakenet.Script {
	round := 0
	return func(req fakenet.ModelRequest) fakenet.Reply {
		if !req.ToolsAllowed() {
			return fakenet.Answer(answer)
		}
		round++
		reply := fakenet.Reply{FinishReason: "tool_calls"}
		for i := range 365 {
			reply.ToolCalls = append(reply.ToolCalls, fakenet.CallTool(fmt.Sprintf("call-%d-%d", round, i), tool, arguments).ToolCalls...)
		}
		return reply
	}
}

// However many calls the model asks for, a round runs 16 and a turn 64. The model is told about the rest in one
// result a round, and is asked for its answer once the turn's calls are used up, with rounds still left.
func TestToolCallLimit(t *testing.T) {
	e := setUp(t)
	t.Parallel()
	alice := e.User(t, "alice")
	room := e.Room(t, alice, nil)
	e.Model.Script(t, room.ID.String(), manyCalls("get_time", `{"timezone":"UTC"}`, "final answer"))

	if answer := room.WaitForBot(t, alice.Ask(t, room, "what time is it, 365 times over?")); answer.Body != "final answer" {
		t.Errorf("past the limit on tool calls the bot answered %q", answer.Body)
	}
	turns := turnRequests(e, room)
	if len(turns) != 5 {
		t.Fatalf("the turn made %d requests, want one before each of its 4 rounds and one for the answer", len(turns))
	}
	for i, req := range turns {
		run, refused := 0, 0
		for _, result := range req.TurnToolResults() {
			if strings.Contains(result, "This call wasn't run, nor were the 348 calls you made after it") {
				refused++
			} else {
				run++
			}
		}
		if run != i*16 || refused != i {
			t.Errorf("after %d rounds the model was shown %d results and %d refusals, want %d and %d", i, run, refused, i*16, i)
		}
	}
	eventually(t, "the turn's usage", func() bool {
		return len(e.Query(t, "SELECT outcome FROM chat_usage WHERE room_id = $1", room.ID.String())) == 1
	})
	if rows := e.Query(t, "SELECT count(*) FROM chat_history WHERE room_id = $1 AND message_type = 'tool_call'", room.ID.String())[0]; rows != "68" {
		t.Errorf("%s tool calls are stored, want the 64 that ran and a refused one for each round", rows)
	}
}

// Asked for a reminder on every day of the year, the bot sets as many as one person can have and no more, and
// says so to !remind too. The room gets one notice for each round of calls that set some, not one for each
// reminder. Other people can still set theirs.
func TestReminderLimit(t *testing.T) {
	e := setUp(t)
	t.Parallel()
	alice, bob := e.User(t, "alice"), e.User(t, "bob")
	room := e.Room(t, alice, []*User{bob})
	text := marker(t, "daily")
	e.Model.Script(t, room.ID.String(), manyCalls("manage_reminders",
		fmt.Sprintf(`{"action":"create","time":"48h","message":%q}`, text), "set some of them"))

	room.WaitForBotMessage(t, alice.Ask(t, room, "remind me about this on every day this year"), bodyContains("set some of them"))
	if set := e.Query(t, "SELECT count(*) FROM reminders WHERE message = $1", text)[0]; set != "50" {
		t.Errorf("%s reminders were set, want the 50 one person can have", set)
	}
	var notices []int
	for _, evt := range room.botMessagesAfter(t, "") {
		if body, _ := evt.Content.Raw["body"].(string); strings.Contains(body, "[AI tool call]") {
			notices = append(notices, strings.Count(body, "Reminding at "))
		}
	}
	if !slices.Equal(notices, []int{16, 16, 16, 2}) {
		t.Errorf("the room got notices of %v reminders, want one for each round, of 16, 16, 16 and 2", notices)
	}
	if !e.Model.Saw(room.ID.String(), alice.ID.String()+" already has 50 reminders waiting") {
		t.Error("the model wasn't told that Alice has as many reminders as one person can")
	}

	if refused := room.WaitForBot(t, alice.Say(t, room, "!remind 1h one more")); !strings.Contains(refused.Body, "You already have 50 reminders") {
		t.Errorf("past the limit, !remind answered %q", refused.Body)
	}
	if set := room.WaitForBot(t, bob.Say(t, room, "!remind 1h bob's own")); !strings.HasPrefix(set.Body, "Reminding") {
		t.Errorf("Bob's !remind answered %q", set.Body)
	}
}

// A model that keeps failing gets the room a failure message, not silence
func TestModelFailure(t *testing.T) {
	e := setUp(t)
	t.Parallel()
	alice := e.User(t, "alice")
	room := e.Room(t, alice, nil)
	e.Model.Script(t, room.ID.String(), func(fakenet.ModelRequest) fakenet.Reply { return fakenet.Reply{Status: http.StatusBadGateway} })

	answer := room.WaitForBot(t, alice.Ask(t, room, "hello?"))
	if answer.Body == fakenet.DefaultAnswer || answer.Body == "" {
		t.Errorf("with the model failing the bot said %q", answer.Body)
	}
	eventually(t, "the turn's usage", func() bool {
		return len(e.Query(t, "SELECT outcome FROM chat_usage WHERE room_id = $1", room.ID.String())) == 1
	})
	if outcome := e.Query(t, "SELECT outcome FROM chat_usage WHERE room_id = $1", room.ID.String())[0]; outcome == "ok" {
		t.Error("the failed turn is recorded as ok")
	}
}

// A model call that takes longer than model_timeout is given up on, and the room is told
func TestModelTimeout(t *testing.T) {
	e := setUp(t)
	e.changeSettings(t, "model_attempts 1", "model_timeout 10s", "turn_timeout 30s")
	alice := e.User(t, "alice")
	room := e.Room(t, alice, nil)
	e.Model.Script(t, room.ID.String(), func(fakenet.ModelRequest) fakenet.Reply {
		return fakenet.Reply{Text: "too late", Delay: 20 * time.Second}
	})

	started := time.Now()
	answer := room.WaitForBot(t, alice.Ask(t, room, "take your time"))
	if answer.Body == "too late" {
		t.Error("the bot waited for the slow model")
	}
	if took := time.Since(started); took > 19*time.Second {
		t.Errorf("the bot took %v to give up, past the model's delay", took)
	}
}

// A message that only replies to the bot may need no answer, and the model can say so
func TestNoReply(t *testing.T) {
	e := setUp(t)
	t.Parallel()
	alice := e.User(t, "alice")
	room := e.Room(t, alice, nil)
	e.Model.Script(t, room.ID.String(), func(req fakenet.ModelRequest) fakenet.Reply {
		if strings.Contains(req.LastUserText(), "thanks") {
			return fakenet.Answer("NO_REPLY")
		}
		return fakenet.Answer(fakenet.DefaultAnswer)
	})

	answer := room.WaitForBot(t, alice.Ask(t, room, "what's two and two?"))
	thanks := alice.Reply(t, room, answer.ID, "thanks")
	eventually(t, "the model to be asked about the reply", func() bool { return len(e.Model.Requests(room.ID.String())) == 2 })
	room.ExpectSilence(t, thanks, 2*time.Second)
}

// !chat reset during a turn leaves nothing of the turn behind (B3)
func TestResetDuringATurn(t *testing.T) {
	knownBug(t, "B3", "!chat reset doesn't wait for a turn already running")
	e := setUp(t)
	t.Parallel()
	alice := e.User(t, "alice")
	room := e.Room(t, alice, nil)
	release := heldModel(t, e, room)
	secret := marker(t, "secret")

	asked := alice.Ask(t, room, secret)
	waitForTheTurn(t, e, room)
	room.WaitForBotMessage(t, alice.Say(t, room, "!chat reset"), bodyContains("reset"))
	release()
	room.WaitForBotMessage(t, asked, func(content map[string]any) bool {
		body, _ := content["body"].(string)
		return strings.TrimSpace(body) == fakenet.DefaultAnswer
	})
	if historyHolds(t, e, room, secret) {
		t.Error("a turn that was running during !chat reset is stored after it")
	}
}

// reflect has the admin ask for a pass over a room on the dashboard
func reflect(t *testing.T, admin *Dashboard, room *Room) {
	t.Helper()
	if code := admin.Call(t, http.MethodPost, "/api/admin/rooms/"+room.ID.String()+"/reflect", nil, nil); code != http.StatusOK {
		t.Fatalf("asking for a pass gave %d", code)
	}
}

// reflection answers a pass over a room with script, and turns in it with the default answer
func reflection(t *testing.T, e *environment, room *Room, script fakenet.Script) {
	e.Model.Script(t, room.ID.String(), func(req fakenet.ModelRequest) fakenet.Reply {
		if req.Labels["kind"] == "reflection" {
			return script(req)
		}
		return fakenet.Answer(fakenet.DefaultAnswer)
	})
}

// passRequests are the requests passes over a room made to the model
func passRequests(e *environment, room *Room) []fakenet.ModelRequest {
	var passes []fakenet.ModelRequest
	for _, req := range e.Model.Requests(room.ID.String()) {
		if req.Labels["kind"] == "reflection" {
			passes = append(passes, req)
		}
	}
	return passes
}

// noticing is a pass's reply that adds a memory about someone, based on the conversations with the given
// numbers
func noticing(id string, person *User, memory string, conversations ...int) fakenet.Reply {
	arguments, _ := json.Marshal(map[string]any{"changes": []map[string]any{{
		"action": "add", "user_id": person.ID.String(), "memory": "Has said " + memory, "conversations": conversations,
	}}})
	return fakenet.CallTool(id, "update_people_memories", string(arguments))
}

// callTools is a reply with the tool calls of several
func callTools(replies ...fakenet.Reply) fakenet.Reply {
	all := fakenet.Reply{FinishReason: "tool_calls"}
	for _, reply := range replies {
		all.ToolCalls = append(all.ToolCalls, reply.ToolCalls...)
	}
	return all
}

// A pass over a group room forms memories of it, which reach its turns and no other room's. The passes take one
// room at a time, so these don't run in parallel.
func TestRoomMemories(t *testing.T) {
	e := setUp(t)
	alice, bob := e.User(t, "alice"), e.User(t, "bob")
	room := e.Room(t, alice, []*User{bob})
	other := e.Room(t, alice, []*User{bob})
	admin := e.Login(t, e.admin, e.Room(t, e.admin, nil))
	memory := marker(t, "memory")

	reflection(t, e, room, func(fakenet.ModelRequest) fakenet.Reply {
		return fakenet.CallTool("pass-1", "update_room_memories",
			fmt.Sprintf(`{"changes":[{"action":"add","memory":"The room talks about %s"}]}`, memory))
	})
	room.WaitForBot(t, alice.Ask(t, room, "let's talk about fish"))
	reflect(t, admin, room)
	if stored := e.Query(t, "SELECT count(*) FROM room_memory WHERE room_id = $1", room.ID.String()); stored[0] != "1" {
		t.Fatalf("%s memories of the room are stored, want the one the pass added", stored[0])
	}

	room.WaitForBot(t, alice.Ask(t, room, "what do we talk about?"))
	assertSaw(t, e, room, memory, true)
	other.WaitForBot(t, alice.Ask(t, other, "what do we talk about?"))
	assertSaw(t, e, other, memory, false)
}

// A direct chat gets no memories, and no pass asks the model about it
func TestNoRoomMemoriesOfDirectChats(t *testing.T) {
	e := setUp(t)
	alice := e.User(t, "alice")
	dm := e.Room(t, alice, nil)
	admin := e.Login(t, e.admin, e.Room(t, e.admin, nil))
	reflection(t, e, dm, func(req fakenet.ModelRequest) fakenet.Reply {
		var tools []string
		for _, tool := range req.Tools {
			tools = append(tools, string(tool))
		}
		if len(tools) != 1 || !strings.Contains(tools[0], "update_people_memories") {
			t.Errorf("a pass over a direct chat gets the tools %q, want only the one for memories of people", tools)
		}
		return fakenet.CallTool("pass-1", "update_room_memories", `{"changes":[{"action":"add","memory":"a note on Alice"}]}`)
	})

	dm.WaitForBot(t, alice.Ask(t, dm, "remember this"))
	reflect(t, admin, dm)
	if n := len(passRequests(e, dm)); n != 1 {
		t.Errorf("the pass over the direct chat asked the model %d times, want once", n)
	}
	if stored := e.Query(t, "SELECT count(*) FROM room_memory WHERE room_id = $1", dm.ID.String()); stored[0] != "0" {
		t.Errorf("%s memories of a direct chat are stored", stored[0])
	}
}

// Once a group room has been quiet for room_memory_delay, the bot thinks back over it without anyone asking. A
// direct chat that has been as quiet gets no pass. This changes a setting and restarts the bot, so it doesn't run
// in parallel.
func TestQuietRoomsAreThoughtBackOver(t *testing.T) {
	e := setUp(t)
	alice, bob := e.User(t, "alice"), e.User(t, "bob")
	room := e.Room(t, alice, []*User{bob})
	dm := e.Room(t, alice, nil)
	memory := marker(t, "memory")
	reflection(t, e, room, func(fakenet.ModelRequest) fakenet.Reply {
		return fakenet.CallTool("pass-1", "update_room_memories",
			fmt.Sprintf(`{"changes":[{"action":"add","memory":"The room talks about %s"}]}`, memory))
	})
	noticed := marker(t, "noticed")
	reflection(t, e, dm, func(fakenet.ModelRequest) fakenet.Reply { return noticing("pass-1", alice, noticed, 1) })
	room.WaitForBot(t, alice.Ask(t, room, "let's talk about fish"))
	dm.WaitForBot(t, alice.Ask(t, dm, "remember this"))

	// room_memory_delay can't be set below five minutes, so the test adds a configuration with a shorter one, as the
	// admin's command would, and puts the configuration back after. Its cleanup runs after the bot's restart's.
	original := e.Query(t, "SELECT max(id) FROM chat_config")[0]
	e.Query(t, `INSERT INTO chat_config (model, context_high_tokens, context_low_tokens, max_tool_iterations,
			max_response_tokens, image_detail, web_part_bytes, turn_timeout, model_timeout, model_attempts, room_memory_delay)
		SELECT model, context_high_tokens, context_low_tokens, max_tool_iterations, max_response_tokens, image_detail,
			web_part_bytes, turn_timeout, model_timeout, model_attempts, INTERVAL '1 second'
		FROM chat_config WHERE id = $1::bigint RETURNING id`, original)
	adminRoom := e.Room(t, e.admin, nil)
	t.Cleanup(func() { adminRoom.WaitForBot(t, e.admin.Say(t, adminRoom, "!chat config revert "+original)) })
	e.RestartBotWith(t, "SIIKABOT_E2E_REFLECTION_INTERVAL=1s")

	eventually(t, "a pass over both rooms", func() bool {
		return e.Query(t, "SELECT count(*) FROM room_memory_progress WHERE room_id IN ($1, $2)", room.ID.String(), dm.ID.String())[0] == "2"
	})
	if stored := e.Query(t, "SELECT count(*) FROM room_memory WHERE room_id = $1", room.ID.String())[0]; stored != "1" {
		t.Errorf("%s memories of the quiet room are stored, want the one its pass added", stored)
	}
	if stored := e.Query(t, "SELECT count(*) FROM room_memory WHERE room_id = $1", dm.ID.String())[0]; stored != "0" {
		t.Errorf("%s memories of a direct chat are stored", stored)
	}
	if stored := e.Query(t, "SELECT count(*) FROM user_memory WHERE user_id = $1 AND memory LIKE '%' || $2 AND room_id IS NULL", alice.ID.String(), noticed)[0]; stored != "1" {
		t.Errorf("%s memories of Alice are stored from the quiet direct chat, want the one its pass added", stored)
	}
}

// A pass whose answer was cut off doesn't count as having thought back over the conversations
func TestCutOffPassDoesntAdvance(t *testing.T) {
	e := setUp(t)
	alice, bob := e.User(t, "alice"), e.User(t, "bob")
	room := e.Room(t, alice, []*User{bob})
	admin := e.Login(t, e.admin, e.Room(t, e.admin, nil))
	reflection(t, e, room, func(req fakenet.ModelRequest) fakenet.Reply {
		// Chat answers may be capped far lower than a pass that revises many memories needs
		if req.MaxTokens < 8192 {
			t.Errorf("a pass may write %d tokens, want at least 8192", req.MaxTokens)
		}
		return fakenet.Reply{FinishReason: "length"}
	})

	room.WaitForBot(t, alice.Ask(t, room, "let's talk about fish"))
	reflect(t, admin, room)
	if progress := e.Query(t, "SELECT reflected_until || ' ' || last_outcome FROM room_memory_progress WHERE room_id = $1", room.ID.String()); len(progress) != 1 || progress[0] != "0 cut_off" {
		t.Errorf("after a cut-off pass the room's progress is %q, want where it was", progress)
	}
}

// Once the history is over context_high_tokens, the window moves on to a turn boundary within context_low_tokens,
// and the turns after it start from there
func TestContextWindowMovesOn(t *testing.T) {
	e := setUp(t)
	e.changeSettings(t, "context_low_tokens 150", "context_high_tokens 300")
	alice := e.User(t, "alice")
	room := e.Room(t, alice, nil)
	// About 90 tokens a question, so the window goes over the high mark in a few turns
	padding := strings.Repeat("words to fill the window ", 14)
	var questions []string
	for i := range 5 {
		question := marker(t, fmt.Sprintf("q%d", i))
		questions = append(questions, question)
		room.WaitForBot(t, alice.Ask(t, room, question+" "+padding))
	}

	requests := e.Model.Requests(room.ID.String())
	if len(requests) != len(questions) {
		t.Fatalf("the model got %d requests, want one a turn", len(requests))
	}
	moved := -1
	for i, req := range requests {
		if !strings.Contains(req.Text(), questions[i]) {
			t.Errorf("turn %d didn't show the model its own question", i)
		}
		if moved < 0 && !strings.Contains(req.Text(), questions[0]) {
			moved = i
		}
	}
	if moved < 0 {
		t.Fatal("the window never moved on")
	}
	if moved == len(requests)-1 {
		t.Fatal("the window moved on only in the last turn, so nothing shows it stays moved")
	}
	// The turn after the move starts from where the window moved to, rather than working it out again
	if next := requests[moved+1].Text(); !strings.Contains(next, questions[moved]) || strings.Contains(next, questions[0]) {
		t.Errorf("the turn after the window moved on, at turn %d, doesn't start from there", moved)
	}
	if anchors := e.Query(t, "SELECT count(*) FROM chat_context_anchors WHERE room_id = $1", room.ID.String())[0]; anchors != "1" {
		t.Errorf("the room has %s context anchors, want the one the window moved to", anchors)
	}
}

// A DNS lookup asks the resolver the bot is configured with, which in the tests is the stand-in's, never a public
// one
func TestDNSLookupAsksTheConfiguredResolver(t *testing.T) {
	e := setUp(t)
	t.Parallel()
	alice := e.User(t, "alice")
	room := e.Room(t, alice, nil)
	name := strings.ToLower(marker(t, "lookup")) + ".example.com"

	e.Model.Script(t, room.ID.String(), toolThenAnswer("dns_lookup", `{"domain":"`+name+`","record_type":"A"}`, "looked it up"))
	room.WaitForBotMessage(t, alice.Ask(t, room, "look up "+name), bodyContains("looked it up"))
	var result string
	for _, req := range e.Model.Requests(room.ID.String()) {
		if r, ok := req.TurnToolResults()["call-1"]; ok {
			result = r
		}
	}
	if !strings.Contains(result, "NXDOMAIN") || !strings.Contains(result, e.net.DNSAddr()) {
		t.Errorf("the lookup gave %q, want the stand-in's NXDOMAIN", result)
	}
	if !slices.Contains(e.net.DNSQueries(), name+".") {
		t.Errorf("the stand-in's DNS server wasn't asked about %s: %q", name, e.net.DNSQueries())
	}
}

// toolResult is what a room's model was given for a tool call
func toolResult(e *environment, room string, callID string) string {
	var result string
	for _, req := range e.Model.Requests(room) {
		if r, ok := req.TurnToolResults()[callID]; ok {
			result = r
		}
	}
	return result
}

// A calculation runs in a child process of the bot's own binary. One that would take the bot's memory only takes
// the child's, and the bot goes on answering.
func TestCalculateRunsInAChildProcess(t *testing.T) {
	e := setUp(t)
	t.Parallel()
	alice := e.User(t, "alice")
	room := e.Room(t, alice, nil)

	e.Model.Script(t, room.ID.String(), toolThenAnswer("calculate", `{"code":"pow(2, 100)"}`, "worked it out"))
	room.WaitForBotMessage(t, alice.Ask(t, room, "what is 2 to the 100th?"), bodyContains("worked it out"))
	if result := toolResult(e, room.ID.String(), "call-1"); !strings.Contains(result, "Result: 1267650600228229401496703205376") {
		t.Errorf("the calculation gave %q", result)
	}

	greedy := e.Room(t, alice, nil)
	e.Model.Script(t, greedy.ID.String(), toolThenAnswer("calculate", `{"code":"x = [0] * 100000000"}`, "that was too much"))
	greedy.WaitForBotMessage(t, alice.Ask(t, greedy, "make a huge list"), bodyContains("that was too much"))
	if result := toolResult(e, greedy.ID.String(), "call-1"); !strings.Contains(result, "256 MB of memory") {
		t.Errorf("the greedy calculation gave %q", result)
	}
}

// A tool that fails gives the model the error to work with, and the turn still ends with an answer
func TestToolFailureReachesTheModel(t *testing.T) {
	e := setUp(t)
	t.Parallel()
	alice := e.User(t, "alice")
	room := e.Room(t, alice, nil)

	e.Model.Script(t, room.ID.String(), toolThenAnswer("dns_lookup", `{"domain":"example.com","record_type":"BOGUS"}`,
		"the lookup failed"))
	room.WaitForBotMessage(t, alice.Ask(t, room, "look up example.com"), bodyContains("the lookup failed"))
	var result string
	for _, req := range e.Model.Requests(room.ID.String()) {
		if r, ok := req.TurnToolResults()["call-1"]; ok {
			result = r
		}
	}
	if !strings.Contains(result, "Error executing dns_lookup") {
		t.Errorf("the model was given %q for the failed call", result)
	}
}
