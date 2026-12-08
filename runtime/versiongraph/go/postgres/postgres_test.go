package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/parable-work/superschematic/runtime/versiongraph/go/internal/testdb"
	"github.com/parable-work/superschematic/runtime/versiongraph/go/postgres"
	"github.com/parable-work/superschematic/runtime/versiongraph/go/storage"
)

var fixtureDir = filepath.Join("..", "..", "testdata", "fixture")

func readDescriptor(t *testing.T) json.RawMessage {
	t.Helper()
	descriptor, err := os.ReadFile(filepath.Join(fixtureDir, "recipe.json"))
	if err != nil {
		t.Fatal(err)
	}
	return descriptor
}

// TestNew: the adapter takes the fixture's descriptor and refuses one that
// leaves out what it builds statements from: a graph table, a kind's root
// column, or a role column the kind's columns do not declare. It refuses a
// descriptor of version 2 too.
func TestNew(t *testing.T) {
	kind := func(d map[string]any) map[string]any { return d["kinds"].([]any)[0].(map[string]any) }
	for _, c := range []struct {
		name   string
		edit   func(d map[string]any)
		refuse string
	}{
		{"the fixture's descriptor", func(map[string]any) {}, ""},
		{"an empty refTable", func(d map[string]any) { d["refTable"] = "" }, "refTable is empty"},
		{"an empty commitTable", func(d map[string]any) { d["commitTable"] = "" }, "commitTable is empty"},
		{"an empty patchTable", func(d map[string]any) { d["patchTable"] = "" }, "patchTable is empty"},
		{"an empty releaseTable", func(d map[string]any) { d["releaseTable"] = "" }, "releaseTable is empty"},
		{"an empty snapshotTable", func(d map[string]any) { d["snapshotTable"] = "" }, "snapshotTable is empty"},
		{"a kind without a root column", func(d map[string]any) { delete(kind(d), "root") }, "has no root"},
		{"a role column missing from the kind's columns", func(d map[string]any) {
			delete(kind(d)["columns"].(map[string]any), "_version")
		}, `version column "_version" is not in its columns`},
		{"a descriptor of version 2", func(d map[string]any) { d["version"] = 2 }, "reads version 3"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var descriptor map[string]any
			if err := json.Unmarshal(readDescriptor(t), &descriptor); err != nil {
				t.Fatal(err)
			}
			c.edit(descriptor)
			_, err := postgres.New(mustJSON(t, descriptor), postgres.Options{})
			switch {
			case c.refuse == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case c.refuse != "" && (err == nil || !strings.Contains(err.Error(), c.refuse)):
				t.Fatalf("New = %v, want it refused with %q", err, c.refuse)
			}
		})
	}
}

// TestUpsertRowRefusesMoreColumnsThanATable: a row with more members than a
// Postgres table has columns is refused before any statement runs.
func TestUpsertRowRefusesMoreColumnsThanATable(t *testing.T) {
	members := map[string]int{}
	for i := 0; i <= 1600; i++ {
		members[fmt.Sprintf("c%d", i)] = i
	}
	s := adapter(t).Storage(noStatements{t})
	err := s.Transact(context.Background(), func(ctx context.Context, tx storage.Tx) error {
		_, err := tx.UpsertRow(ctx, "step", storage.RowWrite{Ref: "1", Root: "1", Row: mustJSON(t, members), Actor: "2"})
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "at most 1600") {
		t.Fatalf("a row of %d members: %v, want it refused", len(members), err)
	}
}

// noStatements is a Client whose transactions fail the test on any
// statement.
type noStatements struct{ t *testing.T }

func (c noStatements) Transact(ctx context.Context, fn func(ctx context.Context, conn postgres.Conn) error) error {
	return fn(ctx, c)
}

func (c noStatements) Query(_ context.Context, sql string, _ []any, _ func(scan func(dest ...any) error) error) error {
	c.t.Fatalf("ran %s", sql)
	return nil
}

func (c noStatements) Exec(_ context.Context, sql string, _ ...any) (int64, error) {
	c.t.Fatalf("ran %s", sql)
	return 0, nil
}

// databaseURL is the Postgres the tests run against. The test skips without
// it.
func databaseURL(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL to run the Postgres adapter against Postgres")
	}
	return dsn
}

// connect opens a connection whose search path is a schema of its own that
// holds the fixture's DDL, and returns a second connection to the same
// schema.
func connect(t *testing.T) (*pgx.Conn, *pgx.Conn) {
	t.Helper()
	return connectTo(t, databaseURL(t))
}

// connectTo is connect in the database dsn names.
func connectTo(t *testing.T, dsn string) (*pgx.Conn, *pgx.Conn) {
	t.Helper()
	ctx := context.Background()
	createSQL, err := os.ReadFile(filepath.Join(fixtureDir, "create.sql"))
	if err != nil {
		t.Fatal(err)
	}
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	// The fixture's DDL creates pgcrypto if it is missing. An extension's
	// name is unique in the database, so create it once in public, where
	// every schema's search path finds it, before test packages running in
	// parallel each try to create it in their own schema.
	if _, err := admin.Exec(ctx, "CREATE EXTENSION IF NOT EXISTS pgcrypto SCHEMA public"); err != nil && !isUniqueViolation(err) {
		t.Fatalf("create pgcrypto: %v", err)
	}
	schema := fmt.Sprintf("vg_adapter_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	open := func() *pgx.Conn {
		config, err := pgx.ParseConfig(dsn)
		if err != nil {
			t.Fatal(err)
		}
		config.RuntimeParams["search_path"] = schema + ",public"
		conn, err := pgx.ConnectConfig(ctx, config)
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close(context.Background()) })
		return conn
	}
	first := open()
	if _, err := first.Exec(ctx, string(createSQL)); err != nil {
		t.Fatalf("apply the fixture's DDL: %v", err)
	}
	return first, open()
}

func adapter(t *testing.T) *postgres.Adapter {
	t.Helper()
	a, err := postgres.New(readDescriptor(t), postgres.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// TestPruneKeepsPinnedImages: a prune past every image's retention deletes
// the superseded image no commit pins and keeps the pinned one, and a kind
// declared without retentionDays has no prune function and prunes nothing.
func TestPruneKeepsPinnedImages(t *testing.T) {
	conn, _ := connect(t)
	ctx := context.Background()
	s := adapter(t).Storage(postgres.Pgx(conn))
	if _, err := conn.Exec(ctx, "INSERT INTO recipe (id, title, created_by) VALUES ('00000000-0000-0000-0000-000000000001', 'Bread', '00000000-0000-0000-0000-000000000002')"); err != nil {
		t.Fatal(err)
	}
	const actor = "2"
	var ref storage.Ref
	var pinned json.RawMessage
	err := s.Transact(ctx, func(ctx context.Context, tx storage.Tx) error {
		var err error
		if ref, err = tx.CreateRef(ctx, storage.NewRef{Root: "1", Name: "main", Actor: actor}); err != nil {
			return err
		}
		for _, instruction := range []string{"Mix", "Mix well", "Mix gently"} {
			row := json.RawMessage(`{"entity_key": "Mix", "position": 1, "instruction": "` + instruction + `", "timings": {}}`)
			stored, err := tx.UpsertRow(ctx, "step", storage.RowWrite{Ref: ref.ID, Root: ref.Root, Row: row, Actor: actor})
			if err != nil {
				return err
			}
			if instruction == "Mix well" {
				pinned = stored
			}
		}
		if _, err := tx.UpsertRow(ctx, "cover", storage.RowWrite{Ref: ref.ID, Root: ref.Root, Row: json.RawMessage(`{"photo_url": "a.jpg"}`), Actor: actor}); err != nil {
			return err
		}
		var row struct {
			ID      string `json:"id"`
			Version int64  `json:"_version"`
		}
		if err := json.Unmarshal(pinned, &row); err != nil {
			return err
		}
		commit, err := tx.InsertCommit(ctx, storage.NewCommit{Root: ref.Root, Ref: ref.ID, ContentHash: "h", Actor: actor})
		if err != nil {
			return err
		}
		return tx.InsertPatches(ctx, commit.ID, []storage.Patch{{Kind: "step", EntityKey: "Mix", EntityID: row.ID, EntityVersion: row.Version, Operation: "ADD"}})
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"step_history", "cover_history"} {
		if _, err := conn.Exec(ctx, "UPDATE "+table+" SET recorded_at = now() - interval '400 days'"); err != nil {
			t.Fatal(err)
		}
	}
	var stepsPruned, coversPruned int64
	err = s.Transact(ctx, func(ctx context.Context, tx storage.Tx) error {
		var err error
		if stepsPruned, err = tx.Prune(ctx, "step", 365, 0); err != nil {
			return err
		}
		coversPruned, err = tx.Prune(ctx, "cover", 365, 0)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if stepsPruned != 1 || coversPruned != 0 {
		t.Fatalf("pruned %d step and %d cover images, want the unpinned superseded step image alone", stepsPruned, coversPruned)
	}
	var instructions []string
	rows, err := conn.Query(ctx, "SELECT data->>'instruction' FROM step_history ORDER BY _version")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var instruction string
		if err := rows.Scan(&instruction); err != nil {
			t.Fatal(err)
		}
		instructions = append(instructions, instruction)
	}
	rows.Close()
	if strings.Join(instructions, ",") != "Mix well,Mix gently" {
		t.Fatalf("history keeps %q, want the pinned image and the latest", instructions)
	}
}

// TestSweepLockIsHeldByOneTransaction: while one transaction holds the
// graph's sweep lock, another does not get it and does not wait; once the
// first ends, the lock is free. It runs in a database of its own (package
// testdb), where no other test's lock or sweep reaches it.
func TestSweepLockIsHeldByOneTransaction(t *testing.T) {
	first, second := connectTo(t, testdb.New(t, databaseURL(t)))
	ctx := context.Background()
	a := adapter(t)
	holder, other := a.Storage(postgres.Pgx(first)), a.Storage(postgres.Pgx(second))
	take := func(s storage.Storage) bool {
		var locked bool
		if err := s.Transact(ctx, func(ctx context.Context, tx storage.Tx) error {
			var err error
			locked, err = tx.SweepLock(ctx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return locked
	}
	err := holder.Transact(ctx, func(ctx context.Context, tx storage.Tx) error {
		locked, err := tx.SweepLock(ctx)
		if err != nil {
			return err
		}
		if !locked {
			t.Error("the first transaction did not get a free sweep lock")
		}
		if take(other) {
			t.Error("a second transaction got the sweep lock the first holds")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !take(other) {
		t.Fatal("the sweep lock stayed held after its transaction ended")
	}
}

// TestPgxOverAnOpenTransaction: bound to a transaction the caller holds,
// the adapter's transaction is a savepoint inside it, so what it writes
// rolls back with the caller's transaction.
func TestPgxOverAnOpenTransaction(t *testing.T) {
	conn, _ := connect(t)
	ctx := context.Background()
	if _, err := conn.Exec(ctx, "INSERT INTO recipe (id, title, created_by) VALUES ('00000000-0000-0000-0000-000000000001', 'Bread', '00000000-0000-0000-0000-000000000002')"); err != nil {
		t.Fatal(err)
	}
	outer, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s := adapter(t).Storage(postgres.Pgx(outer))
	if err := s.Transact(ctx, func(ctx context.Context, tx storage.Tx) error {
		_, err := tx.CreateRef(ctx, storage.NewRef{Root: "1", Name: "main", Actor: "2"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var inside int
	if err := outer.QueryRow(ctx, "SELECT count(*) FROM recipe_ref").Scan(&inside); err != nil || inside != 1 {
		t.Fatalf("the caller's transaction sees %d refs (%v), want the one the adapter wrote", inside, err)
	}
	if err := outer.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	var after int
	if err := conn.QueryRow(ctx, "SELECT count(*) FROM recipe_ref").Scan(&after); err != nil || after != 0 {
		t.Fatalf("%d refs after the caller rolled back (%v), want none", after, err)
	}
}

// newRef writes the Bread root and a primary line of it, and returns the
// ref.
func newRef(t *testing.T, conn *pgx.Conn, s storage.Storage) storage.Ref {
	t.Helper()
	ctx := context.Background()
	if _, err := conn.Exec(ctx, "INSERT INTO recipe (id, title, created_by) VALUES ('00000000-0000-0000-0000-000000000001', 'Bread', '00000000-0000-0000-0000-000000000002')"); err != nil {
		t.Fatal(err)
	}
	var ref storage.Ref
	if err := s.Transact(ctx, func(ctx context.Context, tx storage.Tx) error {
		var err error
		ref, err = tx.CreateRef(ctx, storage.NewRef{Root: "1", Name: "main", Actor: "2"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return ref
}

// TestLockRefWaitsForTheHolder: while one transaction holds a ref's lock,
// another transaction's LockRef of it waits (here past its lock_timeout,
// with lock_not_available) while ReadRef does not, and once the first ends
// the lock is free.
func TestLockRefWaitsForTheHolder(t *testing.T) {
	first, second := connect(t)
	ctx := context.Background()
	a := adapter(t)
	holder, other := a.Storage(postgres.Pgx(first)), a.Storage(postgres.Pgx(second))
	ref := newRef(t, first, holder)
	if _, err := second.Exec(ctx, "SET lock_timeout = '200ms'"); err != nil {
		t.Fatal(err)
	}
	lock := func() error {
		return other.Transact(ctx, func(ctx context.Context, tx storage.Tx) error {
			_, err := tx.LockRef(ctx, ref.ID)
			return err
		})
	}
	err := holder.Transact(ctx, func(ctx context.Context, tx storage.Tx) error {
		if _, err := tx.LockRef(ctx, ref.ID); err != nil {
			return err
		}
		var pgErr *pgconn.PgError
		if err := lock(); !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
			t.Errorf("a second transaction's LockRef = %v, want it to wait for the holder past its lock_timeout (55P03)", err)
		}
		if err := other.Transact(ctx, func(ctx context.Context, tx storage.Tx) error {
			_, err := tx.ReadRef(ctx, ref.ID)
			return err
		}); err != nil {
			t.Errorf("a second transaction's ReadRef = %v, want the ref without waiting", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := lock(); err != nil {
		t.Fatalf("LockRef after the holder ended = %v, want the ref", err)
	}
}

// TestUpdateRefFencesItsVersion: UpdateRef at the ref's version moves it to
// the next version, and UpdateRef at the version it had before is
// ErrVersionConflict and changes nothing.
func TestUpdateRefFencesItsVersion(t *testing.T) {
	conn, _ := connect(t)
	ctx := context.Background()
	s := adapter(t).Storage(postgres.Pgx(conn))
	ref := newRef(t, conn, s)
	err := s.Transact(ctx, func(ctx context.Context, tx storage.Tx) error {
		moved, err := tx.UpdateRef(ctx, storage.RefUpdate{ID: ref.ID, Version: ref.Version, Actor: "2"})
		if err != nil {
			return err
		}
		if moved.Version != ref.Version+1 {
			t.Errorf("UpdateRef moved the ref to version %d, want %d", moved.Version, ref.Version+1)
		}
		if _, err := tx.UpdateRef(ctx, storage.RefUpdate{ID: ref.ID, Version: ref.Version, Seal: true, Actor: "2"}); !errors.Is(err, storage.ErrVersionConflict) {
			t.Errorf("UpdateRef at the stale version %d = %v, want ErrVersionConflict", ref.Version, err)
		}
		now, err := tx.ReadRef(ctx, ref.ID)
		if err != nil {
			return err
		}
		if now.Version != moved.Version || now.Sealed {
			t.Errorf("after the stale UpdateRef the ref is at version %d, sealed %t; want version %d, not sealed", now.Version, now.Sealed, moved.Version)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestDiscardRefRefusesADiscardedRef: DiscardRef of a ref already discarded,
// even at its current version, is ErrVersionConflict and keeps who
// discarded it first.
func TestDiscardRefRefusesADiscardedRef(t *testing.T) {
	conn, _ := connect(t)
	ctx := context.Background()
	s := adapter(t).Storage(postgres.Pgx(conn))
	ref := newRef(t, conn, s)
	err := s.Transact(ctx, func(ctx context.Context, tx storage.Tx) error {
		if err := tx.DiscardRef(ctx, ref.ID, ref.Version, "2"); err != nil {
			return err
		}
		discarded, err := tx.ReadRef(ctx, ref.ID)
		if err != nil {
			return err
		}
		if !discarded.Discarded {
			t.Error("DiscardRef left the ref live")
		}
		if err := tx.DiscardRef(ctx, ref.ID, discarded.Version, "3"); !errors.Is(err, storage.ErrVersionConflict) {
			t.Errorf("DiscardRef of a discarded ref at its version %d = %v, want ErrVersionConflict", discarded.Version, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var by string
	if err := conn.QueryRow(ctx, "SELECT deleted_by::text FROM recipe_ref").Scan(&by); err != nil || by != "00000000-0000-0000-0000-000000000002" {
		t.Fatalf("the ref's deleted_by is %q (%v), want the first discard's actor", by, err)
	}
}

// TestWriteTimes: a row write that names a time (storage.RowWrite.At) holds
// it as the row's updated_at, and as its created_at when the write creates
// the ref's row of the entity, while an update keeps the created_at; its
// history image is recorded at the transaction's time either way. A kind
// without the columns keeps no time, and its statement takes no time
// parameter, which Postgres could not type. A commit write that names a time
// (storage.NewCommit.CreatedAt) is written and returned at it. A write that
// names none is at now().
func TestWriteTimes(t *testing.T) {
	conn, _ := connect(t)
	ctx := context.Background()
	s := adapter(t).Storage(postgres.Pgx(conn))
	ref := newRef(t, conn, s)
	const (
		actor  = "2"
		first  = "2002-03-04T05:06:07.123456Z"
		second = "2003-04-05T06:07:08Z"
	)
	started := time.Now().Add(-time.Hour)
	write := func(kind, row string, tombstone bool, at string) json.RawMessage {
		t.Helper()
		var stored json.RawMessage
		if err := s.Transact(ctx, func(ctx context.Context, tx storage.Tx) error {
			var err error
			stored, err = tx.UpsertRow(ctx, kind, storage.RowWrite{Ref: ref.ID, Root: ref.Root, Row: json.RawMessage(row), Tombstone: tombstone, Actor: actor, At: at})
			return err
		}); err != nil {
			t.Fatalf("write a %s row at %q: %v", kind, at, err)
		}
		return stored
	}
	times := func(row json.RawMessage) (created, updated string) {
		t.Helper()
		var members struct {
			CreatedAt string `json:"created_at"`
			UpdatedAt string `json:"updated_at"`
		}
		if err := json.Unmarshal(row, &members); err != nil {
			t.Fatal(err)
		}
		return members.CreatedAt, members.UpdatedAt
	}
	// clocked reports whether a canonical dateTime is a time of this test's
	// run: one now() gave.
	clocked := func(text string) bool {
		at, err := time.Parse(time.RFC3339Nano, text)
		return err == nil && at.After(started) && at.Before(time.Now().Add(time.Hour))
	}
	const mix = `{"entity_key": "Mix", "position": 1, "instruction": "Mix", "timings": {}`

	// The write that creates the ref's row holds the time in both columns,
	// whatever the row itself says of them.
	if created, updated := times(write("step", mix+`, "created_at": "1999-01-01T00:00:00Z", "updated_at": "1999-01-01T00:00:00Z"}`, false, first)); created != first || updated != first {
		t.Fatalf("a row created at %s holds created_at %s and updated_at %s", first, created, updated)
	}
	// An update keeps the created_at, a tombstone's too.
	if created, updated := times(write("step", mix+`}`, false, second)); created != first || updated != second {
		t.Fatalf("a row updated at %s holds created_at %s and updated_at %s, want %s and %s", second, created, updated, first, second)
	}
	if created, updated := times(write("step", mix+`}`, true, first)); created != first || updated != first {
		t.Fatalf("a tombstone written at %s holds created_at %s and updated_at %s", first, created, updated)
	}
	// A write that names no time is at now().
	if created, updated := times(write("step", mix+`}`, false, "")); created != first || !clocked(updated) {
		t.Fatalf("an update that names no time holds created_at %s and updated_at %s, want %s and the transaction's time", created, updated, first)
	}
	if created, updated := times(write("step", `{"entity_key": "Rest", "position": 2, "instruction": "Rest", "timings": {}}`, false, "")); !clocked(created) || created != updated {
		t.Fatalf("a row created with no time holds created_at %s and updated_at %s, want the transaction's time in both", created, updated)
	}
	// The times at either end of what an engine hands the adapter.
	for _, at := range []string{"1684-07-28T00:12:25.259009Z", "2255-06-05T23:47:34.740991Z"} {
		if created, updated := times(write("step", `{"position": 3, "instruction": "Wait", "timings": {}}`, false, at)); created != at || updated != at {
			t.Fatalf("a row created at %s holds created_at %s and updated_at %s", at, created, updated)
		}
	}
	// Every image is recorded at the transaction's time.
	var images, old int
	if err := conn.QueryRow(ctx, "SELECT count(*), count(*) FILTER (WHERE recorded_at < now() - interval '1 hour') FROM step_history").Scan(&images, &old); err != nil {
		t.Fatal(err)
	}
	if images != 7 || old != 0 {
		t.Fatalf("%d images, %d of them recorded at a write's own time; want 7 and none", images, old)
	}

	// A kind without the columns keeps no time, with or without one named.
	for _, at := range []string{first, ""} {
		var members map[string]json.RawMessage
		if err := json.Unmarshal(write("utensil", `{"entity_key": "Pot", "name": "pot"}`, false, at), &members); err != nil {
			t.Fatal(err)
		}
		if _, has := members["updated_at"]; has || string(members["name"]) != `"pot"` {
			t.Fatalf("a utensil row written at %q is %v", at, members)
		}
	}

	// A commit that names its time is written at it and reads back at it;
	// one that names none takes now().
	commit := func(createdAt string) storage.Commit {
		t.Helper()
		var written, read storage.Commit
		if err := s.Transact(ctx, func(ctx context.Context, tx storage.Tx) error {
			var err error
			if written, err = tx.InsertCommit(ctx, storage.NewCommit{Root: ref.Root, Ref: ref.ID, ContentHash: "h", Actor: actor, CreatedAt: createdAt}); err != nil {
				return err
			}
			read, err = tx.ReadCommit(ctx, written.ID)
			return err
		}); err != nil {
			t.Fatalf("write a commit at %q: %v", createdAt, err)
		}
		if read.CreatedAt != written.CreatedAt {
			t.Fatalf("a commit written at %q is at %s and reads back at %s", createdAt, written.CreatedAt, read.CreatedAt)
		}
		return written
	}
	for _, at := range []string{first, second, "1684-07-28T00:12:25.259009Z", "2255-06-05T23:47:34.740991Z"} {
		if got := commit(at).CreatedAt; got != at {
			t.Fatalf("a commit written at %s is at %s", at, got)
		}
	}
	if got := commit("").CreatedAt; !clocked(got) {
		t.Fatalf("a commit that names no time is at %s, want the transaction's time", got)
	}
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// isUniqueViolation reports whether err is Postgres's unique_violation: a
// concurrent CREATE EXTENSION that another session won.
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
