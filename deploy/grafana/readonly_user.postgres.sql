-- Read-only PostgreSQL role for Grafana. The CockroachDB version is
-- readonly_user.sql; this one differs because Postgres has no
-- CREATE USER IF NOT EXISTS and no follower reads.
--
-- Same rule as there: the dashboard can read usage_events and nothing else, and
-- can write nothing. Idempotent, so a deploy can run it on every release; a
-- re-run also resets the password.
--
-- Run as the database owner or a superuser, connected to the ledger database:
--
--   psql "$ADMIN_URL" -v ON_ERROR_STOP=1 \
--        -v db=aicp -v role=grafana_ro -v password="$GRAFANA_DB_PASSWORD" \
--        -f deploy/grafana/readonly_user.postgres.sql

SELECT format('CREATE ROLE %I LOGIN', :'role')
WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = :'role') \gexec

ALTER ROLE :"role" WITH LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT
    CONNECTION LIMIT 3 PASSWORD :'password';

-- Enforced by the server, not by the data source setting: a panel query that
-- tries to write fails, and a runaway scan is cut before it holds the
-- instance the relay is writing to.
ALTER ROLE :"role" SET default_transaction_read_only = on;
ALTER ROLE :"role" SET statement_timeout = '15s';

-- Only the relay and this role connect. PUBLIC has CONNECT by default.
--
-- That default applies to EVERY database on the instance: this role can still
-- connect to the others (it reads nothing there without a grant, but it can
-- list their tables). To keep it out, revoke CONNECT FROM PUBLIC on those too,
-- or restrict it in pg_hba.conf. This script only touches the ledger database.
REVOKE CONNECT ON DATABASE :"db" FROM PUBLIC;
GRANT CONNECT ON DATABASE :"db" TO :"role";
GRANT USAGE ON SCHEMA public TO :"role";
GRANT SELECT ON TABLE usage_events TO :"role";

-- Explicitly NOT granted: schema_migrations, and DEFAULT PRIVILEGES. A table a
-- later migration adds (virtual keys, say) must be granted on purpose, so it
-- cannot widen the dashboard's reach by being created.
