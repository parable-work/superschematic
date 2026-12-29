import { Identity } from "superscalar";
import { AutoGenerate, HasMany, Ordered, Relation, key } from "@superschematic/db";

// A sheet of rows a person arranges.
export abstract class Sheet {
  @key
  id: AutoGenerate<Identity.UUID>;
  name: string;

  // The sheet's rows: a read that includes a few of each sheet's takes
  // them from the start of the order set.
  rows: HasMany<Row>;
}

// A row of a sheet, in the order a person sets (#1316): each sheet's rows
// are ordered among themselves on rank, an order key with a key between
// any two, so a move writes the one row. A create puts its row at the end
// of its sheet, and a row that changes sheet goes to the end of the one it
// joins.
export abstract class Row {
  @key
  id: AutoGenerate<Identity.UUID>;
  sheet: Relation<Sheet>;
  title: string;
  rank: Ordered<{ within: "sheet" }>;
}

// A view of the workspace, all of them in one order. The behaviors' code
// makes its key, a version 7 UUID.
export abstract class View {
  @key
  id: AutoGenerate<Identity.UUID, { version: 7 }>;
  name: string;
  rank: Ordered;
}

// A task in a lane a person names, or in none yet: each lane's tasks are
// ordered among themselves, and so are the tasks of no lane, a group of
// their own that reads after every lane's.
export abstract class Task {
  @key
  id: AutoGenerate<Identity.UUID, { version: 7 }>;
  title: string;
  lane?: string;
  rank: Ordered<{ within: "lane" }>;
}
