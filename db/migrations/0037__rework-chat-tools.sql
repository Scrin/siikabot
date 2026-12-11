BEGIN;

-- The chat's tools changed what they return and what they take:
-- - get_electricity_prices gives a Finnish day's prices per 15 minutes, with and without VAT, and takes no
--   date for today
-- - get_time writes offsets with their minutes, and explains an unknown time zone instead of failing
-- - get_github_issue is gone: the github tool reads issues and pull requests, with every comment, and much more
-- - github_status is gone: service_status reads GitHub's and Cloudflare's status pages
-- - dns_lookup asks a public resolver, and shows TTLs, response codes, DNSSEC validation, more record types and
--   reverse lookups
-- - whois_lookup reads the registries' RDAP records, with routing for addresses and AS numbers, and WHOIS only
--   where a registry has no RDAP
-- - get_fingrid_power_stats takes a moment or a range, and shows battery discharging, CO2 and forecasts
-- - get_news_headlines reads one of three feeds, with each story's lead
-- - get_exchange_rates converts between any two currencies, and gives a day's rates in the last 90 days
-- - wikipedia_summary offers the closest articles when a title finds none, or has several meanings
-- Stored turns hold calls and results in the old forms, so every room starts over, exactly as if !chat reset
-- had been run everywhere. The tables that hang off chat_history go with it, since PostgreSQL won't truncate a
-- table others reference on its own. Reminders, memories, the bot's memories of rooms, room_memory_progress
-- and chat_usage are kept.
TRUNCATE chat_history, chat_references, chat_images, chat_context_anchors;

COMMIT;
