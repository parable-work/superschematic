package rustgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
	"github.com/parable-work/superschematic/loader"
)

// TestVersionGraphFacadeOnPostgres generates fixture-version-graph-db's
// Rust types crate, whose src/versiongraph_recipe.rs is the Recipe graph's
// typed facade over the version graph's Rust engine, and runs its tests in
// it against the Postgres SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL
// names. Each test creates a database of its own there and drops it after:
// the graph's sweep lock is an advisory lock, which Postgres keys to the
// database, and go test runs pygen's, tsgen's and ormgen's facade tests,
// which sweep the same graph, beside this one. The variable's role must be
// able to create databases. The first saves a Tasting, whose columns hold a
// value of every class a descriptor names, commits it and reads it back
// from the save and from the commit: each field comes back as the typed
// value of its canonical form. The second merges, resolves a typed
// conflict, diffs, releases, rebases and sweeps through the facade. Another
// branches a change set at an older commit and reads an entity's history
// with each entry's typed row, and the last holds a merge's conflicts to
// the typed value's field names: a field whose column has another name, a
// group of fields and a kind that is one unit, each settled by a
// resolution keyed as its conflict was. The crate is generated with an
// import permission (#1043): a save_with, a commit and a merge are written
// at the time a caller holding it names, and refused as import_forbidden
// without it.
//
// The crate is built with its postgres feature, so the test that arranges
// parts, which releases them, reads recipe_part_released through the generated
// repository of PartReleased too, which only reads (D139).
func TestVersionGraphFacadeOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the compiled facade in -short mode")
	}
	dsn := os.Getenv("SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL to run the version graph facade against Postgres")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the compiled facade")
	}
	const service = "fixture-version-graph-db"
	schema, err := loader.LoadService(filepath.Join(fixturesDir, service))
	if err != nil {
		t.Fatalf("load %s: %v", service, err)
	}
	// The crate is generated as a DB service that names an import
	// permission generates it (#1043).
	output, err := Generate(schema, Options{
		SchemaName: service,
		Actor:      sqlutil.Actor{ImportPermission: "recipes.import"},
		Clock:      codegen.FixedClock(time.Unix(0, 0).UTC()),
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	ddl, err := sqlgen.Generate(schema, sqlgen.Options{SchemaName: service})
	if err != nil {
		t.Fatalf("generate the DDL: %v", err)
	}
	// The manifest's path dependencies are relative to the crate, so the
	// crate's directory is the real one, not a symlink to it.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlgen.WriteDDL(ddl, filepath.Join(root, "sql")); err != nil {
		t.Fatalf("write the DDL: %v", err)
	}
	createSQL := filepath.Join(root, "sql", "create.sql")
	pgtest.WriteCreateSQL(t, createSQL, createSQL)
	outDir := filepath.Join(root, output.CrateName)
	paths := testpaths.Local(t)
	if err := SetLocalPaths(output, paths, outDir); err != nil {
		t.Fatal(err)
	}
	if err := WriteTypes(output, outDir); err != nil {
		t.Fatalf("write types: %v", err)
	}
	manifest := filepath.Join(outDir, "Cargo.toml")
	cargoToml, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	cargoToml = append(cargoToml, []byte(`
[dev-dependencies]
serde_json = "1.0"
tokio = { version = "1", features = ["macros", "rt-multi-thread"] }
tokio-postgres = "0.7.18"
`)...)
	if err := os.WriteFile(manifest, cargoToml, 0o644); err != nil {
		t.Fatal(err)
	}
	testsDir := filepath.Join(outDir, "tests")
	if err := os.Mkdir(testsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	crate := strings.ReplaceAll(output.CrateName, "-", "_")
	source := strings.ReplaceAll(versionGraphFacadeTest, "CRATE", crate)
	if err := os.WriteFile(filepath.Join(testsDir, "facade.rs"), []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	// The crate's postgres feature builds src/orm.rs, whose repository of
	// PartReleased a test reads the released rows through (D139).
	cmd := exec.Command(cargo, "test", "--test", "facade", "--features", "postgres")
	cmd.Dir = outDir
	cmd.Env = append(os.Environ(),
		"CARGO_TARGET_DIR="+filepath.Join(root, "target"),
		"FACADE_DDL="+createSQL,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the generated facade's tests: %v\n%s", err, out)
	}
	for _, test := range []string{
		"facade_keeps_every_class",
		"facade_arranges_a_kind_ordered_by_a_string_key",
		"facade_merges_releases_rebases_and_sweeps",
		"facade_branches_at_a_base_commit_and_lists_an_entitys_rows",
		"facade_names_a_conflicts_unit_by_field",
		"facade_writes_at_the_time_a_caller_holding_the_import_permission_names",
	} {
		if !strings.Contains(string(out), "test "+test+" ... ok") {
			t.Fatalf("the generated crate did not run %s:\n%s", test, out)
		}
	}
	t.Logf("the generated crate ran its six facade tests against Postgres")
}

// versionGraphFacadeTest is the generated crate's tests/facade.rs; CRATE is
// the crate's name as Rust spells it.
const versionGraphFacadeTest = `use std::str::FromStr;
use std::time::Duration;

use serde_json::{json, Value};
use superschematic_versiongraph_engine::postgres::TokioPostgres;
use superschematic_versiongraph_engine::{CommitOptions, SaveOptions, SweepOptions, Take};
use CRATE::*;

fn uuid(text: &str) -> IdentityUUID {
    IdentityUUID::from_str(text).expect("a UUID")
}

/// Drops a test's database when the test ends, and when it panics.
struct DropDatabase {
    dsn: String,
    name: String,
}

impl Drop for DropDatabase {
    fn drop(&mut self) {
        let (dsn, name) = (self.dsn.clone(), self.name.clone());
        let _ = std::thread::spawn(move || {
            let runtime = tokio::runtime::Builder::new_current_thread().enable_all().build().expect("a runtime");
            runtime.block_on(async {
                let (client, connection) = tokio_postgres::connect(&dsn, tokio_postgres::NoTls).await.expect("connect");
                tokio::spawn(connection);
                let _ = client.batch_execute(&format!("DROP DATABASE IF EXISTS {name} WITH (FORCE)")).await;
            });
        })
        .join();
    }
}

/// A database of its own holding the fixture's DDL and a Bread recipe, and
/// the Recipe graph over a connection to it. The graph's sweep lock is an
/// advisory lock, which Postgres keys to the database, not to a schema; go
/// test runs the other languages' facade tests beside these, and in a
/// database they shared, their sweeps would make this one's skip.
async fn graph(name: &str) -> (RecipeGraph, tokio_postgres::Client, IdentityUUID, DropDatabase) {
    let dsn = std::env::var("SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL").expect("the database");
    let ddl = std::fs::read_to_string(std::env::var("FACADE_DDL").expect("the DDL")).expect("read the DDL");
    let connect = |database: Option<String>| {
        let dsn = dsn.clone();
        async move {
            let mut config: tokio_postgres::Config = dsn.parse().expect("the database URL");
            if let Some(database) = database {
                config.dbname(database);
            }
            let (client, connection) = config.connect(tokio_postgres::NoTls).await.expect("connect");
            tokio::spawn(connection);
            client
        }
    };
    let admin = connect(None).await;
    let nanos = std::time::SystemTime::now().duration_since(std::time::UNIX_EPOCH).expect("clock").as_nanos();
    let database = format!("vg_rust_facade_{name}_{nanos}_{}", std::process::id());
    admin.batch_execute(&format!("CREATE DATABASE {database}")).await.expect("create the database");
    let dropper = DropDatabase { dsn: dsn.clone(), name: database.clone() };
    let sql = connect(Some(database.clone())).await;
    sql.batch_execute(&ddl).await.expect("apply the DDL");
    let root = IdentityUUID::new_v4();
    sql.execute(
        "INSERT INTO recipe (id, title, created_by) VALUES ($1::text::uuid, 'Bread', $2::text::uuid)",
        &[&root.to_uuid().to_string(), &cook().to_uuid().to_string()],
    )
    .await
    .expect("insert the recipe");
    let graph = RecipeGraph::postgres(TokioPostgres::new(connect(Some(database)).await)).expect("the graph");
    (graph, sql, root, dropper)
}

fn cook() -> IdentityUUID {
    uuid("5f0c3a52-8a5e-4c1b-9d1e-2f6f1b7c8d90")
}

fn janitor() -> IdentityUUID {
    uuid("3c9a7e21-6b4d-4f8a-9e2c-5d1b7a3f6e08")
}

fn fields(tasting: &Tasting) -> serde_json::Map<String, Value> {
    match serde_json::to_value(tasting).expect("serialize") {
        Value::Object(fields) => fields,
        other => panic!("a tasting serializes as {other}"),
    }
}

#[tokio::test]
async fn facade_keeps_every_class() {
    let (graph, _sql, root, _database) = graph("classes").await;
    let main = graph.create_primary(&cook(), &root, "main").await.expect("create_primary");
    let draft = graph.branch(&cook(), &uuid(&main.id), "tastings").await.expect("branch");
    let input = Tasting {
        id: None,
        recipe: None,
        taster: uuid("0e7d4b1a-3c2f-4a6e-8b9d-1f2e3d4c5b6a"),
        salty: true,
        score: 4.5,
        servings: 9007199254740991,
        tasted_on: "2026-09-01".to_owned(),
        tasted_at: serde_json::from_value(json!("2026-09-01T12:30:00.25+02:00")).expect("a date-time"),
        served_at: "18:30".to_owned(),
        rested: "1.5ms".to_owned(),
        verdict: Verdict::Tweak,
        remarks: json!({"crumb": "open", "crust": [1, 2.5]}),
        tags: vec!["sour".to_owned(), "a \"quoted\" tag".to_owned()],
        helpers: vec![cook()],
        bites: vec![vec![1, 2], vec![3]],
        entity_key: None,
        r#ref: None,
        deleted_on_ref: false,
        version: 0,
    };
    // Each field comes back as the typed value of its canonical form: an
    // instant in UTC, a time of day as HH:MM:SS, a duration in the scalar
    // core's form; the rest as it was.
    let mut want = input.clone();
    want.tasted_at = serde_json::from_value(json!("2026-09-01T10:30:00.25Z")).expect("a date-time");
    want.served_at = "18:30:00".to_owned();
    want.rested = "1500us".to_owned();
    want.version = 1;
    let want = fields(&want);
    let edits = RecipeEdits {
        tasting: RecipeKindEdits { upsert: vec![input.clone()], ..RecipeKindEdits::default() },
        ..RecipeEdits::default()
    };
    let saved = graph.save(&cook(), &uuid(&draft.id), draft.version, &edits).await.expect("save a tasting");
    let committed = graph
        .commit(&cook(), &uuid(&draft.id), saved.ref_.version, &CommitOptions::default())
        .await
        .expect("commit the tasting");
    let commit = committed.commit.expect("a commit");
    let tree = graph.materialize(&uuid(&commit.id)).await.expect("materialize");
    assert_eq!(tree.content_hash, commit.content_hash, "the tree hashes as its commit");
    for (what, got) in [("saved", &saved.saved.tasting), ("materialized", &tree.tasting)] {
        assert_eq!(got.len(), 1, "{what}: {got:?}");
        let got = fields(&got[0]);
        for field in [
            "taster", "salty", "score", "servings", "tastedOn", "tastedAt", "servedAt", "rested",
            "verdict", "remarks", "tags", "helpers", "bites", "deletedOnRef", "_version",
        ] {
            assert_eq!(got.get(field), want.get(field), "{what} tasting {field}");
        }
        assert!(got.get("entityKey").is_some_and(Value::is_string), "{what} tasting has no generated entity key: {got:?}");
        assert!(got.get("id").is_some_and(Value::is_string), "{what} tasting has no row id: {got:?}");
    }
}

fn part(heading: &str, rank: &str) -> Part {
    Part {
        id: None,
        recipe: None,
        parent_key: None,
        rank: rank.to_owned(),
        heading: heading.to_owned(),
        entity_key: None,
        r#ref: None,
        deleted_on_ref: false,
        version: 0,
    }
}

/// A kind ordered by a string key (D137): parts saved under the keys
/// order_keys makes, and one moved with arrange, which writes that row
/// alone.
#[tokio::test]
async fn facade_arranges_a_kind_ordered_by_a_string_key() {
    let (graph, sql, root, database) = graph("arrange").await;
    let main = graph.create_primary(&cook(), &root, "main").await.expect("create_primary");
    let draft = graph.branch(&cook(), &uuid(&main.id), "parts").await.expect("branch");
    let keys = RecipeGraph::order_keys(None, None, 3).expect("order keys");
    assert_eq!(keys, ["F", "V", "k"]);
    assert_eq!(RecipeGraph::order_keys(Some("V"), Some("W"), 1).expect("a key between neighbors"), ["VV"]);
    let none = RecipeGraph::order_keys(Some("V"), Some("V"), 1).expect_err("no key between a key and itself");
    assert_eq!(none.code(), Some("no_order_key"), "{none}");
    let edits = RecipeEdits {
        part: RecipeKindEdits {
            upsert: vec![part("Mix", &keys[0]), part("Knead", &keys[1]), part("Bake", &keys[2])],
            ..RecipeKindEdits::default()
        },
        ..RecipeEdits::default()
    };
    let saved = graph.save(&cook(), &uuid(&draft.id), draft.version, &edits).await.expect("save parts");
    let key = |i: usize| saved.saved.part[i].entity_key.expect("a key");
    let (mix, knead, bake) = (key(0), key(1), key(2));
    let arranged = graph
        .arrange(&cook(), &uuid(&draft.id), saved.ref_.version, &RecipeEntityKind::Part, None, &[bake, mix, knead])
        .await
        .expect("arrange");
    let wrote: Vec<(&str, &str)> = arranged.saved.part.iter().map(|p| (p.heading.as_str(), p.rank.as_str())).collect();
    assert_eq!(wrote, [("Bake", "7")]);
    assert_eq!(arranged.ref_.version, saved.ref_.version + 1);
    let tree = graph.compose(&uuid(&draft.id)).await.expect("compose");
    let headings: Vec<&str> = tree.part.iter().map(|p| p.heading.as_str()).collect();
    assert_eq!(headings, ["Bake", "Mix", "Knead"]);
    let lacking = graph
        .arrange(&cook(), &uuid(&draft.id), arranged.ref_.version, &RecipeEntityKind::Part, None, &[bake, mix])
        .await
        .expect_err("a list that lacks a child");
    assert_eq!(lacking.code(), Some("invalid_arrangement"), "{lacking}");
    let integer = graph
        .arrange(&cook(), &uuid(&draft.id), arranged.ref_.version, &RecipeEntityKind::Step, None, &[])
        .await
        .expect_err("a kind ordered by an integer");
    assert_eq!(integer.code(), Some("order_not_a_key"), "{integer}");
    let primary = graph
        .arrange(&cook(), &uuid(&main.id), main.version, &RecipeEntityKind::Part, None, &[])
        .await
        .expect_err("a primary line");
    assert_eq!(primary.code(), Some("primary_merge_only"), "{primary}");

    // Part keeps its released rows (D139): a release writes them into
    // recipe_part_released, in its transaction.
    let tagged = CommitOptions { message: "parts".to_owned(), tag: true, ..CommitOptions::default() };
    graph
        .commit(&cook(), &uuid(&draft.id), arranged.ref_.version, &CommitOptions::default())
        .await
        .expect("commit");
    let merged = graph
        .merge(&cook(), &uuid(&draft.id), &uuid(&main.id), main.version, &[], &tagged)
        .await
        .expect("merge");
    let commit = merged.commit.expect("a tagged merge commit");
    let released = "SELECT heading, rank, sequence::text, commit_id::text FROM recipe_part_released WHERE recipe_id = $1::text::uuid ORDER BY rank";
    let root_text = root.to_uuid().to_string();
    assert!(sql.query(released, &[&root_text]).await.expect("read recipe_part_released").is_empty());
    graph.release(&cook(), &root, &uuid(&commit.id), 0).await.expect("release");
    // An entity's history is the primary line's commits that changed it
    // (D138): the merge added Bake.
    let history = graph.entity_history(&root, &RecipeEntityKind::Part, &bake).await.expect("entity history");
    assert_eq!(history.len(), 1, "{history:?}");
    assert_eq!((history[0].commit.id.as_str(), history[0].operation.clone()), (commit.id.as_str(), RecipePatchOperation::Add));
    assert!(graph.entity_history(&root, &RecipeEntityKind::Step, &bake).await.expect("another kind's history").is_empty());
    let rows = sql.query(released, &[&root_text]).await.expect("read recipe_part_released");
    let got: Vec<(String, String, String, String)> = rows.iter().map(|r| (r.get(0), r.get(1), r.get(2), r.get(3))).collect();
    let commit_text = uuid(&commit.id).to_uuid().to_string();
    let want: Vec<(String, String, String, String)> = [("Bake", "7"), ("Mix", "F"), ("Knead", "V")]
        .iter()
        .map(|(heading, rank)| (heading.to_string(), rank.to_string(), "1".to_owned(), commit_text.clone()))
        .collect();
    assert_eq!(got, want);

    // The generated repository of PartReleased, which only reads, finds the
    // same rows, on a connection of a pool to the test's database.
    let mut config: tokio_postgres::Config = database.dsn.parse().expect("the database URL");
    config.dbname(&database.name);
    let manager = orm::postgres::deadpool_postgres::Manager::new(config, tokio_postgres::NoTls);
    let pool = orm::postgres::deadpool_postgres::Pool::builder(manager).max_size(1).build().expect("the pool");
    let client = pool.get().await.expect("a connection of the pool");
    let repositories = orm::postgres::Repositories::new(&client).expect("the repositories");
    let parts = repositories.part_released().expect("the repository of PartReleased");
    let of_root = orm::PartReleasedFilter { recipe_id: Some(orm::Equals::eq(root)), ..Default::default() };
    let by_rank = orm::FindOptions { order_by: vec![orm::OrderBy::asc("rank")], ..Default::default() };
    let found = parts.find_many(Some(&of_root), &by_rank).await.expect("find the released parts");
    assert_eq!(found.total, Some(3));
    let read: Vec<(String, String, String, String)> = found
        .rows
        .iter()
        .map(|row| (row.heading.clone(), row.rank.clone(), row.sequence.to_string(), row.commit_id.to_uuid().to_string()))
        .collect();
    assert_eq!(read, want);
    let first = parts.get_one(&found.rows[0].id).await.expect("get a released part by its key");
    assert_eq!(first, found.rows[0]);
}

fn step(position: i64, instruction: &str, entity_key: Option<IdentityUUID>) -> Step {
    Step {
        id: None,
        recipe: None,
        position,
        instruction: instruction.to_owned(),
        timings: json!({}),
        scratch: None,
        created_at: serde_json::from_value(json!("2026-01-01T00:00:00Z")).expect("a date-time"),
        created_by: cook(),
        updated_at: serde_json::from_value(json!("2026-01-01T00:00:00Z")).expect("a date-time"),
        updated_by: cook(),
        entity_key,
        r#ref: None,
        deleted_on_ref: false,
        version: 0,
    }
}

fn steps(steps: Vec<Step>) -> RecipeEdits {
    RecipeEdits {
        step: RecipeKindEdits { upsert: steps, ..RecipeKindEdits::default() },
        ..RecipeEdits::default()
    }
}

/// Saves edits on a new change set of main, commits it and merges it into
/// main, returning the merge.
async fn land(graph: &RecipeGraph, main: &IdentityUUID, name: &str, edits: RecipeEdits, options: CommitOptions) -> RecipeMergeResult {
    let draft = graph.branch(&cook(), main, name).await.expect("branch");
    let saved = graph.save(&cook(), &uuid(&draft.id), draft.version, &edits).await.expect("save");
    graph.commit(&cook(), &uuid(&draft.id), saved.ref_.version, &CommitOptions::default()).await.expect("commit");
    let version = current_version(graph, main).await;
    graph.merge(&cook(), &uuid(&draft.id), main, version, &[], &options).await.expect("merge")
}

async fn current_version(graph: &RecipeGraph, id: &IdentityUUID) -> i64 {
    let mut tx = graph.engine().storage().begin().await.expect("begin");
    let r = tx.read_ref(&id.to_string()).await.expect("read the ref");
    tx.rollback().await.expect("roll back");
    r.version
}

#[tokio::test]
async fn facade_merges_releases_rebases_and_sweeps() {
    let (graph, sql, root, _database) = graph("flow").await;
    let main = graph.create_primary(&cook(), &root, "main").await.expect("create_primary");
    let main_id = uuid(&main.id);
    let tagged = CommitOptions { message: "v1".to_owned(), tag: true, ..CommitOptions::default() };
    let one = land(&graph, &main_id, "one", steps(vec![step(1, "Mix", None)]), tagged).await;
    let v1 = one.commit.expect("a tagged merge commit");
    assert_eq!((v1.sequence, v1.message.as_str()), (Some(1), "v1"));
    let mix = graph.compose(&main_id).await.expect("compose").step[0].entity_key.expect("a key");

    // Two change sets edit one step: the second merge conflicts, as a typed
    // conflict, until a typed resolution settles it.
    let a = graph.branch(&cook(), &main_id, "a").await.expect("branch a");
    let b = graph.branch(&cook(), &main_id, "b").await.expect("branch b");
    for (r, instruction) in [(&a, "Mix well"), (&b, "Mix fast")] {
        let saved = graph.save(&cook(), &uuid(&r.id), r.version, &steps(vec![step(1, instruction, Some(mix))])).await.expect("save");
        graph.commit(&cook(), &uuid(&r.id), saved.ref_.version, &CommitOptions::default()).await.expect("commit");
    }
    graph.merge(&cook(), &uuid(&a.id), &main_id, current_version(&graph, &main_id).await, &[], &CommitOptions::default()).await.expect("merge a");
    let conflicted = graph
        .merge(&cook(), &uuid(&b.id), &main_id, current_version(&graph, &main_id).await, &[], &CommitOptions::default())
        .await
        .expect("merge b");
    assert_eq!(conflicted.conflicts.len(), 1, "{conflicted:?}");
    let conflict = &conflicted.conflicts[0];
    assert_eq!((conflict.kind, conflict.entity_key, conflict.path.as_str()), (RecipeEntityKind::Step, mix, "/instruction"));
    assert_eq!((conflict.ours.clone(), conflict.theirs.clone()), (Some(json!("Mix well")), Some(json!("Mix fast"))));
    let resolution = RecipeResolution { kind: RecipeEntityKind::Step, entity_key: mix, path: "/instruction".to_owned(), take: Some(Take::Theirs), value: None };
    let settled = graph
        .merge(&cook(), &uuid(&b.id), &main_id, current_version(&graph, &main_id).await, &[resolution], &CommitOptions { message: "v2".to_owned(), tag: true, ..CommitOptions::default() })
        .await
        .expect("merge b with a resolution");
    let v2 = settled.commit.expect("a merge commit");
    let changes = graph.diff(&uuid(&v1.id), &uuid(&v2.id)).await.expect("diff");
    assert_eq!(changes.len(), 1, "{changes:?}");
    assert_eq!((changes[0].kind, changes[0].entity_key, changes[0].operation), (RecipeEntityKind::Step, mix, RecipePatchOperation::Update));

    // The release pointer names a tagged commit; a rollback moves it back.
    let released = graph.release(&cook(), &root, &uuid(&v2.id), 0).await.expect("release v2");
    let read = graph.released(&root).await.expect("released");
    assert_eq!((read.release.version, read.tree.step[0].instruction.as_str()), (1, "Mix fast"));
    graph.release(&cook(), &root, &uuid(&v1.id), released.version).await.expect("roll back to v1");
    assert_eq!(graph.released(&root).await.expect("released").tree.content_hash, v1.content_hash);
    let untagged = land(&graph, &main_id, "rest", steps(vec![step(2, "Rest", None)]), CommitOptions::default()).await;
    let refused = graph.release(&cook(), &root, &uuid(&untagged.commit.expect("a commit").id), 2).await;
    assert_eq!(refused.expect_err("an untagged release").code(), Some("not_tagged"));

    // A rebase moves a change set onto its parent's newer head.
    let c = graph.branch(&cook(), &main_id, "c").await.expect("branch c");
    let saved = graph.save(&cook(), &uuid(&c.id), c.version, &steps(vec![step(3, "Bake", None)])).await.expect("save c");
    land(&graph, &main_id, "cool", steps(vec![step(4, "Cool", None)]), CommitOptions::default()).await;
    let rebased = graph.rebase(&cook(), &uuid(&c.id), saved.ref_.version, &[]).await.expect("rebase c");
    assert!(rebased.conflicts.is_empty() && rebased.commit.is_some(), "{rebased:?}");
    let instructions: Vec<String> = graph.compose(&uuid(&c.id)).await.expect("compose c").step.into_iter().map(|s| s.instruction).collect();
    assert_eq!(instructions, ["Mix fast", "Rest", "Bake", "Cool"]);
    let refused = graph.rebase(&cook(), &main_id, current_version(&graph, &main_id).await, &[]).await;
    assert_eq!(refused.expect_err("rebase main").code(), Some("no_parent"));

    // A sweep writes as its actor: the rows it collects record it.
    let x = graph.branch(&cook(), &main_id, "dropped").await.expect("branch x");
    let x_saved = graph.save(&cook(), &uuid(&x.id), x.version, &steps(vec![step(9, "Garnish", None)])).await.expect("save x");
    // The adapter writes the audit columns, whatever the typed value holds.
    let placeholder: TemporalDateTime = serde_json::from_value(json!("2026-01-01T00:00:00Z")).expect("a date-time");
    let garnish = &x_saved.saved.step[0];
    assert!(garnish.created_at != placeholder && garnish.updated_at != placeholder, "{garnish:?}");
    graph.discard(&cook(), &uuid(&x.id), x_saved.ref_.version).await.expect("discard x");
    sql.execute("UPDATE recipe_ref SET deleted_at = now() - interval '8 days' WHERE id = $1::text::uuid", &[&uuid(&x.id).to_uuid().to_string()])
        .await
        .expect("age the discard");
    let report = graph
        .sweep(&SweepOptions { actor: janitor().to_string(), discard_grace: Duration::ZERO, ..SweepOptions::default() })
        .await
        .expect("sweep");
    assert_eq!((report.skipped, report.collected_refs, report.collected_rows.get("step").copied()), (false, 1, Some(1)), "{report:?}");
    let row = sql
        .query_one("SELECT operation, data->>'updated_by' FROM step_history WHERE id = $1::text::uuid ORDER BY _version DESC LIMIT 1",
            &[&x_saved.saved.step[0].id.expect("a row id").to_uuid().to_string()])
        .await
        .expect("read the collected row's history");
    let (operation, actor): (String, String) = (row.get(0), row.get(1));
    assert_eq!((operation.as_str(), actor), ("DELETE", janitor().to_uuid().to_string()));
}

/// The code a refused operation fails with.
fn code<T: std::fmt::Debug>(result: Result<T, superschematic_versiongraph_engine::Error>) -> String {
    result.expect_err("a refusal").code().unwrap_or_default().to_owned()
}

/// A change set that starts at an older commit of its root (branch_at)
/// composes to that commit's tree and merges three ways against it, and an
/// entity's history holds the entity's row as of each commit, typed as the
/// commit's tree holds it.
#[tokio::test]
async fn facade_branches_at_a_base_commit_and_lists_an_entitys_rows() {
    let (graph, sql, root, _database) = graph("base").await;
    let main = graph.create_primary(&cook(), &root, "main").await.expect("create_primary");
    let main_id = uuid(&main.id);
    let seeded = land(&graph, &main_id, "seed", steps(vec![step(1, "Mix", None), step(2, "Bake", None)]), CommitOptions::default()).await;
    let c1 = seeded.commit.expect("a commit");
    let first = graph.materialize(&uuid(&c1.id)).await.expect("materialize").step;
    let (mix, bake) = (first[0].entity_key.expect("a key"), first[1].entity_key.expect("a key"));
    let c2 = land(&graph, &main_id, "mix well", steps(vec![step(1, "Mix well", Some(mix))]), CommitOptions::default())
        .await
        .commit
        .expect("a commit");

    // branch starts at the line's head, and branch_at at the commit named.
    let at_head = graph.branch(&cook(), &main_id, "at head").await.expect("branch");
    assert_eq!(at_head.base.as_deref(), Some(c2.id.as_str()));
    let old = graph.branch_at(&cook(), &main_id, "older copy", Some(&uuid(&c1.id))).await.expect("branch at a base");
    assert_eq!(
        (old.parent.as_deref(), old.base.as_deref(), old.head.as_deref()),
        (Some(main.id.as_str()), Some(c1.id.as_str()), None)
    );
    let unbased = graph.branch_at(&cook(), &main_id, "no base", None).await.expect("branch at no base");
    assert_eq!(unbased.base.as_deref(), Some(c2.id.as_str()));
    let instructions = |tree: RecipeTree| -> Vec<String> { tree.step.into_iter().map(|s| s.instruction).collect() };
    assert_eq!(instructions(graph.compose(&uuid(&old.id)).await.expect("compose")), ["Mix", "Bake"]);
    // Its merge is three-way against its base: the line's change since stays.
    let saved = graph.save(&cook(), &uuid(&old.id), old.version, &steps(vec![step(2, "Bake hot", Some(bake))])).await.expect("save");
    graph.commit(&cook(), &uuid(&old.id), saved.ref_.version, &CommitOptions::default()).await.expect("commit");
    let merged = graph
        .merge(&cook(), &uuid(&old.id), &main_id, current_version(&graph, &main_id).await, &[], &CommitOptions::default())
        .await
        .expect("merge");
    assert!(merged.conflicts.is_empty(), "{merged:?}");
    let c3 = merged.commit.expect("a commit");
    assert_eq!(instructions(graph.materialize(&uuid(&c3.id)).await.expect("materialize")), ["Mix well", "Bake hot"]);

    // A base that does not exist, and one of another root, are refused.
    let missing = graph.branch_at(&cook(), &main_id, "nowhere", Some(&uuid("00000000-0000-4000-8000-0000000000ff"))).await;
    assert_eq!(code(missing), "not_found");
    let other = IdentityUUID::new_v4();
    sql.execute(
        "INSERT INTO recipe (id, title, created_by) VALUES ($1::text::uuid, 'Soup', $2::text::uuid)",
        &[&other.to_uuid().to_string(), &cook().to_uuid().to_string()],
    )
    .await
    .expect("insert another recipe");
    let soup = graph.create_primary(&cook(), &other, "main").await.expect("create_primary");
    let boiled = land(&graph, &uuid(&soup.id), "stock", steps(vec![step(1, "Boil", None)]), CommitOptions::default()).await;
    let elsewhere = graph.branch_at(&cook(), &main_id, "another root's", Some(&uuid(&boiled.commit.expect("a commit").id))).await;
    assert_eq!(code(elsewhere), "root_mismatch");

    // An entity's history: each entry's row is the row its commit's tree
    // holds, and a commit that deleted the entity lists without one.
    let history = graph.entity_history(&root, &RecipeEntityKind::Step, &mix).await.expect("entity history");
    let listed: Vec<(&str, RecipePatchOperation)> = history.iter().map(|change| (change.commit.id.as_str(), change.operation)).collect();
    assert_eq!(listed, [(c2.id.as_str(), RecipePatchOperation::Update), (c1.id.as_str(), RecipePatchOperation::Add)]);
    let row = |change: &RecipeEntityChange| -> Step {
        match &change.row {
            Some(RecipeEntityRow::Step(step)) => step.as_ref().clone(),
            other => panic!("the entry's row is {other:?}, not a step"),
        }
    };
    assert_eq!((row(&history[0]).instruction.as_str(), row(&history[1]).instruction.as_str()), ("Mix well", "Mix"));
    assert_eq!(row(&history[1]), first[0]);
    assert_eq!(row(&history[0]), graph.materialize(&uuid(&c2.id)).await.expect("materialize").step[0]);
    // A row serializes as the typed value it holds does.
    assert_eq!(serde_json::to_value(&history[0].row).expect("serialize"), serde_json::to_value(row(&history[0])).expect("serialize"));
    let dropped = RecipeEdits {
        step: RecipeKindEdits { delete: vec![mix], ..RecipeKindEdits::default() },
        ..RecipeEdits::default()
    };
    land(&graph, &main_id, "drop", dropped, CommitOptions::default()).await;
    let after = graph.entity_history(&root, &RecipeEntityKind::Step, &mix).await.expect("entity history");
    let rows: Vec<(RecipePatchOperation, bool)> = after.iter().map(|change| (change.operation, change.row.is_some())).collect();
    assert_eq!(
        rows,
        [(RecipePatchOperation::Delete, false), (RecipePatchOperation::Update, true), (RecipePatchOperation::Add, true)]
    );
}

fn tasting(score: f64, verdict: Verdict, entity_key: Option<IdentityUUID>) -> Tasting {
    Tasting {
        id: None,
        recipe: None,
        taster: cook(),
        salty: true,
        score,
        servings: 4,
        tasted_on: "2026-09-01".to_owned(),
        tasted_at: serde_json::from_value(json!("2026-09-01T10:00:00Z")).expect("a date-time"),
        served_at: "18:30:00".to_owned(),
        rested: "1h30m0s".to_owned(),
        verdict,
        remarks: json!({}),
        tags: Vec::new(),
        helpers: Vec::new(),
        bites: Vec::new(),
        entity_key,
        r#ref: None,
        deleted_on_ref: false,
        version: 0,
    }
}

fn note(body: &str, entity_key: Option<IdentityUUID>) -> Note {
    Note { id: None, recipe: None, reply_to: None, body: body.to_owned(), entity_key, r#ref: None, deleted_on_ref: false, version: 0 }
}

/// A conflict names its unit by the typed value's field, by the field's
/// JSON name, as an edit and a tree's row do, and a resolution keyed by
/// that name is applied: a field whose column has another name (parentKey,
/// the column parent_key), a group of fields (rating, of a tasting's score
/// and verdict), and a kind that is one unit (note).
#[tokio::test]
async fn facade_names_a_conflicts_unit_by_field() {
    let (graph, _sql, root, _database) = graph("units").await;
    let main = graph.create_primary(&cook(), &root, "main").await.expect("create_primary");
    let main_id = uuid(&main.id);
    let seed = RecipeEdits {
        part: RecipeKindEdits { upsert: vec![part("Dough", "F"), part("Crust", "V"), part("Knead", "k")], ..RecipeKindEdits::default() },
        note: RecipeKindEdits { upsert: vec![note("More salt", None)], ..RecipeKindEdits::default() },
        tasting: RecipeKindEdits { upsert: vec![tasting(4.5, Verdict::Again, None)], ..RecipeKindEdits::default() },
        ..RecipeEdits::default()
    };
    let seeded = land(&graph, &main_id, "seed", seed, CommitOptions::default()).await.commit.expect("a commit");
    let tree = graph.materialize(&uuid(&seeded.id)).await.expect("materialize");
    let key_of = |heading: &str| tree.part.iter().find(|p| p.heading == heading).and_then(|p| p.entity_key).expect("a part's key");
    let (dough, crust, knead) = (key_of("Dough"), key_of("Crust"), key_of("Knead"));
    let note_key = tree.note[0].entity_key.expect("a key");
    let tasting_key = tree.tasting[0].entity_key.expect("a key");

    // Two change sets of one base, which change the same three units.
    let mut sides = Vec::new();
    for (name, parent, body, score, verdict) in
        [("ours", dough, "Less salt", 5.0, Verdict::Again), ("theirs", crust, "No salt", 4.5, Verdict::Tweak)]
    {
        let draft = graph.branch(&cook(), &main_id, name).await.expect("branch");
        let mut moved = part("Knead", "k");
        moved.entity_key = Some(knead);
        moved.parent_key = Some(parent);
        let edits = RecipeEdits {
            part: RecipeKindEdits { upsert: vec![moved], ..RecipeKindEdits::default() },
            note: RecipeKindEdits { upsert: vec![note(body, Some(note_key))], ..RecipeKindEdits::default() },
            tasting: RecipeKindEdits { upsert: vec![tasting(score, verdict, Some(tasting_key))], ..RecipeKindEdits::default() },
            ..RecipeEdits::default()
        };
        let saved = graph.save(&cook(), &uuid(&draft.id), draft.version, &edits).await.expect("save");
        graph.commit(&cook(), &uuid(&draft.id), saved.ref_.version, &CommitOptions::default()).await.expect("commit");
        sides.push(uuid(&draft.id));
    }
    let (ours, theirs) = (sides[0], sides[1]);
    let merge = |resolutions: Vec<RecipeResolution>| {
        let graph = &graph;
        async move {
            let version = current_version(graph, &main_id).await;
            graph.merge(&cook(), &theirs, &main_id, version, &resolutions, &CommitOptions::default()).await
        }
    };
    graph
        .merge(&cook(), &ours, &main_id, current_version(&graph, &main_id).await, &[], &CommitOptions::default())
        .await
        .expect("merge ours");

    let conflicted = merge(Vec::new()).await.expect("merge theirs");
    assert!(conflicted.commit.is_none(), "{conflicted:?}");
    let fields = |names: &[&str]| Some(names.iter().map(|name| name.to_string()).collect::<Vec<String>>());
    let named: Vec<(RecipeEntityKind, &str, Option<Vec<String>>)> =
        conflicted.conflicts.iter().map(|conflict| (conflict.kind, conflict.path.as_str(), conflict.fields.clone())).collect();
    assert_eq!(
        named,
        [
            (RecipeEntityKind::Note, "", fields(&["body"])),
            (RecipeEntityKind::Part, "/parentKey", None),
            (RecipeEntityKind::Tasting, "/rating", fields(&["score", "verdict"])),
        ]
    );
    let (of_note, of_part, of_rating) = (&conflicted.conflicts[0], &conflicted.conflicts[1], &conflicted.conflicts[2]);
    // The whole entity's rows are keyed by field, as a typed value's JSON
    // is, a to-one relation as the object that holds its key.
    let sides_of = |conflict: &RecipeConflict| [conflict.base.clone(), conflict.ours.clone(), conflict.theirs.clone()];
    for (row, body) in sides_of(of_note).iter().zip(["More salt", "Less salt", "No salt"]) {
        let row = row.as_ref().expect("a side's row");
        assert_eq!(
            (&row["entityKey"], &row["replyTo"], &row["body"], &row["recipe"]),
            (&json!(note_key.to_string()), &Value::Null, &json!(body), &json!({"id": root.to_string()})),
            "{row}"
        );
        for column in ["entity_key", "reply_to", "recipe_id", "ref_id", "deleted_on_ref"] {
            assert!(row.get(column).is_none(), "the note's row is keyed by column {column}: {row}");
        }
        assert!(row["ref"]["id"].is_string() && row["deletedOnRef"] == json!(false), "{row}");
    }
    // A field's value is its column's, and a group's the object of its
    // fields, each number as written.
    assert_eq!(sides_of(of_part), [Some(Value::Null), Some(json!(dough.to_string())), Some(json!(crust.to_string()))]);
    let texts: Vec<String> = sides_of(of_rating).iter().map(|side| side.as_ref().expect("a side's group").to_string()).collect();
    assert_eq!(
        texts,
        [r#"{"score":4.5,"verdict":"again"}"#, r#"{"score":5,"verdict":"again"}"#, r#"{"score":4.5,"verdict":"tweak"}"#]
    );

    let resolution = |kind: RecipeEntityKind, entity_key: IdentityUUID, path: &str, take: Option<Take>, value: Option<Value>| RecipeResolution {
        kind,
        entity_key,
        path: path.to_owned(),
        take,
        value,
    };
    // A resolution names a conflict's unit, not a field inside it.
    let inside = merge(vec![resolution(RecipeEntityKind::Tasting, tasting_key, "/score", Some(Take::Ours), None)]).await;
    assert_eq!(code(inside), "unmatched_resolution");
    // The column's name is read too, as the engine's conflicts name it.
    let partial = merge(vec![resolution(RecipeEntityKind::Part, knead, "/parent_key", Some(Take::Ours), None)]).await.expect("merge with one resolution");
    let left: Vec<&str> = partial.conflicts.iter().map(|conflict| conflict.path.as_str()).collect();
    assert_eq!(left, ["", "/rating"]);
    // Each resolution is keyed as its conflict was reported.
    let settled = merge(vec![
        resolution(RecipeEntityKind::Note, note_key, &of_note.path, Some(Take::Theirs), None),
        resolution(RecipeEntityKind::Part, knead, &of_part.path, Some(Take::Theirs), None),
        resolution(RecipeEntityKind::Tasting, tasting_key, &of_rating.path, None, Some(json!({"score": 5, "verdict": "tweak"}))),
    ])
    .await
    .expect("merge with every resolution");
    assert!(settled.conflicts.is_empty(), "{settled:?}");
    let tree = graph.materialize(&uuid(&settled.commit.expect("a commit").id)).await.expect("materialize");
    assert_eq!(tree.note[0].body, "No salt");
    assert_eq!(tree.part.iter().find(|p| p.entity_key == Some(knead)).expect("the part").parent_key, Some(crust));
    assert_eq!((tree.tasting[0].score, tree.tasting[0].verdict), (5.0, Verdict::Tweak));
}

/// A save, a commit and a merge name the time they are written at only for
/// a caller holding the graph's import permission (#1043), the DB service's
/// outputs.sql.importPermission, which the facade was generated with. A
/// write that names a time without it writes nothing.
#[tokio::test]
async fn facade_writes_at_the_time_a_caller_holding_the_import_permission_names() {
    assert_eq!(RECIPE_GRAPH_IMPORT_PERMISSION, "recipes.import");
    let (graph, sql, root, _database) = graph("import").await;
    assert_eq!(graph.engine().import_permission(), Some("recipes.import"));
    let main = graph.create_primary(&cook(), &root, "main").await.expect("create_primary");
    let main_id = uuid(&main.id);
    let draft = graph.branch(&cook(), &main_id, "imported").await.expect("branch");
    let draft_id = uuid(&draft.id);
    let edits = steps(vec![step(1, "Mix", None)]);
    // The time is kept to the microsecond, in UTC.
    let at = "2019-03-04T07:06:07.123456+02:00";
    let holding = |permissions: &[&str]| permissions.iter().map(|p| (*p).to_owned()).collect::<Vec<_>>();
    let count = |query: &'static str| {
        let sql = &sql;
        async move { sql.query_one(query, &[]).await.expect("count").get::<_, i64>(0) }
    };

    for permissions in [vec![], holding(&["recipes.importx"]), holding(&["recipesx"]), holding(&["recipe"]), holding(&["recipes.import.steps"]), holding(&[""])] {
        let options = SaveOptions { at: Some(at.to_owned()), permissions };
        assert_eq!(code(graph.save_with(&cook(), &draft_id, draft.version, &edits, &options).await), "import_forbidden", "{options:?}");
    }
    assert_eq!(count("SELECT count(*) FROM step").await, 0);
    let saved = graph
        .save_with(&cook(), &draft_id, draft.version, &edits, &SaveOptions { at: Some(at.to_owned()), permissions: holding(&["recipes.import"]) })
        .await
        .expect("a save at a time, holding the permission");
    assert_eq!(
        count("SELECT count(*) FROM step WHERE created_at = '2019-03-04T05:06:07.123456Z'::timestamptz AND updated_at = '2019-03-04T05:06:07.123456Z'::timestamptz").await,
        1
    );

    let at_time = |at: &str, permissions: &[&str]| CommitOptions { at: Some(at.to_owned()), permissions: holding(permissions), ..CommitOptions::default() };
    assert_eq!(code(graph.commit(&cook(), &draft_id, saved.ref_.version, &at_time(at, &[])).await), "import_forbidden");
    // A time with no offset is no time to write at.
    assert_eq!(code(graph.commit(&cook(), &draft_id, saved.ref_.version, &at_time("2019-03-04T05:06:07", &["recipes"])).await), "invalid_time");
    // A permission that covers the import permission grants.
    let committed = graph.commit(&cook(), &draft_id, saved.ref_.version, &at_time(at, &["recipes"])).await.expect("a commit at a time");
    assert_eq!(committed.commit.expect("a commit").created_at, "2019-03-04T05:06:07.123456Z");
    assert_eq!(count("SELECT count(*) FROM recipe_commit WHERE created_at = '2019-03-04T05:06:07.123456Z'::timestamptz").await, 1);

    // A merge is not written before its source's head.
    assert_eq!(code(graph.merge(&cook(), &draft_id, &main_id, main.version, &[], &at_time("2019-03-05T00:00:00Z", &[])).await), "import_forbidden");
    assert_eq!(
        code(graph.merge(&cook(), &draft_id, &main_id, main.version, &[], &at_time("2019-03-01T00:00:00Z", &["recipes.import"])).await),
        "invalid_time"
    );
    let merged = graph
        .merge(&cook(), &draft_id, &main_id, main.version, &[], &CommitOptions { tag: true, ..at_time("2019-03-05T00:00:00Z", &["recipes.import"]) })
        .await
        .expect("a merge at a time");
    assert_eq!(merged.commit.expect("a commit").sequence, Some(1));
    assert_eq!(count("SELECT count(*) FROM recipe_commit WHERE created_at = '2019-03-05T00:00:00Z'::timestamptz").await, 1);

    // A write that names no time is at the database's clock, as before.
    let later = graph.branch(&cook(), &main_id, "later").await.expect("branch later");
    let now = graph.save(&cook(), &uuid(&later.id), later.version, &steps(vec![step(2, "Rest", None)])).await.expect("save at the clock");
    graph.commit(&cook(), &uuid(&later.id), now.ref_.version, &CommitOptions::default()).await.expect("commit at the clock");
    assert_eq!(count("SELECT count(*) FROM recipe_commit WHERE created_at > now() - interval '10 minutes'").await, 1);
}
`
