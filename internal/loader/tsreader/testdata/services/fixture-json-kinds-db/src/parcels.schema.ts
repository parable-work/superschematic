import { Generic, Identity } from "superscalar";
import { Default, Nullable, Validate, jsonField } from "@superschematic/schema";
import { AutoGenerate, JsonField, key, queue } from "@superschematic/db";

// The kinds of JSON a column holds, as its type says them, on both dialects.

// Where a parcel goes.
@jsonField
export abstract class Address {
  street: string;
  city: string;
}

// A depot, whose signs are a scalar that is an object, and whose changes are a
// native array of JSON values, which is no JSON list.
export abstract class Depot {
  @key
  id: AutoGenerate<Identity.UUID>;
  signs: Generic.StringMap;
  changes: Generic.JSON[];
}

// A parcel on its way: lists, objects, values of any kind, and defaults that
// the columns hold too.
export abstract class Parcel {
  @key
  id: AutoGenerate<Identity.UUID>;
  tags: JsonField<string[]>;
  stops: Address[];
  grid: number[][];
  marks: Nullable<JsonField<string[]>>;
  steps: Validate<JsonField<string[]>, { listMin: 1; listMax: 3 }>;
  labels: Record<string, string>;
  address: Address;
  former: Nullable<Address>;
  notes: Nullable<Record<string, Generic.JSON>>;
  payload: Generic.JSON;
  extra: Nullable<Generic.JSON>;
  rules: Default<JsonField<string[]>, '["weigh", "seal"]'>;
  limits: Default<Record<string, number>, '{"weight": 20, "height": 3}'>;
  seen: Default<JsonField<string[]>, "[]">;
}

// Sent when a parcel leaves, with what its driver reads.
@queue()
export abstract class ParcelLeft {
  parcelId: Identity.UUID;
  stops: JsonField<string[]>;
  labels: Record<string, string>;
  signs: Generic.StringMap;
  rules: Default<JsonField<string[]>, '["sign"]'>;
}
