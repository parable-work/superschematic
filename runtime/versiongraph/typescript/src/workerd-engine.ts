// Cloudflare Workers (workerd) entry for @superschematic/versiongraph/engine.

import type { Descriptor } from "./contract.js";
import {
  EngineBase,
  type Change,
  type CommitOptions,
  type CommitResult,
  type Edits,
  type EngineOptions,
  type EntityChange,
  type MergeResult,
  type ReleasedResult,
  type Resolution,
  type SaveOptions,
  type SaveResult,
  type SweepOptions,
  type SweepReport,
  type TreeResult,
} from "./engine-core.js";
import type { Commit, Ref, Release, Storage } from "./storage.js";
import { init, type VersionGraph } from "./workerd.js";

export * from "./engine-core.js";

/** Runs one graph's operations over asynchronous storage. */
export class Engine {
  readonly #inner: EngineBase;

  /**
   * Returns the engine of the graph descriptor describes (version 3, as
   * JSON text or an object), over storage. Without options.core it
   * instantiates the statically imported wasm module shipped beside the
   * Worker bundle.
   */
  static async create(descriptor: string | Descriptor, storage: Storage, options: EngineOptions = {}): Promise<Engine> {
    const core = options.core ?? (await init());
    return new Engine(core, descriptor, storage, options);
  }

  /** Engine.create with a core already instantiated. */
  constructor(core: VersionGraph, descriptor: string | Descriptor, storage: Storage, options: EngineOptions = {}) {
    this.#inner = core instanceof EngineBase ? core : new EngineBase(core, descriptor, storage, options);
  }

  static #from(inner: EngineBase): Engine {
    return new Engine(inner as unknown as VersionGraph, undefined as never, undefined as never);
  }

  /** A copy of this engine over storage. */
  withStorage(storage: Storage): Engine {
    return Engine.#from(this.#inner.withStorage(storage));
  }

  /**
   * A copy of this engine that walks at most n commits to read a commit's
   * tree, and fails with WalkCeilingError past them. n <= 0 is
   * DefaultWalkCeiling.
   */
  withWalkCeiling(n: number): Engine {
    return Engine.#from(this.#inner.withWalkCeiling(n));
  }

  createPrimary(actor: string, root: string, name: string): Promise<Ref> {
    return this.#inner.createPrimary(actor, root, name);
  }
  branch(actor: string, fromRef: string, name: string, base?: string | null): Promise<Ref> {
    return this.#inner.branch(actor, fromRef, name, base);
  }
  save(actor: string, ref: string, version: number, edits: Edits, options?: SaveOptions): Promise<SaveResult> {
    return this.#inner.save(actor, ref, version, edits, options);
  }
  arrange(
    actor: string,
    ref: string,
    version: number,
    kind: string,
    parent: string | null | undefined,
    keys: readonly string[],
  ): Promise<SaveResult> {
    return this.#inner.arrange(actor, ref, version, kind, parent, keys);
  }
  commit(actor: string, ref: string, version: number, options?: CommitOptions): Promise<CommitResult> {
    return this.#inner.commit(actor, ref, version, options);
  }
  seal(actor: string, ref: string, version: number): Promise<CommitResult> {
    return this.#inner.seal(actor, ref, version);
  }
  merge(
    actor: string,
    source: string,
    target: string,
    targetVersion: number,
    resolutions?: readonly Resolution[],
    options?: CommitOptions,
  ): Promise<MergeResult> {
    return this.#inner.merge(actor, source, target, targetVersion, resolutions, options);
  }
  rebase(actor: string, draft: string, version: number, resolutions?: readonly Resolution[]): Promise<MergeResult> {
    return this.#inner.rebase(actor, draft, version, resolutions);
  }
  revert(actor: string, ref: string, version: number, toCommit: string): Promise<CommitResult> {
    return this.#inner.revert(actor, ref, version, toCommit);
  }
  release(actor: string, root: string, commit: string, version: number): Promise<Release> {
    return this.#inner.release(actor, root, commit, version);
  }
  released(root: string): Promise<ReleasedResult> {
    return this.#inner.released(root);
  }
  materialize(commit: string): Promise<TreeResult> {
    return this.#inner.materialize(commit);
  }
  compose(ref: string): Promise<TreeResult> {
    return this.#inner.compose(ref);
  }
  diff(from: string, to: string): Promise<Change[]> {
    return this.#inner.diff(from, to);
  }
  history(ref: string): Promise<Commit[]> {
    return this.#inner.history(ref);
  }
  entityHistory(root: string, kind: string, key: string): Promise<EntityChange[]> {
    return this.#inner.entityHistory(root, kind, key);
  }
  discard(actor: string, ref: string, version: number): Promise<void> {
    return this.#inner.discard(actor, ref, version);
  }
  sweep(options: SweepOptions): Promise<SweepReport> {
    return this.#inner.sweep(options);
  }
  runSweeper(
    intervalMs: number,
    options: SweepOptions,
    onPass?: (report: SweepReport | null, err: unknown) => void,
    signal?: AbortSignal,
  ): Promise<never> {
    return this.#inner.runSweeper(intervalMs, options, onPass, signal);
  }
}
