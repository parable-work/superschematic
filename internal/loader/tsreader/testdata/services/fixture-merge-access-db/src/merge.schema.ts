import { Contact, Identity, Temporal } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { Aliased, AutoGenerate, ManyToMany, Mergeable, Relation, User, UserRole, accessGrants, audience, index, key, unique } from "@superschematic/db";

// A person who signs in.
export abstract class Account implements User<{ login: "email" }> {
  @key
  id: AutoGenerate<Identity.UUID>;

  @unique
  email: Contact.Email;
}

// A named set of permissions, and the rows a grant of it reaches (D156).
export abstract class Role implements UserRole {
  @key
  id: AutoGenerate<Identity.UUID>;

  @unique
  name: Identity.Slug;

  permissions: string[];

  reaches: Nullable<string[]>;
}

// A label its owner sees whatever its audience. Two labels that turn out
// to be one are merged (D147), by a caller who may write both, and every
// row the merge would repoint or delete.
@audience<Label>({ owner: "owner" })
export abstract class Label implements Mergeable {
  @key
  id: AutoGenerate<Identity.UUID>;

  name: string;

  owner: Identity.UUID;
}

// A note on a label, which a merge repoints, its author's whatever its
// audience: a merge of the label by a caller who may not write a note on
// it is refused (D156).
@audience<LabelNote>({ owner: "author" })
export abstract class LabelNote {
  @key
  id: AutoGenerate<Identity.UUID>;

  label: Relation<Label, { onDelete: "CASCADE" }>;

  author: Identity.UUID;

  text: string;
}

// A label pinned at a place, its author's whatever its audience. A place
// has one pin of a label for good, also after it was taken off: a merge of
// two labels pinned at one place removes the pin that was taken off the
// label that stays, so a caller who may not write it is refused (D156).
@audience<LabelPin>({ owner: "author" })
@index<LabelPin>(["label", "place"], { unique: true, includeDeleted: true })
export abstract class LabelPin {
  @key
  id: AutoGenerate<Identity.UUID>;

  label: Relation<Label, { onDelete: "CASCADE" }>;

  author: Identity.UUID;

  place: string;

  deletedAt: Nullable<Temporal.DateTime>;

  deletedBy: Nullable<Identity.UUID>;
}

// A board of labels, its owner's whatever its audience, through a join
// table the build adds (board_label): a pair is its board's, so a merge of
// a label on a board the caller may not write is refused (D156).
@audience<Board>({ owner: "owner" })
export abstract class Board {
  @key
  id: AutoGenerate<Identity.UUID>;

  owner: Identity.UUID;

  labels: ManyToMany<Label>;
}

// A brand, known by its name and the names it was known by (D147), its
// owner's whatever its audience: resolve, and the refusal of a name
// another brand holds, tell a caller nothing of a brand it may not read
// (D156).
@audience<Brand>({ owner: "owner" })
export abstract class Brand implements Mergeable {
  @key
  id: AutoGenerate<Identity.UUID>;

  name: Aliased<string>;

  owner: Identity.UUID;
}

// The grants that let a party reach rows (D156).
@accessGrants()
export abstract class Grant {}
