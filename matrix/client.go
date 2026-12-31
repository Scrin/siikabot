package matrix

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Scrin/siikabot/config"
	"github.com/Scrin/siikabot/logging"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

var (
	client      *mautrix.Client
	olmMachine  *crypto.OlmMachine
	stateStore  *StateStore
	syncStore   *SyncStore
	cryptoStore *CryptoStore

	outboundEvents chan outboundEvent
)

type simpleMessage struct {
	MsgType       string           `json:"msgtype"`
	Body          string           `json:"body"`
	Format        string           `json:"format,omitempty"`
	FormattedBody string           `json:"formatted_body,omitempty"`
	RelatesTo     *event.RelatesTo `json:"m.relates_to,omitempty"`
	DebugData     map[string]any   `json:"fi.2kgwf.debug,omitempty"`
	// WebhookOrigin is the webhook a message was relayed from, nil for the bot's own words
	WebhookOrigin *WebhookOrigin `json:"fi.2kgwf.webhook,omitempty"`
}

func JoinRoom(ctx context.Context, roomID string) {
	_, err := client.JoinRoom(ctx, roomID, &mautrix.ReqJoinRoom{})
	if err != nil {
		log.Error().Err(err).Str("room_id", roomID).Msg("Failed to join room")
	}
}

// displayNameTTL bounds how stale a cached display name may be. Display names change rarely and
// nothing here breaks if one is an hour out of date.
const displayNameTTL = time.Hour

type displayNameEntry struct {
	name      string
	fetchedAt time.Time
}

var displayNameCache = struct {
	sync.Mutex
	entries map[string]displayNameEntry
}{entries: make(map[string]displayNameEntry)}

// GetDisplayName returns a user's display name, cached for displayNameTTL.
//
// The cache is not an optimisation so much as a correction. This is called from mention detection on
// every single incoming message — twice more when a mention matches — and each call used to be a
// live homeserver round trip on the critical path before the bot had even decided what the message
// was. Bot display names in particular are effectively constant.
// fresh reports whether a cached entry can still be served without asking the homeserver
func (e displayNameEntry) fresh() bool {
	return time.Since(e.fetchedAt) < displayNameTTL
}

// lookupDisplayName returns the cached entry for a user, if there is one
func lookupDisplayName(mxid string) (displayNameEntry, bool) {
	displayNameCache.Lock()
	defer displayNameCache.Unlock()

	entry, ok := displayNameCache.entries[mxid]
	return entry, ok
}

func GetDisplayName(ctx context.Context, mxid string) string {
	entry, ok := lookupDisplayName(mxid)
	if ok && entry.fresh() {
		return entry.name
	}

	dn, err := client.GetDisplayName(ctx, id.UserID(mxid))
	if err != nil {
		log.Error().Ctx(ctx).Err(err).Str("user_id", mxid).Msg("Failed to get display name")
		// A failure is deliberately not cached, so a homeserver blip does not pin the fallback for
		// an hour. Any previously cached name is still better than the raw id.
		if ok {
			return entry.name
		}
	}
	if dn == nil {
		return mxid
	}
	// Someone without a display name goes by their user ID, as in clients
	name := dn.DisplayName
	if name == "" {
		name = mxid
	}

	displayNameCache.Lock()
	displayNameCache.entries[mxid] = displayNameEntry{name: name, fetchedAt: time.Now()}
	displayNameCache.Unlock()

	return name
}

func GetRoomName(ctx context.Context, roomID string) string {
	var nameContent struct {
		Name string `json:"name"`
	}
	err := client.StateEvent(ctx, id.RoomID(roomID), event.StateRoomName, "", &nameContent)
	if err != nil {
		log.Debug().Ctx(ctx).Err(err).Str("room_id", roomID).Msg("Failed to get room name")
		return ""
	}
	return nameContent.Name
}

// Init sets up the client, its stores and encryption, and what handles the events sync brings.
// handleEvent handles the events of each sync, and handleMissedEvent the redactions and edits found in
// the gap behind a limited timeline (see gap.go), before the sync's own events.
func Init(ctx context.Context, handleEvent func(ctx context.Context, evt *event.Event, wasEncrypted bool),
	handleMissedEvent func(ctx context.Context, evt *event.Event)) error {
	var err error
	stateStore = NewStateStore()
	syncStore = NewSyncStore()
	cryptoStore = NewCryptoStore()

	client, err = mautrix.NewClient(config.HomeserverURL, "", "")
	if err != nil {
		return err
	}

	// Instrument the homeserver calls. GetDisplayName and FetchMessage sit on the chat path, so
	// without this a turn's trace has unexplained gaps where it was waiting on Matrix.
	//
	// The sync loop is deliberately excluded: it is a single long-poll that runs for the process's
	// lifetime, so it would produce one span per sync cycle carrying no useful information.
	client.Client.Transport = otelhttp.NewTransport(client.Client.Transport, otelhttp.WithFilter(isTraced))
	_, err = client.Login(ctx, &mautrix.ReqLogin{
		Type: mautrix.AuthTypePassword,
		Identifier: mautrix.UserIdentifier{
			Type: mautrix.IdentifierTypeUser,
			User: config.UserID,
		},
		Password:                 config.Password,
		InitialDeviceDisplayName: "Siikabot",
		DeviceID:                 "Siikabot",
		StoreCredentials:         true,
	})
	if err != nil {
		return err
	}
	client.Store = syncStore

	mautrixLogger := log.Logger.Hook(logging.FieldHook{
		Fields: map[string]string{
			"lib": "mautrix",
		},
	})

	olmMachine = crypto.NewOlmMachine(client, &mautrixLogger, cryptoStore, stateStore)
	err = olmMachine.Load(ctx)
	if err != nil {
		return err
	}

	client.Syncer.(mautrix.ExtensibleSyncer).OnSync(olmMachine.ProcessSyncResponse)
	// After the room keys the sync brought, which the missed events may need
	client.Syncer.(mautrix.ExtensibleSyncer).OnSync(missedChangesHandler(handleMissedEvent))

	syncer := client.Syncer.(*mautrix.DefaultSyncer)

	syncer.OnEventType(event.StateMember, func(ctx context.Context, evt *event.Event) {
		olmMachine.HandleMemberEvent(ctx, evt)
		stateStore.SetMembership(ctx, evt)
		invalidateRoom(evt.RoomID.String())
	})
	syncer.OnEventType(event.StateRoomName, func(ctx context.Context, evt *event.Event) {
		invalidateRoom(evt.RoomID.String())
	})
	syncer.OnEventType(event.StateHistoryVisibility, func(ctx context.Context, evt *event.Event) {
		invalidateHistoryVisibility(evt.RoomID.String())
		olmMachine.HandleHistoryVisibility(ctx, evt)
	})
	syncer.OnEventType(event.StateEncryption, func(ctx context.Context, evt *event.Event) {
		stateStore.SetEncryptionEvent(ctx, evt)
	})
	syncer.OnEventType(event.EventEncrypted, func(ctx context.Context, evt *event.Event) {
		decryptedEvent, err := olmMachine.DecryptMegolmEvent(ctx, evt)
		if err != nil {
			log.Error().Err(err).Str("room_id", evt.RoomID.String()).Str("sender", evt.Sender.String()).Msg("Failed to decrypt message")
		} else {
			log.Debug().Str("room_id", evt.RoomID.String()).Str("sender", evt.Sender.String()).Msg("Received encrypted event")
			if decryptedEvent.Type == event.EventMessage || decryptedEvent.Type == event.EventSticker {
				handleEvent(ctx, decryptedEvent, true)
			}
		}
	})
	// Listeners for every event run before the ones for a type, in the order they were added, so a
	// message is recorded in its timeline before anything handles it, decrypted or not
	syncer.OnEvent(func(ctx context.Context, evt *event.Event) {
		trackTimeline(evt)
	})
	syncer.OnEvent(func(ctx context.Context, evt *event.Event) {
		handleEvent(ctx, evt, false)
	})

	outboundEvents = make(chan outboundEvent, 256)
	go processOutboundEvents(ctx)
	return nil
}

// untracedKey marks a context whose requests to the homeserver aren't traced
type untracedKey struct{}

// isTraced reports whether a request to the homeserver gets a span of its own
func isTraced(r *http.Request) bool {
	return !strings.Contains(r.URL.Path, "/sync") && r.Context().Value(untracedKey{}) == nil
}

// InitialSync gets the initial sync from the server for catching up with important missed event such as invites.
//
// Returns an error rather than exiting: a process that calls os.Exit here skips the tracing flush,
// so the spans explaining the failure are discarded along with everything else still batched.
func InitialSync(ctx context.Context) (*mautrix.RespSync, error) {
	resp, err := client.SyncRequest(ctx, 0, "", "", false, "online")
	if err != nil {
		log.Error().Ctx(ctx).Err(err).Msg("Failed to perform initial sync")
		return nil, fmt.Errorf("failed to perform initial sync: %w", err)
	}
	return resp, nil
}

// Sync begins synchronizing events from the server, returning when the context ends or on a severe
// error. Taking a context is what lets a shutdown signal unwind the process in an orderly way
// instead of killing it where it stands.
func Sync(ctx context.Context) error {
	return client.SyncWithContext(ctx)
}

// SendTyping sends a typing indicator to a room.
// If typing is true, the bot will appear as typing for the specified duration.
// If typing is false, the bot will stop appearing as typing.
func SendTyping(ctx context.Context, roomID string, typing bool, timeout time.Duration) {
	_, err := client.UserTyping(ctx, id.RoomID(roomID), typing, timeout)
	if err != nil {
		log.Error().Ctx(ctx).Err(err).Str("room_id", roomID).Bool("typing", typing).Msg("Failed to send typing indicator")
	}
}

// MarkRead marks a message as read by the bot.
// This updates the read receipt for the bot in the room.
func MarkRead(ctx context.Context, roomID string, eventID string) {
	err := client.MarkRead(ctx, id.RoomID(roomID), id.EventID(eventID))
	if err != nil {
		log.Error().Ctx(ctx).Err(err).Str("room_id", roomID).Str("event_id", eventID).Msg("Failed to mark message as read")
	}
}

// GetRoomMembers returns a list of user IDs for all members in a room
func GetRoomMembers(ctx context.Context, roomID string) ([]string, error) {
	members, err := client.JoinedMembers(ctx, id.RoomID(roomID))
	if err != nil {
		return nil, err
	}

	var userIDs []string
	for userID := range members.Joined {
		userIDs = append(userIDs, string(userID))
	}
	return userIDs, nil
}
