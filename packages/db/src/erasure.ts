/*
Cross-store erasure (#926): declarative, crash-resumable staged deletion across
SQL tables, history images, buckets, search indexes, and memory stores, with
serving-write leases to prevent in-flight write races.
*/

/** How an erasure request's frozen inventory is approved. */
export type ErasureApproval = "required" | "owner-automatic";

/** A class constructor representing a schema table. */
export type ErasureTableClass<T = unknown> = abstract new (...args: never[]) => T;

/**
 * One entry in @erasureRoot's retentionExempt list: a class whose rows are
 * retained instead of purged, or an object naming the class and the optional
 * fields anonymized (set to null) alongside clearing the link to the root.
 */
export type ErasureRetentionEntry<T = unknown> =
  | ErasureTableClass<T>
  | {
      readonly table: ErasureTableClass<T>;
      readonly anonymize?: readonly (keyof T & string)[];
    };

/** The options of @erasureRoot. */
export type ErasureRootOptions = {
  /**
   * Approval mode for frozen inventories: "required" waits for operator
   * approval bound to inventoryDigest; "owner-automatic" auto-approves once
   * the inventory is frozen. Defaults to "required".
   */
  readonly approval?: ErasureApproval;
  /**
   * Verification settle window in seconds (0 to 86400) before final zero-check
   * after purge completes. Defaults to 30.
   */
  readonly settleDelaySeconds?: number;
  /**
   * Reachable tables whose rows are retained and anonymized rather than purged.
   * Any reachable retention-bound table (such as @accessLog or @auditChain)
   * must be listed here or the build fails.
   */
  readonly retentionExempt?: readonly ErasureRetentionEntry<any>[];
};

/**
 * Marks a DB table as a cross-store erasure root (#926). The compiler derives
 * the deterministic leaf-to-root ErasureGraph of every table, attachment,
 * history image, version graph, search index, and queue reachable from this
 * root.
 *
 * ```ts
 * @erasureRoot({
 *   approval: "required",
 *   settleDelaySeconds: 30,
 *   retentionExempt: [AccessEntry],
 * })
 * export abstract class Workspace { ... }
 * ```
 */
export function erasureRoot(_options?: ErasureRootOptions): ClassDecorator {
  return () => {};
}

/** The four auto-filled tables of the erasure pipeline. */
export type ErasurePart = "requests" | "manifests" | "servingLeases" | "work";

/**
 * Marks a DB class as one of the erasure pipeline's orchestration tables
 * (#926), whose fields and indexes the loader fills automatically:
 * - "requests": durable staged requests with one-active-request-per-root index
 * - "manifests": chunked frozen inventories with SHA-256 digests
 * - "servingLeases": heartbeated ServingWriteGuard leases
 * - "work": @queue table driving the resumable staged executor
 *
 * ```ts
 * @erasure("requests") export abstract class ErasureRequest {}
 * @erasure("manifests") export abstract class ErasureManifestChunk {}
 * @erasure("servingLeases") export abstract class ServingWriteLease {}
 * @queue() @erasure("work") export abstract class ErasureWork {}
 * ```
 */
export function erasure(_part: ErasurePart): ClassDecorator {
  return () => {};
}
