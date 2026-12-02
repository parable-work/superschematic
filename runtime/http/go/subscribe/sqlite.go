package subscribe

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"sync"

	"github.com/parable-work/superschematic/runtime/http/go/sqlitefile"
	"github.com/parable-work/superschematic/runtime/http/go/stackconfig"
	"modernc.org/sqlite"
)

// sqliteConnState tracks tables mutated on one SQLite connection between
// pre-update hook events and post-commit flushes.
type sqliteConnState struct {
	mu        sync.Mutex
	hub       Hub
	pending   map[string]struct{}
	committed bool
}

func (s *sqliteConnState) record(table string) {
	if table == "" {
		return
	}
	s.mu.Lock()
	if s.pending == nil {
		s.pending = make(map[string]struct{})
	}
	s.pending[table] = struct{}{}
	s.mu.Unlock()
}

func (s *sqliteConnState) markCommitted() {
	s.mu.Lock()
	s.committed = true
	s.mu.Unlock()
}

func (s *sqliteConnState) clear() {
	s.mu.Lock()
	s.pending = nil
	s.committed = false
	s.mu.Unlock()
}

// flushIfCommitted dispatches all recorded tables strictly AFTER SQLite's
// commit has returned so waking subscribers always read the committed state.
func (s *sqliteConnState) flushIfCommitted() {
	s.mu.Lock()
	if !s.committed || len(s.pending) == 0 {
		if s.committed {
			s.committed = false
		}
		s.mu.Unlock()
		return
	}
	tables := make([]string, 0, len(s.pending))
	for t := range s.pending {
		tables = append(tables, t)
	}
	s.pending = nil
	s.committed = false
	hub := s.hub
	s.mu.Unlock()

	for _, table := range tables {
		hub.Notify(Notice{Table: table})
	}
}

type sqliteConnector struct {
	driver *sqlite.Driver
	dsn    string
	hub    Hub
	mu     sync.Mutex
	states map[any]*sqliteConnState
}

func newSQLiteConnector(dsn string, hub Hub) *sqliteConnector {
	c := &sqliteConnector{
		driver: &sqlite.Driver{},
		dsn:    dsn,
		hub:    hub,
		states: make(map[any]*sqliteConnState),
	}
	c.driver.RegisterConnectionHook(func(conn sqlite.ExecQuerierContext, _ string) error {
		hookable, ok := conn.(sqlite.HookRegisterer)
		if !ok {
			return nil
		}
		st := &sqliteConnState{hub: hub}
		c.mu.Lock()
		c.states[conn] = st
		c.mu.Unlock()

		hookable.RegisterPreUpdateHook(func(data sqlite.SQLitePreUpdateData) {
			st.record(data.TableName)
		})
		hookable.RegisterCommitHook(func() int32 {
			st.markCommitted()
			return 0
		})
		hookable.RegisterRollbackHook(func() {
			st.clear()
		})
		return nil
	})
	return c
}

func (c *sqliteConnector) Connect(_ context.Context) (driver.Conn, error) {
	conn, err := c.driver.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	st := c.states[conn]
	delete(c.states, conn)
	c.mu.Unlock()
	if st == nil {
		st = &sqliteConnState{hub: c.hub}
	}
	return &notifyingSQLiteConn{Conn: conn, state: st}, nil
}

func (c *sqliteConnector) Driver() driver.Driver {
	return c.driver
}

type notifyingSQLiteConn struct {
	driver.Conn
	state *sqliteConnState
}

func (c *notifyingSQLiteConn) Prepare(query string) (driver.Stmt, error) {
	stmt, err := c.Conn.Prepare(query)
	if err != nil {
		return nil, err
	}
	return &notifyingSQLiteStmt{Stmt: stmt, state: c.state}, nil
}

func (c *notifyingSQLiteConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if pc, ok := c.Conn.(driver.ConnPrepareContext); ok {
		stmt, err := pc.PrepareContext(ctx, query)
		if err != nil {
			return nil, err
		}
		return &notifyingSQLiteStmt{Stmt: stmt, state: c.state}, nil
	}
	return c.Prepare(query)
}

func (c *notifyingSQLiteConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if ec, ok := c.Conn.(driver.ExecerContext); ok {
		res, err := ec.ExecContext(ctx, query, args)
		if err == nil {
			c.state.flushIfCommitted()
		}
		return res, err
	}
	return nil, driver.ErrSkip
}

func (c *notifyingSQLiteConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if qc, ok := c.Conn.(driver.QueryerContext); ok {
		rows, err := qc.QueryContext(ctx, query, args)
		if err == nil {
			c.state.flushIfCommitted()
		}
		return rows, err
	}
	return nil, driver.ErrSkip
}

func (c *notifyingSQLiteConn) Begin() (driver.Tx, error) {
	//nolint:staticcheck // driver.Conn requires Begin alongside BeginTx.
	tx, err := c.Conn.Begin()
	if err != nil {
		return nil, err
	}
	return &notifyingSQLiteTx{Tx: tx, state: c.state}, nil
}

func (c *notifyingSQLiteConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if bt, ok := c.Conn.(driver.ConnBeginTx); ok {
		tx, err := bt.BeginTx(ctx, opts)
		if err != nil {
			return nil, err
		}
		return &notifyingSQLiteTx{Tx: tx, state: c.state}, nil
	}
	return c.Begin()
}

func (c *notifyingSQLiteConn) ResetSession(ctx context.Context) error {
	if rs, ok := c.Conn.(driver.SessionResetter); ok {
		return rs.ResetSession(ctx)
	}
	return nil
}

func (c *notifyingSQLiteConn) Ping(ctx context.Context) error {
	if p, ok := c.Conn.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

type notifyingSQLiteTx struct {
	driver.Tx
	state *sqliteConnState
}

func (t *notifyingSQLiteTx) Commit() error {
	err := t.Tx.Commit()
	if err != nil {
		t.state.clear()
		return err
	}
	t.state.flushIfCommitted()
	return nil
}

func (t *notifyingSQLiteTx) Rollback() error {
	err := t.Tx.Rollback()
	t.state.clear()
	return err
}

type notifyingSQLiteStmt struct {
	driver.Stmt
	state *sqliteConnState
}

func (s *notifyingSQLiteStmt) Exec(args []driver.Value) (driver.Result, error) {
	//nolint:staticcheck // driver.Stmt requires Exec alongside ExecContext.
	res, err := s.Stmt.Exec(args)
	if err == nil {
		s.state.flushIfCommitted()
	}
	return res, err
}

func (s *notifyingSQLiteStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if ec, ok := s.Stmt.(driver.StmtExecContext); ok {
		res, err := ec.ExecContext(ctx, args)
		if err == nil {
			s.state.flushIfCommitted()
		}
		return res, err
	}
	vals := make([]driver.Value, len(args))
	for i, a := range args {
		vals[i] = a.Value
	}
	return s.Exec(vals)
}

func (s *notifyingSQLiteStmt) Query(args []driver.Value) (driver.Rows, error) {
	//nolint:staticcheck // driver.Stmt requires Query alongside QueryContext.
	rows, err := s.Stmt.Query(args)
	if err == nil {
		s.state.flushIfCommitted()
	}
	return rows, err
}

func (s *notifyingSQLiteStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if qc, ok := s.Stmt.(driver.StmtQueryContext); ok {
		rows, err := qc.QueryContext(ctx, args)
		if err == nil {
			s.state.flushIfCommitted()
		}
		return rows, err
	}
	vals := make([]driver.Value, len(args))
	for i, a := range args {
		vals[i] = a.Value
	}
	return s.Query(vals)
}

// OpenSQLite opens the SQLite file at path with sqlitefile.DSN and attaches an
// in-process SQLite commit hook that fans committed table writes into hub (#696).
// Existing files are required (matching sqlitefile.OpenFile).
func OpenSQLite(path string, hub Hub) (*sql.DB, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("the SQLite file: %w", err)
	}
	return OpenSQLiteDSN(sqlitefile.DSN(path), hub)
}

// OpenSQLiteDatabase opens the SQLite file named by db (a sqlite:<path> URL)
// and wires in-process subscription notifications into hub (#696).
func OpenSQLiteDatabase(db stackconfig.Database, hub Hub) (*sql.DB, error) {
	if db.CloudSQL != nil {
		return nil, errors.New("the database is a Cloud SQL instance, and its DB service lists sqlite first, so the API's database is a SQLite file")
	}
	path, err := sqlitefile.Path(db.URL)
	if err != nil {
		return nil, err
	}
	return OpenSQLite(path, hub)
}

// OpenSQLiteDSN opens a SQLite *sql.DB from dsn using a private modernc.org/sqlite
// driver that notifies hub strictly after every committed INSERT, UPDATE, or
// DELETE (#696).
func OpenSQLiteDSN(dsn string, hub Hub) (*sql.DB, error) {
	if hub == nil {
		return nil, errors.New("subscribe: hub is nil")
	}
	db := sql.OpenDB(newSQLiteConnector(dsn, hub))
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open sqlite %s: %w", dsn, err)
	}
	return db, nil
}
