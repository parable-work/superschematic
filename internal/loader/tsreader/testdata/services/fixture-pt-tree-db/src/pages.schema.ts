import { Contact, Identity, Temporal } from "superscalar";
import { Nullable, Validate } from "@superschematic/schema";
import {
  AutoGenerate,
  Encrypted,
  Ordered,
  Relation,
  RichText,
  Tree,
  User,
  audience,
  block,
  index,
  key,
  unique
} from "@superschematic/db";

// A person who signs in and owns pages.
export abstract class Account implements User<{ login: "email" }> {
  @key
  id: AutoGenerate<Identity.UUID>;

  @unique
  email: Contact.Email;
}

export abstract class Workspace {
  @key
  id: AutoGenerate<Identity.UUID>;
  name: string;
}

// A page shown in another: a reference to the row, which a copy of both
// points at the copy.
@block({ content: "none" })
export abstract class PageCard {
  page: Relation<Page>;
}

// A workspace's page, under another or at the top, in the order a person
// sets (#1360). Its readers are its parent's unless it names its own. A
// deleted page takes the pages under it along and is in the trash for
// thirty days. Its slug, its number in the workspace and its note belong to
// the one row: a copy has none of them.
@audience<Page>({ owner: "owner", inheritFrom: "parent" })
@index<Page>(["workspace", "number"], { unique: true })
export abstract class Page implements Tree<Page, {
  parent: "parent";
  order: "rank";
  label: "title";
  maxDepth: 32;
  maxRows: 500;
  trash: { purgeAfterDays: 30 };
}> {
  @key
  id: AutoGenerate<Identity.UUID>;
  workspace: Relation<Workspace>;
  parent: Nullable<Relation<Page, { onDelete: "SET NULL" }>>;
  rank: Ordered<{ within: "parent" }>;
  title: Validate<string, { maxLength: 200 }>;
  body?: RichText<{ blocks: [PageCard] }>;
  owner: Identity.UUID;

  @unique
  slug?: Identity.Slug;
  number?: number;
  note?: Encrypted<string>;

  createdAt: Temporal.DateTime;
  createdBy: Identity.UUID;
  updatedAt: Temporal.DateTime;
  deletedAt: Nullable<Temporal.DateTime>;
}

// A folder in a folder: the fewest members of a config, on a table a delete
// deletes from. Its code is unique and every folder has one, so a copy is
// refused as any second folder of that code is.
export abstract class Folder implements Tree<Folder, { parent: "parent" }> {
  @key
  id: AutoGenerate<Identity.UUID>;
  name: string;

  @unique
  code: string;
  parent: Nullable<Relation<Folder>>;
}
