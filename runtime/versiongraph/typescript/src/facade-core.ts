// What every generated TypeScript facade of a version graph shares (D19):
// the typed operations over the engine and the Postgres adapter, and the
// conversions between typed values and canonical rows. tsgen writes one
// subclass per graph beside the TypeScript types (versiongraph/<name>.ts):
// its descriptor, its kinds, and the columns each typed value's fields map
// to. The counterpart of the shared declarations the Go ORM generator writes
// into database.go.
//
// A typed value becomes a canonical row through the schema runtime's JSON
// (JSON.stringify of the typed fields, so an instant is its ISO string) and
// the canonical rules; a canonical row becomes a typed value through the
// type's generated parse<Type>FromJSON, so an instant comes back as a Date.
// A value read back has its canonical form: a UUID in base62, a time of day
// as HH:MM:SS, a duration in the scalar core's form.

import { canonicalRow } from "./canonical.js";
import type { Descriptor, EpochStep, Finding, Take } from "./contract.js";
import { type VersionGraph } from "./core.js";
import {
  EngineBase,
  orderKeys as coreOrderKeys,
  type Change,
  type CommitOptions,
  type Conflict,
  type MergeResult,
  type Resolution,
  type SaveOptions,
  type SweepOptions,
  type SweepReport,
  type TreeResult,
} from "./engine-core.js";
import { isJsonObject, parseJson, stringifyJson, type JsonObject, type JsonValue } from "./json.js";
import { PostgresAdapter, pgClient, type Client, type PgQueryable } from "./postgres.js";
import type { Commit, Ref, Release } from "./storage.js";

export type { Client, PgQueryable } from "./postgres.js";
export type { Commit, Ref, Release } from "./storage.js";
export type { CommitOptions, SaveOptions, SweepReport } from "./engine-core.js";
export type { Descriptor, EpochStep, Finding, Take } from "./contract.js";
export { DefaultDiscardGrace, DefaultWalkCeiling, errorCode } from "./engine-core.js";
export * from "./errors.js";
export { NameTakenError, NotFoundError, VersionConflictError } from "./storage.js";
export { VersionGraphError } from "./core.js";

/**
 * A Client that runs each of a facade's operations inside a transaction
 * the caller already holds on tx, as a savepoint of it, rather than in a
 * transaction of its own (#1033). tx is what runs a statement in that
 * transaction: the transaction of a database's generated repositories
 * (orm.transaction's tx), or a pg client after BEGIN. The operation's
 * writes commit when the caller's transaction commits and roll back when
 * it rolls back; an operation that fails rolls back to its savepoint and
 * leaves the caller's transaction open.
 */
export function transactionClient(tx: PgQueryable): Client {
  return pgClient(tx, { savepoint: true });
}

/** One column of a kind's canonical rows and the typed field it holds. */
export interface FacadeColumn {
  /** The column's name. */
  column: string;
  /** The typed value's field. */
  field: string;
  /**
   * For a to-one relation, the target's key field: the field holds an
   * object whose key field is the column's value.
   */
  relationKey?: string;
  /**
   * True for a column a typed upsert writes: every column but the row id,
   * the version, the ref, the root, the tombstone and the audit columns,
   * which the engine and its adapter write.
   */
  write?: boolean;
}

/** How a facade reads and writes one member kind. */
export interface FacadeKind<T> {
  /** The kind's name in the descriptor. */
  kind: string;
  /** Every column of the kind's rows, with the field it holds. */
  columns: readonly FacadeColumn[];
  /** The type's generated parse<Type>FromJSON: the schema runtime's JSON to a typed value. */
  parse: (json: unknown) => T;
}

/** A generated facade's graph: its descriptor, schema epoch, snapshot interval and kinds. */
export interface FacadeGraph<Kinds> {
  descriptor: Descriptor;
  schemaEpoch: number;
  snapshotEvery: number;
  /** The history_actor_setting naming key the schema was generated with. */
  historyActorSetting: string;
  /**
   * The permission a write that names a time needs: a save's, a commit's or
   * a merge's options.at is held to the options.permissions passed with it.
   * Absent, no write takes a time.
   */
  importPermission?: string;
  /**
   * The graph's epoch steps, which a read of an older commit's tree passes
   * through (EngineOptions.epochs). Absent, there are none.
   */
  epochs?: readonly EpochStep[];
  kinds: { [K in keyof Kinds]: FacadeKind<Kinds[K]> };
}

/**
 * One kind's edits of a ref, applied by a graph's save: every kind's
 * upserts, then its deletes, then its unsets. upsert writes each value as
 * the ref's override of its entity, found by its entity key; a value without
 * one is a new entity, whose key the database generates. delete writes a
 * row that deletes each entity on the ref. unset removes the ref's own row
 * of each entity, so the ref reads the entity through its base again.
 */
export interface GraphEdits<T> {
  upsert?: readonly T[];
  delete?: readonly string[];
  unset?: readonly string[];
}

/** A graph's edits, per kind. */
export type TypedEdits<Kinds> = { [K in keyof Kinds]?: GraphEdits<Kinds[K]> };

/**
 * A tree of a graph: the live rows of each kind, typed, ordered by their
 * order column and then by entity key, with the core's hash of its content
 * and, for a composed ref, the problems compose found, such as a row whose
 * parent is absent.
 */
export type TypedTree<Kinds> = { [K in keyof Kinds]: Kinds[K][] } & {
  contentHash: string;
  findings: Finding[];
};

/**
 * One unit both sides of a merge changed differently. path names the unit
 * by the typed value's field, as an edit and a tree's row name it: a field
 * (/contentHash), an entry of a keyed or JSON Schema field
 * (/timings/bake), a group of fields the graph declares (/rating), or the
 * whole entity (""), for an edit against a delete and for two edits of a
 * kind that is one unit. base, ours and theirs are the unit's canonical
 * values as JSON text, absent where the unit is absent: a group's is the
 * object of its fields, and the whole entity's its row, each keyed by field
 * as a tree's row is, a to-one relation as the object that holds its key.
 * fields lists the fields of a group, or of an entity that is one unit,
 * that ours and theirs hold differently. The authors are each side's author
 * column.
 */
export interface TypedConflict<KindName extends string> {
  kind: KindName;
  entityKey: string;
  path: string;
  base?: string;
  ours?: string;
  theirs?: string;
  fields?: string[];
  oursAuthor?: string;
  theirsAuthor?: string;
}

/**
 * Settles the conflict at path of one entity: take the unit from one side,
 * or give its value as JSON text ("null" is a value). path is a conflict's:
 * it names the unit by field, and the column's name is read too. A group's
 * value is an object of each of the group's fields; the whole entity takes
 * a side.
 */
export type TypedResolution<KindName extends string> =
  | { kind: KindName; entityKey: string; path: string; take: Take; value?: undefined }
  | { kind: KindName; entityKey: string; path: string; value: string; take?: undefined };

/** One entity two commits differ on. row is the entity's canonical row in the later tree, as JSON text, absent for a DELETE. */
export interface TypedChange<KindName extends string, Operation extends string> {
  kind: KindName;
  entityKey: string;
  operation: Operation;
  row?: string;
}

/**
 * One commit that changed an entity, what it did to it (ADD, UPDATE or
 * DELETE), and the entity's row as of the commit, typed as a tree's row of
 * its kind is; absent for a DELETE, and for a row version history no longer
 * holds.
 */
export interface TypedEntityChange<Operation extends string, Row = unknown> {
  commit: Commit;
  operation: Operation;
  row?: Row;
}

/**
 * A saved ref at its new version and the rows save upserted, in edit order
 * per kind. arrange returns one too: the rows it gave a new order key, in
 * the order wanted.
 */
export interface TypedSaveResult<Kinds> {
  ref: Ref;
  saved: TypedTree<Kinds>;
}

/** A ref at its new version and the commit written, null when there was nothing to commit. */
export interface TypedCommitResult {
  ref: Ref;
  commit: Commit | null;
}

/**
 * The target of a merge, or the change set a rebase moved, and the commit
 * written. When conflicts is not empty nothing was written and ref is the
 * ref as it was.
 */
export interface TypedMergeResult<KindName extends string> {
  ref: Ref;
  commit: Commit | null;
  conflicts: TypedConflict<KindName>[];
}

/** A root's release pointer and the tree of the commit it names. */
export interface TypedReleased<Kinds> {
  release: Release;
  tree: TypedTree<Kinds>;
}

/**
 * Configure a maintenance pass. actor is who the pass writes as.
 * discardGrace is how long after a ref is discarded its member rows are
 * kept, in milliseconds (absent is DefaultDiscardGrace); a positive
 * abandonAfter discards every change set with no write for that many
 * milliseconds; pruneBatch caps how many history images of each kind a pass
 * prunes (absent is no cap). Set backfillSnapshots to repair missing snapshots.
 */
export type GraphSweepOptions = SweepOptions;

/** Configure a facade. */
export interface FacadeOptions {
  /** Who the facade's writes are recorded as: a UUID. A write without one fails with NoActorError. */
  actor?: string;
  /** How many commits a read walks before it fails with WalkCeilingError; absent is DefaultWalkCeiling. */
  walkCeiling?: number;
}

/**
 * Makes count order keys that sort strictly between before and after using
 * the given core loader.
 */
export async function orderKeysWith(
  loadCore: () => Promise<VersionGraph>,
  before: string | null | undefined,
  after: string | null | undefined,
  count: number,
): Promise<string[]> {
  return coreOrderKeys(await loadCore(), before, after, count);
}

/**
 * Shared implementation of VersionGraphFacade, parameterized on how the
 * wasm core is loaded so Node/Bun (facade.ts) and workerd (workerd-facade.ts)
 * share one implementation.
 */
export abstract class VersionGraphFacadeBase<
  Kinds extends { [K in keyof Kinds]: object },
  KindName extends string = string,
  Operation extends string = Change["operation"],
  Ordered extends keyof Kinds = keyof Kinds,
> {
  readonly #graph: FacadeGraph<Kinds>;
  readonly #client: Client;
  readonly #options: FacadeOptions;
  readonly #byKind: Map<string, [keyof Kinds, FacadeKind<unknown>]>;
  #engine: Promise<EngineBase> | undefined;

  constructor(graph: FacadeGraph<Kinds>, client: Client, options: FacadeOptions = {}) {
    this.#graph = graph;
    this.#client = client;
    this.#options = options;
    this.#byKind = new Map(
      (Object.keys(graph.kinds) as (keyof Kinds)[]).map((name) => {
        const kind = graph.kinds[name] as FacadeKind<unknown>;
        return [kind.kind, [name, kind]];
      }),
    );
  }

  /** Loads the shared wasm core for this runtime entry point. */
  protected abstract loadCore(): Promise<VersionGraph>;

  /** The options this facade was built with. */
  protected get options(): FacadeOptions {
    return this.#options;
  }

  /** The client this facade runs on. */
  protected get client(): Client {
    return this.#client;
  }

  #run(): Promise<EngineBase> {
    this.#engine ??= this.loadCore().then((c) => {
      const adapter = new PostgresAdapter(this.#graph.descriptor, {
        historyActorSetting: this.#graph.historyActorSetting,
      });
      const engine = new EngineBase(c, this.#graph.descriptor, adapter.storage(this.#client), {
        schemaEpoch: this.#graph.schemaEpoch,
        snapshotEvery: this.#graph.snapshotEvery,
        importPermission: this.#graph.importPermission,
        epochs: this.#graph.epochs,
      });
      return this.#options.walkCeiling !== undefined ? engine.withWalkCeiling(this.#options.walkCeiling) : engine;
    });
    return this.#engine;
  }

  get #actor(): string {
    return this.#options.actor ?? "";
  }

  /** Creates a primary line of root: a ref with no parent. */
  async createPrimary(root: string, name: string): Promise<Ref> {
    return (await this.#run()).createPrimary(this.#actor, root, name);
  }

  /**
   * Creates a change set of fromRef whose base is fromRef's head, or the
   * commit base names: a commit of fromRef's root, so a change set can
   * start at an older commit, and its merge is three-way against that
   * commit. A base that does not exist is NotFoundError, and another
   * root's RootMismatchError.
   */
  async branch(fromRef: string, name: string, base?: string | null): Promise<Ref> {
    return (await this.#run()).branch(this.#actor, fromRef, name, base);
  }

  /**
   * Applies edits to a change set at version: upserts, then deletes, then
   * unsets, kind by kind. It refuses a sealed ref, and a primary line with
   * PrimaryMergeOnlyError. options.at is the time of the rows it writes,
   * for an import of history made elsewhere: the graph must have an import
   * permission that options.permissions, the permissions the caller holds,
   * cover, else the save is ImportForbiddenError; a time that is not a
   * date-time with an offset, or is in the future, is InvalidTimeError.
   * Without it the rows are written at the database's clock.
   */
  async save(
    ref: string,
    version: number,
    edits: TypedEdits<Kinds>,
    options: SaveOptions = {},
  ): Promise<TypedSaveResult<Kinds>> {
    const canonical: Record<string, { upsert: string[]; delete: string[]; unset: string[] }> = {};
    for (const name of Object.keys(edits) as (keyof Kinds)[]) {
      const kindEdits = edits[name];
      if (kindEdits === undefined) {
        continue;
      }
      const kind = this.#graph.kinds[name] as FacadeKind<unknown>;
      if (kind === undefined) {
        throw new Error(`version graph: unknown kind ${String(name)}`);
      }
      const upsert = (kindEdits.upsert ?? []).map((value) => this.#row(kind, value));
      const del = [...(kindEdits.delete ?? [])];
      const unset = [...(kindEdits.unset ?? [])];
      if (upsert.length + del.length + unset.length > 0) {
        canonical[kind.kind] = { upsert, delete: del, unset };
      }
    }
    const saved = await (await this.#run()).save(this.#actor, ref, version, canonical, options);
    return { ref: saved.ref, saved: this.#tree({ tree: saved.saved, contentHash: "", findings: [] }) };
  }

  /**
   * Puts one parent's children of kind in the order keys gives, on a change
   * set at version (D137). keys are the entity keys of every live child of
   * parent in the ref's tree, in the order wanted; a parent that is absent,
   * null or empty is none, the rows of the kind that have no parent. The
   * longest run of children already in order keeps its order keys, and each
   * other child takes a new one between its neighbors', written as the
   * ref's row of it. It returns the ref at its new version and the rows
   * written, in the order wanted. The kind's order is a string key: another
   * kind is refused with the code order_not_a_key, and a list that is not
   * exactly the parent's live children with invalid_arrangement. It refuses
   * a sealed ref, and a primary line with PrimaryMergeOnlyError.
   */
  async arrange(
    ref: string,
    version: number,
    kind: Ordered & string,
    parent: string | null | undefined,
    keys: readonly string[],
  ): Promise<TypedSaveResult<Kinds>> {
    const member = this.#graph.kinds[kind] as FacadeKind<unknown> | undefined;
    if (member === undefined) {
      throw new Error(`version graph: unknown kind ${String(kind)}`);
    }
    const arranged = await (await this.#run()).arrange(this.#actor, ref, version, member.kind, parent, keys);
    return { ref: arranged.ref, saved: this.#tree({ tree: arranged.saved, contentHash: "", findings: [] }) };
  }

  /**
   * Makes count order keys that sort strictly between before and after, the
   * start and the end when absent, null or empty: evenly spread, each as
   * short as it can be. A value saved with one of them as its order reads
   * between the rows that hold the bounds, so an insert writes one row.
   * Bounds no key lies between are refused with the code no_order_key. It
   * reads and writes no database.
   */
  async orderKeys(before: string | null | undefined, after: string | null | undefined, count: number): Promise<string[]> {
    return orderKeysWith(() => this.loadCore(), before, after, count);
  }

  /**
   * Composes a change set at version, diffs it against its last commit (or
   * its base), writes a commit with a patch per changed entity and moves the
   * ref's head. It rejects with NothingToCommitError when nothing changed,
   * an InvalidTreeError when the composed tree breaks the graph's rules, and
   * PrimaryMergeOnlyError for a primary line. options.at is the commit's
   * time, held to options.permissions as a save's is, and InvalidTimeError
   * too when it is before the time of the ref's head, or of its base when
   * the ref has no commit of its own.
   */
  async commit(ref: string, version: number, options: CommitOptions = {}): Promise<TypedCommitResult> {
    return (await this.#run()).commit(this.#actor, ref, version, options);
  }

  /** Commits a change set at version when it has changes, and seals it: the ref then refuses writes. */
  async seal(ref: string, version: number): Promise<TypedCommitResult> {
    return (await this.#run()).seal(this.#actor, ref, version);
  }

  /**
   * Merges source's head into target at targetVersion, against source's
   * base. Without conflicts it writes the result onto target and commits it
   * in the same transaction, with options' message and tag. With conflicts
   * left after resolutions it returns them and writes nothing. It is the
   * only write a primary line takes. options.at is the time of the commit
   * and of the rows written onto target, held to options.permissions as a
   * save's is, and InvalidTimeError too when it is before the time of
   * target's head (or its base, with none) or of source's head.
   */
  async merge(
    source: string,
    target: string,
    targetVersion: number,
    resolutions: readonly TypedResolution<KindName>[] = [],
    options: CommitOptions = {},
  ): Promise<TypedMergeResult<KindName>> {
    const merged = await (await this.#run()).merge(
      this.#actor,
      source,
      target,
      targetVersion,
      resolutions.map((resolution) => this.#resolution(resolution)),
      options,
    );
    return this.#merged(merged);
  }

  /**
   * Moves a change set at version onto its parent's head: it merges the
   * parent's head into the change set against the change set's base, with
   * its composed tree, uncommitted work included, as ours. Without
   * conflicts it rewrites the change set's rows over the new base, moves its
   * base and commits on it after its previous head. With conflicts left
   * after resolutions it returns them and writes nothing. A primary line is
   * NoParentError.
   */
  async rebase(
    draft: string,
    version: number,
    resolutions: readonly TypedResolution<KindName>[] = [],
  ): Promise<TypedMergeResult<KindName>> {
    const rebased = await (await this.#run()).rebase(
      this.#actor,
      draft,
      version,
      resolutions.map((resolution) => this.#resolution(resolution)),
    );
    return this.#merged(rebased);
  }

  /**
   * Writes the rows that make a change set at version compose to the tree
   * of toCommit, and commits them. History is never rewritten. A primary
   * line is PrimaryMergeOnlyError: revert a change set of it and merge that.
   */
  async revert(ref: string, version: number, toCommit: string): Promise<TypedCommitResult> {
    return (await this.#run()).revert(this.#actor, ref, version, toCommit);
  }

  /**
   * Points root's release at commit, a tagged commit of root, fenced by the
   * pointer's version: 0 for the root's first release. It writes no member
   * rows, so a rollback is a release to an earlier tagged commit, and the
   * pointer's history is the release log. An untagged commit is
   * NotTaggedError. For each kind that keeps a released table it rewrites
   * the root's rows there in the same transaction: the entities this commit
   * adds or changes against the one released before, with this commit and
   * its sequence, less the ones it deletes; a first release, and a release
   * of the commit already released, write the whole tree.
   */
  async release(root: string, commit: string, version: number): Promise<Release> {
    return (await this.#run()).release(this.#actor, root, commit, version);
  }

  /** Reads root's release pointer and the tree of the commit it names: the released content. A root never released is NotFoundError. */
  async released(root: string): Promise<TypedReleased<Kinds>> {
    const released = await (await this.#run()).released(root);
    return { release: released.release, tree: this.#tree(released) };
  }

  /**
   * Reads a commit's tree: the nearest snapshot on its chain with each later
   * commit's patches laid over it, the nearest winning and a DELETE removing
   * the entity.
   */
  async materialize(commit: string): Promise<TypedTree<Kinds>> {
    return this.#tree(await (await this.#run()).materialize(commit));
  }

  /** Reads a ref's tree: its base commit's tree with the ref's own rows laid over it. */
  async compose(ref: string): Promise<TypedTree<Kinds>> {
    return this.#tree(await (await this.#run()).compose(ref));
  }

  /** Lists the entities the trees of two commits differ on. */
  async diff(from: string, to: string): Promise<TypedChange<KindName, Operation>[]> {
    const changes = await (await this.#run()).diff(from, to);
    return changes as unknown as TypedChange<KindName, Operation>[];
  }

  /** Lists the commits a ref wrote, newest first. */
  async history(ref: string): Promise<Commit[]> {
    return (await this.#run()).history(ref);
  }

  /**
   * Lists the commits of root's primary line that changed the entity key of
   * kind, newest first, each with what it did to the entity (ADD, UPDATE or
   * DELETE) and the entity's row as of the commit, typed as the commit's
   * tree holds it; a DELETE has none. It reads the line's commits, the
   * entity's patches among them and the row versions they pin, and no
   * tree. A root with no primary line, or an entity no commit changed,
   * lists nothing.
   */
  async entityHistory(
    root: string,
    kind: KindName,
    key: string,
  ): Promise<TypedEntityChange<Operation, Kinds[keyof Kinds]>[]> {
    const changes = await (await this.#run()).entityHistory(root, kind, key);
    const member = this.#byKind.get(kind)?.[1];
    return changes.map((change) => {
      const out = { commit: change.commit, operation: change.operation } as unknown as TypedEntityChange<
        Operation,
        Kinds[keyof Kinds]
      >;
      if (change.row !== undefined && member !== undefined) {
        out.row = this.#value(member, change.row) as Kinds[keyof Kinds];
      }
      return out;
    });
  }

  /** Soft-deletes a ref at version, which frees its name. */
  async discard(ref: string, version: number): Promise<void> {
    return (await this.#run()).discard(this.#actor, ref, version);
  }

  /**
   * Runs one maintenance pass of the graph in a transaction of its own, as
   * options.actor rather than the facade's actor, under the graph's sweep
   * lock; while another pass holds the lock it does nothing and reports
   * skipped. It discards change sets idle past options.abandonAfter, deletes
   * the member rows of refs discarded longer ago than options.discardGrace,
   * prunes each kind's history past its retention while keeping every pinned
   * row version. Set options.backfillSnapshots to scan commit history
   * and repair missing snapshots.
   */
  async sweep(options: GraphSweepOptions): Promise<SweepReport> {
    return (await this.#run()).sweep(options);
  }

  /**
   * Runs a sweep pass now and then once every intervalMs milliseconds until
   * signal aborts, and then rejects with the signal's reason. One replica
   * sweeps at a time: a pass that finds the sweep lock held is skipped.
   * onPass, when given, receives each pass's report or error; an error does
   * not stop the sweeper.
   */
  async runSweeper(
    intervalMs: number,
    options: GraphSweepOptions,
    onPass?: (report: SweepReport | null, err: unknown) => void,
    signal?: AbortSignal,
  ): Promise<never> {
    return (await this.#run()).runSweeper(intervalMs, options, onPass, signal);
  }

  /**
   * The canonical row of a typed value of kind, whose every written column
   * holds the schema runtime's JSON of its field. The engine writes the id,
   * root, ref, tombstone, version and audit columns, and a value without an
   * entity key makes a new entity.
   */
  #row(kind: FacadeKind<unknown>, value: unknown): string {
    if (value === null || typeof value !== "object") {
      throw new Error(`version graph: a ${kind.kind} upsert is an object`);
    }
    const fields = value as Record<string, unknown>;
    const values: Record<string, unknown> = {};
    for (const c of kind.columns) {
      if (c.write !== true) {
        continue;
      }
      let v = fields[c.field];
      if (c.relationKey !== undefined) {
        v = v === null || v === undefined ? null : (v as Record<string, unknown>)[c.relationKey];
      }
      // An unset field is null: an optional field left out, or an entity
      // key left out, which makes a new entity.
      values[c.column] = v ?? null;
    }
    const columns = (this.#graph.descriptor.kinds.find((k) => k.kind === kind.kind)?.columns ?? {}) as Record<string, string>;
    return canonicalRow(columns, JSON.stringify(values));
  }

  /** Types a tree of canonical rows the engine returned. */
  #tree(result: TreeResult): TypedTree<Kinds> {
    const out = { contentHash: result.contentHash, findings: result.findings } as Record<string, unknown>;
    for (const name of Object.keys(this.#graph.kinds)) {
      out[name] = [];
    }
    for (const [kindName, rows] of Object.entries(result.tree)) {
      const entry = this.#byKind.get(kindName);
      if (entry === undefined) {
        throw new Error(`version graph: the engine returned rows of an unknown kind ${kindName}`);
      }
      const [name, kind] = entry;
      out[name as string] = rows.map((row) => this.#value(kind, row));
    }
    return out as TypedTree<Kinds>;
  }

  /** The typed value of a canonical row of kind. */
  #value(kind: FacadeKind<unknown>, row: string): unknown {
    const columns = JSON.parse(row) as Record<string, unknown>;
    const fields: Record<string, unknown> = {};
    for (const c of kind.columns) {
      if (!Object.prototype.hasOwnProperty.call(columns, c.column)) {
        continue;
      }
      const v = columns[c.column];
      fields[c.field] = c.relationKey !== undefined && v !== null ? { [c.relationKey]: v } : v;
    }
    return kind.parse(fields);
  }

  /** A merge's or a rebase's result, its conflicts named by field. */
  #merged(merged: MergeResult): TypedMergeResult<KindName> {
    return { ref: merged.ref, commit: merged.commit, conflicts: merged.conflicts.map((conflict) => this.#conflict(conflict)) };
  }

  /**
   * A conflict the engine returned, named by field as a tree's row is: its
   * path's column, the columns it lists, and the members of a group's
   * value and of a whole entity's row. A unit under a column (a key of a
   * keyed column, say) keeps its own names.
   */
  #conflict(conflict: Conflict): TypedConflict<KindName> {
    const kind = this.#byKind.get(conflict.kind)?.[1];
    const out = { ...conflict, kind: conflict.kind as KindName } as TypedConflict<KindName> & { columns?: string[] };
    delete out.columns;
    if (kind === undefined) {
      return out;
    }
    const [token, rest] = splitPath(conflict.path);
    const column = kind.columns.find((c) => c.column === token);
    if (column !== undefined) {
      out.path = joinPath(column.field, rest);
    } else {
      // The whole entity (""), or a group: the value is an object of columns.
      for (const side of ["base", "ours", "theirs"] as const) {
        const value = conflict[side];
        if (value !== undefined) {
          out[side] = fieldsOf(kind, value);
        }
      }
    }
    if (conflict.columns !== undefined) {
      out.fields = conflict.columns.map((name) => kind.columns.find((c) => c.column === name)?.field ?? name);
    }
    return out;
  }

  /**
   * The resolution the engine takes for a typed one: its path's field as
   * the column it holds, and a group's value keyed by column. A path that
   * names a column already, as the engine's conflicts do, is kept.
   */
  #resolution(resolution: TypedResolution<KindName>): Resolution {
    const kind = this.#byKind.get(resolution.kind)?.[1];
    if (kind === undefined) {
      return resolution;
    }
    const [token, rest] = splitPath(resolution.path);
    const column = kind.columns.find((c) => c.field === token) ?? kind.columns.find((c) => c.column === token);
    if (column !== undefined) {
      return { ...resolution, path: joinPath(column.column, rest) };
    }
    if (resolution.value !== undefined && resolution.path !== "") {
      return { ...resolution, value: columnsOf(kind, resolution.value) };
    }
    return resolution;
  }
}

/** A unit path's first reference token, unescaped, and the rest of the path ("" for the whole entity). */
function splitPath(path: string): [string, string] {
  if (!path.startsWith("/")) {
    return ["", ""];
  }
  const end = path.indexOf("/", 1);
  const token = end < 0 ? path.slice(1) : path.slice(1, end);
  return [token.replaceAll("~1", "/").replaceAll("~0", "~"), end < 0 ? "" : path.slice(end)];
}

/** The unit path of a first reference token and the rest of a path. */
function joinPath(token: string, rest: string): string {
  return `/${token.replaceAll("~", "~0").replaceAll("/", "~1")}${rest}`;
}

/**
 * An object of a kind's columns, as JSON text, keyed by field as a tree's
 * row is: a to-one relation as the object that holds its key. Its numbers
 * keep their digits. Text that is not an object is returned as it is.
 */
function fieldsOf(kind: FacadeKind<unknown>, text: string): string {
  const value = parseJson(text);
  if (!isJsonObject(value)) {
    return text;
  }
  const out: JsonObject = new Map();
  for (const [name, member] of value) {
    const column = kind.columns.find((c) => c.column === name);
    if (column === undefined) {
      out.set(name, member);
    } else if (column.relationKey !== undefined && member !== null) {
      out.set(column.field, new Map<string, JsonValue>([[column.relationKey, member]]));
    } else {
      out.set(column.field, member);
    }
  }
  return stringifyJson(out);
}

/** fieldsOf's inverse: an object keyed by field, or by column already, as JSON text keyed by column. */
function columnsOf(kind: FacadeKind<unknown>, text: string): string {
  const value = parseJson(text);
  if (!isJsonObject(value)) {
    return text;
  }
  const out: JsonObject = new Map();
  for (const [name, member] of value) {
    const column = kind.columns.find((c) => c.field === name) ?? kind.columns.find((c) => c.column === name);
    if (column === undefined) {
      out.set(name, member);
    } else if (column.relationKey !== undefined && isJsonObject(member)) {
      out.set(column.column, member.get(column.relationKey) ?? null);
    } else {
      out.set(column.column, member);
    }
  }
  return stringifyJson(out);
}
