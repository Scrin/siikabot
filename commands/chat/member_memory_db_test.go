package chat

import (
	"context"
	"fmt"
	"testing"

	"github.com/Scrin/siikabot/db"
	"github.com/Scrin/siikabot/matrix"
	"github.com/Scrin/siikabot/testutil/dbtest"
)

// What the people in a room asked the bot to remember reaches every turn there, whoever is speaking.
// In a group room, that's what its members saved in it: never what they saved elsewhere, and never
// what someone who isn't a member saved. In a direct chat, it's all of the other person's memories.
func TestMemberMemoriesFor(t *testing.T) {
	dbtest.Use(t)
	ctx := context.Background()
	group := testRoom("Siika HQ", alice, bob, botSelf)
	dm := roomInfo{id: "!dm:example.com", known: true, Room: matrix.Room{Members: []matrix.Member{alice, botSelf}}}
	inGroup, elsewhere, inDM := db.MemoryView{RoomID: group.id}, db.MemoryView{RoomID: "!other:example.com"}, db.MemoryView{RoomID: dm.id, IsDM: true}

	for _, saved := range []struct {
		userID, memory string
		view           db.MemoryView
	}{
		{bob.UserID, "Bob here", inGroup},
		{alice.UserID, "Alice here", inGroup},
		{carol.UserID, "Carol, who isn't a member, here", inGroup},
		{alice.UserID, "Alice elsewhere", elsewhere},
		{alice.UserID, "Alice in private", inDM},
		{alice.UserID, "Alice here again", inGroup},
	} {
		if err := db.SaveMemory(ctx, saved.userID, saved.memory, saved.view); err != nil {
			t.Fatal(err)
		}
	}

	texts := func(memories []db.UserMemory) string {
		var texts []string
		for _, memory := range memories {
			texts = append(texts, memory.Memory)
		}
		return fmt.Sprint(texts)
	}
	// By person, and each person's oldest first
	if got, want := texts(memberMemoriesFor(ctx, group)), "[Alice here Alice here again Bob here]"; got != want {
		t.Errorf("the group room's turns get %s, want %s", got, want)
	}
	if got, want := texts(memberMemoriesFor(ctx, dm)), "[Alice here Alice elsewhere Alice in private Alice here again]"; got != want {
		t.Errorf("the direct chat's turns get %s, want %s", got, want)
	}
}
