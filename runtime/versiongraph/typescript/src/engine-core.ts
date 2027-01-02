// The TypeScript engine of the version graph (D17, D19): every graph
// operation, written once over a storage adapter (storage.ts) and the
// core's wasm build. It ports the Go engine (runtime/versiongraph/go/engine)
// operation for operation, with the same rules and the same error codes.
//
// The operations are written once, as generator functions that yield each
// storage call (D32), and two drivers run them. Engine runs them over
// Storage and Tx, awaiting each call, and SyncEngine over SyncStorage and
// SyncTx, whose calls return their values, for a database whose driver
// blocks, as SQLite's does under D16's engine. Either driver sends a call's
// value back into the operation and throws a call's error into it, so an
// operation handles a failed call the same way under both. The core is
// synchronous once instantiated, so nothing else in an operation waits.
//
// The engine reads and writes canonical rows only: JSON objects keyed by
// column name whose values are each column's canonical JSON
// (runtime/versiongraph/README.md), carried as JSON text so a number keeps
// its digits. An adapter normalizes what its database returns; a typed
// facade, such as the one tsgen writes per graph, turns typed values into
// canonical rows and back. Every id the engine takes or returns is a UUID;
// it reads the canonical form (base62) and the hyphenated one, and returns
// the canonical form.
//
// Each operation runs in one transaction of the adapter. Every write takes
// an actor, recorded in the audit columns, and every write through a ref
// takes the ref's expected version and fails with VersionConflictError when
// the ref has moved on.
//
// A save, a commit and a merge may name the time they are written at, for
// an import of history made elsewhere (#1043): the engine holds the time to
// its import permission and to the rules of Operations' #importTime and
// #follows, and hands it to the adapter with each row and with the commit.
// A write that names none is at the storage's clock.
//
// A primary line (a ref with no parent) takes writes only from merge: work
// happens on a change set, which rebase catches up with its parent's head
// and merge brings back. A root's release pointer names one tagged commit,
// which release moves and released reads; a release also rewrites the root's
// rows of each kind that keeps a released table (D139). A commit is
// snapshotted, its full pin set stored, when it is tagged, released, or
// snapshotEvery commits past the nearest snapshot on its chain, and
// materialize stops at the nearest snapshot. sweep and runSweeper are the
// graph's maintenance.

import { CanonicalError, canonicalRecordedRow, canonicalRow, dateTimeMicros, microsDateTime, uuidCanonical } from "./canonical.js";
import type { Descriptor, EpochStep, Finding, OperationName, Take } from "./contract.js";
import {
  EngineError,
  EntityNotFoundError,
  HistoryMissingError,
  ImportForbiddenError,
  InvalidTimeError,
  InvalidTreeError,
  MergeIntoItselfError,
  NoActorError,
  NoParentError,
  NothingToCommitError,
  NotTaggedError,
  PrimaryMergeOnlyError,
  RefSealedError,
  RootMismatchError,
  SchemaEpochError,
  WalkCeilingError,
} from "./errors.js";
import { VersionGraphError, type VersionGraph } from "./core.js";
import { compareCodePoints, isJsonObject, JsonNumber, parseJson, stringifyJson, type JsonObject, type JsonValue } from "./json.js";
import {
  NotFoundError,
  VersionConflictError,
  type Commit,
  type CommitNode,
  type Patch,
  type Pin,
  type Ref,
  type Release,
  type SnapshotEntry,
  type Storage,
  type SyncStorage,
  type SyncTx,
  type Tx,
} from "./storage.js";

/** How many commits materialize reads, walking a commit's parents, before it stops with WalkCeilingError. */
export const DefaultWalkCeiling = 4096;

/**
 * How many commits past the nearest snapshot on its chain a commit is
 * snapshotted at, unless EngineOptions.snapshotEvery says otherwise.
 */
export const DefaultSnapshotEvery = 64;

/** How long after a ref is discarded sweep keeps its member rows, in milliseconds: seven days. */
export const DefaultDiscardGrace = 7 * 24 * 60 * 60 * 1000;

/** Configure an Engine or a SyncEngine. */
export interface EngineOptions {
  /** The graph's schema epoch: every commit records it, and materialize refuses a commit from a newer one. 0 when absent. */
  schemaEpoch?: number;
  /**
   * The graph's epoch steps, the core's upgrade steps (or their JSON text):
   * how a row written before each epoch reads at it, each epoch at most
   * schemaEpoch. A tree of a commit from an older epoch is read through
   * every step above its epoch. Absent is none: every older commit reads as
   * it was written.
   */
  epochs?: readonly EpochStep[] | string;
  /** Bounds a commit walk; absent or not positive is DefaultWalkCeiling. */
  walkCeiling?: number;
  /** The graph's snapshot interval (@versionGraph({ snapshotEvery })); absent or not positive is DefaultSnapshotEvery. */
  snapshotEvery?: number;
  /** The core to run on; absent, Engine.create instantiates the wasm build shipped with the package. */
  core?: VersionGraph;
  /**
   * The permission a write that names a time needs (CommitOptions.at,
   * SaveOptions.at): the write's permissions must cover it. Absent or "",
   * no write takes a time, whoever asks.
   */
  importPermission?: string;
  /**
   * The engine's clock, which no write's time may be after: the time now,
   * in microseconds since the Unix epoch, as the SQLite adapter's clock
   * gives it. Absent is the system clock. Give the engine the clock its
   * storage writes with, when the storage has one of its own.
   */
  clock?: () => number;
}

/**
 * The time a save's rows are written at, and the permissions the time is
 * held to: an import of history made elsewhere names the time each of its
 * writes happened.
 */
export interface SaveOptions {
  /**
   * The time of every row the save writes: its updated_at, and its
   * created_at when the save creates the ref's row of the entity. A
   * date-time with an offset (RFC 3339), kept to the microsecond, digits
   * past it dropped. Absent or "", the rows are written at the storage's
   * clock, and permissions is not read.
   *
   * The engine refuses a time before it writes anything. With no
   * EngineOptions.importPermission, or with permissions that do not cover
   * it, the write is ImportForbiddenError. A time that is not a date-time
   * with an offset, is after the engine's clock, or is more than 2^53 - 1
   * microseconds from the Unix epoch is InvalidTimeError.
   */
  at?: string;
  /**
   * The permissions the caller holds. One covers the import permission
   * when they are equal or the import permission is nested under it with a
   * dot: "recipes" covers "recipes.import", and "recipesx" does not.
   */
  permissions?: readonly string[];
}

/** A tree of canonical rows (JSON text) by kind. A kind with no rows is absent. */
export type Tree = Record<string, string[]>;

/**
 * One kind's edits of a ref. upsert writes each row (a canonical row as
 * JSON text) as the ref's row of its entity, found by its entity key; a row
 * without one is a new entity, whose key the database generates. delete
 * writes a row that deletes each entity, by entity key, on the ref. unset
 * removes the ref's own row of each entity, so the ref reads the entity
 * through its base again.
 */
export interface KindEdits {
  upsert?: readonly string[];
  delete?: readonly string[];
  unset?: readonly string[];
}

/**
 * A save's edits by kind. Save applies every kind's upserts, then every
 * kind's deletes, then every kind's unsets, each in descriptor order.
 */
export type Edits = Readonly<Record<string, KindEdits>>;

/**
 * A saved ref at its new version and the rows save upserted, as stored, in
 * edit order per kind. arrange returns one too: the rows it gave a new order
 * key, in the order wanted.
 */
export interface SaveResult {
  ref: Ref;
  saved: Tree;
}

/** A commit's message, whether it is tagged, and the time it is written at. */
export interface CommitOptions {
  message?: string;
  /** A tagged commit takes the root's next sequence. */
  tag?: boolean;
  /**
   * The time the commit is written at, its createdAt, and the time of every
   * row the operation writes: the rows a merge writes onto its target, and
   * the rows an epoch boundary writes again. It is read and refused as
   * SaveOptions.at is, and it is InvalidTimeError too when it is before the
   * time of the commit the new one is written on (the ref's head, or its
   * base when it has no commit of its own) or, for a merge, before the time
   * of the source's head. Absent or "", the commit is at the storage's
   * clock, and permissions is not read.
   */
  at?: string;
  /** The permissions the caller holds, which at is held to as SaveOptions.permissions is. */
  permissions?: readonly string[];
}

/** A ref at its new version and the commit written, null when there was nothing to commit. */
export interface CommitResult {
  ref: Ref;
  commit: Commit | null;
}

/**
 * One unit both sides of a merge changed differently: a column
 * (/<column>), an entry of a keyed or JSON Schema column, a group of
 * columns (/<group>), or the whole entity (path ""), for an edit against a
 * delete and for two edits of an entity whose kind is one unit. base, ours
 * and theirs are the unit's canonical values as JSON text, absent where the
 * unit is absent: a group's is the object of its columns, the whole
 * entity's its row. columns lists the columns of a group, or of an entity
 * that is one unit, that ours and theirs hold differently. The authors are
 * each side's author column.
 */
export interface Conflict {
  kind: string;
  entityKey: string;
  path: string;
  base?: string;
  ours?: string;
  theirs?: string;
  columns?: string[];
  oursAuthor?: string;
  theirsAuthor?: string;
}

/**
 * Settles the conflict at path of one entity: take the unit from one side,
 * or give its value as JSON text ("null" is a value).
 */
export type Resolution =
  | { kind: string; entityKey: string; path: string; take: Take; value?: undefined }
  | { kind: string; entityKey: string; path: string; value: string; take?: undefined };

/**
 * The target of a merge, or the change set a rebase moved, and the commit
 * written. When conflicts is not empty nothing was written and ref is the
 * ref as it was.
 */
export interface MergeResult {
  ref: Ref;
  commit: Commit | null;
  conflicts: Conflict[];
}

/**
 * A tree in the core's order (rows by their order column, then by entity
 * key), its content hash, and, for a composed ref, the problems compose
 * found.
 */
export interface TreeResult {
  tree: Tree;
  contentHash: string;
  findings: Finding[];
}

/** A root's release pointer and the tree of the commit it names. */
export interface ReleasedResult extends TreeResult {
  release: Release;
}

/** One entity two trees differ on. row is the later tree's row (JSON text): its tombstone for a DELETE, when it has one. */
export interface Change {
  kind: string;
  entityKey: string;
  operation: "ADD" | "UPDATE" | "DELETE";
  row?: string;
}

/**
 * One commit that changed an entity, what it did to it, and the entity's
 * row as of the commit (JSON text), as the commit's tree holds it; absent
 * for a DELETE, and for a row version history no longer holds.
 */
export interface EntityChange {
  commit: Commit;
  operation: "ADD" | "UPDATE" | "DELETE";
  row?: string;
}

/** Configure a maintenance pass. */
export interface SweepOptions {
  /** Who the pass writes as: the discards it makes and the deletes of discarded refs' rows record it. */
  actor: string;
  /** How long after a ref is discarded its member rows are kept, in milliseconds; absent or 0 is DefaultDiscardGrace. */
  discardGrace?: number;
  /** When positive, discards every live change set with no write for that many milliseconds. Absent or 0 discards none. */
  abandonAfter?: number;
  /** Caps how many history images of each kind the pass prunes; absent or 0 is no cap. */
  pruneBatch?: number;
  /** Scan commit history to repair missing snapshots. Normal commits write their own. */
  backfillSnapshots?: boolean;
}

/** What one pass did. Each count is keyed by kind and holds only kinds with a nonzero count. */
export interface SweepReport {
  /** True when another pass held the graph's sweep lock, and this one did nothing. */
  skipped: boolean;
  /** How many idle change sets the pass discarded. */
  abandoned: number;
  /** How many discarded refs had member rows the pass deleted. */
  collectedRefs: number;
  /** How many rows of each kind the pass deleted. */
  collectedRows: Record<string, number>;
  /** How many history images of each kind the pass pruned. */
  pruned: Record<string, number>;
  /** How many missing snapshots the pass wrote. */
  snapshots: number;
}

/** The columns of a kind's rows the engine reads. */
interface KindRoles {
  name: string;
  key: string;
  id: string;
  tombstone: string;
  version: string;
  /** True for a kind that keeps a released table (D139). */
  released: boolean;
  /** Each declared column's value class. */
  columns: Readonly<Record<string, string>>;
}

/** One of the graph's epoch steps, as the engine reads it. */
interface ReadStep {
  epoch: number;
  /** By kind, the classes to read a history image by when this is the first step above its epoch (see stepBack). */
  columns: ReadonlyMap<string, Readonly<Record<string, string>>>;
}

/**
 * Gives each column of a row, before transforms, the class of the column its
 * value is in after them: a renamed column has its new name's class, whatever
 * column has its old name since, so an image has one form for every step above
 * it to name (#1254). A column the transforms drop, or leave in one after
 * lacks, has none. It reads each constant the transforms write, a fill's
 * value or a map's new one, by the class its column has there, so a later
 * step finds it in the form it finds an image's value in.
 */
function stepBack(after: Readonly<Record<string, string>>, transforms: readonly JsonObject[]): Record<string, string> {
  const before = new Map(Object.entries(after));
  const recorded = (column: string, value: JsonValue): JsonValue => {
    const row = canonicalRecordedRow(Object.fromEntries(before), stringifyJson(new Map([[column, value]])));
    return (parseJson(row) as JsonObject).get(column)!;
  };
  for (const t of [...transforms].reverse()) {
    const { rename, drop, fill, map } = Object.fromEntries(t) as Record<string, JsonObject | undefined>;
    if (drop !== undefined) {
      before.delete(drop.get("column") as string);
    } else if (rename !== undefined) {
      const from = rename.get("from") as string;
      const to = before.get(rename.get("to") as string);
      if (to === undefined) {
        before.delete(from);
      } else {
        before.set(from, to);
      }
    } else if (fill !== undefined) {
      fill.set("value", recorded(fill.get("column") as string, fill.get("value")!));
    } else if (map !== undefined) {
      for (const pair of map.get("values") as [JsonValue, JsonValue][]) {
        pair[1] = recorded(map.get("column") as string, pair[1]);
      }
    }
  }
  return Object.fromEntries(before);
}

/** What the engine reads of one row. */
interface RowRoles {
  key: string;
  id: string;
  version: number;
  tombstone: boolean;
}

/** One entity of a tree: its kind and entity key. */
function entity(kind: string, key: string): string {
  return kind + "\u0000" + key;
}

/** A commit's tree as the row versions it holds, by entity. */
type PinSet = Map<string, SnapshotEntry>;

/** A commit's tree as its pin set (see resolve). */
interface ResolvedPins {
  pins: PinSet;
  /**
   * The commit's distance from the nearest snapshot on its chain: 0 for a
   * snapshotted commit, else how many commits separate them, the snapshot
   * excluded, counting a chain with no snapshot from before its first
   * commit.
   */
  distance: number;
  /** The commit's schema epoch, which its tree's rows are read at; the engine's for the empty commit. */
  epoch: number;
  /** The oldest epoch of a commit that pinned a row version the tree holds; the engine's for the empty commit. */
  oldest: number;
}

/** What a commit writes so that every row version it pins was written at the engine's epoch (see #boundary). */
interface EpochBoundary {
  /** Whether the commit writes every live entity again. */
  full: boolean;
  /** Whether rows the ref reads through from its base are from an older epoch. */
  baseStale: boolean;
  /** The rows a full boundary wrote, as stored, by entity. */
  written: Map<string, { kind: string; entityKey: string; row: string }>;
}

/** Rows of a tree by kind, then by entity key. */
type Index = Map<string, Map<string, string>>;

/** The stable code of an error: an engine error's, the core's for an input it refused, else "". */
export function errorCode(err: unknown): string {
  if (err instanceof EngineError) {
    return err.code;
  }
  if (err instanceof VersionGraphError) {
    return err.code;
  }
  return "";
}

/** Normalizes a UUID argument to its canonical form. */
function id(what: string, value: string): string {
  try {
    return uuidCanonical(value);
  } catch (err) {
    if (err instanceof CanonicalError) {
      throw new CanonicalError("", "uuid", `engine: ${what}: ${err.detail}`);
    }
    throw err;
  }
}

/** Normalizes a write's actor; an empty one is NoActorError. */
function actorID(actor: string): string {
  if (actor === "") {
    throw new NoActorError();
  }
  return id("actor", actor);
}

/**
 * Whether a granted permission covers a required one: equal, or the required
 * one nested under it with a dot. The rule the HTTP runtime holds a route's
 * permissions to.
 */
function covers(granted: string, required: string): boolean {
  return granted === required || required.startsWith(`${granted}.`);
}

/** The system clock, in microseconds since the Unix epoch. */
function systemClock(): number {
  return Date.now() * 1000;
}

/** A write's time as the engine holds it: its canonical dateTime, to the microsecond, and its microseconds since the Unix epoch. */
interface ImportTime {
  at: string;
  micros: number;
}

/** The time a write hands its storage with a row or a commit: the canonical dateTime, null for the storage's clock. */
function timeOf(time: ImportTime | null): string | null {
  return time === null ? null : time.at;
}

/**
 * Makes count order keys that sort strictly between before and after, the
 * start and the end when absent, null or empty: evenly spread, each as
 * short as it can be (D137). A row saved with one of them as its order
 * reads between the rows that hold the bounds. The core makes them, so
 * every language makes the same keys, and refuses bounds no key lies
 * between with no_order_key.
 */
export function orderKeys(
  core: VersionGraph,
  before: string | null | undefined,
  after: string | null | undefined,
  count: number,
): string[] {
  // Through run, so the keys read the same whatever JSON codec the core's
  // typed operations were given.
  const request = JSON.stringify({ before: before === "" ? null : before, after: after === "" ? null : after, count });
  return (JSON.parse(core.run("order_keys", request)) as { keys: string[] }).keys;
}

/** A storage call's name: a method of SyncTx, and so of Tx. */
type Method = keyof SyncTx;

/** Each storage call's arguments. */
type Args = { [M in Method]: Parameters<SyncTx[M]> };

/** Each storage call's value. */
type Value = { [M in Method]: ReturnType<SyncTx[M]> };

/** One storage call an operation yields: the method and its arguments. */
type Call<M extends Method = Method> = { [K in M]: { method: K; args: Args[K] } }[M];

/** An operation's steps: they yield each storage call, receive its value, and return T. */
type Steps<T> = Generator<Call, T, unknown>;

/** A transaction as an operation's steps reach it: each method yields its call and returns the call's value. */
type StorageCalls = { [M in Method]: (...args: Args[M]) => Steps<Value[M]> };
type Materialized = ResolvedPins & { tree: Tree };
type Calls = StorageCalls & { materialized: Map<string, Materialized> };

/** An operation's transaction, which a driver runs in one transaction of its storage. */
type Body<T> = (tx: Calls) => Steps<T>;

/** The steps of one storage call: yield it, and return the value the driver sends back. */
function call<M extends Method>(method: M): Calls[M] {
  return function* (...args: Args[M]): Steps<Value[M]> {
    return (yield { method, args } as Call) as Value[M];
  } as Calls[M];
}

const storageCalls: StorageCalls = {
  createRef: call("createRef"),
  readRef: call("readRef"),
  lockRef: call("lockRef"),
  updateRef: call("updateRef"),
  discardRef: call("discardRef"),
  rows: call("rows"),
  upsertRow: call("upsertRow"),
  removeRow: call("removeRow"),
  images: call("images"),
  recordedImages: call("recordedImages"),
  readCommit: call("readCommit"),
  insertCommit: call("insertCommit"),
  insertPatches: call("insertPatches"),
  walk: call("walk"),
  refCommits: call("refCommits"),
  primaryRefs: call("primaryRefs"),
  entityPatches: call("entityPatches"),
  patches: call("patches"),
  nextSequence: call("nextSequence"),
  snapshot: call("snapshot"),
  insertSnapshot: call("insertSnapshot"),
  commits: call("commits"),
  readRelease: call("readRelease"),
  writeRelease: call("writeRelease"),
  writeReleased: call("writeReleased"),
  prune: call("prune"),
  discardedRefs: call("discardedRefs"),
  idleDrafts: call("idleDrafts"),
  removeRefRows: call("removeRefRows"),
  sweepLock: call("sweepLock"),
};

// One memo per invocation of either driver's storage callback, including
// retries. Only immutable commits are reusable, never refs or own rows.
function calls(): Calls {
  return { ...storageCalls, materialized: new Map() };
}

/** A storage call's value as Tx resolves it: void where SyncTx returns undefined. */
type Resolved<V> = undefined extends V ? V | void : V;

/** Tx as the asynchronous driver calls it: each of SyncTx's methods, returning a promise of its value. */
type AsyncCalls = { [M in Method]: (...args: Args[M]) => Promise<Resolved<Value[M]>> };

/** SyncTx as the synchronous driver calls it. */
type SyncCalls = { [M in Method]: (...args: Args[M]) => Value[M] };

function callAsync<M extends Method>(tx: AsyncCalls, c: Call<M>): Promise<Resolved<Value[M]>> {
  return tx[c.method](...c.args);
}

function callSync<M extends Method>(tx: SyncCalls, c: Call<M>): Value[M] {
  return tx[c.method](...c.args);
}

/**
 * Runs an operation's steps over an asynchronous transaction: it awaits each
 * call, sends its value back into the steps, and throws its error into them.
 */
async function drive<T>(steps: Steps<T>, tx: Tx): Promise<T> {
  let next = steps.next();
  while (!next.done) {
    let value: unknown;
    try {
      value = await callAsync(tx, next.value);
    } catch (err) {
      next = steps.throw(err);
      continue;
    }
    next = steps.next(value);
  }
  return next.value;
}

/**
 * Runs an operation's steps over a synchronous transaction: it sends each
 * call's value back into the steps, and throws its error into them. A call
 * that returns a promise, which a SyncTx must not, ends the operation with
 * a TypeError that names the method, outside the steps' reach.
 */
function driveSync<T>(steps: Steps<T>, tx: SyncTx): T {
  let next = steps.next();
  while (!next.done) {
    let value: unknown;
    try {
      value = callSync(tx, next.value);
    } catch (err) {
      next = steps.throw(err);
      continue;
    }
    if (isThenable(value)) {
      throw new TypeError(`engine: SyncTx.${next.value.method} returned a promise; a SyncEngine needs synchronous storage`);
    }
    next = steps.next(value);
  }
  return next.value;
}

/** Whether a value is a promise or another thenable: an object or a function with a callable then. */
function isThenable(value: unknown): boolean {
  return (
    ((typeof value === "object" && value !== null) || typeof value === "function") &&
    typeof (value as { then?: unknown }).then === "function"
  );
}

/** Runs one graph's operations over asynchronous storage. */
export class EngineBase {
  readonly #ops: Operations;
  readonly #storage: Storage;

  /** Engine.create with a core already instantiated. */
  constructor(core: VersionGraph, descriptor: string | Descriptor, storage: Storage, options: EngineOptions = {}) {
    this.#ops = new Operations(core, descriptor, options);
    this.#storage = storage;
  }

  #copy(changes: { storage?: Storage; walkCeiling?: number }): this {
    const ops = this.#ops;
    const Ctor = this.constructor as new (
      core: VersionGraph,
      descriptor: string | Descriptor,
      storage: Storage,
      options?: EngineOptions,
    ) => this;
    return new Ctor(ops.core, ops.descriptor, changes.storage ?? this.#storage, {
      schemaEpoch: ops.schemaEpoch,
      epochs: ops.epochs,
      walkCeiling: changes.walkCeiling ?? ops.walkCeiling,
      snapshotEvery: ops.snapshotEvery,
      importPermission: ops.importPermission,
      clock: ops.clock,
    });
  }

  /** A copy of this engine over storage. */
  withStorage(storage: Storage): this {
    return this.#copy({ storage });
  }

  /**
   * A copy of this engine that walks at most n commits to read a commit's
   * tree, and fails with WalkCeilingError past them. n <= 0 is
   * DefaultWalkCeiling.
   */
  withWalkCeiling(n: number): this {
    return this.#copy({ walkCeiling: n > 0 ? n : DefaultWalkCeiling });
  }

  /** Runs an operation's transaction in one transaction of the storage. */
  #transact<T>(body: Body<T>): Promise<T> {
    return this.#storage.transact((tx) => drive(body(calls()), tx));
  }

  /** Creates a primary line of root: a ref with no parent. */
  async createPrimary(actor: string, root: string, name: string): Promise<Ref> {
    return this.#transact(this.#ops.createPrimary(actor, root, name));
  }

  /**
   * Creates a change set of fromRef whose base is fromRef's head, or the
   * commit base names: a commit of fromRef's root, so a change set can
   * start at an older commit and merge three ways against it. A base that
   * does not exist is NotFoundError; another root's is RootMismatchError.
   */
  async branch(actor: string, fromRef: string, name: string, base?: string | null): Promise<Ref> {
    return this.#transact(this.#ops.branch(actor, fromRef, name, base));
  }

  /**
   * Applies edits to a change set at version. It refuses a sealed ref, and
   * a primary line with PrimaryMergeOnlyError. options.at is the time of the
   * rows it writes, held to options.permissions (see SaveOptions); without
   * it they are written at the storage's clock.
   */
  async save(actor: string, ref: string, version: number, edits: Edits, options: SaveOptions = {}): Promise<SaveResult> {
    return this.#transact(this.#ops.save(actor, ref, version, edits, options));
  }

  /**
   * Puts one parent's children of kind in the order keys gives, on a change
   * set at version (D137). keys are the entity keys of every live child of
   * parent in the ref's tree, in the order wanted; a parent that is absent,
   * null or empty is none, the rows of the kind that have no parent. The
   * longest run of children already in order keeps its order keys, and each
   * other child takes a new one between its neighbors', written as the
   * ref's row of it. It returns the ref at its new version and the rows
   * written, as stored, in the order wanted. The kind's order is a string
   * key: the core refuses another with order_not_a_key, and a list that is
   * not exactly the parent's live children with invalid_arrangement. It
   * refuses a sealed ref, and a primary line with PrimaryMergeOnlyError.
   */
  async arrange(
    actor: string,
    ref: string,
    version: number,
    kind: string,
    parent: string | null | undefined,
    keys: readonly string[],
  ): Promise<SaveResult> {
    return this.#transact(this.#ops.arrange(actor, ref, version, kind, parent, keys));
  }

  /**
   * Composes a change set at version, diffs it against its last commit (or
   * its base), writes a commit with a patch per changed entity and moves the
   * ref's head. It rejects with NothingToCommitError when nothing changed,
   * an InvalidTreeError when the composed tree breaks the graph's rules, and
   * PrimaryMergeOnlyError for a primary line, whose commits merge writes.
   * options.at is the commit's time, held to options.permissions (see
   * CommitOptions), and never before the time of the ref's head, or of its
   * base when it has no commit of its own.
   */
  async commit(actor: string, ref: string, version: number, options: CommitOptions = {}): Promise<CommitResult> {
    return this.#transact(this.#ops.commit(actor, ref, version, options));
  }

  /**
   * Commits a change set at version when it has changes, and seals it: the
   * ref then refuses writes. A primary line is PrimaryMergeOnlyError.
   */
  async seal(actor: string, ref: string, version: number): Promise<CommitResult> {
    return this.#transact(this.#ops.seal(actor, ref, version));
  }

  /**
   * Merges source's head into target at targetVersion, against source's
   * base. Without conflicts it writes the result onto target and commits it
   * in the same transaction, with options' message and tag. With conflicts
   * left after resolutions it returns them and writes nothing. Merge is the
   * only write a primary line takes. options.at is the time of the commit
   * and of the rows written onto target, held to options.permissions (see
   * CommitOptions), and never before the time of target's head (or its base,
   * with none) or of source's head.
   */
  async merge(
    actor: string,
    source: string,
    target: string,
    targetVersion: number,
    resolutions: readonly Resolution[] = [],
    options: CommitOptions = {},
  ): Promise<MergeResult> {
    return this.#transact(this.#ops.merge(actor, source, target, targetVersion, resolutions, options));
  }

  /**
   * Moves a change set at version onto its parent's head. It merges the
   * parent's head into the change set, with the change set's base as the
   * merge base and its composed tree, uncommitted work included, as ours.
   * With conflicts left after resolutions it returns them and writes
   * nothing. Otherwise it writes the change set's rows so it composes to the
   * merged tree over the parent's head, makes that head its base, and
   * commits on it with its previous head (or, with none, its new base) as
   * the parent, so its history keeps its commits. A primary line has no
   * parent to rebase onto: NoParentError.
   */
  async rebase(actor: string, draft: string, version: number, resolutions: readonly Resolution[] = []): Promise<MergeResult> {
    return this.#transact(this.#ops.rebase(actor, draft, version, resolutions));
  }

  /**
   * Writes the rows that make a change set at version compose to the tree
   * of toCommit, and commits them. History is never rewritten. A primary
   * line is PrimaryMergeOnlyError: revert a change set of it and merge that.
   */
  async revert(actor: string, ref: string, version: number, toCommit: string): Promise<CommitResult> {
    return this.#transact(this.#ops.revert(actor, ref, version, toCommit));
  }

  /**
   * Points root's release at commit, a tagged commit of root, fenced by the
   * pointer's version: 0 for the root's first release. It snapshots the
   * commit and writes no member rows, so a rollback is a release to an
   * earlier tagged commit, and the pointer's history is the release log. An
   * untagged commit is NotTaggedError; another root's is RootMismatchError.
   *
   * For each kind that keeps a released table (D139) it rewrites the root's
   * rows there in the same transaction, from the diff between the tree of
   * the commit released before and this one's: an added or changed entity
   * is written with this commit and its sequence, and a deleted one removed.
   * A root's first release writes the whole tree, and so does a release of
   * the commit already released, which rebuilds the root's rows.
   */
  async release(actor: string, root: string, commit: string, version: number): Promise<Release> {
    return this.#transact(this.#ops.release(actor, root, commit, version));
  }

  /** Reads root's release pointer and the tree of the commit it names. A root never released is NotFoundError. */
  async released(root: string): Promise<ReleasedResult> {
    return this.#transact(this.#ops.released(root));
  }

  /**
   * Reads a commit's tree: the nearest snapshot on its chain with each later
   * commit's patches laid over it, the nearest winning and a DELETE removing
   * the entity.
   */
  async materialize(commit: string): Promise<TreeResult> {
    return this.#transact(this.#ops.materialize(commit));
  }

  /** Reads a ref's tree: its base commit's tree with the ref's own rows laid over it. */
  async compose(ref: string): Promise<TreeResult> {
    return this.#transact(this.#ops.compose(ref));
  }

  /** Lists the entities the trees of two commits differ on. */
  async diff(from: string, to: string): Promise<Change[]> {
    return this.#transact(this.#ops.diff(from, to));
  }

  /** Lists the commits a ref wrote, newest first. */
  async history(ref: string): Promise<Commit[]> {
    return this.#transact(this.#ops.history(ref));
  }

  /**
   * Lists the commits of root's primary line that changed the entity key of
   * kind, newest first, each with what it did to the entity (D138) and,
   * but for a DELETE, the entity's row as of the commit: the row version
   * the commit's patch pins, read from history as the engine's epoch reads
   * it, which is the row the commit's tree holds; an entry whose row
   * version history no longer holds has none. It reads the line's
   * commits, the entity's patches among them and those row versions, and
   * no tree. A root with several primary lines lists each line's in the
   * order the lines were created; one with none, or an entity no commit
   * changed, lists nothing. It walks at most the engine's ceiling of
   * commits a line.
   */
  async entityHistory(root: string, kind: string, key: string): Promise<EntityChange[]> {
    return this.#transact(this.#ops.entityHistory(root, kind, key));
  }

  /** Soft-deletes a ref at version, which frees its name. */
  async discard(actor: string, ref: string, version: number): Promise<void> {
    return this.#transact(this.#ops.discard(actor, ref, version));
  }

  /**
   * Runs one maintenance pass in one transaction, under the graph's sweep
   * lock; when another pass holds it, sweep does nothing and reports
   * skipped. In order, the pass discards the change sets idle past
   * abandonAfter, leaving one a write reaches after the pass read it;
   * deletes the member rows of refs discarded longer ago than discardGrace,
   * keeping their ref rows and commits as the audit trail; prunes each
   * kind's history past its declared retention, keeping every row version a
   * patch or a snapshot pins. With backfillSnapshots the pass also scans
   * commit history to repair missing snapshots.
   */
  async sweep(options: SweepOptions): Promise<SweepReport> {
    return this.#transact(this.#ops.sweep(options));
  }

  /**
   * Runs a sweep pass now and then once every intervalMs milliseconds until
   * signal aborts, and then rejects with the signal's reason. Each pass
   * takes the graph's sweep lock, so one replica sweeps at a time and a pass
   * that finds it held is skipped. onPass, when given, receives each pass's
   * report or error; an error does not stop the sweeper. An already-aborted
   * signal runs no pass, and a pass under way when the signal aborts
   * finishes before the sweeper stops.
   */
  async runSweeper(
    intervalMs: number,
    options: SweepOptions,
    onPass?: (report: SweepReport | null, err: unknown) => void,
    signal?: AbortSignal,
  ): Promise<never> {
    if (!(intervalMs > 0)) {
      throw new Error("engine: a sweeper's interval must be positive");
    }
    let next = Date.now();
    for (;;) {
      if (signal?.aborted) {
        throw signal.reason;
      }
      next += intervalMs;
      try {
        const report = await this.sweep(options);
        onPass?.(report, null);
      } catch (err) {
        onPass?.(null, err);
      }
      // sleep rejects at once when the signal aborted during the pass.
      await sleep(Math.max(0, next - Date.now()), signal);
      next = Math.max(next, Date.now());
    }
  }
}

/**
 * Runs one graph's operations over synchronous storage (D32): Engine's
 * operations, with its rules and errors, each returning its value or
 * throwing. It has no runSweeper, since a loop that waits between passes
 * would block its thread; its host schedules sweep.
 */
export class SyncEngine {
  readonly #ops: Operations;
  readonly #storage: SyncStorage;

  /**
   * Returns the engine of the graph descriptor describes (version 3, as
   * JSON text or an object), over storage, on a core already instantiated
   * (initSync instantiates one synchronously). options.core is not read.
   * The core checks the descriptor.
   */
  constructor(core: VersionGraph, descriptor: string | Descriptor, storage: SyncStorage, options: EngineOptions = {}) {
    this.#ops = new Operations(core, descriptor, options);
    this.#storage = storage;
  }

  #copy(changes: { storage?: SyncStorage; walkCeiling?: number }): SyncEngine {
    const ops = this.#ops;
    return new SyncEngine(ops.core, ops.descriptor, changes.storage ?? this.#storage, {
      schemaEpoch: ops.schemaEpoch,
      epochs: ops.epochs,
      walkCeiling: changes.walkCeiling ?? ops.walkCeiling,
      snapshotEvery: ops.snapshotEvery,
      importPermission: ops.importPermission,
      clock: ops.clock,
    });
  }

  /** A copy of this engine over storage. */
  withStorage(storage: SyncStorage): SyncEngine {
    return this.#copy({ storage });
  }

  /** Engine's withWalkCeiling: a copy that walks at most n commits, n <= 0 being DefaultWalkCeiling. */
  withWalkCeiling(n: number): SyncEngine {
    return this.#copy({ walkCeiling: n > 0 ? n : DefaultWalkCeiling });
  }

  /**
   * Runs an operation's transaction in one transaction of the storage, and
   * refuses a storage whose transact returns a promise. Such a storage may
   * still call the function once it has returned; that call throws before
   * any step runs, so the storage's transaction rolls back and the write the
   * caller was told failed does not land.
   */
  #transact<T>(body: Body<T>): T {
    let returned = false;
    const result: unknown = this.#storage.transact((tx) => {
      if (returned) {
        throw new TypeError(
          "engine: SyncStorage.transact called its function after it returned; a SyncEngine needs synchronous storage",
        );
      }
      return driveSync(body(calls()), tx);
    });
    returned = true;
    if (isThenable(result)) {
      // The promise's own outcome no longer matters; keep its rejection from
      // surfacing as unhandled.
      (result as PromiseLike<unknown>).then(undefined, () => undefined);
      throw new TypeError("engine: SyncStorage.transact returned a promise; a SyncEngine needs synchronous storage");
    }
    return result as T;
  }

  /** Engine's createPrimary: creates a primary line of root. */
  createPrimary(actor: string, root: string, name: string): Ref {
    return this.#transact(this.#ops.createPrimary(actor, root, name));
  }

  /** Engine's branch: creates a change set of fromRef whose base is fromRef's head, or the commit base names. */
  branch(actor: string, fromRef: string, name: string, base?: string | null): Ref {
    return this.#transact(this.#ops.branch(actor, fromRef, name, base));
  }

  /** Engine's save: applies edits to a change set at version, at options' time when it names one. */
  save(actor: string, ref: string, version: number, edits: Edits, options: SaveOptions = {}): SaveResult {
    return this.#transact(this.#ops.save(actor, ref, version, edits, options));
  }

  /** Engine's arrange: puts one parent's children of kind in the order keys gives, on a change set at version. */
  arrange(
    actor: string,
    ref: string,
    version: number,
    kind: string,
    parent: string | null | undefined,
    keys: readonly string[],
  ): SaveResult {
    return this.#transact(this.#ops.arrange(actor, ref, version, kind, parent, keys));
  }

  /** Engine's commit: commits a change set at version and moves its head. */
  commit(actor: string, ref: string, version: number, options: CommitOptions = {}): CommitResult {
    return this.#transact(this.#ops.commit(actor, ref, version, options));
  }

  /** Engine's seal: commits a change set at version when it has changes, and seals it. */
  seal(actor: string, ref: string, version: number): CommitResult {
    return this.#transact(this.#ops.seal(actor, ref, version));
  }

  /** Engine's merge: merges source's head into target at targetVersion. */
  merge(
    actor: string,
    source: string,
    target: string,
    targetVersion: number,
    resolutions: readonly Resolution[] = [],
    options: CommitOptions = {},
  ): MergeResult {
    return this.#transact(this.#ops.merge(actor, source, target, targetVersion, resolutions, options));
  }

  /** Engine's rebase: moves a change set at version onto its parent's head. */
  rebase(actor: string, draft: string, version: number, resolutions: readonly Resolution[] = []): MergeResult {
    return this.#transact(this.#ops.rebase(actor, draft, version, resolutions));
  }

  /** Engine's revert: makes a change set at version compose to the tree of toCommit, and commits it. */
  revert(actor: string, ref: string, version: number, toCommit: string): CommitResult {
    return this.#transact(this.#ops.revert(actor, ref, version, toCommit));
  }

  /** Engine's release: points root's release at a tagged commit of root, and rewrites the root's released rows. */
  release(actor: string, root: string, commit: string, version: number): Release {
    return this.#transact(this.#ops.release(actor, root, commit, version));
  }

  /** Engine's released: reads root's release pointer and the tree of the commit it names. */
  released(root: string): ReleasedResult {
    return this.#transact(this.#ops.released(root));
  }

  /** Engine's materialize: reads a commit's tree. */
  materialize(commit: string): TreeResult {
    return this.#transact(this.#ops.materialize(commit));
  }

  /** Engine's compose: reads a ref's tree. */
  compose(ref: string): TreeResult {
    return this.#transact(this.#ops.compose(ref));
  }

  /** Engine's diff: lists the entities the trees of two commits differ on. */
  diff(from: string, to: string): Change[] {
    return this.#transact(this.#ops.diff(from, to));
  }

  /** Engine's history: lists the commits a ref wrote, newest first. */
  history(ref: string): Commit[] {
    return this.#transact(this.#ops.history(ref));
  }

  /** Engine's entityHistory: lists the commits of root's primary line that changed an entity, newest first, each with the entity's row as of it. */
  entityHistory(root: string, kind: string, key: string): EntityChange[] {
    return this.#transact(this.#ops.entityHistory(root, kind, key));
  }

  /** Engine's discard: soft-deletes a ref at version. */
  discard(actor: string, ref: string, version: number): void {
    return this.#transact(this.#ops.discard(actor, ref, version));
  }

  /** Engine's sweep: runs one maintenance pass in one transaction, under the graph's sweep lock. */
  sweep(options: SweepOptions): SweepReport {
    return this.#transact(this.#ops.sweep(options));
  }
}

/**
 * One graph's operations, written once for both drivers. Each operation
 * checks its actor and its ids, save the kinds its edits name, arrange its
 * kind, its parent and its keys, entityHistory its kind and its key, and
 * save, commit and merge the time they name (see #importTime),
 * before any transaction begins, and
 * returns its transaction as steps that yield each storage call; Engine and
 * SyncEngine run the steps in one transaction of their storage. The entity
 * keys of save's deletes and unsets and of a merge's or a rebase's
 * resolutions are checked inside the transaction.
 */
class Operations {
  readonly core: VersionGraph;
  readonly descriptor: string;
  readonly schemaEpoch: number;
  /** The epoch steps' JSON text, their constants in canonical form (see stepBack), and each step as the engine reads it. */
  readonly epochs: string;
  readonly #steps: ReadStep[];
  readonly walkCeiling: number;
  readonly snapshotEvery: number;
  /** The permission a write that names a time needs; undefined for none, and then no write takes a time. */
  readonly importPermission: string | undefined;
  /** The engine's clock, in microseconds since the Unix epoch; undefined for the system clock. */
  readonly clock: (() => number) | undefined;
  readonly #kinds: KindRoles[];
  readonly #byName: Map<string, KindRoles>;
  /** Whether any kind keeps a released table. */
  readonly #keepsReleased: boolean;

  constructor(core: VersionGraph, descriptor: string | Descriptor, options: EngineOptions) {
    const text = typeof descriptor === "string" ? descriptor : JSON.stringify(descriptor);
    core.run("validate", `{"descriptor":${text},"tree":{}}`);
    const parsed = JSON.parse(text) as {
      kinds: {
        kind: string;
        key: string;
        id: string;
        tombstone: string;
        version: string;
        releasedTable?: string;
        columns: Record<string, string>;
      }[];
    };
    this.core = core;
    this.descriptor = text;
    this.#kinds = parsed.kinds.map((k) => ({
      name: k.kind,
      key: k.key,
      id: k.id,
      tombstone: k.tombstone,
      version: k.version,
      released: typeof k.releasedTable === "string" && k.releasedTable !== "",
      columns: k.columns,
    }));
    this.#keepsReleased = this.#kinds.some((k) => k.released);
    this.#byName = new Map(this.#kinds.map((k) => [k.name, k]));
    this.schemaEpoch = options.schemaEpoch ?? 0;
    this.epochs = "[]";
    this.#steps = [];
    if (options.epochs !== undefined) {
      const epochs = typeof options.epochs === "string" ? options.epochs : JSON.stringify(options.epochs);
      core.run(
        "upgrade",
        `{"descriptor":${text},"epochs":${epochs},"from":${this.schemaEpoch},"to":${this.schemaEpoch},"tree":{}}`,
      );
      // After the last step a row has the descriptor's columns, so the steps
      // are read from the last to the first.
      const steps = parseJson(epochs) as JsonObject[];
      let columns: ReadStep["columns"] = new Map(this.#kinds.map((k) => [k.name, k.columns]));
      for (const step of [...steps].reverse()) {
        const kinds = step.get("kinds") as Map<string, JsonObject[]>;
        columns = new Map([...columns].map(([kind, after]) => [kind, stepBack(after, kinds.get(kind) ?? [])]));
        this.#steps.unshift({ epoch: Number(step.get("epoch")), columns });
      }
      this.epochs = stringifyJson(steps);
    }
    this.walkCeiling = options.walkCeiling !== undefined && options.walkCeiling > 0 ? options.walkCeiling : DefaultWalkCeiling;
    this.snapshotEvery =
      options.snapshotEvery !== undefined && options.snapshotEvery > 0 ? options.snapshotEvery : DefaultSnapshotEvery;
    this.importPermission =
      typeof options.importPermission === "string" && options.importPermission !== "" ? options.importPermission : undefined;
    this.clock = options.clock;
  }

  /**
   * The time a write names, held to the rules every write's time meets
   * before its transaction begins, in this order; null for a write that
   * names none, whose permissions are not read.
   *
   * The engine must have an import permission and the write's permissions
   * must cover it, else ImportForbiddenError, whatever the time is. The time
   * must be a date-time with an offset, as the canonical dateTime rule
   * reads one, else InvalidTimeError; it is kept to the microsecond, the
   * precision the adapters store, with finer digits dropped. It must not be
   * more than 2^53 - 1 microseconds from the Unix epoch, which the SQLite
   * layout cannot hold, nor after the engine's clock: nothing is written in
   * the future, so a later write at the clock's time is never before it.
   */
  #importTime(options: SaveOptions): ImportTime | null {
    const at: unknown = options.at;
    if (at === undefined || at === null || at === "") {
      return null;
    }
    const required = this.importPermission;
    if (required === undefined) {
      throw new ImportForbiddenError("a write that names a time needs the import permission: this graph has none");
    }
    const held: unknown = options.permissions ?? [];
    if (!Array.isArray(held) || !held.some((granted) => typeof granted === "string" && covers(granted, required))) {
      throw new ImportForbiddenError(`a write that names a time needs the import permission: ${required}`);
    }
    if (typeof at !== "string") {
      throw new InvalidTimeError(`the write's time is not valid: ${JSON.stringify(at)} is not a date-time with an offset`);
    }
    let micros: number;
    try {
      micros = dateTimeMicros(at);
    } catch (err) {
      if (err instanceof CanonicalError) {
        throw new InvalidTimeError(`the write's time is not valid: ${err.detail}`);
      }
      throw err;
    }
    if (!Number.isSafeInteger(micros)) {
      throw new InvalidTimeError(`the write's time is not valid: ${at} is more than 2^53 - 1 microseconds from the Unix epoch`);
    }
    const now = (this.clock ?? systemClock)();
    if (typeof now !== "number" || !Number.isFinite(now)) {
      throw new TypeError(`engine: the clock returned ${String(now)}, not microseconds since the Unix epoch`);
    }
    if (micros > now) {
      throw new InvalidTimeError(`the write's time is not valid: ${at} is after the engine's clock`);
    }
    return { at: microsDateTime(micros), micros };
  }

  /**
   * Holds a commit's time to the commit it follows: a commit is never older
   * than its parent, nor a merge's than its source's head. commit is the
   * commit followed, null for none; a time before its time is
   * InvalidTimeError, and a time equal to it is taken.
   */
  *#follows(tx: Calls, time: ImportTime | null, commit: string | null, what: string): Steps<void> {
    if (time === null || commit === null || commit === "") {
      return;
    }
    const followed = yield* tx.readCommit(commit);
    if (time.micros < dateTimeMicros(followed.createdAt)) {
      throw new InvalidTimeError(
        `the write's time is not valid: ${time.at} is before ${what}, commit ${followed.id} of ${followed.createdAt}`,
      );
    }
  }

  #kind(name: string): KindRoles {
    const k = this.#byName.get(name);
    if (k === undefined) {
      throw new Error(`engine: unknown kind ${JSON.stringify(name)}`);
    }
    return k;
  }

  /** An operation's transaction: body with this bound, for a driver to run. */
  #transaction<T>(body: (this: Operations, tx: Calls) => Steps<T>): Body<T> {
    return (tx) => body.call(this, tx);
  }

  createPrimary(actor: string, root: string, name: string): Body<Ref> {
    actor = actorID(actor);
    root = id("id", root);
    return (tx) => tx.createRef({ root, parent: null, base: null, name, actor });
  }

  branch(actor: string, fromRef: string, name: string, base?: string | null): Body<Ref> {
    actor = actorID(actor);
    fromRef = id("id", fromRef);
    const at = base === undefined || base === null || base === "" ? null : id("id", base);
    return this.#transaction(function* (tx) {
      const from = yield* this.#readRef(tx, fromRef, undefined, false);
      if (at === null) {
        return yield* tx.createRef({ root: from.root, parent: from.id, base: from.head, name, actor });
      }
      const commit = yield* tx.readCommit(at);
      if (commit.root !== from.root) {
        throw new RootMismatchError();
      }
      return yield* tx.createRef({ root: from.root, parent: from.id, base: commit.id, name, actor });
    });
  }

  save(actor: string, ref: string, version: number, edits: Edits, options: SaveOptions): Body<SaveResult> {
    actor = actorID(actor);
    ref = id("id", ref);
    for (const name of Object.keys(edits)) {
      this.#kind(name);
    }
    const at = timeOf(this.#importTime(options));
    return this.#transaction(function* (tx) {
      const saved: Tree = {};
      const r = yield* this.#readDraft(tx, ref, version);
      let deletes = false;
      for (const k of this.#kinds) {
        for (const row of edits[k.name]?.upsert ?? []) {
          const stored = yield* this.#writeRow(tx, k.name, r, row, false, actor, at);
          (saved[k.name] ??= []).push(stored);
        }
        deletes ||= (edits[k.name]?.delete?.length ?? 0) > 0;
      }
      this.#checkSaved(saved);
      if (deletes) {
        const { tree: composed } = yield* this.#compose(tx, r);
        const byKey = this.#index(composed);
        for (const k of this.#kinds) {
          for (const key of edits[k.name]?.delete ?? []) {
            yield* this.#deleteEntity(tx, r, byKey, k.name, id("id", key), actor, at);
          }
        }
      }
      for (const k of this.#kinds) {
        for (const key of edits[k.name]?.unset ?? []) {
          const entityKey = id("id", key);
          const removed = yield* tx.removeRow(k.name, r.id, entityKey, actor);
          if (!removed) {
            throw new EntityNotFoundError(`entity not found on the ref: no ${k.name} override of ${entityKey}`);
          }
        }
      }
      const moved = yield* tx.updateRef({ id: r.id, version: r.version, head: null, base: null, seal: false, actor });
      return { ref: moved, saved };
    });
  }

  arrange(
    actor: string,
    ref: string,
    version: number,
    kind: string,
    parent: string | null | undefined,
    keys: readonly string[],
  ): Body<SaveResult> {
    actor = actorID(actor);
    ref = id("id", ref);
    this.#kind(kind);
    // No parent is the rows of the kind that have none, which the core
    // reads from an absent member.
    const parentMember =
      parent === undefined || parent === null || parent === "" ? "" : `,"parent":${JSON.stringify(id("id", parent))}`;
    const wanted = JSON.stringify(keys.map((key) => id("entity key", key)));
    return this.#transaction(function* (tx) {
      const saved: Tree = {};
      const r = yield* this.#readDraft(tx, ref, version);
      const { tree: composed } = yield* this.#compose(tx, r);
      const arranged = this.#run(
        "arrange",
        `{"descriptor":${this.descriptor},"tree":${treeJson(composed)},"kind":${JSON.stringify(kind)}${parentMember},"keys":${wanted}}`,
      );
      for (const row of arranged.get("rows") as JsonValue[]) {
        const stored = yield* this.#writeRow(tx, kind, r, stringifyJson(row), false, actor);
        (saved[kind] ??= []).push(stored);
      }
      // The ref's version moves even when every child was in order already.
      const moved = yield* tx.updateRef({ id: r.id, version: r.version, head: null, base: null, seal: false, actor });
      return { ref: moved, saved };
    });
  }

  commit(actor: string, ref: string, version: number, options: CommitOptions): Body<CommitResult> {
    return this.#commitRef(actor, ref, version, options, false, false);
  }

  seal(actor: string, ref: string, version: number): Body<CommitResult> {
    return this.#commitRef(actor, ref, version, {}, true, true);
  }

  #commitRef(
    actor: string,
    ref: string,
    version: number,
    options: CommitOptions,
    allowEmpty: boolean,
    seal: boolean,
  ): Body<CommitResult> {
    actor = actorID(actor);
    ref = id("id", ref);
    const time = this.#importTime(options);
    return this.#transaction(function* (tx) {
      const r = yield* this.#readDraft(tx, ref, version);
      yield* this.#follows(tx, time, r.head ?? r.base, "the commit it follows");
      return yield* this.#commitAndMove(tx, r, options, allowEmpty, seal, actor, timeOf(time));
    });
  }

  merge(
    actor: string,
    source: string,
    target: string,
    targetVersion: number,
    resolutions: readonly Resolution[],
    options: CommitOptions,
  ): Body<MergeResult> {
    actor = actorID(actor);
    source = id("id", source);
    target = id("id", target);
    const time = this.#importTime(options);
    const at = timeOf(time);
    return this.#transaction(function* (tx) {
      const t = yield* this.#readRef(tx, target, targetVersion, true);
      const s = yield* this.#readRef(tx, source, undefined, false);
      if (s.root !== t.root) {
        throw new RootMismatchError();
      }
      if (s.id === t.id) {
        throw new MergeIntoItselfError();
      }
      yield* this.#follows(tx, time, t.head ?? t.base, "the commit it follows");
      yield* this.#follows(tx, time, s.head, "the head of the ref it merges");
      const conflicts = yield* this.#merge(tx, s, t, resolutions, actor, at);
      if (conflicts.length > 0) {
        return { ref: t, commit: null, conflicts };
      }
      const moved = yield* this.#commitAndMove(tx, t, options, true, false, actor, at);
      return { ...moved, conflicts: [] };
    });
  }

  rebase(actor: string, draft: string, version: number, resolutions: readonly Resolution[]): Body<MergeResult> {
    actor = actorID(actor);
    draft = id("id", draft);
    return this.#transaction(function* (tx) {
      const d = yield* this.#readRef(tx, draft, version, true);
      if (d.parent === null) {
        throw new NoParentError();
      }
      const parent = yield* this.#readRef(tx, d.parent, undefined, false);
      if (parent.head === d.base) {
        // Already on the parent's head: nothing to merge.
        const moved = yield* tx.updateRef({ id: d.id, version: d.version, head: null, base: null, seal: false, actor });
        return { ref: moved, commit: null, conflicts: [] };
      }
      const base = yield* this.#materialize(tx, d.base);
      const theirs = yield* this.#materialize(tx, parent.head);
      const { tree: ours, own } = yield* this.#compose(tx, d);
      const merged = this.#coreMerge(base, ours, theirs, resolutions);
      if (merged.conflicts.length > 0) {
        return { ref: d, commit: null, conflicts: merged.conflicts };
      }
      const moved: Ref = { ...d, base: parent.head };
      yield* this.#overlay(tx, moved, theirs, merged.merged, ours, own, actor);
      let written: Commit | null = null;
      try {
        written = yield* this.#commit(tx, moved, {}, actor, d.head ?? d.base, null);
      } catch (err) {
        if (!(err instanceof NothingToCommitError)) {
          throw err;
        }
      }
      const ref = yield* tx.updateRef({
        id: d.id,
        version: d.version,
        head: written?.id ?? null,
        base: parent.head,
        seal: false,
        actor,
      });
      return { ref, commit: written, conflicts: [] };
    });
  }

  revert(actor: string, ref: string, version: number, toCommit: string): Body<CommitResult> {
    actor = actorID(actor);
    ref = id("id", ref);
    toCommit = id("id", toCommit);
    return this.#transaction(function* (tx) {
      const r = yield* this.#readDraft(tx, ref, version);
      const commit = yield* tx.readCommit(toCommit);
      if (commit.root !== r.root) {
        throw new RootMismatchError();
      }
      const tree = yield* this.#materialize(tx, toCommit);
      yield* this.#revert(tx, r, tree, actor);
      return yield* this.#commitAndMove(tx, r, {}, true, false, actor, null);
    });
  }

  release(actor: string, root: string, commit: string, version: number): Body<Release> {
    actor = actorID(actor);
    root = id("id", root);
    commit = id("id", commit);
    return this.#transaction(function* (tx) {
      const c = yield* tx.readCommit(commit);
      if (c.root !== root) {
        throw new RootMismatchError();
      }
      if (c.sequence === null) {
        throw new NotTaggedError();
      }
      yield* this.#ensureSnapshot(tx, c);
      const before = yield* this.#releasedBefore(tx, root);
      const release = yield* tx.writeRelease({ root, commit: c.id, version, actor });
      yield* this.#writeReleased(tx, before, c);
      return release;
    });
  }

  /**
   * Reads the commit root's release names before a release moves it, null
   * for a root never released, when a kind keeps a released table; the
   * engine reads nothing otherwise.
   */
  *#releasedBefore(tx: Calls, root: string): Steps<string | null> {
    if (!this.#keepsReleased) {
      return null;
    }
    try {
      return (yield* tx.readRelease(root)).commit;
    } catch (err) {
      if (err instanceof NotFoundError) {
        return null;
      }
      throw err;
    }
  }

  /**
   * Rewrites the released tables' rows of a commit's root for a release
   * that moved the root's pointer from before to commit.
   */
  *#writeReleased(tx: Calls, before: string | null, commit: Commit): Steps<void> {
    if (!this.#keepsReleased) {
      return;
    }
    // A first release, and a release of the commit already released, write
    // the whole tree over whatever the tables hold of the root.
    const replace = before === null || before === commit.id;
    const from = replace ? {} : yield* this.#materialize(tx, before);
    const to = yield* this.#materialize(tx, commit.id);
    const changes = this.#diff(from, to);
    for (const k of this.#kinds) {
      if (!k.released) {
        continue;
      }
      const upsert: string[] = [];
      const deleted: string[] = [];
      for (const change of changes) {
        if (change.kind !== k.name) {
          continue;
        }
        if (change.operation === "DELETE") {
          deleted.push(change.entityKey);
        } else if (change.row === undefined) {
          throw new Error(`engine: the released ${k.name} ${change.entityKey} has no row`);
        } else {
          upsert.push(change.row);
        }
      }
      if (!replace && upsert.length === 0 && deleted.length === 0) {
        continue;
      }
      yield* tx.writeReleased(k.name, {
        root: commit.root,
        commit: commit.id,
        // release refused an untagged commit before it came here.
        sequence: commit.sequence!,
        replace,
        upsert,
        delete: deleted,
      });
    }
  }

  released(root: string): Body<ReleasedResult> {
    root = id("id", root);
    return this.#transaction(function* (tx) {
      const release = yield* tx.readRelease(root);
      const tree = this.#order(yield* this.#materialize(tx, release.commit));
      return { release, ...this.#treeResult(tree, []) };
    });
  }

  materialize(commit: string): Body<TreeResult> {
    commit = id("id", commit);
    return this.#transaction(function* (tx) {
      const tree = this.#order(yield* this.#materialize(tx, commit));
      return this.#treeResult(tree, []);
    });
  }

  compose(ref: string): Body<TreeResult> {
    ref = id("id", ref);
    return this.#transaction(function* (tx) {
      const r = yield* this.#readRef(tx, ref, undefined, false);
      const { tree, findings } = yield* this.#compose(tx, r);
      return this.#treeResult(tree, findings);
    });
  }

  diff(from: string, to: string): Body<Change[]> {
    from = id("id", from);
    to = id("id", to);
    return this.#transaction(function* (tx) {
      const fromTree = yield* this.#materialize(tx, from);
      const toTree = yield* this.#materialize(tx, to);
      return this.#diff(fromTree, toTree);
    });
  }

  history(ref: string): Body<Commit[]> {
    ref = id("id", ref);
    return this.#transaction(function* (tx) {
      const r = yield* this.#readRef(tx, ref, undefined, false);
      if (r.head === null) {
        return [];
      }
      return yield* tx.refCommits(r.id, r.head, this.walkCeiling);
    });
  }

  entityHistory(root: string, kind: string, key: string): Body<EntityChange[]> {
    root = id("id", root);
    const roles = this.#kind(kind);
    key = id("entity key", key);
    return this.#transaction(function* (tx) {
      const changes: EntityChange[] = [];
      for (const line of yield* tx.primaryRefs(root)) {
        if (line.head === null) {
          continue;
        }
        const commits = yield* tx.refCommits(line.id, line.head, this.walkCeiling);
        const patches = yield* tx.entityPatches(
          commits.map((c) => c.id),
          kind,
          key,
        );
        // The row versions the patches pin, read from history: each is
        // the entity's row in its commit's tree, read by that commit's
        // epoch, those with the same step first above them together.
        const byCommit = new Map(patches.map((p) => [p.commit, p]));
        const steps = new Map(commits.map((c) => [c.id, this.#stepAbove(c.schemaEpoch)]));
        const images: Map<string, string>[] = [];
        for (let step = 0; step <= this.#steps.length; step++) {
          const held = new Map<string, string>();
          images.push(held);
          const pins = patches
            .filter((p) => p.operation !== "DELETE" && steps.get(p.commit) === step)
            .map((p) => ({ id: p.entityId, version: p.entityVersion }));
          if (pins.length === 0) {
            continue;
          }
          for (const image of yield* this.#readImages(tx, step, kind, pins)) {
            const r = this.#readRow(roles, image);
            held.set(`${r.id}/${r.version}`, image);
          }
        }
        for (const commit of commits) {
          const patch = byCommit.get(commit.id);
          if (patch === undefined) {
            continue;
          }
          if (patch.operation === "DELETE") {
            changes.push({ commit, operation: patch.operation });
            continue;
          }
          // A row version history no longer holds lists without its row.
          const image = images[steps.get(commit.id)!]!.get(`${patch.entityId}/${patch.entityVersion}`);
          if (image === undefined) {
            changes.push({ commit, operation: patch.operation });
            continue;
          }
          if (commit.schemaEpoch > this.schemaEpoch) {
            throw new SchemaEpochError(
              `the commit is from a newer schema epoch: commit ${commit.id} has epoch ${commit.schemaEpoch}, this graph ${this.schemaEpoch}`,
            );
          }
          const row = this.#upgrade({ [kind]: [image] }, commit.schemaEpoch)[kind]?.[0] ?? image;
          changes.push({ commit, operation: patch.operation, row });
        }
      }
      return changes;
    });
  }

  discard(actor: string, ref: string, version: number): Body<void> {
    actor = actorID(actor);
    ref = id("id", ref);
    return this.#transaction(function* (tx) {
      yield* this.#readRef(tx, ref, version, false);
      yield* tx.discardRef(ref, version, actor);
    });
  }

  sweep(options: SweepOptions): Body<SweepReport> {
    const actor = actorID(options.actor);
    const grace = options.discardGrace !== undefined && options.discardGrace !== 0 ? options.discardGrace : DefaultDiscardGrace;
    return this.#transaction(function* (tx) {
      const report: SweepReport = {
        skipped: false,
        abandoned: 0,
        collectedRefs: 0,
        collectedRows: {},
        pruned: {},
        snapshots: 0,
      };
      if (!(yield* tx.sweepLock())) {
        report.skipped = true;
        return report;
      }
      if (options.abandonAfter !== undefined && options.abandonAfter > 0) {
        for (const ref of yield* tx.idleDrafts(options.abandonAfter)) {
          // A write that reached the ref after idleDrafts read it moved its
          // version, so the ref is no longer idle: leave it.
          try {
            yield* tx.discardRef(ref.id, ref.version, actor);
          } catch (err) {
            if (err instanceof VersionConflictError) {
              continue;
            }
            throw err;
          }
          report.abandoned++;
        }
      }
      for (const ref of yield* tx.discardedRefs(grace)) {
        let rows = 0;
        for (const k of this.#kinds) {
          const n = yield* tx.removeRefRows(k.name, ref.id, actor);
          if (n > 0) {
            report.collectedRows[k.name] = (report.collectedRows[k.name] ?? 0) + n;
            rows += n;
          }
        }
        if (rows > 0) {
          report.collectedRefs++;
        }
      }
      for (const k of this.#kinds) {
        const n = yield* tx.prune(k.name, 0, options.pruneBatch ?? 0);
        if (n > 0) {
          report.pruned[k.name] = n;
        }
      }
      if (options.backfillSnapshots) {
        report.snapshots = yield* this.#backfill(tx);
      }
      return report;
    });
  }

  /**
   * Reads a ref. With expected set it locks the ref's row and refuses a ref
   * at another version, and with write set a sealed ref.
   */
  *#readRef(tx: Calls, refID: string, expected: number | undefined, write: boolean): Steps<Ref> {
    const ref = expected !== undefined ? yield* tx.lockRef(refID) : yield* tx.readRef(refID);
    if (ref.discarded) {
      throw new NotFoundError();
    }
    if (expected !== undefined && ref.version !== expected) {
      throw new VersionConflictError();
    }
    if (write && ref.sealed) {
      throw new RefSealedError();
    }
    return ref;
  }

  /** Reads a ref to write through at version: a live, unsealed change set. A primary line takes writes only from merge. */
  *#readDraft(tx: Calls, refID: string, version: number): Steps<Ref> {
    const ref = yield* this.#readRef(tx, refID, version, true);
    if (ref.parent === null) {
      throw new PrimaryMergeOnlyError();
    }
    return ref;
  }

  #readRow(kind: KindRoles, raw: string): RowRoles {
    const columns = parseJson(raw);
    if (!isJsonObject(columns)) {
      throw new Error(`engine: decode ${kind.name} row: not an object`);
    }
    const text = (column: string): string => {
      const value = columns.get(column);
      if (value === undefined) {
        throw new Error(`engine: ${kind.name} row ${column}: unexpected end of JSON input`);
      }
      if (value === null) {
        return "";
      }
      if (typeof value !== "string") {
        throw new Error(`engine: ${kind.name} row ${column}: not a string`);
      }
      return value;
    };
    const versionValue = columns.get(kind.version);
    let version = 0;
    if (versionValue === undefined) {
      throw new Error(`engine: ${kind.name} row ${kind.version}: unexpected end of JSON input`);
    } else if (versionValue !== null) {
      if (!(versionValue instanceof JsonNumber) || !/^-?(?:0|[1-9][0-9]*)$/.test(versionValue.text)) {
        throw new Error(`engine: ${kind.name} row ${kind.version}: not an integer`);
      }
      version = Number(versionValue.text);
    }
    let tombstone = false;
    const tombstoneValue = columns.get(kind.tombstone);
    if (tombstoneValue !== undefined && tombstoneValue !== null) {
      if (typeof tombstoneValue !== "boolean") {
        throw new Error(`engine: ${kind.name} row ${kind.tombstone}: not a boolean`);
      }
      tombstone = tombstoneValue;
    }
    return { key: text(kind.key), id: text(kind.id), version, tombstone };
  }

  /** Maps each kind's rows by entity key. */
  #index(tree: Tree): Index {
    const byKey: Index = new Map();
    for (const [name, rows] of Object.entries(tree)) {
      const kind = this.#kind(name);
      const rowsByKey = new Map<string, string>();
      for (const raw of rows) {
        rowsByKey.set(this.#readRow(kind, raw).key, raw);
      }
      byKey.set(name, rowsByKey);
    }
    return byKey;
  }

  /** Reads every row a ref holds, tombstones included. */
  *#ownRows(tx: Calls, ref: string): Steps<Tree> {
    const tree: Tree = {};
    for (const k of this.#kinds) {
      const rows = yield* tx.rows(k.name, ref);
      if (rows.length > 0) {
        tree[k.name] = rows;
      }
    }
    return tree;
  }

  /**
   * Reads the pin set of a commit's tree: it walks the commit's parents to
   * the nearest snapshot, takes that snapshot's pins, and lays each nearer
   * commit's patches over them, the nearest winning and a DELETE removing
   * the entity. It also returns the commit's distance from the nearest
   * snapshot on its chain: 0 for a snapshotted commit, else how many commits
   * separate them, the snapshot excluded, counting a chain with no snapshot
   * from before its first commit. An empty commit is the empty set at
   * distance 0.
   */
  *#resolve(tx: Calls, commit: string | null): Steps<ResolvedPins> {
    const pins: PinSet = new Map();
    if (commit === null || commit === "") {
      return { pins, distance: 0, epoch: this.schemaEpoch, oldest: this.schemaEpoch };
    }
    const chain = yield* tx.walk(commit, this.walkCeiling);
    if (chain.length === 0) {
      throw new NotFoundError();
    }
    const epochs = new Map<string, number>();
    for (const c of chain) {
      if (c.schemaEpoch > this.schemaEpoch) {
        throw new SchemaEpochError(
          `the commit is from a newer schema epoch: commit ${c.id} has epoch ${c.schemaEpoch}, this graph ${this.schemaEpoch}`,
        );
      }
      epochs.set(c.id, c.schemaEpoch);
    }
    const epoch = chain[0]!.schemaEpoch;
    let oldest = epoch;
    const last = chain[chain.length - 1]!;
    let distance = chain.length;
    let patched = chain;
    if (last.snapshot) {
      const entries = yield* tx.snapshot(last.id);
      for (const entry of entries) {
        pins.set(entity(entry.kind, entry.entityKey), entry);
      }
      if (entries.length > 0) {
        oldest = Math.min(oldest, last.schemaEpoch);
      }
      distance = chain.length - 1;
      patched = chain.slice(0, -1);
    } else if (last.parent !== null) {
      throw new WalkCeilingError(`the commit walk passed its ceiling: ${this.walkCeiling} commits`);
    }
    if (patched.length === 0) {
      return { pins, distance, epoch, oldest };
    }
    const depth = new Map(patched.map((c, i) => [c.id, i]));
    const patches = yield* tx.patches(patched.map((c) => c.id));
    const nearest = new Map<string, Patch>();
    for (const p of patches) {
      const at = entity(p.kind, p.entityKey);
      const seen = nearest.get(at);
      if (seen === undefined || depth.get(p.commit)! < depth.get(seen.commit)!) {
        nearest.set(at, p);
      }
    }
    for (const p of nearest.values()) {
      if (p.operation !== "DELETE") {
        oldest = Math.min(oldest, epochs.get(p.commit)!);
      }
    }
    applyPatches(pins, nearest);
    return { pins, distance, epoch, oldest };
  }

  /** The index of the first epoch step above epoch, or how many steps there are when none is. Every step is at most the engine's epoch. */
  #stepAbove(epoch: number): number {
    const i = this.#steps.findIndex((step) => step.epoch > epoch);
    return i < 0 ? this.#steps.length : i;
  }

  /** Whether an epoch step lies above from and at most to: whether a row written at from reads differently at to. */
  #transformsBetween(from: number, to: number): boolean {
    return this.#stepAbove(from) < this.#stepAbove(to);
  }

  /**
   * A tree of rows written at epoch from, as the engine's epoch reads them,
   * through every epoch step between. The rows it takes are as history
   * recorded them, so each is then read by its kind's columns: a renamed
   * column has its new column's class, and a row the steps leave in another
   * shape is SchemaEpochError.
   */
  #upgrade(tree: Tree, from: number): Tree {
    if (!this.#transformsBetween(from, this.schemaEpoch)) {
      return tree;
    }
    const output = this.#run(
      "upgrade",
      `{"descriptor":${this.descriptor},"epochs":${this.epochs},"from":${from},"to":${this.schemaEpoch},"tree":${treeJson(tree)}}`,
    );
    const upgraded = decodeTree(output.get("tree")!);
    for (const k of this.#kinds) {
      const rows = upgraded[k.name];
      if (rows === undefined) {
        continue;
      }
      upgraded[k.name] = rows.map((row) => {
        try {
          return canonicalRow(k.columns, row);
        } catch (err) {
          throw new SchemaEpochError(
            `the epoch steps above ${from} leave a ${k.name} row epoch ${this.schemaEpoch} does not read: ${err instanceof Error ? err.message : String(err)}`,
          );
        }
      });
    }
    return upgraded;
  }

  /**
   * Whether rows a commit pinned, or a ref's own rows written since it, may
   * read differently at the engine's epoch: the commit is from an older
   * epoch with an epoch step between, or there is no commit, which bounds
   * nothing, and the graph has an epoch step.
   */
  *#stale(tx: Calls, commit: string | null): Steps<boolean> {
    if (this.#steps.length === 0) {
      return false;
    }
    if (commit === null || commit === "") {
      return true;
    }
    const c = yield* tx.readCommit(commit);
    return this.#transformsBetween(c.schemaEpoch, this.schemaEpoch);
  }

  /**
   * Reads the history images of row versions of a kind that commits pinned
   * with step the first above their epoch (see stepAbove): as the kind's rows
   * when no step is, and else as history recorded them, each column by the
   * class of the one the steps leave its value in.
   */
  *#readImages(tx: Calls, step: number, kind: string, pins: readonly Pin[]): Steps<string[]> {
    const above = this.#steps[step];
    return above === undefined ? yield* tx.images(kind, pins) : yield* tx.recordedImages(kind, above.columns.get(kind)!, pins);
  }

  /** Reads the history image of every row version a pin set of a commit of epoch holds (see readImages). */
  *#images(tx: Calls, pins: PinSet, epoch: number): Steps<Tree> {
    const byKind = new Map<string, { id: string; version: number }[]>();
    for (const entry of pins.values()) {
      let list = byKind.get(entry.kind);
      if (list === undefined) {
        byKind.set(entry.kind, (list = []));
      }
      list.push({ id: entry.entityId, version: entry.entityVersion });
    }
    const tree: Tree = {};
    for (const k of this.#kinds) {
      const want = byKind.get(k.name) ?? [];
      if (want.length === 0) {
        continue;
      }
      const images = yield* this.#readImages(tx, this.#stepAbove(epoch), k.name, want);
      if (images.length !== want.length) {
        throw new HistoryMissingError(
          `a row version a commit names is missing from history: ${want.length - images.length} of ${want.length} ${k.name} rows`,
        );
      }
      tree[k.name] = images.slice();
    }
    return tree;
  }

  /**
   * Reads a commit's tree: the row versions its pin set holds, read from
   * history, as the engine's epoch reads them. An empty commit is the empty
   * tree.
   */
  *#materialize(tx: Calls, commit: string | null): Steps<Tree> {
    return (yield* this.#materializePins(tx, commit)).tree;
  }

  /**
   * materialize, with the commit's pin set (see resolve). A tree is read at
   * its commit's epoch, so every row version it pins must have been pinned
   * by a commit no epoch step separates from it; a commit written past a
   * step without an epoch boundary is SchemaEpochError. The tree is then
   * read through every step above its commit's epoch.
   */
  *#materializePins(tx: Calls, commit: string | null): Steps<Materialized> {
    // Borrow both the tree and pins read-only. A child's snapshot applies
    // patches to its own copy of the pins.
    if (commit) {
      const cached = tx.materialized.get(commit);
      if (cached) return cached;
    }
    const resolved = yield* this.#resolve(tx, commit);
    if (this.#transformsBetween(resolved.oldest, resolved.epoch)) {
      throw new SchemaEpochError(
        `the commit is from a newer schema epoch: commit ${commit}, of epoch ${resolved.epoch}, holds rows a commit of epoch ${resolved.oldest} pinned, with an epoch step between them`,
      );
    }
    const tree = this.#upgrade(yield* this.#images(tx, resolved.pins, resolved.epoch), resolved.epoch);
    const result = { ...resolved, tree };
    if (commit) tx.materialized.set(commit, result);
    return result;
  }

  /**
   * Snapshots a commit that has no snapshot yet. Reports whether it wrote
   * one: a commit whose tree is empty has no entries to write.
   */
  *#ensureSnapshot(tx: Calls, commit: { id: string; snapshot: boolean }): Steps<boolean> {
    if (commit.snapshot) {
      return false;
    }
    const { pins } = yield* this.#resolve(tx, commit.id);
    if (pins.size === 0) {
      return false;
    }
    yield* tx.insertSnapshot(commit.id, pinEntries(pins));
    return true;
  }

  /** core.compose(materialize(ref.base) or empty, the ref's own rows), with the core's findings and the own rows. */
  *#compose(tx: Calls, ref: Ref): Steps<{ tree: Tree; findings: Finding[]; own: Tree }> {
    const base = yield* this.#materialize(tx, ref.base);
    const own = yield* this.#ownRows(tx, ref.id);
    const output = this.#run("compose", `{"descriptor":${this.descriptor},"base":${treeJson(base)},"overlay":${treeJson(own)}}`);
    return { tree: decodeTree(output.get("tree")!), findings: decodeFindings(output.get("findings")!), own };
  }

  /** tree in the core's order: rows by their order column, then by entity key. */
  /**
   * Holds the rows a save wrote to the core's rules for a row, as a compose
   * of the ref would later: an order key that is not one is the core's
   * invalid_row now, and the save writes nothing, rather than a row that
   * makes every later compose, arrange and commit of the ref fail. An
   * entity saved twice is checked as its last row.
   */
  #checkSaved(saved: Tree): void {
    if (Object.keys(saved).length === 0) return;
    const tree: Tree = {};
    for (const [kind, rows] of this.#index(saved)) {
      tree[kind] = [...rows.values()];
    }
    this.#order(tree);
  }

  #order(tree: Tree): Tree {
    const output = this.#run("compose", `{"descriptor":${this.descriptor},"base":${treeJson(tree)},"overlay":{}}`);
    return decodeTree(output.get("tree")!);
  }

  #contentHash(tree: Tree): string {
    const output = this.#run("content_hash", `{"descriptor":${this.descriptor},"tree":${treeJson(tree)}}`);
    return output.get("contentHash") as string;
  }

  #treeResult(tree: Tree, findings: Finding[]): TreeResult {
    return { tree, contentHash: this.#contentHash(tree), findings };
  }

  #diff(from: Tree, to: Tree): Change[] {
    const output = this.#run("diff", `{"descriptor":${this.descriptor},"from":${treeJson(from)},"to":${treeJson(to)}}`);
    return (output.get("changes") as JsonValue[]).map((value) => {
      const change = value as Map<string, JsonValue>;
      const out: Change = {
        kind: change.get("kind") as string,
        entityKey: change.get("entityKey") as string,
        operation: change.get("operation") as Change["operation"],
      };
      const row = change.get("row");
      if (row !== undefined) {
        out.row = stringifyJson(row);
      }
      return out;
    });
  }

  /** Runs one core operation on a JSON request and parses its output exactly. */
  #run(operation: OperationName, request: string): Map<string, JsonValue> {
    return parseJson(this.core.run(operation, request)) as Map<string, JsonValue>;
  }

  /**
   * Writes a row onto a ref as the ref's row of its entity: live, or with
   * tombstone set, the row that deletes the entity on the ref. at is the
   * time the write names, null for the storage's clock, and then the write
   * names none to its adapter. Returns the row as stored.
   */
  #writeRow(
    tx: Calls,
    kind: string,
    ref: Ref,
    row: string,
    tombstone: boolean,
    actor: string,
    at: string | null = null,
  ): Steps<string> {
    const write = { ref: ref.id, root: ref.root, row, tombstone, actor };
    return tx.upsertRow(kind, at === null ? write : { ...write, at });
  }

  /**
   * Writes the row that deletes an entity on a ref: a copy of the entity's
   * effective row, so every required column holds, with its tombstone set.
   */
  *#deleteEntity(
    tx: Calls,
    ref: Ref,
    composed: Index,
    kind: string,
    key: string,
    actor: string,
    at: string | null = null,
  ): Steps<void> {
    const row = composed.get(kind)?.get(key);
    if (row === undefined) {
      throw new EntityNotFoundError(`entity not found on the ref: ${kind} ${key}`);
    }
    yield* this.#writeRow(tx, kind, ref, row, true, actor, at);
  }

  /**
   * Composes the ref, diffs it against its last commit (or its base) and
   * writes a commit with a patch per changed entity. Returns the new commit,
   * or throws NothingToCommitError. The caller moves the ref's head.
   *
   * Every row version a commit pins was written at its epoch, so its tree
   * reads at its epoch (see #boundary). ownSince is the commit the ref's own
   * rows were written since: its head, else its base, as they were before
   * the operation that commits. at is the time the commit names, already
   * checked, null for the storage's clock: the commit's time, and the time
   * of the rows it writes at an epoch boundary.
   */
  *#commit(
    tx: Calls,
    ref: Ref,
    options: CommitOptions,
    actor: string,
    ownSince: string | null,
    at: string | null,
  ): Steps<Commit> {
    const { tree: composed, own } = yield* this.#compose(tx, ref);
    const validated = this.#run("validate", `{"descriptor":${this.descriptor},"tree":${treeJson(composed)}}`);
    const findings = decodeFindings(validated.get("findings")!);
    if (findings.length > 0) {
      throw new InvalidTreeError(findings);
    }
    const parent = ref.head ?? ref.base;
    const previous = yield* this.#materializePins(tx, parent);
    const changes = this.#diff(previous.tree, composed);
    if (changes.length === 0) {
      throw new NothingToCommitError();
    }
    const ownByKey = this.#index(own);
    const boundary = yield* this.#boundary(tx, ref, composed, parent, ownSince, actor, at);
    const previousByKey = this.#index(previous.tree);
    const patches: Patch[] = [];
    const nearest = new Map<string, Patch>();
    for (const change of changes) {
      const kind = this.#kind(change.kind);
      // An ADD or UPDATE pins the winning row, as written again at the
      // engine's epoch when the boundary wrote it. A DELETE pins the ref's
      // tombstone, or the entity's last committed row when a removed parent
      // took it with it.
      let pinned = change.row;
      const rewritten = boundary.written.get(entity(change.kind, change.entityKey));
      if (rewritten !== undefined) {
        pinned = rewritten.row;
      } else if (change.operation !== "DELETE" && boundary.baseStale && !ownByKey.get(change.kind)?.has(change.entityKey)) {
        // A row the ref does not hold reads through from the base, of an
        // older epoch: it is written onto the ref. (A row the ref holds as
        // a tombstone leaves the entity out of its tree.)
        pinned = yield* this.#writeRow(tx, change.kind, ref, change.row!, false, actor, at);
      }
      if (change.operation === "DELETE") {
        pinned = previousByKey.get(change.kind)?.get(change.entityKey);
        const raw = ownByKey.get(change.kind)?.get(change.entityKey);
        if (raw !== undefined) {
          let tombstone = false;
          try {
            tombstone = this.#readRow(kind, raw).tombstone;
          } catch {
            // As the Go engine: a row it cannot read is not the tombstone.
          }
          if (tombstone) {
            pinned = raw;
          }
        }
      }
      if (pinned === undefined) {
        throw new Error(`engine: ${change.kind} row ${kind.key}: unexpected end of JSON input`);
      }
      const r = this.#readRow(kind, pinned);
      const patch: Patch = {
        commit: "",
        kind: change.kind,
        entityKey: change.entityKey,
        entityId: r.id,
        entityVersion: r.version,
        operation: change.operation,
      };
      patches.push(patch);
      nearest.set(entity(patch.kind, patch.entityKey), patch);
    }
    const contentHash = this.#contentHash(composed);
    let sequence: number | null = null;
    if (options.tag === true) {
      sequence = yield* tx.nextSequence(ref.root);
    }
    const written = yield* tx.insertCommit({
      root: ref.root,
      ref: ref.id,
      parent,
      message: options.message ?? "",
      schemaEpoch: this.schemaEpoch,
      contentHash,
      sequence,
      actor,
      // A commit that names no time names none to its adapter.
      ...(at === null ? {} : { createdAt: at }),
    });
    yield* tx.insertPatches(written.id, patches);
    // A tagged commit is snapshotted, and so is one snapshotEvery commits
    // past the nearest snapshot on its chain: its parent's pins with its own
    // patches laid over them. An epoch boundary is snapshotted with the rows
    // it wrote, so no later read walks past it.
    if (options.tag === true || boundary.full || previous.distance + 1 >= this.snapshotEvery) {
      let pins: PinSet;
      if (boundary.full) {
        pins = this.#pinsOf(boundary.written);
      } else {
        pins = new Map(previous.pins);
        applyPatches(pins, nearest);
      }
      if (pins.size > 0) {
        yield* tx.insertSnapshot(written.id, pinEntries(pins));
        written.snapshot = true;
      }
    }
    return written;
  }

  /**
   * What a commit writes so that every row version it pins was written at
   * the engine's epoch.
   *
   * A commit's tree is read at its commit's epoch, so a commit pins only
   * rows written at its epoch. The rows a commit pins are the ref's own rows
   * and rows its tree reads through from its base or its last commit. When
   * the ref's last commit (or its base, with none), or the commit its own
   * rows were written since, is from an older epoch with an epoch step
   * between, or there is none and the graph has a step, the commit is a
   * full boundary: it writes every live entity of the ref's tree again onto
   * the ref, as the engine's epoch reads it, pins those rows, and is
   * snapshotted with them, so no read of it or a later commit walks past it
   * to an older epoch. Otherwise, when only the ref's base is from such an
   * epoch, each row the commit pins that reads through from the base is
   * written onto the ref first.
   */
  *#boundary(
    tx: Calls,
    ref: Ref,
    composed: Tree,
    parent: string | null,
    ownSince: string | null,
    actor: string,
    at: string | null,
  ): Steps<EpochBoundary> {
    const boundary: EpochBoundary = { full: false, baseStale: false, written: new Map() };
    if (this.#steps.length === 0) {
      return boundary;
    }
    boundary.full = yield* this.#stale(tx, parent);
    if (!boundary.full && ownSince !== parent) {
      boundary.full = yield* this.#stale(tx, ownSince);
    }
    if (!boundary.full) {
      if (ref.base !== null && ref.base !== "") {
        boundary.baseStale = yield* this.#stale(tx, ref.base);
      }
      return boundary;
    }
    // Each live entity's row, with every content column the descriptor
    // declares, as diff gives an added row.
    for (const change of this.#diff({}, composed)) {
      const row = yield* this.#writeRow(tx, change.kind, ref, change.row!, false, actor, at);
      boundary.written.set(entity(change.kind, change.entityKey), { kind: change.kind, entityKey: change.entityKey, row });
    }
    return boundary;
  }

  /** The pin set of rows as stored, by entity. */
  #pinsOf(rows: EpochBoundary["written"]): PinSet {
    const pins: PinSet = new Map();
    for (const [at, { kind, entityKey, row }] of rows) {
      const r = this.#readRow(this.#kind(kind), row);
      pins.set(at, { kind, entityKey, entityId: r.id, entityVersion: r.version });
    }
    return pins;
  }

  /**
   * Commits the ref and moves its head, sealing it when asked. Nothing to
   * commit is not an error when allowEmpty is set: the ref's version still
   * moves and the returned commit is null.
   */
  *#commitAndMove(
    tx: Calls,
    ref: Ref,
    options: CommitOptions,
    allowEmpty: boolean,
    seal: boolean,
    actor: string,
    at: string | null,
  ): Steps<CommitResult> {
    let written: Commit | null = null;
    try {
      written = yield* this.#commit(tx, ref, options, actor, ref.head ?? ref.base, at);
    } catch (err) {
      if (!(allowEmpty && err instanceof NothingToCommitError)) {
        throw err;
      }
    }
    const moved = yield* tx.updateRef({ id: ref.id, version: ref.version, head: written?.id ?? null, base: null, seal, actor });
    return { ref: moved, commit: written };
  }

  /**
   * Merges source's head into target against source's base. With no
   * conflicts it writes every entity the target does not already hold as
   * the merge left it: the merged row, or the row that deletes the entity,
   * each at the time the merge names (at, null for the storage's clock).
   */
  *#merge(
    tx: Calls,
    source: Ref,
    target: Ref,
    resolutions: readonly Resolution[],
    actor: string,
    at: string | null,
  ): Steps<Conflict[]> {
    const base = yield* this.#materialize(tx, source.base);
    let theirs = base;
    if (source.head !== null) {
      theirs = yield* this.#materialize(tx, source.head);
    }
    const { tree: ours } = yield* this.#compose(tx, target);
    const result = this.#coreMergeResult(base, ours, theirs, resolutions);
    const conflicts = decodeConflicts(result.get("conflicts")!);
    if (conflicts.length > 0) {
      return conflicts;
    }
    const merged = decodeTree(result.get("merged")!);
    const mergedByKey = this.#index(merged);
    const oursByKey = this.#index(ours);
    for (const value of result.get("entities") as JsonValue[]) {
      const outcome = value as Map<string, JsonValue>;
      const kind = outcome.get("kind") as string;
      const entityKey = outcome.get("entityKey") as string;
      // A result equal to ours is ours' side, a delete on both sides
      // included, so a delete from another side deletes a live entity of
      // ours.
      if (outcome.get("side") === "ours") {
        continue;
      }
      if (outcome.get("deleted") === true) {
        yield* this.#deleteEntity(tx, target, oursByKey, kind, entityKey, actor, at);
        continue;
      }
      const row = mergedByKey.get(kind)?.get(entityKey);
      if (row === undefined) {
        throw new Error(`engine: the merge left no ${kind} row for ${entityKey}`);
      }
      yield* this.#writeRow(tx, kind, target, row, false, actor, at);
    }
    return [];
  }

  /** Runs the core's three-way merge of three trees, with the resolutions' entity keys in their canonical form. */
  #coreMergeResult(base: Tree, ours: Tree, theirs: Tree, resolutions: readonly Resolution[]): Map<string, JsonValue> {
    const encoded = resolutions.map((resolution) => {
      const members = [
        `"kind":${JSON.stringify(resolution.kind)}`,
        `"entityKey":${JSON.stringify(id("resolution entity key", resolution.entityKey))}`,
        `"path":${JSON.stringify(resolution.path)}`,
      ];
      if (resolution.take !== undefined && resolution.take !== ("" as Take)) {
        members.push(`"take":${JSON.stringify(resolution.take)}`);
      }
      if (resolution.value !== undefined && resolution.value !== "") {
        members.push(`"value":${stringifyJson(parseJson(resolution.value))}`);
      }
      return "{" + members.join(",") + "}";
    });
    let request = `{"descriptor":${this.descriptor},"base":${treeJson(base)},"ours":${treeJson(ours)},"theirs":${treeJson(theirs)}`;
    if (encoded.length > 0) {
      request += `,"resolutions":[${encoded.join(",")}]`;
    }
    return this.#run("merge", request + "}");
  }

  /** coreMergeResult's merged tree, or its conflicts. */
  #coreMerge(
    base: Tree,
    ours: Tree,
    theirs: Tree,
    resolutions: readonly Resolution[],
  ): { merged: Tree; conflicts: Conflict[] } {
    const result = this.#coreMergeResult(base, ours, theirs, resolutions);
    const conflicts = decodeConflicts(result.get("conflicts")!);
    if (conflicts.length > 0) {
      return { merged: {}, conflicts };
    }
    return { merged: decodeTree(result.get("merged")!), conflicts: [] };
  }

  /**
   * Writes a ref's own rows so that, over the tree of its base (base), it
   * composes to want. current is what the ref composes to now and own its
   * rows. Each entity want holds differently from base gets the ref's row of
   * it (a tombstone where want lacks it) unless the ref's row already gives
   * it; every other row the ref holds is removed, so the entity reads
   * through the base.
   */
  *#overlay(tx: Calls, ref: Ref, base: Tree, want: Tree, current: Tree, own: Tree, actor: string): Steps<void> {
    const changes = this.#diff(base, want);
    const moved = this.#diff(current, want);
    const differs = new Set(moved.map((change) => entity(change.kind, change.entityKey)));
    const ownByKey = this.#index(own);
    const baseByKey = this.#index(base);
    const kept = new Set<string>();
    for (const change of changes) {
      const at = entity(change.kind, change.entityKey);
      kept.add(at);
      const kind = this.#kind(change.kind);
      const ownRow = ownByKey.get(change.kind)?.get(change.entityKey);
      const tombstone = ownRow !== undefined && this.#readRow(kind, ownRow).tombstone;
      if (change.operation === "DELETE") {
        if (ownRow !== undefined && tombstone) {
          continue;
        }
        yield* this.#deleteEntity(tx, ref, baseByKey, change.kind, change.entityKey, actor);
        continue;
      }
      if (ownRow !== undefined && !tombstone && !differs.has(at)) {
        continue;
      }
      yield* this.#writeRow(tx, change.kind, ref, change.row!, false, actor);
    }
    for (const k of this.#kinds) {
      for (const key of ownByKey.get(k.name)?.keys() ?? []) {
        if (kept.has(entity(k.name, key))) {
          continue;
        }
        yield* tx.removeRow(k.name, ref.id, key, actor);
      }
    }
  }

  /**
   * Writes the rows that make the ref compose to tree: each entity tree
   * holds that the ref composes differently is written from tree, and each
   * entity only the ref holds is deleted on it.
   */
  *#revert(tx: Calls, ref: Ref, tree: Tree, actor: string): Steps<void> {
    const { tree: current } = yield* this.#compose(tx, ref);
    const changes = this.#diff(current, tree);
    const currentByKey = this.#index(current);
    for (const change of changes) {
      if (change.operation === "DELETE") {
        yield* this.#deleteEntity(tx, ref, currentByKey, change.kind, change.entityKey, actor);
        continue;
      }
      yield* this.#writeRow(tx, change.kind, ref, change.row!, false, actor);
    }
  }

  /**
   * Writes every snapshot the graph's rules call for and it lacks: of a
   * tagged commit (release takes only tagged ones, so this covers a released
   * commit), and of a commit snapshotEvery commits past the nearest snapshot
   * on its chain. It visits each commit after its parent, so every walk it
   * takes stops at a snapshot at most snapshotEvery commits away. Returns
   * how many snapshots it wrote.
   */
  *#backfill(tx: Calls): Steps<number> {
    const nodes = yield* tx.commits();
    const byID = new Map(nodes.map((n) => [n.id, n]));
    // Each visited commit's distance from the nearest snapshot on its
    // chain, 0 for a snapshotted commit.
    const distance = new Map<string, number>();
    let written = 0;
    for (const start of nodes) {
      // Visit start's unvisited ancestors from the oldest down.
      const path: CommitNode[] = [];
      for (let at: CommitNode | undefined = start; at !== undefined; at = at.parent === null ? undefined : byID.get(at.parent)) {
        if (distance.has(at.id)) {
          break;
        }
        path.push(at);
        if (at.parent === null) {
          break;
        }
      }
      for (let i = path.length - 1; i >= 0; i--) {
        const n = path[i]!;
        if (n.snapshot) {
          distance.set(n.id, 0);
          continue;
        }
        let d = (n.parent !== null ? (distance.get(n.parent) ?? 0) : 0) + 1;
        if (n.tagged || d >= this.snapshotEvery) {
          if (yield* this.#ensureSnapshot(tx, { id: n.id, snapshot: false })) {
            written++;
          }
          d = 0;
        }
        distance.set(n.id, d);
      }
    }
    return written;
  }
}

/** Lays patches over a pin set: a DELETE removes its entity, and any other patch pins its row version. */
function applyPatches(pins: PinSet, patches: Map<string, Patch>): void {
  for (const [at, p] of patches) {
    if (p.operation === "DELETE") {
      pins.delete(at);
      continue;
    }
    pins.set(at, { kind: p.kind, entityKey: p.entityKey, entityId: p.entityId, entityVersion: p.entityVersion });
  }
}

/** A pin set as a snapshot's entries, ordered by kind and entity key. */
function pinEntries(pins: PinSet): SnapshotEntry[] {
  return [...pins.values()].sort(
    (a, b) => compareCodePoints(a.kind, b.kind) || compareCodePoints(a.entityKey, b.entityKey),
  );
}

/** A tree as the core reads it: its kinds sorted, each a JSON array of its rows. */
function treeJson(tree: Tree): string {
  const kinds = Object.keys(tree)
    .filter((kind) => tree[kind]!.length > 0)
    .sort(compareCodePoints);
  return "{" + kinds.map((kind) => `${JSON.stringify(kind)}:[${tree[kind]!.join(",")}]`).join(",") + "}";
}

/** A tree the core returned, without its empty kinds. */
function decodeTree(value: JsonValue): Tree {
  const tree: Tree = {};
  if (!isJsonObject(value)) {
    throw new Error("engine: decode tree: not an object");
  }
  for (const [kind, rows] of value) {
    if (!Array.isArray(rows)) {
      throw new Error(`engine: decode tree: ${kind} is not a list`);
    }
    if (rows.length > 0) {
      tree[kind] = rows.map(stringifyJson);
    }
  }
  return tree;
}

function decodeFindings(value: JsonValue): Finding[] {
  return (value as JsonValue[]).map((item) => {
    const finding = item as Map<string, JsonValue>;
    const out: Finding = {
      code: finding.get("code") as Finding["code"],
      kind: finding.get("kind") as string,
      message: finding.get("message") as string,
    };
    const entityKey = finding.get("entityKey");
    if (typeof entityKey === "string" && entityKey !== "") {
      out.entityKey = entityKey;
    }
    return out;
  });
}

function decodeConflicts(value: JsonValue): Conflict[] {
  return (value as JsonValue[]).map((item) => {
    const conflict = item as Map<string, JsonValue>;
    const out: Conflict = {
      kind: conflict.get("kind") as string,
      entityKey: conflict.get("entityKey") as string,
      path: conflict.get("path") as string,
    };
    for (const member of ["base", "ours", "theirs", "oursAuthor", "theirsAuthor"] as const) {
      const unit = conflict.get(member);
      if (unit !== undefined) {
        out[member] = stringifyJson(unit);
      }
    }
    const columns = conflict.get("columns");
    if (Array.isArray(columns)) {
      out.columns = columns as string[];
    }
    return out;
  });
}

function sleep(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) {
      reject(signal.reason);
      return;
    }
    const timer = setTimeout(() => {
      signal?.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    const onAbort = () => {
      clearTimeout(timer);
      reject(signal!.reason);
    };
    signal?.addEventListener("abort", onAbort, { once: true });
  });
}

export * from "./canonical.js";
export * from "./errors.js";
export * from "./json.js";
export * from "./storage.js";
export type { Finding, FindingCode, Take } from "./contract.js";
export { VersionGraphError } from "./core.js";
