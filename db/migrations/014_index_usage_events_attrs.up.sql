-- Serves containment filters (attrs @> '{"location":"…"}'), the shape a
-- dashboard variable or a per-unit query takes. Separate from 013 because
-- CockroachDB runs each schema change as its own job.
CREATE INDEX IF NOT EXISTS idx_usage_events_attrs ON usage_events USING GIN (attrs);
