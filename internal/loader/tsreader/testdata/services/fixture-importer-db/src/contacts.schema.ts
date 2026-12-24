import { Identity, Temporal } from "superscalar";
import { Default, Nullable, Validate } from "@superschematic/schema";
import { AutoGenerate, Relation, RichText, Workflow, audience, imports, index, key, queue, unique } from "@superschematic/db";

// What a contact is.
export enum ContactKind {
  Person = "person",
  Company = "company"
}

// A team, which holds contacts and members.
export abstract class Team {
  @key
  id: AutoGenerate<Identity.UUID>;
  @unique
  name: string;
}

// A person or a company someone keeps in touch with, by a handle no two
// contacts share. Those its @audience names read it, and those its
// audienceEdit lists change it too. Its status is its Workflow's.
@audience<Contact>({ default: "everyone", levels: ["read", "edit"] })
export abstract class Contact {
  @key
  id: AutoGenerate<Identity.UUID>;
  @unique
  handle: Validate<string, { minLength: 1; maxLength: 40 }>;
  name: Validate<string, { minLength: 1; maxLength: 80 }>;
  note: Nullable<string>;
  score: Default<number, 0>;
  vip: Default<boolean, false>;
  kind: Nullable<ContactKind>;
  birthday: Nullable<Temporal.DateTime>;
  tags: Nullable<string[]>;
  about: Nullable<RichText>;
  team: Nullable<Relation<Team, { onDelete: "SET NULL" }>>;
  status: Workflow<{
    states: ["active", "archived"];
    transitions: [{ from: "active"; to: "archived" }];
  }>;
  createdBy: Identity.UUID;
  createdAt: Temporal.DateTime;
  updatedAt: Temporal.DateTime;
}

// A member of a team, whom the team knows by a number of its own. Who made
// it may change it.
@index<Member>(["team", "externalId"], { unique: true })
export abstract class Member {
  @key
  id: AutoGenerate<Identity.UUID>;
  team: Relation<Team, { onDelete: "CASCADE" }>;
  externalId: string;
  title: string;
  createdBy: Identity.UUID;
}

// A label, whose key is the code that names it, and no UUID.
export abstract class Label {
  @key
  code: Identity.Slug;
  title: string;
}

// The imports, how each of their lines went, and the work of settling them.
@imports("runs")
export abstract class ImportRun {}

@imports("lines")
export abstract class ImportLine {}

@queue({ retries: 5, backoff: "1s", lease: "5m" })
@imports("work")
export abstract class ImportWork {}
