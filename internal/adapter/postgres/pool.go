// Package postgres implements domain.Database using pgx.
package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/exaring/otelpgx"
	"github.com/google/uuid"
	otelpkg "github.com/instancez/instancez/internal/adapter/otel"
	"github.com/instancez/instancez/internal/domain"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// DB implements domain.Database backed by a pgx connection pool. The roles
// field is non-nil only when wrapped as a RequestDB.
type DB struct {
	pool  *pgxpool.Pool
	roles *domain.Roles
}

// NewOwner constructs the privileged pool used for migrations,
// replication slot creation, and extension installs.
func NewOwner(ctx context.Context, databaseURL string, poolCfg domain.PoolConfig) (domain.OwnerDB, error) {
	db, err := New(ctx, databaseURL, poolCfg)
	if err != nil {
		return domain.OwnerDB{}, err
	}
	return domain.OwnerDB{Database: db}, nil
}

// NewRequest constructs the per-request pool. Each transaction issues
// SET LOCAL ROLE based on the inbound session before running queries.
func NewRequest(ctx context.Context, databaseURL string, poolCfg domain.PoolConfig, roles domain.Roles) (domain.RequestDB, error) {
	if err := roles.Validate(); err != nil {
		return domain.RequestDB{}, fmt.Errorf("invalid roles config: %w", err)
	}
	db, err := New(ctx, databaseURL, poolCfg)
	if err != nil {
		return domain.RequestDB{}, err
	}
	db.roles = &roles
	return domain.RequestDB{Database: db}, nil
}

// NewRealtime opens a lazy, separately sized pool with the same connection settings and roles as base.
func NewRealtime(ctx context.Context, base domain.RequestDB, maxConns int) (domain.RequestDB, error) {
	b, ok := base.Database.(*DB)
	if !ok || b.roles == nil {
		return domain.RequestDB{}, fmt.Errorf("realtime pool: base must be a postgres request pool")
	}
	if maxConns < 1 {
		return domain.RequestDB{}, fmt.Errorf("realtime pool: max conns must be >= 1, got %d", maxConns)
	}
	pool, err := pgxpool.NewWithConfig(ctx, realtimePoolConfig(b.pool.Config(), maxConns))
	if err != nil {
		return domain.RequestDB{}, &domain.DatabaseError{Op: "connect", Err: err}
	}
	return domain.RequestDB{Database: &DB{pool: pool, roles: b.roles}}, nil
}

// realtimePoolConfig copies base with Exec mode: Parse/Bind/Execute/Sync in one flight, unnamed statement, pooler-safe.
func realtimePoolConfig(base *pgxpool.Config, maxConns int) *pgxpool.Config {
	cfg := base.Copy()
	cfg.MaxConns = int32(maxConns)
	cfg.MinConns = 0
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec
	return cfg
}

// New creates a new DB from a Postgres connection URL and pool config.
// Most callers should use NewOwner or NewRequest instead.
func New(ctx context.Context, databaseURL string, poolCfg domain.PoolConfig) (*DB, error) {
	cfg, err := parsePoolConfig(databaseURL, poolCfg)
	if err != nil {
		return nil, err
	}

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, &domain.DatabaseError{Op: "connect", Err: err}
	}

	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, &domain.DatabaseError{Op: "ping", Err: err}
	}

	return &DB{pool: pool}, nil
}

// parsePoolConfig builds the pgxpool config from a connection URL and the
// YAML pool settings.
func parsePoolConfig(databaseURL string, poolCfg domain.PoolConfig) (*pgxpool.Config, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, &domain.DatabaseError{Op: "parse_url", Err: err}
	}

	// Disable pgx's prepared-statement cache. The default
	// QueryExecModeCacheStatement issues `PREPARE stmtcache_<hash>` whose
	// names collide on shared backend connections behind a transaction-pooled
	// PgBouncer/RDS Proxy/Supabase pooler, producing SQLSTATE 42P05.
	// DescribeExec uses an unnamed Parse + Describe per query (no statement
	// names to collide), and the Describe round-trip preserves parameter OID
	// inference so types like map[string]any encode correctly into jsonb.
	//
	// DescribeExec still sends Parse+Describe and Bind+Execute as two separate
	// round trips (pgx's own docs warn it "may cause problems with connection
	// poolers that switch the underlying connection between round trips").
	// Under transaction-pooling, a query issued outside an explicit BEGIN can
	// have its Bind land on a different backend than its Describe, binding
	// against that backend's unrelated unnamed statement — surfaced as
	// SQLSTATE 08P01 "bind message has N result formats but query has M
	// columns". Every *parameterized* query on this package's DB/Tx types
	// must run inside an explicit transaction (see
	// Query/QueryRow/Exec/GetLastMigration below) so the pooler pins one
	// backend for the whole exchange. ExecDDL is the one exception: a
	// zero-arg Exec forces pgx onto the simple protocol (one round trip),
	// so it's immune by construction and doesn't need the wrap.
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeDescribeExec

	// Query spans when telemetry is on. parsePoolConfig is shared by NewOwner
	// and NewRequest, so both the request pool and the owner pool (migrations)
	// get instrumented; off by default it is never attached.
	if otelpkg.Enabled() {
		cfg.ConnConfig.Tracer = otelpgx.NewTracer()
	}

	if poolCfg.Max > 0 {
		cfg.MaxConns = int32(poolCfg.Max)
	}
	if poolCfg.Min > 0 {
		cfg.MinConns = int32(poolCfg.Min)
	}
	if poolCfg.IdleTimeout != "" {
		idle, err := time.ParseDuration(poolCfg.IdleTimeout)
		if err != nil {
			return nil, &domain.DatabaseError{Op: "parse_idle_timeout", Err: err}
		}
		// Closing idle connections promptly matters behind NLB/PrivateLink
		// paths, which silently expire idle TCP flows (350s default).
		cfg.MaxConnIdleTime = idle
		if idle > 0 {
			cfg.HealthCheckPeriod = min(idle, cfg.HealthCheckPeriod)
		}
	}
	return cfg, nil
}

func (db *DB) Close() error {
	db.pool.Close()
	return nil
}

func (db *DB) Ping(ctx context.Context) error {
	return db.pool.Ping(ctx)
}

func (db *DB) Pool() *pgxpool.Pool {
	return db.pool
}

// EnsureMigrationsTable creates the _instancez_migrations table if it doesn't exist.
// It holds the migration lock so concurrent first boots don't race the CREATE.
func (db *DB) EnsureMigrationsTable(ctx context.Context) error {
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return &domain.DatabaseError{Op: "ensure_migrations_table", Err: err}
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", domain.MigrationLockKey); err != nil {
		return &domain.DatabaseError{Op: "ensure_migrations_table", Err: err}
	}
	_, err = tx.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS _instancez_migrations (
			id BIGSERIAL PRIMARY KEY,
			checksum TEXT NOT NULL,
			sql TEXT NOT NULL,
			config_json TEXT NOT NULL DEFAULT '{}',
			applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)
	`)
	if err != nil {
		return &domain.DatabaseError{Op: "ensure_migrations_table", Err: err}
	}
	// Additive column for existing deployments that predate config storage.
	_, err = tx.Exec(ctx,
		`ALTER TABLE _instancez_migrations ADD COLUMN IF NOT EXISTS config_json TEXT NOT NULL DEFAULT '{}'`)
	if err != nil {
		return &domain.DatabaseError{Op: "ensure_migrations_table", Err: err}
	}
	if err := tx.Commit(ctx); err != nil {
		return &domain.DatabaseError{Op: "ensure_migrations_table", Err: err}
	}
	return nil
}

// GetLastMigration returns the most recently applied migration, or nil if none.
// Runs on an explicit transaction (see Query/QueryRow/Exec) so a
// transaction-pooling proxy can't split the query's Describe and Bind across
// two different backend connections.
func (db *DB) GetLastMigration(ctx context.Context) (*domain.Migration, error) {
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return nil, &domain.DatabaseError{Op: "begin", Err: err}
	}
	defer func() { _ = tx.Rollback(ctx) }()

	row := tx.QueryRow(ctx,
		`SELECT id, checksum, sql, config_json, applied_at FROM _instancez_migrations ORDER BY id DESC LIMIT 1`)

	var m domain.Migration
	err = row.Scan(&m.ID, &m.Checksum, &m.SQL, &m.ConfigJSON, &m.AppliedAt)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, &domain.DatabaseError{Op: "get_last_migration", Err: err}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, &domain.DatabaseError{Op: "commit", Err: err}
	}
	return &m, nil
}

// ExecDDL executes raw DDL (migration SQL) with no bound parameters. pgx
// forces the simple protocol for zero-arg Exec calls (one round trip), so
// unlike Query/QueryRow/Exec below it needs no explicit-transaction wrap to
// be safe under a transaction-pooling proxy.
func (db *DB) ExecDDL(ctx context.Context, sql string) error {
	_, err := db.pool.Exec(ctx, sql)
	if err != nil {
		return &domain.DatabaseError{Op: "exec_ddl", Err: err}
	}
	return nil
}

// withTx runs fn inside a short-lived transaction and commits on success. On
// the request pool (roles != nil) that transaction also issues SET LOCAL
// ROLE — authenticator is NOINHERIT in production, so a bare pool query
// would otherwise have no table privileges. On every pool, the explicit
// transaction also pins the query's Parse/Describe/Bind/Execute to one
// backend connection under a transaction-pooling proxy (PgBouncer/RDS
// Proxy/Supabase pooler) — see the DescribeExec comment in parsePoolConfig.
func withTx[T any](ctx context.Context, db *DB, fn func(domain.Tx) (T, error)) (T, error) {
	var zero T
	tx, err := db.Begin(ctx)
	if err != nil {
		return zero, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	result, err := fn(tx)
	if err != nil {
		return zero, err
	}
	if err := tx.Commit(ctx); err != nil {
		return zero, &domain.DatabaseError{Op: "commit", Err: err}
	}
	return result, nil
}

// Query executes a query and returns all rows as maps — see withTx.
func (db *DB) Query(ctx context.Context, query string, args ...any) ([]map[string]any, error) {
	return withTx(ctx, db, func(tx domain.Tx) ([]map[string]any, error) {
		return tx.Query(ctx, query, args...)
	})
}

// QueryRow executes a query and returns a single row as a map, or nil — see withTx.
func (db *DB) QueryRow(ctx context.Context, query string, args ...any) (map[string]any, error) {
	return withTx(ctx, db, func(tx domain.Tx) (map[string]any, error) {
		return tx.QueryRow(ctx, query, args...)
	})
}

// Exec executes a statement and returns affected row count — see withTx.
func (db *DB) Exec(ctx context.Context, query string, args ...any) (int64, error) {
	return withTx(ctx, db, func(tx domain.Tx) (int64, error) {
		return tx.Exec(ctx, query, args...)
	})
}

// sqlEditorStatementTimeout bounds a single editor query. A package var (not a
// const) so tests can shorten it; it is code-controlled, never user input.
var sqlEditorStatementTimeout = "30s"

// columnNames extracts ordered column names from a result's field descriptions.
func columnNames(descs []pgconn.FieldDescription) []string {
	cols := make([]string, len(descs))
	for i, d := range descs {
		cols[i] = d.Name
	}
	return cols
}

// RunSQL runs SQL for the admin SQL editor and returns the last result set's
// columns and rows, in one transaction (READ ONLY when readOnly), rolled back
// on error. readwrite runs the whole multi-statement buffer (simple protocol,
// values as text); readonly runs a single statement (extended protocol, which
// rejects multi-statement with 42601, so an embedded COMMIT can't escape the
// READ ONLY tx; values come back type-decoded). The text-vs-typed difference
// between modes is deliberate and harmless — both JSON-serialize and the grid
// renders each cell as a string.
func (db *DB) RunSQL(ctx context.Context, sql string, readOnly bool, limit int) ([]string, [][]any, error) {
	conn, err := db.pool.Acquire(ctx)
	if err != nil {
		return nil, nil, &domain.DatabaseError{Op: "acquire", Err: err}
	}
	defer conn.Release()

	txOpts := pgx.TxOptions{}
	if readOnly {
		txOpts.AccessMode = pgx.ReadOnly
	}
	tx, err := conn.BeginTx(ctx, txOpts)
	if err != nil {
		return nil, nil, &domain.DatabaseError{Op: "begin", Err: err}
	}

	// Bound editor queries so one can't pin an owner-pool connection open.
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '"+sqlEditorStatementTimeout+"'"); err != nil {
		_ = tx.Rollback(ctx)
		return nil, nil, &domain.DatabaseError{Op: "set_timeout", Err: err}
	}

	var cols []string
	var rows [][]any
	if readOnly {
		cols, rows, err = runSingleStatement(ctx, tx, sql, limit)
	} else {
		cols, rows, err = runMultiStatement(ctx, conn, sql, limit)
	}
	if err != nil {
		_ = tx.Rollback(ctx)
		return nil, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, nil, &domain.DatabaseError{Op: "commit", Err: err}
	}
	return cols, rows, nil
}

// runMultiStatement runs the whole buffer via the simple protocol (multiple
// statements allowed) and returns the last result set with text-valued cells.
func runMultiStatement(ctx context.Context, conn *pgxpool.Conn, sql string, limit int) ([]string, [][]any, error) {
	results, err := conn.Conn().PgConn().Exec(ctx, sql).ReadAll()
	if err != nil {
		return nil, nil, &domain.DatabaseError{Op: "run_sql", Err: err}
	}
	var last *pgconn.Result
	for _, r := range results {
		if len(r.FieldDescriptions) > 0 {
			last = r
		}
	}
	if last == nil {
		return []string{}, [][]any{}, nil
	}
	out := make([][]any, 0, len(last.Rows))
	for _, row := range last.Rows {
		if limit > 0 && len(out) >= limit {
			break
		}
		vals := make([]any, len(row))
		for i, cell := range row {
			if cell != nil {
				vals[i] = string(cell)
			}
		}
		out = append(out, vals)
	}
	return columnNames(last.FieldDescriptions), out, nil
}

// runSingleStatement runs one statement via the extended protocol; a
// multi-statement buffer is rejected by Postgres (SQLSTATE 42601).
func runSingleStatement(ctx context.Context, tx pgx.Tx, sql string, limit int) ([]string, [][]any, error) {
	rows, err := tx.Query(ctx, sql)
	if err != nil {
		return nil, nil, &domain.DatabaseError{Op: "run_sql", Err: err}
	}
	defer rows.Close()

	descs := rows.FieldDescriptions()
	cols := columnNames(descs)
	out := make([][]any, 0)
	for rows.Next() {
		if limit > 0 && len(out) >= limit {
			break
		}
		vals, err := rows.Values()
		if err != nil {
			return nil, nil, &domain.DatabaseError{Op: "scan_row", Err: err}
		}
		row := make([]any, len(vals))
		for i, v := range vals {
			row[i] = normalizeValue(descs[i].DataTypeOID, v)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, &domain.DatabaseError{Op: "run_sql", Err: err}
	}
	return cols, out, nil
}

// WithRLS sets session variables for RLS enforcement within a transaction.
func (db *DB) WithRLS(ctx context.Context, session domain.Session) (context.Context, error) {
	// RLS context is applied per-transaction via SET LOCAL in the tx wrapper.
	// This stores the session in context for the Tx to pick up.
	return contextWithSession(ctx, session), nil
}

// Begin acquires a conn and starts a transaction in one simple-protocol round trip.
// BEGIN, session GUCs, request-id and (on the request pool) SET LOCAL ROLE are batched together.
func (db *DB) Begin(ctx context.Context) (domain.Tx, error) {
	c, err := db.pool.Acquire(ctx)
	if err != nil {
		return nil, &domain.DatabaseError{Op: "begin", Err: err}
	}
	if _, err := c.Exec(ctx, "BEGIN;"+buildSessionSetup(ctx, db.roles)); err != nil {
		_ = rollbackConn(c)
		c.Release()
		return nil, &domain.DatabaseError{Op: "set_session_vars", Err: err}
	}
	return &Tx{c: c, roles: db.roles}, nil
}

// rollbackConn is a best-effort ROLLBACK that ignores the caller's ctx, which may already be cancelled.
func rollbackConn(c *pgxpool.Conn) error {
	ctx, cancel := context.WithTimeout(context.Background(), rollbackTimeout)
	defer cancel()
	_, err := c.Exec(ctx, "ROLLBACK")
	return err
}

const rollbackTimeout = 5 * time.Second

// buildSessionSetup composes the SET LOCAL statements for a transaction.
// Role names come from Roles which is validated at construction; literal
// values are escaped via quote(). Returns "" when nothing needs setting.
//
// On the request pool (roles != nil) with no session on context, we default
// to anon so an overlooked handler fails closed instead of silently getting
// BYPASSRLS. System endpoints (auth/admin/mfa/storage) that legitimately need
// service_role attach it explicitly via the serviceRoleSession middleware.
// Production authenticators are NOINHERIT, so without an explicit SET LOCAL
// ROLE the login carries no table privileges.
func buildSessionSetup(ctx context.Context, roles *domain.Roles) string {
	var b strings.Builder
	session, hasSession := sessionFromContext(ctx)
	if !hasSession && roles != nil {
		session = domain.Session{Role: "anon"}
		hasSession = true
	}
	if hasSession {
		role, userID, isAuthed := sessionParams(session)
		fmt.Fprintf(&b, "SET LOCAL app.user_id = %s;", quote(userID))
		fmt.Fprintf(&b, "SET LOCAL app.role = %s;", quote(role))
		fmt.Fprintf(&b, "SET LOCAL app.email = %s;", quote(session.Email))
		fmt.Fprintf(&b, "SET LOCAL app.jwt = %s;", quote(session.JWT))
		fmt.Fprintf(&b, "SET LOCAL app.is_authenticated = %s;", quote(isAuthed))

		if roles != nil {
			fmt.Fprintf(&b, "SET LOCAL ROLE %s;", roles.AssumableFromSession(session))
			if d := domain.StatementTimeoutFromContext(ctx); d > 0 {
				fmt.Fprintf(&b, "SET LOCAL statement_timeout = %d;", max(d.Milliseconds(), 1))
			}
		}
	}
	if reqID := domain.RequestIDFromContext(ctx); reqID != "" {
		fmt.Fprintf(&b, "SET LOCAL request.request_id = %s;", quote(reqID))
	}
	if n, ok := domain.RealtimeCaptureFromContext(ctx); ok {
		fmt.Fprintf(&b, "SET LOCAL realtime.capture = 'on'; SET LOCAL realtime.max_changes = '%d';", n)
	}
	return b.String()
}

// sessionParams resolves the app.role, app.user_id and app.is_authenticated values for a session.
func sessionParams(session domain.Session) (role, userID, isAuthed string) {
	role = session.Role
	if role == "" {
		if session.IsAuthenticated {
			role = "authenticated"
		} else {
			role = "anon"
		}
	}
	isAuthed = "false"
	if session.IsAuthenticated {
		isAuthed = "true"
	}
	userID = session.UserID
	if role == "service_role" {
		userID = ""
	}
	return role, userID, isAuthed
}

func quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// normalizeValue converts pgx's default Go decoding of a column into a
// JSON/wire-friendly form, keyed on the column's Postgres OID. pgx decodes
// `uuid` to a raw [16]byte, which json.Marshal would emit as a number array;
// we emit the canonical "xxxxxxxx-xxxx-..." string instead. The switch is the
// extension point for other codec-default types (e.g. numeric) when they
// surface.
func normalizeValue(oid uint32, v any) any {
	switch oid {
	case pgtype.UUIDOID:
		if b, ok := v.([16]byte); ok {
			return uuid.UUID(b).String()
		}
	}
	return v
}

// collectRows converts pgx rows into a slice of maps.
func collectRows(rows pgx.Rows) ([]map[string]any, error) {
	descs := rows.FieldDescriptions()
	var results []map[string]any

	for rows.Next() {
		values, err := rows.Values()
		if err != nil {
			return nil, &domain.DatabaseError{Op: "scan_row", Err: err}
		}
		row := make(map[string]any, len(descs))
		for i, desc := range descs {
			row[desc.Name] = normalizeValue(desc.DataTypeOID, values[i])
		}
		results = append(results, row)
	}

	if err := rows.Err(); err != nil {
		return nil, &domain.DatabaseError{Op: "rows_iteration", Err: err}
	}
	return results, nil
}

// Tx is a transaction pinned to one pooled conn; the conn is released exactly once and never touched after.
type Tx struct {
	c     *pgxpool.Conn
	roles *domain.Roles
	done  bool
}

// finish releases the conn; every later call fails with ErrTxClosed.
func (t *Tx) finish() {
	t.done = true
	t.c.Release()
}

func (t *Tx) Query(ctx context.Context, query string, args ...any) ([]map[string]any, error) {
	if t.done {
		return nil, &domain.DatabaseError{Op: "tx_query", Err: pgx.ErrTxClosed}
	}
	rows, err := t.c.Query(ctx, query, args...)
	if err != nil {
		return nil, &domain.DatabaseError{Op: "tx_query", Err: err}
	}
	defer rows.Close()
	return collectRows(rows)
}

func (t *Tx) QueryRow(ctx context.Context, query string, args ...any) (map[string]any, error) {
	if t.done {
		return nil, &domain.DatabaseError{Op: "tx_query_row", Err: pgx.ErrTxClosed}
	}
	rows, err := t.c.Query(ctx, query, args...)
	if err != nil {
		return nil, &domain.DatabaseError{Op: "tx_query_row", Err: err}
	}
	defer rows.Close()

	results, err := collectRows(rows)
	if err != nil {
		return nil, err
	}
	if len(results) == 0 {
		return nil, nil
	}
	return results[0], nil
}

func (t *Tx) Exec(ctx context.Context, query string, args ...any) (int64, error) {
	if t.done {
		return 0, &domain.DatabaseError{Op: "tx_exec", Err: pgx.ErrTxClosed}
	}
	tag, err := t.c.Exec(ctx, query, args...)
	if err != nil {
		return 0, &domain.DatabaseError{Op: "tx_exec", Err: err}
	}
	return tag.RowsAffected(), nil
}

func (t *Tx) Commit(ctx context.Context) error {
	if t.done {
		return &domain.DatabaseError{Op: "commit", Err: pgx.ErrTxClosed}
	}
	defer t.finish()
	tag, err := t.c.Exec(ctx, "COMMIT")
	if err != nil {
		return &domain.DatabaseError{Op: "commit", Err: err}
	}
	if tag.String() == "ROLLBACK" {
		return &domain.DatabaseError{Op: "commit", Err: pgx.ErrTxCommitRollback}
	}
	return nil
}

func (t *Tx) Rollback(ctx context.Context) error {
	if t.done {
		return fmt.Errorf("rollback: %w", pgx.ErrTxClosed)
	}
	defer t.finish()
	if _, err := t.c.Exec(ctx, "ROLLBACK"); err != nil {
		return fmt.Errorf("rollback: %w", err)
	}
	return nil
}

const drainCaptureSQL = `SET CONSTRAINTS ALL IMMEDIATE;
SAVEPOINT inz_rt_drain;
SELECT coalesce(json_agg(d ORDER BY d.seq), '[]') FROM realtime.drain() d;
SELECT coalesce(json_agg(g), '[]') FROM realtime.drain_gens() g;
RELEASE SAVEPOINT inz_rt_drain`

const drainRecoverSQL = `ROLLBACK TO SAVEPOINT inz_rt_drain; RELEASE SAVEPOINT inz_rt_drain; COMMIT`

type drainedRow struct {
	Seq    int64           `json:"seq"`
	Kind   string          `json:"kind"`
	Schema string          `json:"schema_name"`
	Table  string          `json:"table_name"`
	New    json.RawMessage `json:"new"`
	Old    json.RawMessage `json:"old"`
	Total  int             `json:"total"`
	TS     time.Time       `json:"ts"`
}

// DrainCommit settles deferred constraints, drains the change buffer and commits in one simple-protocol round trip.
// A drain failure after constraints settle rolls back to a savepoint, commits the write and returns *domain.DrainSkipped.
func (t *Tx) DrainCommit(ctx context.Context) ([]domain.Captured, []domain.Gen, error) {
	if t.done {
		return nil, nil, &domain.DatabaseError{Op: "drain_capture", Err: pgx.ErrTxClosed}
	}
	defer t.finish()
	conn := t.c.Conn().PgConn()
	results, err := conn.Exec(ctx, drainCaptureSQL+";\nCOMMIT").ReadAll()
	if err != nil {
		if _, rerr := conn.Exec(ctx, drainRecoverSQL).ReadAll(); rerr == nil {
			return nil, nil, &domain.DrainSkipped{Err: err}
		}
		_ = rollbackConn(t.c)
		return nil, nil, &domain.DatabaseError{Op: "drain_capture", Err: err}
	}
	if len(results) != 6 || results[5].CommandTag.String() != "COMMIT" {
		_ = rollbackConn(t.c)
		return nil, nil, &domain.DatabaseError{Op: "drain_capture", Err: fmt.Errorf("unexpected drain result shape")}
	}
	// the write is committed from here on, so a bad payload only skips dispatch
	if len(results[2].Rows) != 1 || len(results[3].Rows) != 1 {
		return nil, nil, &domain.DrainSkipped{Err: fmt.Errorf("unexpected drain result shape")}
	}
	var rows []drainedRow
	var gens []domain.Gen
	if err := json.Unmarshal(results[2].Rows[0][0], &rows); err != nil {
		return nil, nil, &domain.DrainSkipped{Err: err}
	}
	if err := json.Unmarshal(results[3].Rows[0][0], &gens); err != nil {
		return nil, nil, &domain.DrainSkipped{Err: err}
	}
	out := make([]domain.Captured, 0, len(rows))
	for _, r := range rows {
		var kind byte
		if len(r.Kind) > 0 {
			kind = r.Kind[0]
		}
		out = append(out, domain.Captured{Seq: r.Seq, Kind: kind, Schema: r.Schema, Table: r.Table, New: nullToNil(r.New), Old: nullToNil(r.Old), Total: r.Total, TS: r.TS})
	}
	return out, gens, nil
}

func nullToNil(b json.RawMessage) json.RawMessage {
	if string(b) == "null" {
		return nil
	}
	return b
}

const sessionSwitchSQL = `SELECT set_config('role', $1, true), set_config('app.user_id', $2, true), set_config('app.role', $3, true),
  set_config('app.email', $4, true), set_config('app.jwt', $5, true), set_config('app.is_authenticated', $6, true),
  set_config('statement_timeout', $7, true)`

// QuerySessions runs each statement under its own session in one pipelined round trip.
func (t *Tx) QuerySessions(ctx context.Context, stmts []domain.SessionStmt, timeout time.Duration) ([][]map[string]any, error) {
	if t.done {
		return nil, &domain.DatabaseError{Op: "query_sessions", Err: pgx.ErrTxClosed}
	}
	if t.roles == nil {
		return nil, &domain.DatabaseError{Op: "query_sessions", Err: fmt.Errorf("session batches need the request pool")}
	}
	if len(stmts) == 0 {
		return nil, nil
	}
	ms := strconv.FormatInt(max(timeout.Milliseconds(), 1), 10)
	b := &pgx.Batch{}
	var prev domain.Session
	for i, s := range stmts {
		if i == 0 || s.Session != prev {
			role, userID, isAuthed := sessionParams(s.Session)
			b.Queue(sessionSwitchSQL, t.roles.AssumableFromSession(s.Session), userID, role, s.Session.Email, s.Session.JWT, isAuthed, ms)
			prev = s.Session
		}
		b.Queue(s.SQL, s.Args...)
	}
	br := t.c.SendBatch(ctx, b)
	defer func() { _ = br.Close() }()
	out := make([][]map[string]any, len(stmts))
	prev = domain.Session{}
	for i, s := range stmts {
		if i == 0 || s.Session != prev {
			if _, err := br.Exec(); err != nil {
				return nil, &domain.DatabaseError{Op: "query_sessions", Err: err}
			}
			prev = s.Session
		}
		rows, err := br.Query()
		if err != nil {
			return nil, &domain.DatabaseError{Op: "query_sessions", Err: err}
		}
		out[i], err = collectRows(rows)
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
