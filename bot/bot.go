package bot

import (
	"context"
	"runtime/debug"
	"strings"
	"time"

	"github.com/Scrin/siikabot/api"
	"github.com/Scrin/siikabot/auth"
	authcmd "github.com/Scrin/siikabot/commands/auth"
	"github.com/Scrin/siikabot/commands/chat"
	"github.com/Scrin/siikabot/commands/federation"
	"github.com/Scrin/siikabot/commands/remind"
	"github.com/Scrin/siikabot/commands/stats"
	"github.com/Scrin/siikabot/config"
	"github.com/Scrin/siikabot/constants"
	"github.com/Scrin/siikabot/db"
	"github.com/Scrin/siikabot/logging"
	"github.com/Scrin/siikabot/matrix"
	"github.com/Scrin/siikabot/metrics"
	"github.com/Scrin/siikabot/tracing"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/otel/trace"
	"maunium.net/go/mautrix/event"
)

func handleTextEvent(ctx context.Context, evt *event.Event) {
	if evt.Sender.String() == config.UserID {
		return
	}

	ctx = logging.ContextWithStr(ctx, "msg_room_id", evt.RoomID.String())
	ctx = logging.ContextWithStr(ctx, "msg_sender", evt.Sender.String())
	ctx = logging.ContextWithStr(ctx, "msg_event_id", evt.ID.String())

	msgtype := ""
	if m, ok := evt.Content.Raw["msgtype"].(string); ok {
		msgtype = m
	}

	attrs := messageAttrs(evt.RoomID.String(), evt.Sender.String(), evt.ID.String())

	// Everything from here to the dispatch below is real work — a reply lookup against the
	// homeserver, mention detection, counting the message — and until this span existed it all
	// happened before any span was open. That had two costs: its latency was invisible, because
	// the handler span only starts once the routing decision is already made, and every call it
	// made produced a parentless span of its own. Those orphans were the bulk of the junk traces
	// in Tempo.
	//
	// The handler spans started below are children of this one and outlive it, since they run
	// asynchronously. That is legal and reads correctly: this span is the routing, not the work.
	ctx, routeSpan := tracer.Start(ctx, "message.route",
		trace.WithSpanKind(trace.SpanKindConsumer),
		trace.WithAttributes(attrs...))
	defer routeSpan.End()

	content := evt.Content.AsMessage()
	isEdit := content.RelatesTo.GetReplaceID() != ""
	// Taken before the work of routing, so that what arrives before midnight counts for that day
	arrived := time.Now()
	details := countDetails(ctx, evt, attrs, arrived)

	// What the message was handled as, if anything
	var handled constants.Command
	switch msgtype {
	case "m.text":
		// An edit is never handled as a new message, not even when it reads like a command
		if isEdit {
			handled = routeEdit(ctx, evt, attrs, false)
			break
		}

		// Anyone in a room can send a message without a body, or with one that isn't text
		msg, ok := evt.Content.Raw["body"].(string)
		if !ok {
			log.Debug().Ctx(ctx).
				Str("room_id", evt.RoomID.String()).
				Str("sender", evt.Sender.String()).
				Msg("Ignoring a text message without a body")
			break
		}

		// Track message stats asynchronously. Not for an edit, which changes a message that was
		// already counted.
		messages := traced(ctx, "stats.message", attrs, func(ctx context.Context) {
			db.UpdateMessageStats(ctx, evt.RoomID.String(), evt.Sender.String(), msg)
		})
		traced(ctx, "stats.room_daily", attrs, func(ctx context.Context) {
			db.UpdateRoomDailyStats(ctx, evt.RoomID.String(), msg)
		})

		format, _ := evt.Content.Raw["format"].(string)
		formattedBody, _ := evt.Content.Raw["formatted_body"].(string)
		cmd := constants.Command(strings.Split(msg, " ")[0])
		handled = cmd

		switch cmd {
		case constants.CommandRemind:
			traced(ctx, "command.remind", attrs, func(ctx context.Context) {
				remind.Handle(ctx, evt.RoomID.String(), evt.Sender.String(), msg, format, formattedBody)
			})
		case constants.CommandChat:
			threadRootID := content.RelatesTo.GetThreadParent().String()
			traced(ctx, "command.chat", attrs, func(ctx context.Context) {
				chat.Handle(ctx, evt.RoomID.String(), evt.Sender.String(), evt.ID.String(), threadRootID, msg)
			})
		case constants.CommandServers:
			traced(ctx, "command.servers", attrs, func(ctx context.Context) {
				federation.Handle(ctx, evt.RoomID.String(), msg)
			})
		case constants.CommandAuth:
			traced(ctx, "command.auth", attrs, func(ctx context.Context) {
				authcmd.Handle(ctx, evt.RoomID.String(), evt.Sender.String(), msg)
			})
		case constants.CommandStats:
			traced(ctx, "command.stats", attrs, func(ctx context.Context) {
				waitUntilCounted(ctx, details, messages)
				stats.Handle(ctx, evt.RoomID.String(), evt.Sender.String(), msg, formattedBody)
			})
		default:
			handled = routeToChat(ctx, evt, attrs, msg, formattedBody, nil)
		}
	case "m.image":
		// An image with a caption can address the bot like a text message does, and then the image
		// comes with it
		if isEdit {
			handled = routeEdit(ctx, evt, attrs, false)
		} else if caption := content.GetCaption(); caption != "" {
			handled = routeToChat(ctx, evt, attrs, caption, content.GetFormattedCaption(), matrix.MessageFromEvent(evt))
		}
	}

	if handled != "" {
		matrix.MarkRead(ctx, evt.RoomID.String(), evt.ID.String())
		log.Debug().Ctx(ctx).
			Str("command", string(handled)).
			Str("room_id", evt.RoomID.String()).
			Str("sender", evt.Sender.String()).
			Msg("Handled command")
		metrics.RecordCommandHandled(handled)
	}

	// Every other message from someone else is one the chat model never sees, and only how many
	// there were is kept. An edit changes a message that was already counted.
	routedToChat := handled == constants.CommandMention || handled == constants.CommandReply
	if routedToChat {
		countToBot(ctx, evt, attrs, arrived)
	} else if handled != "" {
		countCommand(ctx, evt, attrs, arrived)
	}
	if !routedToChat && !isEdit {
		if err := db.CountUnseenMessage(ctx, evt.RoomID.String()); err != nil {
			// Already logged. The count is only ever a hint.
			_ = err
		}
	}
}

// botNames returns the names a message can address the bot by: its global display name, and its
// display name in the room when it has a different one there
func botNames(ctx context.Context, roomID string) []string {
	names := []string{matrix.GetDisplayName(ctx, config.UserID)}
	if room, err := matrix.GetRoom(ctx, roomID); err == nil {
		if member, ok := room.Member(config.UserID); ok && member.DisplayName != "" {
			names = append(names, member.DisplayName)
		}
	}
	return names
}

// roomMembers returns the joined members of a room, or none if the room can't be looked up
func roomMembers(ctx context.Context, roomID string) []matrix.Member {
	room, err := matrix.GetRoom(ctx, roomID)
	if err != nil {
		// Already logged
		return nil
	}
	return room.Members
}

// handleRedactionEvent removes a redacted message from the chat history. A message whose edit was
// redacted reads again as it did before the edit. The redacted event is in the content from room
// version 11 on, and at the top level of the event before that.
//
// Handled right here in the sync loop rather than in a goroutine: a chat turn for the redacted
// message may already be running, and it stops the moment the redaction is recorded. Redactions are
// rare enough that the wait costs nothing.
func handleRedactionEvent(ctx context.Context, evt *event.Event) {
	redacts := evt.Redacts
	if redacts == "" {
		redacts = evt.Content.AsRedaction().Redacts
	}
	if redacts == "" {
		return
	}

	attrs := messageAttrs(evt.RoomID.String(), evt.Sender.String(), evt.ID.String())
	tracing.Run(ctx, tracer, "chat.forget", func(ctx context.Context) {
		roomID := evt.RoomID.String()
		chat.ForgetEvent(ctx, roomID, redacts.String())
		for _, msg := range chat.EditedBy(ctx, roomID, redacts.String()) {
			revertEdit(ctx, roomID, msg)
		}
	}, trace.WithSpanKind(trace.SpanKindConsumer), trace.WithAttributes(attrs...))
}

func handleMemberEvent(ctx context.Context, evt *event.Event) {
	if evt.Content.Raw["membership"] == "invite" && evt.GetStateKey() == config.UserID {
		matrix.JoinRoom(ctx, evt.RoomID.String())
		log.Info().
			Str("room_id", evt.RoomID.String()).
			Str("inviter", evt.Sender.String()).
			Msg("Joined room from invite")
	}
}

// handleEvent handles an event from the sync loop. It runs in the loop itself, where a panic would
// end the sync and with it the bot, and anyone in a room can send an event that the code doesn't
// expect, so a panic is recovered and logged here.
func handleEvent(ctx context.Context, evt *event.Event, wasEncrypted bool) {
	defer recoverFromEvent(ctx, evt)

	switch evt.Type {
	case event.EventMessage:
		handleTextEvent(ctx, evt)
	case event.EventReaction, event.EventSticker:
		// Nothing but counted
		countDetails(ctx, evt, messageAttrs(evt.RoomID.String(), evt.Sender.String(), evt.ID.String()), time.Now())
	case event.StateMember:
		handleMemberEvent(ctx, evt)
	case event.EventRedaction:
		handleRedactionEvent(ctx, evt)
	}
	subtype := ""
	if m, ok := evt.Content.Raw["msgtype"].(string); ok {
		subtype = m
	}
	metrics.RecordEventHandled(evt.Type.String(), subtype, wasEncrypted)
}

// handleMissedEvent handles a redaction or an edit that the bot missed while it was away, found in the
// gap behind a sync. The chat history follows it, but a missed edit is never answered, as no message
// in the gap is.
func handleMissedEvent(ctx context.Context, evt *event.Event) {
	defer recoverFromEvent(ctx, evt)

	switch evt.Type {
	case event.EventRedaction:
		handleRedactionEvent(ctx, evt)
	case event.EventMessage:
		if evt.Sender.String() == config.UserID {
			return
		}
		attrs := messageAttrs(evt.RoomID.String(), evt.Sender.String(), evt.ID.String())
		tracing.Run(ctx, tracer, "message.missed_edit", func(ctx context.Context) {
			routeEdit(ctx, evt, attrs, true)
		}, trace.WithSpanKind(trace.SpanKindConsumer), trace.WithAttributes(attrs...))
	}
}

// recoverFromEvent recovers from a panic while handling an event in the sync loop, where it would end
// the sync and with it the bot, and logs it
func recoverFromEvent(ctx context.Context, evt *event.Event) {
	if r := recover(); r != nil {
		log.Error().Ctx(ctx).
			Interface("panic", r).
			Str("stack", string(debug.Stack())).
			Str("room_id", evt.RoomID.String()).
			Str("sender", evt.Sender.String()).
			Str("event_id", evt.ID.String()).
			Str("event_type", evt.Type.String()).
			Msg("Recovered from a panic while handling an event")
	}
}

func Init(ctx context.Context) error {
	if err := db.Init(); err != nil {
		return err
	}
	if err := matrix.Init(ctx, handleEvent, handleMissedEvent); err != nil {
		return err
	}

	resp, err := matrix.InitialSync(ctx)
	if err != nil {
		return err
	}
	for roomID := range resp.Rooms.Invite {
		matrix.JoinRoom(ctx, roomID.String())
		log.Info().
			Str("room_id", roomID.String()).
			Msg("Joined room during initial sync")
	}

	// Before anything can send a message: in an encrypted room, the room key goes to the members
	// the state store lists
	if err := matrix.RebuildRoomMembers(ctx); err != nil {
		return err
	}

	remind.Init(ctx)
	chat.Init(ctx)
	auth.Init()
	api.Init()
	initHTTP()

	return nil
}

func Run(ctx context.Context) error {
	return matrix.Sync(ctx)
}
