import { Identity } from "superscalar";
import { Nullable, Validate } from "@superschematic/schema";
import {
  Authenticated,
  HttpMethod,
  SortBy,
  auth,
  behaviorOperations,
  paginated,
  rest,
  source,
  tableOperation
} from "@superschematic/api";
import { Row, Sheet, Task, View } from "@schemas/fixture-ordered-db";

// A sheet as the API shows it.
@source(Sheet)
export abstract class SheetEntry {
  id: Identity.UUID;
  name: string;
}

// What a caller sets to add a sheet.
@source(Sheet)
export abstract class CreateSheetInput {
  name: Validate<string, { minLength: 1; maxLength: 80 }>;
}

// A row of a sheet as the API shows it. Its position is the table's: a
// list reads the rows in it, and a move changes it.
@source(Row)
export abstract class RowEntry {
  id: Identity.UUID;
  title: string;
}

// What a caller sets to add a row, which lands at the end of its sheet.
@source(Row)
export abstract class CreateRowInput {
  title: Validate<string, { minLength: 1; maxLength: 80 }>;
}

// A task as the API shows it, with the lane it is ordered in.
@source(Task)
export abstract class TaskEntry {
  id: Identity.UUID;
  title: Validate<string, { maxLength: 200 }>;
  lane: Nullable<string>;
}

// A view of the workspace as the API shows it.
@source(View)
export abstract class ViewEntry {
  id: Identity.UUID;
  name: string;
}

export class Sheets extends Authenticated {
  // A new sheet.
  @rest(HttpMethod.POST, "sheets")
  @tableOperation()
  createSheet(input: CreateSheetInput): SheetEntry {
    throw new Error("schema declaration only");
  }

  // A sheet's rows, a page at a time, in the order a person set (#1316):
  // the list names no sort, so it reads in the table's.
  @rest(HttpMethod.GET, "sheets/{sheetId}/rows")
  @paginated({ defaultLimit: 2, maxLimit: 50 })
  @tableOperation()
  listRows(sheetId: Identity.UUID): RowEntry[] {
    throw new Error("schema declaration only");
  }

  // A new row at the end of the sheet the path names.
  @rest(HttpMethod.POST, "sheets/{sheetId}/rows")
  @tableOperation()
  createRow(sheetId: Identity.UUID, input: CreateRowInput): RowEntry {
    throw new Error("schema declaration only");
  }

  // Every sheet's rows, sheet by sheet, each sheet's in the order set.
  @rest(HttpMethod.GET, "rows")
  @paginated({ defaultLimit: 2, maxLimit: 50 })
  @tableOperation()
  listAllRows(): RowEntry[] {
    throw new Error("schema declaration only");
  }

  // The tasks by title unless the caller sorts them: a list that declares
  // a sort has a default one, which is taken as given, so it never reads
  // in the table's order.
  @rest(HttpMethod.GET, "tasks")
  @paginated({ defaultLimit: 2, maxLimit: 50, defaultSort: "title" })
  @tableOperation()
  listTasks(sort: SortBy<TaskEntry, ["title"]>): TaskEntry[] {
    throw new Error("schema declaration only");
  }

  // The tasks lane by lane, each lane's in the order a person set and the
  // tasks of no lane last.
  @rest(HttpMethod.GET, "board")
  @paginated({ defaultLimit: 2, maxLimit: 50 })
  @tableOperation()
  listBoard(): TaskEntry[] {
    throw new Error("schema declaration only");
  }

  // The views in their one order.
  @rest(HttpMethod.GET, "views")
  @paginated({ defaultLimit: 2, maxLimit: 50 })
  @tableOperation()
  listViews(): ViewEntry[] {
    throw new Error("schema declaration only");
  }
}

// A row's moves for any signed-in caller (#1316): moveBefore, moveAfter,
// moveToStart and moveToEnd at row/{id}/rank/..., and arrange on the table.
@behaviorOperations(Row)
@auth
export abstract class RowActions {}

// A task's moves within its lane.
@behaviorOperations(Task)
@auth
export abstract class TaskActions {}

// A view's moves.
@behaviorOperations(View)
@auth
export abstract class ViewActions {}
