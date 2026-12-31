BEGIN;

-- What the bot notices about people on its own, in the passes that think back over its conversations, kept
-- with what they asked it to remember. source tells the two apart: every existing memory was requested.
-- Both are scoped by room_id, and only their person can have them deleted, but a pass revises and deletes
-- only the noticed ones.
--
-- updated_at is when a pass last revised a noticed memory, and the traces are of the pass that formed it and
-- of the one that last revised it, as in room_memory. A requested memory is never revised, and has no traces.
ALTER TABLE user_memory
    ADD COLUMN source TEXT NOT NULL DEFAULT 'requested' CHECK (source IN ('requested', 'noticed')),
    ADD COLUMN updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    ADD COLUMN created_trace_id TEXT,
    ADD COLUMN updated_trace_id TEXT,
    ADD CONSTRAINT user_memory_noticed_length CHECK (source = 'requested' OR char_length(memory) BETWEEN 1 AND 200);
ALTER TABLE user_memory ALTER COLUMN source DROP DEFAULT;
UPDATE user_memory SET updated_at = created_at;

-- Direct chats get passes too now, so no pass is skipped for being over one any more
UPDATE room_memory_progress SET last_outcome = NULL WHERE last_outcome = 'direct_chat';

COMMIT;
