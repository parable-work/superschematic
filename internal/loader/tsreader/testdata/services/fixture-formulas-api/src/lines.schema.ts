import { Identity } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { HttpMethod, auth, behaviorOperations, rest, source, tableOperation } from "@superschematic/api";
import { Line } from "@schemas/fixture-formulas-db";

// A line as its table holds it, its computed fields among them.
@source(Line)
export abstract class LineView {
  id: Identity.UUID;
  label: string;
  quantity: number;
  unitPrice: number;
  taxRate: Nullable<number>;
  subtotal: Nullable<number>;
  total: Nullable<number>;
  halved: Nullable<number>;
  discount: Nullable<number>;
}

// What a caller sets to make a line: its inputs, and none of what its
// formulas compute.
@source(Line)
export abstract class CreateLineInput {
  label: string;
  quantity: number;
  unitPrice: number;
  taxRate: Nullable<number>;
}

// What a caller may change of a line: each member left out leaves its
// column as it is. halved is overridable, so a caller may write it over
// its source.
@source(Line)
export abstract class UpdateLineInput {
  label: Nullable<string>;
  quantity: Nullable<number>;
  unitPrice: Nullable<number>;
  halved: Nullable<number>;
}

// A line's Formulas operations, run through the behaviors' core (#1314):
// pending and settle, which the implementation settles discount with, and
// recompute, which gives an overridden field back to its source.
@behaviorOperations(Line)
@auth
export abstract class LineActions {}

export class Lines {
  // A new line, written through the repositories (D106): the answer holds
  // the values its sources compute.
  @auth
  @rest(HttpMethod.POST, "lines")
  @tableOperation()
  createLine(input: CreateLineInput): LineView {
    throw new Error("schema declaration only");
  }

  // One line.
  @auth
  @rest(HttpMethod.GET, "lines/{id}")
  @tableOperation()
  getLine(id: Identity.UUID): LineView {
    throw new Error("schema declaration only");
  }

  // Changes the members the body sets, and answers the line with its
  // sources computed again.
  @auth
  @rest(HttpMethod.PATCH, "lines/{id}")
  @tableOperation()
  updateLine(id: Identity.UUID, input: UpdateLineInput): LineView {
    throw new Error("schema declaration only");
  }
}
