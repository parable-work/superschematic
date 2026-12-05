package rustgen

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/internal/testpaths"
)

const manyToManySQLiteRustTest = `//! @manyToMany join-table reads and filters in the Rust ORM on SQLite (D107).

use db::orm::sqlite::{rusqlite, Repositories};
use db::orm::*;

fn open() -> rusqlite::Connection {
    let connection = rusqlite::Connection::open_in_memory().expect("open");
    connection
        .execute_batch(include_str!("../create.sql"))
        .expect("create the tables");
    connection
}

fn uuid_to_db(id: &impl std::fmt::Display) -> String {
    let base62 = id.to_string();
    let n = base62.bytes().fold(0u128, |acc, b| {
        let d = match b {
            b'0'..=b'9' => (b - b'0') as u128,
            b'A'..=b'Z' => (b - b'A' + 10) as u128,
            b'a'..=b'z' => (b - b'a' + 36) as u128,
            _ => panic!("invalid base62 byte {b}"),
        };
        acc * 62 + d
    });
    let h = format!("{n:032x}");
    format!("{}-{}-{}-{}-{}", &h[0..8], &h[8..12], &h[12..16], &h[16..20], &h[20..32])
}

#[test]
fn many_to_many_join_reads_and_filters_on_sqlite() {
    let connection = open();
    let orm = Repositories::new(&connection)
        .unwrap()
        .acting(Some("11111111-1111-4111-8111-111111111111".to_owned()));
    let boards = orm.board().unwrap();
    let labels = orm.label().unwrap();

    let board_a = boards
        .create_one(&BoardCreate {
            id: None,
            title: "Alpha".to_owned(),
        })
        .expect("create board A");
    let board_b = boards
        .create_one(&BoardCreate {
            id: None,
            title: "Beta".to_owned(),
        })
        .expect("create board B");
    let board_c = boards
        .create_one(&BoardCreate {
            id: None,
            title: "Empty".to_owned(),
        })
        .expect("create board C");

    let urgent = labels
        .create_one(&LabelCreate {
            id: None,
            name: "urgent".to_owned(),
        })
        .expect("create urgent");
    let backlog = labels
        .create_one(&LabelCreate {
            id: None,
            name: "backlog".to_owned(),
        })
        .expect("create backlog");
    let gone = labels
        .create_one(&LabelCreate {
            id: None,
            name: "gone".to_owned(),
        })
        .expect("create gone");

    connection
        .execute(
            "INSERT INTO board_label (board_id, label_id) VALUES (?1, ?2), (?1, ?3), (?4, ?2), (?4, ?5)",
            rusqlite::params![
                uuid_to_db(&board_a.id),
                uuid_to_db(&urgent.id),
                uuid_to_db(&backlog.id),
                uuid_to_db(&board_b.id),
                uuid_to_db(&gone.id),
            ],
        )
        .expect("insert join pairs");
    labels
        .delete_one(&gone.id, &WriteOptions::default())
        .expect("soft-delete gone label");

    let mut a_names: Vec<String> = boards
        .read_many_of::<LabelRow>("labels", &board_a.id)
        .expect("read board A labels")
        .into_iter()
        .map(|l| l.name)
        .collect();
    a_names.sort();
    assert_eq!(a_names, vec!["backlog", "urgent"]);

    let b_names: Vec<String> = boards
        .read_many_of::<LabelRow>("labels", &board_b.id)
        .expect("read board B labels")
        .into_iter()
        .map(|l| l.name)
        .collect();
    assert_eq!(b_names, vec!["urgent"]);

    let c_labels: Vec<LabelRow> = boards
        .read_many_of::<LabelRow>("labels", &board_c.id)
        .expect("read board C labels");
    assert!(c_labels.is_empty());

    let grouped = boards
        .read_many::<LabelRow>("labels", &[board_a.id.clone(), board_b.id.clone(), board_c.id.clone()])
        .expect("batch read labels");
    assert_eq!(grouped.get(&board_a.id.to_string()).map(Vec::len), Some(2));
    assert_eq!(grouped.get(&board_b.id.to_string()).map(Vec::len), Some(1));
    assert_eq!(grouped.get(&board_c.id.to_string()).map(Vec::len), Some(0));

    let by_urgent = boards
        .find_many(
            Some(&BoardFilter {
                labels: Some(Box::new(LabelFilter {
                    name: Some(Text::eq("urgent".to_owned())),
                    ..Default::default()
                })),
                ..Default::default()
            }),
            &FindOptions {
                order_by: vec![OrderBy::asc("title")],
                ..Default::default()
            },
        )
        .expect("filter by urgent");
    let urgent_titles: Vec<&str> = by_urgent.rows.iter().map(|b| b.title.as_str()).collect();
    assert_eq!(urgent_titles, vec!["Alpha", "Beta"]);

    let by_gone = boards
        .find_many(
            Some(&BoardFilter {
                labels: Some(Box::new(LabelFilter {
                    name: Some(Text::eq("gone".to_owned())),
                    ..Default::default()
                })),
                ..Default::default()
            }),
            &FindOptions::default(),
        )
        .expect("filter by soft-deleted gone");
    assert!(by_gone.rows.is_empty());
}
`

// TestManyToManyRepositoriesOnSQLite generates a Rust crate with @manyToMany
// join tables and runs live read_many / read_many_of / filter tests on SQLite.
func TestManyToManyRepositoriesOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the repositories' cargo test in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping the repositories' test on SQLite")
	}
	paths := testpaths.Local(t)
	schemaDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(schemaDir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(schemaDir, "schema.config.json"), []byte(`{"name":"m2m-db","kind":"DB","outputs":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	const doc = `{
  "name": "m2m-db",
  "kind": "DB",
  "scalars": {
    "Identity.UUID": {"name": "Identity.UUID", "languagePrimitive": "string"},
    "Temporal.DateTime": {"name": "Temporal.DateTime", "languagePrimitive": "string"}
  },
  "types": {
    "Board": {
      "name": "Board",
      "role": "DBTable",
      "fields": [
        {"name": "id", "typeRef": {"name": "Identity.UUID"}, "required": true, "key": true, "autoGenerated": true},
        {"name": "title", "typeRef": {"name": "string"}, "required": true},
        {"name": "labels", "typeRef": {"name": "Label", "isArray": true}, "manyToMany": true}
      ]
    },
    "Label": {
      "name": "Label",
      "role": "DBTable",
      "fields": [
        {"name": "id", "typeRef": {"name": "Identity.UUID"}, "required": true, "key": true, "autoGenerated": true},
        {"name": "name", "typeRef": {"name": "string"}, "required": true},
        {"name": "deletedAt", "typeRef": {"name": "Temporal.DateTime"}}
      ]
    }
  }
}`
	if err := os.WriteFile(filepath.Join(schemaDir, "src", "m2m.schema.json"), []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	schema, err := loader.LoadService(schemaDir)
	if err != nil {
		t.Fatalf("load m2m schema: %v", err)
	}

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	typesDir := filepath.Join(root, "types", "rust", "m2m-db")
	output, err := Generate(schema, Options{SchemaName: "m2m-db", SQLite: true})
	if err != nil {
		t.Fatalf("generate rust types: %v", err)
	}
	if err := SetLocalPaths(output, paths, typesDir); err != nil {
		t.Fatal(err)
	}
	if err := WriteTypes(output, typesDir); err != nil {
		t.Fatal(err)
	}
	model, err := sqlmigrate.BuildModel(schema, sqlgen.Options{SchemaName: "m2m-db"}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatalf("SQLite model: %v", err)
	}
	ddl, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		t.Fatal(err)
	}
	crateDir := filepath.Join(root, "server", "orm-sqlite")
	if err := os.MkdirAll(filepath.Join(crateDir, "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(crateDir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	lock, err := os.ReadFile(filepath.Join(paths.HTTPRuntimeRust, "Cargo.lock"))
	if err != nil {
		t.Fatalf("HTTP runtime lockfile: %v", err)
	}
	manifest := fmt.Sprintf(ormSQLiteManifest, output.CrateName, filepath.ToSlash(typesDir))
	for file, content := range map[string]string{
		"Cargo.toml":          manifest,
		"Cargo.lock":          string(lock),
		"src/lib.rs":          "//! @manyToMany test crate.\n",
		"create.sql":          ddl,
		"tests/m2m_sqlite.rs": manyToManySQLiteRustTest,
	} {
		if err := os.WriteFile(filepath.Join(crateDir, file), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = filepath.Join(root, "target")
	}
	test := exec.Command(cargo, "test", "--quiet")
	test.Dir = crateDir
	test.Env = append(os.Environ(), "CARGO_TARGET_DIR="+target)
	out, err := test.CombinedOutput()
	if err != nil {
		t.Fatalf("cargo test in %s: %v\n%s", crateDir, err, out)
	}
	t.Logf("%s", out)
}
