// The time a save, a commit and a merge may name (#1043), where the
// scenarios import_times and import_no_permission do not reach: which
// permissions cover an engine's import permission, the engine's clock to the
// microsecond, the times a storage adapter cannot hold, what a refusal
// costs (no transaction for a time refused on its own, no write for one
// refused against a commit), that permissions without a time change no call
// the engine makes, that an engine's copies keep its import permission and
// its clock, and the two functions that turn a date-time into microseconds
// and back. It runs SyncEngine over the SQLite adapter in memory, and Engine
// over storage it never reaches, so it needs no server.
import { Database as BunDatabase } from "bun:sqlite";
import { expect, test } from "bun:test";
import {
  CanonicalError,
  dateTimeMicros,
  Engine,
  EngineError,
  errorCode,
  ImportForbiddenError,
  InvalidTimeError,
  microsDateTime,
  SyncEngine,
  type EngineOptions,
  type Ref,
  type Storage,
  type SyncStorage,
  type SyncTx,
} from "../dist/engine.js";
import * as facade from "../dist/facade.js";
import { init, initSync } from "../dist/index.js";
import { SqliteAdapter } from "../dist/sqlite.js";
import { descriptor } from "./postgres.js";
import { bunBinding } from "./sqlite.js";

const core = initSync();
const binding = bunBinding(BunDatabase);

const cook = "Cook";
const bread = "Bread";
const permission = "recipes.import";
const held = { permissions: [permission] };

// The clock the storage and the engine share: 2027-01-15T08:00:00Z.
const now = 1_800_000_000_000_000;

/** A storage call an engine made. */
interface Made {
  method: string;
  args: unknown[];
}

/** An engine over the SQLite adapter in memory, with each transaction it opened and each storage call it made. */
interface Graph {
  engine: SyncEngine;
  storage: SyncStorage;
  transactions: { count: number };
  made: Made[];
  close(): void;
}

function open(options: EngineOptions = { importPermission: permission }, storageClock: () => number = () => now): Graph {
  const db = binding.open(":memory:");
  const adapter = new SqliteAdapter(descriptor, { graph: "recipe", clock: storageClock });
  adapter.createTables(db.client);
  const inner = adapter.storage(db.client);
  const transactions = { count: 0 };
  const made: Made[] = [];
  const storage: SyncStorage = {
    transact: (fn) => {
      transactions.count++;
      return inner.transact((tx) =>
        fn(
          new Proxy(tx, {
            get(target, method) {
              const value = Reflect.get(target, method) as unknown;
              if (typeof value !== "function" || typeof method !== "string") {
                return value;
              }
              return (...args: unknown[]) => {
                made.push({ method, args: structuredClone(args) });
                return (value as (...args: unknown[]) => unknown).apply(target, args);
              };
            },
          }) as SyncTx,
        ),
      );
    },
  };
  const engine = new SyncEngine(core, descriptor, storage, { schemaEpoch: 1, snapshotEvery: 3, clock: () => now, ...options });
  return { engine, storage, transactions, made, close: () => db.close() };
}

function stepRow(key: string, instruction: string): string {
  return JSON.stringify({ entity_key: key, position: 1, instruction, timings: {} });
}

function mix(instruction = "Mix") {
  return { step: { upsert: [stepRow("Mix", instruction)] } };
}

/** A primary line and a change set of it. */
function lines(g: Graph): { main: Ref; draft: Ref } {
  const main = g.engine.createPrimary(cook, bread, "main");
  return { main, draft: g.engine.branch(cook, main.id, "draft") };
}

/** The code of the error fn throws, "" when it returns. */
function code(fn: () => unknown): string {
  try {
    fn();
  } catch (err) {
    expect(err).toBeInstanceOf(EngineError);
    return errorCode(err);
  }
  return "";
}

/** The writes among the calls an engine made. */
function writes(made: Made[]): string[] {
  return made.map((call) => call.method).filter((method) => /^(upsertRow|removeRow|insertCommit|insertPatches|insertSnapshot|updateRef)$/.test(method));
}

test("the two errors have their codes, and every entry that names the engine's errors exports them", () => {
  const forbidden = new ImportForbiddenError();
  expect(forbidden).toBeInstanceOf(EngineError);
  expect(forbidden.name).toBe("ImportForbiddenError");
  expect(errorCode(forbidden)).toBe("import_forbidden");
  const invalid = new InvalidTimeError();
  expect(invalid).toBeInstanceOf(EngineError);
  expect(invalid.name).toBe("InvalidTimeError");
  expect(errorCode(invalid)).toBe("invalid_time");
  expect(facade.ImportForbiddenError).toBe(ImportForbiddenError);
  expect(facade.InvalidTimeError).toBe(InvalidTimeError);
});

// A granted permission covers a required one when they are equal or the
// required one is nested under it with a dot: the rule the HTTP runtime
// holds a route's permissions to.
test("a permission covers the import permission when it is equal or a dotted parent of it", () => {
  const cases: [required: string, permissions: readonly string[] | undefined, covered: boolean][] = [
    ["recipes.import", ["recipes.import"], true],
    ["recipes.import", ["recipes"], true],
    ["recipes.import", ["kitchen", "recipesx", "recipes"], true],
    ["recipes.import", undefined, false],
    ["recipes.import", [], false],
    ["recipes.import", ["recipesx"], false],
    ["recipes.import", ["recipe"], false],
    ["recipes.import", ["recipes."], false],
    ["recipes.import", ["recipes.imp"], false],
    ["recipes.import", ["recipes.importx"], false],
    ["recipes.import", ["recipes.import.steps"], false],
    ["recipes.import", ["import"], false],
    ["recipes.import", [""], false],
    ["recipes.import", ["*"], false],
    ["recipes.import", ["Recipes.import"], false],
    ["recipes.import", [" recipes.import"], false],
    ["a.b.c", ["a"], true],
    ["a.b.c", ["a.b"], true],
    ["a.b.c", ["a.b.c"], true],
    ["a.b.c", ["a.b.c.d"], false],
    ["a.b.c", ["b.c"], false],
    ["a.b.c", ["a.c"], false],
    ["import", ["import"], true],
    ["import", ["imp"], false],
    ["import", [""], false],
  ];
  for (const [required, permissions, covered] of cases) {
    const g = open({ importPermission: required });
    try {
      const { draft } = lines(g);
      const got = code(() => g.engine.save(cook, draft.id, draft.version, mix(), { at: "2001-02-03T04:05:06Z", permissions }));
      expect([required, permissions, got]).toEqual([required, permissions, covered ? "" : "import_forbidden"]);
    } finally {
      g.close();
    }
  }
});

test("an engine with no import permission, or an empty one, takes no time whatever permissions are passed", () => {
  for (const options of [{}, { importPermission: "" }, { importPermission: undefined }] as EngineOptions[]) {
    const g = open(options);
    try {
      const { main, draft } = lines(g);
      for (const permissions of [undefined, [], [""], [permission], ["recipes"], ["", permission]]) {
        const time = { at: "2001-02-03T04:05:06Z", permissions };
        expect(code(() => g.engine.save(cook, draft.id, draft.version, mix(), time))).toBe("import_forbidden");
        expect(code(() => g.engine.commit(cook, draft.id, draft.version, time))).toBe("import_forbidden");
        expect(code(() => g.engine.merge(cook, draft.id, main.id, main.version, [], time))).toBe("import_forbidden");
      }
      // Without a time the same writes run, and the permissions are not read.
      const saved = g.engine.save(cook, draft.id, draft.version, mix(), { permissions: ["", permission] });
      expect(JSON.parse(saved.saved["step"]![0]!)).toMatchObject({ created_at: "2027-01-15T08:00:00Z", updated_at: "2027-01-15T08:00:00Z" });
    } finally {
      g.close();
    }
  }
});

// A time is held to the permission first, then read, then held to the
// clock, all before a transaction begins: a refusal opens none.
test("a time refused on its own opens no transaction, and is forbidden before it is read", () => {
  const g = open();
  try {
    const { main, draft } = lines(g);
    const opened = g.transactions.count;
    const refusals: [at: unknown, permissions: readonly string[] | undefined, code: string][] = [
      ["2001-02-03T04:05:06Z", undefined, "import_forbidden"],
      ["not a time", ["recipesx"], "import_forbidden"],
      ["2999-01-01T00:00:00Z", [], "import_forbidden"],
      [981173106, undefined, "import_forbidden"],
      ["not a time", [permission], "invalid_time"],
      ["2001-02-03T04:05:06", [permission], "invalid_time"],
      ["2001-02-03", [permission], "invalid_time"],
      ["2001-02-30T04:05:06Z", [permission], "invalid_time"],
      ["2001-02-03T24:00:00Z", [permission], "invalid_time"],
      ["2001-02-03T04:05:06+24:00", [permission], "invalid_time"],
      ["2001-02-03t04:05:06z", [permission], "invalid_time"],
      [" 2001-02-03T04:05:06Z", [permission], "invalid_time"],
      [981173106, [permission], "invalid_time"],
      [new Date(981173106000), [permission], "invalid_time"],
      ["2999-01-01T00:00:00Z", [permission], "invalid_time"],
      ["1600-01-01T00:00:00Z", [permission], "invalid_time"],
      ["0000-01-01T00:00:00Z", [permission], "invalid_time"],
      ["9999-12-31T23:59:59Z", [permission], "invalid_time"],
    ];
    for (const [at, permissions, want] of refusals) {
      const time = { at: at as string, permissions };
      expect([at, code(() => g.engine.save(cook, draft.id, draft.version, mix(), time))]).toEqual([at, want]);
      expect([at, code(() => g.engine.commit(cook, draft.id, draft.version, time))]).toEqual([at, want]);
      expect([at, code(() => g.engine.merge(cook, draft.id, main.id, main.version, [], time))]).toEqual([at, want]);
    }
    expect(g.transactions.count).toBe(opened);
    // A write with no actor is refused as one first.
    expect(code(() => g.engine.save("", draft.id, draft.version, mix(), { at: "2001-02-03T04:05:06Z" }))).toBe("no_actor");
    // An absent, null or empty time is no time: the write is at the clock.
    for (const at of [undefined, null, ""]) {
      const fresh = g.engine.branch(cook, main.id, `no time ${String(at)}`);
      const saved = g.engine.save(cook, fresh.id, fresh.version, mix(), { at: at as string | undefined, permissions: [] });
      expect(JSON.parse(saved.saved["step"]![0]!)).toMatchObject({ created_at: "2027-01-15T08:00:00Z" });
    }
  } finally {
    g.close();
  }
});

test("the asynchronous engine refuses a time as the synchronous one does, before it reaches storage", async () => {
  const unreached: Storage = {
    transact: () => {
      throw new Error("the engine opened a transaction");
    },
  };
  const asyncCore = await init();
  const withPermission = new Engine(asyncCore, descriptor, unreached, { importPermission: permission });
  const without = new Engine(asyncCore, descriptor, unreached);
  const at = "2001-02-03T04:05:06Z";
  await expect(without.save(cook, "Draft", 1, mix(), { at, ...held })).rejects.toBeInstanceOf(ImportForbiddenError);
  await expect(withPermission.save(cook, "Draft", 1, mix(), { at })).rejects.toBeInstanceOf(ImportForbiddenError);
  await expect(withPermission.commit(cook, "Draft", 1, { at, permissions: ["recipesx"] })).rejects.toBeInstanceOf(ImportForbiddenError);
  await expect(withPermission.merge(cook, "Draft", "Main", 1, [], { at: "tomorrow", ...held })).rejects.toBeInstanceOf(InvalidTimeError);
  // Its copies keep the permission: a copy refuses the time as invalid, not as forbidden.
  await expect(withPermission.withWalkCeiling(5).save(cook, "Draft", 1, mix(), { at: "tomorrow", ...held })).rejects.toBeInstanceOf(InvalidTimeError);
  await expect(withPermission.withStorage(unreached).save(cook, "Draft", 1, mix(), { at: "tomorrow", ...held })).rejects.toBeInstanceOf(
    InvalidTimeError,
  );
});

test("a time at the engine's clock is taken, and one a microsecond after it is refused", () => {
  const g = open();
  try {
    const { draft } = lines(g);
    expect(code(() => g.engine.save(cook, draft.id, draft.version, mix(), { at: "2027-01-15T08:00:00.000001Z", ...held }))).toBe("invalid_time");
    // Digits past the microsecond are dropped before the time is held to the clock.
    const saved = g.engine.save(cook, draft.id, draft.version, mix(), { at: "2027-01-15T08:00:00.0000009Z", ...held });
    expect(JSON.parse(saved.saved["step"]![0]!)).toMatchObject({ created_at: "2027-01-15T08:00:00Z", updated_at: "2027-01-15T08:00:00Z" });
    const committed = g.engine.commit(cook, draft.id, saved.ref.version, { at: "2027-01-15T09:00:00+01:00", ...held });
    expect(committed.commit?.createdAt).toBe("2027-01-15T08:00:00Z");
  } finally {
    g.close();
  }
});

test("an engine with no clock of its own reads the system clock", () => {
  const g = open({ importPermission: permission, clock: undefined }, () => Date.now() * 1000);
  try {
    const { draft } = lines(g);
    const later = new Date(Date.now() + 60_000).toISOString();
    expect(code(() => g.engine.save(cook, draft.id, draft.version, mix(), { at: later, ...held }))).toBe("invalid_time");
    const earlier = new Date(Date.now() - 60_000).toISOString();
    const saved = g.engine.save(cook, draft.id, draft.version, mix(), { at: earlier, ...held });
    // toISOString keeps the zeros a canonical dateTime drops.
    const canonical = microsDateTime(dateTimeMicros(earlier));
    expect(JSON.parse(saved.saved["step"]![0]!)).toMatchObject({ created_at: canonical, updated_at: canonical });
  } finally {
    g.close();
  }
});

test("the engine's copies keep its import permission and its clock", () => {
  const g = open();
  try {
    const { draft } = lines(g);
    const at = "2001-02-03T04:05:06Z";
    for (const copy of [g.engine.withWalkCeiling(7), g.engine.withStorage(g.storage), g.engine.withWalkCeiling(7).withStorage(g.storage)]) {
      const fresh = copy.branch(cook, draft.parent!, `copy ${g.transactions.count}`);
      const saved = copy.save(cook, fresh.id, fresh.version, mix(), { at, ...held });
      expect(JSON.parse(saved.saved["step"]![0]!)).toMatchObject({ created_at: at, updated_at: at });
      // The clock is the engine's, not the system's: a time after it is refused though it is long past.
      expect(code(() => copy.save(cook, fresh.id, saved.ref.version, mix(), { at: "2027-01-15T08:00:00.000001Z", ...held }))).toBe("invalid_time");
    }
  } finally {
    g.close();
  }
});

// The SQLite layout keeps a time as microseconds a number holds exactly,
// 2^53 - 1 of them either side of the epoch, so the engine refuses a time
// outside them whatever its storage is.
test("the earliest time taken is 2^53 - 1 microseconds before the Unix epoch", () => {
  const g = open();
  try {
    const { draft } = lines(g);
    const earliest = microsDateTime(-Number.MAX_SAFE_INTEGER);
    expect(earliest).toBe("1684-07-28T00:12:25.259009Z");
    const saved = g.engine.save(cook, draft.id, draft.version, mix(), { at: earliest, ...held });
    expect(JSON.parse(saved.saved["step"]![0]!)).toMatchObject({ created_at: earliest, updated_at: earliest });
    const before = "1684-07-28T00:12:25.259008Z";
    expect(code(() => g.engine.save(cook, draft.id, saved.ref.version, mix(), { at: before, ...held }))).toBe("invalid_time");
  } finally {
    g.close();
  }
});

// A commit's time is held to the commit it follows inside its transaction,
// once the refs are read and before anything is written.
test("a time before the commit it follows is refused in the transaction, with no write", () => {
  const g = open();
  try {
    const { main, draft } = lines(g);
    const saved = g.engine.save(cook, draft.id, draft.version, mix(), { at: "2003-04-05T06:07:08Z", ...held });
    const first = g.engine.commit(cook, draft.id, saved.ref.version, { at: "2003-04-05T06:07:08Z", ...held });
    const again = g.engine.save(cook, draft.id, first.ref.version, mix("Mix well"), { at: "2003-04-05T06:07:08Z", ...held });

    let opened = g.transactions.count;
    g.made.length = 0;
    expect(code(() => g.engine.commit(cook, draft.id, again.ref.version, { at: "2003-04-05T06:07:07.999999Z", ...held }))).toBe("invalid_time");
    expect(g.transactions.count).toBe(opened + 1);
    expect(g.made.map((call) => call.method)).toEqual(["lockRef", "readCommit"]);

    opened = g.transactions.count;
    g.made.length = 0;
    expect(code(() => g.engine.merge(cook, draft.id, main.id, main.version, [], { at: "2003-04-05T06:07:07.999999Z", ...held }))).toBe("invalid_time");
    expect(g.transactions.count).toBe(opened + 1);
    expect(writes(g.made)).toEqual([]);

    // The ref's other refusals come first: a stale version, a primary line.
    expect(code(() => g.engine.commit(cook, draft.id, again.ref.version + 1, { at: "2001-01-01T00:00:00Z", ...held }))).toBe("version_conflict");
    expect(code(() => g.engine.commit(cook, main.id, main.version, { at: "2001-01-01T00:00:00Z", ...held }))).toBe("primary_merge_only");
    expect(code(() => g.engine.merge(cook, draft.id, draft.id, again.ref.version, [], { at: "2001-01-01T00:00:00Z", ...held }))).toBe("merge_into_itself");
    // It is held to the commit it follows even when there is nothing to commit.
    const second = g.engine.commit(cook, draft.id, again.ref.version, { at: "2003-04-05T06:07:08Z", ...held });
    expect(second.commit?.createdAt).toBe("2003-04-05T06:07:08Z");
    expect(code(() => g.engine.commit(cook, draft.id, second.ref.version, { at: "2001-01-01T00:00:00Z", ...held }))).toBe("invalid_time");
    expect(code(() => g.engine.commit(cook, draft.id, second.ref.version, { at: "2003-04-05T06:07:08Z", ...held }))).toBe("nothing_to_commit");
  } finally {
    g.close();
  }
});

// What an engine asks of its storage for a save, a commit and a merge that
// name no time does not depend on the options that carry one: the same
// calls, with no time named in a row write or a commit.
test("permissions without a time change no call the engine makes", () => {
  const run = (options: (extra?: object) => object | undefined, engineOptions: EngineOptions): Made[] => {
    const g = open(engineOptions);
    try {
      const { main, draft } = lines(g);
      g.made.length = 0;
      const saved = g.engine.save(cook, draft.id, draft.version, mix(), options());
      const committed = g.engine.commit(cook, draft.id, saved.ref.version, options({ message: "Mixed" }));
      g.engine.merge(cook, draft.id, main.id, main.version, [], options({ tag: true }));
      expect(committed.commit?.createdAt).toBe("2027-01-15T08:00:00Z");
      return g.made;
    } finally {
      g.close();
    }
  };
  // Ids differ from one database to the next, so the calls are compared by
  // method and by the members each write names.
  const shape = (made: Made[]) =>
    made.map((call) =>
      call.method === "upsertRow"
        ? [call.method, Object.keys(call.args[1] as object).sort()]
        : call.method === "insertCommit"
          ? [call.method, Object.keys(call.args[0] as object).sort()]
          : [call.method],
    );
  const plain = shape(run((extra) => extra, {}));
  expect(plain).toContainEqual(["upsertRow", ["actor", "ref", "root", "row", "tombstone"]]);
  expect(plain).toContainEqual(["insertCommit", ["actor", "contentHash", "message", "parent", "ref", "root", "schemaEpoch", "sequence"]]);
  expect(plain.filter(([method]) => method === "readCommit")).toEqual([]);
  for (const engineOptions of [{}, { importPermission: permission }]) {
    for (const permissions of [[], [permission], ["recipesx"], [""]]) {
      expect(shape(run((extra) => ({ ...extra, permissions }), engineOptions))).toEqual(plain);
      expect(shape(run((extra) => ({ ...extra, permissions, at: "" }), engineOptions))).toEqual(plain);
      expect(shape(run((extra) => ({ ...extra, permissions, at: undefined }), engineOptions))).toEqual(plain);
    }
  }
});

// A write that names a time names it to its storage with every row it
// writes and with its commit, as a canonical dateTime to the microsecond.
test("a write that names a time hands it to its storage with each row and with the commit", () => {
  const g = open();
  try {
    const { main, draft } = lines(g);
    g.made.length = 0;
    const saved = g.engine.save(
      cook,
      draft.id,
      draft.version,
      { step: { upsert: [stepRow("Mix", "Mix"), stepRow("Bake", "Bake")] } },
      { at: "2001-02-03T06:05:06.1234569+02:00", ...held },
    );
    const deleted = g.engine.save(cook, draft.id, saved.ref.version, { step: { delete: ["Bake"] } }, { at: "2001-02-03T04:05:07Z", ...held });
    const committed = g.engine.commit(cook, draft.id, deleted.ref.version, { at: "2002-03-04T05:06:07Z", ...held });
    const merged = g.engine.merge(cook, draft.id, main.id, main.version, [], { at: "2003-04-05T06:07:08.000000Z", ...held });
    const named = g.made
      .filter((call) => call.method === "upsertRow" || call.method === "insertCommit")
      .map((call) =>
        call.method === "upsertRow"
          ? [call.method, (call.args[1] as { tombstone: boolean }).tombstone, (call.args[1] as { at?: string }).at]
          : [call.method, (call.args[0] as { createdAt?: string }).createdAt],
      );
    expect(named).toEqual([
      ["upsertRow", false, "2001-02-03T04:05:06.123456Z"],
      ["upsertRow", false, "2001-02-03T04:05:06.123456Z"],
      // The row that deletes an entity on the ref is a row the save writes.
      ["upsertRow", true, "2001-02-03T04:05:07Z"],
      ["insertCommit", "2002-03-04T05:06:07Z"],
      ["upsertRow", false, "2003-04-05T06:07:08Z"],
      ["insertCommit", "2003-04-05T06:07:08Z"],
    ]);
    expect(committed.commit?.createdAt).toBe("2002-03-04T05:06:07Z");
    expect(merged.commit?.createdAt).toBe("2003-04-05T06:07:08Z");
    expect(g.engine.history(main.id).map((commit) => commit.createdAt)).toEqual(["2003-04-05T06:07:08Z"]);
    // The row that deletes Bake kept the created_at of the ref's row it updated.
    const bake = g.storage.transact((tx) => tx.rows("step", draft.id)).map((row) => JSON.parse(row) as Record<string, unknown>).find((row) => row["entity_key"] === "Bake");
    expect(bake).toMatchObject({ deleted_on_ref: true, created_at: "2001-02-03T04:05:06.123456Z", updated_at: "2001-02-03T04:05:07Z" });
  } finally {
    g.close();
  }
});

test("dateTimeMicros reads a date-time with an offset to the microsecond, and microsDateTime writes it back canonical", () => {
  const cases: [text: string, micros: number, canonical: string][] = [
    ["1970-01-01T00:00:00Z", 0, "1970-01-01T00:00:00Z"],
    ["2001-02-03T04:05:06Z", 981_173_106_000_000, "2001-02-03T04:05:06Z"],
    ["2001-02-03T06:05:06+02:00", 981_173_106_000_000, "2001-02-03T04:05:06Z"],
    ["2001-02-02 23:05:06-05", 981_173_106_000_000, "2001-02-03T04:05:06Z"],
    ["2001-02-03T04:05:06.5Z", 981_173_106_500_000, "2001-02-03T04:05:06.5Z"],
    ["2001-02-03T04:05:06.000001Z", 981_173_106_000_001, "2001-02-03T04:05:06.000001Z"],
    // Digits past the microsecond are dropped, not rounded.
    ["2001-02-03T04:05:06.123456999Z", 981_173_106_123_456, "2001-02-03T04:05:06.123456Z"],
    ["2001-02-03T04:05:06.9999999Z", 981_173_106_999_999, "2001-02-03T04:05:06.999999Z"],
    ["1969-12-31T23:59:59.999999Z", -1, "1969-12-31T23:59:59.999999Z"],
    ["1969-12-31T23:59:59.9999999Z", -1, "1969-12-31T23:59:59.999999Z"],
    ["1969-12-31T23:59:58.5Z", -1_500_000, "1969-12-31T23:59:58.5Z"],
    ["1684-07-28T00:12:25.259009Z", -Number.MAX_SAFE_INTEGER, "1684-07-28T00:12:25.259009Z"],
    ["2255-06-05T23:47:34.740991Z", Number.MAX_SAFE_INTEGER, "2255-06-05T23:47:34.740991Z"],
  ];
  for (const [text, micros, canonical] of cases) {
    expect([text, dateTimeMicros(text)]).toEqual([text, micros]);
    expect([micros, microsDateTime(micros)]).toEqual([micros, canonical]);
  }
  for (const refused of ["2001-02-03T04:05:06", "2001-02-03", "", "yesterday", "2001-13-01T00:00:00Z", "2001-02-03T04:05:60Z"]) {
    expect(() => dateTimeMicros(refused)).toThrow(CanonicalError);
  }
  // Outside the microseconds a number holds exactly, the time still orders.
  expect(Number.isSafeInteger(dateTimeMicros("1600-01-01T00:00:00Z"))).toBe(false);
  expect(dateTimeMicros("1600-01-01T00:00:00Z")).toBeLessThan(-Number.MAX_SAFE_INTEGER);
  expect(dateTimeMicros("9999-12-31T23:59:59Z")).toBeGreaterThan(Number.MAX_SAFE_INTEGER);
  for (const refused of [0.5, Number.MAX_SAFE_INTEGER + 1, Number.NaN, Number.POSITIVE_INFINITY]) {
    expect(() => microsDateTime(refused)).toThrow(RangeError);
  }
});

test("one materialization per commit and transaction", () => {
  const g = open();
  try {
    const { engine, made } = g;
    const { main, draft } = lines(g);
    const first = engine.save(cook, draft.id, draft.version, mix());
    engine.commit(cook, draft.id, first.ref.version);
    const base = engine.merge(cook, draft.id, main.id, main.version).ref;
    const waiting = engine.branch(cook, base.id, "waiting");
    const update = engine.branch(cook, base.id, "update");
    const saved = engine.save(cook, update.id, update.version, mix("Mix well"));
    made.length = 0;

    const check = (...commits: string[]) => {
      // Each tree holds one kind, so each takes one call to images.
      expect(made.filter((c) => c.method === "walk").map((c) => c.args[0])).toEqual(commits);
      expect(made.filter((c) => c.method === "images")).toHaveLength(commits.length);
      made.length = 0;
    };

    const updated = engine.commit(cook, update.id, saved.ref.version, { tag: true });
    check(base.head!);
    const moved = engine.merge(cook, update.id, base.id, base.version);
    check(base.head!, updated.ref.head!);
    const rebased = engine.rebase(cook, waiting.id, waiting.version);
    expect(rebased.ref.base).toBe(moved.ref.head);
    expect(rebased.commit).toBeNull();
    check(base.head!, moved.ref.head!);

    for (let i = 0; i < 2; i++) {
      expect(engine.diff(base.head!, base.head!)).toEqual([]);
      check(base.head!);
    }
    // A public result is mutable and must not affect a later operation.
    engine.materialize(base.head!).tree.step!.length = 0;
    check(base.head!);
    expect(engine.materialize(base.head!).tree.step).toHaveLength(1);
    check(base.head!);
  } finally {
    g.close();
  }
});
