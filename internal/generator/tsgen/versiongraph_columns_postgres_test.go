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

// graphColumnsFixture is the DB fixture whose version graph's root and
// member name their columns with @column (#661).
const graphColumnsFixture = "fixture-graph-columns-db"

// TestVersionGraphColumnsOnPostgres generates fixture-graph-columns-db's
// TypeScript package, whose Shelf root and Section member name their
// columns with @column (#661), type-checks it, and runs
// versionGraphColumnsTest in it with bun against the Postgres at
// SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL: sections saved through
// the facade land in the renamed columns, compose, commit, merge and
// materialize back with every field, a conflict names its unit by the
// field, and a release writes section_released, whose root and content
// columns take the member's names, which the package's orm.ts reads back.
// The test file creates a database of its own there and drops it after.
func TestVersionGraphColumnsOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	if os.Getenv("SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL") == "" {
		t.Skip("set SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL to run the TypeScript version graph with @column overrides against Postgres")
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, graphColumnsFixture))
	if err != nil {
		t.Fatalf("load %s: %v", graphColumnsFixture, err)
	}
	typesRoot, bunPath := buildTSPackages(t, []tsPackageCase{{name: graphColumnsFixture, schema: schema}})
	dir := filepath.Join(typesRoot, graphColumnsFixture)

	ddl, err := sqlgen.Generate(schema, sqlgen.Options{SchemaName: graphColumnsFixture})
	if err != nil {
		t.Fatalf("generate ddl: %v", err)
	}
	ddlDir := filepath.Join(dir, "ddl")
	if err := sqlgen.WriteDDL(ddl, ddlDir); err != nil {
		t.Fatalf("write ddl: %v", err)
	}
	createSQL := filepath.Join(ddlDir, "create.sql")
	pgtest.WriteCreateSQL(t, createSQL, createSQL)

	paths := testpaths.Local(t)
	source := strings.NewReplacer(
		"PG_MODULE", filepath.Join(paths.VersionGraphTypeScript, "node_modules", "pg", "lib", "index.js"),
		"CREATE_SQL", createSQL,
	).Replace(versionGraphColumnsTest)
	if err := os.WriteFile(filepath.Join(dir, "graph_columns.test.ts"), []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	report := filepath.Join(dir, "graph_columns.junit.xml")
	run := exec.Command(bunPath, "test", "./graph_columns.test.ts", "--timeout=120000", "--reporter=junit", "--reporter-outfile="+report)
	run.Dir = dir
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("the columns test failed: %v\n%s", err, out)
	}
	junit, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("read bun's report: %v\n%s", err, out)
	}
	cases, err := junitTestcases(junit)
	if err != nil {
		t.Fatalf("parse bun's report: %v\n%s", err, junit)
	}
	const name = "the facade reads and writes the columns @column names"
	if tc, ok := cases[name]; !ok || tc.Failure != nil || tc.Skipped != nil {
		t.Fatalf("%q did not run and pass:\n%s", name, junit)
	}
	t.Logf("bun ran the columns test:\n%s", out)
}

// versionGraphColumnsTest drives the generated ShelfGraph with bun.
// PG_MODULE and CREATE_SQL are replaced with the pg driver the
// version-graph package installs and the fixture's DDL.
const versionGraphColumnsTest = `import { afterAll, beforeAll, expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import pg from "PG_MODULE";
import { pgPool } from "@superschematic/versiongraph/postgres";
import { createOrm } from "./orm";
import { ShelfGraph } from "./versiongraph";
import { ShelfEntityKind, ShelfPatchOperation, type Section } from "./types";

const dsn = process.env.SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL!;
const database = "vg_columns_ts_" + process.pid + "_" + Date.now();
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

test("the facade reads and writes the columns @column names", async () => {
  const root = "00000000-0000-4000-8000-000000000001";
  await pool.query("INSERT INTO shelf (shelf_uuid, shelf_label) VALUES ($1::uuid, 'Pantry')", [root]);
  const g = new ShelfGraph(pgPool(pool), { actor });
  const main = await g.createPrimary(root, "main");
  const draft = await g.branch(main.id, "draft");
  const section = (heading: string, rank: string, more: object = {}) => ({ heading, rank, ...more }) as unknown as Section;

  // Two top sections, then one under the second: the parent key, the
  // order and the heading go through the facade into their columns.
  let saved = await g.save(draft.id, draft.version, { section: { upsert: [section("Spices", "F"), section("Grains", "V")] } });
  const [spices, grains] = saved.saved.section.map((s) => s.entityKey!);
  saved = await g.save(draft.id, saved.ref.version, { section: { upsert: [section("Rice", "V", { parentKey: grains })] } });
  const rice = saved.saved.section[0]!.entityKey!;
  const stored = await pool.query(
    "SELECT heading_text AS heading, sort_key AS rank, parent_section IS NOT NULL AS nested, owning_shelf = $2::uuid AS owned, updated_by = $3::uuid AS stamped FROM section WHERE ref_id = $1::uuid ORDER BY heading_text",
    [hyphenated(draft.id), root, actor],
  );
  expect(stored.rows).toEqual([
    { heading: "Grains", rank: "V", nested: false, owned: true, stamped: true },
    { heading: "Rice", rank: "V", nested: true, owned: true, stamped: true },
    { heading: "Spices", rank: "F", nested: false, owned: true, stamped: true },
  ]);

  // Compose and arrange read and write through the renamed columns.
  expect(headings(await g.compose(draft.id))).toEqual(["Grains", "Rice", "Spices"]);
  const arranged = await g.arrange(draft.id, saved.ref.version, "section", null, [grains!, spices!]);
  await g.commit(draft.id, arranged.ref.version, { message: "sections" });
  const merged = await g.merge(draft.id, main.id, main.version, [], { message: "sections", tag: true });
  const tree = await g.materialize(merged.commit!.id);
  expect(headings(tree)).toEqual(["Grains", "Rice", "Spices"]);
  for (const s of tree.section) {
    expect(s.shelf.id).toBe(base62(root));
    expect(s.parentKey ?? null).toBe(s.entityKey === rice ? grains! : null);
  }

  // Two change sets rename Rice differently: the conflict names its unit
  // by the field, heading, though its column is heading_text, and a
  // resolution of that unit settles it.
  const ours = await g.branch(main.id, "ours");
  const theirs = await g.branch(main.id, "theirs");
  const rename = (heading: string) => ({ section: { upsert: [section(heading, "V", { entityKey: rice, parentKey: grains })] } });
  const ourSave = await g.save(ours.id, ours.version, rename("Brown rice"));
  await g.commit(ours.id, ourSave.ref.version, { message: "ours" });
  const theirSave = await g.save(theirs.id, theirs.version, rename("Wild rice"));
  await g.commit(theirs.id, theirSave.ref.version, { message: "theirs" });
  const first = await g.merge(ours.id, main.id, merged.ref.version, [], { message: "ours" });
  const conflicted = await g.merge(theirs.id, main.id, first.ref.version, [], { message: "theirs" });
  expect(conflicted.commit).toBeNull();
  expect(conflicted.conflicts.map((c) => [c.kind, c.entityKey, c.path, JSON.parse(c.ours!), JSON.parse(c.theirs!)])).toEqual([
    [ShelfEntityKind.Section, rice, "/heading", "Brown rice", "Wild rice"],
  ]);
  const resolved = await g.merge(
    theirs.id,
    main.id,
    first.ref.version,
    conflicted.conflicts.map((c) => ({ kind: c.kind, entityKey: c.entityKey, path: c.path, take: "theirs" as const })),
    { message: "theirs", tag: true },
  );
  expect(resolved.conflicts).toEqual([]);
  const settled = await g.materialize(resolved.commit!.id);
  expect(settled.section.find((s) => s.entityKey === rice)!.heading).toBe("Wild rice");

  // A release writes section_released, whose root and content columns
  // take the member's names; the ORM reads them back.
  await g.release(root, resolved.commit!.id, 0);
  const released = await pool.query(
    "SELECT heading_text AS heading, sort_key IS NOT NULL AS ranked, parent_section IS NOT NULL AS nested FROM section_released WHERE owning_shelf = $1::uuid ORDER BY heading_text",
    [root],
  );
  expect(released.rows).toEqual([
    { heading: "Grains", ranked: true, nested: false },
    { heading: "Spices", ranked: true, nested: false },
    { heading: "Wild rice", ranked: true, nested: true },
  ]);
  const orm = createOrm(pool);
  const read = await orm.sectionReleased.findMany({ shelfId: { eq: base62(root) } }, { orderBy: [{ field: "heading" }] });
  expect(read.rows.map((s) => [s.heading, s.parentKey ?? null, s.shelfId])).toEqual([
    ["Grains", null, base62(root)],
    ["Spices", null, base62(root)],
    ["Wild rice", grains!, base62(root)],
  ]);
  expect((await g.released(root)).tree.section.length).toBe(3);

  // An entity's history reads the member's history, keyed by its
  // renamed key column.
  expect((await g.entityHistory(root, ShelfEntityKind.Section, rice)).map((c) => c.operation)).toEqual([
    ShelfPatchOperation.Update,
    ShelfPatchOperation.Update,
    ShelfPatchOperation.Add,
  ]);
});

function headings(tree: { section: Section[] }): string[] {
  return tree.section.map((s) => s.heading).sort();
}

function base62(id: string): string {
  const alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz";
  let n = BigInt("0x" + id.replace(/-/g, ""));
  let out = "";
  while (n > 0n) {
    out = alphabet[Number(n % 62n)] + out;
    n /= 62n;
  }
  return out || "0";
}

function hyphenated(id: string): string {
  const alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz";
  let n = 0n;
  for (const c of id) n = n * 62n + BigInt(alphabet.indexOf(c));
  const hex = n.toString(16).padStart(32, "0");
  return [hex.slice(0, 8), hex.slice(8, 12), hex.slice(12, 16), hex.slice(16, 20), hex.slice(20)].join("-");
}
`
