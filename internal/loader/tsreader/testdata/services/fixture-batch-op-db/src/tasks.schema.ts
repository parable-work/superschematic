import { Identity, Temporal } from "superscalar";
import { Default, Nullable, Validate } from "@superschematic/schema";
import { AutoGenerate, IdempotencyKeys, Relation, Workflow, audience, key } from "@superschematic/db";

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

// The keys of the API's @idempotent operations.
export abstract class IdempotencyKey implements IdempotencyKeys {}
