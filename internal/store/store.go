// Package store owns PostgreSQL access, migrations, and transactional state changes.
// For a Java reader, this is the DAO/repository layer, using pgx rather than JDBC
// or an ORM. SQL is explicit so locking, ownership checks, and incident transitions
// remain visible to the reader.
//
// Every request-scoped query accepts context.Context, which carries cancellation
// and deadlines, not a database connection. The pgx pool borrows connections as
// needed. SQL arguments use $1, $2, and so on, like PreparedStatement parameters;
// user values are not concatenated into query strings.
//
// Go structs below act as DTOs. Backtick annotations are struct tags interpreted
// by encoding/json, not decorators or code generation. Pointer fields represent
// nullable values: nil means “not observed yet,” whereas zero is a real result.
package store

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"pulse/internal/auth"
	"pulse/internal/checker"
	"pulse/migrations"
)

// Store owns a pgx connection pool, similar to a Java DataSource. Its methods
// borrow connections; callers share the Store rather than making one per request.
type Store struct{ Pool *pgxpool.Pool }

// Account is the workspace owner/login DTO. PasswordHash must remain excluded
// from JSON; public handlers additionally clear Email and ID before responding.
type Account struct {
	ID           string `json:"id"`
	Email        string `json:"email,omitempty"`
	Name         string `json:"name"`
	Slug         string `json:"slug"`
	Published    bool   `json:"published"`
	PasswordHash string `json:"-"`
}

// Monitor combines saved configuration, last-known state, and optional aggregate
// statistics. State is the last recorded up/down/pending value; the browser derives
// paused/stale presentation states without rewriting database history.
type Monitor struct {
	ID             string     `json:"id"`
	AccountID      string     `json:"-"`
	Name           string     `json:"name"`
	URL            string     `json:"url,omitempty"`
	Interval       int        `json:"interval"`
	Timeout        int        `json:"timeout,omitempty"`
	Public         bool       `json:"public"`
	Paused         bool       `json:"paused"`
	State          string     `json:"state"`
	LastChecked    *time.Time `json:"last_checked"`
	Latency        *float64   `json:"latency"`
	Status         *int       `json:"status,omitempty"`
	Error          string     `json:"error,omitempty"`
	Uptime         *float64   `json:"uptime"`
	AverageLatency *float64   `json:"average_latency"`
	CheckCount     int        `json:"check_count"`
	Lease          string     `json:"-"`
}

// Incident is an outage interval. Resolved=nil means it is still open; a concrete
// time ends the interval. Cause contains private diagnostic text unless redacted.
type Incident struct {
	ID        string     `json:"id"`
	MonitorID string     `json:"monitor_id"`
	Name      string     `json:"name"`
	Started   time.Time  `json:"started"`
	Resolved  *time.Time `json:"resolved"`
	Cause     string     `json:"cause,omitempty"`
}

// Point represents one five-minute chart bucket, not an individual check.
// Uptime is a percentage, Latency is mean successful latency in milliseconds,
// and Count is the number of recorded samples contributing to the bucket.
type Point struct {
	At      time.Time `json:"at"`
	Latency float64   `json:"latency"`
	Uptime  float64   `json:"uptime"`
	Count   int       `json:"count"`
}

// Check is one persisted raw result as returned to the owner’s detail screen.
// Status=0 means no HTTP response code was obtained; it is not an HTTP status.
type Check struct {
	At      time.Time `json:"at"`
	Success bool      `json:"success"`
	Latency float64   `json:"latency"`
	Status  int       `json:"status"`
	Error   string    `json:"error"`
}

// ErrLimit is a sentinel error. Callers use errors.Is(err, ErrLimit) to
// distinguish an expected quota rejection from an infrastructure failure.
var ErrLimit = errors.New("monitor limit reached (100)")

// Open configures a bounded PostgreSQL pool and checks the connection.
//
// Parameters:
//   - ctx: cancellation/deadline for every database operation in this call.
//   - dsn: PostgreSQL URL or connection string; it can contain credentials.
//
// Returns: the ready Store and nil, or a nil Store and a configuration/connection error.
//
// Pool creation is lazy, so Ping is necessary to verify access now. The caller
// owns the returned pool and must close it during shutdown. Eight connections
// leave room for other applications sharing the local PostgreSQL instance.
func Open(ctx context.Context, dsn string) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, errors.New("invalid database configuration")
	}
	cfg.MaxConns = 8
	cfg.ConnConfig.ConnectTimeout = 5 * time.Second
	cfg.ConnConfig.RuntimeParams["timezone"] = "UTC"
	cfg.ConnConfig.RuntimeParams["application_name"] = "pulse"
	p, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err = p.Ping(ctx); err != nil {
		p.Close()
		return nil, err
	}
	return &Store{p}, nil
}

// Migrate applies previously unseen embedded SQL files in filename order.
//
// Parameters:
//   - ctx: cancellation/deadline for every database operation in this call.
//
// Returns: nil after commit, or an error that leaves this transaction uncommitted.
//
// A transaction-scoped advisory lock serializes migration runners. Each file
// and its schema_migrations record commit together, similar to a transactional
// Flyway/Liquibase change. Applied files are identified by name, not checksum.
func (s *Store) Migrate(ctx context.Context) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	// Register rollback immediately, like a finally block around a JDBC transaction.
	// After a successful Commit the deferred rollback is harmless; on earlier
	// returns it protects against accidentally leaving a transaction open.
	defer tx.Rollback(ctx)
	// The advisory lock is scoped to this database transaction. Competing Pulse
	// startups wait here before checking and applying migration filenames.
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(78143291); CREATE TABLE IF NOT EXISTS schema_migrations(name text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return err
	}
	files, err := migrations.Files.ReadDir(".")
	if err != nil {
		return err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Name() < files[j].Name() })
	for _, f := range files {
		var exists bool
		if err = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE name=$1)", f.Name()).Scan(&exists); err != nil {
			return err
		}
		if exists {
			continue
		}
		b, e := migrations.Files.ReadFile(f.Name())
		if e != nil {
			return e
		}
		if _, err = tx.Exec(ctx, string(b)); err != nil {
			// %w wraps the original error rather than flattening it into text. A caller
			// can still inspect its cause with errors.Is or errors.As.
			return fmt.Errorf("migration %s: %w", f.Name(), err)
		}
		if _, err = tx.Exec(ctx, "INSERT INTO schema_migrations(name) VALUES($1)", f.Name()); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// Keep this projection and scanAccount’s destinations aligned. ::text converts
// PostgreSQL UUIDs into the string representation used by these DTOs.
const accountColumns = `id::text,email,name,status_slug,published,password_hash`

// scanAccount converts one pgx row into an Account DTO.
//
// Parameters:
//   - row: a query result whose columns match accountColumns exactly.
//
// Returns: the populated account plus the scan error, including pgx.ErrNoRows when absent.
//
// The named results a and err are local variables created by the signature.
// The bare return returns those variables. &a.ID passes the field’s address
// so Scan can fill it, instead of returning each column separately.
func scanAccount(row pgx.Row) (a Account, err error) {
	err = row.Scan(&a.ID, &a.Email, &a.Name, &a.Slug, &a.Published, &a.PasswordHash)
	return
}

// Register inserts a new account and assigns a random public-page slug.
//
// Parameters:
//   - ctx: cancellation/deadline for every database operation in this call.
//   - email: normalized email; uniqueness is enforced by PostgreSQL.
//   - name: validated workspace display name.
//   - password: the already-derived password hash, despite this short parameter name.
//
// Returns: the persisted account, or an insert/scan error such as an email conflict.
//
// This layer does not accept responsibility for hashing plaintext. The server
// calls auth.Password first. RETURNING retrieves defaults such as the UUID in
// the same round trip, similar to JDBC generated-key retrieval.
func (s *Store) Register(ctx context.Context, email, name, password string) (Account, error) {
	return scanAccount(s.Pool.QueryRow(ctx, `INSERT INTO accounts(email,name,password_hash,status_slug) VALUES($1,$2,$3,$4) RETURNING `+accountColumns, email, name, password, auth.Token()[:20]))
}

// ByEmail loads login data for one normalized email address.
//
// Parameters:
//   - ctx: cancellation/deadline for every database operation in this call.
//   - email: normalized email used during registration.
//
// Returns: the account including its private hash, or pgx.ErrNoRows if unknown.
//
// The JSON tag on PasswordHash prevents that field from being serialized.
// It remains available in Go memory for auth.Verify.
func (s *Store) ByEmail(ctx context.Context, email string) (Account, error) {
	return scanAccount(s.Pool.QueryRow(ctx, `SELECT `+accountColumns+` FROM accounts WHERE email=$1`, email))
}

// BySession resolves a raw browser token to its nonexpired account.
//
// Parameters:
//   - ctx: cancellation/deadline for every database operation in this call.
//   - token: raw session cookie value, never a stored hash.
//
// Returns: the account, or pgx.ErrNoRows when the token is missing, revoked, or expired.
//
// Only auth.Digest(token) is sent to the query. PostgreSQL checks expiry using
// its own clock, so the cookie’s presence alone never proves authentication.
func (s *Store) BySession(ctx context.Context, token string) (Account, error) {
	return scanAccount(s.Pool.QueryRow(ctx, `SELECT `+accountColumns+` FROM accounts WHERE id=(SELECT account_id FROM sessions WHERE token_hash=$1 AND expires_at>now())`, auth.Digest(token)))
}

// PublicAccount resolves a published status-page slug.
//
// Parameters:
//   - ctx: cancellation/deadline for every database operation in this call.
//   - slug: random public identifier from /status/{slug}.
//
// Returns: the owning account, or pgx.ErrNoRows when unpublished or unknown.
//
// This returns the internal Account DTO, including private fields. The server
// must clear its email/ID before public serialization; finding a public account
// does not grant a caller access to that account’s private monitors.
func (s *Store) PublicAccount(ctx context.Context, slug string) (Account, error) {
	return scanAccount(s.Pool.QueryRow(ctx, `SELECT `+accountColumns+` FROM accounts WHERE status_slug=$1 AND published`, slug))
}

// Session persists the digest of a newly issued seven-day login token.
//
// Parameters:
//   - ctx: cancellation/deadline for every database operation in this call.
//   - id: account UUID that owns the session.
//   - token: new random raw token, generated by auth.Token.
//
// Returns: nil after insertion, otherwise the PostgreSQL error.
//
// The raw bearer token goes only to the cookie. A database row stores its
// digest and expiry, allowing explicit logout and server-side expiration.
func (s *Store) Session(ctx context.Context, id, token string) error {
	_, err := s.Pool.Exec(ctx, `INSERT INTO sessions(token_hash,account_id,expires_at) VALUES($1,$2,now()+interval '7 days')`, auth.Digest(token), id)
	return err
}

// Logout invalidates the database session matching one cookie token.
//
// Parameters:
//   - ctx: cancellation/deadline for every database operation in this call.
//   - token: raw token being revoked.
//
// Returns: nil when the delete succeeds, including when no row remains.
//
// Deleting an already-missing session is harmless. Cookie removal happens
// separately in the HTTP layer; this function changes server-side state.
func (s *Store) Logout(ctx context.Context, token string) error {
	_, err := s.Pool.Exec(ctx, `DELETE FROM sessions WHERE token_hash=$1`, auth.Digest(token))
	return err
}

// Publish changes whether a workspace’s status page is publicly reachable.
//
// Parameters:
//   - ctx: cancellation/deadline for every database operation in this call.
//   - id: authenticated account UUID.
//   - published: true to expose the public page, false to hide it.
//
// Returns: the update error, or nil; a nonexistent account currently also returns nil.
//
// Per-monitor visibility remains independent. A monitor appears publicly
// only when both its own flag and the account’s publication flag allow it.
func (s *Store) Publish(ctx context.Context, id string, published bool) error {
	_, err := s.Pool.Exec(ctx, `UPDATE accounts SET published=$2 WHERE id=$1`, id, published)
	return err
}

// The m alias is shared by queries and INSERT ... AS m ... RETURNING.
// Column order is a contract with scanMonitor and the extended list scanners.
const monitorColumns = `m.id::text,m.account_id::text,m.name,m.url,m.interval_seconds,m.timeout_seconds,m.public,m.paused,m.state,m.last_checked_at,m.last_latency_ms,m.last_status,m.last_error`

// scanMonitor fills the base Monitor fields from one ordered SQL row.
//
// Parameters:
//   - row: query result matching monitorColumns.
//
// Returns: a monitor plus the scan error; aggregate statistics are not filled here.
//
// The shared column list and Scan destinations must stay in the same order.
// Nullable SQL columns scan into pointer fields, preserving unknown versus zero.
func scanMonitor(row pgx.Row) (m Monitor, err error) {
	err = row.Scan(&m.ID, &m.AccountID, &m.Name, &m.URL, &m.Interval, &m.Timeout, &m.Public, &m.Paused, &m.State, &m.LastChecked, &m.Latency, &m.Status, &m.Error)
	return
}

// Monitors lists one account’s services with recent uptime and latency.
//
// Parameters:
//   - ctx: cancellation/deadline for every database operation in this call.
//   - account: authenticated owner ID; never take this value from a client-supplied monitor object.
//   - public: true to return only public services and strip private diagnostics.
//
// Returns: a non-nil slice, possibly empty, and any query/scan/iteration error.
//
// LEFT JOIN LATERAL computes a separate 24-hour aggregate for each monitor.
// Uptime is successful samples divided by all samples, not elapsed-time SLA.
// Latency averages successful checks only. Initializing []Monitor{} makes
// an empty JSON response [] instead of null, which simplifies browser code.
func (s *Store) Monitors(ctx context.Context, account string, public bool) ([]Monitor, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+monitorColumns+`,c.uptime,c.latency,COALESCE(c.total,0) FROM monitors m LEFT JOIN LATERAL (SELECT 100.0*avg(success::int) uptime,avg(latency_ms) FILTER(WHERE success) latency,count(*) total FROM checks WHERE monitor_id=m.id AND checked_at>now()-interval '24 hours') c ON true WHERE m.account_id=$1 AND (NOT $2 OR m.public) ORDER BY m.created_at,m.id`, account, public)
	if err != nil {
		return nil, err
	}
	// rows is like a JDBC ResultSet and holds database resources until closed.
	// Always arrange Close before iterating so scan failures release it too.
	defer rows.Close()
	out := []Monitor{}
	for rows.Next() {
		var m Monitor
		err = rows.Scan(&m.ID, &m.AccountID, &m.Name, &m.URL, &m.Interval, &m.Timeout, &m.Public, &m.Paused, &m.State, &m.LastChecked, &m.Latency, &m.Status, &m.Error, &m.Uptime, &m.AverageLatency, &m.CheckCount)
		if err != nil {
			return nil, err
		}
		if public {
			m.URL = ""
			m.Error = ""
			m.Status = nil
			m.Timeout = 0
		}
		out = append(out, m)
	}
	// An iteration can fail after Query succeeded; check rows.Err after Next ends.
	// Otherwise a partial result could be mistaken for a complete history.
	return out, rows.Err()
}

// Monitor fetches one service while enforcing account ownership.
//
// Parameters:
//   - ctx: cancellation/deadline for every database operation in this call.
//   - id: the monitor UUID supplied by the route or a trusted worker.
//   - account: authenticated owner ID; never take this value from a client-supplied monitor object.
//
// Returns: the matching monitor or pgx.ErrNoRows for either missing or foreign IDs.
//
// Combining id and account in the WHERE clause avoids revealing whether an
// ID exists in another workspace. Handler code must not omit the owner filter.
func (s *Store) Monitor(ctx context.Context, id, account string) (Monitor, error) {
	return scanMonitor(s.Pool.QueryRow(ctx, `SELECT `+monitorColumns+` FROM monitors m WHERE m.id=$1 AND m.account_id=$2`, id, account))
}

// CreateMonitor inserts a service while enforcing the per-account quota.
//
// Parameters:
//   - ctx: cancellation/deadline for every database operation in this call.
//   - account: authenticated owner ID; never take this value from a client-supplied monitor object.
//   - m: validated monitor settings; the supplied ID/lease/state fields are ignored.
//
// Returns: the created monitor and nil, ErrLimit at 100 services, or a database error.
//
// The account row is locked before counting. Without this serialization, two
// concurrent requests could both observe room and exceed the quota. Always
// check the returned error even if the returned monitor appears populated: a
// failed commit means that object must not be reported as persisted.
func (s *Store) CreateMonitor(ctx context.Context, account string, m Monitor) (Monitor, error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return Monitor{}, err
	}
	// Register rollback immediately, like a finally block around a JDBC transaction.
	// After a successful Commit the deferred rollback is harmless; on earlier
	// returns it protects against accidentally leaving a transaction open.
	defer tx.Rollback(ctx)
	// Serialize quota checks per account, including concurrent requests.
	if _, err = tx.Exec(ctx, `SELECT id FROM accounts WHERE id=$1 FOR UPDATE`, account); err != nil {
		return Monitor{}, err
	}
	var n int
	if err = tx.QueryRow(ctx, `SELECT count(*) FROM monitors WHERE account_id=$1`, account).Scan(&n); err != nil {
		return Monitor{}, err
	}
	if n >= 100 {
		return Monitor{}, ErrLimit
	}
	result, err := scanMonitor(tx.QueryRow(ctx, `INSERT INTO monitors AS m(account_id,name,url,interval_seconds,timeout_seconds,public) VALUES($1,$2,$3,$4,$5,$6) RETURNING `+monitorColumns, account, m.Name, m.URL, m.Interval, m.Timeout, m.Public))
	if err != nil {
		return result, err
	}
	return result, tx.Commit(ctx)
}

// ChangeMonitor updates pause and public visibility flags for an owner.
//
// Parameters:
//   - ctx: cancellation/deadline for every database operation in this call.
//   - id: the monitor UUID supplied by the route or a trusted worker.
//   - account: authenticated owner ID; never take this value from a client-supplied monitor object.
//   - paused: requested scheduling flag, or nil to leave it unchanged.
//   - public: requested visibility flag, or nil to leave it unchanged.
//
// Returns: nil on update, pgx.ErrNoRows if not owned/found, or a database error.
//
// Pointers distinguish an omitted flag from an explicit false, like nullable
// Java Booleans. COALESCE keeps omitted fields at their current database value.
// Only an actual pause/resume transition invalidates an in-flight lease and
// resets the schedule. Visibility-only changes and repeated values leave checks
// running normally; resuming makes the monitor eligible immediately. PostgreSQL
// evaluates every SET expression against the old row, regardless of their order.
// Existing incidents are not resolved just because a monitor is paused.
func (s *Store) ChangeMonitor(ctx context.Context, id, account string, paused, public *bool) error {
	tag, err := s.Pool.Exec(ctx, `UPDATE monitors SET paused=COALESCE($3,paused),public=COALESCE($4,public),lease_token=CASE WHEN paused<>COALESCE($3,paused) THEN NULL ELSE lease_token END,next_check_at=CASE WHEN paused<>COALESCE($3,paused) THEN now() ELSE next_check_at END WHERE id=$1 AND account_id=$2`, id, account, paused, public)
	if err == nil && tag.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return err
}

// DeleteMonitor removes an owned monitor and its dependent history.
//
// Parameters:
//   - ctx: cancellation/deadline for every database operation in this call.
//   - id: the monitor UUID supplied by the route or a trusted worker.
//   - account: authenticated owner ID; never take this value from a client-supplied monitor object.
//
// Returns: nil after deletion, pgx.ErrNoRows if not owned/found, or a database error.
//
// Foreign keys cascade to checks and incidents. This is why the UI asks for
// confirmation and why ownership is enforced in the DELETE itself.
func (s *Store) DeleteMonitor(ctx context.Context, id, account string) error {
	tag, err := s.Pool.Exec(ctx, `DELETE FROM monitors WHERE id=$1 AND account_id=$2`, id, account)
	if err == nil && tag.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return err
}

// Claim atomically reserves one due, unpaused monitor for a worker.
//
// Parameters:
//   - ctx: cancellation/deadline for every database operation in this call.
//
// Returns: the monitor with a fresh lease token, or pgx.ErrNoRows when no work is due.
//
// FOR UPDATE SKIP LOCKED lets workers claim different rows without waiting
// on each other. The 45-second deadline allows retry after a crashed worker.
// Record later checks the token, preventing a superseded worker from committing
// its result. The SQL statement itself is atomic; no Go mutex spans processes.
func (s *Store) Claim(ctx context.Context) (Monitor, error) {
	var m Monitor
	err := s.Pool.QueryRow(ctx, `UPDATE monitors m SET next_check_at=now()+interval '45 seconds',lease_token=gen_random_uuid() WHERE m.id=(SELECT id FROM monitors WHERE NOT paused AND next_check_at<=now() ORDER BY next_check_at FOR UPDATE SKIP LOCKED LIMIT 1) RETURNING `+monitorColumns+`,lease_token::text`).Scan(&m.ID, &m.AccountID, &m.Name, &m.URL, &m.Interval, &m.Timeout, &m.Public, &m.Paused, &m.State, &m.LastChecked, &m.Latency, &m.Status, &m.Error, &m.Lease)
	return m, err
}

// Record commits a check, incident transition, and next schedule together.
//
// Parameters:
//   - ctx: cancellation/deadline for every database operation in this call.
//   - m: the monitor returned by Claim, including its lease token.
//   - r: the completed HTTP check result.
//
// Returns: nil after commit, pgx.ErrNoRows for stale/deleted/paused work, or a database error.
//
// A failed check inserts an incident only if no open incident exists. A
// success closes an open incident. The row lock and partial unique index
// protect these invariants. The next interval starts from recording time,
// so slow checks do not overlap through this scheduler.
func (s *Store) Record(ctx context.Context, m Monitor, r checker.Result) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	// Register rollback immediately, like a finally block around a JDBC transaction.
	// After a successful Commit the deferred rollback is harmless; on earlier
	// returns it protects against accidentally leaving a transaction open.
	defer tx.Rollback(ctx)
	var id string
	// The row lock, owner lease token, and pause check fence off stale work.
	// Only this still-current claim may write the check and incident transition.
	if err = tx.QueryRow(ctx, `SELECT id::text FROM monitors WHERE id=$1 AND lease_token=$2 AND NOT paused FOR UPDATE`, m.ID, m.Lease).Scan(&id); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO checks(monitor_id,checked_at,success,latency_ms,status_code,error) VALUES($1,$2,$3,$4,$5,$6)`, m.ID, r.At, r.Success, r.LatencyMS, r.Status, r.Error); err != nil {
		return err
	}
	// A single failed observation opens the incident in V1. Additional failures
	// retain that incident’s original start/cause; the first success closes it.
	state := "down"
	if r.Success {
		state = "up"
		_, err = tx.Exec(ctx, `UPDATE incidents SET resolved_at=$2 WHERE monitor_id=$1 AND resolved_at IS NULL`, m.ID, r.At)
	} else {
		_, err = tx.Exec(ctx, `INSERT INTO incidents(monitor_id,started_at,cause) VALUES($1,$2,$3) ON CONFLICT(monitor_id) WHERE resolved_at IS NULL DO NOTHING`, m.ID, r.At, r.Error)
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE monitors SET state=$2,last_checked_at=$3,last_latency_ms=$4,last_status=$5,last_error=$6,lease_token=NULL,next_check_at=now()+make_interval(secs=>interval_seconds) WHERE id=$1`, m.ID, state, r.At, r.LatencyMS, r.Status, r.Error)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Incidents returns up to 100 recent incidents for one account.
//
// Parameters:
//   - ctx: cancellation/deadline for every database operation in this call.
//   - account: authenticated owner ID; never take this value from a client-supplied monitor object.
//   - public: true to restrict to public monitors and remove diagnostic causes.
//
// Returns: an incident slice and any query/scan/iteration error.
//
// Open incidents sort first; within each group the newest starts come first.
// This bounded response is a history view, not a lifetime incident count.
func (s *Store) Incidents(ctx context.Context, account string, public bool) ([]Incident, error) {
	rows, err := s.Pool.Query(ctx, `SELECT i.id::text,m.id::text,m.name,i.started_at,i.resolved_at,i.cause FROM incidents i JOIN monitors m ON m.id=i.monitor_id WHERE m.account_id=$1 AND (NOT $2 OR m.public) ORDER BY (i.resolved_at IS NULL) DESC,i.started_at DESC,i.id DESC LIMIT 100`, account, public)
	if err != nil {
		return nil, err
	}
	// rows is like a JDBC ResultSet and holds database resources until closed.
	// Always arrange Close before iterating so scan failures release it too.
	defer rows.Close()
	out := []Incident{}
	for rows.Next() {
		var i Incident
		if err = rows.Scan(&i.ID, &i.MonitorID, &i.Name, &i.Started, &i.Resolved, &i.Cause); err != nil {
			return nil, err
		}
		if public {
			i.Cause = ""
		}
		out = append(out, i)
	}
	// An iteration can fail after Query succeeded; check rows.Err after Next ends.
	// Otherwise a partial result could be mistaken for a complete history.
	return out, rows.Err()
}

// Chart aggregates recorded samples into five-minute chart buckets.
//
// Parameters:
//   - ctx: cancellation/deadline for every database operation in this call.
//   - id: the monitor UUID supplied by the route or a trusted worker.
//
// Returns: chronological points covering the last 24 hours, plus any database error.
//
// The caller must authorize the monitor before using this ID-only helper.
// date_bin aligns bucket boundaries to a fixed UTC origin. A bucket with no
// successful check reports latency zero; no-check buckets are absent entirely.
// The browser explains these conventions rather than inventing observations.
func (s *Store) Chart(ctx context.Context, id string) ([]Point, error) {
	rows, err := s.Pool.Query(ctx, `SELECT date_bin(interval '5 minutes',checked_at,timestamptz '2000-01-01') bucket,COALESCE(avg(latency_ms) FILTER(WHERE success),0),100.0*avg(success::int),count(*) FROM checks WHERE monitor_id=$1 AND checked_at>now()-interval '24 hours' GROUP BY bucket ORDER BY bucket`, id)
	if err != nil {
		return nil, err
	}
	// rows is like a JDBC ResultSet and holds database resources until closed.
	// Always arrange Close before iterating so scan failures release it too.
	defer rows.Close()
	out := []Point{}
	for rows.Next() {
		var p Point
		if err = rows.Scan(&p.At, &p.Latency, &p.Uptime, &p.Count); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	// An iteration can fail after Query succeeded; check rows.Err after Next ends.
	// Otherwise a partial result could be mistaken for a complete history.
	return out, rows.Err()
}

// Checks loads the latest 30 raw results for a monitor detail view.
//
// Parameters:
//   - ctx: cancellation/deadline for every database operation in this call.
//   - id: the monitor UUID supplied by the route or a trusted worker.
//
// Returns: newest-first checks and any query/scan/iteration error.
//
// Like Chart, this helper assumes ownership was checked by the caller.
// It includes diagnostic errors and therefore is not a public-page endpoint.
func (s *Store) Checks(ctx context.Context, id string) ([]Check, error) {
	rows, err := s.Pool.Query(ctx, `SELECT checked_at,success,latency_ms,status_code,error FROM checks WHERE monitor_id=$1 ORDER BY checked_at DESC LIMIT 30`, id)
	if err != nil {
		return nil, err
	}
	// rows is like a JDBC ResultSet and holds database resources until closed.
	// Always arrange Close before iterating so scan failures release it too.
	defer rows.Close()
	out := []Check{}
	for rows.Next() {
		var c Check
		if err = rows.Scan(&c.At, &c.Success, &c.Latency, &c.Status, &c.Error); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	// An iteration can fail after Query succeeded; check rows.Err after Next ends.
	// Otherwise a partial result could be mistaken for a complete history.
	return out, rows.Err()
}

// Cleanup removes expired login sessions and drains old samples in small batches.
//
// Parameters:
//   - ctx: cancellation/deadline for every database operation in this call.
//
// Returns: nil when the expired backlog is drained, or a database/context error.
//
// Each delete commits at most 10,000 checks older than 30 days. Repeating these
// short transactions avoids a large lock-holding transaction without limiting
// total daily throughput to one batch. The worker supplies a deadline and
// schedules an early retry if this pass cannot finish within that budget.
// Incident records are intentionally retained until their monitor is deleted.
func (s *Store) Cleanup(ctx context.Context) error {
	if _, err := s.Pool.Exec(ctx, `DELETE FROM sessions WHERE expires_at<now()`); err != nil {
		return err
	}
	return drainExpiredChecks(ctx, func(ctx context.Context) (int64, error) {
		// The expiry index supports both the cutoff and oldest-first ordering.
		// Exec commits this statement independently, so the next batch releases
		// the previous batch's locks rather than growing one enormous transaction.
		tag, err := s.Pool.Exec(ctx, `DELETE FROM checks WHERE id IN (SELECT id FROM checks WHERE checked_at<now()-interval '30 days' ORDER BY checked_at,id LIMIT 10000)`)
		return tag.RowsAffected(), err
	})
}

// drainExpiredChecks repeats one bounded delete until its backlog is exhausted.
//
// Parameters:
//   - ctx: the maintenance pass's cancellation/deadline, checked between batches.
//   - deleteBatch: deletes at most 10,000 expired rows and returns the actual count.
//
// Returns: nil after a partial/empty final batch, otherwise the first error.
//
// Passing the operation as a function is similar to a Java functional interface.
// It keeps the retry decision independent of PostgreSQL, so cancellation and
// multi-batch behavior can be tested without starting a database.
func drainExpiredChecks(ctx context.Context, deleteBatch func(context.Context) (int64, error)) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		deleted, err := deleteBatch(ctx)
		if err != nil {
			return err
		}
		if deleted < 10000 {
			return nil
		}
	}
}
