-- The part of cache_write_input_tokens kept for an hour, billed at 2x input
-- rather than 1.25x. Stored rather than only priced at the relay because a
-- sidecar forwards quantities and the centre re-prices them: without the split
-- the centre could only guess. Separate from 015 because CockroachDB runs each
-- schema change as its own job.
ALTER TABLE usage_events ADD COLUMN IF NOT EXISTS cache_write_1h_input_tokens BIGINT NOT NULL DEFAULT 0;
