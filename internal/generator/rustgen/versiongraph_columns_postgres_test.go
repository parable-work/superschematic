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

// TestVersionGraphColumnsOnPostgres generates fixture-graph-columns-db's
// Rust types crate, whose Shelf root and Section member name their columns
// with @column (#661), and runs versionGraphColumnsTest in it against the
// Postgres SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL names: sections
// saved through the facade land in the renamed columns and read back from
// a commit with every field, a conflict names its unit by the field, and a
// release writes section_released, whose root and content columns take the
// member's names, which the generated repository of SectionReleased reads
// back. The test creates a database of its own there and drops it after.
func TestVersionGraphColumnsOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the compiled facade in -short mode")
	}
	if os.Getenv("SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL") == "" {
		t.Skip("set SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL to run the version graph with @column overrides against Postgres")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the compiled facade")
	}
	const service = "fixture-graph-columns-db"
	schema, err := loader.LoadService(filepath.Join(fixturesDir, service))
	if err != nil {
		t.Fatalf("load %s: %v", service, err)
	}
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
	createSQL := filepath.Join(root, "sql", "create.sql")
	pgtest.WriteCreateSQL(t, createSQL, createSQL)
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
	source := strings.ReplaceAll(versionGraphColumnsTest, "CRATE", strings.ReplaceAll(output.CrateName, "-", "_"))
	if err := os.WriteFile(filepath.Join(testsDir, "columns.rs"), []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(cargo, "test", "--test", "columns", "--features", "postgres")
	cmd.Dir = outDir
	cmd.Env = append(os.Environ(),
		"CARGO_TARGET_DIR="+filepath.Join(root, "target"),
		"FACADE_DDL="+createSQL,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the generated facade's test: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "test facade_reads_and_writes_the_columns_column_names ... ok") {
		t.Fatalf("the generated crate did not run its columns test:\n%s", out)
	}
}

// versionGraphColumnsTest is the generated crate's tests/columns.rs; CRATE
// is the crate's name as Rust spells it.
const versionGraphColumnsTest = `use std::str::FromStr;

use serde_json::json;
use superschematic_versiongraph_engine::postgres::TokioPostgres;
use superschematic_versiongraph_engine::{CommitOptions, Take};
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

async fn current_version(graph: &ShelfGraph, id: &IdentityUUID) -> i64 {
    let mut tx = graph.engine().storage().begin().await.expect("begin");
    let r = tx.read_ref(&id.to_string()).await.expect("read the ref");
    tx.rollback().await.expect("roll back");
    r.version
}

#[tokio::test]
async fn facade_reads_and_writes_the_columns_column_names() {
    let dsn = std::env::var("SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL").expect("the database");
    let ddl = std::fs::read_to_string(std::env::var("FACADE_DDL").expect("the DDL")).expect("read the DDL");
    let nanos = std::time::SystemTime::now().duration_since(std::time::UNIX_EPOCH).expect("clock").as_nanos();
    let database = format!("vg_rust_columns_{nanos}_{}", std::process::id());
    let admin = connect(&dsn, None).await;
    admin.batch_execute(&format!("CREATE DATABASE {database}")).await.expect("create the database");
    let sql = connect(&dsn, Some(&database)).await;
    sql.batch_execute(&ddl).await.expect("apply the DDL");
    let root = IdentityUUID::new_v4();
    let root_text = root.to_uuid().to_string();
    sql.execute("INSERT INTO shelf (shelf_uuid, shelf_label) VALUES ($1::text::uuid, 'Pantry')", &[&root_text])
        .await
        .expect("insert the shelf");
    let graph = ShelfGraph::postgres(TokioPostgres::new(connect(&dsn, Some(&database)).await)).expect("the graph");

    let main = graph.create_primary(&cook(), &root, "main").await.expect("create_primary");
    let main_id = uuid(&main.id);
    let draft = graph.branch(&cook(), &main_id, "draft").await.expect("branch");
    let saved = graph
        .save(&cook(), &uuid(&draft.id), draft.version, &edits(vec![section("Spices", "F", None, None), section("Grains", "V", None, None)]))
        .await
        .expect("save the top sections");
    let (spices, grains) = (saved.saved.section[0].entity_key.expect("a key"), saved.saved.section[1].entity_key.expect("a key"));
    let saved = graph
        .save(&cook(), &uuid(&draft.id), saved.ref_.version, &edits(vec![section("Rice", "V", None, Some(grains))]))
        .await
        .expect("save the nested section");
    let rice = saved.saved.section[0].entity_key.expect("a key");
    // The rows are in the columns @column names.
    let rows = sql
        .query(
            "SELECT heading_text, sort_key, parent_section IS NOT NULL, owning_shelf = $1::text::uuid FROM section ORDER BY heading_text",
            &[&root_text],
        )
        .await
        .expect("read section");
    let got: Vec<(String, String, bool, bool)> = rows.iter().map(|r| (r.get(0), r.get(1), r.get(2), r.get(3))).collect();
    let want: Vec<(String, String, bool, bool)> = vec![
        ("Grains".to_owned(), "V".to_owned(), false, true),
        ("Rice".to_owned(), "V".to_owned(), true, true),
        ("Spices".to_owned(), "F".to_owned(), false, true),
    ];
    assert_eq!(got, want);

    let arranged = graph
        .arrange(&cook(), &uuid(&draft.id), saved.ref_.version, &ShelfEntityKind::Section, None, &[grains, spices])
        .await
        .expect("arrange");
    graph.commit(&cook(), &uuid(&draft.id), arranged.ref_.version, &CommitOptions::default()).await.expect("commit");
    let tagged = CommitOptions { message: "sections".to_owned(), tag: true, ..CommitOptions::default() };
    let merged = graph.merge(&cook(), &uuid(&draft.id), &main_id, main.version, &[], &tagged).await.expect("merge");
    let tree = graph.materialize(&uuid(&merged.commit.expect("a commit").id)).await.expect("materialize");
    let mut read: Vec<(String, Option<IdentityUUID>)> = tree.section.iter().map(|s| (s.heading.clone(), s.parent_key)).collect();
    read.sort_by(|a, b| a.0.cmp(&b.0));
    assert_eq!(read, vec![("Grains".to_owned(), None), ("Rice".to_owned(), Some(grains)), ("Spices".to_owned(), None)]);

    // Two change sets rename Rice: the conflict names its unit by the
    // field, heading, though its column is heading_text.
    let ours = graph.branch(&cook(), &main_id, "ours").await.expect("branch ours");
    let theirs = graph.branch(&cook(), &main_id, "theirs").await.expect("branch theirs");
    for (r, heading) in [(&ours, "Brown rice"), (&theirs, "Wild rice")] {
        let renamed = graph
            .save(&cook(), &uuid(&r.id), r.version, &edits(vec![section(heading, "V", Some(rice), Some(grains))]))
            .await
            .expect("save the rename");
        graph.commit(&cook(), &uuid(&r.id), renamed.ref_.version, &CommitOptions::default()).await.expect("commit the rename");
    }
    graph
        .merge(&cook(), &uuid(&ours.id), &main_id, current_version(&graph, &main_id).await, &[], &CommitOptions::default())
        .await
        .expect("merge ours");
    let conflicted = graph
        .merge(&cook(), &uuid(&theirs.id), &main_id, current_version(&graph, &main_id).await, &[], &CommitOptions::default())
        .await
        .expect("merge theirs");
    assert_eq!(conflicted.conflicts.len(), 1, "{conflicted:?}");
    let conflict = &conflicted.conflicts[0];
    assert_eq!((conflict.kind, conflict.entity_key, conflict.path.as_str()), (ShelfEntityKind::Section, rice, "/heading"));
    let resolution = ShelfResolution { kind: ShelfEntityKind::Section, entity_key: rice, path: "/heading".to_owned(), take: Some(Take::Theirs), value: None };
    let settled = graph
        .merge(&cook(), &uuid(&theirs.id), &main_id, current_version(&graph, &main_id).await, &[resolution], &tagged)
        .await
        .expect("merge theirs with a resolution");
    let commit = settled.commit.expect("a merge commit");

    // A release writes section_released, whose root and content columns
    // take the member's names; the generated repository reads it back.
    graph.release(&cook(), &root, &uuid(&commit.id), 0).await.expect("release");
    let rows = sql
        .query(
            "SELECT heading_text, parent_section IS NOT NULL FROM section_released WHERE owning_shelf = $1::text::uuid ORDER BY heading_text",
            &[&root_text],
        )
        .await
        .expect("read section_released");
    let got: Vec<(String, bool)> = rows.iter().map(|r| (r.get(0), r.get(1))).collect();
    assert_eq!(got, vec![("Grains".to_owned(), false), ("Spices".to_owned(), false), ("Wild rice".to_owned(), true)]);
    let mut config: tokio_postgres::Config = dsn.parse().expect("the database URL");
    config.dbname(&database);
    let manager = orm::postgres::deadpool_postgres::Manager::new(config, tokio_postgres::NoTls);
    let pool = orm::postgres::deadpool_postgres::Pool::builder(manager).max_size(1).build().expect("the pool");
    {
        let client = pool.get().await.expect("a connection of the pool");
        let repositories = orm::postgres::Repositories::new(&client).expect("the repositories");
        let sections = repositories.section_released().expect("the repository of SectionReleased");
        let of_root = orm::SectionReleasedFilter { shelf_id: Some(orm::Equals::eq(root)), ..Default::default() };
        let by_heading = orm::FindOptions { order_by: vec![orm::OrderBy::asc("heading")], ..Default::default() };
        let found = sections.find_many(Some(&of_root), &by_heading).await.expect("find the released sections");
        let read: Vec<(String, Option<IdentityUUID>)> = found.rows.iter().map(|row| (row.heading.clone(), row.parent_key)).collect();
        assert_eq!(read, vec![("Grains".to_owned(), None), ("Spices".to_owned(), None), ("Wild rice".to_owned(), Some(grains))]);
    }
    let history = graph.entity_history(&root, &ShelfEntityKind::Section, &rice).await.expect("entity history");
    let operations: Vec<ShelfPatchOperation> = history.iter().map(|c| c.operation.clone()).collect();
    assert_eq!(operations, vec![ShelfPatchOperation::Update, ShelfPatchOperation::Update, ShelfPatchOperation::Add]);

    drop(graph);
    drop(sql);
    drop(pool);
    admin.batch_execute(&format!("DROP DATABASE IF EXISTS {database} WITH (FORCE)")).await.expect("drop the database");
}
`
