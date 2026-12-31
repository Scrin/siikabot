package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/Scrin/siikabot/config"
	"github.com/Scrin/siikabot/db"
	"github.com/Scrin/siikabot/llm"
	"github.com/Scrin/siikabot/metrics"
	"github.com/Scrin/siikabot/webfetch"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Besides its memories of a room, a pass keeps what the bot has noticed about the people it talked with
// there, above all how each of them likes to be answered. These are kept with what people asked the bot to
// remember (user_memory), marked as noticed, and are used in the same places: one from a group room in that
// room and in the person's direct chats, and one from a direct chat only in direct chats.
//
// Whatever the model does, the code sees to it that a pass changes the noticed memories of only the people
// who wrote to the bot in the conversations it was shown, that each change names the conversations it is
// based on, and that they were all started by that person. That a memory says what those conversations
// show, that it isn't sensitive, and that someone who doesn't want to be remembered isn't, is up to the
// pass's instructions. So the conversations behind each change are traced and logged, by their event IDs.

// The limits of what the bot notices about a person, in each group room and in their direct chats. All of
// it is in the system prompt of each turn there, so together it costs about 500 tokens a person at most.
const (
	maxPersonMemories     = 10
	maxPersonMemoryLength = 200 // characters, which the user_memory table checks as well
)

// peopleTool is how a pass says what to change of what the bot has noticed about people. Like
// reflectionTool, it never runs.
var peopleTool = llm.ToolDefinition{
	Type: "function",
	Function: llm.FunctionSchema{
		Name: "update_people_memories",
		Description: "Change your memories of the people you talked with: add new ones, update ones that have become " +
			"more accurate, and delete ones that turned out wrong or no longer hold. The changes are made in order.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"changes": {
					"type": "array",
					"description": "The changes to make, in order",
					"items": {
						"type": "object",
						"properties": {
							"action": {
								"type": "string",
								"enum": ["add", "update", "delete"],
								"description": "'add' a new memory, 'update' an existing one with new text, or 'delete' one"
							},
							"user_id": {
								"type": "string",
								"description": "The user ID of the person the memory is about, such as @alice:example.org"
							},
							"memory_id": {
								"type": "integer",
								"description": "The ID of the memory to update or delete"
							},
							"memory": {
								"type": "string",
								"description": "The memory's text, for add and update: one short sentence in English, under 200 characters, without links, host names, IP addresses or user IDs"
							},
							"conversations": {
								"type": "array",
								"items": {"type": "integer"},
								"description": "The numbers of the conversations the change is based on, all of them started by this person"
							}
						},
						"required": ["action", "user_id", "conversations"]
					}
				}
			},
			"required": ["changes"]
		}`),
	},
}

// passPerson is someone a pass may remember things about, with what is remembered of them where the pass is
type passPerson struct {
	userID string
	name   string
	// noticed is what the bot noticed about them, which the pass may change
	noticed []db.UserMemory
	// elsewhere is what it noticed about them in group rooms, for a pass over their direct chat, which
	// shows it but can't change it
	elsewhere []db.UserMemory
	// requested is what they asked the bot to remember, which no pass changes
	requested []db.UserMemory
}

// passPeople are the people a pass may remember things about: the ones who started a conversation it is
// shown and are still in the room, in the order they first did. memories are those of the room's members, as
// a turn there would show them, so a pass over a group room has none from a direct chat.
func passPeople(room roomInfo, shown []conversation, memories []db.UserMemory) []passPerson {
	var people []passPerson
	listed := make(map[string]int)
	for _, c := range shown {
		userID := c.question.UserID
		if _, ok := listed[userID]; ok || userID == config.UserID {
			continue
		}
		if _, ok := room.Member(userID); !ok {
			continue
		}
		listed[userID] = len(people)
		people = append(people, passPerson{userID: userID, name: memberDisplayName(room, userID)})
	}

	for _, memory := range memories {
		i, ok := listed[memory.UserID]
		if !ok {
			continue
		}
		p := &people[i]
		switch {
		case memory.Source != db.MemoryNoticed:
			p.requested = append(p.requested, memory)
		case room.isDM() && memory.RoomID != nil:
			p.elsewhere = append(p.elsewhere, memory)
		default:
			p.noticed = append(p.noticed, memory)
		}
	}
	return people
}

// peopleInstructions tell a pass what to remember about people and how
func peopleInstructions(direct bool) string {
	toTheirFace := "Only what you would say to their face with the others here listening."
	if direct {
		toTheirFace = "Only what you would say to their face."
	}
	return `## What to remember about people
What helps you talk with each person as someone who knows them would. Most of all, how they like to be answered: the tone, the length, how technical, how much explanation. Then what they work on, what they know well, and what they keep coming back to.
- Look for how people react to your answers. If someone shows that an answer was too cold, too long, too technical or otherwise not to their liking, remember how to answer them instead. Once is enough, whether they say it outright or just make it clear. Being unhappy with what an answer said, such as a mistake in it, isn't the same as being unhappy with how it was said.
- Write what helps you answer them, not a verdict on them: "Finds the default tone cold: answer in a friendlier, more relaxed way" or "Prefers short answers without jargon", not "Gets annoyed easily".
- Only from what the person wrote to you themselves, in messages whose header names them. Never from what others say about them or from messages they quote. Your own answers only show what they reacted to. Each change names the conversations it's based on, all of them started by that person.
- For anything other than how they like to be answered, once isn't a habit. Say how sure you are: "once mentioned running Proxmox at home" becomes "runs Proxmox at home" when it keeps coming up.
- Asking about something doesn't make it an interest, and a task they wanted help with isn't a fact about them.
- ` + toTheirFace + ` Never health, finances, religion, politics, relationships, moods, whereabouts, or judgements of their character or abilities, even if they brought it up. If they want you to remember such a thing, they'll ask you to.
- When someone asked you to forget something about them, delete it if it's still there, and don't note it again.
- When someone doesn't want you to remember things about them, or some kind of thing, add nothing of that kind and delete what you have, until they say otherwise. If that request isn't among what they asked you to remember, keep it as a memory, and nothing more.
- Don't repeat what they asked you to remember. If one of your memories says the same or contradicts it, delete yours.
- Delete what has gone stale, such as a project from long ago that never comes up. A preference isn't stale because nobody mentions it: it may be why they stopped complaining.
- Don't guess anyone's gender. Write without pronouns, or use "they", unless they've told you.`
}

// peopleSection lists the people a pass may remember things about, each with what the bot has noticed about
// them, by ID and with when it was last revised, and what they asked it to remember, which the pass isn't to
// repeat. Every memory is on a line of its own, as in the chat's prompt, so none passes for another person's.
func peopleSection(people []passPerson) string {
	parts := make([]string, len(people))
	for i, p := range people {
		var b strings.Builder
		b.WriteString(person(p.name, p.userID))
		if len(p.noticed) == 0 {
			b.WriteString("\nNone yet.")
		}
		for _, memory := range p.noticed {
			fmt.Fprintf(&b, "\n- [ID: %d, last revised %s] %s", memory.ID,
				memory.UpdatedAt.In(displayLocation()).Format("2006-01-02"), oneLine(memory.Memory))
		}
		if len(p.elsewhere) > 0 {
			b.WriteString("\nWhat you noticed in group rooms, which you can't change here:")
			for _, memory := range p.elsewhere {
				b.WriteString("\n- " + oneLine(memory.Memory))
			}
		}
		if len(p.requested) > 0 {
			b.WriteString("\nThey asked you to remember:")
			for _, memory := range p.requested {
				b.WriteString("\n- " + oneLine(memory.Memory))
			}
		}
		parts[i] = b.String()
	}
	return "## Your memories of the people you talked with\n" + strings.Join(parts, "\n\n")
}

// personDecision is a change a pass proposed to what the bot has noticed about a person: the messages that
// started the conversations it cites, by event ID, the text the memory had before it, for an update or
// delete, and the reason it was rejected, empty if it was accepted
type personDecision struct {
	change   db.PersonMemoryChange
	eventIDs []string
	previous string
	reason   string
}

// accepted reports whether the change keeps to the rules
func (d personDecision) accepted() bool {
	return d.reason == ""
}

// acceptedPersonDecisions returns the decisions to carry out, in the order they were proposed
func acceptedPersonDecisions(decisions []personDecision) []personDecision {
	var accepted []personDecision
	for _, d := range decisions {
		if d.accepted() {
			accepted = append(accepted, d)
		}
	}
	return accepted
}

// personMemoryChanges reads the changes a pass proposed to what the bot has noticed about people, and checks
// each in order, as memoryChanges does those of a room. people are the ones the pass may remember things
// about, and shown the conversations it was shown, which it cites by their numbers.
func personMemoryChanges(calls []llm.ToolCall, people []passPerson, shown []conversation) ([]personDecision, error) {
	existing := make(map[string]map[int64]string, len(people))
	count := make(map[string]int, len(people))
	for _, p := range people {
		existing[p.userID] = make(map[int64]string, len(p.noticed))
		for _, memory := range p.noticed {
			existing[p.userID][memory.ID] = memory.Memory
		}
		count[p.userID] = len(p.noticed)
	}

	var decisions []personDecision
	for _, call := range calls {
		var args struct {
			Changes []struct {
				Action        string `json:"action"`
				UserID        string `json:"user_id"`
				MemoryID      int64  `json:"memory_id"`
				Memory        string `json:"memory"`
				Conversations []int  `json:"conversations"`
			} `json:"changes"`
		}
		if err := json.Unmarshal([]byte(call.Function.Arguments), &args); err != nil {
			return nil, fmt.Errorf("failed to parse the arguments of %s: %w", call.Function.Name, err)
		}

		for _, c := range args.Changes {
			d := personDecision{change: db.PersonMemoryChange{
				Action: c.Action, UserID: strings.TrimSpace(c.UserID), MemoryID: c.MemoryID, Memory: strings.TrimSpace(c.Memory),
			}}
			switch c.Action {
			case db.MemoryAdd:
				// An ID given with an add means nothing: the memory doesn't exist yet
				d.change.MemoryID = 0
			case db.MemoryDelete:
				d.change.Memory = ""
			}
			userID := d.change.UserID
			memories, known := existing[userID]
			previous, exists := memories[d.change.MemoryID]
			d.previous = previous

			var badCitation string
			d.eventIDs, badCitation = cited(c.Conversations, userID, shown)
			switch {
			case c.Action != db.MemoryAdd && c.Action != db.MemoryUpdate && c.Action != db.MemoryDelete:
				d.reason = "unknown_action"
			case !known:
				d.reason = "unknown_person"
			case badCitation != "":
				d.reason = badCitation
			case c.Action != db.MemoryAdd && !exists:
				d.reason = "unknown_memory"
			case c.Action != db.MemoryDelete:
				d.reason = invalidPersonMemoryText(d.change.Memory)
				if d.accepted() && c.Action == db.MemoryAdd && count[userID] >= maxPersonMemories {
					d.reason = "person_full"
				}
			}

			if d.accepted() {
				switch c.Action {
				case db.MemoryAdd:
					count[userID]++
				case db.MemoryDelete:
					delete(memories, d.change.MemoryID)
					count[userID]--
				}
			}
			decisions = append(decisions, d)
		}
	}
	return decisions, nil
}

// cited returns the event IDs of the conversations a change about someone cites by number, and why they
// can't carry it, empty if they can: it has to cite at least one, each of them shown, and all started by the
// person it is about
func cited(numbers []int, userID string, shown []conversation) ([]string, string) {
	if len(numbers) == 0 {
		return nil, "no_conversation"
	}
	var eventIDs []string
	reason := ""
	for _, n := range numbers {
		if n < 1 || n > len(shown) {
			return eventIDs, "no_conversation"
		}
		question := shown[n-1].question
		eventIDs = append(eventIDs, question.EventID)
		if question.UserID != userID {
			reason = "not_their_conversation"
		}
	}
	return eventIDs, reason
}

// invalidPersonMemoryText says why the text of a memory isn't one a pass can keep about a person, empty if it
// is. An address has no place in one: it would be in front of the model in every turn, whoever wrote it.
func invalidPersonMemoryText(text string) string {
	if reason := invalidMemoryText(text, maxPersonMemoryLength); reason != "" {
		return reason
	}
	if webfetch.HoldsAddress(text) {
		return "holds_address"
	}
	return ""
}

// recordPersonDecisions traces and logs the changes a pass proposed to what the bot has noticed about people,
// with the conversations behind each, and counts the rejected ones
func recordPersonDecisions(ctx context.Context, span trace.Span, roomID string, decisions []personDecision) {
	for _, d := range decisions {
		attrs := []attribute.KeyValue{
			attribute.String("siikabot.room_memory.user_id", d.change.UserID),
			attribute.String("siikabot.room_memory.action", d.change.Action),
			attribute.Int64("siikabot.room_memory.memory_id", d.change.MemoryID),
			attribute.String("siikabot.room_memory.memory", d.change.Memory),
			attribute.String("siikabot.room_memory.previous_memory", d.previous),
			attribute.StringSlice("siikabot.room_memory.cited_turn_event_ids", d.eventIDs),
			attribute.Bool("siikabot.room_memory.accepted", d.accepted()),
		}
		event := log.Debug()
		if !d.accepted() {
			attrs = append(attrs, attribute.String("siikabot.room_memory.reason", d.reason))
			metrics.RecordPersonMemoryRejectedChange(d.reason)
			event = log.Warn().Str("reason", d.reason)
		}
		event = event.Ctx(ctx).
			Str("room_id", roomID).
			Str("user_id", d.change.UserID).
			Str("action", d.change.Action).
			Int64("memory_id", d.change.MemoryID).
			Str("memory", d.change.Memory).
			Str("previous_memory", d.previous).
			Strs("cited_turn_event_ids", d.eventIDs)
		if d.accepted() {
			event.Msg("Accepted a change to what the bot has noticed about a person")
		} else {
			event.Msg("Rejected a change to what the bot has noticed about a person")
		}
		span.AddEvent("person_change", trace.WithAttributes(attrs...))
	}
}

// recordPersonChanges logs and counts the changes a pass made to what the bot has noticed about people, given
// the ones it decided on and the ones that took effect, in the same order. An update or delete whose person
// had the memory deleted while the pass ran takes no effect. Returns how many people had something changed.
func recordPersonChanges(ctx context.Context, roomID string, decided []personDecision, applied []db.PersonMemoryChange) int {
	var people []string
	for _, d := range decided {
		event := log.Info().Ctx(ctx).
			Str("room_id", roomID).
			Str("user_id", d.change.UserID).
			Str("action", d.change.Action).
			Strs("cited_turn_event_ids", d.eventIDs)
		if len(applied) == 0 || applied[0].Action != d.change.Action ||
			(d.change.Action != db.MemoryAdd && applied[0].MemoryID != d.change.MemoryID) {
			event.Int64("memory_id", d.change.MemoryID).
				Msg("A change to what the bot has noticed about a person found its memory already deleted")
			continue
		}
		event.Int64("memory_id", applied[0].MemoryID).
			Str("memory", d.change.Memory).
			Str("previous_memory", d.previous).
			Msg("Changed what the bot has noticed about a person")
		metrics.RecordPersonMemoryChange(d.change.Action)
		if !slices.Contains(people, d.change.UserID) {
			people = append(people, d.change.UserID)
		}
		applied = applied[1:]
	}
	return len(people)
}
