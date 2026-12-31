BEGIN;

-- What each use of the chat model cost and did, besides its tokens. In the rows from before these were
-- recorded all of them are NULL, which is unknown rather than none.
ALTER TABLE chat_usage
    -- Calls to the model, and those among them that failed for good, whose cost is never known
    ADD COLUMN model_call_count INTEGER,
    ADD COLUMN failed_model_call_count INTEGER,
    -- What the calls that reported their cost add up to. NULL when none did, or when they were in more
    -- than one currency.
    ADD COLUMN cost DOUBLE PRECISION,
    ADD COLUMN cost_currency TEXT,
    -- Calls that answered without a cost that's in the sum, so the sum is short of theirs
    ADD COLUMN unpriced_call_count INTEGER,
    ADD COLUMN cache_write_tokens INTEGER,
    -- Among the completion tokens
    ADD COLUMN reasoning_tokens INTEGER,
    ADD COLUMN model_duration_ms INTEGER,
    ADD COLUMN tool_duration_ms INTEGER,
    -- Images the message and the ones it refers to showed the model
    ADD COLUMN image_count INTEGER,
    -- How long the answer was, never what it said
    ADD COLUMN answer_character_count INTEGER,
    -- The tool of each call, and of each call that failed. A tool that doesn't exist is 'unknown', as the
    -- model may call it anything.
    ADD COLUMN tools_called TEXT[],
    ADD COLUMN tools_failed TEXT[],
    ADD CHECK ((cost IS NULL) = (cost_currency IS NULL));

-- The totals of chat_usage by day, in the bot's time zone, kept for good where chat_usage itself is pruned:
-- its rows have the exact times. They are worked out from it while it still has the whole day (see
-- UpdateDailyChatUsage). Sums of what wasn't recorded yet that day are NULL.
CREATE TABLE chat_daily_usage (
    stat_date DATE NOT NULL,
    room_id TEXT NOT NULL,
    -- Whose message it was, or the bot itself for its passes over a room
    user_id TEXT NOT NULL,
    kind TEXT NOT NULL,
    model TEXT NOT NULL,
    outcome TEXT NOT NULL,
    -- Of the cost, empty when it's unknown
    cost_currency TEXT NOT NULL,
    -- Turns, or passes
    turn_count INTEGER NOT NULL,
    -- Those whose cost is unknown, or known only in part
    unknown_cost_count INTEGER NOT NULL,
    cost DOUBLE PRECISION,
    prompt_tokens BIGINT NOT NULL,
    cached_prompt_tokens BIGINT NOT NULL,
    cache_write_tokens BIGINT,
    completion_tokens BIGINT NOT NULL,
    reasoning_tokens BIGINT,
    model_call_count BIGINT,
    failed_model_call_count BIGINT,
    tool_iterations BIGINT NOT NULL,
    tool_call_count BIGINT,
    failed_tool_call_count BIGINT,
    image_count BIGINT,
    answer_character_count BIGINT,
    duration_ms BIGINT NOT NULL,
    model_duration_ms BIGINT,
    tool_duration_ms BIGINT,
    PRIMARY KEY (stat_date, room_id, user_id, kind, model, outcome, cost_currency)
);

-- How many times each tool was called in a day, by anyone in any room: who called it would tell what
-- they ask about
CREATE TABLE chat_daily_tool_usage (
    stat_date DATE NOT NULL,
    tool TEXT NOT NULL,
    call_count INTEGER NOT NULL,
    failed_call_count INTEGER NOT NULL,
    PRIMARY KEY (stat_date, tool)
);

-- The commands they gave the bot, such as !remind, which are among their text messages too
ALTER TABLE person_daily_stats ADD COLUMN command_count INTEGER NOT NULL DEFAULT 0;

COMMIT;
