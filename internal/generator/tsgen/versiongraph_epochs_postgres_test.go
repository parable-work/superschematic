package tsgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
	"github.com/parable-work/superschematic/loader"
)

// TestVersionGraphEpochsOnPostgres generates fixture-graph-columns-db's
// TypeScript package with the epoch steps of pgtest.GraphEpochs declared on
// its graph, type-checks it, and runs versionGraphEpochsTest in it with bun
// against the Postgres at SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL: a
// commit written before the step reads back through the Shelf graph's facade
// in the columns the tables have now, and can be built on and released
// (#1254). The test file creates a database of its own there and drops it
// after.
func TestVersionGraphEpochsOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	if os.Getenv("SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL") == "" {
		t.Skip("set SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL to read a commit of an older schema epoch against Postgres")
	}
	const service = pgtest.GraphEpochsFixture
	schema, err := loader.LoadService(filepath.Join(fixturesDir, service))
	if err != nil {
		t.Fatalf("load %s: %v", service, err)
	}
	graph := schema.Types["Shelf"].VersionGraph
	graph.SchemaEpoch, graph.Epochs = 1, pgtest.GraphEpochs()
	typesRoot, bunPath := buildTSPackages(t, []tsPackageCase{{name: service, schema: schema}})
	dir := filepath.Join(typesRoot, service)

	ddl, err := sqlgen.Generate(schema, sqlgen.Options{SchemaName: service})
	if err != nil {
		t.Fatalf("generate ddl: %v", err)
	}
	ddlDir := filepath.Join(dir, "ddl")
	if err := sqlgen.WriteDDL(ddl, ddlDir); err != nil {
		t.Fatalf("write ddl: %v", err)
	}
	createSQL, ageSQL := filepath.Join(ddlDir, "create.sql"), filepath.Join(ddlDir, "age.sql")
	pgtest.WriteCreateSQL(t, createSQL, createSQL)
	if err := os.WriteFile(ageSQL, []byte(pgtest.GraphEpochsSQL()), 0o644); err != nil {
		t.Fatal(err)
	}

	source := strings.NewReplacer(
		"PG_MODULE", filepath.Join(testpaths.Local(t).VersionGraphTypeScript, "node_modules", "pg", "lib", "index.js"),
		"CREATE_SQL", createSQL,
		"AGE_SQL", ageSQL,
	).Replace(versionGraphEpochsTest)
	if err := os.WriteFile(filepath.Join(dir, "graph_epochs.test.ts"), []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	report := filepath.Join(dir, "graph_epochs.junit.xml")
	run := exec.Command(bunPath, "test", "./graph_epochs.test.ts", "--timeout=120000", "--reporter=junit", "--reporter-outfile="+report)
	run.Dir = dir
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("the epochs test failed: %v\n%s", err, out)
	}
	junit, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("read bun's report: %v\n%s", err, out)
	}
	cases, err := junitTestcases(junit)
	if err != nil {
		t.Fatalf("parse bun's report: %v\n%s", err, junit)
	}
	const name = "a commit of an older schema epoch reads in the columns of now"
	if tc, ok := cases[name]; !ok || tc.Failure != nil || tc.Skipped != nil {
		t.Fatalf("%q did not run and pass:\n%s", name, junit)
	}
}

// versionGraphEpochsTest drives the generated ShelfGraph with bun.
// PG_MODULE, CREATE_SQL and AGE_SQL are replaced with the pg driver the
// version-graph package installs, the fixture's DDL and
// pgtest.GraphEpochsSQL.
const versionGraphEpochsTest = `import { afterAll, beforeAll, expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import pg from "PG_MODULE";
import { pgPool } from "@superschematic/versiongraph/postgres";
import { ShelfGraph, ShelfGraphSchemaEpoch } from "./versiongraph";
import type { Section } from "./types";

const dsn = process.env.SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL!;
const database = "vg_epochs_ts_" + process.pid + "_" + Date.now();
const actor = "5f0c3a52-8a5e-4c1b-9d1e-2f6f1b7c8d90";
const admin = new pg.Client({ connectionString: dsn });
let pool: pg.Pool;

beforeAll(async () => {
  await admin.connect();
  await admin.query("CREATE DATABASE " + database);
  const url = new URL(dsn);
  url.pathname = "/" + database;
  pool = new pg.Pool({ connectionString: url.href });
  await pool.query(readFileSync("CREATE_SQL", "utf8"));
});

afterAll(async () => {
  await pool.end();
  await admin.query("DROP DATABASE IF EXISTS " + database + " WITH (FORCE)");
  await admin.end();
});

test("a commit of an older schema epoch reads in the columns of now", async () => {
  const root = "00000000-0000-4000-8000-000000000001";
  await pool.query("INSERT INTO shelf (shelf_uuid, shelf_label) VALUES ($1::uuid, 'Pantry')", [root]);
  const g = new ShelfGraph(pgPool(pool), { actor });
  const main = await g.createPrimary(root, "main");
  const draft = await g.branch(main.id, "draft");
  const section = (heading: string, rank: string, more: object = {}) => ({ heading, rank, ...more }) as unknown as Section;
  let saved = await g.save(draft.id, draft.version, { section: { upsert: [section("Spices", "F"), section("Grains", "V")] } });
  const grains = saved.saved.section[1]!.entityKey!;
  saved = await g.save(draft.id, saved.ref.version, { section: { upsert: [section("Rice", "V", { parentKey: grains })] } });
  const rice = saved.saved.section[0]!.entityKey!;
  await g.commit(draft.id, saved.ref.version, { message: "sections" });
  const merged = await g.merge(draft.id, main.id, main.version, [], { message: "sections", tag: true });

  // The commits are now ones written before the step, and read in the
  // columns the table has now.
  await pool.query(readFileSync("AGE_SQL", "utf8"));
  const read = (sections: Section[]) => sections.map((s) => [s.heading, s.rank, s.parentKey ?? null]).sort();
  const sections = [
    ["Grains", "V", null],
    ["Rice", "V", grains],
    ["Spices", "V", null],
  ];
  expect(read((await g.materialize(merged.commit!.id)).section)).toEqual(sections);

  // A commit built on it records the graph's own epoch, and differs from
  // it by the one section it changed.
  const change = await g.branch(main.id, "rename");
  const renamed = await g.save(change.id, change.version, {
    section: { upsert: [section("Brown rice", "V", { entityKey: rice, parentKey: grains })] },
  });
  const second = await g.commit(change.id, renamed.ref.version, { message: "rename" });
  expect(second.commit!.schemaEpoch).toBe(ShelfGraphSchemaEpoch);
  expect((await g.diff(merged.commit!.id, second.commit!.id)).map((c) => [c.entityKey, c.operation as string])).toEqual([[rice, "UPDATE"]]);

  // A release of the older commit writes its sections as they read now.
  await g.release(root, merged.commit!.id, 0);
  expect(read((await g.released(root)).tree.section)).toEqual(sections);
  const released = await pool.query("SELECT heading_text || '/' || sort_key AS section FROM section_released ORDER BY 1");
  expect(released.rows.map((r) => r.section)).toEqual(["Grains/V", "Rice/V", "Spices/V"]);
});
`
