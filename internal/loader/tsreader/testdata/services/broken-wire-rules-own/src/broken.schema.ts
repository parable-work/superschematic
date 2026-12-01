import { Nullable, writeNull } from "@fixture/own-rules";

// writeNull here is the declaration of @fixture/own-rules, which no
// registered decorator names: the load refuses it and drops no rule.
export abstract class Parcel {
  @writeNull
  note: Nullable<string>;
}
