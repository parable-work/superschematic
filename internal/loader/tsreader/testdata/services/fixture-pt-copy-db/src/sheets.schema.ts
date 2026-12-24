import { Identity, Temporal } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { AutoGenerate, Ordered, Relation, Tree, audience, key } from "@superschematic/db";

// A sheet under another. An own field names whose it is, beside who made it.
@audience<Sheet>({ owner: "owner", default: "private" })
export abstract class Sheet implements Tree<Sheet, { parent: "parent"; order: "rank"; label: "title" }> {
  @key
  id: AutoGenerate<Identity.UUID>;
  parent: Nullable<Relation<Sheet, { onDelete: "SET NULL" }>>;
  rank: Ordered<{ within: "parent" }>;
  title: string;
  owner: Identity.UUID;

  createdAt: Temporal.DateTime;
  createdBy: Identity.UUID;
  updatedAt: Temporal.DateTime;
  updatedBy: Nullable<Identity.UUID>;
  deletedAt: Nullable<Temporal.DateTime>;
}

// A binder in another, with levels: its owner is who made it, and a person
// with the level read may copy it and not edit it.
@audience<Binder>({ default: "private", levels: ["read", "edit"] })
export abstract class Binder implements Tree<Binder, { parent: "parent"; label: "title" }> {
  @key
  id: AutoGenerate<Identity.UUID>;
  parent: Nullable<Relation<Binder, { onDelete: "SET NULL" }>>;
  title: string;

  createdAt: Temporal.DateTime;
  createdBy: Identity.UUID;
  updatedAt: Temporal.DateTime;
  updatedBy: Nullable<Identity.UUID>;
  deletedAt: Nullable<Temporal.DateTime>;
}
