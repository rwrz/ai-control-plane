-- The operator console reads across every tenant by time alone: the live feed
-- of latest calls, the pace of today, and any page with no tenant filter. The
-- (tenant, occurred_at) indexes cannot serve a query that names no tenant, and
-- the console repeats these every few seconds while it refreshes itself.
CREATE INDEX IF NOT EXISTS idx_usage_events_occurred_at ON usage_events (occurred_at DESC);
