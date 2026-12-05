// Type-level checks for dual-form @publicRoute (#923). Checked by
// `bun run typecheck` (tsconfig.test.json) and never executed.
import { publicRoute } from "@superschematic/api";
import type { PublicRouteOptions } from "@superschematic/api";

@publicRoute
export abstract class BarePublicSet {}

@publicRoute()
export abstract class EmptyCallPublicSet {}

@publicRoute({ allowTenantGlobalDb: true })
export abstract class GlobalDbPublicSet {}

@publicRoute({ allowTenantGlobalDb: false })
export class ConcretePublicSet {
  @publicRoute
  bareMethod(): void {}

  @publicRoute()
  emptyCallMethod(): void {}

  @publicRoute({ allowTenantGlobalDb: true })
  globalDbMethod(): void {}

  @publicRoute({ allowTenantGlobalDb: false })
  nonGlobalDbMethod(): void {}

  // @ts-expect-error allowTenantGlobalDb must be a boolean
  @publicRoute({ allowTenantGlobalDb: "yes" })
  badTypeMethod(): void {}

  // @ts-expect-error unknown option key
  @publicRoute({ unknownOption: true })
  unknownOptionMethod(): void {}
}

// @ts-expect-error unknown option key on class
@publicRoute({ badKey: true })
export abstract class BadClassOption {}

const opts: PublicRouteOptions = { allowTenantGlobalDb: true };
const emptyOpts: PublicRouteOptions = {};
void opts;
void emptyOpts;
