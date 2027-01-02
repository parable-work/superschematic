// Each runtime entry shares a lazily loaded core between its facades and
// its free orderKeys function. Failed loads can be retried.
import type { VersionGraph } from "./core.js";
import { orderKeysWith } from "./facade-core.js";

export function facadeWith(init: () => Promise<VersionGraph>) {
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
  async function orderKeys(
    before: string | null | undefined,
    after: string | null | undefined,
    count: number,
  ): Promise<string[]> {
    return orderKeysWith(core, before, after, count);
  }

  return { core, orderKeys };
}
