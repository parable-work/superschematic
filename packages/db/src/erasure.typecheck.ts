import { erasure, erasureRoot, key, queue } from "./index";

abstract class AuditRow {
  @key id!: string;
  actorNote?: string;
}

@erasureRoot({
  approval: "required",
  settleDelaySeconds: 30,
  retentionExempt: [AuditRow, { table: AuditRow, anonymize: ["actorNote"] }],
})
export abstract class Workspace {
  @key id!: string;
}

@erasureRoot({ approval: "owner-automatic", settleDelaySeconds: 0 })
export abstract class Account {
  @key id!: string;
}

@erasureRoot()
export abstract class DefaultRoot {
  @key id!: string;
}

@erasure("requests")
export abstract class ErasureRequest {}

@erasure("manifests")
export abstract class ErasureManifestChunk {}

@erasure("servingLeases")
export abstract class ServingWriteLease {}

@queue()
@erasure("work")
export abstract class ErasureWork {}
