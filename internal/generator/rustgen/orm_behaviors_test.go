package rustgen

import (
	_ "embed"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/loader/tenancy"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

//go:embed testdata/orm/workflow_rules.rs
var workflowRulesTest string

//go:embed testdata/orm/note_rules.rs
var noteRulesTest string

// TestRepositoriesWriteABehaviorTableThroughTheCore generates the Rust
// types of fixture-workflow-db, whose tables' fields are Workflows, with
// their repositories on both dialects (D103, D116), and runs the
// repositories over the SQLite DDL the build writes and, on the Postgres at
// SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL, over its Postgres DDL: a create
// starts each Workflow in its initial state, stamped, at version 1; an
// update writes the row's own fields, moves the version and stamps nothing
// a behavior owns, and one that names an owned field is the core's refusal;
// an update of many rows runs the core's update of each; an upsert reads
// whether its key is held, then runs the core's create or update, and one
// whose update sets no field writes nothing; a Workflow's transition runs
// as an operation of its member, vetoed or forbidden as the core refuses
// it; a delete and a hard delete remove the row; a key no row holds is not
// found; and a client outside a transaction is refused by name on
// Postgres. The types crate binds the core through
// superschematic-rules-adapter, by path.
//
// It needs cargo, which it skips without, and runs outside -short. Without
// the database the Postgres half is skipped, and the test says so.
func TestRepositoriesWriteABehaviorTableThroughTheCore(t *testing.T) {
	runBehaviorRepositories(t, "fixture-workflow-db", "workflow_rules", workflowRulesTest)
}

// TestRepositoriesUpsertABehaviorTableThroughTheCore runs the Rust
// repositories of fixture-approvals-db's Note, whose Constants and
// StateRules guard its updates (D104), on both dialects, the cases
// TestNoteUpsertsOnPostgres holds the Go ORM's upserts to: an upsert of a
// new slug is the core's create; one of a held slug is the core's update,
// so a change of a constant, a move of a one-way field back and a change of
// a draft's frozen body by a caller its rule does not name are refused and
// write nothing, and a caller holding notes.admin may change a constant;
// only if changed, an update of the values a note holds leaves it as it
// was; and an upsert of a deleted note's slug is not found. An update of
// many notes is held to the same guards, a note at a time, and a hard
// delete removes a live note through the core and a deleted one by the
// repository's own statement.
//
// It needs cargo, which it skips without, and runs outside -short. Without
// the database the Postgres half is skipped, and the test says so.
func TestRepositoriesUpsertABehaviorTableThroughTheCore(t *testing.T) {
	runBehaviorRepositories(t, "fixture-approvals-db", "note_rules", noteRulesTest)
}

//go:embed testdata/orm/pool_rules.rs
var poolRulesTest string

// TestRepositoriesTypeEachBehaviorOperation runs fixture-pool-db's
// Account, which implements Pool and Budget, through the typed methods
// src/orm.rs writes per behavior operation (D103, D116), on both dialects:
// the repositories open a struct of each use's operations
// (account_pool(), account_budget()), Pool's pick runs on the table as a
// whole, a command without a row (D104), with its parameters and its
// result typed, and Budget's reserve on a row, refused past its limit.
// TestRepositoriesWriteABehaviorTableThroughTheCore runs a Workflow's
// typed transition.
//
// It needs cargo, which it skips without, and runs outside -short. Without
// the database the Postgres half is skipped, and the test says so.
func TestRepositoriesTypeEachBehaviorOperation(t *testing.T) {
	runBehaviorRepositories(t, "fixture-pool-db", "pool_rules", poolRulesTest)
}

//go:embed testdata/orm/seats_rules.rs
var seatsRulesTest string

// TestRepositoriesTypeAReconcilesObservedState runs fixture-seats-db's
// Sandbox, whose observed field is a Reconcile of its status Workflow
// (D104), on both dialects: the row's observed is the Reconcile's state,
// SandboxObservedState, None before the first observation, as the status
// beside it is its Workflow's; an observation's state is the row's
// observed after it, and the filter of observed takes its states, as
// TypeScript's repositories type observed as the states' literals (tsgen's
// seatsCheck).
//
// It needs cargo, which it skips without, and runs outside -short. Without
// the database the Postgres half is skipped, and the test says so.
func TestRepositoriesTypeAReconcilesObservedState(t *testing.T) {
	runBehaviorRepositories(t, "fixture-seats-db", "seats_rules", seatsRulesTest)
}

//go:embed testdata/orm/payments_rules.rs
var paymentsRulesTest string

// TestRepositoriesTypePaymentsState runs fixture-payments-db's Order and
// Refund, whose Payments state is an enum Payments' narrowing writes in
// place (D104), on both dialects: the row's paymentsState is
// OrderPaymentsState, named for the use's base and the field as the Go
// types name it, unpaid on a new order and pending once a payment is open,
// and the filter of paymentsState takes its states, as TypeScript's
// repositories type it as the states' literals. Holds' state takes the
// same path (CheckoutHoldsState), which ormgen's compile check holds.
//
// It needs cargo, which it skips without, and runs outside -short. Without
// the database the Postgres half is skipped, and the test says so.
func TestRepositoriesTypePaymentsState(t *testing.T) {
	runBehaviorRepositories(t, "fixture-payments-db", "payments_rules", paymentsRulesTest)
}

//go:embed testdata/orm/aliased_rules.rs
var aliasedRulesTest string

// TestRepositoriesMergeAnAliasedTable runs fixture-aliased-db's Company,
// whose name is an Aliased field and which implements Mergeable (D147), on
// both dialects: a name another company holds, as a name or an alias, is
// refused, naming nothing of that company; a rename keeps the old name as an
// alias, which resolve finds; a removed alias and a deleted company's
// names are freed; and merge_into, on SQLite and on Postgres, moves the
// aliases of the company merged away, its name among them, its names and
// its contacts to the one that stays, deletes it through the core, and
// refuses a merge of a company into itself and one of a company gone.
//
// It needs cargo, which it skips without, and runs outside -short. Without
// the database the Postgres half is skipped, and the test says so.
func TestRepositoriesMergeAnAliasedTable(t *testing.T) {
	runBehaviorRepositories(t, "fixture-aliased-db", "aliased_rules", aliasedRulesTest)
}

//go:embed testdata/orm/merge_rules.rs
var mergeRulesTest string

// TestRepositoriesMergeOnSQLiteAndPostgres runs merge_into of
// fixture-merge-sqlite-db's Label and Customer (D147) on both dialects, the
// tables of fixture-merge-db but LabelSlot, whose index makes nulls
// collide, which SQLite cannot hold: a row a
// unique index would refuse once repointed is deleted, softly where the
// index holds live rows alone, one an index over an expression would
// refuse among them, the rest repointed with who changed them; the row
// merged away is deleted softly, or through the core for a Customer, whose
// status is a Workflow; and a merge into itself, into a row under it and
// of a row gone is refused and writes nothing, and a table that does not
// implement Mergeable has none.
//
// It needs cargo, which it skips without, and runs outside -short. Without
// the database the Postgres half is skipped, and the test says so.
func TestRepositoriesMergeOnSQLiteAndPostgres(t *testing.T) {
	runBehaviorRepositoriesWith(t, "fixture-merge-sqlite-db", "merge_rules", mergeRulesTest, true)
}

//go:embed testdata/orm/audience_rules.rs
var audienceRulesTest string

// audienceRulesCases are the cases audience_rules.rs runs, by name, each
// of which it prints as it starts it: ormgen's
// TestBehaviorOperationsKeepToTheCallerOnPostgres holds the Go ORM to the
// same ones, and TestHeldBehaviorTablesOnPostgres to the deriver's.
var audienceRulesCases = []string{
	"a private row's and a named row's behaviors are not found for a user outside their audience, and write nothing",
	"a private row's behaviors answer its owner",
	"a named row's behaviors answer the principals it names",
	"a party whose grant reaches the row runs its behaviors, and one whose grant reaches another row finds it not there",
	"an agent run reads a read-only row's conversation, and its moves and posts are not found",
	"a deriver fills a private note's summary, and another user still cannot read it",
	"pick answers a user no runner it does not see",
	"a pick keeps to whom its reads keep to, and a behavior caller alone keeps the pick to the runners it sees",
	"pick chooses among the runners its caller sees",
	"a ref block names a row its caller reads, and none it is kept from",
}

// TestRepositoriesKeepBehaviorOperationsToTheCaller runs
// fixture-audience-behaviors-db's Task, an @audience table whose status is
// a Workflow and which holds a conversation, on Postgres (D156, D181,
// D103): the repositories opened for a caller run a behavior operation on
// a row only for a caller who may write it, or for one that writes
// nothing (Comments' listMessages) one who sees it, as update_one and a
// read are held, and any other caller's is not found before the core runs
// and writes nothing. A private row answers its owner, a named row the
// principals it names, a party the row its grant names, and an agent run
// with read-only access its conversation's reads; the core reads the
// row's audience ids, a UUID[], as a list. A deriver, through repositories
// opened as its generated main.rs opens them, fills a private Note's
// Derived summary, which another user still cannot read (D146); and Pool's
// pick chooses among the runners the caller sees, by audience, team and
// grant (#1260). Every case of audienceRulesCases must run.
//
// It needs cargo, which it skips without, the database, and runs outside
// -short.
func TestRepositoriesKeepBehaviorOperationsToTheCaller(t *testing.T) {
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run the Rust repositories' behavior operations under per-record access against Postgres")
	}
	out := runBehaviorRepositoriesWith(t, "fixture-audience-behaviors-db", "audience_rules", audienceRulesTest, true)
	for _, name := range audienceRulesCases {
		if !strings.Contains(out, "case: "+name+"\n") {
			t.Errorf("the case %q did not run:\n%s", name, out)
		}
	}
}

//go:embed testdata/orm/audience_rules_sqlite.rs
var audienceRulesSQLiteTest string

// TestRepositoriesKeepBehaviorOperationsToTheCallerOnSQLite runs
// fixture-audience-behaviors-db's Task on a SQLite file (D156, D182, D201,
// #626), the cases of TestRepositoriesKeepBehaviorOperationsToTheCaller
// but the deriver's, which ormgen's
// TestBehaviorOperationsKeepToTheCallerOnSQLite runs over the Go
// repositories: the SQLite repositories opened for a caller run a behavior
// operation on a row only for a caller who may write it, or for a list
// one who sees it, and any other caller's is not found before the core
// runs and writes nothing; a private row answers its owner, a named row
// the principals it names, a party the row its grant names, an agent run
// with read-only access its conversation's reads; and Pool's pick chooses
// among the runners the caller sees (#1260).
//
// It needs cargo, which it skips without, and runs outside -short.
func TestRepositoriesKeepBehaviorOperationsToTheCallerOnSQLite(t *testing.T) {
	out := runBehaviorRepositoriesWith(t, "fixture-audience-behaviors-db", "audience_rules_sqlite", audienceRulesSQLiteTest, true)
	for _, name := range audienceRulesCases {
		if strings.HasPrefix(name, "a deriver") {
			continue
		}
		if !strings.Contains(out, "case: "+name+"\n") {
			t.Errorf("the case %q did not run on SQLite:\n%s", name, out)
		}
	}
	if !strings.Contains(out, "the repositories ran on SQLite") {
		t.Errorf("the SQLite cases did not finish:\n%s", out)
	}
}

//go:embed testdata/orm/merge_access_rules.rs
var mergeAccessRulesTest string

// TestRepositoriesMergeKeepToTheirCaller runs fixture-merge-access-db's
// labels, notes and brands on Postgres through repositories opened for a
// caller (D147, D156, D181), as ormgen's TestMergeIntoKeepsToTheCallerOnPostgres
// holds the Go ORM: a merge of a label the caller may not write, or into
// one, is not found; one that would repoint a note the caller may not write
// is refused, out_of_reach naming the table and no key of the note, and
// writes nothing, where repositories opened for no caller repoint it; a
// party merges two labels only when its grants reach the notes on the one
// merged away; and Aliased's resolve answers a party no row for a brand its
// grants do not reach, a name another brand holds is refused naming nothing
// of it, and a party whose grants reach two brands merges one into the
// other.
//
// It needs cargo, which it skips without, and runs outside -short. Without
// the database it compiles the cases and runs none, and says so.
func TestRepositoriesMergeKeepToTheirCaller(t *testing.T) {
	runBehaviorRepositoriesWith(t, "fixture-merge-access-db", "merge_access_rules", mergeAccessRulesTest, true)
}

//go:embed testdata/orm/tenancy_rules.rs
var tenancyRulesTest string

//go:embed testdata/orm/tenancy_merge_rules.rs
var tenancyMergeRulesTest string

// TestRepositoriesKeepABehaviorTablesRowToItsTenant holds a @tenantScoped
// table that composes behaviors to its tenant in the Rust repositories
// (#923, D103), as tsgen's TestTenantScopedBehaviorsEndToEnd holds the
// TypeScript repositories and ormgen's
// TestBehaviorIfVersionOnSQLiteKeepsTheTenantAndListOps the Go ones. It
// loads fixture-workflow-db, makes its Order a Workspace's, and runs
// tenancy_rules.rs over the repositories of both dialects: on SQLite,
// where the repository's statements alone keep a row to its tenant, and,
// on the Postgres at SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL, as a role
// row-level security holds and as the database's own, a superuser no
// policy holds. A Workflow transition, an update, a delete and a hard
// delete of a row answer the tenant the row is in, are not found for
// another tenant, in the words of a key no row holds, and are the
// repositories' NoTenant with none; the system actor's answer a row of
// any tenant.
//
// It needs cargo, which it skips without, and runs outside -short. Without
// the database the Postgres half is skipped, and the test says so.
func TestRepositoriesKeepABehaviorTablesRowToItsTenant(t *testing.T) {
	out := runBehaviorRepositoriesOf(t, "fixture-workflow-db", "tenancy_rules", tenancyRulesTest, false, func(schema *ir.Schema) {
		ofAWorkspace(schema, &ir.TenancyConfig{Table: "Workspace"})
		schema.Types["Order"].TenantScoped = true
		tenancy.Expand(schema)
	})
	if !strings.Contains(out, "the repositories ran on SQLite") {
		t.Errorf("the SQLite half did not finish:\n%s", out)
	}
}

// TestRepositoriesMergeWithinATenant holds a merge of a @tenantScoped
// table's rows to their tenant in the Rust repositories (#923, D147), as
// tsgen's TestTenantScopedMergeEndToEnd holds the TypeScript ones. It
// loads fixture-merge-sqlite-db, makes each of its tables a Workspace's
// (tenancy.defaultScoped), and runs tenancy_merge_rules.rs as
// TestRepositoriesKeepABehaviorTablesRowToItsTenant runs its cases: a
// merge folds two rows of one tenant, and one that names another tenant's
// row, as the row merged away or as the row that stays, is not found, in
// the words of a key no row holds, and writes nothing.
func TestRepositoriesMergeWithinATenant(t *testing.T) {
	out := runBehaviorRepositoriesOf(t, "fixture-merge-sqlite-db", "tenancy_merge_rules", tenancyMergeRulesTest, false, func(schema *ir.Schema) {
		ofAWorkspace(schema, &ir.TenancyConfig{Table: "Workspace", DefaultScoped: true})
		tenancy.Expand(schema)
	})
	if !strings.Contains(out, "the repositories ran on SQLite") {
		t.Errorf("the SQLite half did not finish:\n%s", out)
	}
}

// ofAWorkspace gives schema a Workspace, the @tenant table, and config,
// its tenancy.
func ofAWorkspace(schema *ir.Schema, config *ir.TenancyConfig) {
	schema.Tenancy = config
	schema.Types["Workspace"] = &ir.TypeDef{
		Name:   "Workspace",
		Role:   ir.RoleDBTable,
		Tenant: &ir.TenantDef{},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true, AutoGenerated: true},
			{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
}

// runBehaviorRepositories generates fixture's Rust types with both
// dialects' repositories and the core bound, holds the types crate to
// cargo clippy, and runs source, the test crate's tests/<name>.rs, over the
// SQLite DDL the build writes, at create.sql, and the Postgres DDL, at
// postgres/create.sql.
func runBehaviorRepositories(t *testing.T, fixture, name, source string) {
	t.Helper()
	runBehaviorRepositoriesWith(t, fixture, name, source, false)
}

// runBehaviorRepositoriesWith is runBehaviorRepositories, the test crate
// depending on the HTTP runtime's checkout as well when runtime is set,
// for a test that runs the runtime's own loops over the repositories, and
// returns what the cases printed.
func runBehaviorRepositoriesWith(t *testing.T, fixture, name, source string, runtime bool) string {
	t.Helper()
	return runBehaviorRepositoriesOf(t, fixture, name, source, runtime, nil)
}

// runBehaviorRepositoriesOf is runBehaviorRepositoriesWith over fixture as
// change leaves it, when change is given: the schema the loader read, with
// what a test adds to it.
func runBehaviorRepositoriesOf(t *testing.T, fixture, name, source string, runtime bool, change func(*ir.Schema)) string {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping the behavior tables' cargo test in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping the behavior tables' repositories")
	}
	paths := testpaths.Local(t)
	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(filepath.Join(fixturesDir, fixture), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", fixture, err)
	}
	if change != nil {
		change(schema)
	}
	root := testpaths.TempDir(t)
	typesDir := filepath.Join(root, "types", "rust", fixture)
	output, err := Generate(schema, Options{SchemaName: fixture, SQLite: true, Registry: reg})
	if err != nil {
		t.Fatalf("generate rust types: %v", err)
	}
	if output.ORM == nil || !output.ORM.Rules {
		t.Fatalf("%s's repositories write no table through the core", fixture)
	}
	if err := SetLocalPaths(output, paths, typesDir); err != nil {
		t.Fatal(err)
	}
	if !output.BindsRules() {
		t.Fatal("the types crate binds no core, with both of the behaviors' crates' paths set")
	}
	if err := WriteTypes(output, typesDir); err != nil {
		t.Fatal(err)
	}
	orm, err := os.ReadFile(filepath.Join(typesDir, "src", ORMFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"pub const RULES_LAYOUT: &str = ",
		"impl orm::sqlite::Rules for Rules {",
		"impl<C: CoreClient> orm::postgres::Rules<C> for Rules {",
	} {
		if !strings.Contains(string(orm), want) {
			t.Errorf("src/%s lacks %q", ORMFile, want)
		}
	}

	model, err := sqlmigrate.BuildModel(schema, sqlgen.Options{SchemaName: fixture}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatalf("the SQLite model of %s: %v", fixture, err)
	}
	sqliteDDL, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		t.Fatal(err)
	}
	ddl, err := sqlgen.Generate(schema, sqlgen.Options{SchemaName: fixture})
	if err != nil {
		t.Fatalf("generate the Postgres DDL: %v", err)
	}
	crateDir := filepath.Join(root, "server", "orm-behaviors")
	for _, dir := range []string{"src", "tests", "postgres"} {
		if err := os.MkdirAll(filepath.Join(crateDir, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := sqlgen.WriteDDL(ddl, filepath.Join(crateDir, "postgres")); err != nil {
		t.Fatalf("write the Postgres DDL: %v", err)
	}
	postgresDDL := filepath.Join(crateDir, "postgres", "create.sql")
	pgtest.WriteCreateSQL(t, postgresDDL, postgresDDL)
	lock, err := os.ReadFile(filepath.Join(paths.HTTPRuntimeRust, "Cargo.lock"))
	if err != nil {
		t.Fatalf("the HTTP runtime's lockfile: %v", err)
	}
	for file, content := range map[string]string{
		"Cargo.toml":            fmt.Sprintf(ormBehaviorsManifest, output.CrateName, filepath.ToSlash(typesDir), runtimeDependency(runtime, paths.HTTPRuntimeRust)),
		"Cargo.lock":            string(lock),
		"src/lib.rs":            "//! The behavior tables' repositories: see tests/.\n",
		"create.sql":            sqliteDDL,
		"tests/" + name + ".rs": source,
	} {
		if err := os.WriteFile(filepath.Join(crateDir, file), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = filepath.Join(root, "target")
	}
	// The types crate's own lints first, with the core bound on both
	// dialects, then the cases.
	clippy := exec.Command(cargo, "clippy", "--quiet", "--manifest-path", filepath.Join(typesDir, "Cargo.toml"), "--features", "postgres,sqlite", "--", "-D", "warnings")
	clippy.Dir = crateDir
	clippy.Env = append(os.Environ(), "CARGO_TARGET_DIR="+target)
	if out, err := clippy.CombinedOutput(); err != nil {
		t.Fatalf("cargo clippy of %s: %v\n%s", typesDir, err, out)
	}
	test := exec.Command(cargo, "test", "--quiet", "--", "--nocapture")
	test.Dir = crateDir
	test.Env = append(os.Environ(), "CARGO_TARGET_DIR="+target)
	out, err := test.CombinedOutput()
	if err != nil {
		t.Fatalf("cargo test in %s: %v\n%s", crateDir, err, out)
	}
	// A source of SQLite cases alone has no Postgres half.
	postgresHalf := strings.Contains(source, "the repositories ran on Postgres")
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") == "" {
		t.Log("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL is unset: the Postgres half did not run")
	} else if postgresHalf && !strings.Contains(string(out), "the repositories ran on Postgres") {
		t.Errorf("the Postgres half did not run:\n%s", out)
	}
	t.Logf("%s", out)
	return string(out)
}

// ormBehaviorsManifest is the test crate's Cargo.toml, given the types
// crate's name, its directory and its dependency on the HTTP runtime
// (runtimeDependency), which a case that runs the runtime's loops or opens
// the repositories for an access caller (D156) needs.
const ormBehaviorsManifest = `# The repositories of a database whose tables compose behaviors (D103,
# D116), over its generated Rust types, on both dialects.
[package]
name = "rustgen-orm-behaviors"
version = "0.0.0"
edition = "2021"
publish = false

[dev-dependencies]
serde = "1.0.228"
serde_json = "1.0.149"
tokio = { version = "1.52.2", features = ["macros", "rt"] }
db = { package = %q, path = %q, features = ["postgres", "sqlite"] }
%s
# Its own workspace, so no manifest above the test's directory claims it.
[workspace]
`

// runtimeDependency is the test crate's dependency on the HTTP runtime's
// checkout at dir, with its postgres feature, when runtime is set, and
// nothing otherwise.
func runtimeDependency(runtime bool, dir string) string {
	if !runtime {
		return ""
	}
	return fmt.Sprintf("superschematic-http-runtime = { path = %q, features = [\"postgres\"] }\n", filepath.ToSlash(dir))
}

// TestRepositoriesBindNoCoreWithoutTheBehaviorsCrates: a build whose
// naming file names neither of the unpublished crates the binding depends
// on writes a types crate that depends on neither and binds no core, and
// its src/orm.rs says which tables' writes are then refused, and why.
func TestRepositoriesBindNoCoreWithoutTheBehaviorsCrates(t *testing.T) {
	const fixture = "fixture-workflow-db"
	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(filepath.Join(fixturesDir, fixture), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", fixture, err)
	}
	output, err := Generate(schema, Options{SchemaName: fixture, SQLite: true, Registry: reg})
	if err != nil {
		t.Fatalf("generate rust types: %v", err)
	}
	dir := t.TempDir()
	if err := SetLocalPaths(output, naming.LocalPaths{}, dir); err != nil {
		t.Fatal(err)
	}
	if output.BindsRules() {
		t.Fatal("the types crate binds a core with neither of the behaviors' crates' paths set")
	}
	if err := WriteTypes(output, dir); err != nil {
		t.Fatal(err)
	}
	read := func(file string) string {
		data, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	manifest, orm := read("Cargo.toml"), read(filepath.Join("src", ORMFile))
	for _, crate := range []string{RulesAdapterCrate, RulesBehaviorsCrate} {
		if strings.Contains(manifest, crate) {
			t.Errorf("Cargo.toml depends on %s, which no path names", crate)
		}
	}
	for _, want := range []string{
		"//! Order and Shipment compose behaviors (D103), whose writes go",
		"`[paths] rules_adapter_rust` and `rules_behaviors_rust`",
		"pub status: OrderStatusState,",
		"pub status: Option<orm::Text<OrderStatusState>>,",
		"pub status: ShipmentStatusState,",
		"pub payment_status: ShipmentPaymentStatusState,",
		"pub payment_status: Option<orm::Text<ShipmentPaymentStatusState>>,",
	} {
		if !strings.Contains(orm, want) {
			t.Errorf("src/%s lacks %q", ORMFile, want)
		}
	}
	for _, unwanted := range []string{"RULES_LAYOUT", "pub struct Rules;"} {
		if strings.Contains(orm, unwanted) {
			t.Errorf("src/%s holds %q, and binds no core", ORMFile, unwanted)
		}
	}
}

func TestOptionalNullableBehaviorParamsUseOptionOption(t *testing.T) {
	for _, tc := range []struct {
		fixture string
		wants   []string
	}{
		{
			fixture: "fixture-pool-db",
			wants: []string{
				"fn deserialize_optional_nullable",
				"deserialize_optional_nullable(deserializer)",
				"pub rank: Option<Option<i64>>,",
				"pub vendor: Option<Option<String>>,",
				"if let Some(ref value) = self.rank {\n            state.serialize_field(\"rank\", value)?;\n        }",
			},
		},
		{
			fixture: "fixture-calendar-db",
			wants: []string{
				"fn deserialize_optional_nullable",
				"deserialize_optional_nullable(deserializer)",
				"if let Some(ref value) = self.time_zone {\n            state.serialize_field(\"timeZone\", value)?;\n        }",
				"\"timeZone\" => Ok(Field::F",
				"pub hours: Option<Option<DeskCalendarSetOpeningHoursParamsHours>>,",
				"pub time_zone: Option<Option<String>>,",
			},
		},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			reg := registry.New(naming.Default())
			schema, err := loader.LoadService(filepath.Join(fixturesDir, tc.fixture), loader.WithRegistry(reg))
			if err != nil {
				t.Fatalf("load %s: %v", tc.fixture, err)
			}
			output, err := Generate(schema, Options{SchemaName: tc.fixture, SQLite: true, Registry: reg})
			if err != nil {
				t.Fatalf("generate rust types: %v", err)
			}
			dir := t.TempDir()
			if err := SetLocalPaths(output, naming.LocalPaths{}, dir); err != nil {
				t.Fatal(err)
			}
			if err := WriteTypes(output, dir); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(dir, "src", ORMFile))
			if err != nil {
				t.Fatal(err)
			}
			orm := string(data)
			for _, want := range tc.wants {
				if !strings.Contains(orm, want) {
					t.Errorf("%s src/%s lacks %q", tc.fixture, ORMFile, want)
				}
			}
		})
	}
}
