import { Finance, Identity, Temporal } from "superscalar";
import { AutoGenerate, Formulas, key } from "@superschematic/db";

// A stay whose formulas read and give what a server holds in a form of its
// own (#1314). checkOut is an instant, a number of epoch milliseconds to a
// source both as it reads checkIn and as it answers. price and deposit are
// whole numbers by their scalar and not by its name: deposit has no value
// where its source gives a fraction.
export abstract class Stay implements Formulas<Stay, {
  fields: {
    checkOut: { from: ["checkIn", "nights"]; source: "({ checkIn, nights }) => checkIn + nights * 86400000" };
    price: { from: ["rate", "nights"]; source: "({ rate, nights }) => rate + rate * (nights - 1)" };
    deposit: { from: ["price"]; source: "({ price }) => price / 4" };
  };
  permission: "stays.compute";
}> {
  @key
  id: AutoGenerate<Identity.UUID>;
  checkIn: Temporal.DateTime;
  nights: number;
  rate: Finance.Money;
  checkOut?: Temporal.DateTime;
  price?: Finance.Money;
  deposit?: Finance.Money;
}
