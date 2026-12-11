BEGIN;

-- Each question is stored with the turn context it was shown with: the time it was answered, notes
-- about it, and in a large room the members relevant to it. The history replays it right before the
-- question, as it was shown, so each request of a conversation begins with the previous one and the
-- provider's cache can serve all of it. The questions stored so far have none, so the history starts
-- over, as if !chat reset had been run everywhere.
TRUNCATE chat_history, chat_references, chat_images, chat_context_anchors;

-- NOT NULL on user rows without a default only works because the table is now empty
ALTER TABLE chat_history
    ADD COLUMN turn_context TEXT,
    DROP CONSTRAINT chat_history_user_row_complete,
    ADD CONSTRAINT chat_history_user_row_complete CHECK (role <> 'user' OR (
        sender_name IS NOT NULL AND sent_at IS NOT NULL AND
        mentions IS NOT NULL AND unseen_before IS NOT NULL AND has_image IS NOT NULL AND
        turn_context IS NOT NULL)),
    ADD CONSTRAINT chat_history_turn_context_on_user_rows CHECK (role = 'user' OR turn_context IS NULL);

COMMIT;
