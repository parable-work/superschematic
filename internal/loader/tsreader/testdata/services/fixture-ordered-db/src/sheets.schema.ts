import { Identity } from "superscalar";
import { AutoGenerate, Ordered, Relation, key } from "@superschematic/db";

// A sheet of rows a person arranges.
export abstract class Sheet {
  @key
  id: AutoGenerate<Identity.UUID>;
  name: string;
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

// A view of the workspace, all of them in one order.
export abstract class View {
  @key
  id: AutoGenerate<Identity.UUID>;
  name: string;
  rank: Ordered;
}
