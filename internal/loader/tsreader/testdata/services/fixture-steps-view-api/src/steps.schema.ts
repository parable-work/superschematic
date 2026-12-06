import { Generic, Identity } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { Authenticated, HttpMethod, auth, behaviorOperations, computed, paginated, rest, source, tableOperation } from "@superschematic/api";
import { Batch, Step } from "@schemas/fixture-steps-db";

// A batch as the API shows it, with its progress: its Rollups' values,
// which the behaviors' core counts at each read from the steps that point
// at the batch and the caller reads (#812). No column holds it.
@source(Batch)
export abstract class BatchView {
  id: Identity.UUID;
  title: string;
  status: string;
  @computed("rollups.values")
  progress: Generic.JSON;
}

// What a caller sets to start a batch.
@source(Batch)
export abstract class CreateBatchInput {
  title: string;
}

// A step as the API shows it, with whether a blocker holds it up: its
// Dependencies' blocked, computed at each read.
@source(Step)
export abstract class StepView {
  id: Identity.UUID;
  batchId: Identity.UUID;
  title: string;
  estimate: Nullable<Generic.Int64>;
  status: string;
  @computed("dependencies.blocked")
  blocked: boolean;
}

// What a caller sets to add a step to the batch the path names.
@source(Step)
export abstract class CreateStepInput {
  title: string;
  estimate: Nullable<Generic.Int64>;
}

export class Batches extends Authenticated {
  // The batches, a page at a time, each with its progress: the list reads
  // each row's through the behaviors' core.
  @rest(HttpMethod.GET, "batches")
  @paginated()
  @tableOperation()
  listBatches(): BatchView[] {
    throw new Error("schema declaration only");
  }

  // One batch, with its progress.
  @rest(HttpMethod.GET, "batches/{id}")
  @tableOperation()
  getBatch(id: Identity.UUID): BatchView {
    throw new Error("schema declaration only");
  }

  // A new batch, which no step points at yet.
  @rest(HttpMethod.POST, "batches")
  @tableOperation()
  createBatch(input: CreateBatchInput): BatchView {
    throw new Error("schema declaration only");
  }

  // Deletes a batch and answers it as it was, its progress among it.
  @rest(HttpMethod.DELETE, "batches/{id}")
  @tableOperation()
  deleteBatch(id: Identity.UUID): BatchView {
    throw new Error("schema declaration only");
  }
}

export class Steps extends Authenticated {
  // A new step of the batch the path names.
  @rest(HttpMethod.POST, "batches/{batchId}/steps")
  @tableOperation()
  createStep(batchId: Identity.UUID, input: CreateStepInput): StepView {
    throw new Error("schema declaration only");
  }

  // One step, with whether it is blocked.
  @rest(HttpMethod.GET, "steps/{id}")
  @tableOperation()
  getStep(id: Identity.UUID): StepView {
    throw new Error("schema declaration only");
  }
}

// A batch's behavior operations, for any signed-in caller: its status
// Workflow's transition, and the view of its rollups, the values a
// @behaviorOperations set serves for a use that computes them at a read
// (#1008), the ones BatchView's progress holds.
@behaviorOperations(Batch)
@auth
export abstract class BatchActions {}
