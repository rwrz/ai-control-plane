-- Caller-defined attribution beyond the fixed columns: a flat object of
-- id-like strings ({"location": "…", "plan": "…"}), validated by the relay
-- (see relay.CleanAttrs). Grouped in SQL as attrs->>'location'.
ALTER TABLE usage_events ADD COLUMN IF NOT EXISTS attrs JSONB NULL;
