import { Identity, Temporal } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { AutoGenerate, Comments, Relation, Workflow, audience, graphMember, key, versionGraph, versioned } from "@superschematic/db";

// A document, which holds a conversation: a message's ref block may name an
// item or a stage of a plan by its entity key (#1037).
export abstract class Doc implements Comments<Doc, {}> {
  @key
  id: AutoGenerate<Identity.UUID>;
  title: string;
}

// A plan: the root of a version graph, its owner's alone unless it says
// otherwise, and soft-deletable.
@audience<Plan>({ owner: "owner", default: "private" })
@versionGraph({ schemaEpoch: 1 })
export abstract class Plan {
  @key
  id: AutoGenerate<Identity.UUID>;
  title: string;
  owner: Identity.UUID;
  createdAt: Temporal.DateTime;
  createdBy: Identity.UUID;
  deletedAt: Nullable<Temporal.DateTime>;
  deletedBy: Nullable<Identity.UUID>;
}

// An item of a plan.
@versioned
@graphMember({ graph: Plan })
export abstract class Item {
  @key
  id: AutoGenerate<Identity.UUID>;
  plan: Relation<Plan>;
  name: string;
}

// A stage of a plan, whose status is a Workflow: a member the behaviors'
// layout holds as a table too.
@versioned
@graphMember({ graph: Plan })
export abstract class Stage {
  @key
  id: AutoGenerate<Identity.UUID>;
  plan: Relation<Plan>;
  name: string;
  status: Workflow<{ states: ["open", "done"]; initial: "open"; transitions: [{ from: "open"; to: "done" }] }>;
}
