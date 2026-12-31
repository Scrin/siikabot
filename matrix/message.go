package matrix

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/rs/zerolog/log"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// Message is a room message fetched from the homeserver, decrypted if it was encrypted
type Message struct {
	RoomID    string
	EventID   string
	Sender    string
	Timestamp time.Time

	// MsgType, Body and FormattedBody are empty when the event isn't a message or its content could
	// not be decrypted. Body and FormattedBody hold only what the sender wrote: the quote of an
	// earlier message that a reply may open with is removed.
	MsgType       string
	Body          string
	FormattedBody string
	// RelatesTo is where the message sits: the message it replies to, and the thread it is in. Nil
	// for a message that relates to no other, or whose content couldn't be read.
	RelatesTo *event.RelatesTo
	// EditEventID is the edit the content comes from, for a message fetched as it now reads (see
	// FetchCurrentMessage), and empty for one as it was sent
	EditEventID string

	// content is the event content as sent, for the media details of an image
	content map[string]any
}

// Caption returns the caption of an image: its body, when the message also names the file
// separately. Without a separate file name, the body is the file's name.
func (m *Message) Caption() string {
	fileName, _ := m.content["filename"].(string)
	if fileName == "" || m.Body == fileName {
		return ""
	}
	return m.Body
}

// FetchMessage fetches a single event, decrypting it if necessary. It is one round trip however
// the caller uses the message: who sent it, what it says, and where to download an image from.
//
// An event whose content can't be decrypted is still returned, just without the content. The
// sender is part of the unencrypted envelope, and telling who a reply went to needs nothing more.
func FetchMessage(ctx context.Context, roomID, eventID string) (*Message, error) {
	evt, err := client.GetEvent(ctx, id.RoomID(roomID), id.EventID(eventID))
	if err != nil {
		log.Error().Ctx(ctx).Err(err).Str("room_id", roomID).Str("event_id", eventID).Msg("Failed to fetch event")
		return nil, fmt.Errorf("failed to fetch event: %w", err)
	}
	return messageFromEvent(roomID, decrypted(ctx, roomID, evt)), nil
}

// EventSender returns who sent an event, and nothing else about it. Unlike in FetchMessage, an event
// that can't be read is expected: it may be from before the bot joined.
//
// It's asked for the message someone reacted or replied to, and the stats don't keep whose it was. So neither the
// request's trace, whose URL has the event's ID, nor the log says which event it was.
func EventSender(ctx context.Context, roomID, eventID string) (string, error) {
	evt, err := client.GetEvent(context.WithValue(ctx, untracedKey{}, true), id.RoomID(roomID), id.EventID(eventID))
	if err != nil {
		log.Debug().Ctx(ctx).Str("room_id", roomID).Msg("Failed to look up who sent an event")
		return "", fmt.Errorf("failed to look up who sent an event: %w", err)
	}
	return evt.Sender.String(), nil
}

// FetchCurrentMessage fetches a message as it now reads: as its sender's latest edit that stands, or
// as sent. Homeservers no longer apply edits to the events they return, so the edits are asked for
// separately. Who sent the message, when, and where it sits stay as sent.
func FetchCurrentMessage(ctx context.Context, roomID, eventID string) (*Message, error) {
	msg, err := FetchMessage(ctx, roomID, eventID)
	if err != nil || msg.MsgType == "" {
		return msg, err
	}
	edit, err := LatestEdit(ctx, roomID, eventID, msg.Sender)
	if err != nil {
		// Already logged. The message as sent would show what an edit may have taken back.
		return nil, err
	}
	if edit == nil {
		return msg, nil
	}
	current := *msg
	current.MsgType, current.Body, current.FormattedBody = edit.MsgType, edit.Body, edit.FormattedBody
	current.content, current.EditEventID = edit.content, edit.EventID
	return &current, nil
}

// LatestEdit returns the latest edit of a message by its sender that still stands, as the message
// reads after it, or nil if none does. A redacted edit has no content left, and an edit by anyone
// else doesn't count, as clients show neither. The message's EventID is the edit's.
func LatestEdit(ctx context.Context, roomID, eventID, sender string) (*Message, error) {
	resp, err := client.GetRelations(ctx, id.RoomID(roomID), id.EventID(eventID), &mautrix.ReqGetRelations{
		RelationType: event.RelReplace,
		Dir:          mautrix.DirectionBackward,
		Limit:        50,
	})
	if err != nil {
		log.Error().Ctx(ctx).Err(err).Str("room_id", roomID).Str("event_id", eventID).Msg("Failed to fetch a message's edits")
		return nil, fmt.Errorf("failed to fetch the edits of a message: %w", err)
	}
	// Newest first
	for _, evt := range resp.Chunk {
		if evt.Sender.String() != sender {
			continue
		}
		evt = decrypted(ctx, roomID, evt)
		if evt.Type != event.EventMessage {
			continue
		}
		newContent, ok := evt.Content.Raw["m.new_content"].(map[string]any)
		if !ok {
			continue
		}
		edit := &Message{
			RoomID:    roomID,
			EventID:   evt.ID.String(),
			Sender:    evt.Sender.String(),
			Timestamp: time.UnixMilli(evt.Timestamp),
			content:   newContent,
		}
		edit.MsgType, _ = newContent["msgtype"].(string)
		edit.Body, _ = newContent["body"].(string)
		edit.FormattedBody, _ = newContent["formatted_body"].(string)
		return edit, nil
	}
	return nil, nil
}

// decrypted is an event decrypted, if it was encrypted and can be. One that can't be is returned as
// it came, and only its envelope can be read.
func decrypted(ctx context.Context, roomID string, evt *event.Event) *event.Event {
	if evt.Type != event.EventEncrypted {
		return evt
	}
	if evt.RoomID == "" {
		evt.RoomID = id.RoomID(roomID)
	}
	if err := evt.Content.ParseRaw(evt.Type); err != nil {
		log.Error().Ctx(ctx).Err(err).
			Str("room_id", roomID).
			Str("event_id", evt.ID.String()).
			Msg("Failed to parse encrypted event content")
	}
	decryptedEvt, err := olmMachine.DecryptMegolmEvent(ctx, evt)
	if err != nil {
		log.Error().Ctx(ctx).Err(err).
			Str("room_id", roomID).
			Str("event_id", evt.ID.String()).
			Msg("Failed to decrypt event")
		return evt
	}
	return decryptedEvt
}

// MessageFromEvent reads a message event as it arrived through sync, decrypted if it was encrypted,
// such as an image whose caption addressed the bot
func MessageFromEvent(evt *event.Event) *Message {
	return messageFromEvent(evt.RoomID.String(), evt)
}

// messageFromEvent reads a fetched event. Anything but a readable message, such as another event
// type or content that is still encrypted, yields only the envelope: who sent it, and when.
func messageFromEvent(roomID string, evt *event.Event) *Message {
	msg := &Message{
		RoomID:    roomID,
		EventID:   evt.ID.String(),
		Sender:    evt.Sender.String(),
		Timestamp: time.UnixMilli(evt.Timestamp),
	}
	if evt.Type != event.EventMessage {
		return msg
	}

	content := evt.Content.Raw
	msg.content = content
	msg.MsgType, _ = content["msgtype"].(string)
	msg.Body, _ = content["body"].(string)
	msg.FormattedBody, _ = content["formatted_body"].(string)
	msg.RelatesTo = relationOf(content)

	// A reply may open with a quote of the message it replies to. Whoever referred to this message
	// did not refer to that one, so only this message's own words are kept.
	if isReply(content) {
		msg.Body = StripReplyFallback(msg.Body)
		msg.FormattedBody = StripMxReply(msg.FormattedBody)
	}

	return msg
}

// relationOf reads the relation of event content, nil if it has none
func relationOf(content map[string]any) *event.RelatesTo {
	raw, ok := content["m.relates_to"]
	if !ok {
		return nil
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var rel event.RelatesTo
	if err := json.Unmarshal(encoded, &rel); err != nil {
		return nil
	}
	return &rel
}

// isReply reports whether event content carries a reply relation
func isReply(content map[string]any) bool {
	relatesTo, _ := content["m.relates_to"].(map[string]any)
	_, ok := relatesTo["m.in_reply_to"].(map[string]any)
	return ok
}

// IsFirstThreadReply reports whether an event is the earliest reply in the thread under root.
//
// A thread message's own relation can't answer that. It names the root either way, and its reply
// fallback points at whatever the sender's client took to be the latest message in the thread.
// The server knows the actual order, so it is asked for the thread's oldest reply.
func IsFirstThreadReply(ctx context.Context, roomID, rootID, eventID string) (bool, error) {
	resp, err := client.GetRelations(ctx, id.RoomID(roomID), id.EventID(rootID), &mautrix.ReqGetRelations{
		RelationType: event.RelThread,
		Dir:          mautrix.DirectionForward,
		Limit:        1,
	})
	if err != nil {
		log.Error().Ctx(ctx).Err(err).
			Str("room_id", roomID).
			Str("root_event_id", rootID).
			Str("event_id", eventID).
			Msg("Failed to get the first reply of a thread")
		return false, fmt.Errorf("failed to get thread relations: %w", err)
	}

	return len(resp.Chunk) > 0 && resp.Chunk[0].ID.String() == eventID, nil
}
