BEGIN;

-- What each person sent in a room, day by day, where message_stats only has their totals since counting began.
-- Counts only: never what someone wrote, what they reacted with, where a link led, or whom they answered.
CREATE TABLE person_daily_stats (
    room_id TEXT NOT NULL,
    user_id TEXT NOT NULL,
    stat_date DATE NOT NULL,
    -- Text messages, counted as in message_stats and room_daily_stats
    message_count INTEGER NOT NULL DEFAULT 0,
    word_count INTEGER NOT NULL DEFAULT 0,
    character_count INTEGER NOT NULL DEFAULT 0,
    -- How many characters the day's longest text message had
    longest_message INTEGER NOT NULL DEFAULT 0,
    -- Messages of any kind that they sent once the room had been quiet for hours
    conversation_start_count INTEGER NOT NULL DEFAULT 0,
    -- Messages of any kind that reply to another, that are in a thread, and that others sent in reply to
    -- theirs, on the day of the reply
    reply_count INTEGER NOT NULL DEFAULT 0,
    reply_received_count INTEGER NOT NULL DEFAULT 0,
    thread_count INTEGER NOT NULL DEFAULT 0,
    -- Text messages with a link in them, and with a question
    link_count INTEGER NOT NULL DEFAULT 0,
    question_count INTEGER NOT NULL DEFAULT 0,
    -- How many emoji their text messages had, never which
    emoji_count INTEGER NOT NULL DEFAULT 0,
    -- Messages sent with /me, which aren't among the text messages
    emote_count INTEGER NOT NULL DEFAULT 0,
    image_count INTEGER NOT NULL DEFAULT 0,
    video_count INTEGER NOT NULL DEFAULT 0,
    audio_count INTEGER NOT NULL DEFAULT 0,
    file_count INTEGER NOT NULL DEFAULT 0,
    sticker_count INTEGER NOT NULL DEFAULT 0,
    -- Reactions they gave, and reactions others gave to their messages, on the day of the reaction
    reaction_count INTEGER NOT NULL DEFAULT 0,
    reaction_received_count INTEGER NOT NULL DEFAULT 0,
    edit_count INTEGER NOT NULL DEFAULT 0,
    -- Messages the bot's chat took as addressed to it, which are counted by their kind too
    bot_message_count INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (room_id, stat_date, user_id)
);

-- When a room talks: its text messages by the hour. Kept for the room as a whole, never by person.
CREATE TABLE room_hourly_stats (
    room_id TEXT NOT NULL,
    stat_date DATE NOT NULL,
    hour SMALLINT NOT NULL CHECK (hour BETWEEN 0 AND 23),
    message_count INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (room_id, stat_date, hour)
);

-- Reactions to the bot's own messages, kept for the room as a whole, so that nothing says who gave them
ALTER TABLE room_daily_stats ADD COLUMN bot_reaction_count INTEGER NOT NULL DEFAULT 0;

-- get_message_stats takes a period for people too, and answers with more. Stored turns hold calls to it and
-- results in the old form, so every room starts over, exactly as if !chat reset had been run everywhere. The
-- tables that hang off chat_history go with it, since PostgreSQL won't truncate a table others reference on its
-- own. Reminders, memories, the bot's memories of rooms, room_memory_progress, chat_usage and every statistic
-- are kept.
TRUNCATE chat_history, chat_references, chat_images, chat_context_anchors;

COMMIT;
