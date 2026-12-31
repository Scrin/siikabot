package llmtools

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/siikabot/db"
	"github.com/Scrin/siikabot/testutil/dbtest"
	"github.com/Scrin/siikabot/testutil/knownbug"
)

// The tools that read and write the bot's database, on a database of the test's own

const (
	toolRoom  = "!room:example.com"
	toolOther = "!other:example.com"
	toolDM    = "!dm:example.com"
	toolAlice = "@alice:example.com"
	toolBob   = "@bob:example.com"
)

// turn is the context a chat turn gives the tools: who wrote the latest message, and in which room
func turn(sender, roomID string, isDM bool) context.Context {
	ctx := context.WithValue(context.Background(), "sender", sender)
	ctx = context.WithValue(ctx, "room_id", roomID)
	ctx = context.WithValue(ctx, "room_is_dm", isDM)
	return WithReminderNotices(ctx, &ReminderNotices{})
}

func callIn(t *testing.T, ctx context.Context, handler func(context.Context, string) (string, error), arguments string) string {
	t.Helper()
	result, err := handler(ctx, arguments)
	if err != nil {
		t.Fatalf("the tool failed: %v", err)
	}
	return result
}

// The memory tool saves memories scoped to where they were saved, and deletes only what the room can see
func TestMemoryTool(t *testing.T) {
	dbtest.Use(t)
	ctx := context.Background()
	inRoom, inDM := turn(toolAlice, toolRoom, false), turn(toolAlice, toolDM, true)

	callIn(t, inRoom, handleMemoryToolCall, `{"action":"save","memory":"likes cats"}`)
	callIn(t, inDM, handleMemoryToolCall, `{"action":"save","memory":"private thing"}`)
	callIn(t, turn(toolBob, toolRoom, false), handleMemoryToolCall, `{"action":"save","memory":"bob's"}`)

	memories, _ := db.GetUserMemories(ctx, toolAlice)
	var private int64
	for _, m := range memories {
		if m.Memory == "private thing" {
			private = m.ID
		}
	}
	if result, err := handleMemoryToolCall(inRoom, `{"action":"delete","memory_id":`+itoa(private)+`}`); err == nil &&
		!strings.Contains(strings.ToLower(result), "not") {
		t.Errorf("deleting a DM's memory from a group room gave %q", result)
	}
	if left, _ := db.GetUserMemories(ctx, toolAlice); len(left) != 2 {
		t.Fatalf("a DM's memory was deleted from a group room")
	}

	callIn(t, inRoom, handleMemoryToolCall, `{"action":"clear_all"}`)
	if left, _ := db.GetUserMemories(ctx, toolAlice); len(left) != 1 || left[0].Memory != "private thing" {
		t.Errorf("clearing in the group room left %+v, want the DM's memory only", left)
	}
	if bobs, _ := db.GetUserMemories(ctx, toolBob); len(bobs) != 1 {
		t.Error("clearing Alice's memories touched Bob's")
	}

	if _, err := handleMemoryToolCall(inRoom, `{"action":"save","memory":"`+strings.Repeat("x", 501)+`"}`); err == nil {
		t.Error("a memory over the limit was saved")
	}
	if _, err := handleMemoryToolCall(context.Background(), `{"action":"save","memory":"no turn"}`); err == nil {
		t.Error("a memory was saved outside a chat turn")
	}
}

// Every member of a group room sees everyone's memories there, IDs included, but only the person a memory is
// about can have it deleted: in Bob's turn the tool deletes none of Alice's, whatever ID it is given, and says
// why
func TestMemoryToolNeverDeletesSomeoneElses(t *testing.T) {
	dbtest.Use(t)
	ctx := context.Background()
	callIn(t, turn(toolAlice, toolRoom, false), handleMemoryToolCall, `{"action":"save","memory":"likes cats"}`)
	alices, _ := db.GetUserMemories(ctx, toolAlice)
	if len(alices) != 1 {
		t.Fatalf("Alice has %d memories, want the one she saved", len(alices))
	}
	inBobsTurn := turn(toolBob, toolRoom, false)

	result := callIn(t, inBobsTurn, handleMemoryToolCall, `{"action":"delete","memory_id":`+itoa(alices[0].ID)+`}`)
	if !strings.Contains(result, "Nothing was deleted") || !strings.Contains(result, "Only the person a memory is about") {
		t.Errorf("deleting Alice's memory in Bob's turn gave %q", result)
	}
	callIn(t, inBobsTurn, handleMemoryToolCall, `{"action":"clear_all"}`)
	if left, _ := db.GetUserMemories(ctx, toolAlice); len(left) != 1 {
		t.Errorf("Alice has %d memories after Bob's turn tried to delete them, want 1", len(left))
	}
}

// The limit is in characters, as the tool says: Finnish text isn't cut short (C7)
func TestMemoryLimitIsInCharacters(t *testing.T) {
	knownbug.Skip(t, "C7", "memory length is counted in bytes but described as characters")
	dbtest.Use(t)
	callIn(t, turn(toolAlice, toolRoom, false), handleMemoryToolCall, `{"action":"save","memory":"`+strings.Repeat("ä", 400)+`"}`)
}

// The reminder tool lists only the reminders the author set in the room the turn is in. Creating and deleting
// post to the room, so the end-to-end tests cover those.
func TestManageRemindersToolLists(t *testing.T) {
	dbtest.Use(t)
	ctx := context.Background()
	for _, rem := range []db.Reminder{
		{UserID: toolAlice, RoomID: toolRoom, Message: "dentist"},
		{UserID: toolAlice, RoomID: toolOther, Message: "sauna"},
		{UserID: toolBob, RoomID: toolRoom, Message: "bob's"},
	} {
		rem.RemindTime = time.Now().Add(time.Hour)
		if _, err := db.AddReminder(ctx, rem); err != nil {
			t.Fatal(err)
		}
	}
	inRoom := turn(toolAlice, toolRoom, false)

	listed := callIn(t, inRoom, handleManageRemindersToolCall, `{"action":"list"}`)
	assertContains(t, listed, "dentist")
	if strings.Contains(listed, "sauna") || strings.Contains(listed, "bob's") {
		t.Errorf("listing Alice's reminders in the room gave:\n%s", listed)
	}
	if listed := callIn(t, turn(toolAlice, toolDM, true), handleManageRemindersToolCall, `{"action":"list"}`); strings.Contains(listed, "dentist") {
		t.Errorf("a DM lists a group room's reminders:\n%s", listed)
	}
	if _, err := handleManageRemindersToolCall(inRoom, `{"action":"create","time":"yesterday","message":"x"}`); err == nil {
		t.Error("a time the tool can't read gave no error")
	}
}

// What a round's calls did to reminders is told in one notice, with the command that undoes each deletion
func TestManageRemindersToolGathersItsNotices(t *testing.T) {
	dbtest.Use(t)
	helsinkiTime(t)
	inRoom := turn(toolAlice, toolRoom, false)
	callIn(t, inRoom, handleManageRemindersToolCall, `{"action":"create","time":"72h","message":"sauna"}`)
	callIn(t, inRoom, handleManageRemindersToolCall, `{"action":"create","time":"48h","message":"dentist"}`)
	set, err := db.GetUpcomingRemindersIn(context.Background(), toolAlice, toolRoom)
	if err != nil || len(set) != 2 {
		t.Fatalf("%d reminders are set, %v, want 2", len(set), err)
	}
	callIn(t, inRoom, handleManageRemindersToolCall, fmt.Sprintf(`{"action":"delete","reminder_id":%d}`, set[1].ID))
	callIn(t, inRoom, handleManageRemindersToolCall, fmt.Sprintf(`{"action":"delete","reminder_id":%d}`, set[0].ID))

	notices, _ := reminderNoticesFrom(inRoom)
	messages := notices.messages()
	if len(messages) != 1 {
		t.Fatalf("the room gets %d notices, want one: %q", len(messages), messages)
	}
	if got := strings.Count(messages[0], "<li>"); got != 4 {
		t.Errorf("the notice lists %d things, want the two set and the two deleted: %s", got, messages[0])
	}
	assertContains(t, messages[0], "[AI tool call]<ul><li>", "<li>Reminding at ", "<li>Deleted the reminder at ", "<code>!remind ")
}

// Someone with as many reminders as they can have is told so, in a result that explains it rather than an error
func TestManageRemindersToolAtTheLimit(t *testing.T) {
	dbtest.Use(t)
	for range db.MaxPendingReminders {
		if _, err := db.AddReminder(context.Background(), db.Reminder{RemindTime: time.Now().Add(time.Hour),
			UserID: toolAlice, RoomID: toolOther, Message: "sauna"}); err != nil {
			t.Fatal(err)
		}
	}
	inRoom := turn(toolAlice, toolRoom, false)
	result := callIn(t, inRoom, handleManageRemindersToolCall, `{"action":"create","time":"1h","message":"dentist"}`)
	assertContains(t, result, "The reminder wasn't set", toolAlice+" already has 50 reminders")
	if notices, _ := reminderNoticesFrom(inRoom); len(notices.messages()) != 0 {
		t.Errorf("the room is told of a reminder that wasn't set: %q", notices.messages())
	}
	if strings.Contains(result, "sauna") {
		t.Errorf("the refusal says what the reminders of another room are:\n%s", result)
	}
}

// The message stats come from the turn's room, whatever people the model asks about
func TestMessageStatsTool(t *testing.T) {
	dbtest.Use(t)
	ctx := context.Background()
	for range 3 {
		_ = db.UpdateMessageStats(ctx, toolRoom, toolAlice, "hello there friends")
		_ = db.UpdateRoomDailyStats(ctx, toolRoom, "hello there friends")
	}
	_ = db.UpdateMessageStats(ctx, toolRoom, toolBob, "hi")
	_ = db.UpdateRoomDailyStats(ctx, toolRoom, "hi")
	for range 9 {
		_ = db.UpdateMessageStats(ctx, toolOther, toolBob, "elsewhere")
	}
	inRoom := context.WithValue(turn(toolAlice, toolRoom, false), "room_members",
		[]RoomMember{{UserID: toolAlice, Name: "Alice"}, {UserID: toolBob, Name: "Bob"}})

	users := callIn(t, inRoom, handleMessageStatsToolCall, `{"kind":"users","user_ids":["@bob:example.com"]}`)
	assertContains(t, users, "Bob", "1 message")
	if strings.Contains(users, "9 messages") || strings.Contains(users, "10 messages") {
		t.Errorf("Bob's stats in the room count his messages elsewhere:\n%s", users)
	}
	top := callIn(t, inRoom, handleMessageStatsToolCall, `{"kind":"top"}`)
	if strings.Index(top, "Alice") < 0 || strings.Index(top, "Alice") > strings.Index(top, "Bob") {
		t.Errorf("the room's top list doesn't have Alice first:\n%s", top)
	}
	assertContains(t, callIn(t, inRoom, handleMessageStatsToolCall, `{"kind":"activity","days":7}`), "4")
}

// People's counts over a period, and the hours, come from the turn's room too
func TestMessageStatsToolOverAPeriod(t *testing.T) {
	dbtest.Use(t)
	ctx := context.Background()
	inRoom := context.WithValue(turn(toolAlice, toolRoom, false), "room_members",
		[]RoomMember{{UserID: toolAlice, Name: "Alice"}, {UserID: toolBob, Name: "Bob"}})
	assertContains(t, callIn(t, inRoom, handleMessageStatsToolCall, `{"kind":"top","order_by":"replies"}`), "Nothing has been counted")

	now := time.Now()
	for range 3 {
		_ = db.AddPersonStats(ctx, toolRoom, toolAlice, now, db.StatCounts{Messages: 1, Words: 2, Replies: 1})
		_ = db.AddRoomHour(ctx, toolRoom, now)
		_ = db.UpdateRoomDailyStats(ctx, toolRoom, "hello there")
	}
	_ = db.AddPersonStats(ctx, toolRoom, toolBob, now.AddDate(0, 0, -40), db.StatCounts{Messages: 5, Replies: 5})
	for range 9 {
		_ = db.AddPersonStats(ctx, toolOther, toolAlice, now, db.StatCounts{Messages: 1, Replies: 1})
		_ = db.AddRoomHour(ctx, toolOther, now)
	}

	users := callIn(t, inRoom, handleMessageStatsToolCall, `{"kind":"users","days":7}`)
	assertContains(t, users, "Alice", "3 text messages (100.0% of the room's, #1 of 1)", "3 replies", "Active on 1 day")
	// Without a period, a ranking counted only by day covers all of its days
	top := callIn(t, inRoom, handleMessageStatsToolCall, `{"kind":"top","order_by":"replies"}`)
	assertContains(t, top, "of 8 in all by 2 people", "1. Bob", "2. Alice")
	if recent := callIn(t, inRoom, handleMessageStatsToolCall, `{"kind":"top","days":7}`); strings.Contains(recent, "Bob") {
		t.Errorf("the week's top has Bob, who wrote before it:\n%s", recent)
	}
	// The hours are told only once enough people wrote for them not to be anyone's
	if times := callIn(t, inRoom, handleMessageStatsToolCall, `{"kind":"times","days":7}`); strings.Contains(times, "By the hour") {
		t.Errorf("the hours of Alice alone are told:\n%s", times)
	}
	for _, userID := range []string{toolBob, "@carol:example.com"} {
		_ = db.AddPersonStats(ctx, toolRoom, userID, now, db.StatCounts{Messages: 1})
	}
	assertContains(t, callIn(t, inRoom, handleMessageStatsToolCall, `{"kind":"times","days":7}`), "By the hour of the day", ": 3 (100.0%)")

	// Someone's counts since the beginning come with the ones counted since later
	_ = db.UpdateMessageStats(ctx, toolRoom, toolAlice, "hello there")
	assertContains(t, callIn(t, inRoom, handleMessageStatsToolCall, `{"kind":"users"}`), "2 words", "First counted", "Also 3 replies")
	many := callIn(t, inRoom, handleMessageStatsToolCall, `{"kind":"users","user_ids":["@a:x","@b:x","@c:x","@d:x","@e:x","@alice:example.com"]}`)
	if !strings.Contains(many, "give that as from") || strings.Contains(many, "Also 3 replies") {
		t.Errorf("six people's stats are:\n%s", many)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
