// Cloudflare Workers (workerd) entry for @superschematic/versiongraph/facade.

import type { Change } from "./engine-core.js";
import { VersionGraphFacadeBase } from "./facade-core.js";
import { facadeWith } from "./facade-entry.js";
import { init, type VersionGraph } from "./workerd.js";

export * from "./facade-core.js";
const { core, orderKeys } = facadeWith(init);
export { orderKeys };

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
