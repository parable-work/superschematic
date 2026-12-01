import { Default, Nullable, omitEmpty, orderedKeys, writeNull } from "@fixture/schema-alias";

// A parcel whose rules come through a package that re-exports the core's.
export abstract class Parcel {
  @writeNull
  note: Nullable<string>;

  @omitEmpty
  @orderedKeys
  labels: Default<Record<string, string>, "{}">;
}
