import { Identity, Temporal } from "superscalar";
import { AutoGenerate, Formulas, key } from "@superschematic/db";

// A stay whose formulas read and give what a server holds in a form of its
// own (#1314). checkOut is an instant, a number of epoch milliseconds to a
// source both as it reads checkIn and as it answers.
export abstract class Stay implements Formulas<Stay, {
  fields: {
    checkOut: { from: ["checkIn", "nights"]; source: "({ checkIn, nights }) => checkIn + nights * 86400000" };
  };
  permission: "stays.compute";
}> {
  @key
  id: AutoGenerate<Identity.UUID>;
  checkIn: Temporal.DateTime;
  nights: number;
  checkOut?: Temporal.DateTime;
}
