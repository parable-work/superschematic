import { Identity, Temporal } from "superscalar";
import { Nullable, Validate } from "@superschematic/schema";
import {
  Authenticated,
  FilterBy,
  HttpMethod,
  SortBy,
  auth,
  behaviorOperations,
  idempotent,
  paginated,
  requirePermission,
  rest,
  source,
  tableOperation
} from "@superschematic/api";
import { Board, Label, Remark, Task } from "@schemas/fixture-batch-op-db";

// A board.
@source(Board)
export abstract class BoardView {
  id: Identity.UUID;
  name: string;
}

// What a caller sets to make a board.
@source(Board)
export abstract class CreateBoardInput {
  name: string;
}

// A task as its readers see it.
@source(Task)
export abstract class TaskView {
  id: Identity.UUID;
  boardId: Identity.UUID;
  title: string;
  note: Nullable<string>;
  priority: number;
  status: string;
  createdAt: Temporal.DateTime;
}

// What a caller sets to add a task to the board the path names, and whom
// it shares it with.
@source(Task)
export abstract class CreateTaskInput {
  title: Validate<string, { minLength: 1; maxLength: 40 }>;
  priority: Nullable<number>;
  audience: Nullable<string>;
  audienceEveryone: Nullable<string>;
  audienceNamed: Nullable<Identity.UUID[]>;
  audienceEdit: Nullable<Identity.UUID[]>;
}

// What a caller may change of a task.
@source(Task)
export abstract class UpdateTaskInput {
  title: Nullable<Validate<string, { minLength: 1; maxLength: 40 }>>;
  note: Nullable<string>;
  priority: Nullable<number>;
}

// A remark as its readers see it.
@source(Remark)
export abstract class RemarkView {
  id: Identity.UUID;
  body: string;
}

// What a caller sets to make a remark.
@source(Remark)
export abstract class CreateRemarkInput {
  body: string;
}

// A label as its readers see it.
@source(Label)
export abstract class LabelView {
  code: Identity.Slug;
  title: string;
}

// What a caller sets to make a label.
@source(Label)
export abstract class CreateLabelInput {
  code: Identity.Slug;
  title: string;
}

// What a caller may change of a label.
@source(Label)
export abstract class UpdateLabelInput {
  title: Nullable<string>;
}

export class Boards extends Authenticated {
  // A new board.
  @rest(HttpMethod.POST, "boards")
  @tableOperation()
  createBoard(input: CreateBoardInput): BoardView {
    throw new Error("schema declaration only");
  }
}

export class Labels extends Authenticated {
  // A new label.
  @rest(HttpMethod.POST, "labels")
  @tableOperation()
  createLabel(input: CreateLabelInput): LabelView {
    throw new Error("schema declaration only");
  }

  // One label.
  @rest(HttpMethod.GET, "labels/{code}")
  @tableOperation()
  getLabel(code: Identity.Slug): LabelView {
    throw new Error("schema declaration only");
  }

  // Changes a label, or up to a hundred of them.
  @rest(HttpMethod.PATCH, "labels/{code}")
  @tableOperation({ batch: true })
  updateLabel(code: Identity.Slug, input: UpdateLabelInput): LabelView {
    throw new Error("schema declaration only");
  }
}

export class Remarks extends Authenticated {
  // A new remark.
  @rest(HttpMethod.POST, "remarks")
  @tableOperation()
  createRemark(input: CreateRemarkInput): RemarkView {
    throw new Error("schema declaration only");
  }
}

export class Tasks extends Authenticated {
  // The tasks of a board its caller may read, a page at a time, and every
  // one of them as a stream.
  @rest(HttpMethod.GET, "boards/{boardId}/tasks")
  @requirePermission(["tasks.read"])
  @paginated({ defaultLimit: 2, maxLimit: 3, defaultSort: "createdAt" })
  @tableOperation({ export: true })
  listTasks(
    boardId: Identity.UUID,
    sort: SortBy<TaskView, ["createdAt", "priority", "title"]>,
    filter: FilterBy<TaskView, ["priority", "title"]>
  ): TaskView[] {
    throw new Error("schema declaration only");
  }

  // One task.
  @rest(HttpMethod.GET, "tasks/{id}")
  @requirePermission(["tasks.read"])
  @tableOperation()
  getTask(id: Identity.UUID): TaskView {
    throw new Error("schema declaration only");
  }

  // A new task of the board the path names.
  @rest(HttpMethod.POST, "boards/{boardId}/tasks")
  @requirePermission(["tasks.write"])
  @tableOperation()
  createTask(boardId: Identity.UUID, input: CreateTaskInput): TaskView {
    throw new Error("schema declaration only");
  }

  // Changes a task, or up to four of them.
  @rest(HttpMethod.PATCH, "tasks/{id}")
  @requirePermission(["tasks.write"])
  @idempotent()
  @tableOperation({ batch: { max: 4 } })
  updateTask(id: Identity.UUID, input: UpdateTaskInput): TaskView {
    throw new Error("schema declaration only");
  }

  // Changes a task the caller made, or up to a hundred of them.
  @rest(HttpMethod.PATCH, "mine/tasks/{id}")
  @tableOperation({ by: ["createdBy"], batch: true })
  updateOwnTask(id: Identity.UUID, input: UpdateTaskInput): TaskView {
    throw new Error("schema declaration only");
  }

  // Deletes a task of the board the path names, or up to a hundred of them.
  @rest(HttpMethod.DELETE, "boards/{boardId}/tasks/{id}")
  @requirePermission(["tasks.write"])
  @tableOperation({ batch: true })
  deleteTask(boardId: Identity.UUID, id: Identity.UUID): TaskView {
    throw new Error("schema declaration only");
  }
}

// A task's status, for any signed-in caller who may edit the task. Up to
// three tasks move at once.
@behaviorOperations(Task, { batch: { "status.transition": { max: 3 } } })
@auth
export abstract class TaskActions {}

// The moderation of remarks, for any signed-in caller: who may remove one
// is the core's to check. Up to a hundred are reported at once.
@behaviorOperations(Remark, { batch: { "moderation.report": true } })
@auth
export abstract class RemarkActions {}
