package db

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// How far the bot has thought back over each room, and the memories its passes change

func TestRoomMemoryState(t *testing.T) {
	useTestDatabase(t)
	ctx := context.Background()

	if state, err := GetRoomMemoryState(ctx, roomA); err != nil || state.HasNewHistory() || state.After != 0 {
		t.Fatalf("a room the bot never talked in has state %+v, %v", state, err)
	}

	storeTurn(t, question(roomA, "$q1", alice, "hi"), "", "hello", "$a1")
	state, err := GetRoomMemoryState(ctx, roomA)
	if err != nil {
		t.Fatal(err)
	}
	if !state.HasNewHistory() || state.After != 0 || state.LatestAt == nil {
		t.Fatalf("a room with a turn and no pass has state %+v", state)
	}
	if due, _ := RoomsWithNewHistory(ctx); len(due) != 1 || due[0].RoomID != roomA || due[0].Until != state.Until {
		t.Errorf("RoomsWithNewHistory() = %+v, want the room up to its latest row", due)
	}

	// A pass that got through everything leaves nothing new
	outcome := "unchanged"
	progress := RoomMemoryProgress{RoomID: roomA, ReflectedUntil: state.Until, ReflectedAt: &chatT0, LastAttemptAt: chatT0, LastOutcome: &outcome}
	if err := SaveRoomMemoryProgress(ctx, progress); err != nil {
		t.Fatal(err)
	}
	if state, _ := GetRoomMemoryState(ctx, roomA); state.HasNewHistory() || state.After != progress.ReflectedUntil ||
		state.LastOutcome == nil || *state.LastOutcome != "unchanged" {
		t.Errorf("after a pass the state is %+v", state)
	}
	if due, _ := RoomsWithNewHistory(ctx); len(due) != 0 {
		t.Errorf("RoomsWithNewHistory() = %+v after a pass, want none", due)
	}

	// A new turn after it is new again, from where the pass left off
	storeTurn(t, question(roomA, "$q2", bob, "more"), "", "sure", "$a2")
	if state, _ := GetRoomMemoryState(ctx, roomA); !state.HasNewHistory() || state.After != progress.ReflectedUntil {
		t.Errorf("after another turn the state is %+v", state)
	}

	// A room with memories but no history is still listed, for the dashboard
	if _, err := applyRoomChanges(ctx, roomB, []RoomMemoryChange{{Action: MemoryAdd, Memory: "likes fish"}},
		RoomMemoryProgress{RoomID: roomB, LastAttemptAt: chatT0}, nil); err != nil {
		t.Fatal(err)
	}
	if states, _ := GetAllRoomMemoryStates(ctx); len(states) != 2 || states[0].RoomID != roomA || states[1].RoomID != roomB {
		t.Errorf("GetAllRoomMemoryStates() = %+v, want both rooms", states)
	}
}

// applyRoomChanges makes a pass's changes to a group room's memories alone
func applyRoomChanges(ctx context.Context, roomID string, changes []RoomMemoryChange, progress RoomMemoryProgress, traceID *string) ([]RoomMemoryChange, error) {
	applied, err := ApplyPassChanges(ctx, MemoryView{RoomID: roomID}, PassChanges{Room: changes}, progress, traceID)
	return applied.Room, err
}

func TestApplyPassChangesOfARoom(t *testing.T) {
	useTestDatabase(t)
	ctx := context.Background()
	trace1, trace2 := "trace-1", "trace-2"
	progress := func(until int64) RoomMemoryProgress {
		return RoomMemoryProgress{RoomID: roomA, ReflectedUntil: until, LastAttemptAt: chatT0}
	}

	applied, err := applyRoomChanges(ctx, roomA, []RoomMemoryChange{
		{Action: MemoryAdd, Memory: "talks about EVE"},
		{Action: MemoryAdd, Memory: "prefers short answers"},
	}, progress(5), &trace1)
	if err != nil {
		t.Fatal(err)
	}
	if len(applied) != 2 || applied[0].MemoryID == 0 || applied[1].MemoryID == applied[0].MemoryID {
		t.Fatalf("the adds applied are %+v, want each with its new ID", applied)
	}
	eve, short := applied[0].MemoryID, applied[1].MemoryID
	other, _ := applyRoomChanges(ctx, roomB, []RoomMemoryChange{{Action: MemoryAdd, Memory: "another room's"}},
		RoomMemoryProgress{RoomID: roomB, LastAttemptAt: chatT0}, nil)

	// A memory deleted or belonging to another room can't be changed, and isn't reported as changed
	applied, err = applyRoomChanges(ctx, roomA, []RoomMemoryChange{
		{Action: MemoryUpdate, MemoryID: eve, Memory: "plays EVE Online"},
		{Action: MemoryDelete, MemoryID: short},
		{Action: MemoryUpdate, MemoryID: other[0].MemoryID, Memory: "hijacked"},
		{Action: MemoryDelete, MemoryID: other[0].MemoryID},
		{Action: MemoryUpdate, MemoryID: short, Memory: "already gone"},
	}, progress(9), &trace2)
	if err != nil {
		t.Fatal(err)
	}
	if len(applied) != 2 || applied[0].Action != MemoryUpdate || applied[1].Action != MemoryDelete {
		t.Errorf("the changes applied are %+v, want the update and the delete of the room's own memories", applied)
	}

	memories, _ := GetRoomMemories(ctx, roomA)
	if len(memories) != 1 || memories[0].Memory != "plays EVE Online" || *memories[0].CreatedTraceID != trace1 ||
		*memories[0].UpdatedTraceID != trace2 {
		t.Errorf("the room's memories are %+v", memories)
	}
	if others, _ := GetRoomMemories(ctx, roomB); len(others) != 1 || others[0].Memory != "another room's" {
		t.Errorf("another room's memories are %+v", others)
	}
	if state, _ := GetRoomMemoryState(ctx, roomA); state.After != 9 {
		t.Errorf("the progress is %d, want the second pass's 9", state.After)
	}

	// Changes and progress go in together, or not at all
	if _, err := applyRoomChanges(ctx, roomA, []RoomMemoryChange{
		{Action: MemoryAdd, Memory: "would be added"},
		{Action: MemoryAdd, Memory: ""}, // the table refuses an empty memory
	}, progress(20), nil); err == nil {
		t.Fatal("a change the table refuses gave no error")
	}
	if memories, _ := GetRoomMemories(ctx, roomA); len(memories) != 1 {
		t.Errorf("a failed pass left %d memories, want the 1 before it", len(memories))
	}
	if state, _ := GetRoomMemoryState(ctx, roomA); state.After != 9 {
		t.Errorf("a failed pass moved the progress to %d", state.After)
	}

	// The dashboard deletes them
	if deleted, err := DeleteRoomMemory(ctx, eve); err != nil || deleted == nil || deleted.Memory != "plays EVE Online" {
		t.Errorf("DeleteRoomMemory() = %+v, %v", deleted, err)
	}
	if deleted, _ := DeleteRoomMemory(ctx, eve); deleted != nil {
		t.Error("a memory was deleted twice")
	}
	if deleted, _ := DeleteRoomMemories(ctx, roomB); len(deleted) != 1 {
		t.Errorf("DeleteRoomMemories() deleted %d, want 1", len(deleted))
	}
	if n, _ := CountRoomMemories(ctx); n != 0 {
		t.Errorf("%d memories are left", n)
	}
}

// A pass changes what the bot has noticed about a person where the pass is, and nothing else: not what they
// asked it to remember, not another person's memories, and not what was noticed elsewhere
func TestApplyPassChangesOfPeople(t *testing.T) {
	useTestDatabase(t)
	ctx := context.Background()
	inA, inB, dm := MemoryView{RoomID: roomA}, MemoryView{RoomID: roomB}, MemoryView{RoomID: "!dm:example.com", IsDM: true}
	trace1, trace2 := "trace-1", "trace-2"
	apply := func(view MemoryView, traceID *string, changes ...PersonMemoryChange) []PersonMemoryChange {
		t.Helper()
		applied, err := ApplyPassChanges(ctx, view, PassChanges{People: changes}, RoomMemoryProgress{RoomID: view.RoomID, LastAttemptAt: chatT0}, traceID)
		if err != nil {
			t.Fatal(err)
		}
		return applied.People
	}
	add := func(view MemoryView, userID, memory string) int64 {
		t.Helper()
		applied := apply(view, &trace1, PersonMemoryChange{Action: MemoryAdd, UserID: userID, Memory: memory})
		if len(applied) != 1 || applied[0].MemoryID == 0 {
			t.Fatalf("the add applied is %+v, want it with its new ID", applied)
		}
		return applied[0].MemoryID
	}

	if err := SaveMemory(ctx, alice, "asked for", inA); err != nil {
		t.Fatal(err)
	}
	saved, _ := GetUserMemories(ctx, alice)
	requested := saved[0].ID
	cold, stale := add(inA, alice, "finds the tone cold"), add(inA, alice, "is moving house")
	elsewhere, private, bobs := add(inB, alice, "noticed in B"), add(dm, alice, "noticed in a DM"), add(inA, bob, "bob's")

	var changes []PersonMemoryChange
	for _, id := range []int64{requested, elsewhere, private, bobs} {
		changes = append(changes, PersonMemoryChange{Action: MemoryUpdate, UserID: alice, MemoryID: id, Memory: "hijacked"},
			PersonMemoryChange{Action: MemoryDelete, UserID: alice, MemoryID: id})
	}
	if applied := apply(inA, &trace2, changes...); len(applied) != 0 {
		t.Errorf("a pass over room A made the changes %+v, which aren't its to make", applied)
	}
	if applied := apply(inA, &trace2,
		PersonMemoryChange{Action: MemoryUpdate, UserID: alice, MemoryID: cold, Memory: "likes a friendly tone"},
		PersonMemoryChange{Action: MemoryDelete, UserID: alice, MemoryID: stale},
	); len(applied) != 2 {
		t.Errorf("the changes applied are %+v, want both", applied)
	}
	if applied := apply(dm, &trace2, PersonMemoryChange{Action: MemoryUpdate, UserID: alice, MemoryID: private, Memory: "revised in a DM"}); len(applied) != 1 {
		t.Error("a pass over a direct chat didn't change what was noticed in one")
	}

	texts := func(memories []UserMemory, err error) string {
		if err != nil {
			t.Fatal(err)
		}
		var texts []string
		for _, m := range memories {
			texts = append(texts, m.Source+": "+m.Memory)
		}
		return fmt.Sprint(texts)
	}
	if got, want := texts(GetRoomMembersMemories(ctx, roomA, []string{alice, bob})),
		"[requested: asked for noticed: likes a friendly tone noticed: bob's]"; got != want {
		t.Errorf("room A's memories are %s, want %s", got, want)
	}
	if got, want := texts(GetMemoriesIn(ctx, alice, dm)),
		"[requested: asked for noticed: likes a friendly tone noticed: noticed in B noticed: revised in a DM]"; got != want {
		t.Errorf("Alice's memories in a direct chat are %s, want %s", got, want)
	}
	if traced := count(t, "user_memory WHERE id = "+fmt.Sprint(cold)+" AND created_trace_id = 'trace-1' AND updated_trace_id = 'trace-2' AND updated_at >= created_at"); traced != 1 {
		t.Error("a revised memory doesn't record the traces of the passes that wrote it")
	}
	if counts, err := CountUserMemories(ctx); err != nil || counts[MemoryRequested] != 1 || counts[MemoryNoticed] != 4 {
		t.Errorf("CountUserMemories() = %v, %v, want 1 requested and 4 noticed", counts, err)
	}

	// A change the table refuses undoes the whole pass
	if _, err := ApplyPassChanges(ctx, inA, PassChanges{
		Room:   []RoomMemoryChange{{Action: MemoryAdd, Memory: "would be added"}},
		People: []PersonMemoryChange{{Action: MemoryAdd, UserID: alice, Memory: strings.Repeat("x", 201)}},
	}, RoomMemoryProgress{RoomID: roomA, ReflectedUntil: 20, LastAttemptAt: chatT0}, nil); err == nil {
		t.Fatal("a noticed memory over 200 characters gave no error")
	}
	if memories, _ := GetRoomMemories(ctx, roomA); len(memories) != 0 {
		t.Errorf("a failed pass left %d memories of the room", len(memories))
	}

	// Their person can have them deleted like any other, and nobody else
	if ok, _ := DeleteMemoryIn(ctx, bob, cold, inA); ok {
		t.Error("Bob had a memory noticed about Alice deleted")
	}
	if ok, _ := DeleteMemoryIn(ctx, alice, cold, inA); !ok {
		t.Error("Alice couldn't have a memory noticed about her deleted")
	}
}

// What the bot noticed doesn't push out what someone asked it to remember, or the other way round
func TestMemoryLimitsAreForEachSource(t *testing.T) {
	useTestDatabase(t)
	ctx := context.Background()
	inA := MemoryView{RoomID: roomA}
	if err := SaveMemory(ctx, alice, "asked for", inA); err != nil {
		t.Fatal(err)
	}
	changes := make([]PersonMemoryChange, maxShownMemories+1)
	for i := range changes {
		changes[i] = PersonMemoryChange{Action: MemoryAdd, UserID: alice, Memory: fmt.Sprintf("noticed %03d", i)}
	}
	if _, err := ApplyPassChanges(ctx, inA, PassChanges{People: changes}, RoomMemoryProgress{RoomID: roomA, LastAttemptAt: chatT0}, nil); err != nil {
		t.Fatal(err)
	}

	for name, get := range map[string]func() ([]UserMemory, error){
		"the dashboard": func() ([]UserMemory, error) { return GetUserMemories(ctx, alice) },
		"her direct chat": func() ([]UserMemory, error) {
			return GetMemoriesIn(ctx, alice, MemoryView{RoomID: "!dm:example.com", IsDM: true})
		},
		"the room": func() ([]UserMemory, error) { return GetRoomMembersMemories(ctx, roomA, []string{alice}) },
	} {
		memories, err := get()
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(memories, func(m UserMemory) bool { return m.Source == MemoryRequested }) || len(memories) != maxShownMemories+1 {
			t.Errorf("%s gets %d memories, want the requested one and the %d most recent noticed", name, len(memories), maxShownMemories)
		}
	}
}

// The timestamps a pass is judged by come from the database
func TestRoomMemoryStateLatestAt(t *testing.T) {
	useTestDatabase(t)
	ctx := context.Background()
	storeTurn(t, question(roomA, "$q1", alice, "hi"), "", "hello", "$a1")
	if _, err := pool.Exec(ctx, "UPDATE chat_history SET timestamp = now() - interval '2 hours'"); err != nil {
		t.Fatal(err)
	}
	state, _ := GetRoomMemoryState(ctx, roomA)
	if state.LatestAt == nil || time.Since(*state.LatestAt) < 119*time.Minute {
		t.Errorf("the room's latest row is from %v, want two hours ago", state.LatestAt)
	}
}
