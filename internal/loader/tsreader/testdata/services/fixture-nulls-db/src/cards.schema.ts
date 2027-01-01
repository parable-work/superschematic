import { Generic, Identity, Temporal } from "superscalar";
import { Default, Nullable, Validate, check } from "@superschematic/schema";
import { AutoGenerate, Encrypted, Relation, RichText, key } from "@superschematic/db";

export enum CardStage {
  Draft = "draft",
  Final = "final"
}

// A card with a column of each kind that may be null, and two that may not.
// A delete keeps it.
export abstract class Card {
  @key
  id: AutoGenerate<Identity.UUID>;
  title: Validate<string, { minLength: 1; maxLength: 40 }>;
  priority: Default<Generic.Int64, 0>;
  parent: Nullable<Relation<Card, { onDelete: "SET NULL" }>>;
  note: Nullable<Validate<string, { maxLength: 20 }>>;
  passcode: Nullable<Encrypted<string>>;
  body: Nullable<RichText>;
  stage: Nullable<CardStage>;
  estimate: Nullable<number>;
  points: Nullable<Validate<Generic.Int64, { min: 0 }>>;
  pinned: Nullable<boolean>;
  dueOn: Nullable<Temporal.Date>;
  remindAt: Nullable<Temporal.DateTime>;
  tags: Nullable<Validate<string[], { listMax: 3 }>>;
  data: Nullable<Generic.JSON>;
  deletedAt: Nullable<Temporal.DateTime>;
  deletedBy: Nullable<Identity.UUID>;
}

// A sticker, each of whose columns may be null, so one class of an API is
// the body of its create and of its update.
export abstract class Sticker {
  @key
  id: AutoGenerate<Identity.UUID>;
  label: Nullable<string>;
  color: Nullable<string>;
}

// A memo, whose title has no default, and two pairs of whose columns have a
// value together or not at all.
@check<Memo>({
  name: "coded_body",
  require: { hasValue: { allOrNone: ["code", "body"] } },
  message: "Write a code and a body, or neither."
})
@check<Memo>({
  name: "linked_data",
  require: { hasValue: { allOrNone: ["link", "data"] } },
  message: "Give a link and its data, or neither."
})
export abstract class Memo {
  @key
  id: AutoGenerate<Identity.UUID>;
  title: string;
  code: Nullable<string>;
  body: Nullable<RichText>;
  link: Nullable<string>;
  data: Nullable<Generic.JSON>;
}

// A tag. Its key is a name the caller gives, and no column but shade has a
// default.
export abstract class Tag {
  @key
  slug: string;
  title: Validate<string, { minLength: 1 }>;
  stage: CardStage;
  color: string;
  weight: number;
  shade: Default<string, "light">;
}
