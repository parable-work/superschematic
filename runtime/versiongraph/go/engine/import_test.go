package engine_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/parable-work/superschematic/runtime/versiongraph/go/engine"
	"github.com/parable-work/superschematic/runtime/versiongraph/go/sqlite"
	"github.com/parable-work/superschematic/runtime/versiongraph/go/storage"
)

// The import permission of the engines these tests build, and the clock of
// their storage and of the engines: a write that names no time is at it.
const (
	importPermission = "recipes.import"
	importNow        = int64(1_800_000_000_000_000)
	importNowText    = "2027-01-15T08:00:00Z"
)

// held are the permissions of a caller who may name a time.
var held = []string{importPermission}

// errTransaction is what counting's transactions fail with.
var errTransaction = errors.New("the engine opened a transaction")

// counting is a storage that counts the transactions an engine opens and
// fails each: a write refused before its transaction never reaches it.
type counting struct {
	opened int
}

func (c *counting) Transact(context.Context, func(ctx context.Context, tx storage.Tx) error) error {
	c.opened++
	return errTransaction
}

// importEngine is an engine of the fixture's graph over s at opts, at the
// fixture's schema epoch and snapshot interval, whose clock is importNow
// unless opts names one.
func importEngine(t *testing.T, s storage.Storage, opts engine.Options) *engine.Engine {
	t.Helper()
	opts.SchemaEpoch, opts.SnapshotEvery = fixtureSchemaEpoch, fixtureSnapshotEvery
	if opts.Clock == nil {
		opts.Clock = func() int64 { return importNow }
	}
	eng, err := engine.New(mustReadFixture(t), s, opts)
	if err != nil {
		t.Fatal(err)
	}
	return eng
}

// mixEdits upserts the step Mix with an instruction.
func mixEdits(instruction string) engine.Edits {
	return stepEdits("Mix", instruction)
}

// stepEdits upserts one step.
func stepEdits(key, instruction string) engine.Edits {
	row := fmt.Sprintf(`{"entity_key": %q, "position": 1, "instruction": %q, "timings": {}}`, key, instruction)
	return engine.Edits{"step": {Upsert: []json.RawMessage{json.RawMessage(row)}}}
}

// writes runs a save, a commit and a merge that each name the time and the
// permissions, on refs no storage is asked for, and returns their errors
// once all three have run.
func writes(eng *engine.Engine, actor, at string, permissions []string) []error {
	ctx := context.Background()
	_, save := eng.SaveWith(ctx, actor, "Draft", 1, mixEdits("Mix"), engine.SaveOptions{At: at, Permissions: permissions})
	_, commit := eng.Commit(ctx, actor, "Draft", 1, engine.CommitOptions{At: at, Permissions: permissions})
	_, merge := eng.Merge(ctx, actor, "Draft", "Main", 1, nil, engine.CommitOptions{At: at, Permissions: permissions})
	return []error{save, commit, merge}
}

// TestImportErrorCodes: the two errors have their codes, wrapped or not.
func TestImportErrorCodes(t *testing.T) {
	for _, c := range []struct {
		err  error
		code string
	}{
		{engine.ErrImportForbidden, "import_forbidden"},
		{fmt.Errorf("save: %w", engine.ErrImportForbidden), "import_forbidden"},
		{engine.ErrInvalidTime, "invalid_time"},
		{fmt.Errorf("commit: %w", engine.ErrInvalidTime), "invalid_time"},
	} {
		if got := engine.ErrorCode(c.err); got != c.code {
			t.Errorf("ErrorCode(%v) = %q, want %q", c.err, got, c.code)
		}
	}
}

// TestImportPermissionCovers: a permission covers the import permission
// when it is equal or a dotted parent of it, the rule the HTTP runtime
// holds a route's permissions to. A write whose permissions cover it goes
// on to its transaction; any other is import_forbidden before it.
func TestImportPermissionCovers(t *testing.T) {
	for _, c := range []struct {
		required    string
		permissions []string
		covered     bool
	}{
		{"recipes.import", []string{"recipes.import"}, true},
		{"recipes.import", []string{"recipes"}, true},
		{"recipes.import", []string{"kitchen", "recipesx", "recipes"}, true},
		{"recipes.import", nil, false},
		{"recipes.import", []string{}, false},
		{"recipes.import", []string{"recipesx"}, false},
		{"recipes.import", []string{"recipe"}, false},
		{"recipes.import", []string{"recipes."}, false},
		{"recipes.import", []string{"recipes.imp"}, false},
		{"recipes.import", []string{"recipes.importx"}, false},
		{"recipes.import", []string{"recipes.import.steps"}, false},
		{"recipes.import", []string{"import"}, false},
		{"recipes.import", []string{".import"}, false},
		{"recipes.import", []string{""}, false},
		{"recipes.import", []string{"*"}, false},
		{"recipes.import", []string{"Recipes.import"}, false},
		{"recipes.import", []string{" recipes.import"}, false},
		{"a.b.c", []string{"a"}, true},
		{"a.b.c", []string{"a.b"}, true},
		{"a.b.c", []string{"a.b.c"}, true},
		{"a.b.c", []string{"a.b.c.d"}, false},
		{"a.b.c", []string{"b.c"}, false},
		{"a.b.c", []string{"a.c"}, false},
		{"import", []string{"import"}, true},
		{"import", []string{"imp"}, false},
		{"import", []string{""}, false},
	} {
		s := &counting{}
		eng := importEngine(t, s, engine.Options{ImportPermission: c.required})
		for i, err := range writes(eng, defaultActor, "2001-02-03T04:05:06Z", c.permissions) {
			switch {
			case c.covered && (!errors.Is(err, errTransaction) || s.opened != 3):
				t.Errorf("%q held against %q: write %d = %v after %d transactions, want it to reach its transaction", c.permissions, c.required, i, err, s.opened)
			case !c.covered && (engine.ErrorCode(err) != "import_forbidden" || s.opened != 0):
				t.Errorf("%q held against %q: write %d = %v after %d transactions, want import_forbidden before any", c.permissions, c.required, i, err, s.opened)
			}
		}
	}
}

// TestNoImportPermissionTakesNoTime: an engine with no import permission
// takes no time whatever permissions are passed, the empty name included,
// and before it reads the time; without a time the same writes run, and
// their permissions are not read.
func TestNoImportPermissionTakesNoTime(t *testing.T) {
	s := &counting{}
	eng := importEngine(t, s, engine.Options{})
	for _, permissions := range [][]string{nil, {}, {""}, {importPermission}, {"recipes"}, {"", importPermission}} {
		for _, at := range []string{"2001-02-03T04:05:06Z", "not a time", "2999-01-01T00:00:00Z"} {
			for i, err := range writes(eng, defaultActor, at, permissions) {
				if engine.ErrorCode(err) != "import_forbidden" {
					t.Errorf("write %d at %q holding %q = %v, want import_forbidden", i, at, permissions, err)
				}
			}
		}
	}
	if s.opened != 0 {
		t.Fatalf("the refused writes opened %d transactions, want none", s.opened)
	}
	for i, err := range writes(eng, defaultActor, "", []string{"", importPermission}) {
		if !errors.Is(err, errTransaction) || s.opened != 3 {
			t.Errorf("write %d with no time = %v after %d transactions, want it to reach its transaction", i, err, s.opened)
		}
	}
}

// TestImportTimeIsHeldBeforeTheTransaction: a time is held to the
// permission first, then read, then held to the range and to the clock, all
// before a transaction begins and after the write's actor: a refusal opens
// none. A time the rules take, whatever its offset and with digits past the
// microsecond, reaches the transaction, and so does a write with no time.
func TestImportTimeIsHeldBeforeTheTransaction(t *testing.T) {
	s := &counting{}
	eng := importEngine(t, s, engine.Options{ImportPermission: importPermission})
	for _, c := range []struct {
		at          string
		permissions []string
		code        string
	}{
		{"2001-02-03T04:05:06Z", nil, "import_forbidden"},
		{"not a time", []string{"recipesx"}, "import_forbidden"},
		{"2999-01-01T00:00:00Z", []string{}, "import_forbidden"},
		{"not a time", held, "invalid_time"},
		{"2001-02-03T04:05:06", held, "invalid_time"},
		{"2001-02-03", held, "invalid_time"},
		{"2001-02-03 04:05", held, "invalid_time"},
		{"2001-02-30T04:05:06Z", held, "invalid_time"},
		{"2001-02-03T24:00:00Z", held, "invalid_time"},
		{"2001-02-03T04:05:06+24:00", held, "invalid_time"},
		{"2001-02-03t04:05:06z", held, "invalid_time"},
		{" 2001-02-03T04:05:06Z", held, "invalid_time"},
		{"2001-02-03T04:05:06Z ", held, "invalid_time"},
		{"981173106", held, "invalid_time"},
		{"2999-01-01T00:00:00Z", held, "invalid_time"},
		{"2027-01-15T08:00:00.000001Z", held, "invalid_time"},
		{"1600-01-01T00:00:00Z", held, "invalid_time"},
		{"1684-07-28T00:12:25.259008Z", held, "invalid_time"},
		{"1684-07-28T00:12:25.2590089Z", held, "invalid_time"},
		{"0000-01-01T00:00:00Z", held, "invalid_time"},
		{"9999-12-31T23:59:59Z", held, "invalid_time"},
	} {
		for i, err := range writes(eng, defaultActor, c.at, c.permissions) {
			if got := engine.ErrorCode(err); got != c.code {
				t.Errorf("write %d at %q holding %q = %q (%v), want %s", i, c.at, c.permissions, got, err, c.code)
			}
		}
	}
	if s.opened != 0 {
		t.Fatalf("the refused writes opened %d transactions, want none", s.opened)
	}
	// A write with no actor is refused as one first.
	for i, err := range writes(eng, "", "not a time", nil) {
		if engine.ErrorCode(err) != "no_actor" {
			t.Errorf("write %d with no actor = %v, want no_actor", i, err)
		}
	}
	if s.opened != 0 {
		t.Fatalf("the writes with no actor opened %d transactions, want none", s.opened)
	}
	for _, at := range []string{
		"2001-02-03T04:05:06Z",
		"2002-03-04T07:06:07.123456+02:00",
		"2002-03-04T07:06:07.123456789-11:30",
		"2002-03-04 05:06:07+00",
		"1684-07-28T00:12:25.259009Z",
		"1684-07-28T00:12:25.2590099Z",
		importNowText,
		"2027-01-15T08:00:00.0000009Z",
		"2027-01-15T10:00:00+02:00",
		"",
	} {
		before := s.opened
		for i, err := range writes(eng, defaultActor, at, held) {
			if !errors.Is(err, errTransaction) || s.opened != before+3 {
				t.Errorf("write %d at %q = %v, want it to reach its transaction", i, at, err)
			}
		}
	}
}

// TestImportClock: a time at the engine's clock is taken and one a
// microsecond after it is refused, the clock is read at each write, the
// latest time any clock takes is 2^53 - 1 microseconds past the Unix epoch,
// and an engine with no clock of its own reads the system clock.
func TestImportClock(t *testing.T) {
	taken := func(eng *engine.Engine, at string) bool {
		t.Helper()
		_, err := eng.SaveWith(context.Background(), defaultActor, "Draft", 1, mixEdits("Mix"), engine.SaveOptions{At: at, Permissions: held})
		if !errors.Is(err, errTransaction) && engine.ErrorCode(err) != "invalid_time" {
			t.Fatalf("a save at %q = %v, want it taken or invalid_time", at, err)
		}
		return errors.Is(err, errTransaction)
	}
	now := importNow
	eng := importEngine(t, &counting{}, engine.Options{ImportPermission: importPermission, Clock: func() int64 { return now }})
	if !taken(eng, importNowText) || taken(eng, "2027-01-15T08:00:00.000001Z") {
		t.Fatal("a time at the clock is refused, or one a microsecond after it taken")
	}
	now++
	if !taken(eng, "2027-01-15T08:00:00.000001Z") || taken(eng, "2027-01-15T08:00:00.000002Z") {
		t.Fatal("the engine did not read its clock at the write")
	}
	now = math.MaxInt64
	if !taken(eng, "2255-06-05T23:47:34.740991Z") || taken(eng, "2255-06-05T23:47:34.740992Z") || taken(eng, "9999-12-31T23:59:59.999999Z") {
		t.Fatal("the latest time taken is not 2^53 - 1 microseconds past the Unix epoch")
	}

	system, err := engine.New(mustReadFixture(t), &counting{}, engine.Options{ImportPermission: importPermission})
	if err != nil {
		t.Fatal(err)
	}
	past, future := time.Now().Add(-time.Minute), time.Now().Add(time.Hour)
	if !taken(system, past.UTC().Format(time.RFC3339Nano)) || taken(system, future.UTC().Format(time.RFC3339Nano)) {
		t.Fatal("an engine with no clock of its own did not hold a time to the system clock")
	}
}

// TestEngineCopiesKeepTheImportPermission: WithStorage's and
// WithWalkCeiling's copies keep the engine's import permission and its
// clock: a copy refuses a malformed time as invalid, not as forbidden,
// and one after the clock too.
func TestEngineCopiesKeepTheImportPermission(t *testing.T) {
	s := &counting{}
	eng := importEngine(t, &counting{}, engine.Options{ImportPermission: importPermission})
	for _, copied := range []*engine.Engine{eng.WithStorage(s), eng.WithStorage(s).WithWalkCeiling(2)} {
		before := s.opened
		for _, c := range []struct{ at, code string }{
			{"not a time", "invalid_time"},
			{"2027-01-15T08:00:00.000001Z", "invalid_time"},
		} {
			for i, err := range writes(copied, defaultActor, c.at, held) {
				if got := engine.ErrorCode(err); got != c.code {
					t.Errorf("a copy's write %d at %q = %q (%v), want %s", i, c.at, got, err, c.code)
				}
			}
		}
		for i, err := range writes(copied, defaultActor, importNowText, held) {
			if !errors.Is(err, errTransaction) || s.opened != before+3 {
				t.Errorf("a copy's write %d at the clock = %v, want it to reach the copy's storage", i, err)
			}
		}
	}
}

// recorder is a storage that counts the transactions an engine opens on the
// storage it wraps, and keeps each row write and each commit write the
// engine hands it.
type recorder struct {
	storage.Storage
	opened  int
	rows    []storage.RowWrite
	commits []storage.NewCommit
}

func (r *recorder) Transact(ctx context.Context, fn func(ctx context.Context, tx storage.Tx) error) error {
	r.opened++
	return r.Storage.Transact(ctx, func(ctx context.Context, tx storage.Tx) error {
		return fn(ctx, recordingTx{Tx: tx, r: r})
	})
}

// forget drops what the recorder holds.
func (r *recorder) forget() {
	r.opened, r.rows, r.commits = 0, nil, nil
}

type recordingTx struct {
	storage.Tx
	r *recorder
}

func (t recordingTx) UpsertRow(ctx context.Context, kind string, write storage.RowWrite) (json.RawMessage, error) {
	t.r.rows = append(t.r.rows, write)
	return t.Tx.UpsertRow(ctx, kind, write)
}

func (t recordingTx) InsertCommit(ctx context.Context, commit storage.NewCommit) (storage.Commit, error) {
	t.r.commits = append(t.r.commits, commit)
	return t.Tx.InsertCommit(ctx, commit)
}

// importGraph is the fixture's graph in a SQLite file of its own, whose
// transactions are at importNow, behind a recorder, with an engine at opts.
type importGraph struct {
	ctx    context.Context
	db     *sql.DB
	store  *recorder
	engine *engine.Engine
}

func newImportGraph(t *testing.T, opts engine.Options) *importGraph {
	t.Helper()
	ctx := context.Background()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "import.sqlite")+"?_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	adapter, err := sqlite.New(mustReadFixture(t), sqlite.Options{Graph: sqliteGraph, Clock: func() int64 { return importNow }})
	if err != nil {
		t.Fatal(err)
	}
	if err := adapter.CreateTables(ctx, sqlite.DB(db)); err != nil {
		t.Fatal(err)
	}
	inner, err := adapter.Storage(ctx, sqlite.DB(db))
	if err != nil {
		t.Fatal(err)
	}
	store := &recorder{Storage: inner}
	return &importGraph{ctx: ctx, db: db, store: store, engine: importEngine(t, store, opts)}
}

// lines creates root's primary line and a change set of it.
func (g *importGraph) lines(t *testing.T, root string) (primary, draft storage.Ref) {
	t.Helper()
	primary, err := g.engine.CreatePrimary(g.ctx, defaultActor, root, "main")
	if err != nil {
		t.Fatal(err)
	}
	return primary, g.branch(t, primary, "draft")
}

func (g *importGraph) branch(t *testing.T, from storage.Ref, name string) storage.Ref {
	t.Helper()
	ref, err := g.engine.Branch(g.ctx, defaultActor, from.ID, name)
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

// save saves edits at a time, held to the import permission.
func (g *importGraph) save(t *testing.T, ref storage.Ref, edits engine.Edits, at string) *engine.SaveResult {
	t.Helper()
	result, err := g.engine.SaveWith(g.ctx, defaultActor, ref.ID, ref.Version, edits, engine.SaveOptions{At: at, Permissions: held})
	if err != nil {
		t.Fatalf("save at %q: %v", at, err)
	}
	return result
}

func (g *importGraph) commit(t *testing.T, ref storage.Ref, at string) *engine.CommitResult {
	t.Helper()
	result, err := g.engine.Commit(g.ctx, defaultActor, ref.ID, ref.Version, engine.CommitOptions{At: at, Permissions: held})
	if err != nil {
		t.Fatalf("commit at %q: %v", at, err)
	}
	return result
}

func (g *importGraph) merge(t *testing.T, source, target storage.Ref, at string) *engine.MergeResult {
	t.Helper()
	result, err := g.engine.Merge(g.ctx, defaultActor, source.ID, target.ID, target.Version, nil, engine.CommitOptions{At: at, Permissions: held})
	if err != nil {
		t.Fatalf("merge at %q: %v", at, err)
	}
	if len(result.Conflicts) > 0 {
		t.Fatalf("merge at %q left conflicts %s", at, mustJSON(t, result.Conflicts))
	}
	return result
}

// rows reads the rows a ref holds of a kind, by entity key.
func (g *importGraph) rows(t *testing.T, kind string, ref storage.Ref) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	err := g.store.Storage.Transact(g.ctx, func(ctx context.Context, tx storage.Tx) error {
		rows, err := tx.Rows(ctx, kind, ref.ID)
		if err != nil {
			return err
		}
		for _, raw := range rows {
			members := rowMembers(t, raw)
			out[members["entity_key"].(string)] = members
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// readRef reads a ref as its storage holds it.
func (g *importGraph) readRef(t *testing.T, id string) storage.Ref {
	t.Helper()
	var ref storage.Ref
	err := g.store.Storage.Transact(g.ctx, func(ctx context.Context, tx storage.Tx) error {
		var err error
		ref, err = tx.ReadRef(ctx, id)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

// count reads a statement's one integer.
func (g *importGraph) count(t *testing.T, statement string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := g.db.QueryRowContext(g.ctx, statement, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func rowMembers(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var members map[string]any
	if err := json.Unmarshal(raw, &members); err != nil {
		t.Fatal(err)
	}
	return members
}

// TestImportTimeIsHandedToStorage: a write that names a time hands it to
// its storage, as the canonical dateTime of its microsecond, with each row
// and with the commit: a save with every upsert's row and every delete's
// row, a commit with the commit, and a merge with the rows it writes onto
// its target, the rows that delete an entity there included, and with the
// commit. A row holds it as its updated_at, and as its created_at when the
// write creates the ref's row; a kind without the columns holds none. A
// ref's own times and every history image stay at the storage's clock. A
// write that names no time hands its storage none, whatever its
// permissions, and so do a revert and a seal, which take no time.
func TestImportTimeIsHandedToStorage(t *testing.T) {
	const (
		t1       = "2002-03-04T05:06:07.123456Z"
		t1Micros = int64(1_015_218_367_123_456)
		t2       = "2003-04-05T06:07:08Z"
		t3       = "2004-05-06T07:08:09Z"
		t4       = "2005-06-07T08:09:10Z"
		t5       = "2006-07-08T09:10:11Z"
	)
	g := newImportGraph(t, engine.Options{ImportPermission: importPermission})
	primary, draft := g.lines(t, "Bread")
	rowTimes := func(what string, writes []storage.RowWrite, want int, at string) {
		t.Helper()
		if len(writes) != want {
			t.Fatalf("%s handed its storage %d rows, want %d", what, len(writes), want)
		}
		for _, write := range writes {
			if write.At != at {
				t.Fatalf("%s handed its storage a row at %q, want %q: %s", what, write.At, at, write.Row)
			}
		}
	}
	commitTime := func(what string, at string) {
		t.Helper()
		if len(g.store.commits) != 1 || g.store.commits[0].CreatedAt != at {
			t.Fatalf("%s handed its storage the commits %+v, want one at %q", what, g.store.commits, at)
		}
	}
	rowAt := func(what string, row map[string]any, created, updated string) {
		t.Helper()
		if row["created_at"] != created || row["updated_at"] != updated {
			t.Fatalf("%s holds created_at %v and updated_at %v, want %s and %s", what, row["created_at"], row["updated_at"], created, updated)
		}
	}

	// A save, with any offset and digits past the microsecond.
	g.store.forget()
	edits := engine.Edits{
		"step": {Upsert: []json.RawMessage{
			json.RawMessage(`{"entity_key": "Mix", "position": 1, "instruction": "Mix", "timings": {}}`),
			json.RawMessage(`{"entity_key": "Bake", "position": 2, "instruction": "Bake", "timings": {}}`),
		}},
		"utensil": {Upsert: []json.RawMessage{json.RawMessage(`{"entity_key": "Pot", "name": "pot"}`)}},
	}
	saved := g.save(t, draft, edits, "2002-03-04T07:06:07.1234569+02:00")
	rowTimes("a save", g.store.rows, 3, t1)
	for _, raw := range saved.Saved["step"] {
		rowAt("a saved step", rowMembers(t, raw), t1, t1)
	}
	if pot := rowMembers(t, saved.Saved["utensil"][0]); pot["name"] != "pot" || pot["updated_at"] != nil || pot["created_at"] != nil {
		t.Fatalf("a saved utensil, whose kind has no time, is %v", pot)
	}

	// A commit, whose time the adapter stores as its microseconds.
	g.store.forget()
	committed := g.commit(t, saved.Ref, t1)
	commitTime("a commit", t1)
	rowTimes("a commit", g.store.rows, 0, t1)
	if committed.Commit == nil || committed.Commit.CreatedAt != t1 {
		t.Fatalf("a commit at %s is %+v", t1, committed.Commit)
	}
	if stored := g.count(t, `SELECT created_at FROM "graph_commit" WHERE id = ?1`, committed.Commit.ID); stored != t1Micros {
		t.Fatalf("the commit is stored at %d, want %d", stored, t1Micros)
	}

	// A merge: the rows it writes onto its target, and its commit.
	g.store.forget()
	merged := g.merge(t, committed.Ref, primary, t2)
	rowTimes("a merge", g.store.rows, 3, t2)
	commitTime("a merge", t2)
	if merged.Commit == nil || merged.Commit.CreatedAt != t2 {
		t.Fatalf("a merge at %s wrote the commit %+v", t2, merged.Commit)
	}
	for key, row := range g.rows(t, "step", merged.Ref) {
		rowAt("the target's "+key, row, t2, t2)
	}

	// A save's deletes: the row that deletes an entity takes the time, as
	// its created_at too when it is the ref's first row of the entity.
	cleanup := g.branch(t, merged.Ref, "cleanup")
	g.store.forget()
	deleted := g.save(t, cleanup, engine.Edits{"step": {Delete: []string{"Bake"}}}, t3)
	rowTimes("a save that deletes", g.store.rows, 1, t3)
	if !g.store.rows[0].Tombstone {
		t.Fatal("a save that deletes wrote a row that is no tombstone")
	}
	rowAt("the row that deletes Bake", g.rows(t, "step", cleanup)["Bake"], t3, t3)
	edited := g.save(t, deleted.Ref, mixEdits("Mix well"), t3)
	g.store.forget()
	deleted = g.save(t, edited.Ref, engine.Edits{"step": {Delete: []string{"Mix"}}, "utensil": {Delete: []string{"Pot"}}}, t4)
	rowTimes("a save that deletes two kinds' entities", g.store.rows, 2, t4)
	rowAt("the row that deletes Mix", g.rows(t, "step", cleanup)["Mix"], t3, t4)
	if pot := g.rows(t, "utensil", cleanup)["Pot"]; pot["deleted_on_ref"] != true || pot["updated_at"] != nil {
		t.Fatalf("the row that deletes the utensil is %v", pot)
	}

	// A merge's deletes: each row that deletes an entity on the target takes
	// the merge's time, and keeps the created_at the target's row had.
	sealed := g.commit(t, deleted.Ref, t4)
	g.store.forget()
	merged = g.merge(t, sealed.Ref, merged.Ref, t5)
	rowTimes("a merge that deletes", g.store.rows, 3, t5)
	commitTime("a merge that deletes", t5)
	for key, row := range g.rows(t, "step", merged.Ref) {
		if row["deleted_on_ref"] != true {
			t.Fatalf("the target's %s is not deleted: %v", key, row)
		}
		rowAt("the target's deleted "+key, row, t2, t5)
	}

	// Nothing else took a time: every ref and every image is at the clock.
	if n := g.count(t, `SELECT count(*) FROM "graph_ref" WHERE created_at <> ?1 OR updated_at <> ?1`, importNow); n != 0 {
		t.Fatalf("%d refs hold a time other than the clock's", n)
	}
	for _, table := range []string{"graph_member_history", "graph_ref_history"} {
		if n := g.count(t, `SELECT count(*) FROM "`+table+`" WHERE recorded_at <> ?1`, importNow); n != 0 {
			t.Fatalf("%d images of %s were recorded at a time other than the clock's", n, table)
		}
	}

	// A write that names no time hands its storage none, whatever its
	// permissions, and is at the clock.
	today := g.branch(t, merged.Ref, "today")
	g.store.forget()
	plain, err := g.engine.SaveWith(g.ctx, defaultActor, today.ID, today.Version, stepEdits("Rest", "Rest"), engine.SaveOptions{Permissions: held})
	if err != nil {
		t.Fatal(err)
	}
	rowTimes("a save with permissions and no time", g.store.rows, 1, "")
	rowAt("a row saved with no time", rowMembers(t, plain.Saved["step"][0]), importNowText, importNowText)
	g.store.forget()
	plainCommit, err := g.engine.Commit(g.ctx, defaultActor, today.ID, plain.Ref.Version, engine.CommitOptions{Permissions: held})
	if err != nil {
		t.Fatal(err)
	}
	commitTime("a commit with permissions and no time", "")
	if plainCommit.Commit.CreatedAt != importNowText {
		t.Fatalf("a commit that names no time is at %s, want the clock's %s", plainCommit.Commit.CreatedAt, importNowText)
	}
	g.store.forget()
	plainMerge, err := g.engine.Merge(g.ctx, defaultActor, today.ID, merged.Ref.ID, merged.Ref.Version, nil, engine.CommitOptions{Permissions: []string{""}})
	if err != nil {
		t.Fatal(err)
	}
	rowTimes("a merge with permissions and no time", g.store.rows, 1, "")
	commitTime("a merge with permissions and no time", "")

	// The operations that take no time hand their storage none.
	other := g.branch(t, plainMerge.Ref, "other")
	g.store.forget()
	first, err := g.engine.Save(g.ctx, defaultActor, other.ID, other.Version, stepEdits("Rest", "Rest an hour"))
	if err != nil {
		t.Fatal(err)
	}
	kept, err := g.engine.Commit(g.ctx, defaultActor, other.ID, first.Ref.Version, engine.CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	reverted, err := g.engine.Revert(g.ctx, defaultActor, other.ID, kept.Ref.Version, plainMerge.Commit.ID)
	if err != nil {
		t.Fatal(err)
	}
	again, err := g.engine.Save(g.ctx, defaultActor, other.ID, reverted.Ref.Version, stepEdits("Rest", "Rest two hours"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.engine.Seal(g.ctx, defaultActor, other.ID, again.Ref.Version); err != nil {
		t.Fatal(err)
	}
	for _, write := range g.store.rows {
		if write.At != "" {
			t.Fatalf("a save, a revert or a seal that names no time handed its storage a row at %q", write.At)
		}
	}
	for _, commit := range g.store.commits {
		if commit.CreatedAt != "" {
			t.Fatalf("a commit, a revert or a seal that names no time handed its storage a commit at %q", commit.CreatedAt)
		}
	}
	if len(g.store.rows) != 3 || len(g.store.commits) != 3 {
		t.Fatalf("the saves and the revert wrote %d rows, and the commit, the revert and the seal %d commits; want three of each", len(g.store.rows), len(g.store.commits))
	}
}

// TestImportTimeFollowsItsCommit: a commit's time is held to the commit it
// follows inside the transaction, once the write has read its refs: after
// not_found, version_conflict, ref_sealed, root_mismatch and
// merge_into_itself, and before nothing_to_commit and a merge's conflicts.
// A time equal to the commit's is taken. A refused write writes nothing and
// leaves its ref's version where it was.
func TestImportTimeFollowsItsCommit(t *testing.T) {
	const (
		early = "2001-02-03T04:05:06Z"
		c1At  = "2003-04-05T06:07:08Z"
		m1At  = "2004-05-06T07:08:09Z"
		sides = "2005-06-07T08:09:10Z"
		m2At  = "2006-07-08T09:10:11Z"
		late  = "2007-08-09T10:11:12Z"
	)
	g := newImportGraph(t, engine.Options{ImportPermission: importPermission})
	primary, draft := g.lines(t, "Bread")
	soup, _ := g.lines(t, "Soup")
	code := func(err error) string {
		t.Helper()
		if err == nil {
			return ""
		}
		if got := engine.ErrorCode(err); got != "" {
			return got
		}
		t.Fatalf("an error with no code: %v", err)
		return ""
	}
	commit := func(ref string, version int64, at string) string {
		_, err := g.engine.Commit(g.ctx, defaultActor, ref, version, engine.CommitOptions{At: at, Permissions: held})
		return code(err)
	}
	merge := func(source, target string, version int64, at string) (*engine.MergeResult, string) {
		result, err := g.engine.Merge(g.ctx, defaultActor, source, target, version, nil, engine.CommitOptions{At: at, Permissions: held})
		return result, code(err)
	}
	// unwritten runs a write that is refused, and fails unless it opened one
	// transaction, wrote nothing in it, and left the ref where it was.
	unwritten := func(what string, ref storage.Ref, want string, write func() string) {
		t.Helper()
		g.store.forget()
		if got := write(); got != want {
			t.Fatalf("%s = %q, want %s", what, got, want)
		}
		if g.store.opened != 1 || len(g.store.rows) != 0 || len(g.store.commits) != 0 {
			t.Fatalf("%s opened %d transactions and wrote %d rows and %d commits, want one transaction and no write", what, g.store.opened, len(g.store.rows), len(g.store.commits))
		}
		if now := g.readRef(t, ref.ID); now.Version != ref.Version || now.Head != ref.Head {
			t.Fatalf("%s moved its ref from version %d to %d", what, ref.Version, now.Version)
		}
	}

	// A ref with neither a head nor a base follows no commit: any time the
	// clock has reached is taken.
	draft = g.save(t, draft, mixEdits("Mix"), early).Ref
	draft = g.commit(t, draft, c1At).Ref

	// The commit followed is the ref's head: a time before it is refused
	// before the commit finds it has nothing to commit, and one equal to it
	// is not.
	unwritten("a commit before its ref's head", draft, "invalid_time", func() string { return commit(draft.ID, draft.Version, early) })
	unwritten("a commit a microsecond before its ref's head", draft, "invalid_time", func() string {
		return commit(draft.ID, draft.Version, "2003-04-05T06:07:07.999999Z")
	})
	unwritten("a commit at its ref's head's time, with nothing to commit", draft, "nothing_to_commit", func() string { return commit(draft.ID, draft.Version, c1At) })
	// What the write's refs are refused for comes first.
	unwritten("a commit at a stale version, before its ref's head", draft, "version_conflict", func() string { return commit(draft.ID, draft.Version-1, early) })
	unwritten("a commit of a ref that does not exist", draft, "not_found", func() string { return commit("Nowhere", 1, early) })
	unwritten("a commit of a primary line", primary, "primary_merge_only", func() string { return commit(primary.ID, primary.Version, early) })
	unwritten("a merge of a ref into itself, before its head", draft, "merge_into_itself", func() string {
		_, got := merge(draft.ID, draft.ID, draft.Version, early)
		return got
	})
	unwritten("a merge into another root's line, before the source's head", soup, "root_mismatch", func() string {
		_, got := merge(draft.ID, soup.ID, soup.Version, early)
		return got
	})
	unwritten("a merge at a stale version, before the source's head", primary, "version_conflict", func() string {
		_, got := merge(draft.ID, primary.ID, primary.Version+1, early)
		return got
	})
	// A time refused on its own is refused before the refs are read.
	g.store.forget()
	if got := commit("Nowhere", 1, "tomorrow"); got != "invalid_time" || g.store.opened != 0 {
		t.Fatalf("a commit of a ref that does not exist at a malformed time = %q after %d transactions, want invalid_time before any", got, g.store.opened)
	}

	// A merge follows its target's head, or its base, and its source's head:
	// the target has neither, so the source's head alone holds the time.
	unwritten("a merge before its source's head", primary, "invalid_time", func() string {
		_, got := merge(draft.ID, primary.ID, primary.Version, early)
		return got
	})
	primary = g.merge(t, draft, primary, m1At).Ref

	// A merge that would leave conflicts is refused for its time first.
	left, right := g.branch(t, primary, "left"), g.branch(t, primary, "right")
	// A change set with no commit of its own follows its base.
	left = g.save(t, left, mixEdits("Mix by hand"), sides).Ref
	unwritten("a commit before its ref's base", left, "invalid_time", func() string { return commit(left.ID, left.Version, c1At) })
	left = g.commit(t, left, m1At).Ref
	right = g.save(t, right, mixEdits("Mix by machine"), sides).Ref
	right = g.commit(t, right, sides).Ref
	primary = g.merge(t, left, primary, m2At).Ref
	unwritten("a conflicting merge before its target's head", primary, "invalid_time", func() string {
		_, got := merge(right.ID, primary.ID, primary.Version, sides)
		return got
	})
	g.store.forget()
	conflicted, got := merge(right.ID, primary.ID, primary.Version, late)
	if got != "" || len(conflicted.Conflicts) != 1 || conflicted.Commit != nil || len(g.store.rows) != 0 || len(g.store.commits) != 0 {
		t.Fatalf("a conflicting merge at a time it may name = %q, %+v, after %d rows and %d commits; want its one conflict and no write", got, conflicted, len(g.store.rows), len(g.store.commits))
	}

	// A sealed ref is refused as sealed, whatever time its commit names.
	sealed, err := g.engine.Seal(g.ctx, defaultActor, right.ID, right.Version)
	if err != nil {
		t.Fatal(err)
	}
	unwritten("a commit of a sealed ref, before its head", sealed.Ref, "ref_sealed", func() string { return commit(right.ID, sealed.Ref.Version, early) })
}
