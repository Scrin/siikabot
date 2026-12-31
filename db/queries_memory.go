package db

import (
	"context"
	"time"

	pgx "github.com/jackc/pgx/v5"
	"github.com/rs/zerolog/log"
)

// Where a memory about a person comes from
const (
	// MemoryRequested is something the person asked the bot to remember
	MemoryRequested = "requested"
	// MemoryNoticed is something the bot noticed about them on its own, in a pass over its conversations
	MemoryNoticed = "noticed"
)

// UserMemory represents a memory stored about a user
type UserMemory struct {
	ID     int64  `db:"id"`
	UserID string `db:"user_id"`
	Memory string `db:"memory"`
	// Source is MemoryRequested or MemoryNoticed
	Source string `db:"source"`
	// RoomID is the group room the memory was saved in, nil if it was saved in a DM
	RoomID    *string   `db:"room_id"`
	CreatedAt time.Time `db:"created_at"`
	// UpdatedAt is when a pass last revised a noticed memory, the same as CreatedAt if none has
	UpdatedAt time.Time `db:"updated_at"`
}

// userMemoryColumns are the columns of a UserMemory
const userMemoryColumns = "id, user_id, memory, source, room_id, created_at, updated_at"

// maxShownMemories is how many of a person's memories of each source are used, the most recent ones. The two
// are counted apart, so that what the bot noticed never pushes out what someone asked it to remember.
const maxShownMemories = 100

// MemoryView is where a user's memories are being used from. A DM sees all of them, a group room
// only the ones saved in it, so something said in private never surfaces in front of a group.
type MemoryView struct {
	RoomID string
	IsDM   bool
}

// scope is the room_id of a memory saved in the view: the room, or nil in a DM
func (v MemoryView) scope() *string {
	if v.IsDM {
		return nil
	}
	return &v.RoomID
}

// SaveMemory saves a new memory a user asked for, scoped to where it was saved: a group room keeps it to
// itself and DMs, a DM keeps it to DMs
func SaveMemory(ctx context.Context, userID, memory string, savedIn MemoryView) error {
	_, err := pool.Exec(ctx,
		"INSERT INTO user_memory (user_id, memory, source, room_id) VALUES ($1, $2, $3, $4)",
		userID, memory, MemoryRequested, savedIn.scope())
	if err != nil {
		log.Error().Ctx(ctx).Err(err).
			Str("user_id", userID).
			Str("room_id", savedIn.RoomID).
			Bool("is_dm", savedIn.IsDM).
			Msg("Failed to save user memory")
		return err
	}
	return nil
}

// GetUserMemories returns a user's memories of each source, the 100 most recent of each, wherever they were
// saved, newest first
func GetUserMemories(ctx context.Context, userID string) ([]UserMemory, error) {
	rows, err := pool.Query(ctx,
		`SELECT `+userMemoryColumns+` FROM (
			SELECT *, ROW_NUMBER() OVER (PARTITION BY source ORDER BY created_at DESC, id DESC) AS recency
			FROM user_memory WHERE user_id = $1
		) AS recent
		WHERE recency <= $2
		ORDER BY created_at DESC, id DESC`,
		userID, maxShownMemories)
	if err != nil {
		log.Error().Ctx(ctx).Err(err).Str("user_id", userID).Msg("Failed to query user memories")
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByName[UserMemory])
}

// GetMemoriesIn returns a user's memories of each source that are visible from view, the 100 most recent of
// each, oldest first, so that a new memory changes only the end of the list
func GetMemoriesIn(ctx context.Context, userID string, view MemoryView) ([]UserMemory, error) {
	rows, err := pool.Query(ctx,
		`SELECT `+userMemoryColumns+` FROM (
			SELECT *, ROW_NUMBER() OVER (PARTITION BY source ORDER BY created_at DESC, id DESC) AS recency
			FROM user_memory WHERE user_id = $1 AND ($2 OR room_id = $3)
		) AS recent
		WHERE recency <= $4
		ORDER BY created_at, id`,
		userID, view.IsDM, view.RoomID, maxShownMemories)
	if err != nil {
		log.Error().Ctx(ctx).Err(err).
			Str("user_id", userID).
			Str("room_id", view.RoomID).
			Bool("is_dm", view.IsDM).
			Msg("Failed to query user memories")
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByName[UserMemory])
}

// GetRoomMembersMemories returns the memories of the given users that were saved in a group room, the 100
// most recent of each source for each person, by user ID and then oldest first. The order is the same every
// time, since the memories go into a prompt prefix that has to stay byte-identical between turns to be
// served from the cache, and a new memory changes only the end of its person's list.
func GetRoomMembersMemories(ctx context.Context, roomID string, userIDs []string) ([]UserMemory, error) {
	if len(userIDs) == 0 {
		return nil, nil
	}
	rows, err := pool.Query(ctx,
		`SELECT `+userMemoryColumns+` FROM (
			SELECT *, ROW_NUMBER() OVER (PARTITION BY user_id, source ORDER BY created_at DESC, id DESC) AS recency
			FROM user_memory WHERE room_id = $1 AND user_id = ANY($2)
		) AS recent
		WHERE recency <= $3
		ORDER BY user_id, created_at, id`,
		roomID, userIDs, maxShownMemories)
	if err != nil {
		log.Error().Ctx(ctx).Err(err).
			Str("room_id", roomID).
			Int("user_count", len(userIDs)).
			Msg("Failed to query the memories of a room's members")
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByName[UserMemory])
}

// CountUserMemories returns how many memories of each source the bot keeps about all people together
func CountUserMemories(ctx context.Context) (map[string]int, error) {
	counts := map[string]int{MemoryRequested: 0, MemoryNoticed: 0}
	rows, err := pool.Query(ctx, "SELECT source, COUNT(*) FROM user_memory GROUP BY source")
	if err != nil {
		log.Error().Ctx(ctx).Err(err).Msg("Failed to count user memories")
		return nil, err
	}
	var source string
	var count int
	if _, err := pgx.ForEachRow(rows, []any{&source, &count}, func() error {
		counts[source] = count
		return nil
	}); err != nil {
		log.Error().Ctx(ctx).Err(err).Msg("Failed to read the counts of user memories")
		return nil, err
	}
	return counts, nil
}

// DeleteMemory deletes a specific memory for a user
func DeleteMemory(ctx context.Context, userID string, memoryID int64) error {
	result, err := pool.Exec(ctx,
		"DELETE FROM user_memory WHERE id = $1 AND user_id = $2",
		memoryID, userID)
	if err != nil {
		log.Error().Ctx(ctx).Err(err).
			Str("user_id", userID).
			Int64("memory_id", memoryID).
			Msg("Failed to delete user memory")
		return err
	}
	if result.RowsAffected() == 0 {
		log.Warn().Ctx(ctx).
			Str("user_id", userID).
			Int64("memory_id", memoryID).
			Msg("No memory found to delete")
	}
	return nil
}

// DeleteMemoryIn deletes a specific memory for a user if it is visible from view, reporting
// whether there was one to delete
func DeleteMemoryIn(ctx context.Context, userID string, memoryID int64, view MemoryView) (bool, error) {
	result, err := pool.Exec(ctx,
		"DELETE FROM user_memory WHERE id = $1 AND user_id = $2 AND ($3 OR room_id = $4)",
		memoryID, userID, view.IsDM, view.RoomID)
	if err != nil {
		log.Error().Ctx(ctx).Err(err).
			Str("user_id", userID).
			Int64("memory_id", memoryID).
			Str("room_id", view.RoomID).
			Bool("is_dm", view.IsDM).
			Msg("Failed to delete user memory")
		return false, err
	}
	return result.RowsAffected() > 0, nil
}

// DeleteAllMemories deletes all memories for a user
func DeleteAllMemories(ctx context.Context, userID string) (int64, error) {
	result, err := pool.Exec(ctx,
		"DELETE FROM user_memory WHERE user_id = $1",
		userID)
	if err != nil {
		log.Error().Ctx(ctx).Err(err).
			Str("user_id", userID).
			Msg("Failed to delete all user memories")
		return 0, err
	}
	return result.RowsAffected(), nil
}

// DeleteAllMemoriesIn deletes all of a user's memories that are visible from view
func DeleteAllMemoriesIn(ctx context.Context, userID string, view MemoryView) (int64, error) {
	result, err := pool.Exec(ctx,
		"DELETE FROM user_memory WHERE user_id = $1 AND ($2 OR room_id = $3)",
		userID, view.IsDM, view.RoomID)
	if err != nil {
		log.Error().Ctx(ctx).Err(err).
			Str("user_id", userID).
			Str("room_id", view.RoomID).
			Bool("is_dm", view.IsDM).
			Msg("Failed to delete user memories")
		return 0, err
	}
	return result.RowsAffected(), nil
}
