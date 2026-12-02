// Cloudflare Workers (workerd) entry for @superschematic/versiongraph/facade.

import type { Change } from "./engine-core.js";
import { orderKeysWith, VersionGraphFacadeBase } from "./facade-core.js";
import { init, type VersionGraph } from "./workerd.js";

export * from "./facade-core.js";

let sharedCore: Promise<VersionGraph> | undefined;

/** The wasm core every facade runs on under workerd, instantiated once. */
function core(): Promise<VersionGraph> {
  sharedCore ??= init().catch((err: unknown) => {
    sharedCore = undefined;
    throw err;
  });
  return sharedCore;
}

/**
 * Makes count order keys that sort strictly between before and after, using
 * the statically imported wasm module shipped beside the Worker bundle.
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
 * adapter under Cloudflare Workers (workerd).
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
