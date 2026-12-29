BEGIN;

-- web_search searches with SearXNG instead of Google, and lays its results out differently. Stored turns hold
-- results in the old form, so every room starts over, exactly as if !chat reset had been run everywhere. The
-- tables that hang off chat_history go with it, since PostgreSQL won't truncate a table others reference on its
-- own. Reminders, memories, the bot's memories of rooms, room_memory_progress and chat_usage are kept.
TRUNCATE chat_history, chat_references, chat_images, chat_context_anchors;

COMMIT;
