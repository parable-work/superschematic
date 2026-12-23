import { Generic, Identity, Temporal } from "superscalar";
import { Default, Nullable, Validate } from "@superschematic/schema";
import { AutoGenerate, Numbering, Relation, audience, index, key, optimistic } from "@superschematic/db";

// A folder, in another or in none, whose audience it holds unless it says
// otherwise. A delete keeps it, and two live folders never share a name, so
// a restore of one whose name was taken since needs another.
@optimistic
@audience<Folder>({
  inheritFrom: "parent",
  default: "private",
  levels: ["read", "edit"],
  sharePermission: "library.share"
})
@index<Folder>(["name"], { unique: true, where: "deleted_at IS NULL" })
export abstract class Folder {
  @key
  id: AutoGenerate<Identity.UUID>;
  parent: Nullable<Relation<Folder, { onDelete: "SET NULL" }>>;
  name: Validate<string, { minLength: 1; maxLength: 40 }>;
  position: Default<Generic.Int64, 0>;
  tags: Nullable<string[]>;
  createdAt: Temporal.DateTime;
  createdBy: Identity.UUID;
  updatedAt: Nullable<Temporal.DateTime>;
  updatedBy: Nullable<Identity.UUID>;
  deletedAt: Nullable<Temporal.DateTime>;
  deletedBy: Nullable<Identity.UUID>;
}

// A person's own memo.
export abstract class Memo {
  @key
  id: AutoGenerate<Identity.UUID>;
  owner: Identity.UUID;
  text: Validate<string, { minLength: 1 }>;
  createdAt: Temporal.DateTime;
  deletedAt: Nullable<Temporal.DateTime>;
  deletedBy: Nullable<Identity.UUID>;
}

// A slip numbered across the table: a delete of one runs through the
// behaviors' core, and so will its restore.
export abstract class Slip {
  @key
  id: AutoGenerate<Identity.UUID>;
  title: string;
  number: Numbering<{ format: "S-{seq}" }>;
  createdAt: Temporal.DateTime;
  deletedAt: Nullable<Temporal.DateTime>;
  deletedBy: Nullable<Identity.UUID>;
}

// A label: a delete removes it, so it has no deleted rows.
export abstract class Label {
  @key
  id: AutoGenerate<Identity.UUID>;
  name: string;
}
