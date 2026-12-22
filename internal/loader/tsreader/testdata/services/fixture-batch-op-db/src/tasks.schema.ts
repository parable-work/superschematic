import { Identity, Temporal } from "superscalar";
import { Default, Nullable, Validate } from "@superschematic/schema";
import { AutoGenerate, IdempotencyKeys, Moderation, Relation, Workflow, audience, key } from "@superschematic/db";

// A board, which holds tasks.
export abstract class Board {
  @key
  id: AutoGenerate<Identity.UUID>;
  name: string;
}

// A task of a board. Those its @audience names read it, and those its
// audienceEdit lists change it too. Its status is its Workflow's: an open
// task is done once.
@audience<Task>({ default: "everyone", levels: ["read", "edit"] })
export abstract class Task {
  @key
  id: AutoGenerate<Identity.UUID>;
  board: Relation<Board, { onDelete: "RESTRICT" }>;
  title: Validate<string, { minLength: 1; maxLength: 40 }>;
  note: Nullable<string>;
  priority: Default<number, 0>;
  status: Workflow<{
    states: ["open", "done", "dropped"];
    transitions: [{ from: "open"; to: "done" }, { from: "open"; to: "dropped" }];
  }>;
  createdBy: Identity.UUID;
  createdAt: Temporal.DateTime;
  updatedAt: Temporal.DateTime;
}

// A remark, which a caller may report. Each report leaves an event in the
// table's queue, for a worker to take.
export abstract class Remark
  implements Moderation<Remark, { reasons: ["spam"]; moderatorPermission: "remarks.moderate"; tombstoneField: "body"; authorField: "createdBy" }>
{
  @key
  id: AutoGenerate<Identity.UUID>;
  body: string;
  createdBy: Identity.UUID;
}

// A label, whose key is the code that names it, and no UUID.
export abstract class Label {
  @key
  code: Identity.Slug;
  title: string;
}

// The keys of the API's @idempotent operations.
export abstract class IdempotencyKey implements IdempotencyKeys {}
