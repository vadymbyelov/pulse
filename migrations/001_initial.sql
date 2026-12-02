-- Pulse's initial schema: accounts own monitors; monitors own checks/incidents.
-- This is explicit relational modeling, comparable to JPA entities plus schema
-- constraints, but without an ORM hiding the SQL. UUIDs are public identifiers;
-- the high-volume checks table uses a compact generated bigint primary key.
--
-- The Go migration runner executes this file transactionally and records its name.
-- After deployment, introduce a new numbered file for schema changes. Editing an
-- already-applied file does not cause the current runner to execute it again.

-- Each V1 account is one workspace/login. email is unique across workspaces.
-- Passwords are stored as derived hashes, never plaintext. status_slug is a
-- random public-page identifier; published controls whether that page is live.
CREATE TABLE accounts (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), email text NOT NULL UNIQUE,
 password_hash text NOT NULL, name text NOT NULL,
 status_slug text NOT NULL UNIQUE, published boolean NOT NULL DEFAULT false,
 created_at timestamptz NOT NULL DEFAULT now()
);
-- Browser cookies contain random bearer tokens; only their SHA-256 digests
-- live here. A row expires by time or is deleted on logout. The foreign key
-- cascade prevents orphan sessions when an account is deleted.
CREATE TABLE sessions (
 token_hash text PRIMARY KEY, account_id uuid NOT NULL REFERENCES accounts ON DELETE CASCADE,
 expires_at timestamptz NOT NULL
);
-- Cleanup removes expired sessions regularly; this index supports the cutoff.
CREATE INDEX sessions_expiry ON sessions(expires_at);
-- Configuration and last-known observation belong on the monitor row. CHECK
-- constraints defend invariants even if a writer bypasses HTTP validation.
-- interval_seconds=5 is reserved by the API for the explicitly allowed demo.
-- NULL last_* fields distinguish “never checked” from a real zero measurement.
-- next_check_at doubles as a lease deadline while a worker owns a check;
-- lease_token identifies that exact claim so stale results can be rejected.
CREATE TABLE monitors (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), account_id uuid NOT NULL REFERENCES accounts ON DELETE CASCADE,
 name text NOT NULL CHECK(length(name) BETWEEN 1 AND 80), url text NOT NULL,
 interval_seconds integer NOT NULL CHECK(interval_seconds IN (5,30,60,300)),
 timeout_seconds integer NOT NULL CHECK(timeout_seconds IN (5,10,15)),
 public boolean NOT NULL DEFAULT false, paused boolean NOT NULL DEFAULT false,
 state text NOT NULL DEFAULT 'pending' CHECK(state IN ('pending','up','down')),
 last_checked_at timestamptz, last_latency_ms double precision, last_status integer,
 last_error text NOT NULL DEFAULT '', next_check_at timestamptz NOT NULL DEFAULT now(),
 lease_token uuid, created_at timestamptz NOT NULL DEFAULT now()
);
-- A partial index excludes paused rows from the scheduler's due-work scan.
CREATE INDEX monitors_due ON monitors(next_check_at) WHERE NOT paused;
-- Owner-scoped reads use account_id, the tenant-isolation boundary.
CREATE INDEX monitors_account ON monitors(account_id);
-- Append one row per committed observation. Latency is milliseconds and status
-- is zero when no response arrived. timestamptz represents an instant, like
-- Java Instant, rather than a timezone-free LocalDateTime. ON DELETE CASCADE
-- makes monitor deletion intentionally delete its raw history as well.
CREATE TABLE checks (
 id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, monitor_id uuid NOT NULL REFERENCES monitors ON DELETE CASCADE,
 checked_at timestamptz NOT NULL, success boolean NOT NULL,
 latency_ms double precision NOT NULL, status_code integer NOT NULL, error text NOT NULL
);
-- Recent-history queries filter by monitor and walk newest observations first.
CREATE INDEX checks_monitor_time ON checks(monitor_id, checked_at DESC);
-- An incident starts on the first failed check and ends on the first recovery.
-- resolved_at IS NULL means open; later failures keep the original start/cause.
-- No manual “resolved” flag can disagree with the end timestamp.
CREATE TABLE incidents (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), monitor_id uuid NOT NULL REFERENCES monitors ON DELETE CASCADE,
 started_at timestamptz NOT NULL, resolved_at timestamptz, cause text NOT NULL
);
-- This partial UNIQUE index permits many resolved incidents but only one open
-- incident per monitor. Record's INSERT ... ON CONFLICT uses this invariant
-- to deduplicate repeated failures even under concurrent database access.
CREATE UNIQUE INDEX one_open_incident ON incidents(monitor_id) WHERE resolved_at IS NULL;
-- Supports per-monitor history ordered by the start of an outage.
CREATE INDEX incidents_history ON incidents(monitor_id, started_at DESC);
