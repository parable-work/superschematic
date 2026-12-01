import { Default, Nullable, omitEmpty, orderedKeys, writeNull } from "@superschematic/schema";

// Each field declares a wire rule its shape cannot carry.
export abstract class Parcel {
  // A required field always has a value.
  @writeNull
  label: string;

  // An absent key would read as the default, and a null as no value.
  @writeNull
  weight: Nullable<Default<number, 1>>;

  // Without the empty default a reader refuses the absent key.
  @omitEmpty
  tags: string[];

  // Text is never left out for being empty.
  @omitEmpty
  note: Default<string, "">;

  // A list has no keys.
  @orderedKeys
  names: string[];
}

// An input type's reader keeps an absent key apart from a null.
export abstract class ParcelInput {
  @writeNull
  note: Nullable<string>;
}
