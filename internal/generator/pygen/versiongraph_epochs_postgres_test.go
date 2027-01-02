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

// TestVersionGraphEpochsOnPostgres generates fixture-graph-columns-db's
// Python types package with the epoch steps of pgtest.GraphEpochs declared
// on its graph, and runs versionGraphEpochsTest against the Postgres
// SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL names, in the version
// graph's Python uv environment: a commit written before the step reads back
// through the Shelf graph's facade in the columns the tables have now, and
// can be built on and released (#1254). The test creates a database of its
// own there and drops it after.
func TestVersionGraphEpochsOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated facade in -short mode")
	}
	if os.Getenv("SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL") == "" {
		t.Skip("set SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL to read a commit of an older schema epoch against Postgres")
	}
	uv, err := exec.LookPath("uv")
	if err != nil {
		t.Skip("uv not available; skipping the generated Python facade")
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
	createSQL, ageSQL := filepath.Join(ddlDir, "create.sql"), filepath.Join(ddlDir, "age.sql")
	pgtest.WriteCreateSQL(t, createSQL, createSQL)
	if err := os.WriteFile(ageSQL, []byte(pgtest.GraphEpochsSQL()), 0o644); err != nil {
		t.Fatal(err)
	}
	test := filepath.Join(root, "test_graph_epochs.py")
	if err := os.WriteFile(test, []byte(strings.ReplaceAll(versionGraphEpochsTest, "MODULE", output.PythonModuleName)), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(uv, "run", "--project", paths.VersionGraphPython, "python", "-m", "pytest", "-v", "-p", "no:cacheprovider", test)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "PYTHONPATH="+outDir, "FACADE_DDL="+createSQL, "FACADE_AGE="+ageSQL)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the generated facade's tests: %v\n%s", err, out)
	}
	if name := "test_a_commit_of_an_older_schema_epoch_reads_in_the_columns_of_now"; !strings.Contains(string(out), name+" PASSED") {
		t.Fatalf("the generated package did not pass %s:\n%s", name, out)
	}
}

// versionGraphEpochsTest is the pytest file that imports the generated
// package, whose module name is MODULE.
const versionGraphEpochsTest = `import json
import os
import time

import psycopg
from psycopg.conninfo import make_conninfo

from MODULE.types import Section
from MODULE.versiongraph_shelf import SHELF_GRAPH_SCHEMA_EPOCH, ShelfEdits, ShelfGraph
from superschematic_versiongraph.facade import CommitOptions, TypedKindEdits, psycopg_client

DSN = os.environ["SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL"]
COOK = "5f0c3a52-8a5e-4c1b-9d1e-2f6f1b7c8d90"
PANTRY = "00000000-0000-4000-8000-00000000a0a0"


def section(heading, rank, **more):
    value = {"heading": heading, "rank": rank, "updatedAt": "2026-01-01T00:00:00Z", "updatedBy": COOK, **more}
    return Section.model_validate_json(json.dumps(value))


def edits(*sections):
    return ShelfEdits(section=TypedKindEdits(upsert=list(sections)))


def test_a_commit_of_an_older_schema_epoch_reads_in_the_columns_of_now():
    database = f"vg_py_epochs_{os.getpid()}_{time.time_ns()}"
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


def read(tree):
    return sorted((s.heading, s.rank, s.parent_key) for s in tree.section)


def run(g, sql):
    main = g.create_primary(PANTRY, "main")
    draft = g.branch(main.id, "draft")
    saved = g.save(draft.id, draft.version, edits(section("Spices", "F"), section("Grains", "V")))
    grains = saved.saved.section[1].entity_key
    saved = g.save(draft.id, saved.ref.version, edits(section("Rice", "V", parentKey=grains)))
    rice = saved.saved.section[0].entity_key
    g.commit(draft.id, saved.ref.version, CommitOptions("sections"))
    merged = g.merge(draft.id, main.id, main.version, options=CommitOptions("sections", True))

    # The commits are now ones written before the step, and read in the
    # columns the table has now.
    with open(os.environ["FACADE_AGE"], encoding="utf-8") as age:
        sql.execute(age.read())
    sections = [("Grains", "V", None), ("Rice", "V", grains), ("Spices", "V", None)]
    assert read(g.materialize(merged.commit.id)) == sections

    # A commit built on it records the graph's own epoch, and differs from
    # it by the one section it changed.
    change = g.branch(main.id, "rename")
    renamed = g.save(change.id, change.version, edits(section("Brown rice", "V", entityKey=rice, parentKey=grains)))
    second = g.commit(change.id, renamed.ref.version, CommitOptions("rename"))
    assert second.commit.schema_epoch == SHELF_GRAPH_SCHEMA_EPOCH
    assert [(c.entity_key, c.operation) for c in g.diff(merged.commit.id, second.commit.id)] == [(rice, "UPDATE")]

    # A release of the older commit writes its sections as they read now.
    g.release(PANTRY, merged.commit.id, 0)
    assert read(g.released(PANTRY).tree) == sections
    released = sql.execute("SELECT heading_text || '/' || sort_key FROM section_released ORDER BY 1").fetchall()
    assert released == [("Grains/V",), ("Rice/V",), ("Spices/V",)]
`
