// The facade's conversions a generated facade over the fixture does not
// reach: fixture-version-graph-db's only to-one relations are the root and
// the ref, which the engine writes, so no generated upsert writes a
// relation. This facade's graph is built here over the fixture's
// descriptor, with the ingredient's step_key as a writable to-one relation
// to the step, keyed by the step's entity key, and the part's parent_key as
// one to its parent part. It also holds the base's arrange and orderKeys
// over the fixture's part, the kind a string key orders, its
// entityHistory, with each entry's row, a branch at an older commit, and a
// merge's conflicts and resolutions, which name each unit by field: a
// field whose column has another name, the fixture's group of a tasting's
// score and verdict, and a note, which is one unit; the graph's epoch
// steps; and its import permission, with the time and the permissions a
// write passes.
import { afterAll, beforeAll, expect, test } from "bun:test";
import { errorCode, orderKeys, VersionGraphFacade, type Client, type Descriptor, type EpochStep, type FacadeGraph } from "../dist/facade.js";
import { uuidHyphenated } from "../dist/engine.js";
import { pgPool } from "../dist/postgres.js";
import { descriptor, dsn, scratchSchema, type Scratch } from "./postgres.js";

interface Step {
  entityKey?: string;
  position: number;
  instruction: string;
  timings: Record<string, number>;
}

interface Ingredient {
  entityKey?: string;
  step: { entityKey: string } | null;
  quantity: string;
  substitutes: unknown;
}

interface Part {
  entityKey?: string;
  parent: { entityKey: string } | null;
  rank: string;
  heading: string;
}

interface Note {
  entityKey?: string;
  replyTo: string | null;
  body: string;
}

interface Tasting {
  entityKey?: string;
  taster: string;
  salty: boolean;
  score: number;
  servings: number;
  tastedOn: string;
  tastedAt: string;
  servedAt: string;
  rested: string;
  verdict: string;
  remarks: unknown;
  tags: string[];
  helpers: string[];
  bites: number[][];
}

interface Kinds {
  step: Step;
  ingredient: Ingredient;
  part: Part;
  note: Note;
  tasting: Tasting;
}

const graph: FacadeGraph<Kinds> = {
  descriptor: JSON.parse(descriptor) as Descriptor,
  schemaEpoch: 1,
  snapshotEvery: 3,
  historyActorSetting: "superschematic.history_actor_id",
  kinds: {
    step: {
      kind: "step",
      columns: [
        { column: "position", field: "position", write: true },
        { column: "instruction", field: "instruction", write: true },
        { column: "timings", field: "timings", write: true },
        { column: "entity_key", field: "entityKey", write: true },
      ],
      parse: (json) => json as Step,
    },
    ingredient: {
      kind: "ingredient",
      columns: [
        { column: "step_key", field: "step", relationKey: "entityKey", write: true },
        { column: "quantity", field: "quantity", write: true },
        { column: "substitutes", field: "substitutes", write: true },
        { column: "entity_key", field: "entityKey", write: true },
      ],
      parse: (json) => json as Ingredient,
    },
    part: {
      kind: "part",
      columns: [
        { column: "parent_key", field: "parent", relationKey: "entityKey", write: true },
        { column: "rank", field: "rank", write: true },
        { column: "heading", field: "heading", write: true },
        { column: "entity_key", field: "entityKey", write: true },
      ],
      parse: (json) => json as Part,
    },
    note: {
      kind: "note",
      columns: [
        { column: "reply_to", field: "replyTo", write: true },
        { column: "body", field: "body", write: true },
        { column: "entity_key", field: "entityKey", write: true },
      ],
      parse: (json) => json as Note,
    },
    tasting: {
      kind: "tasting",
      columns: [
        { column: "taster", field: "taster", write: true },
        { column: "salty", field: "salty", write: true },
        { column: "score", field: "score", write: true },
        { column: "servings", field: "servings", write: true },
        { column: "tasted_on", field: "tastedOn", write: true },
        { column: "tasted_at", field: "tastedAt", write: true },
        { column: "served_at", field: "servedAt", write: true },
        { column: "rested", field: "rested", write: true },
        { column: "verdict", field: "verdict", write: true },
        { column: "remarks", field: "remarks", write: true },
        { column: "tags", field: "tags", write: true },
        { column: "helpers", field: "helpers", write: true },
        { column: "bites", field: "bites", write: true },
        { column: "entity_key", field: "entityKey", write: true },
      ],
      parse: (json) => json as Tasting,
    },
  },
};

/** A facade that names, as its fourth type argument, the kinds a string key orders. */
class RecipeGraph extends VersionGraphFacade<Kinds, string, "ADD" | "UPDATE" | "DELETE", "part"> {}

const actor = "5f0c3a52-8a5e-4c1b-9d1e-2f6f1b7c8d90";
const root = "00000000-0000-4000-8000-000000000001";
const arrangedRoot = "00000000-0000-4000-8000-000000000002";
const historyRoot = "00000000-0000-4000-8000-000000000003";
const conflictRoot = "00000000-0000-4000-8000-000000000004";
const baseRoot = "00000000-0000-4000-8000-000000000005";
let scratch: Scratch | undefined;

beforeAll(async () => {
  if (dsn === "") {
    return;
  }
  scratch = await scratchSchema("vg_facade_ts");
  await scratch.pool.query(
    "INSERT INTO recipe (id, title, created_by) VALUES ($1::uuid, 'Bread', $4::uuid), ($2::uuid, 'Rolls', $4::uuid), ($3::uuid, 'Buns', $4::uuid), ($5::uuid, 'Loaf', $4::uuid), ($6::uuid, 'Bagel', $4::uuid)",
    [root, arrangedRoot, historyRoot, actor, conflictRoot, baseRoot],
  );
});

afterAll(async () => {
  await scratch?.close();
});

// An upsert writes a to-one relation as its target's key, and a read gives
// the relation back as an object holding that key.
test.skipIf(dsn === "")("the facade writes a to-one relation as its target's key", async () => {
  const pool = scratch!.pool;
  const g = new VersionGraphFacade(graph, pgPool(pool), { actor });
  const main = await g.createPrimary(root, "main");
  const draft = await g.branch(main.id, "flour");
  const withStep = await g.save(draft.id, draft.version, {
    step: { upsert: [{ position: 1, instruction: "Mix", timings: {} }] },
  });
  const stepKey = withStep.saved.step[0]!.entityKey!;
  const saved = await g.save(draft.id, withStep.ref.version, {
    ingredient: { upsert: [{ step: { entityKey: stepKey }, quantity: "500 g", substitutes: [] }] },
  });
  expect(saved.saved.ingredient.map((i) => i.step)).toEqual([{ entityKey: stepKey }]);

  const stored = await pool.query("SELECT step_key::text AS step_key FROM ingredient");
  const steps = await pool.query("SELECT entity_key::text AS entity_key FROM step");
  expect(stored.rows.map((r) => r.step_key)).toEqual(steps.rows.map((r) => r.entity_key));

  const tree = await g.compose(draft.id);
  expect(tree.findings).toEqual([]);
  expect(tree.ingredient.map((i) => [i.step, i.quantity])).toEqual([[{ entityKey: stepKey }, "500 g"]]);
});

// orderKeys makes the keys new siblings are saved with, and arrange gives a
// new key to the one child that moved: the rest keep theirs, so the ref
// gains one row's write.
test.skipIf(dsn === "")("the facade arranges a parent's children and makes order keys", async () => {
  const g = new RecipeGraph(graph, pgPool(scratch!.pool), { actor });
  const main = await g.createPrimary(arrangedRoot, "main");
  const draft = await g.branch(main.id, "parts");
  const ranks = await g.orderKeys(null, undefined, 3);
  expect(ranks).toEqual(["F", "V", "k"]);
  expect(await orderKeys("", "", 3)).toEqual(ranks);

  const top = await g.save(draft.id, draft.version, {
    part: { upsert: [{ parent: null, rank: ranks[1]!, heading: "The dough" }] },
  });
  const dough = top.saved.part[0]!.entityKey!;
  const children = await g.save(draft.id, top.ref.version, {
    part: {
      upsert: ["Mix", "Knead", "Rest"].map((heading, i) => ({ parent: { entityKey: dough }, rank: ranks[i]!, heading })),
    },
  });
  const [mix, knead, rest] = children.saved.part.map((p) => p.entityKey!);

  const arranged = await g.arrange(draft.id, children.ref.version, "part", dough, [rest!, mix!, knead!]);
  expect(arranged.ref.version).toBe(children.ref.version + 1);
  expect(arranged.saved.part.map((p) => [p.entityKey, p.heading, p.parent])).toEqual([[rest!, "Rest", { entityKey: dough }]]);
  const moved = arranged.saved.part[0]!.rank;
  expect(moved < ranks[0]!).toBe(true);
  expect(arranged.saved.step).toEqual([]);

  // The rows with no parent, as they stand: nothing is written, and the
  // ref's version moves.
  const still = await g.arrange(draft.id, arranged.ref.version, "part", null, [dough]);
  expect(still.ref.version).toBe(arranged.ref.version + 1);
  expect(still.saved.part).toEqual([]);

  const tree = await g.compose(draft.id);
  expect(tree.findings).toEqual([]);
  expect(tree.part.filter((p) => p.parent !== null).map((p) => [p.heading, p.rank])).toEqual([
    ["Rest", moved],
    ["Mix", ranks[0]!],
    ["Knead", ranks[1]!],
  ]);

  // A key between the moved row's and the next is where an insert goes.
  const [between] = await g.orderKeys(moved, ranks[0], 1);
  expect(moved < between! && between! < ranks[0]!).toBe(true);

  const code = (operation: Promise<unknown>) =>
    operation.then(
      () => "",
      (err: unknown) => errorCode(err),
    );
  expect(await code(g.arrange(draft.id, still.ref.version, "part", dough, [rest!, mix!]))).toBe("invalid_arrangement");
  expect(await code(g.arrange(draft.id, arranged.ref.version, "part", dough, [rest!, mix!, knead!]))).toBe("version_conflict");
  expect(await code(g.orderKeys(ranks[1], ranks[0], 1))).toBe("no_order_key");
  // @ts-expect-error arrange takes the kinds a string key orders; the core refuses another too.
  expect(await code(g.arrange(draft.id, still.ref.version, "step", null, []))).toBe("order_not_a_key");
});

// entityHistory lists the commits of the root's primary line that changed
// an entity, newest first, each with what it did; the change set's own
// commits, and another kind's entity of the same key, are not in it.
test.skipIf(dsn === "")("the facade lists an entity's history on its root's primary line", async () => {
  const g = new RecipeGraph(graph, pgPool(scratch!.pool), { actor });
  expect(await g.entityHistory(historyRoot, "part", "00000000-0000-4000-8000-00000000000a")).toEqual([]);
  let main = await g.createPrimary(historyRoot, "main");
  const merges = [];
  let key = "";
  for (const heading of ["Shape", "Shape the buns"]) {
    const draft = await g.branch(main.id, heading);
    const saved = await g.save(draft.id, draft.version, {
      part: { upsert: [{ ...(key === "" ? {} : { entityKey: key }), parent: null, rank: "V", heading }] },
    });
    key = saved.saved.part[0]!.entityKey!;
    await g.commit(draft.id, saved.ref.version);
    const merged = await g.merge(draft.id, main.id, main.version);
    main = merged.ref;
    merges.push(merged.commit!);
  }
  const history = await g.entityHistory(historyRoot, "part", key);
  expect(history.map((change) => [change.commit.id, change.operation])).toEqual([
    [merges[1]!.id, "UPDATE"],
    [merges[0]!.id, "ADD"],
  ]);
  // Each commit is the commit history gives: the line wrote both.
  expect(history.map((change) => change.commit)).toEqual(await g.history(main.id));
  // Each entry holds the entity's row as of its commit, typed as a tree's
  // row is: the row the commit's tree holds.
  expect(history.map((change) => (change.row as Part).heading)).toEqual(["Shape the buns", "Shape"]);
  expect(history[1]!.row).toEqual((await g.materialize(merges[0]!.id)).part[0]!);
  expect(history[0]!.row).toEqual((await g.materialize(merges[1]!.id)).part[0]!);
  // A commit that deleted the entity lists without a row.
  const drop = await g.branch(main.id, "drop");
  const dropped = await g.save(drop.id, drop.version, { part: { delete: [key] } });
  await g.commit(drop.id, dropped.ref.version);
  main = (await g.merge(drop.id, main.id, main.version)).ref;
  const after = await g.entityHistory(historyRoot, "part", key);
  expect(after.map((change) => [change.operation, "row" in change])).toEqual([
    ["DELETE", false],
    ["UPDATE", true],
    ["ADD", true],
  ]);
  expect(await g.entityHistory(historyRoot, "step", key)).toEqual([]);
  expect(await g.entityHistory(root, "part", key)).toEqual([]);
  await expect(g.entityHistory(historyRoot, "crumb", key)).rejects.toThrow('engine: unknown kind "crumb"');
});

// branch takes a base commit: a change set that starts at an older commit
// of its root composes to that commit's tree, and its merge is three-way
// against it, so a change the line made since stays.
test.skipIf(dsn === "")("the facade branches a change set at an older commit", async () => {
  const g = new RecipeGraph(graph, pgPool(scratch!.pool), { actor });
  let main = await g.createPrimary(baseRoot, "main");
  const change = async (name: string, base: string | undefined, steps: Step[]) => {
    const draft = await g.branch(main.id, name, base);
    const saved = await g.save(draft.id, draft.version, { step: { upsert: steps } });
    await g.commit(draft.id, saved.ref.version);
    const merged = await g.merge(draft.id, main.id, main.version);
    main = merged.ref;
    return { draft, saved: saved.saved.step, commit: merged.commit! };
  };
  const first = await change("seed", undefined, [
    { position: 1, instruction: "Mix", timings: {} },
    { position: 2, instruction: "Bake", timings: {} },
  ]);
  const [mix, bake] = first.saved.map((step) => step.entityKey!);
  const second = await change("mix well", undefined, [{ entityKey: mix, position: 1, instruction: "Mix well", timings: {} }]);
  expect(second.draft.base).toBe(first.commit.id);

  const old = await g.branch(main.id, "older copy", first.commit.id);
  expect([old.parent, old.base, old.head]).toEqual([main.id, first.commit.id, null]);
  expect((await g.compose(old.id)).step.map((step) => step.instruction)).toEqual(["Mix", "Bake"]);
  const third = await change("bake hot", first.commit.id, [{ entityKey: bake, position: 2, instruction: "Bake hot", timings: {} }]);
  expect(third.draft.base).toBe(first.commit.id);
  expect((await g.materialize(third.commit.id)).step.map((step) => step.instruction)).toEqual(["Mix well", "Bake hot"]);

  const code = (operation: Promise<unknown>) =>
    operation.then(
      () => "",
      (err: unknown) => errorCode(err),
    );
  expect(await code(g.branch(main.id, "nowhere", "00000000-0000-4000-8000-0000000000ff"))).toBe("not_found");
  expect(await code(g.branch(main.id, "another root's", await headOf(historyRoot)))).toBe("root_mismatch");
});

/** The head commit of a root's primary line, which the history test made. */
async function headOf(of: string): Promise<string> {
  const found = await scratch!.pool.query(
    "SELECT head_commit_id::text AS head FROM recipe_ref WHERE root_id = $1::uuid AND parent_ref_id IS NULL",
    [of],
  );
  return found.rows[0].head as string;
}

// A conflict names its unit by the typed value's field, as an edit and a
// tree's row do, and a resolution keyed by that name is applied: a field
// whose column has another name (parent, the column parent_key), a group
// of fields (rating), and a kind that is one unit (note).
test.skipIf(dsn === "")("the facade names a conflict's unit by field, and takes its resolution by field", async () => {
  const g = new RecipeGraph(graph, pgPool(scratch!.pool), { actor });
  let main = await g.createPrimary(conflictRoot, "main");
  const tasting: Tasting = {
    taster: actor,
    salty: true,
    score: 4.5,
    servings: 4,
    tastedOn: "2026-09-01",
    tastedAt: "2026-09-01T10:00:00Z",
    servedAt: "18:30:00",
    rested: "1h30m0s",
    verdict: "again",
    remarks: {},
    tags: [],
    helpers: [],
    bites: [],
  };
  const seed = await g.branch(main.id, "seed");
  const seeded = await g.save(seed.id, seed.version, {
    part: {
      upsert: [
        { parent: null, rank: "F", heading: "Dough" },
        { parent: null, rank: "V", heading: "Crust" },
        { parent: null, rank: "k", heading: "Knead" },
      ],
    },
    note: { upsert: [{ replyTo: null, body: "More salt" }] },
    tasting: { upsert: [tasting] },
  });
  const [dough, crust, knead] = seeded.saved.part.map((part) => part.entityKey!);
  const noteKey = seeded.saved.note[0]!.entityKey!;
  const tastingKey = seeded.saved.tasting[0]!.entityKey!;
  await g.commit(seed.id, seeded.ref.version);
  main = (await g.merge(seed.id, main.id, main.version)).ref;

  // Two change sets of one base, which change the same three units.
  const sides = [];
  for (const side of [
    { name: "ours", parent: dough, body: "Less salt", change: { score: 5 } },
    { name: "theirs", parent: crust, body: "No salt", change: { verdict: "tweak" } },
  ]) {
    const draft = await g.branch(main.id, side.name);
    const saved = await g.save(draft.id, draft.version, {
      part: { upsert: [{ entityKey: knead, parent: { entityKey: side.parent! }, rank: "k", heading: "Knead" }] },
      note: { upsert: [{ entityKey: noteKey, replyTo: null, body: side.body }] },
      tasting: { upsert: [{ ...tasting, entityKey: tastingKey, ...side.change }] },
    });
    await g.commit(draft.id, saved.ref.version);
    sides.push(draft);
  }
  main = (await g.merge(sides[0]!.id, main.id, main.version)).ref;

  const conflicted = await g.merge(sides[1]!.id, main.id, main.version);
  expect(conflicted.commit).toBeNull();
  const conflicts = conflicted.conflicts.map((conflict) => ({
    ...conflict,
    base: conflict.base === undefined ? undefined : JSON.parse(conflict.base),
    ours: conflict.ours === undefined ? undefined : JSON.parse(conflict.ours),
    theirs: conflict.theirs === undefined ? undefined : JSON.parse(conflict.theirs),
  }));
  expect(conflicts.map((conflict) => [conflict.kind, conflict.path, conflict.fields])).toEqual([
    ["note", "", ["body"]],
    ["part", "/parent", undefined],
    ["tasting", "/rating", ["score", "verdict"]],
  ]);
  const [note, part, rating] = conflicts;
  // The whole entity's rows are keyed by field, as a tree's row is.
  expect([note!.base, note!.ours, note!.theirs].map((row) => [row.entityKey, row.replyTo, row.body])).toEqual([
    [noteKey, null, "More salt"],
    [noteKey, null, "Less salt"],
    [noteKey, null, "No salt"],
  ]);
  expect("reply_to" in note!.ours).toBe(false);
  // A column's value is the column's, and a group's the object of its fields.
  expect([part!.base, part!.ours, part!.theirs]).toEqual([null, dough, crust]);
  expect([rating!.base, rating!.ours, rating!.theirs]).toEqual([
    { score: 4.5, verdict: "again" },
    { score: 5, verdict: "again" },
    { score: 4.5, verdict: "tweak" },
  ]);
  expect(conflicted.conflicts.every((conflict) => !("columns" in conflict))).toBe(true);

  const code = (operation: Promise<unknown>) =>
    operation.then(
      () => "",
      (err: unknown) => errorCode(err),
    );
  // A resolution names a conflict's unit, not a field inside it.
  expect(
    await code(g.merge(sides[1]!.id, main.id, main.version, [{ kind: "tasting", entityKey: tastingKey, path: "/score", take: "ours" }])),
  ).toBe("unmatched_resolution");
  // Each resolution is keyed as its conflict was reported; the column's
  // name is read too, as the engine's conflicts name it.
  const partial = await g.merge(sides[1]!.id, main.id, main.version, [
    { kind: "part", entityKey: knead!, path: "/parent_key", take: "ours" },
  ]);
  expect(partial.conflicts.map((conflict) => conflict.path)).toEqual(["", "/rating"]);
  const merged = await g.merge(sides[1]!.id, main.id, main.version, [
    { kind: "note", entityKey: noteKey, path: note!.path, take: "theirs" },
    { kind: "part", entityKey: knead!, path: part!.path, take: "theirs" },
    { kind: "tasting", entityKey: tastingKey, path: rating!.path, value: JSON.stringify({ score: 5, verdict: "tweak" }) },
  ]);
  expect(merged.conflicts).toEqual([]);
  const tree = await g.materialize(merged.commit!.id);
  expect(tree.note.map((row) => row.body)).toEqual(["No salt"]);
  expect(tree.part.find((row) => row.entityKey === knead)!.parent).toEqual({ entityKey: crust! });
  expect(tree.tasting.map((row) => [row.score, row.verdict])).toEqual([[5, "tweak"]]);
});

// A generated facade's graph carries its schema's epoch steps (#1254): the
// facade builds its engine with them, which the core checks there, before
// the client is reached.
test("the facade gives its engine the graph's epoch steps", async () => {
  const unreachable: Client = {
    transact: () => Promise.reject(new Error("the facade reached its client")),
  };
  const refusal = (epochs: readonly EpochStep[]) =>
    new VersionGraphFacade({ ...graph, epochs }, unreachable, { actor }).branch(root, "draft").then(
      () => "",
      (err: unknown) => errorCode(err) || String(err),
    );
  expect(await refusal([{ epoch: 1, kinds: { part: [{ rename: { from: "title", to: "heading" } }] } }])).toBe(
    "Error: the facade reached its client",
  );
  expect(await refusal([{ epoch: 1, kinds: { part: [{ drop: { column: "entity_key" } }] } }])).toBe("invalid_transform");
});

// A generated facade's graph names its import permission (#1043), which the
// facade gives its engine; a save, a commit and a merge pass their time and
// the permissions their caller holds through. The facade keeps no
// permissions of its own.
test.skipIf(dsn === "")("the facade gives its engine the graph's import permission, and passes a write's time and permissions", async () => {
  const pool = scratch!.pool;
  const importRoot = "00000000-0000-4000-8000-000000000006";
  await pool.query("INSERT INTO recipe (id, title, created_by) VALUES ($1::uuid, 'Imported', $2::uuid)", [importRoot, actor]);
  const code = (operation: Promise<unknown>) =>
    operation.then(
      () => "",
      (err: unknown) => errorCode(err),
    );
  // Whether each step row of a ref was created and last written at the times given.
  const written = async (ref: string, createdAt: string, updatedAt: string) =>
    (
      await pool.query(
        "SELECT (created_at = $2::timestamptz) AS created, (updated_at = $3::timestamptz) AS updated FROM step WHERE ref_id = $1::uuid",
        [uuidHyphenated(ref), createdAt, updatedAt],
      )
    ).rows;
  const mix = (instruction: string) => ({ step: { upsert: [{ entityKey: "Mix", position: 1, instruction, timings: {} }] } });
  const held = { permissions: ["recipes"] };

  // A graph with no import permission takes no time, whatever its caller holds.
  const plain = new VersionGraphFacade(graph, pgPool(pool), { actor });
  const main = await plain.createPrimary(importRoot, "main");
  const draft = await plain.branch(main.id, "imported");
  expect(await code(plain.save(draft.id, draft.version, mix("Mix"), { at: "2001-02-03T04:05:06Z", ...held }))).toBe("import_forbidden");
  expect(await code(plain.commit(draft.id, draft.version, { at: "2001-02-03T04:05:06Z", ...held }))).toBe("import_forbidden");

  // One with it takes a time from a caller whose permissions cover it. The
  // walk ceiling makes the facade's engine a copy, which keeps the permission.
  const g = new VersionGraphFacade({ ...graph, importPermission: "recipes.import" }, pgPool(pool), { actor, walkCeiling: 100 });
  expect(await code(g.save(draft.id, draft.version, mix("Mix"), { at: "2001-02-03T04:05:06Z" }))).toBe("import_forbidden");
  expect(await code(g.save(draft.id, draft.version, mix("Mix"), { at: "2001-02-03T04:05:06Z", permissions: ["recipesx"] }))).toBe("import_forbidden");
  expect(await code(g.save(draft.id, draft.version, mix("Mix"), { at: "tomorrow", ...held }))).toBe("invalid_time");
  const saved = await g.save(draft.id, draft.version, mix("Mix"), { at: "2001-02-03T06:05:06+02:00", ...held });
  expect(saved.saved.step.map((row) => row.instruction)).toEqual(["Mix"]);
  expect(await written(draft.id, "2001-02-03T04:05:06Z", "2001-02-03T04:05:06Z")).toEqual([{ created: true, updated: true }]);
  const again = await g.save(draft.id, saved.ref.version, mix("Mix well"), { at: "2001-02-03T04:05:07Z", ...held });
  expect(await written(draft.id, "2001-02-03T04:05:06Z", "2001-02-03T04:05:07Z")).toEqual([{ created: true, updated: true }]);

  const committed = await g.commit(draft.id, again.ref.version, { message: "Imported", at: "2002-03-04T05:06:07Z", ...held });
  expect([committed.commit?.message, committed.commit?.createdAt]).toEqual(["Imported", "2002-03-04T05:06:07Z"]);
  expect(await code(g.merge(draft.id, main.id, main.version, [], { at: "2002-03-04T05:06:06Z", ...held }))).toBe("invalid_time");
  const merged = await g.merge(draft.id, main.id, main.version, [], { tag: true, at: "2003-04-05T06:07:08Z", ...held });
  expect([merged.commit?.sequence, merged.commit?.createdAt]).toEqual([1, "2003-04-05T06:07:08Z"]);
  expect(await written(main.id, "2003-04-05T06:07:08Z", "2003-04-05T06:07:08Z")).toEqual([{ created: true, updated: true }]);
  expect((await g.history(main.id)).map((commit) => commit.createdAt)).toEqual(["2003-04-05T06:07:08Z"]);

  // A write that names no time is at the database's clock, and its permissions are not read.
  const today = await g.branch(main.id, "today");
  const now = await g.save(today.id, today.version, mix("Mix by hand"), { permissions: [] });
  const clock = await g.commit(today.id, now.ref.version);
  expect(Math.abs(Date.parse(clock.commit!.createdAt) - Date.now())).toBeLessThan(10 * 60_000);
  expect(await written(today.id, "2003-04-05T06:07:08Z", "2003-04-05T06:07:08Z")).toEqual([{ created: false, updated: false }]);
});
