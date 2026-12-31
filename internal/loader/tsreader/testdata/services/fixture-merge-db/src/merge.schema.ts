import { Generic, Identity, Temporal } from "superscalar";
import { Default, Nullable, fenced } from "@superschematic/schema";
import { AutoGenerate, HasMany, ManyToMany, Mergeable, Relation, Workflow, index, key, unique } from "@superschematic/db";

// A label people put on documents. Two labels that turn out to be one are
// merged (D147): everything that pointed at one points at the other. A
// label may sit under another. A delete sets deletedAt.
export abstract class Label implements Mergeable {
  @key
  id: AutoGenerate<Identity.UUID>;
  name: string;
  parent: Nullable<Relation<Label, { onDelete: "SET NULL" }>>;
  deletedAt: Nullable<Temporal.DateTime>;
  deletedBy: Nullable<Identity.UUID>;
}

// A document labels go on.
export abstract class Document {
  @key
  id: AutoGenerate<Identity.UUID>;
  title: string;
}

// A label on a document, once per document: a merge of two labels a
// document carries deletes the one that pointed at the label merged away.
@index<DocumentLabel>(["document", "label"], { unique: true })
export abstract class DocumentLabel {
  @key
  id: AutoGenerate<Identity.UUID>;
  document: Relation<Document>;
  label: Relation<Label>;
}

// A person following a label, once while the row is live. A delete sets
// deletedAt, so a merge that finds a person following both labels stamps
// the one that pointed at the label merged away.
@index<Subscription>(["subscriber", "label"], { unique: true })
export abstract class Subscription {
  @key
  id: AutoGenerate<Identity.UUID>;
  subscriber: string;
  label: Relation<Label>;
  deletedAt: Nullable<Temporal.DateTime>;
  deletedBy: Nullable<Identity.UUID>;
}

// A note about a label, which says who changed it last and when: a merge
// stamps both on the notes it repoints. Its revision is a fence over the
// label and the text, which the merge's repoint advances.
@fenced<LabelNote>({ field: "revision", covers: ["label", "text"] })
export abstract class LabelNote {
  @key
  id: AutoGenerate<Identity.UUID>;
  label: Relation<Label>;
  text: string;
  revision: Default<Generic.Int64, 0>;
  updatedAt: Temporal.DateTime;
  updatedBy: Nullable<Identity.UUID>;
}

// Two labels that go together, once per pair: two relations of one table
// to the merged table, and a key that holds both.
@index<LabelPair>(["first", "second"], { unique: true })
export abstract class LabelPair {
  @key
  id: AutoGenerate<Identity.UUID>;
  first: Relation<Label>;
  second: Relation<Label>;
}

// A label's place on a shelf, once per slot while it is open, and once
// with no slot: its unique index is partial and holds nulls alike.
@index<LabelSlot>(["label", "slot"], { unique: true, name: "label_slot_open", where: "open", nullsNotDistinct: true })
export abstract class LabelSlot {
  @key
  id: AutoGenerate<Identity.UUID>;
  label: Relation<Label>;
  slot: Nullable<string>;
  open: boolean;
}

// A board of labels, through a join table the build adds (board_label).
export abstract class Board {
  @key
  id: AutoGenerate<Identity.UUID>;
  title: string;
  labels: ManyToMany<Label>;
}

// A label's code in another system, once per label without regard to case:
// its unique index is over an expression that reads the relation's column.
@index<LabelCode>([{ fields: ["label", "code"], expression: "(CAST(label_id AS text) || ':' || lower(code))" }], { unique: true, name: "label_code_lower" })
export abstract class LabelCode {
  @key
  id: AutoGenerate<Identity.UUID>;
  label: Relation<Label>;
  code: string;
}

// A customer, merged when two records are one person. Its status is a
// Workflow, so its rows are deleted through the behaviors' core, and a
// delete removes the row.
export abstract class Customer implements Mergeable {
  @key
  id: AutoGenerate<Identity.UUID>;
  name: string;
  addresses: HasMany<Address>;
  status: Workflow<{
    states: ["active", "closed"];
    transitions: [{ from: "active"; to: "closed" }];
  }>;
}

// An address of a customer, which declares no relation back: the build
// adds its customer_id from Customer's addresses.
export abstract class Address {
  @key
  id: AutoGenerate<Identity.UUID>;
  line: string;
}

// One profile per customer: a merge keeps the profile of the customer that
// stays.
export abstract class CustomerProfile {
  @key
  id: AutoGenerate<Identity.UUID>;
  @unique
  customer: Relation<Customer>;
  bio: string;
}

// An order of a customer.
export abstract class Purchase {
  @key
  id: AutoGenerate<Identity.UUID>;
  customer: Relation<Customer>;
  total: number;
}
