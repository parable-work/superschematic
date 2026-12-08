package tsgen

import (
	"bytes"
	"encoding/xml"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
	"github.com/parable-work/superschematic/loader"
)

// TestVersionGraphFacadeOnPostgres generates fixture-version-graph-db's
// TypeScript package, whose versiongraph/recipe.ts is the Recipe graph's
// typed facade over the TypeScript engine, type-checks it (tsc, through
// buildTSPackages), and runs versionGraphFacadeTest in it with bun against
// the Postgres at SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL: a value of
// every class through the facade and back, and the operations D19 adds
// (a merge's message and tag, a release and a rollback, released, a rebase
// with a conflict and without, and a sweep) through its typed methods, and
// a released member's rows (D139), which a release writes and the package's
// orm.ts reads through their read-only repository. It
// is the TypeScript counterpart of the ORM generator's
// TestVersionGraphShellOnPostgres. The test file creates a database of its
// own there and drops it after: the graph's sweep lock is an advisory lock,
// which Postgres keys to the database, and go test runs pygen's, rustgen's
// and ormgen's facade tests, which sweep the same graph, beside this one.
// The variable's role must be able to create databases. The package is
// generated with an import permission, and a second one with none (#1043):
// a save, a commit and a merge are written at the time a caller holding the
// permission names, and refused as ImportForbiddenError without it, and on
// the second package whoever asks.
func TestVersionGraphFacadeOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	if os.Getenv("SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL") == "" {
		t.Skip("set SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL to run the TypeScript version graph facade against Postgres")
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-version-graph-db"))
	if err != nil {
		t.Fatalf("load fixture-version-graph-db: %v", err)
	}
	// The package is generated as a DB service that names an import
	// permission generates it (#1043), and once more, under another name,
	// as one that names none.
	const plainPackage = "fixture-version-graph-plain-db"
	typesRoot, bunPath := buildTSPackages(t, []tsPackageCase{
		{name: "fixture-version-graph-db", schema: schema, actor: sqlutil.Actor{ImportPermission: "recipes.import"}},
		{name: plainPackage, schema: schema},
	})
	dir := filepath.Join(typesRoot, "fixture-version-graph-db")

	paths := testpaths.Local(t)
	createSQL := filepath.Join(dir, "create.sql")
	pgtest.WriteCreateSQL(t, filepath.Join(testpaths.RepoRoot(t), "runtime", "versiongraph", "testdata", "fixture", "create.sql"), createSQL)
	source := strings.NewReplacer(
		"PG_MODULE", filepath.Join(paths.VersionGraphTypeScript, "node_modules", "pg", "lib", "index.js"),
		"CREATE_SQL", createSQL,
		"PLAIN_PACKAGE", plainPackage,
	).Replace(versionGraphFacadeTest)
	if err := os.WriteFile(filepath.Join(dir, "graph_facade.test.ts"), []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	report := filepath.Join(dir, "graph_facade.junit.xml")
	// A hook, which creates a database and runs its DDL, may take longer
	// than bun's 5s on a loaded machine, as TestRepositoriesOnPostgres's.
	run := exec.Command(bunPath, "test", "./graph_facade.test.ts", "--timeout=120000", "--reporter=junit", "--reporter-outfile="+report)
	run.Dir = dir
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("the facade test failed: %v\n%s", err, out)
	}
	junit, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("read bun's report: %v\n%s", err, out)
	}
	cases, err := junitTestcases(junit)
	if err != nil {
		t.Fatalf("parse bun's report: %v\n%s", err, junit)
	}
	// Each test ran and passed: a testcase with no failure and no skip.
	for _, name := range []string{
		"the facade keeps every class",
		"the facade arranges a kind ordered by a string key",
		"the facade merges, releases, rebases and sweeps",
		"the facade writes at the time a caller holding the import permission names",
		"a facade generated with no import permission takes no time",
	} {
		tc, ok := cases[name]
		if !ok {
			t.Fatalf("bun did not run %q:\n%s", name, junit)
		}
		if tc.Failure != nil || tc.Skipped != nil {
			t.Fatalf("%q did not pass:\n%s", name, junit)
		}
	}
	t.Logf("bun ran the facade tests:\n%s", out)
}

// junitTestcase is one testcase of a junit report: a failure or skipped
// element, when there is one, is non-nil.
type junitTestcase struct {
	Name    string    `xml:"name,attr"`
	Failure *struct{} `xml:"failure"`
	Skipped *struct{} `xml:"skipped"`
}

// junitTestcases reads every testcase of a junit report, at any depth of
// testsuite nesting, keyed by name.
func junitTestcases(report []byte) (map[string]junitTestcase, error) {
	cases := map[string]junitTestcase{}
	decoder := xml.NewDecoder(bytes.NewReader(report))
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			return cases, nil
		}
		if err != nil {
			return nil, err
		}
		start, ok := token.(xml.StartElement)
		if !ok || start.Name.Local != "testcase" {
			continue
		}
		var tc junitTestcase
		if err := decoder.DecodeElement(&tc, &start); err != nil {
			return nil, err
		}
		cases[tc.Name] = tc
	}
}

// TestJunitTestcases reads each testcase on its own: a self-closing passing
// testcase before a failing one passes, and the failure and the skip stay
// with the testcases that hold them.
func TestJunitTestcases(t *testing.T) {
	report := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<testsuites>
  <testsuite name="a.test.ts">
    <testcase name="passes" classname="a" time="0.1" />
    <testcase name="fails" classname="a" time="0.1">
      <failure type="AssertionError" />
    </testcase>
    <testsuite name="nested">
      <testcase name="skips" classname="a"><skipped /></testcase>
    </testsuite>
  </testsuite>
</testsuites>`)
	cases, err := junitTestcases(report)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][2]bool{}
	for name, tc := range cases {
		got[name] = [2]bool{tc.Failure != nil, tc.Skipped != nil}
	}
	want := map[string][2]bool{"passes": {false, false}, "fails": {true, false}, "skips": {false, true}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("testcases = %v, want %v", got, want)
	}
}

// versionGraphFacadeTest drives the generated RecipeGraph with bun. PG_MODULE
// and CREATE_SQL are replaced with the pg driver the version-graph package
// installs and the fixture's DDL, and PLAIN_PACKAGE with the package
// generated with no import permission.
const versionGraphFacadeTest = `import { afterAll, beforeAll, expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import pg from "PG_MODULE";
import { pgPool } from "@superschematic/versiongraph/postgres";
import { ImportForbiddenError, InvalidTimeError, NotTaggedError, NoParentError } from "@superschematic/versiongraph/facade";
import { createOrm } from "./orm";
import { RecipeGraph, RecipeGraphDescriptor, RecipeGraphImportPermission, RecipeGraphSnapshotEvery } from "./versiongraph";
import * as plain from "../PLAIN_PACKAGE/versiongraph";
import { RecipeEntityKind, RecipePatchOperation, Verdict, type Note, type Part, type Step, type Tasting } from "./types";

const dsn = process.env.SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL!;
// A database of its own: the graph's sweep lock is an advisory lock, which
// Postgres keys to the database, not to a schema. go test runs the other
// languages' facade tests beside this one, and in a database they shared,
// their sweeps would make this one's skip.
const database = "vg_facade_ts_" + process.pid + "_" + Date.now();
const actor = "5f0c3a52-8a5e-4c1b-9d1e-2f6f1b7c8d90";
const admin = new pg.Client({ connectionString: dsn });
let pool: pg.Pool;
let roots = 0;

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

// A new recipe root, as hyphenated text and in its canonical form.
async function recipe(): Promise<string> {
  const id = "00000000-0000-4000-8000-" + String(++roots).padStart(12, "0");
  await pool.query("INSERT INTO recipe (id, title, created_by) VALUES ($1::uuid, 'Bread', $2::uuid)", [id, actor]);
  return id;
}

// Saves a value of every class a descriptor names through the facade,
// commits it and reads it back from the save and from the commit. Each
// field comes back as the typed value of its canonical form: the same
// value, an instant in UTC, a time of day as HH:MM:SS, a duration in the
// scalar core's form and a UUID in base62.
test("the facade keeps every class", async () => {
  const g = new RecipeGraph(pgPool(pool), { actor });
  const root = await recipe();
  const main = await g.createPrimary(root, "main");
  const draft = await g.branch(main.id, "tastings");
  const input = {
    taster: "0e7d4b1a-3c2f-4a6e-8b9d-1f2e3d4c5b6a",
    salty: true,
    score: 4.5,
    servings: 9007199254740991,
    tastedOn: "2026-09-01",
    tastedAt: new Date("2026-09-01T12:30:00.25+02:00"),
    servedAt: "18:30",
    rested: "1.5ms",
    verdict: Verdict.Tweak,
    remarks: { crumb: "open", crust: [1, 2.5] },
    tags: ["sour", 'a "quoted" tag'],
    helpers: [actor],
    bites: [[1, 2], [3]],
  } as Tasting;
  const want: Record<string, unknown> = {
    ...input,
    taster: "RL9PXyoT57JGFsG8bqhP0",
    tastedAt: new Date("2026-09-01T10:30:00.25Z"),
    servedAt: "18:30:00",
    rested: "1500us",
    helpers: ["2tLrGjz6ktIRCukXDsqykS"],
  };
  const saved = await g.save(draft.id, draft.version, { tasting: { upsert: [input] } });
  const committed = await g.commit(draft.id, saved.ref.version);
  expect(committed.commit).not.toBeNull();
  const tree = await g.materialize(committed.commit!.id);
  expect(tree.contentHash).toBe(committed.commit!.contentHash);
  expect([saved.saved.tasting.length, tree.tasting.length]).toEqual([1, 1]);
  for (const [what, got] of [["saved", saved.saved.tasting[0]!], ["materialized", tree.tasting[0]!]] as const) {
    for (const field of Object.keys(want)) {
      expect({ what, field, value: (got as unknown as Record<string, unknown>)[field] }).toEqual({ what, field, value: want[field] });
    }
    expect(got.tastedAt).toBeInstanceOf(Date);
    expect(got.recipe.id).toBe(base62(root));
    expect(typeof got.entityKey).toBe("string");
    expect(got._version).toBe(1);
  }
});

// A kind ordered by a string key (D137): parts saved under the keys
// orderKeys makes, and one moved with arrange, which writes that row alone.
test("the facade arranges a kind ordered by a string key", async () => {
  const g = new RecipeGraph(pgPool(pool), { actor });
  const root = await recipe();
  const main = await g.createPrimary(root, "main");
  const draft = await g.branch(main.id, "parts");
  const keys = await g.orderKeys(null, null, 3);
  expect(keys).toEqual(["F", "V", "k"]);
  expect(await g.orderKeys("V", "W", 1)).toEqual(["VV"]);
  await expect(g.orderKeys("V", "V", 1)).rejects.toMatchObject({ code: "no_order_key" });
  const part = (heading: string, rank: string) => ({ heading, rank }) as unknown as Part;
  const saved = await g.save(draft.id, draft.version, {
    part: { upsert: [part("Mix", keys[0]!), part("Knead", keys[1]!), part("Bake", keys[2]!)] },
  });
  const [mix, knead, bake] = saved.saved.part.map((p) => p.entityKey!);
  const arranged = await g.arrange(draft.id, saved.ref.version, "part", null, [bake!, mix!, knead!]);
  expect(arranged.saved.part.map((p) => [p.heading, p.rank])).toEqual([["Bake", "7"]]);
  expect(arranged.ref.version).toBe(saved.ref.version + 1);
  expect((await g.compose(draft.id)).part.map((p) => p.heading)).toEqual(["Bake", "Mix", "Knead"]);
  await expect(g.arrange(draft.id, arranged.ref.version, "part", null, [bake!, mix!])).rejects.toMatchObject({
    code: "invalid_arrangement",
  });
  // The facade's type names the kinds arrange takes; past it, the core refuses.
  await expect(g.arrange(draft.id, arranged.ref.version, "step" as "part", null, [])).rejects.toMatchObject({
    code: "order_not_a_key",
  });
  await expect(g.arrange(main.id, main.version, "part", null, [])).rejects.toMatchObject({ code: "primary_merge_only" });

  // Part keeps its released rows (D139): a release writes them into
  // recipe_part_released, in its transaction.
  await g.commit(draft.id, arranged.ref.version, { message: "parts" });
  const merged = await g.merge(draft.id, main.id, main.version, [], { message: "parts", tag: true });
  const releasedParts = () =>
    pool.query(
      "SELECT heading, rank, sequence::text AS sequence, commit_id::text AS commit FROM recipe_part_released WHERE recipe_id = $1::uuid ORDER BY rank",
      [root],
    );
  expect((await releasedParts()).rows).toEqual([]);
  await g.release(root, merged.commit!.id, 0);
  // An entity's history is the primary line's commits that changed it
  // (D138): the merge added Bake.
  expect((await g.entityHistory(root, RecipeEntityKind.Part, bake!)).map((c) => [c.commit.id, c.operation])).toEqual([
    [merged.commit!.id, RecipePatchOperation.Add],
  ]);
  expect(await g.entityHistory(root, RecipeEntityKind.Step, bake!)).toEqual([]);
  // The graph names a queue for its commits and one for its releases
  // (D138): the change set's commit and the merge's each enqueued a
  // message in its transaction, and so did the release.
  const queued = await pool.query(
    "SELECT (SELECT count(*) FROM recipe_committed_queue WHERE root = $1::uuid)::int AS commits, (SELECT count(*) FROM recipe_published_queue WHERE root = $1::uuid)::int AS releases",
    [root],
  );
  expect(queued.rows).toEqual([{ commits: 2, releases: 1 }]);
  const commit = hyphenated(merged.commit!.id);
  expect((await releasedParts()).rows).toEqual([
    { heading: "Bake", rank: "7", sequence: "1", commit },
    { heading: "Mix", rank: "F", sequence: "1", commit },
    { heading: "Knead", rank: "V", sequence: "1", commit },
  ]);

  // The same rows through the generated ORM's repository of them, a
  // table's reads: a filter, an order, a count and an include of the root.
  const orm = createOrm(pool);
  const read = await orm.partReleased.findMany(
    { recipeId: { eq: base62(root) } },
    { orderBy: [{ field: "rank" }], include: { recipe: true } },
  );
  expect(read.total).toBe(3);
  expect(read.rows.map((p) => [p.heading, p.rank, p.sequence, p.commitId, p.recipe.title])).toEqual([
    ["Bake", "7", 1, merged.commit!.id, "Bread"],
    ["Mix", "F", 1, merged.commit!.id, "Bread"],
    ["Knead", "V", 1, merged.commit!.id, "Bread"],
  ]);
  const page = await orm.partReleased.findPage({ recipe: { title: { eq: "Bread" } }, recipeId: { eq: base62(root) } }, { sort: { field: "rank" }, limit: 2 });
  expect(page.rows.map((p) => p.heading)).toEqual(["Bake", "Mix"]);
  expect((await orm.partReleased.getOne(page.rows[0]!.id)).entityKey).toBe(bake!);
});

// A change set that starts at an older commit (#1040) merges three ways
// against it, so what the line changed since conflicts with it. Each
// conflict is one unit, named by the typed value's field as an edit names
// it (#1057): a field whose column has another name (parentKey, the column
// parent_key), a group of fields (#1041: a tasting's rating, its score and
// its verdict) and a kind that is one unit (a note). A resolution keyed as
// its conflict was reported is applied, and the entity's history holds its
// row as of each commit (#1038).
test("the facade branches at a commit, names each conflict's unit by field and lists an entity's rows", async () => {
  const g = new RecipeGraph(pgPool(pool), { actor });
  const root = await recipe();
  let main = await g.createPrimary(root, "main");
  const part = (heading: string, rank: string, more: object = {}) => ({ heading, rank, ...more }) as unknown as Part;
  const tasting = (more: object = {}) =>
    ({
      taster: actor,
      salty: true,
      score: 4.5,
      servings: 4,
      tastedOn: "2026-09-01",
      tastedAt: new Date("2026-09-01T10:00:00Z"),
      servedAt: "18:30:00",
      rested: "1h30m0s",
      verdict: Verdict.Again,
      remarks: {},
      tags: [],
      helpers: [],
      bites: [],
      ...more,
    }) as unknown as Tasting;
  const note = (body: string, more: object = {}) => ({ body, ...more }) as unknown as Note;

  const seed = await g.branch(main.id, "seed");
  const seeded = await g.save(seed.id, seed.version, {
    part: { upsert: [part("Dough", "F"), part("Crust", "V"), part("Knead", "k")] },
    note: { upsert: [note("More salt")] },
    tasting: { upsert: [tasting()] },
  });
  const [dough, crust, knead] = seeded.saved.part.map((p) => p.entityKey!);
  const noteKey = seeded.saved.note[0]!.entityKey!;
  const tastingKey = seeded.saved.tasting[0]!.entityKey!;
  await g.commit(seed.id, seeded.ref.version);
  const first = await g.merge(seed.id, main.id, main.version);
  main = first.ref;

  const ours = await g.branch(main.id, "ours");
  expect(ours.base).toBe(first.commit!.id);
  const oursSaved = await g.save(ours.id, ours.version, {
    part: { upsert: [part("Knead", "k", { entityKey: knead, parentKey: dough })] },
    note: { upsert: [note("Less salt", { entityKey: noteKey })] },
    tasting: { upsert: [tasting({ entityKey: tastingKey, score: 5 })] },
  });
  await g.commit(ours.id, oursSaved.ref.version);
  const second = await g.merge(ours.id, main.id, main.version);
  main = second.ref;

  // The line's head is the second commit; the change set starts at the first.
  const theirs = await g.branch(main.id, "theirs", first.commit!.id);
  expect([theirs.parent, theirs.base, theirs.head]).toEqual([main.id, first.commit!.id, null]);
  expect((await g.compose(theirs.id)).note.map((n) => n.body)).toEqual(["More salt"]);
  const theirsSaved = await g.save(theirs.id, theirs.version, {
    part: { upsert: [part("Knead", "k", { entityKey: knead, parentKey: crust })] },
    note: { upsert: [note("No salt", { entityKey: noteKey })] },
    tasting: { upsert: [tasting({ entityKey: tastingKey, verdict: Verdict.Tweak })] },
  });
  await g.commit(theirs.id, theirsSaved.ref.version);
  await expect(g.branch(main.id, "nowhere", "00000000-0000-4000-8000-0000000000ff")).rejects.toMatchObject({ code: "not_found" });

  const conflicted = await g.merge(theirs.id, main.id, main.version);
  expect(conflicted.commit).toBeNull();
  expect(conflicted.conflicts.map((c) => [c.kind, c.entityKey, c.path, c.fields])).toEqual([
    [RecipeEntityKind.Note, noteKey, "", ["body"]],
    [RecipeEntityKind.Part, knead, "/parentKey", undefined],
    [RecipeEntityKind.Tasting, tastingKey, "/rating", ["score", "verdict"]],
  ]);
  const [whole, column, group] = conflicted.conflicts.map((c) => ({
    base: JSON.parse(c.base!),
    ours: JSON.parse(c.ours!),
    theirs: JSON.parse(c.theirs!),
  }));
  // A whole entity's row is keyed by field, as a tree's row is.
  expect([whole!.base, whole!.ours, whole!.theirs].map((row) => [row.entityKey, row.replyTo, row.body, row.recipe])).toEqual([
    [noteKey, null, "More salt", { id: base62(root) }],
    [noteKey, null, "Less salt", { id: base62(root) }],
    [noteKey, null, "No salt", { id: base62(root) }],
  ]);
  expect(Object.keys(whole!.ours).filter((name) => name.includes("_") && name !== "_version")).toEqual([]);
  expect(column).toEqual({ base: null, ours: dough, theirs: crust });
  expect(group).toEqual({
    base: { score: 4.5, verdict: "again" },
    ours: { score: 5, verdict: "again" },
    theirs: { score: 4.5, verdict: "tweak" },
  });

  // A resolution names a conflict's unit, not a field inside it.
  await expect(
    g.merge(theirs.id, main.id, main.version, [{ kind: RecipeEntityKind.Tasting, entityKey: tastingKey, path: "/score", take: "ours" }]),
  ).rejects.toMatchObject({ code: "unmatched_resolution" });
  const merged = await g.merge(
    theirs.id,
    main.id,
    main.version,
    conflicted.conflicts.map((c) =>
      c.path === "/rating"
        ? { kind: c.kind, entityKey: c.entityKey, path: c.path, value: JSON.stringify({ score: 5, verdict: "tweak" }) }
        : { kind: c.kind, entityKey: c.entityKey, path: c.path, take: "theirs" as const },
    ),
  );
  expect(merged.conflicts).toEqual([]);
  const tree = await g.materialize(merged.commit!.id);
  expect(tree.note.map((n) => n.body)).toEqual(["No salt"]);
  expect(tree.part.find((p) => p.entityKey === knead)!.parentKey).toBe(crust!);
  expect(tree.tasting.map((t) => [t.score, t.verdict])).toEqual([[5, Verdict.Tweak]]);

  // Each commit that changed the part, with the part as that commit's tree holds it.
  const history = await g.entityHistory(root, RecipeEntityKind.Part, knead!);
  expect(history.map((c) => [c.commit.id, c.operation, (c.row as Part).parentKey ?? null])).toEqual([
    [merged.commit!.id, RecipePatchOperation.Update, crust],
    [second.commit!.id, RecipePatchOperation.Update, dough],
    [first.commit!.id, RecipePatchOperation.Add, null],
  ]);
  expect(history[1]!.row).toEqual((await g.materialize(second.commit!.id)).part.find((p) => p.entityKey === knead)!);
});

// The operations D19 adds, through the typed facade: a merge's message and
// tag, the release pointer and a rollback that writes no member rows,
// released, a conflicting and a clean rebase with typed conflicts, a diff
// with typed kinds and operations, history, and a sweep that writes as its
// own actor.
test("the facade merges, releases, rebases and sweeps", async () => {
  const g = new RecipeGraph(pgPool(pool)).withActor(actor);
  const root = await recipe();
  const main = await g.createPrimary(root, "main");
  const step = (instruction: string, entityKey?: string) =>
    ({ entityKey, position: 1, instruction, timings: { knead: 10 } }) as unknown as Step;

  const first = await g.branch(main.id, "first");
  const saved = await g.save(first.id, first.version, { step: { upsert: [step("Mix")] } });
  const key = saved.saved.step[0]!.entityKey!;
  await g.commit(first.id, saved.ref.version);
  const v1 = await g.merge(first.id, main.id, main.version, [], { message: "first", tag: true });
  expect(v1.commit?.message).toBe("first");
  expect(v1.commit?.sequence).toBe(1);
  await expect(g.save(main.id, v1.ref.version, {})).rejects.toMatchObject({ code: "primary_merge_only" });

  const second = await g.branch(main.id, "second");
  const edited = await g.save(second.id, second.version, { step: { upsert: [step("Mix well", key)] } });
  await g.commit(second.id, edited.ref.version);
  const v2 = await g.merge(second.id, main.id, v1.ref.version, [], { tag: true });
  const untagged = await g.branch(main.id, "untagged");
  const u = await g.save(untagged.id, untagged.version, { step: { upsert: [step("Mix gently", key)] } });
  const uCommit = await g.commit(untagged.id, u.ref.version);
  await expect(g.release(root, uCommit.commit!.id, 0)).rejects.toBeInstanceOf(NotTaggedError);

  const release = await g.release(root, v2.commit!.id, 0);
  expect((await g.released(root)).tree.step.map((s) => s.instruction)).toEqual(["Mix well"]);
  const rolledBack = await g.release(root, v1.commit!.id, release.version);
  const released = await g.released(root);
  expect(released.release.commit).toBe(v1.commit!.id);
  expect(released.release.version).toBe(rolledBack.version);
  expect(released.tree.step.map((s) => s.instruction)).toEqual(["Mix"]);
  expect((await g.compose(main.id)).step.map((s) => s.instruction)).toEqual(["Mix well"]);

  const changes = await g.diff(v1.commit!.id, v2.commit!.id);
  expect(changes.map((c) => [c.kind, c.entityKey, c.operation])).toEqual([[RecipeEntityKind.Step, key, RecipePatchOperation.Update]]);
  expect(JSON.parse(changes[0]!.row!).instruction).toBe("Mix well");
  expect((await g.history(main.id)).map((c) => c.id)).toEqual([v2.commit!.id, v1.commit!.id]);

  // untagged branched from v2; main moves on, and untagged rebases onto it.
  const third = await g.branch(main.id, "third");
  const t = await g.save(third.id, third.version, { step: { upsert: [step("Mix hard", key)] } });
  await g.commit(third.id, t.ref.version);
  const mainNow = await g.merge(third.id, main.id, v2.ref.version);
  expect(mainNow.commit).not.toBeNull();
  await expect(g.rebase(main.id, mainNow.ref.version)).rejects.toBeInstanceOf(NoParentError);
  const conflicted = await g.rebase(untagged.id, uCommit.ref.version);
  expect(conflicted.commit).toBeNull();
  expect(conflicted.conflicts.map((c) => [c.kind, c.entityKey, c.path, c.ours, c.theirs])).toEqual([
    [RecipeEntityKind.Step, key, "/instruction", '"Mix gently"', '"Mix hard"'],
  ]);
  const rebased = await g.rebase(untagged.id, uCommit.ref.version, [
    { kind: RecipeEntityKind.Step, entityKey: key, path: "/instruction", take: "ours" },
  ]);
  expect(rebased.conflicts).toEqual([]);
  expect(rebased.ref.base).toBe(mainNow.commit!.id);
  expect((await g.compose(untagged.id)).step.map((s) => s.instruction)).toEqual(["Mix gently"]);

  // A sweep writes as its own actor: the rows it collects from a
  // discarded change set record it, and so does a change set it abandons.
  const janitor = "7a1d2c3b-4e5f-4a6b-8c7d-9e0f1a2b3c4d";
  await expect(g.sweep({ actor: "" })).rejects.toMatchObject({ code: "no_actor" });
  const dropped = await g.branch(main.id, "dropped");
  const garnish = await g.save(dropped.id, dropped.version, { step: { upsert: [step("Garnish")] } });
  await g.discard(dropped.id, garnish.ref.version);
  await pool.query("UPDATE recipe_ref SET deleted_at = now() - interval '8 days' WHERE id = $1::uuid", [hyphenated(dropped.id)]);
  const report = await g.sweep({ actor: janitor });
  expect([report.skipped, report.collectedRefs, report.collectedRows.step]).toEqual([false, 1, 1]);
  const last = await pool.query(
    "SELECT operation, data->>'updated_by' AS actor FROM step_history WHERE id = $1::uuid ORDER BY _version DESC LIMIT 1",
    [hyphenated(garnish.saved.step[0]!.id!)],
  );
  expect([last.rows[0].operation, last.rows[0].actor]).toEqual(["DELETE", janitor]);
  const idle = await g.branch(main.id, "idle");
  await pool.query("UPDATE recipe_ref SET updated_at = now() - interval '3 days' WHERE id = $1::uuid", [hyphenated(idle.id)]);
  const abandoned = await g.sweep({ actor: janitor, abandonAfter: 48 * 60 * 60 * 1000 });
  const discarder = await pool.query("SELECT deleted_by::text AS actor FROM recipe_ref WHERE id = $1::uuid", [hyphenated(idle.id)]);
  expect([abandoned.abandoned, discarder.rows[0].actor]).toEqual([1, janitor]);

  // The sweeper runs a pass at once and stops with its signal.
  const controller = new AbortController();
  const passes: unknown[] = [];
  const stopped = g.runSweeper(3_600_000, { actor: janitor }, (report, err) => {
    passes.push(err ?? report?.skipped);
    controller.abort(new Error("stop"));
  }, controller.signal);
  await expect(stopped).rejects.toThrow("stop");
  expect(passes).toEqual([false]);
  expect(RecipeGraphSnapshotEvery).toBe(3);
  expect(RecipeGraphDescriptor.graph).toBe("recipe");
});

// A save, a commit and a merge name the time they are written at only for
// a caller holding the graph's import permission (#1043), the DB service's
// outputs.sql.importPermission, which the facade was generated with. A
// write that names a time without it writes nothing.
test("the facade writes at the time a caller holding the import permission names", async () => {
  expect(RecipeGraphImportPermission).toBe("recipes.import");
  const g = new RecipeGraph(pgPool(pool), { actor });
  const root = await recipe();
  const main = await g.createPrimary(root, "main");
  const draft = await g.branch(main.id, "imported");
  const edits = { step: { upsert: [{ position: 1, instruction: "Mix", timings: {} } as unknown as Step] } };
  // The time is kept to the microsecond, in UTC.
  const at = "2019-03-04T07:06:07.123456+02:00";
  const written = new Date("2019-03-04T05:06:07.123Z");

  for (const permissions of [undefined, [], ["recipes.importx"], ["recipesx"], ["recipe"], ["recipes.import.steps"], [""]]) {
    const refused = await g.save(draft.id, draft.version, edits, { at, permissions }).catch((error) => error);
    expect({ permissions, refused: refused instanceof ImportForbiddenError, code: refused?.code }).toEqual({
      permissions,
      refused: true,
      code: "import_forbidden",
    });
  }
  expect((await g.compose(draft.id)).step).toEqual([]);

  const saved = await g.save(draft.id, draft.version, edits, { at, permissions: ["recipes.import"] });
  expect([saved.saved.step[0]!.createdAt, saved.saved.step[0]!.updatedAt]).toEqual([written, written]);

  await expect(g.commit(draft.id, saved.ref.version, { message: "imported", at })).rejects.toBeInstanceOf(ImportForbiddenError);
  // A time with no offset, and one after the clock, are no times to write at.
  await expect(g.commit(draft.id, saved.ref.version, { at: "2019-03-04T05:06:07", permissions: ["recipes"] })).rejects.toBeInstanceOf(InvalidTimeError);
  await expect(
    g.commit(draft.id, saved.ref.version, { at: new Date(Date.now() + 3_600_000).toISOString(), permissions: ["recipes"] }),
  ).rejects.toMatchObject({ code: "invalid_time" });
  // A permission that covers the import permission grants.
  const committed = await g.commit(draft.id, saved.ref.version, { message: "imported", at, permissions: ["recipes"] });
  expect(committed.commit!.createdAt).toBe("2019-03-04T05:06:07.123456Z");
  const stored = await pool.query("SELECT created_at, (created_at = $2::timestamptz) AS exact FROM recipe_commit WHERE id = $1::uuid", [
    hyphenated(committed.commit!.id),
    "2019-03-04T05:06:07.123456Z",
  ]);
  expect(stored.rows).toEqual([{ created_at: written, exact: true }]);

  // A merge is not written before its source's head.
  await expect(g.merge(draft.id, main.id, main.version, [], { at: "2019-03-05T00:00:00Z" })).rejects.toBeInstanceOf(ImportForbiddenError);
  await expect(
    g.merge(draft.id, main.id, main.version, [], { at: "2019-03-01T00:00:00Z", permissions: ["recipes.import"] }),
  ).rejects.toBeInstanceOf(InvalidTimeError);
  const merged = await g.merge(draft.id, main.id, main.version, [], {
    message: "imported",
    tag: true,
    at: "2019-03-05T00:00:00Z",
    permissions: ["recipes.import"],
  });
  expect([merged.commit!.message, merged.commit!.sequence, new Date(merged.commit!.createdAt).toISOString()]).toEqual([
    "imported",
    1,
    "2019-03-05T00:00:00.000Z",
  ]);
  expect((await g.materialize(merged.commit!.id)).step.map((s) => [s.instruction, s.createdAt])).toEqual([["Mix", new Date("2019-03-05T00:00:00.000Z")]]);

  // A write that names no time is at the database's clock, as before.
  const later = await g.branch(merged.ref.id, "later");
  const now = await g.save(later.id, later.version, { step: { upsert: [{ position: 2, instruction: "Rest", timings: {} } as unknown as Step] } });
  expect(Math.abs(now.saved.step[0]!.createdAt.getTime() - Date.now())).toBeLessThan(600_000);
  const clock = await g.commit(later.id, now.ref.version, { message: "now" });
  expect(Math.abs(Date.parse(clock.commit!.createdAt) - Date.now())).toBeLessThan(600_000);
});

// A database that names no import permission generates a facade with none
// (plain is the same schema's package, generated so): no write takes a
// time, whatever permissions it passes.
test("a facade generated with no import permission takes no time", async () => {
  expect("RecipeGraphImportPermission" in plain).toBe(false);
  const g = new plain.RecipeGraph(pgPool(pool), { actor });
  const root = await recipe();
  const main = await g.createPrimary(root, "main");
  const draft = await g.branch(main.id, "imported");
  const edits = { step: { upsert: [{ position: 1, instruction: "Mix", timings: {} } as unknown as Step] } };
  const at = "2019-03-04T05:06:07Z";
  for (const permissions of [["recipes.import"], ["recipes"], [], undefined]) {
    const refused = await g.save(draft.id, draft.version, edits, { at, permissions }).catch((error) => error);
    expect({ permissions, name: refused?.name, code: refused?.code }).toEqual({ permissions, name: "ImportForbiddenError", code: "import_forbidden" });
  }
  expect((await g.compose(draft.id)).step).toEqual([]);
  const saved = await g.save(draft.id, draft.version, edits);
  await expect(g.commit(draft.id, saved.ref.version, { at, permissions: ["recipes.import"] })).rejects.toMatchObject({ code: "import_forbidden" });
  const committed = await g.commit(draft.id, saved.ref.version);
  expect(Math.abs(Date.parse(committed.commit!.createdAt) - Date.now())).toBeLessThan(600_000);
  await expect(g.merge(draft.id, main.id, main.version, [], { at, permissions: ["recipes.import"] })).rejects.toMatchObject({
    code: "import_forbidden",
  });
  expect((await g.merge(draft.id, main.id, main.version)).commit).not.toBeNull();
});

// A UUID given hyphenated in its canonical form, base62.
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
  return hex.slice(0, 8) + "-" + hex.slice(8, 12) + "-" + hex.slice(12, 16) + "-" + hex.slice(16, 20) + "-" + hex.slice(20);
}
`
