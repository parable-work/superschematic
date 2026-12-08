// The Postgres adapter's own rules, which the scenarios do not reach: what
// its constructor refuses, a row with more members than a table has
// columns, a prune that keeps pinned images, the time a row write and a
// commit write name, a sweep lock
// that one transaction holds at a time, a ref lock another transaction
// waits for, the version fences of updateRef and discardRef, the released
// rows writeReleased rewrites, a root's primary lines and an entity's
// patches, and pgClient's savepoint over a transaction
// the caller holds. The TypeScript counterpart of the Go module's
// postgres_test.go.
import { afterEach, expect, test } from "bun:test";
import { uuidCanonical, uuidHyphenated, VersionConflictError } from "../dist/engine.js";
import type { Ref, Storage } from "../dist/engine.js";
import { PostgresAdapter, pgClient, pgPool } from "../dist/postgres.js";
import type { Client, Conn } from "../dist/postgres.js";
import { descriptor, dsn, scratchSchema, type Scratch } from "./postgres.js";

type Doc = { [key: string]: unknown; kinds: { [key: string]: unknown; columns: Record<string, string> }[] };

const refusals: [string, (d: Doc) => void, string][] = [
  ["the fixture's descriptor", () => {}, ""],
  ["an empty refTable", (d) => (d.refTable = ""), "refTable is empty"],
  ["an empty commitTable", (d) => (d.commitTable = ""), "commitTable is empty"],
  ["an empty patchTable", (d) => (d.patchTable = ""), "patchTable is empty"],
  ["an empty releaseTable", (d) => (d.releaseTable = ""), "releaseTable is empty"],
  ["an empty snapshotTable", (d) => (d.snapshotTable = ""), "snapshotTable is empty"],
  ["a kind without a root column", (d) => delete d.kinds[0]!.root, "has no root"],
  [
    "a role column missing from the kind's columns",
    (d) => delete d.kinds[0]!.columns._version,
    'version column "_version" is not in its columns',
  ],
  ["a descriptor of version 2", (d) => (d.version = 2), "reads version 3"],
];

for (const [name, edit, refuse] of refusals) {
  test(`new PostgresAdapter: ${name}`, () => {
    const d = JSON.parse(descriptor) as Doc;
    edit(d);
    const text = JSON.stringify(d);
    if (refuse === "") {
      expect(() => new PostgresAdapter(text)).not.toThrow();
    } else {
      expect(() => new PostgresAdapter(text)).toThrow(refuse);
    }
  });
}

// noStatements is a Client whose transactions fail the test on any
// statement.
const noStatements: Client = {
  transact: (fn) => {
    const conn: Conn = {
      query: (sql) => {
        throw new Error(`ran ${sql}`);
      },
    };
    return fn(conn);
  },
};

// A row with more members than a Postgres table has columns is refused
// before any statement runs. No kind a Postgres table holds declares that
// many columns, so the adapter refuses the row for a column its descriptor
// does not declare; the Go and Python adapters refuse it by count first.
test("upsertRow refuses more columns than a table", async () => {
  const members: Record<string, number> = {};
  for (let i = 0; i <= 1600; i++) {
    members[`c${i}`] = i;
  }
  const s = new PostgresAdapter(descriptor).storage(noStatements);
  const row = JSON.stringify(members);
  await expect(
    s.transact((tx) => tx.upsertRow("step", { ref: "1", root: "1", row, tombstone: false, actor: "2" })),
  ).rejects.toThrow("which its descriptor does not declare");
});

const scratches: Scratch[] = [];
afterEach(async () => {
  for (const scratch of scratches.splice(0)) {
    await scratch.close();
  }
});

async function scratch(): Promise<Scratch> {
  const s = await scratchSchema("vg_adapter_ts");
  scratches.push(s);
  return s;
}

const root = "00000000-0000-0000-0000-000000000001";
const soup = "00000000-0000-0000-0000-000000000003";
const insertRoot = `INSERT INTO recipe (id, title, created_by) VALUES ('${root}', 'Bread', '00000000-0000-0000-0000-000000000002')`;

// A prune past every image's retention deletes the superseded image no
// commit pins and keeps the pinned one, and a kind declared without
// retentionDays has no prune function and prunes nothing.
test.skipIf(dsn === "")("prune keeps pinned images", async () => {
  const { pool } = await scratch();
  const s = new PostgresAdapter(descriptor).storage(pgPool(pool));
  await pool.query(insertRoot);
  const actor = "2";
  await s.transact(async (tx) => {
    const ref = await tx.createRef({ root: "1", parent: null, base: null, name: "main", actor });
    let pinned = "";
    for (const instruction of ["Mix", "Mix well", "Mix gently"]) {
      const row = JSON.stringify({ entity_key: "Mix", position: 1, instruction, timings: {} });
      const stored = await tx.upsertRow("step", { ref: ref.id, root: ref.root, row, tombstone: false, actor });
      if (instruction === "Mix well") {
        pinned = stored;
      }
    }
    await tx.upsertRow("cover", { ref: ref.id, root: ref.root, row: '{"photo_url": "a.jpg"}', tombstone: false, actor });
    const { id, _version } = JSON.parse(pinned) as { id: string; _version: number };
    const commit = await tx.insertCommit({
      root: ref.root,
      ref: ref.id,
      parent: null,
      message: "",
      schemaEpoch: 0,
      contentHash: "h",
      sequence: null,
      actor,
    });
    await tx.insertPatches(commit.id, [
      { commit: "", kind: "step", entityKey: "Mix", entityId: id, entityVersion: _version, operation: "ADD" },
    ]);
  });
  for (const table of ["step_history", "cover_history"]) {
    await pool.query(`UPDATE ${table} SET recorded_at = now() - interval '400 days'`);
  }
  const [steps, covers] = await s.transact(async (tx) => [await tx.prune("step", 365, 0), await tx.prune("cover", 365, 0)]);
  expect([steps, covers]).toEqual([1, 0]);
  const history = await pool.query("SELECT data->>'instruction' AS instruction FROM step_history ORDER BY _version");
  expect(history.rows.map((row) => row.instruction)).toEqual(["Mix well", "Mix gently"]);
});

// A write that names its time is written at it (#1043): a row's updated_at,
// its created_at when the write creates the ref's row, and a commit's
// created_at, each to the microsecond; a write that names none is at now(),
// as it was, and history records each image at now() either way.
test.skipIf(dsn === "")("a write that names its time is written at it, and one that names none at now()", async () => {
  const { pool } = await scratch();
  const s = new PostgresAdapter(descriptor).storage(pgPool(pool));
  await pool.query(insertRoot);
  const actor = "2";
  const ref = await s.transact((tx) => tx.createRef({ root: "1", parent: null, base: null, name: "main", actor }));
  const write = (kind: string, row: string, at?: string | null) =>
    s.transact((tx) => tx.upsertRow(kind, { ref: ref.id, root: ref.root, row, tombstone: false, actor, at }));
  const step = (key: string, instruction: string) => JSON.stringify({ entity_key: key, position: 1, instruction, timings: {} });
  const times = (row: string) => {
    const columns = JSON.parse(row) as { created_at: string; updated_at: string };
    return [columns.created_at, columns.updated_at];
  };
  const started = Date.now();
  const recent = (time: string) => Math.abs(Date.parse(time) - started) < 10 * 60_000;

  expect(times(await write("step", step("Mix", "Mix"), "2001-02-03T04:05:06.123456Z"))).toEqual([
    "2001-02-03T04:05:06.123456Z",
    "2001-02-03T04:05:06.123456Z",
  ]);
  // An update keeps the row's created_at and takes the time as its updated_at.
  const updated = await write("step", step("Mix", "Stir"), "2002-03-04T05:06:07Z");
  expect(times(updated)).toEqual(["2001-02-03T04:05:06.123456Z", "2002-03-04T05:06:07Z"]);
  expect(await s.transact((tx) => tx.rows("step", ref.id))).toEqual([updated]);
  // A write that names no time is at now(): absent, null or empty.
  for (const none of [undefined, null, ""]) {
    const [createdAt, updatedAt] = times(await write("step", step("Mix", "Fold"), none));
    expect(createdAt).toBe("2001-02-03T04:05:06.123456Z");
    expect(recent(updatedAt!)).toBe(true);
  }
  expect(times(await write("step", step("Rest", "Rest"))).map(recent)).toEqual([true, true]);
  // Each image holds the row as written, and is recorded at now().
  const { id } = JSON.parse(updated) as { id: string };
  const images = await s.transact((tx) =>
    tx.images("step", [
      { id, version: 1 },
      { id, version: 2 },
    ]),
  );
  expect(
    images
      .map((image) => JSON.parse(image) as { _version: number; updated_at: string })
      .sort((a, b) => a._version - b._version)
      .map((image) => image.updated_at),
  ).toEqual(["2001-02-03T04:05:06.123456Z", "2002-03-04T05:06:07Z"]);
  const recorded = await pool.query(
    "SELECT bool_and(recorded_at > now() - interval '10 minutes') AS recent, count(*)::int AS images FROM step_history WHERE id = $1",
    [uuidHyphenated(id)],
  );
  expect(recorded.rows).toEqual([{ recent: true, images: 5 }]);
  // A kind with no time columns takes the write and keeps no time.
  const whisk = JSON.parse(await write("utensil", '{"entity_key": "Whisk", "name": "whisk"}', "2001-02-03T04:05:06Z")) as Record<string, unknown>;
  expect(whisk).toMatchObject({ entity_key: "Whisk", name: "whisk", _version: 1 });
  expect("created_at" in whisk).toBe(false);

  const commit = (createdAt?: string | null) =>
    s.transact((tx) =>
      tx.insertCommit({ root: ref.root, ref: ref.id, parent: null, message: "", schemaEpoch: 0, contentHash: "h", sequence: null, actor, createdAt }),
    );
  const imported = await commit("2001-02-03T04:05:06.5Z");
  expect(imported.createdAt).toBe("2001-02-03T04:05:06.5Z");
  expect((await s.transact((tx) => tx.readCommit(imported.id))).createdAt).toBe("2001-02-03T04:05:06.5Z");
  const stored = await pool.query("SELECT created_at = '2001-02-03 04:05:06.5+00'::timestamptz AS same FROM recipe_commit WHERE id = $1", [
    uuidHyphenated(imported.id),
  ]);
  expect(stored.rows).toEqual([{ same: true }]);
  for (const none of [undefined, null, ""]) {
    expect(recent((await commit(none)).createdAt)).toBe(true);
  }
});

// While one transaction holds the graph's sweep lock, another does not get
// it and does not wait; once the first ends, the lock is free.
test.skipIf(dsn === "")("the sweep lock is held by one transaction", async () => {
  const { pool } = await scratch();
  const a = new PostgresAdapter(descriptor);
  const holder = a.storage(pgPool(pool));
  const other = a.storage(pgPool(pool));
  const take = () => other.transact((tx) => tx.sweepLock());
  await holder.transact(async (tx) => {
    expect(await tx.sweepLock()).toBe(true);
    expect(await take()).toBe(false);
  });
  expect(await take()).toBe(true);
});

// While one transaction holds a ref's lock, another transaction's lockRef
// of it waits (here past its lock_timeout, with lock_not_available) while
// readRef does not, and once the first ends the lock is free.
test.skipIf(dsn === "")("lockRef waits for the holder", async () => {
  const { pool } = await scratch();
  await pool.query(insertRoot);
  const a = new PostgresAdapter(descriptor);
  const holder = a.storage(pgPool(pool));
  const ref = await holder.transact((tx) => tx.createRef({ root: "1", parent: null, base: null, name: "main", actor: "2" }));
  const conn = await pool.connect();
  try {
    await conn.query("SET lock_timeout = '200ms'");
    const other = a.storage(pgClient(conn));
    const lock = () => other.transact((tx) => tx.lockRef(ref.id));
    await holder.transact(async (tx) => {
      await tx.lockRef(ref.id);
      await expect(lock()).rejects.toMatchObject({ code: "55P03" });
      expect((await other.transact((t) => t.readRef(ref.id))).id).toBe(ref.id);
    });
    expect((await lock()).id).toBe(ref.id);
  } finally {
    conn.release();
  }
});

// updateRef at the ref's version moves it to the next version, and
// updateRef at the version it had before rejects with VersionConflictError
// and changes nothing.
test.skipIf(dsn === "")("updateRef fences its version", async () => {
  const { pool } = await scratch();
  await pool.query(insertRoot);
  const s = new PostgresAdapter(descriptor).storage(pgPool(pool));
  await s.transact(async (tx) => {
    const ref = await tx.createRef({ root: "1", parent: null, base: null, name: "main", actor: "2" });
    const update = { id: ref.id, version: ref.version, head: null, base: null, seal: false, actor: "2" };
    const moved = await tx.updateRef(update);
    expect(moved.version).toBe(ref.version + 1);
    await expect(tx.updateRef({ ...update, seal: true })).rejects.toBeInstanceOf(VersionConflictError);
    const now = await tx.readRef(ref.id);
    expect([now.version, now.sealed]).toEqual([moved.version, false]);
  });
});

// discardRef of a ref already discarded, even at its current version,
// rejects with VersionConflictError and keeps who discarded it first.
test.skipIf(dsn === "")("discardRef refuses a discarded ref", async () => {
  const { pool } = await scratch();
  await pool.query(insertRoot);
  const s = new PostgresAdapter(descriptor).storage(pgPool(pool));
  await s.transact(async (tx) => {
    const ref = await tx.createRef({ root: "1", parent: null, base: null, name: "main", actor: "2" });
    await tx.discardRef(ref.id, ref.version, "2");
    const discarded = await tx.readRef(ref.id);
    expect(discarded.discarded).toBe(true);
    await expect(tx.discardRef(ref.id, discarded.version, "3")).rejects.toBeInstanceOf(VersionConflictError);
  });
  const by = await pool.query("SELECT deleted_by::text AS by FROM recipe_ref");
  expect(by.rows.map((r) => r.by)).toEqual(["00000000-0000-0000-0000-000000000002"]);
});

// writeReleased rewrites one kind's rows of one root in the kind's released
// table. With replace it clears the root's rows first; it deletes the
// entities it is given, then writes each row by entity key, with the
// release's commit and sequence and the kind's content columns alone, so a
// row it does not name keeps what an earlier release wrote. Another root's
// rows stay, and a kind that keeps no released table is refused before any
// statement runs.
test.skipIf(dsn === "")("writeReleased rewrites a root's released rows of a kind", async () => {
  const { pool } = await scratch();
  await pool.query(insertRoot);
  await pool.query(`INSERT INTO recipe (id, title, created_by) VALUES ('${soup}', 'Soup', '00000000-0000-0000-0000-000000000002')`);
  const s = new PostgresAdapter(descriptor).storage(pgPool(pool));
  const actor = "2";
  // Two tagged commits of a root, on a primary line of it.
  const commitsOf = (root: string) =>
    s.transact(async (tx) => {
      const ref = await tx.createRef({ root, parent: null, base: null, name: "main", actor });
      const ids: string[] = [];
      for (const parent of [null, 0]) {
        const commit = await tx.insertCommit({
          root,
          ref: ref.id,
          parent: parent === null ? null : ids[parent]!,
          message: "",
          schemaEpoch: 0,
          contentHash: "h",
          sequence: await tx.nextSequence(root),
          actor,
        });
        ids.push(commit.id);
      }
      return ids;
    });
  const [first, second] = await commitsOf("1");
  const [stock] = await commitsOf("3");
  // A row as the engine hands it over: the canonical row of a tree, role
  // columns and all.
  const part = (key: string, heading: string, parent: string | null = null): string =>
    JSON.stringify({ _version: 3, deleted_on_ref: false, entity_key: key, heading, id: "Row", parent_key: parent, rank: "V", recipe_id: "1", ref_id: "Ref" });
  const rows = async (): Promise<unknown[][]> => {
    const result = await pool.query(
      "SELECT recipe_id::text AS root, entity_key::text AS key, parent_key::text AS parent, rank, heading, commit_id::text AS commit, sequence::text AS sequence " +
        "FROM recipe_part_released ORDER BY recipe_id, heading",
    );
    return result.rows.map((r) => [
      uuidCanonical(r.root),
      uuidCanonical(r.key),
      r.parent === null ? null : uuidCanonical(r.parent),
      r.rank,
      r.heading,
      uuidCanonical(r.commit),
      r.sequence,
    ]);
  };
  const write = (storage: Storage, kind: string, root: string, commit: string, sequence: number, replace: boolean, upsert: string[], del: string[] = []) =>
    storage.transact((tx) => tx.writeReleased(kind, { root, commit, sequence, replace, upsert, delete: del }));

  // A first release replaces nothing and writes the tree; a row that lacks
  // its parent holds none.
  await write(s, "part", "1", first!, 1, true, [part("Mix", "Mix"), part("Bake", "Bake", "Mix"), '{"entity_key": "Rest", "heading": "Rest", "rank": "k"}']);
  await write(s, "part", "3", stock!, 1, true, [part("Mix", "Stock")]);
  const soupRows = [["3", "Mix", null, "V", "Stock", stock, "1"]];
  expect(await rows()).toEqual([
    ["1", "Bake", "Mix", "V", "Bake", first, "1"],
    ["1", "Mix", null, "V", "Mix", first, "1"],
    ["1", "Rest", null, "k", "Rest", first, "1"],
    ...soupRows,
  ]);
  // Each row has an id of its own, which an upsert keeps.
  const ids = async () => (await pool.query("SELECT id::text AS id FROM recipe_part_released WHERE heading LIKE 'Mix%' AND recipe_id = $1::uuid", [root])).rows[0].id;
  const mixID = await ids();

  // A later release: an upsert of a row the root has takes the new commit,
  // sequence and columns, one of a new entity is added, a delete removes
  // its row and one of an entity the root lacks does nothing. An entity
  // key given hyphenated is the same entity.
  await write(s, "part", "1", second!, 2, false, [part("Mix", "Mix well"), part(uuidHyphenated("Knead"), "Knead")], ["Bake", "Missing"]);
  const later = [
    ["1", "Knead", null, "V", "Knead", second, "2"],
    ["1", "Mix", null, "V", "Mix well", second, "2"],
    ["1", "Rest", null, "k", "Rest", first, "1"],
    ...soupRows,
  ];
  expect(await rows()).toEqual(later);
  expect(await ids()).toBe(mixID);

  // What it refuses, each leaving every row as it was: a kind that keeps
  // no released table, before any statement; an unknown kind; a commit the
  // graph does not hold, after the replace that came before it; a row that
  // is no object; and a row without a column the table requires.
  const missing = "00000000-0000-0000-0000-00000000000f";
  await expect(write(new PostgresAdapter(descriptor).storage(noStatements), "step", "1", second!, 2, true, [])).rejects.toThrow(
    'postgres: kind "step" keeps no released table',
  );
  await expect(write(s, "crumb", "1", second!, 2, true, [])).rejects.toThrow('postgres: unknown kind "crumb"');
  await expect(write(s, "part", "1", missing, 2, true, [part("Mix", "Mix")])).rejects.toMatchObject({ code: "23503" });
  await expect(write(s, "part", "1", second!, 2, true, ["[]"])).rejects.toThrow("postgres: a released part row is a JSON object");
  await expect(write(s, "part", "1", second!, 2, true, ['{"entity_key": "Mix", "rank": "V"}'])).rejects.toMatchObject({ code: "23502" });
  await expect(write(s, "part", "1", second!, 2, false, ['{"entity_key": "Mix", "rank": 7}'])).rejects.toThrow("postgres: released part column rank");
  expect(await rows()).toEqual(later);

  // A replace with no rows clears the root's rows, and no other root's.
  await write(s, "part", "1", second!, 2, true, []);
  expect(await rows()).toEqual(soupRows);
});

// primaryRefs reads a root's refs with no parent that are not discarded, in
// the order they were created: not a change set, a discarded primary line
// or another root's. entityPatches reads the patches of one entity of one
// kind among the commits it is given: not another entity's, another kind's
// entity of the same key, or a commit's it was not given.
test.skipIf(dsn === "")("primaryRefs reads a root's live primary lines, and entityPatches one entity's patches among commits", async () => {
  const { pool } = await scratch();
  await pool.query(insertRoot);
  await pool.query(`INSERT INTO recipe (id, title, created_by) VALUES ('${soup}', 'Soup', '00000000-0000-0000-0000-000000000002')`);
  const s = new PostgresAdapter(descriptor).storage(pgPool(pool));
  const actor = "2";
  expect(await s.transact((tx) => tx.primaryRefs("1"))).toEqual([]);
  // Each in a transaction of its own, so each has a later creation time.
  const line = (root: string, name: string, parent: string | null = null) =>
    s.transact((tx) => tx.createRef({ root, parent, base: null, name, actor }));
  const main = await line("1", "main");
  const draft = await line("1", "draft", main.id);
  const dropped = await line("1", "dropped");
  const second = await line("1", "second");
  const other = await line("3", "main");
  await s.transact((tx) => tx.discardRef(dropped.id, dropped.version, actor));
  expect((await s.transact((tx) => tx.primaryRefs("1"))).map((ref) => ref.name)).toEqual(["main", "second"]);
  expect(await s.transact((tx) => tx.primaryRefs(root))).toEqual([main, second]);
  expect(await s.transact((tx) => tx.primaryRefs("3"))).toEqual([other]);
  expect(draft.parent).toBe(main.id);

  const patch = (kind: string, entityKey: string, operation: "ADD" | "UPDATE" | "DELETE") => ({
    commit: "",
    kind,
    entityKey,
    entityId: "Row",
    entityVersion: 1,
    operation,
  });
  const commits = await s.transact(async (tx) => {
    const ids: string[] = [];
    for (const patches of [
      [patch("part", "Mix", "ADD"), patch("step", "Mix", "ADD"), patch("part", "Bake", "ADD")],
      [patch("part", "Bake", "UPDATE")],
      [patch("part", "Mix", "DELETE")],
    ]) {
      const commit = await tx.insertCommit({
        root: "1",
        ref: main.id,
        parent: ids[ids.length - 1] ?? null,
        message: "",
        schemaEpoch: 0,
        contentHash: "h",
        sequence: null,
        actor,
      });
      await tx.insertPatches(commit.id, patches);
      ids.push(commit.id);
    }
    return ids;
  });
  const read = async (among: string[], kind: string, key: string) =>
    (await s.transact((tx) => tx.entityPatches(among, kind, key)))
      .map((p) => [commits.indexOf(p.commit), p.kind, p.entityKey, p.entityId, p.entityVersion, p.operation])
      .sort((a, b) => Number(a[0]) - Number(b[0]));
  expect(await read(commits, "part", "Mix")).toEqual([
    [0, "part", "Mix", "Row", 1, "ADD"],
    [2, "part", "Mix", "Row", 1, "DELETE"],
  ]);
  // The key in its hyphenated form names the same entity.
  expect(await read(commits, "part", uuidHyphenated("Mix"))).toEqual(await read(commits, "part", "Mix"));
  expect(await read(commits, "step", "Mix")).toEqual([[0, "step", "Mix", "Row", 1, "ADD"]]);
  expect(await read(commits, "part", "Bake")).toEqual([
    [0, "part", "Bake", "Row", 1, "ADD"],
    [1, "part", "Bake", "Row", 1, "UPDATE"],
  ]);
  expect(await read([commits[1]!, commits[2]!], "part", "Mix")).toEqual([[2, "part", "Mix", "Row", 1, "DELETE"]]);
  expect(await read(commits, "part", "Rest")).toEqual([]);
  expect(await read(commits, "cover", "Mix")).toEqual([]);
  // No commits is no statement, and an unknown kind is refused.
  const unbound = new PostgresAdapter(descriptor).storage(noStatements);
  expect(await unbound.transact((tx) => tx.entityPatches([], "part", "Mix"))).toEqual([]);
  await expect(unbound.transact((tx) => tx.entityPatches(commits, "crumb", "Mix"))).rejects.toThrow('postgres: unknown kind "crumb"');
});

// Bound to a transaction the caller holds with savepoint set, the adapter's
// transaction is a savepoint inside it, so what it writes rolls back with
// the caller's transaction; a failed one rolls back to its savepoint and
// leaves the caller's transaction usable.
test.skipIf(dsn === "")("pgClient runs as a savepoint of the caller's transaction", async () => {
  const { pool } = await scratch();
  await pool.query(insertRoot);
  const conn = await pool.connect();
  try {
    await conn.query("BEGIN");
    const s = new PostgresAdapter(descriptor).storage(pgClient(conn, { savepoint: true }));
    const created: Ref = await s.transact((tx) =>
      tx.createRef({ root: "1", parent: null, base: null, name: "main", actor: "2" }),
    );
    expect(created.name).toBe("main");
    await expect(
      s.transact((tx) => tx.createRef({ root: "1", parent: null, base: null, name: "main", actor: "2" })),
    ).rejects.toMatchObject({ code: "name_taken" });
    const inside = await conn.query("SELECT count(*)::int AS n FROM recipe_ref");
    expect(inside.rows[0].n).toBe(1);
    await conn.query("ROLLBACK");
  } finally {
    conn.release();
  }
  const after = await pool.query("SELECT count(*)::int AS n FROM recipe_ref");
  expect(after.rows[0].n).toBe(0);
});

// pgClient's transactions over one connection run one at a time: two
// asked for together do not interleave their statements.
test.skipIf(dsn === "")("pgClient runs its transactions one at a time", async () => {
  const { pool } = await scratch();
  await pool.query(insertRoot);
  const conn = await pool.connect();
  try {
    const s = new PostgresAdapter(descriptor).storage(pgClient(conn));
    const order: string[] = [];
    const slow = s.transact(async (tx) => {
      order.push("first begins");
      await tx.createRef({ root: "1", parent: null, base: null, name: "first", actor: "2" });
      await new Promise((resolve) => setTimeout(resolve, 50));
      order.push("first ends");
    });
    const fast = s.transact(async (tx) => {
      order.push("second begins");
      await tx.createRef({ root: "1", parent: null, base: null, name: "second", actor: "2" });
      order.push("second ends");
    });
    await Promise.all([slow, fast]);
    expect(order).toEqual(["first begins", "first ends", "second begins", "second ends"]);
  } finally {
    conn.release();
  }
});
