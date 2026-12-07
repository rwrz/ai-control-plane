-- The part of input_tokens written to a prompt cache. Anthropic bills it above
-- the input rate (1.25x for five minutes, 2x for an hour), so a row that only
-- said "input" could not be reconciled against its invoice. Like
-- cached_input_tokens, it is a subset of input_tokens, never an addend.
-- Every earlier row predates any provider that reports writes, so 0 is exact.
ALTER TABLE usage_events ADD COLUMN IF NOT EXISTS cache_write_input_tokens BIGINT NOT NULL DEFAULT 0;
