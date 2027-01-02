// Package postgres is the runner's Postgres driver. It runs a whole apply on
// one dedicated pgx connection: the connection holds the service's session
// advisory lock for the run, and every step runs on it. With a target
// schema (Options.Schema) that connection's search_path is the schema,
// then its extension schemas (Options.ExtensionSchemas), so a plan's
// unqualified names are the schema's and the runner's own tables are
// named in it.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	migrate "github.com/parable-work/superschematic/runtime/migrate/go"
)

// DefaultLockTimeout is how long a step waits for a lock before it fails
// with SQLSTATE 55P03 and the runner retries it.
const DefaultLockTimeout = 5 * time.Second

// lockNotAvailable is the SQLSTATE of a lock_timeout.
const lockNotAvailable = "55P03"

// DefaultLockPoll is how often a runner waiting for another tries the
// service's advisory lock again.
const DefaultLockPoll = 500 * time.Millisecond

// Options configure a Driver.
type Options struct {
	// LockTimeout is the lock_timeout of every step. Zero is
	// DefaultLockTimeout.
	LockTimeout time.Duration
	// LockPoll is how often Lock tries a lock another runner holds. Zero
	// is DefaultLockPoll.
	LockPoll time.Duration

	// Dial, when set, opens the connection in place of pgx's dialer,
	// whatever host the URL names: the Cloud SQL Go connector's, which
	// dials an instance by its connection name and authenticates with IAM
	// (package cloudsql).
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)

	// Schema, when set, is the target schema: the one schema the driver's
	// connection works in. The driver sets the connection's search_path to
	// it alone, with no public behind it, before any other statement, and
	// again in every transaction and every step outside one, so the state
	// tables, their reads and writes and every unqualified name of a
	// plan's statements are that schema's. Lock takes the advisory lock
	// migrate.SchemaLockKey names, of the schema and the service, so runs
	// in two schemas of one database do not wait for each other, and the
	// grants of GrantReadWrite stay in the schema. The name must pass
	// migrate.CheckSchema, and the database must hold the schema: the
	// driver creates none. Either failure is a *migrate.SchemaError, made
	// before any statement but the one that looks the schema up. Empty
	// leaves the connection's search_path as it is and the lock
	// migrate.LockKey's, which is another lock: every run of a schema
	// names it, or none does. The runner names its own tables in the
	// schema, qualified, whatever the search_path holds
	// (migrate.TargetSchemaConn).
	Schema string

	// ExtensionSchemas, with Schema, are the extension schemas: the
	// schemas the search_path holds after the target schema, in this
	// order, so that the types and functions of extensions installed there
	// resolve: SET search_path TO "app", "extensions". They pass
	// migrate.CheckExtensionSchemas before the driver connects: each a
	// valid name, none twice, none the target schema, and none without
	// it. The database must hold each, and each must hold extensions'
	// objects alone: a schema with a table, view, materialized view,
	// sequence, partitioned table or foreign table that no extension owns
	// is refused, since a plan's unqualified name the target schema lacks
	// would reach it. Either refusal is a *migrate.SchemaError whose
	// Extension is true, made before any statement but the ones that look
	// the schemas up. public is taken when it is listed, and never added
	// otherwise. The lock, the grants and the runner's tables stay the
	// target schema's alone. Empty is the target schema alone.
	ExtensionSchemas []string
}

// Driver is a migrate.Driver over one pgx connection.
type Driver struct {
	conn        *pgx.Conn
	lockTimeout string
	lockPoll    time.Duration
	// schema is the target schema, empty for none, extensions the
	// extension schemas after it, and searchPath what follows SET to make
	// the search_path those schemas alone.
	schema     string
	extensions []string
	searchPath string
	// scoped is true once the connection's search_path is the schema.
	scoped bool
}

// New binds the driver to conn, which it uses alone until the run ends.
// With Options.Schema the driver checks the schema and its extension
// schemas and sets the connection's search_path at its first use, and
// that use fails when a schema is refused.
func New(conn *pgx.Conn, opts Options) *Driver {
	timeout := opts.LockTimeout
	if timeout <= 0 {
		timeout = DefaultLockTimeout
	}
	poll := opts.LockPoll
	if poll <= 0 {
		poll = DefaultLockPoll
	}
	path := []string{pgx.Identifier{opts.Schema}.Sanitize()}
	for _, schema := range opts.ExtensionSchemas {
		path = append(path, pgx.Identifier{schema}.Sanitize())
	}
	return &Driver{
		conn: conn, lockTimeout: fmt.Sprintf("%dms", timeout.Milliseconds()), lockPoll: poll,
		schema: opts.Schema, extensions: slices.Clone(opts.ExtensionSchemas),
		searchPath: "search_path TO " + strings.Join(path, ", "),
	}
}

// Open connects to a postgres:// URL. Close the driver when the run ends.
// With Options.Schema it refuses a name migrate.CheckSchema does, and
// extension schemas migrate.CheckExtensionSchemas does, before it
// connects, and a schema the database does not hold, or an extension
// schema that holds what no extension owns, before it returns.
func Open(ctx context.Context, url string, opts Options) (*Driver, error) {
	if opts.Schema != "" {
		if err := migrate.CheckSchema(opts.Schema); err != nil {
			return nil, fmt.Errorf("postgres: %w", err)
		}
	}
	if err := migrate.CheckExtensionSchemas(opts.Schema, opts.ExtensionSchemas); err != nil {
		return nil, fmt.Errorf("postgres: %w", err)
	}
	config, err := pgx.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("postgres: %w", err)
	}
	if _, ok := config.RuntimeParams["application_name"]; !ok {
		config.RuntimeParams["application_name"] = "superschematic-migrate"
	}
	if opts.Dial != nil {
		config.DialFunc = opts.Dial
		// The dialer reaches the database whatever the host is, so the
		// host is not looked up, and there is no fallback to try.
		config.LookupFunc = func(_ context.Context, host string) ([]string, error) { return []string{host}, nil }
		config.Fallbacks = nil
	}
	conn, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("postgres: connect: %w", err)
	}
	d := New(conn, opts)
	if err := d.scope(ctx); err != nil {
		_ = conn.Close(context.WithoutCancel(ctx))
		return nil, err
	}
	return d, nil
}

// scope makes the connection's search_path the target schema alone, once.
// It checks the name first and then that the database holds the schema,
// and refuses either with a *migrate.SchemaError before it sets anything.
// The driver creates no schema: one that is missing is a name mistyped or
// a schema whose owner and grants are the caller's to choose, and an
// initial plan applied to a schema made by mistake would leave a second
// copy of the database's tables. Then it checks the extension schemas, in
// order: each must exist and hold extensions' objects alone
// (checkExtensionSchemas). Without a target schema, and without extension
// schemas, it does nothing.
func (d *Driver) scope(ctx context.Context) error {
	if d.scoped || (d.schema == "" && len(d.extensions) == 0) {
		return nil
	}
	if d.schema != "" {
		if err := migrate.CheckSchema(d.schema); err != nil {
			return fmt.Errorf("postgres: %w", err)
		}
	}
	if err := migrate.CheckExtensionSchemas(d.schema, d.extensions); err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	var exists bool
	if err := d.conn.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname = $1)", d.schema).Scan(&exists); err != nil {
		return fmt.Errorf("postgres: look for schema %s: %w", d.schema, err)
	}
	if !exists {
		return fmt.Errorf("postgres: %w", &migrate.SchemaError{
			Name: d.schema, Missing: true,
			Reason: "does not exist in the database; create it first, since the runner creates no schema",
		})
	}
	if err := d.checkExtensionSchemas(ctx); err != nil {
		return err
	}
	if _, err := d.conn.Exec(ctx, "SET "+d.searchPath); err != nil {
		return fmt.Errorf("postgres: set the search_path to schema %s: %w", d.schema, err)
	}
	d.scoped = true
	return nil
}

// strangers lists, by schema and name, the relations of the schemas $1
// names that no extension owns: tables, partitioned tables, views,
// materialized views, sequences and foreign tables without a pg_depend
// row of deptype 'e'. Indexes, TOAST tables and composite types go with
// what they belong to.
const strangers = `
SELECT n.nspname::text, c.relname::text
FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = ANY($1::text[]) AND c.relkind IN ('r', 'p', 'v', 'm', 'S', 'f')
  AND NOT EXISTS (
    SELECT 1 FROM pg_catalog.pg_depend dep
    WHERE dep.classid = 'pg_catalog.pg_class'::regclass AND dep.objid = c.oid AND dep.deptype = 'e')
ORDER BY 1, 2`

// strangersNamed is how many of an extension schema's relations a refusal
// names.
const strangersNamed = 5

// checkExtensionSchemas refuses, in the order they are listed, an extension
// schema the database does not hold, and one that holds a relation no
// extension owns: an unqualified name of a plan that the target schema
// lacks would reach that relation. The refusal names the schema and its
// first such relations, sorted.
func (d *Driver) checkExtensionSchemas(ctx context.Context) error {
	if len(d.extensions) == 0 {
		return nil
	}
	held := map[string]bool{}
	rows, err := d.conn.Query(ctx, "SELECT nspname::text FROM pg_catalog.pg_namespace WHERE nspname = ANY($1::text[])", d.extensions)
	if err != nil {
		return fmt.Errorf("postgres: look for the extension schemas: %w", err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return fmt.Errorf("postgres: look for the extension schemas: %w", err)
		}
		held[name] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("postgres: look for the extension schemas: %w", err)
	}
	for _, schema := range d.extensions {
		if !held[schema] {
			return fmt.Errorf("postgres: %w", &migrate.SchemaError{
				Name: schema, Missing: true, Extension: true,
				Reason: "does not exist in the database; create it first, with the extensions it holds, since the runner creates no schema",
			})
		}
	}
	found := map[string][]string{}
	rows, err = d.conn.Query(ctx, strangers, d.extensions)
	if err != nil {
		return fmt.Errorf("postgres: read the extension schemas' relations: %w", err)
	}
	for rows.Next() {
		var schema, name string
		if err := rows.Scan(&schema, &name); err != nil {
			rows.Close()
			return fmt.Errorf("postgres: read the extension schemas' relations: %w", err)
		}
		found[schema] = append(found[schema], name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("postgres: read the extension schemas' relations: %w", err)
	}
	for _, schema := range d.extensions {
		names := found[schema]
		if len(names) == 0 {
			continue
		}
		named := names
		if len(named) > strangersNamed {
			named = named[:strangersNamed]
		}
		quoted := make([]string, len(named))
		for i, name := range named {
			quoted[i] = pgx.Identifier{schema, name}.Sanitize()
		}
		list := strings.Join(quoted, ", ")
		if more := len(names) - len(named); more > 0 {
			list += fmt.Sprintf(" and %d more", more)
		}
		return fmt.Errorf("postgres: %w", &migrate.SchemaError{
			Name: schema, Extension: true,
			Reason: fmt.Sprintf("holds %d relation(s) no extension owns: %s; an extension schema holds extensions' objects alone, since a plan's name the target schema lacks would reach them there",
				len(names), list),
		})
	}
	return nil
}

// Close closes the connection, which releases any lock it still holds.
func (d *Driver) Close(ctx context.Context) error {
	return d.conn.Close(ctx)
}

// Dialect is migrate.Postgres.
func (d *Driver) Dialect() migrate.Dialect { return migrate.Postgres }

// Lock takes the session advisory lock migrate.LockKey(service) names, or
// with a target schema the one migrate.SchemaLockKey names for the schema
// and the service, waiting for a runner that holds it. It waits by trying
// the lock again every LockPoll rather than in pg_advisory_lock: a session
// waiting there holds a snapshot, and a CREATE INDEX CONCURRENTLY the
// holder runs waits for that snapshot, which Postgres reports as a
// deadlock.
func (d *Driver) Lock(ctx context.Context, service string) (func(context.Context) error, error) {
	if err := d.scope(ctx); err != nil {
		return nil, err
	}
	key := migrate.LockKey(service)
	if d.schema != "" {
		key = migrate.SchemaLockKey(d.schema, service)
	}
	for {
		var locked bool
		if err := d.conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", key).Scan(&locked); err != nil {
			return nil, err
		}
		if locked {
			break
		}
		timer := time.NewTimer(d.lockPoll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	return func(ctx context.Context) error {
		_, err := d.conn.Exec(ctx, "SELECT pg_advisory_unlock($1)", key)
		return err
	}, nil
}

// Transact runs fn in a transaction whose lock_timeout is the driver's,
// and whose search_path is the target schema, then its extension schemas,
// when the driver has one, whatever an earlier statement left the
// session's at.
func (d *Driver) Transact(ctx context.Context, opts migrate.TxOptions, fn func(ctx context.Context, conn migrate.Conn) error) (err error) {
	if opts.ForeignKeysOff {
		return errors.New("postgres: a step cannot turn foreign keys off")
	}
	if err := d.scope(ctx); err != nil {
		return err
	}
	txOptions := pgx.TxOptions{}
	if opts.ReadOnly {
		txOptions.AccessMode = pgx.ReadOnly
	}
	tx, err := d.conn.BeginTx(ctx, txOptions)
	if err != nil {
		return fmt.Errorf("postgres: begin: %w", err)
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback(context.WithoutCancel(ctx))
			panic(p)
		}
	}()
	if d.schema != "" {
		if _, err := tx.Exec(ctx, "SET LOCAL "+d.searchPath); err != nil {
			_ = tx.Rollback(context.WithoutCancel(ctx))
			return fmt.Errorf("postgres: set the search_path to schema %s: %w", d.schema, err)
		}
	}
	if !opts.ReadOnly {
		if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '"+d.lockTimeout+"'"); err != nil {
			_ = tx.Rollback(context.WithoutCancel(ctx))
			return fmt.Errorf("postgres: set lock_timeout: %w", err)
		}
	}
	if err := fn(ctx, conn{q: tx, schema: d.schema}); err != nil {
		if rbErr := tx.Rollback(context.WithoutCancel(ctx)); rbErr != nil && !errors.Is(rbErr, pgx.ErrTxClosed) {
			return fmt.Errorf("postgres: roll back: %w (after %w)", rbErr, err)
		}
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("postgres: commit: %w", err)
	}
	return nil
}

// Session runs fn on the connection outside a transaction with the driver's
// lock_timeout, and resets lock_timeout after it. With a target schema it
// sets the session's search_path to the schema, then its extension
// schemas, first.
func (d *Driver) Session(ctx context.Context, fn func(ctx context.Context, conn migrate.Conn) error) error {
	if err := d.scope(ctx); err != nil {
		return err
	}
	if d.schema != "" {
		if _, err := d.conn.Exec(ctx, "SET "+d.searchPath); err != nil {
			return fmt.Errorf("postgres: set the search_path to schema %s: %w", d.schema, err)
		}
	}
	if _, err := d.conn.Exec(ctx, "SET lock_timeout = '"+d.lockTimeout+"'"); err != nil {
		return fmt.Errorf("postgres: set lock_timeout: %w", err)
	}
	err := fn(ctx, conn{q: d.conn, schema: d.schema})
	if _, resetErr := d.conn.Exec(context.WithoutCancel(ctx), "RESET lock_timeout"); resetErr != nil && err == nil {
		err = fmt.Errorf("postgres: reset lock_timeout: %w", resetErr)
	}
	return err
}

// IsLockTimeout reports SQLSTATE 55P03, lock_not_available.
func (d *Driver) IsLockTimeout(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == lockNotAvailable
}

// RefusedByRows reports an integrity constraint violation (SQLSTATE class
// 23), such as the duplicates a unique index finds, or a data exception
// (class 22), such as a value an index's expression does not take.
func (d *Driver) RefusedByRows(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (strings.HasPrefix(pgErr.Code, "22") || strings.HasPrefix(pgErr.Code, "23"))
}

// querier is what a pgx.Conn and a pgx.Tx share.
type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// conn is a migrate.Conn over the driver's connection or transaction. It is
// a migrate.TargetSchemaConn, so the runner names its tables in the
// driver's target schema.
type conn struct {
	q      querier
	schema string
}

var (
	_ migrate.TargetSchemaConn = conn{}
	_ migrate.RowsRefuser      = (*Driver)(nil)
)

// TargetSchema is the driver's target schema, or empty for none.
func (c conn) TargetSchema() string { return c.schema }

// Exec runs sql. With no arguments pgx sends it over the simple protocol,
// so a dollar-quoted body with semicolons in it runs as written.
func (c conn) Exec(ctx context.Context, sql string, args ...any) error {
	_, err := c.q.Exec(ctx, sql, args...)
	return err
}

func (c conn) Query(ctx context.Context, sql string, args []any, row func(scan func(dest ...any) error) error) error {
	rows, err := c.q.Query(ctx, sql, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := row(rows.Scan); err != nil {
			return err
		}
	}
	return rows.Err()
}
