import { Finance, Identity, Temporal } from "superscalar";
import { AutoGenerate, Formulas, jsonField, key } from "@superschematic/db";

// Who stays, held in the stay's JSON column.
@jsonField
export abstract class StayGuest {
  name: string;
  tags: string[];
}

// A stay whose formulas read and give what a server holds in a form of its
// own (#1314). checkOut is an instant, a number of epoch milliseconds to a
// source both as it reads checkIn and as it answers. price and deposit are
// whole numbers by their scalar and not by its name: deposit has no value
// where its source gives a fraction. summary reads an object, a map and a
// list of lists, which SQLite keeps as text, and holds the backquotes of a
// template, which end a Go server's raw string.
export abstract class Stay implements Formulas<Stay, {
  fields: {
    checkOut: { from: ["checkIn", "nights"]; source: "({ checkIn, nights }) => checkIn + nights * 86400000" };
    price: { from: ["rate", "nights"]; source: "({ rate, nights }) => rate + rate * (nights - 1)" };
    deposit: { from: ["price"]; source: "({ price }) => price / 4" };
    summary: {
      from: ["guest", "beds", "extras"];
      source: "({ guest, beds, extras }) => [guest.name, ...guest.tags, `${beds.flat().length}`, ...Object.keys(extras)].join()";
    };
  };
  permission: "stays.compute";
}> {
  @key
  id: AutoGenerate<Identity.UUID>;
  checkIn: Temporal.DateTime;
  nights: number;
  rate: Finance.Money;
  guest: StayGuest;
  beds: number[][];
  extras: Record<string, number>;
  checkOut?: Temporal.DateTime;
  price?: Finance.Money;
  deposit?: Finance.Money;
  summary?: string;
}
