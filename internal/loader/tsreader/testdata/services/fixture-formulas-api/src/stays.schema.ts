import { Finance, Identity, Temporal } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { HttpMethod, auth, rest, source, tableOperation } from "@superschematic/api";
import { Stay, StayGuest } from "@schemas/fixture-formulas-db";

// A stay as its table holds it, its computed fields among them.
@source(Stay)
export abstract class StayView {
  id: Identity.UUID;
  checkIn: Temporal.DateTime;
  nights: number;
  rate: Finance.Money;
  guest: StayGuest;
  beds: number[][];
  extras: Record<string, number>;
  checkOut: Nullable<Temporal.DateTime>;
  price: Nullable<Finance.Money>;
  deposit: Nullable<Finance.Money>;
  summary: Nullable<string>;
}

// What a caller sets to make a stay: its inputs.
@source(Stay)
export abstract class CreateStayInput {
  checkIn: Temporal.DateTime;
  nights: number;
  rate: Finance.Money;
  guest: StayGuest;
  beds: number[][];
  extras: Record<string, number>;
}

// What a caller may change of a stay: each member left out leaves its
// column as it is.
@source(Stay)
export abstract class UpdateStayInput {
  nights: Nullable<number>;
}

export class Stays {
  // A new stay, whose answer holds what its sources compute (#1314).
  @auth
  @rest(HttpMethod.POST, "stays")
  @tableOperation()
  createStay(input: CreateStayInput): StayView {
    throw new Error("schema declaration only");
  }

  // One stay, read back from its table.
  @auth
  @rest(HttpMethod.GET, "stays/{id}")
  @tableOperation()
  getStay(id: Identity.UUID): StayView {
    throw new Error("schema declaration only");
  }

  // Changes the members the body sets, and answers the stay with its
  // sources computed again.
  @auth
  @rest(HttpMethod.PATCH, "stays/{id}")
  @tableOperation()
  updateStay(id: Identity.UUID, input: UpdateStayInput): StayView {
    throw new Error("schema declaration only");
  }
}
