import { Identity } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { AutoGenerate, Relation, erasure, erasureRoot, key, queue, versioned } from "@superschematic/db";

// A receipt, which outlives the workspace it was for.
export abstract class Receipt {
  @key
  id: AutoGenerate<Identity.UUID>;

  workspace: Nullable<Relation<Workspace>>;
  total: number;
  payer: Nullable<string>;
}

// A workspace, whose erasure an operator approves.
@erasureRoot({
  approval: "required",
  settleDelaySeconds: 0,
  retentionExempt: [{ table: Receipt, anonymize: ["payer"] }]
})
export abstract class Workspace {
  @key
  id: AutoGenerate<Identity.UUID>;

  name: string;
}

// A project, whose history an erasure deletes with it.
@versioned
export abstract class Project {
  @key
  id: AutoGenerate<Identity.UUID>;

  workspace: Relation<Workspace>;
  name: string;
}

// A task, two hops from its workspace, whose key is not named id.
export abstract class Task {
  @key
  taskId: AutoGenerate<Identity.UUID>;

  project: Relation<Project>;
  title: string;
}

// A person, whose erasure needs no approval.
@erasureRoot({ approval: "owner-automatic", settleDelaySeconds: 0 })
export abstract class Person {
  @key
  id: AutoGenerate<Identity.UUID>;

  name: string;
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
