// Node/Bun/browser entry for @superschematic/versiongraph/facade.

import type { Change } from "./engine-core.js";
import { orderKeysWith, VersionGraphFacadeBase } from "./facade-core.js";
import { init, type VersionGraph } from "./index.js";

export * from "./facade-core.js";

let sharedCore: Promise<VersionGraph> | undefined;

/** The wasm core every facade runs on, instantiated once. */
function core(): Promise<VersionGraph> {
  sharedCore ??= init().catch((err: unknown) => {
    sharedCore = undefined;
    throw err;
  });
  return sharedCore;
}

/**
 * Makes count order keys that sort strictly between before and after, the
 * start and the end when absent, null or empty: evenly spread, each as
 * short as it can be (D137). A value saved with one of them as its order
 * reads between the rows that hold the bounds. The core makes them, so
 * every language makes the same keys, and refuses bounds no key lies
 * between with no_order_key. It reads and writes no database.
 */
export async function orderKeys(
  before: string | null | undefined,
  after: string | null | undefined,
  count: number,
): Promise<string[]> {
  return orderKeysWith(core, before, after, count);
}

/**
 * A version graph's typed operations over the engine and the Postgres
 * adapter.
 */
export class VersionGraphFacade<
  Kinds extends { [K in keyof Kinds]: object },
  KindName extends string = string,
  Operation extends string = Change["operation"],
  Ordered extends keyof Kinds = keyof Kinds,
> extends VersionGraphFacadeBase<Kinds, KindName, Operation, Ordered> {
  protected loadCore(): Promise<VersionGraph> {
    return core();
  }
}
