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
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
	"github.com/parable-work/superschematic/loader"
)

// TestVersionGraphEpochsOnPostgres generates fixture-graph-columns-db's Rust
// types crate with the epoch steps of pgtest.GraphEpochs declared on its
// graph, and runs versionGraphEpochsTest in it against the Postgres
// SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL names: a commit written
// before the step reads back through the Shelf graph's facade in the columns
// the tables have now, and can be built on and released (#1254). The test
// creates a database of its own there and drops it after.
func TestVersionGraphEpochsOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the compiled facade in -short mode")
	}
	if os.Getenv("SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL") == "" {
		t.Skip("set SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL to read a commit of an older schema epoch against Postgres")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the compiled facade")
	}
	const service = pgtest.GraphEpochsFixture
	schema, err := loader.LoadService(filepath.Join(fixturesDir, service))
	if err != nil {
		t.Fatalf("load %s: %v", service, err)
	}
	graph := schema.Types["Shelf"].VersionGraph
	graph.SchemaEpoch, graph.Epochs = 1, pgtest.GraphEpochs()
	output, err := Generate(schema, Options{SchemaName: service, Clock: codegen.FixedClock(time.Unix(0, 0).UTC())})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	ddl, err := sqlgen.Generate(schema, sqlgen.Options{SchemaName: service})
	if err != nil {
		t.Fatalf("generate the DDL: %v", err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlgen.WriteDDL(ddl, filepath.Join(root, "sql")); err != nil {
		t.Fatalf("write the DDL: %v", err)
	}
	createSQL, ageSQL := filepath.Join(root, "sql", "create.sql"), filepath.Join(root, "sql", "age.sql")
	pgtest.WriteCreateSQL(t, createSQL, createSQL)
	if err := os.WriteFile(ageSQL, []byte(pgtest.GraphEpochsSQL()), 0o644); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(root, output.CrateName)
	if err := SetLocalPaths(output, testpaths.Local(t), outDir); err != nil {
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
	source := strings.ReplaceAll(versionGraphEpochsTest, "CRATE", strings.ReplaceAll(output.CrateName, "-", "_"))
	if err := os.WriteFile(filepath.Join(testsDir, "epochs.rs"), []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(cargo, "test", "--test", "epochs", "--features", "postgres")
	cmd.Dir = outDir
	cmd.Env = append(os.Environ(),
		"CARGO_TARGET_DIR="+filepath.Join(root, "target"),
		"FACADE_DDL="+createSQL,
		"FACADE_AGE="+ageSQL,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the generated facade's test: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "test a_commit_of_an_older_schema_epoch_reads_in_the_columns_of_now ... ok") {
		t.Fatalf("the generated crate did not run its epochs test:\n%s", out)
	}
}

// versionGraphEpochsTest is the generated crate's tests/epochs.rs; CRATE is
// the crate's name as Rust spells it.
const versionGraphEpochsTest = `use std::str::FromStr;

use serde_json::json;
use superschematic_versiongraph_engine::postgres::TokioPostgres;
use superschematic_versiongraph_engine::CommitOptions;
use CRATE::*;

fn uuid(text: &str) -> IdentityUUID {
    IdentityUUID::from_str(text).expect("a UUID")
}

fn cook() -> IdentityUUID {
    uuid("5f0c3a52-8a5e-4c1b-9d1e-2f6f1b7c8d90")
}

async fn connect(dsn: &str, database: Option<&str>) -> tokio_postgres::Client {
    let mut config: tokio_postgres::Config = dsn.parse().expect("the database URL");
    if let Some(database) = database {
        config.dbname(database);
    }
    let (client, connection) = config.connect(tokio_postgres::NoTls).await.expect("connect");
    tokio::spawn(connection);
    client
}

fn section(heading: &str, rank: &str, entity_key: Option<IdentityUUID>, parent_key: Option<IdentityUUID>) -> Section {
    Section {
        id: None,
        shelf: None,
        parent_key,
        rank: rank.to_owned(),
        heading: heading.to_owned(),
        updated_at: serde_json::from_value(json!("2026-01-01T00:00:00Z")).expect("a date-time"),
        updated_by: cook(),
        entity_key,
        r#ref: None,
        deleted_on_ref: false,
        version: 0,
    }
}

fn edits(sections: Vec<Section>) -> ShelfEdits {
    ShelfEdits { section: ShelfKindEdits { upsert: sections, ..ShelfKindEdits::default() }, ..ShelfEdits::default() }
}

fn read(tree: &ShelfTree) -> Vec<(String, String, Option<IdentityUUID>)> {
    let mut rows: Vec<_> = tree.section.iter().map(|s| (s.heading.clone(), s.rank.clone(), s.parent_key)).collect();
    rows.sort_by(|a, b| a.0.cmp(&b.0));
    rows
}

#[tokio::test]
async fn a_commit_of_an_older_schema_epoch_reads_in_the_columns_of_now() {
    let dsn = std::env::var("SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL").expect("the database");
    let file = |name: &str| std::fs::read_to_string(std::env::var(name).expect(name)).expect(name);
    let nanos = std::time::SystemTime::now().duration_since(std::time::UNIX_EPOCH).expect("clock").as_nanos();
    let database = format!("vg_rust_epochs_{nanos}_{}", std::process::id());
    let admin = connect(&dsn, None).await;
    admin.batch_execute(&format!("CREATE DATABASE {database}")).await.expect("create the database");
    let sql = connect(&dsn, Some(&database)).await;
    sql.batch_execute(&file("FACADE_DDL")).await.expect("apply the DDL");
    let root = IdentityUUID::new_v4();
    sql.execute("INSERT INTO shelf (shelf_uuid, shelf_label) VALUES ($1::text::uuid, 'Pantry')", &[&root.to_uuid().to_string()])
        .await
        .expect("insert the shelf");
    let graph = ShelfGraph::postgres(TokioPostgres::new(connect(&dsn, Some(&database)).await)).expect("the graph");

    let main = graph.create_primary(&cook(), &root, "main").await.expect("create_primary");
    let main_id = uuid(&main.id);
    let draft = graph.branch(&cook(), &main_id, "draft").await.expect("branch");
    let draft_id = uuid(&draft.id);
    let saved = graph
        .save(&cook(), &draft_id, draft.version, &edits(vec![section("Spices", "F", None, None), section("Grains", "V", None, None)]))
        .await
        .expect("save the top sections");
    let grains = saved.saved.section[1].entity_key.expect("a key");
    let saved = graph
        .save(&cook(), &draft_id, saved.ref_.version, &edits(vec![section("Rice", "V", None, Some(grains))]))
        .await
        .expect("save the nested section");
    let rice = saved.saved.section[0].entity_key.expect("a key");
    graph.commit(&cook(), &draft_id, saved.ref_.version, &CommitOptions::default()).await.expect("commit");
    let tagged = CommitOptions { message: "sections".to_owned(), tag: true, ..CommitOptions::default() };
    let merged = graph.merge(&cook(), &draft_id, &main_id, main.version, &[], &tagged).await.expect("merge");
    let old = uuid(&merged.commit.expect("a commit").id);

    // The commits are now ones written before the step, and read in the
    // columns the table has now.
    sql.batch_execute(&file("FACADE_AGE")).await.expect("age the commits");
    let sections = vec![
        ("Grains".to_owned(), "V".to_owned(), None),
        ("Rice".to_owned(), "V".to_owned(), Some(grains)),
        ("Spices".to_owned(), "V".to_owned(), None),
    ];
    assert_eq!(read(&graph.materialize(&old).await.expect("materialize a commit of epoch 0")), sections);

    // A commit built on it records the graph's own epoch, and differs from
    // it by the one section it changed.
    let change = graph.branch(&cook(), &main_id, "rename").await.expect("branch");
    let change_id = uuid(&change.id);
    let renamed = graph
        .save(&cook(), &change_id, change.version, &edits(vec![section("Brown rice", "V", Some(rice), Some(grains))]))
        .await
        .expect("save the rename");
    let second = graph
        .commit(&cook(), &change_id, renamed.ref_.version, &CommitOptions::default())
        .await
        .expect("commit the rename")
        .commit
        .expect("a commit");
    assert_eq!(second.schema_epoch, SHELF_GRAPH_SCHEMA_EPOCH);
    let changes = graph.diff(&old, &uuid(&second.id)).await.expect("diff");
    let changed: Vec<_> = changes.iter().map(|c| (c.entity_key, c.operation.clone())).collect();
    assert_eq!(changed, vec![(rice, ShelfPatchOperation::Update)]);

    // A release of the older commit writes its sections as they read now.
    graph.release(&cook(), &root, &old, 0).await.expect("release");
    let rows = sql.query("SELECT heading_text || '/' || sort_key FROM section_released ORDER BY 1", &[]).await.expect("read section_released");
    let released: Vec<String> = rows.iter().map(|r| r.get(0)).collect();
    assert_eq!(released, ["Grains/V", "Rice/V", "Spices/V"]);

    drop(graph);
    drop(sql);
    admin.batch_execute(&format!("DROP DATABASE IF EXISTS {database} WITH (FORCE)")).await.expect("drop the database");
}
`
