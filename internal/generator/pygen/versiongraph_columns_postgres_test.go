package pygen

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
// Python types package, whose Shelf root and Section member name their
// columns with @column (#661), and runs versionGraphColumnsTest against the
// Postgres SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL names, in the
// version graph's Python uv environment: sections saved through the facade
// land in the renamed columns and read back from a commit with every
// field, a conflict names its unit by the field, and a release writes
// section_released, whose root and content columns take the member's
// names. The test creates a database of its own there and drops it after.
func TestVersionGraphColumnsOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated facade in -short mode")
	}
	if os.Getenv("SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL") == "" {
		t.Skip("set SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL to run the Python version graph with @column overrides against Postgres")
	}
	uv, err := exec.LookPath("uv")
	if err != nil {
		t.Skip("uv not available; skipping the generated Python facade")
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
	root := t.TempDir()
	outDir := filepath.Join(root, output.PythonModuleName)
	paths := testpaths.Local(t)
	if err := SetVersionGraphPath(output, paths, outDir); err != nil {
		t.Fatal(err)
	}
	if err := WriteTypes(output, outDir); err != nil {
		t.Fatalf("write types: %v", err)
	}
	ddl, err := sqlgen.Generate(schema, sqlgen.Options{SchemaName: service})
	if err != nil {
		t.Fatalf("generate ddl: %v", err)
	}
	ddlDir := filepath.Join(root, "ddl")
	if err := sqlgen.WriteDDL(ddl, ddlDir); err != nil {
		t.Fatalf("write ddl: %v", err)
	}
	createSQL := filepath.Join(ddlDir, "create.sql")
	pgtest.WriteCreateSQL(t, createSQL, createSQL)
	test := filepath.Join(root, "test_graph_columns.py")
	if err := os.WriteFile(test, []byte(strings.ReplaceAll(versionGraphColumnsTest, "MODULE", output.PythonModuleName)), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(uv, "run", "--project", paths.VersionGraphPython, "python", "-m", "pytest", "-v", "-p", "no:cacheprovider", test)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "PYTHONPATH="+outDir, "FACADE_DDL="+createSQL)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the generated facade's tests: %v\n%s", err, out)
	}
	if name := "test_facade_reads_and_writes_the_columns_column_names"; !strings.Contains(string(out), name+" PASSED") {
		t.Fatalf("the generated package did not pass %s:\n%s", name, out)
	}
}

// versionGraphColumnsTest is the pytest file that imports the generated
// package, whose module name is MODULE.
const versionGraphColumnsTest = `import json
import os
import time

import psycopg
from psycopg.conninfo import make_conninfo

from MODULE.types import Section
from MODULE.versiongraph_shelf import ShelfEdits, ShelfGraph
from superschematic_versiongraph.facade import CommitOptions, Resolution, TypedKindEdits, psycopg_client

DSN = os.environ["SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL"]
COOK = "5f0c3a52-8a5e-4c1b-9d1e-2f6f1b7c8d90"
PANTRY = "00000000-0000-4000-8000-00000000a0a0"
PLACEHOLDER = "2026-01-01T00:00:00Z"


def section(heading, rank, **more):
    value = {"heading": heading, "rank": rank, "updatedAt": PLACEHOLDER, "updatedBy": COOK, **more}
    return Section.model_validate_json(json.dumps(value))


def edits(*sections):
    return ShelfEdits(section=TypedKindEdits(upsert=list(sections)))


def test_facade_reads_and_writes_the_columns_column_names():
    database = f"vg_py_columns_{os.getpid()}_{time.time_ns()}"
    with psycopg.connect(DSN, autocommit=True) as admin:
        admin.execute(f"CREATE DATABASE {database}")
    dsn = make_conninfo(DSN, dbname=database)
    sql = psycopg.connect(dsn, autocommit=True)
    engine_connection = psycopg.connect(dsn, autocommit=True)
    try:
        with open(os.environ["FACADE_DDL"], encoding="utf-8") as ddl:
            sql.execute(ddl.read())
        sql.execute("INSERT INTO shelf (shelf_uuid, shelf_label) VALUES (%s::uuid, 'Pantry')", [PANTRY])
        run(ShelfGraph(psycopg_client(engine_connection), actor=COOK), sql)
    finally:
        sql.close()
        engine_connection.close()
        with psycopg.connect(DSN, autocommit=True) as admin:
            admin.execute(f"DROP DATABASE IF EXISTS {database} WITH (FORCE)")


def run(g, sql):
    main = g.create_primary(PANTRY, "main")
    draft = g.branch(main.id, "draft")
    saved = g.save(draft.id, draft.version, edits(section("Spices", "F"), section("Grains", "V")))
    spices, grains = (s.entity_key for s in saved.saved.section)
    saved = g.save(draft.id, saved.ref.version, edits(section("Rice", "V", parentKey=grains)))
    rice = saved.saved.section[0].entity_key
    # The rows are in the columns @column names.
    assert sql.execute(
        "SELECT heading_text, sort_key, parent_section IS NOT NULL, owning_shelf = %s::uuid, updated_by = %s::uuid"
        " FROM section ORDER BY heading_text",
        [PANTRY, COOK],
    ).fetchall() == [("Grains", "V", False, True, True), ("Rice", "V", True, True, True), ("Spices", "F", False, True, True)]
    assert sorted(s.heading for s in g.compose(draft.id).section) == ["Grains", "Rice", "Spices"]

    arranged = g.arrange(draft.id, saved.ref.version, "section", None, [grains, spices])
    g.commit(draft.id, arranged.ref.version, CommitOptions("sections"))
    merged = g.merge(draft.id, main.id, main.version, options=CommitOptions("sections", True))
    tree = g.materialize(merged.commit.id)
    assert sorted((s.heading, s.parent_key) for s in tree.section) == [("Grains", None), ("Rice", grains), ("Spices", None)]

    # Two change sets rename Rice: the conflict names its unit by the
    # field, heading, though its column is heading_text.
    ours = g.branch(main.id, "ours")
    theirs = g.branch(main.id, "theirs")
    for side, heading in ((ours, "Brown rice"), (theirs, "Wild rice")):
        renamed = g.save(side.id, side.version, edits(section(heading, "V", entityKey=rice, parentKey=grains)))
        g.commit(side.id, renamed.ref.version)
    first = g.merge(ours.id, main.id, merged.ref.version)
    conflicted = g.merge(theirs.id, main.id, first.ref.version)
    assert conflicted.commit is None
    assert [(c.kind, c.entity_key, c.path) for c in conflicted.conflicts] == [("section", rice, "/heading")]
    resolved = g.merge(
        theirs.id, main.id, first.ref.version, [Resolution("section", rice, "/heading", take="theirs")],
        options=CommitOptions("theirs", True),
    )
    assert resolved.commit is not None

    # A release writes section_released, whose root and content columns
    # take the member's names.
    g.release(PANTRY, resolved.commit.id, 0)
    assert sql.execute(
        "SELECT heading_text, parent_section IS NOT NULL FROM section_released WHERE owning_shelf = %s::uuid ORDER BY heading_text",
        [PANTRY],
    ).fetchall() == [("Grains", False), ("Spices", False), ("Wild rice", True)]
    assert [change.operation for change in g.entity_history(PANTRY, "section", rice)] == ["UPDATE", "UPDATE", "ADD"]
`
