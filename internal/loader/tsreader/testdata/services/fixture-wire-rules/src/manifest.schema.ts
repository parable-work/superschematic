import { Generic } from "superscalar";
import { Default, Nullable, Validate, omitEmpty, orderedKeys, writeNull } from "@superschematic/schema";

// One entry of a manifest's lists and maps. Its rule makes validate() walk
// an ordered map down to it.
export abstract class ManifestEntry {
  name: Validate<string, { minLength: 1 }>;
}

export enum ManifestState {
  Draft = "draft",
  Sealed = "sealed",
}

// A shipment's manifest: one field for each wire rule and value shape.
export abstract class Manifest {
  // A required field with no rule.
  label: string;

  // Optional fields that write null for no value: text, a number, a
  // boolean, an enum, a list, an object and an integer scalar.
  @writeNull
  note: Nullable<string>;

  @writeNull
  weight: Nullable<number>;

  @writeNull
  sealed: Nullable<boolean>;

  @writeNull
  state: Nullable<ManifestState>;

  @writeNull
  tags: Nullable<string[]>;

  @writeNull
  entry: Nullable<ManifestEntry>;

  @writeNull
  count: Nullable<Generic.Int64>;

  // Lists and a map that are left out when they are empty.
  @omitEmpty
  entries: Default<ManifestEntry[], "[]">;

  @omitEmpty
  names: Default<string[], "[]">;

  @omitEmpty
  @orderedKeys
  extensions: Default<Record<string, Generic.JSON>, "{}">;

  // Maps written in key order: a required map with no default, a map with
  // the empty default that is still written when it is empty, an optional
  // map of objects, and an optional map that writes null for no value.
  @orderedKeys
  digests: Record<string, string>;

  @orderedKeys
  payloads: Default<Record<string, Generic.JSON>, "{}">;

  @orderedKeys
  entriesByName: Nullable<Record<string, ManifestEntry>>;

  @writeNull
  @orderedKeys
  codes: Nullable<Record<string, Generic.Int64>>;
}

// A shipment holds manifests each way a type holds another: a value, an
// optional value, a list and a map. A writer of a shipment writes each
// manifest by the manifest's rules.
export abstract class Shipment {
  manifest: Manifest;
  previous: Nullable<Manifest>;
  history: Manifest[];
  byDock: Record<string, Manifest>;
}

// An input type's list and map take @omitEmpty and @orderedKeys. Its
// optional fields take no @writeNull: its reader keeps an absent key apart
// from a null.
export abstract class DispatchInput {
  dock: string;
  note: Nullable<string>;

  @omitEmpty
  names: Default<string[], "[]">;

  @omitEmpty
  @orderedKeys
  labels: Default<Record<string, string>, "{}">;
}
