package engine_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	versiongraph "github.com/parable-work/superschematic/runtime/versiongraph/go"
	"github.com/parable-work/superschematic/runtime/versiongraph/go/engine"
	"github.com/parable-work/superschematic/runtime/versiongraph/go/internal/testdb"
	"github.com/parable-work/superschematic/runtime/versiongraph/go/postgres"
	"github.com/parable-work/superschematic/runtime/versiongraph/go/storage"
)

// databaseVariable names the Postgres the scenarios run against.
const databaseVariable = "SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL"

// fixtureSchemaEpoch is the schema epoch the fixture's Recipe graph
// declares, which the engine of every step writes and reads at unless the
// step names another.
const fixtureSchemaEpoch = 1

// fixtureSnapshotEvery is the snapshot interval the fixture's Recipe graph
// declares, which the engine of every step takes snapshots at unless the
// step names another.
const fixtureSnapshotEvery = 3

// defaultActor is the actor of a step that names none: "Cook", a UUID in
// its canonical form.
const defaultActor = "Cook"

// The backends a runner runs the scenarios on. A step that lists its
// backends runs on a runner only when it lists the runner's, and an sql step
// runs its statement for the runner's backend.
const (
	postgresBackend = "postgres"
	sqliteBackend   = "sqlite"
)

// knownBackends are the backends a scenario may name.
var knownBackends = []string{postgresBackend, sqliteBackend}

// sqliteGraph is the graph the SQLite runner keeps the fixture's Recipe
// graph under.
const sqliteGraph = "recipe"

var fixtureDir = filepath.Join("..", "..", "testdata", "fixture")

type scenario struct {
	Name             string          `json:"name"`
	Description      string          `json:"description"`
	Roots            json.RawMessage `json:"roots"`
	ImportPermission json.RawMessage `json:"importPermission"`
	// Columns are columns the scenario's descriptor declares beside the
	// fixture's, by kind, each with its value class.
	Columns map[string]map[string]string `json:"columns"`
	Steps   []step                       `json:"steps"`
	// roots are the names Roots lists, once parseScenario has read them.
	roots []string
	// importPermission is the import permission of every engine the runner
	// builds for the scenario, once parseScenario has read it; "" for none.
	importPermission string
}

type step struct {
	Op            string                    `json:"op"`
	Backends      json.RawMessage           `json:"backends"`
	As            string                    `json:"as"`
	Actor         *string                   `json:"actor"`
	Root          string                    `json:"root"`
	Name          string                    `json:"name"`
	Ref           string                    `json:"ref"`
	From          string                    `json:"from"`
	Base          string                    `json:"base"`
	To            string                    `json:"to"`
	Source        string                    `json:"source"`
	Target        string                    `json:"target"`
	Commit        string                    `json:"commit"`
	ToCommit      string                    `json:"toCommit"`
	Version       *int64                    `json:"version"`
	Edits         map[string]kindEdits      `json:"edits"`
	Message       string                    `json:"message"`
	Tag           bool                      `json:"tag"`
	At            json.RawMessage           `json:"at"`
	Permissions   json.RawMessage           `json:"permissions"`
	Resolutions   []versiongraph.Resolution `json:"resolutions"`
	WalkCeiling   int                       `json:"walkCeiling"`
	SchemaEpoch   *int64                    `json:"schemaEpoch"`
	Epochs        json.RawMessage           `json:"epochs"`
	SnapshotEvery int                       `json:"snapshotEvery"`
	Sweep         *sweepOptions             `json:"sweep"`
	Kind          string                    `json:"kind"`
	Parent        string                    `json:"parent"`
	Keys          []string                  `json:"keys"`
	Key           string                    `json:"key"`
	Statement     statements                `json:"statement"`
	Args          []sqlArg                  `json:"args"`
	Expect        expect                    `json:"expect"`
	// backends are the names Backends lists, once parseScenario has read
	// them; nil when the step lists none.
	backends []string
	// at is the time a save, commit or merge step names and permissions the
	// ones its caller holds, once parseScenario has read them: "" for a step
	// that names no time, and nil for one that lists no permissions.
	at          string
	permissions []string
}

// statements are an sql step's statement, one per backend.
type statements map[string]string

// UnmarshalJSON reads a statement as an object of one statement per
// backend, each a string, and refuses any other form: a plain string, and
// an object with a null or another value that is not text. A null
// statement is none.
func (s *statements) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if string(trimmed) == "null" {
		return nil
	}
	refused := fmt.Errorf("a statement is an object of one statement per backend, not %s", trimmed)
	var members map[string]json.RawMessage
	if !bytes.HasPrefix(trimmed, []byte("{")) || json.Unmarshal(trimmed, &members) != nil {
		return refused
	}
	m := statements{}
	for name, value := range members {
		text, ok := jsonString(value)
		if !ok {
			return refused
		}
		m[name] = text
	}
	*s = m
	return nil
}

// jsonString reads a JSON value that is a string; null is not one.
func jsonString(value json.RawMessage) (string, bool) {
	var text string
	if !bytes.HasPrefix(bytes.TrimSpace(value), []byte(`"`)) || json.Unmarshal(value, &text) != nil {
		return "", false
	}
	return text, true
}

// names reads a list of names, each a string and each named once. An
// absent or null list is none (nil); an empty one is not nil.
func names(raw json.RawMessage, what string) ([]string, error) {
	if len(raw) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return nil, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("%s is a list, not %s", what, raw)
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		name, ok := jsonString(item)
		if !ok {
			return nil, fmt.Errorf("%s lists %s, not a name", what, item)
		}
		if slices.Contains(out, name) {
			return nil, fmt.Errorf("%s lists %q twice", what, name)
		}
		out = append(out, name)
	}
	return out, nil
}

// texts reads a list of text, which may be empty and may hold a text twice.
// An absent or null list is none (nil); an empty one is not nil.
func texts(raw json.RawMessage) ([]string, bool) {
	if len(raw) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return nil, true
	}
	var items []json.RawMessage
	if !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("[")) || json.Unmarshal(raw, &items) != nil {
		return nil, false
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		text, ok := jsonString(item)
		if !ok {
			return nil, false
		}
		out = append(out, text)
	}
	return out, true
}

// runsOn reports whether the step runs on the backend: a step runs on
// every backend unless it lists the ones it runs on.
func (st step) runsOn(backend string) bool {
	return st.backends == nil || slices.Contains(st.backends, backend)
}

type kindEdits struct {
	Upsert []json.RawMessage `json:"upsert"`
	Delete []string          `json:"delete"`
	Unset  []string          `json:"unset"`
}

// sweepOptions are a sweep step's options; durations are in seconds.
type sweepOptions struct {
	DiscardGraceSeconds int64 `json:"discardGraceSeconds"`
	AbandonAfterSeconds int64 `json:"abandonAfterSeconds"`
	PruneBatch          int   `json:"pruneBatch"`
	BackfillSnapshots   bool  `json:"backfillSnapshots"`
}

type sqlArg struct {
	UUID   string `json:"uuid"`
	Ref    string `json:"ref"`
	Commit string `json:"commit"`
}

type partialRow = map[string]json.RawMessage

type expect struct {
	Error         string                  `json:"error"`
	Ref           *refExpect              `json:"ref"`
	Commit        json.RawMessage         `json:"commit"`
	Tree          map[string][]partialRow `json:"tree"`
	Saved         map[string][]partialRow `json:"saved"`
	ContentHash   string                  `json:"contentHash"`
	ContentHashOf string                  `json:"contentHashOf"`
	Findings      *[]partialRow           `json:"findings"`
	Conflicts     *[]partialRow           `json:"conflicts"`
	Changes       *[]partialRow           `json:"changes"`
	Commits       *[]string               `json:"commits"`
	EntityHistory *[]entityChangeExpect   `json:"entityHistory"`
	Rows          *[]partialRow           `json:"rows"`
	Patches       *[]partialRow           `json:"patches"`
	Snapshot      *[]partialRow           `json:"snapshot"`
	Release       *releaseExpect          `json:"release"`
	Report        partialRow              `json:"report"`
}

// entityChangeExpect is one entry of an entityHistory step's result: the
// commit, by name, what it did to the entity, and the entity's row as of
// the commit. An absent Row is not checked, null is no row, and an object
// is compared with the entry's row by its listed columns.
type entityChangeExpect struct {
	Commit    string          `json:"commit"`
	Operation string          `json:"operation"`
	Row       json.RawMessage `json:"row"`
}

type releaseExpect struct {
	Commit  string `json:"commit"`
	Version *int64 `json:"version"`
}

type refExpect struct {
	Version *int64          `json:"version"`
	Sealed  *bool           `json:"sealed"`
	Name    *string         `json:"name"`
	Parent  json.RawMessage `json:"parent"`
	Base    json.RawMessage `json:"base"`
	Head    json.RawMessage `json:"head"`
}

type commitExpect struct {
	Ref         *string         `json:"ref"`
	Parent      json.RawMessage `json:"parent"`
	Message     *string         `json:"message"`
	Sequence    json.RawMessage `json:"sequence"`
	SchemaEpoch *int64          `json:"schemaEpoch"`
	// CreatedAt is the commit's time, as its canonical dateTime, compared
	// as text.
	CreatedAt     *string `json:"createdAt"`
	ContentHash   string  `json:"contentHash"`
	ContentHashOf string  `json:"contentHashOf"`
}

// TestScenarios runs every scenario in runtime/versiongraph/testdata/scenarios
// through the engine and the Postgres adapter, each in a schema of its own
// that holds the fixture's DDL. It needs the Postgres named by
// SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL. The schemas are in a
// database of the test's own (package testdb), since scenarios hold and
// take the graph's sweep lock. TestScenariosOnSQLite runs them on SQLite.
func TestScenarios(t *testing.T) {
	dsn := os.Getenv(databaseVariable)
	if dsn == "" {
		t.Skip("set " + databaseVariable + " to run the version-graph scenarios against Postgres")
	}
	dsn = testdb.New(t, dsn)
	descriptor, err := os.ReadFile(filepath.Join(fixtureDir, "recipe.json"))
	if err != nil {
		t.Fatal(err)
	}
	createSQL, err := os.ReadFile(filepath.Join(fixtureDir, "create.sql"))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range scenarioFiles(t) {
		s := readScenario(t, file, postgresBackend)
		if want := strings.TrimSuffix(filepath.Base(file), ".json"); s.Name != want {
			t.Fatalf("%s: scenario name %q, want the file's name %q", file, s.Name, want)
		}
		t.Run(s.Name, func(t *testing.T) {
			runScenario(t, newRunner(t, dsn, s.descriptor(t, descriptor), createSQL), s)
		})
	}
}

// sqlitePass is one way the scenarios run on SQLite.
type sqlitePass struct {
	name string
	// callerTransaction runs every transaction of the adapter inside one
	// the runner holds, through DBTx, and the layout under names of its
	// own.
	callerTransaction bool
}

// sqlitePasses are the ways the scenarios run on SQLite: on the adapter's
// own transactions over a database/sql pool, and in a transaction the
// runner holds on one connection, under another name function.
var sqlitePasses = []sqlitePass{
	{name: "pool"},
	{name: "caller's transaction", callerTransaction: true},
}

// TestScenariosOnSQLite runs every scenario in
// runtime/versiongraph/testdata/scenarios through the engine and the SQLite
// adapter (D32), each in a file of its own holding the adapter's layout,
// with no database server: once on the adapter's own transactions over a
// database/sql pool, and once in transactions the runner holds.
func TestScenariosOnSQLite(t *testing.T) {
	descriptor := mustReadFixture(t)
	for _, pass := range sqlitePasses {
		t.Run(pass.name, func(t *testing.T) {
			for _, file := range scenarioFiles(t) {
				s := readScenario(t, file, sqliteBackend)
				if want := strings.TrimSuffix(filepath.Base(file), ".json"); s.Name != want {
					t.Fatalf("%s: scenario name %q, want the file's name %q", file, s.Name, want)
				}
				t.Run(s.Name, func(t *testing.T) {
					runScenario(t, newSQLiteRunner(t, s.descriptor(t, descriptor), pass), s)
				})
			}
		})
	}
}

// descriptor is the fixture's descriptor with the scenario's columns.
func (s scenario) descriptor(t *testing.T, fixture []byte) []byte {
	t.Helper()
	if len(s.Columns) == 0 {
		return fixture
	}
	var members map[string]json.RawMessage
	var kinds []map[string]json.RawMessage
	if err := json.Unmarshal(fixture, &members); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(members["kinds"], &kinds); err != nil {
		t.Fatal(err)
	}
	for _, kind := range slices.Sorted(maps.Keys(s.Columns)) {
		i := slices.IndexFunc(kinds, func(k map[string]json.RawMessage) bool { return sameJSON(t, k["kind"], mustJSON(t, kind)) })
		if i < 0 {
			t.Fatalf("the scenario has columns of an unknown kind %q", kind)
		}
		columns := map[string]string{}
		if err := json.Unmarshal(kinds[i]["columns"], &columns); err != nil {
			t.Fatal(err)
		}
		maps.Copy(columns, s.Columns[kind])
		kinds[i]["columns"] = mustJSON(t, columns)
	}
	members["kinds"] = mustJSON(t, kinds)
	return mustJSON(t, members)
}

// scenarioFiles are the files of runtime/versiongraph/testdata/scenarios.
func scenarioFiles(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("..", "..", "testdata", "scenarios", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no scenarios found")
	}
	return files
}

func readScenario(t *testing.T, file, backend string) scenario {
	t.Helper()
	text, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	s, err := parseScenario(text, backend)
	if err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	return s
}

// parseScenario reads a scenario as the format says
// (runtime/versiongraph/README.md, "Scenarios") for a runner of backend. It
// refuses an unknown member; a scenario with no steps or no roots; a list
// of roots or backends that holds a value other than a name or names one
// twice; an empty backends list or one that names a backend no runner
// knows; a statement, on any step, that is not an object of one string per
// backend or that names an unknown backend; an sql step that runs on
// backend with no statement for it; an importPermission that is not a
// non-empty name; an at that is not text; and permissions that are not a
// list of text. A null importPermission, at or permissions is none.
func parseScenario(text []byte, backend string) (scenario, error) {
	decoder := json.NewDecoder(bytes.NewReader(text))
	decoder.DisallowUnknownFields()
	var s scenario
	if err := decoder.Decode(&s); err != nil {
		return scenario{}, err
	}
	if len(s.Steps) == 0 {
		return scenario{}, errors.New("a scenario has steps")
	}
	roots, err := names(s.Roots, "roots")
	if err != nil {
		return scenario{}, err
	}
	if roots == nil {
		return scenario{}, errors.New("a scenario names its roots")
	}
	if len(roots) == 0 {
		return scenario{}, errors.New("a scenario names at least one root")
	}
	s.roots = roots
	if raw := bytes.TrimSpace(s.ImportPermission); len(raw) > 0 && string(raw) != "null" {
		name, ok := jsonString(raw)
		if !ok || name == "" {
			return scenario{}, fmt.Errorf("importPermission is a permission's name, not %s", raw)
		}
		s.importPermission = name
	}
	for i := range s.Steps {
		if err := checkStep(&s.Steps[i], backend); err != nil {
			return scenario{}, fmt.Errorf("step %d (%s): %w", i, s.Steps[i].Op, err)
		}
	}
	return s, nil
}

// checkStep reads a step's backends, time and permissions, and checks them
// and its statement.
func checkStep(st *step, backend string) error {
	if raw := bytes.TrimSpace(st.At); len(raw) > 0 && string(raw) != "null" {
		at, ok := jsonString(raw)
		if !ok {
			return fmt.Errorf("at is text, not %s", raw)
		}
		st.at = at
	}
	permissions, ok := texts(st.Permissions)
	if !ok {
		return fmt.Errorf("permissions are a list of text, not %s", bytes.TrimSpace(st.Permissions))
	}
	st.permissions = permissions
	backends, err := names(st.Backends, "backends")
	if err != nil {
		return err
	}
	if backends != nil && len(backends) == 0 {
		return errors.New("backends lists no backend")
	}
	for _, name := range backends {
		if !slices.Contains(knownBackends, name) {
			return fmt.Errorf("backends lists unknown backend %q", name)
		}
	}
	st.backends = backends
	for _, name := range slices.Sorted(maps.Keys(st.Statement)) {
		if !slices.Contains(knownBackends, name) {
			return fmt.Errorf("a statement for unknown backend %q", name)
		}
	}
	if st.Op == "sql" && st.runsOn(backend) {
		if _, ok := st.Statement[backend]; !ok {
			return fmt.Errorf("the sql step has no %s statement", backend)
		}
	}
	return nil
}

// runScenario gives the runner's engines the scenario's import permission,
// seeds the scenario's roots and runs each step that runs on the runner's
// backend, in order.
func runScenario(t *testing.T, r *runner, s scenario) {
	t.Helper()
	if s.importPermission != "" {
		r.importPermission = s.importPermission
		r.engine = r.newEngine(t, engine.Options{SchemaEpoch: fixtureSchemaEpoch, SnapshotEvery: fixtureSnapshotEvery})
	}
	r.seed(t, s.roots)
	for i, st := range s.Steps {
		if !st.runsOn(r.backend) {
			continue
		}
		r.step = fmt.Sprintf("step %d (%s)", i, st.Op)
		r.run(t, st)
	}
}

// runner holds one scenario's database, engine and named results.
type runner struct {
	// backend is the backend the runner runs on, postgres or sqlite.
	backend    string
	ctx        context.Context
	descriptor json.RawMessage
	store      storage.Storage
	engine     *engine.Engine
	// importPermission is the scenario's import permission, which every
	// engine the runner builds takes; "" for none.
	importPermission string
	refs             map[string]storage.Ref
	commits          map[string]storage.Commit
	releases         map[string]storage.Release
	step             string

	// On Postgres: the scenario's schema and connection, the adapter, and
	// the transaction of another connection that holds the graph's sweep
	// lock, between holdSweepLock and releaseSweepLock.
	config  *pgx.ConnConfig
	conn    *pgx.Conn
	adapter *postgres.Adapter
	holder  pgx.Tx

	// On SQLite: what an sql step's statement runs on, and the statement
	// as it runs there, written against the layout's default names.
	sqlite    sqlQuerier
	statement func(string) string
}

// sqlQuerier is what a database/sql pool and connection share.
type sqlQuerier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func newRunner(t *testing.T, dsn string, descriptor, createSQL []byte) *runner {
	t.Helper()
	ctx := context.Background()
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
	schema := fmt.Sprintf("vg_scenario_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	config, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.RuntimeParams["search_path"] = schema + ",public"
	conn, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		t.Fatalf("connect to the scenario's schema: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	if _, err := conn.Exec(ctx, string(createSQL)); err != nil {
		t.Fatalf("apply the fixture's DDL: %v", err)
	}
	adapter, err := postgres.New(descriptor, postgres.Options{})
	if err != nil {
		t.Fatal(err)
	}
	store := adapter.Storage(postgres.Pgx(conn))
	eng, err := engine.New(descriptor, store, engine.Options{SchemaEpoch: fixtureSchemaEpoch, SnapshotEvery: fixtureSnapshotEvery})
	if err != nil {
		t.Fatal(err)
	}
	r := &runner{
		backend: postgresBackend, ctx: ctx, descriptor: descriptor, config: config, conn: conn, store: store, adapter: adapter, engine: eng,
		refs: map[string]storage.Ref{}, commits: map[string]storage.Commit{}, releases: map[string]storage.Release{},
	}
	t.Cleanup(func() {
		if r.holder != nil {
			_ = r.holder.Rollback(context.Background())
		}
	})
	return r
}

// seed gives each root the row a root has on Postgres: a recipe whose id
// is the root, whose title is the root's name and whose creator is the
// default actor, all in one statement. On SQLite it seeds nothing, since
// the layout has no root table.
func (r *runner) seed(t *testing.T, roots []string) {
	t.Helper()
	if r.backend == sqliteBackend {
		return
	}
	args := []any{hyphenated(t, defaultActor)}
	values := make([]string, len(roots))
	for i, root := range roots {
		args = append(args, hyphenated(t, root), root)
		values[i] = fmt.Sprintf("($%d::uuid, $%d, $1::uuid)", len(args)-1, len(args))
	}
	statement := "INSERT INTO recipe (id, title, created_by) VALUES " + strings.Join(values, ", ")
	if _, err := r.conn.Exec(r.ctx, statement, args...); err != nil {
		t.Fatalf("seed the roots %q: %v", roots, err)
	}
}

func (r *runner) fatalf(t *testing.T, format string, args ...any) {
	t.Helper()
	t.Fatalf(r.step+": "+format, args...)
}

// refID resolves a ref named by an earlier step's "as", or a literal id
// written "id:<uuid>".
func (r *runner) refID(t *testing.T, name string) string {
	t.Helper()
	if literal, ok := strings.CutPrefix(name, "id:"); ok {
		return literal
	}
	ref, ok := r.refs[name]
	if !ok {
		r.fatalf(t, "no ref is named %q", name)
	}
	return ref.ID
}

// commitID resolves a commit named by an earlier step's "as", or a
// literal id written "id:<uuid>".
func (r *runner) commitID(t *testing.T, name string) string {
	t.Helper()
	if literal, ok := strings.CutPrefix(name, "id:"); ok {
		return literal
	}
	commit, ok := r.commits[name]
	if !ok {
		r.fatalf(t, "no commit is named %q", name)
	}
	return commit.ID
}

// version is the step's version, else the named ref's current one.
func (r *runner) version(t *testing.T, st step, name string) int64 {
	t.Helper()
	if st.Version != nil {
		return *st.Version
	}
	ref, ok := r.refs[name]
	if !ok {
		r.fatalf(t, "no ref is named %q", name)
	}
	return ref.Version
}

// trackRef records a ref's new state under every name bound to it.
func (r *runner) trackRef(ref storage.Ref) {
	for name, known := range r.refs {
		if known.ID == ref.ID {
			r.refs[name] = ref
		}
	}
}

// newEngine is an engine of the scenario's storage at opts, with the
// scenario's import permission. It reads the host's clock.
func (r *runner) newEngine(t *testing.T, opts engine.Options) *engine.Engine {
	t.Helper()
	opts.ImportPermission = r.importPermission
	eng, err := engine.New(r.descriptor, r.store, opts)
	if err != nil {
		t.Fatal(err)
	}
	return eng
}

// engineFor is the scenario's engine, at the step's walk ceiling, schema
// epoch, epoch steps and snapshot interval when it names them.
func (r *runner) engineFor(t *testing.T, st step) *engine.Engine {
	t.Helper()
	eng := r.engine
	if st.SchemaEpoch != nil || st.SnapshotEvery != 0 || st.Epochs != nil {
		opts := engine.Options{SchemaEpoch: fixtureSchemaEpoch, SnapshotEvery: fixtureSnapshotEvery, Epochs: st.Epochs}
		if st.SchemaEpoch != nil {
			opts.SchemaEpoch = *st.SchemaEpoch
		}
		if st.SnapshotEvery != 0 {
			opts.SnapshotEvery = st.SnapshotEvery
		}
		eng = r.newEngine(t, opts)
	}
	if st.WalkCeiling != 0 {
		eng = eng.WithWalkCeiling(st.WalkCeiling)
	}
	return eng
}

func (r *runner) run(t *testing.T, st step) {
	t.Helper()
	ctx := r.ctx
	eng := r.engineFor(t, st)
	actor := defaultActor
	if st.Actor != nil {
		actor = *st.Actor
	}
	var (
		err           error
		ref           *storage.Ref
		commit        *storage.Commit
		tree          *engine.TreeResult
		saved         engine.Tree
		conflicts     []versiongraph.Conflict
		changes       []versiongraph.Change
		history       []storage.Commit
		entityHistory []engine.EntityChange
		entityAware   bool
		rows          []json.RawMessage
		patches       []storage.Patch
		entries       []storage.SnapshotEntry
		release       *storage.Release
		report        *engine.SweepReport
		commitAware   bool
	)
	switch st.Op {
	case "createPrimary", "branch":
		var created storage.Ref
		if st.Op == "createPrimary" {
			created, err = eng.CreatePrimary(ctx, actor, st.Root, st.Name)
		} else {
			base := ""
			if st.Base != "" {
				base = r.commitID(t, st.Base)
			}
			created, err = eng.BranchAt(ctx, actor, r.refID(t, st.From), st.Name, base)
		}
		if err == nil {
			ref = &created
			if st.As != "" {
				r.refs[st.As] = created
			}
		}
	case "save":
		edits := engine.Edits{}
		for kind, e := range st.Edits {
			edits[kind] = engine.KindEdits{Upsert: e.Upsert, Delete: e.Delete, Unset: e.Unset}
		}
		// A step that names no time and lists no permissions runs Save, as
		// it did before they existed.
		var result *engine.SaveResult
		if st.at == "" && st.permissions == nil {
			result, err = eng.Save(ctx, actor, r.refID(t, st.Ref), r.version(t, st, st.Ref), edits)
		} else {
			result, err = eng.SaveWith(ctx, actor, r.refID(t, st.Ref), r.version(t, st, st.Ref), edits, engine.SaveOptions{At: st.at, Permissions: st.permissions})
		}
		if err == nil {
			ref, saved = &result.Ref, result.Saved
		}
	case "arrange":
		var result *engine.SaveResult
		if result, err = eng.Arrange(ctx, actor, r.refID(t, st.Ref), r.version(t, st, st.Ref), st.Kind, st.Parent, st.Keys); err == nil {
			ref, saved = &result.Ref, result.Saved
		}
	case "commit", "seal", "revert":
		var result *engine.CommitResult
		switch st.Op {
		case "commit":
			opts := engine.CommitOptions{Message: st.Message, Tag: st.Tag, At: st.at, Permissions: st.permissions}
			result, err = eng.Commit(ctx, actor, r.refID(t, st.Ref), r.version(t, st, st.Ref), opts)
		case "seal":
			result, err = eng.Seal(ctx, actor, r.refID(t, st.Ref), r.version(t, st, st.Ref))
		default:
			result, err = eng.Revert(ctx, actor, r.refID(t, st.Ref), r.version(t, st, st.Ref), r.commitID(t, st.ToCommit))
		}
		if err == nil {
			ref, commit, commitAware = &result.Ref, result.Commit, true
		}
	case "merge", "rebase":
		var result *engine.MergeResult
		if st.Op == "merge" {
			opts := engine.CommitOptions{Message: st.Message, Tag: st.Tag, At: st.at, Permissions: st.permissions}
			result, err = eng.Merge(ctx, actor, r.refID(t, st.Source), r.refID(t, st.Target), r.version(t, st, st.Target), st.Resolutions, opts)
		} else {
			result, err = eng.Rebase(ctx, actor, r.refID(t, st.Ref), r.version(t, st, st.Ref), st.Resolutions)
		}
		if err == nil {
			ref, commit, conflicts, commitAware = &result.Ref, result.Commit, result.Conflicts, true
		}
	case "release":
		version := r.releases[st.Root].Version
		if st.Version != nil {
			version = *st.Version
		}
		var released storage.Release
		if released, err = eng.Release(ctx, actor, st.Root, r.commitID(t, st.Commit), version); err == nil {
			release = &released
			r.releases[st.Root] = released
		}
	case "released":
		var result *engine.ReleasedResult
		if result, err = eng.Released(ctx, st.Root); err == nil {
			release, tree = &result.Release, &result.TreeResult
		}
	case "sweep":
		opts := engine.SweepOptions{Actor: actor}
		if o := st.Sweep; o != nil {
			opts.DiscardGrace = time.Duration(o.DiscardGraceSeconds) * time.Second
			opts.AbandonAfter = time.Duration(o.AbandonAfterSeconds) * time.Second
			opts.PruneBatch = o.PruneBatch
			opts.BackfillSnapshots = o.BackfillSnapshots
		}
		report, err = eng.Sweep(ctx, opts)
	case "holdSweepLock":
		r.holdSweepLock(t)
	case "releaseSweepLock":
		if r.backend == sqliteBackend {
			r.holdSweepLock(t)
		}
		if r.holder == nil {
			r.fatalf(t, "no sweep lock is held")
		}
		err = r.holder.Rollback(ctx)
		r.holder = nil
	case "snapshot":
		err = r.store.Transact(ctx, func(ctx context.Context, tx storage.Tx) error {
			var err error
			entries, err = tx.Snapshot(ctx, r.commitID(t, st.Commit))
			return err
		})
	case "materialize":
		tree, err = eng.Materialize(ctx, r.commitID(t, st.Commit))
	case "compose":
		tree, err = eng.Compose(ctx, r.refID(t, st.Ref))
	case "diff":
		changes, err = eng.Diff(ctx, r.commitID(t, st.From), r.commitID(t, st.To))
	case "history":
		history, err = eng.History(ctx, r.refID(t, st.Ref))
	case "entityHistory":
		entityHistory, err = eng.EntityHistory(ctx, st.Root, st.Kind, st.Key)
		entityAware = true
	case "discard":
		err = eng.Discard(ctx, actor, r.refID(t, st.Ref), r.version(t, st, st.Ref))
	case "rows":
		err = r.store.Transact(ctx, func(ctx context.Context, tx storage.Tx) error {
			var err error
			rows, err = tx.Rows(ctx, st.Kind, r.refID(t, st.Ref))
			return err
		})
	case "patches":
		err = r.store.Transact(ctx, func(ctx context.Context, tx storage.Tx) error {
			var err error
			patches, err = tx.Patches(ctx, []string{r.commitID(t, st.Commit)})
			return err
		})
	case "sql":
		args := make([]any, len(st.Args))
		for i, arg := range st.Args {
			args[i] = r.sqlArg(t, arg)
		}
		statement := st.Statement[r.backend]
		switch {
		case r.backend == sqliteBackend:
			rows, err = r.sqliteSQL(ctx, statement, args, st.Expect.Rows != nil)
		case st.Expect.Rows != nil:
			rows, err = r.queryRows(ctx, statement, args)
		default:
			_, err = r.conn.Exec(ctx, statement, args...)
		}
	default:
		r.fatalf(t, "unknown op %q", st.Op)
	}

	if st.Expect.Error != "" {
		if err == nil {
			r.fatalf(t, "succeeded, want error %s", st.Expect.Error)
		}
		if code := engine.ErrorCode(err); code != st.Expect.Error {
			r.fatalf(t, "error %q (%v), want %s", code, err, st.Expect.Error)
		}
		return
	}
	if err != nil {
		r.fatalf(t, "%v", err)
	}
	if ref != nil {
		r.trackRef(*ref)
	}
	if commit != nil && st.As != "" && st.Op != "createPrimary" && st.Op != "branch" {
		r.commits[st.As] = *commit
	}

	x := st.Expect
	if x.Ref != nil {
		if ref == nil {
			r.fatalf(t, "expects a ref, and %s returns none", st.Op)
		}
		r.checkRef(t, *ref, *x.Ref)
	}
	if len(x.Commit) > 0 {
		if !commitAware {
			r.fatalf(t, "expects a commit, and %s returns none", st.Op)
		}
		r.checkCommit(t, commit, x.Commit)
	}
	if x.Saved != nil {
		r.checkTree(t, "saved", saved, x.Saved)
	}
	if x.Tree != nil || x.ContentHash != "" || x.ContentHashOf != "" || x.Findings != nil {
		if tree == nil {
			r.fatalf(t, "expects a tree, and %s returns none", st.Op)
		}
		if x.Tree != nil {
			r.checkTree(t, "tree", tree.Tree, x.Tree)
		}
		r.checkHash(t, tree.ContentHash, x.ContentHash, x.ContentHashOf)
		if x.Findings != nil {
			r.checkList(t, "findings", toRows(t, tree.Findings), *x.Findings)
		}
	}
	if x.Conflicts != nil {
		r.checkList(t, "conflicts", toRows(t, conflicts), *x.Conflicts)
	} else if len(conflicts) > 0 {
		r.fatalf(t, "merge left conflicts %s, and the step expects none", mustJSON(t, conflicts))
	}
	if x.Changes != nil {
		r.checkList(t, "changes", toRows(t, changes), *x.Changes)
	}
	if x.Commits != nil {
		var got []string
		for _, c := range history {
			got = append(got, r.commitName(c.ID))
		}
		if !reflect.DeepEqual(got, *x.Commits) && !(len(got) == 0 && len(*x.Commits) == 0) {
			r.fatalf(t, "history %q, want %q", got, *x.Commits)
		}
	}
	if x.EntityHistory != nil {
		if !entityAware {
			r.fatalf(t, "expects an entity's history, and %s returns none", st.Op)
		}
		got, want := []entityChangeExpect{}, []entityChangeExpect{}
		for _, change := range entityHistory {
			got = append(got, entityChangeExpect{Commit: r.commitName(change.Commit.ID), Operation: change.Operation})
		}
		for _, entry := range *x.EntityHistory {
			want = append(want, entityChangeExpect{Commit: entry.Commit, Operation: entry.Operation})
		}
		if !reflect.DeepEqual(got, want) {
			r.fatalf(t, "entity history %+v, want %+v", got, want)
		}
		for i, entry := range *x.EntityHistory {
			row := entityHistory[i].Row
			switch {
			case len(entry.Row) == 0:
			case string(entry.Row) == "null":
				if row != nil {
					r.fatalf(t, "entity history[%d] has the row %s, and the step expects none", i, row)
				}
			case row == nil:
				r.fatalf(t, "entity history[%d] has no row, want %s", i, entry.Row)
			default:
				var wantRow partialRow
				if err := json.Unmarshal(entry.Row, &wantRow); err != nil {
					r.fatalf(t, "entity history[%d] row expectation %s: %v", i, entry.Row, err)
				}
				r.checkList(t, fmt.Sprintf("entity history[%d] row", i), []json.RawMessage{row}, []partialRow{wantRow})
			}
		}
	}
	if x.Rows != nil {
		if st.Op != "sql" {
			sortRows(t, rows, "entity_key")
		}
		r.checkList(t, "rows", rows, *x.Rows)
	}
	if x.Snapshot != nil {
		sort.Slice(entries, func(i, j int) bool {
			if entries[i].Kind != entries[j].Kind {
				return entries[i].Kind < entries[j].Kind
			}
			return entries[i].EntityKey < entries[j].EntityKey
		})
		var got []json.RawMessage
		for _, e := range entries {
			got = append(got, mustJSON(t, map[string]any{"kind": e.Kind, "entityKey": e.EntityKey, "entityVersion": e.EntityVersion}))
		}
		r.checkList(t, "snapshot", got, *x.Snapshot)
	}
	if x.Release != nil {
		if release == nil {
			r.fatalf(t, "expects a release, and %s returns none", st.Op)
		}
		if got := r.commitName(release.Commit); got != x.Release.Commit {
			r.fatalf(t, "the release names commit %q, want %q", got, x.Release.Commit)
		}
		if x.Release.Version != nil && release.Version != *x.Release.Version {
			r.fatalf(t, "release version %d, want %d", release.Version, *x.Release.Version)
		}
	}
	if x.Report != nil {
		if report == nil {
			r.fatalf(t, "expects a report, and %s returns none", st.Op)
		}
		r.checkList(t, "report", []json.RawMessage{mustJSON(t, report)}, []partialRow{x.Report})
	}
	if x.Patches != nil {
		sort.Slice(patches, func(i, j int) bool {
			if patches[i].Kind != patches[j].Kind {
				return patches[i].Kind < patches[j].Kind
			}
			return patches[i].EntityKey < patches[j].EntityKey
		})
		var got []json.RawMessage
		for _, p := range patches {
			got = append(got, mustJSON(t, map[string]any{"kind": p.Kind, "entityKey": p.EntityKey, "operation": p.Operation, "entityVersion": p.EntityVersion}))
		}
		r.checkList(t, "patches", got, *x.Patches)
	}
}

// queryRows runs an sql step's statement and returns its rows in the order
// the statement returns them, each a JSON object of its columns. Every
// column is read as text, so the statement casts what it selects.
func (r *runner) queryRows(ctx context.Context, statement string, args []any) ([]json.RawMessage, error) {
	result, err := r.conn.Query(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	defer result.Close()
	var out []json.RawMessage
	for result.Next() {
		fields := result.FieldDescriptions()
		texts := make([]*string, len(fields))
		dest := make([]any, len(fields))
		for i := range texts {
			dest[i] = &texts[i]
		}
		if err := result.Scan(dest...); err != nil {
			return nil, fmt.Errorf("read a row as text (cast every column in the statement): %w", err)
		}
		row := map[string]*string{}
		for i, field := range fields {
			row[field.Name] = texts[i]
		}
		text, err := json.Marshal(row)
		if err != nil {
			return nil, err
		}
		out = append(out, text)
	}
	return out, result.Err()
}

// holdSweepLock takes the graph's sweep lock through the adapter in a
// transaction of another connection, and keeps it open until
// releaseSweepLock.
func (r *runner) holdSweepLock(t *testing.T) {
	t.Helper()
	if r.backend == sqliteBackend {
		r.fatalf(t, "the sweep lock steps run on postgres only: under SQLite's one writer no transaction holds the lock while a sweep runs")
	}
	if r.holder != nil {
		r.fatalf(t, "the sweep lock is already held")
	}
	other, err := pgx.ConnectConfig(r.ctx, r.config)
	if err != nil {
		r.fatalf(t, "connect: %v", err)
	}
	t.Cleanup(func() { _ = other.Close(context.Background()) })
	holder, err := other.Begin(r.ctx)
	if err != nil {
		r.fatalf(t, "begin: %v", err)
	}
	r.holder = holder
	locked := false
	err = r.adapter.Storage(postgres.Pgx(holder)).Transact(r.ctx, func(ctx context.Context, tx storage.Tx) error {
		var err error
		locked, err = tx.SweepLock(ctx)
		return err
	})
	if err != nil || !locked {
		r.fatalf(t, "take the sweep lock: %v (locked %t)", err, locked)
	}
}

// sqlArg is an sql step's argument: an id, hyphenated on Postgres and in
// its canonical form on SQLite, as the layout stores it.
func (r *runner) sqlArg(t *testing.T, arg sqlArg) string {
	t.Helper()
	var id string
	switch {
	case arg.UUID != "":
		id = arg.UUID
	case arg.Ref != "":
		id = r.refID(t, arg.Ref)
	case arg.Commit != "":
		id = r.commitID(t, arg.Commit)
	default:
		r.fatalf(t, "an sql argument names a uuid, a ref or a commit")
	}
	if r.backend == sqliteBackend {
		return id
	}
	return hyphenated(t, id)
}

// commitName is the name an earlier step bound a commit to, or its id.
func (r *runner) commitName(id string) string {
	for name, c := range r.commits {
		if c.ID == id {
			return name
		}
	}
	return "id:" + id
}

func (r *runner) refName(id string) string {
	for name, ref := range r.refs {
		if ref.ID == id {
			return name
		}
	}
	return "id:" + id
}

// checkName compares an id with an expectation that names a ref or a
// commit, or is null for none.
func (r *runner) checkName(t *testing.T, what, id string, want json.RawMessage, name func(string) string) {
	t.Helper()
	if len(want) == 0 {
		return
	}
	if string(want) == "null" {
		if id != "" {
			r.fatalf(t, "%s is %s, want none", what, name(id))
		}
		return
	}
	var wantName string
	if err := json.Unmarshal(want, &wantName); err != nil {
		r.fatalf(t, "%s expectation %s: %v", what, want, err)
	}
	if id == "" || name(id) != wantName {
		r.fatalf(t, "%s is %q, want %q", what, name(id), wantName)
	}
}

func (r *runner) checkRef(t *testing.T, got storage.Ref, want refExpect) {
	t.Helper()
	if want.Version != nil && got.Version != *want.Version {
		r.fatalf(t, "ref version %d, want %d", got.Version, *want.Version)
	}
	if want.Sealed != nil && got.Sealed != *want.Sealed {
		r.fatalf(t, "ref sealed %t, want %t", got.Sealed, *want.Sealed)
	}
	if want.Name != nil && got.Name != *want.Name {
		r.fatalf(t, "ref name %q, want %q", got.Name, *want.Name)
	}
	r.checkName(t, "the ref's parent", got.Parent, want.Parent, r.refName)
	r.checkName(t, "the ref's base", got.Base, want.Base, r.commitName)
	r.checkName(t, "the ref's head", got.Head, want.Head, r.commitName)
}

func (r *runner) checkCommit(t *testing.T, got *storage.Commit, raw json.RawMessage) {
	t.Helper()
	if string(raw) == "null" {
		if got != nil {
			r.fatalf(t, "wrote commit %s, want none", got.ID)
		}
		return
	}
	if got == nil {
		r.fatalf(t, "wrote no commit, want one")
	}
	var want commitExpect
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&want); err != nil {
		r.fatalf(t, "commit expectation: %v", err)
	}
	if want.Ref != nil && r.refName(got.Ref) != *want.Ref {
		r.fatalf(t, "commit ref %q, want %q", r.refName(got.Ref), *want.Ref)
	}
	r.checkName(t, "the commit's parent", got.Parent, want.Parent, r.commitName)
	if want.Message != nil && got.Message != *want.Message {
		r.fatalf(t, "commit message %q, want %q", got.Message, *want.Message)
	}
	if len(want.Sequence) > 0 {
		gotSequence := "null"
		if got.Sequence != nil {
			gotSequence = fmt.Sprint(*got.Sequence)
		}
		if gotSequence != string(want.Sequence) {
			r.fatalf(t, "commit sequence %s, want %s", gotSequence, want.Sequence)
		}
	}
	if want.SchemaEpoch != nil && got.SchemaEpoch != *want.SchemaEpoch {
		r.fatalf(t, "commit schema epoch %d, want %d", got.SchemaEpoch, *want.SchemaEpoch)
	}
	if want.CreatedAt != nil && got.CreatedAt != *want.CreatedAt {
		r.fatalf(t, "commit createdAt %q, want %q", got.CreatedAt, *want.CreatedAt)
	}
	r.checkHash(t, got.ContentHash, want.ContentHash, want.ContentHashOf)
}

func (r *runner) checkHash(t *testing.T, got, want, wantOf string) {
	t.Helper()
	if want != "" && got != want {
		r.fatalf(t, "content hash %s, want %s", got, want)
	}
	if wantOf != "" {
		commit, ok := r.commits[wantOf]
		if !ok {
			r.fatalf(t, "no commit is named %q", wantOf)
		}
		if got != commit.ContentHash {
			r.fatalf(t, "content hash %s, want %s's, %s", got, wantOf, commit.ContentHash)
		}
	}
}

// checkTree compares every kind of a tree with the expected rows: the same
// kinds, and per kind the same number of rows in the same order, each with
// the listed columns' values.
func (r *runner) checkTree(t *testing.T, what string, got engine.Tree, want map[string][]partialRow) {
	t.Helper()
	for kind := range got {
		if _, ok := want[kind]; !ok {
			r.fatalf(t, "%s has %s rows %s, and the step expects none", what, kind, mustJSON(t, got[kind]))
		}
	}
	for kind, rows := range want {
		r.checkList(t, what+" "+kind, got[kind], rows)
	}
}

// checkList compares a list of JSON objects with expected ones: the same
// length, and each object with the listed members' values.
func (r *runner) checkList(t *testing.T, what string, got []json.RawMessage, want []partialRow) {
	t.Helper()
	if len(got) != len(want) {
		r.fatalf(t, "%s: %d, want %d: %s", what, len(got), len(want), mustJSON(t, got))
	}
	for i := range want {
		var members map[string]json.RawMessage
		if err := json.Unmarshal(got[i], &members); err != nil {
			r.fatalf(t, "%s[%d]: %v", what, i, err)
		}
		for column, value := range want[i] {
			have, ok := members[column]
			if !ok && string(value) == "null" {
				continue
			}
			if !ok || !sameJSON(t, have, value) {
				r.fatalf(t, "%s[%d].%s is %s, want %s (%s)", what, i, column, have, value, got[i])
			}
		}
	}
}

// sameJSON compares two JSON values: numbers by their text, objects by
// their members.
func sameJSON(t *testing.T, a, b json.RawMessage) bool {
	t.Helper()
	decode := func(raw json.RawMessage) any {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		var v any
		if err := d.Decode(&v); err != nil {
			t.Fatalf("decode %s: %v", raw, err)
		}
		return v
	}
	return reflect.DeepEqual(decode(a), decode(b))
}

func toRows[T any](t *testing.T, values []T) []json.RawMessage {
	t.Helper()
	out := make([]json.RawMessage, len(values))
	for i, v := range values {
		out[i] = mustJSON(t, v)
	}
	return out
}

func sortRows(t *testing.T, rows []json.RawMessage, column string) {
	t.Helper()
	key := func(raw json.RawMessage) string {
		var members map[string]json.RawMessage
		if err := json.Unmarshal(raw, &members); err != nil {
			t.Fatal(err)
		}
		return string(members[column])
	}
	sort.SliceStable(rows, func(i, j int) bool { return key(rows[i]) < key(rows[j]) })
}

// hyphenated writes a UUID given in its canonical form (base62) as the
// hyphenated text Postgres reads.
func hyphenated(t *testing.T, id string) string {
	t.Helper()
	n := new(big.Int)
	for _, c := range []byte(id) {
		digit := strings.IndexByte(base62Alphabet, c)
		if digit < 0 {
			t.Fatalf("%q is not a UUID in its canonical form", id)
		}
		n.Mul(n, big.NewInt(62))
		n.Add(n, big.NewInt(int64(digit)))
	}
	hex := fmt.Sprintf("%032x", n)
	return hex[0:8] + "-" + hex[8:12] + "-" + hex[12:16] + "-" + hex[16:20] + "-" + hex[20:32]
}

const base62Alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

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
