import { Generic, Identity, Temporal } from "superscalar";
import { Default, Nullable, Validate } from "@superschematic/schema";
import { AutoGenerate, HasMany, Mergeable, Relation, index, key, searchField, unique } from "@superschematic/db";

// Where an issue stands.
export enum IssueStatus {
  Open = "open",
  Started = "started",
  Done = "done"
}

// A team, which owns issues. Its key is unique: a second team of one key
// is a conflict.
export abstract class Team {
  @key
  id: AutoGenerate<Identity.UUID>;

  @unique
  key: Identity.Slug;

  name: Identity.Name;

  issues: HasMany<Issue>;
}

// A person an issue is assigned to.
export abstract class Member {
  @key
  id: AutoGenerate<Identity.UUID>;

  name: Identity.Name;
}

// An issue of a team. Its writes record who made them, a delete keeps the
// row, deletedAt stamped, and its title and body are searched.
@index<Issue>(["team"])
export abstract class Issue {
  @key
  id: AutoGenerate<Identity.UUID>;

  team: Relation<Team, { onDelete: "RESTRICT" }>;

  @searchField
  title: Validate<string, { minLength: 1; maxLength: 200 }>;

  @searchField
  body: Nullable<string>;

  status: Default<IssueStatus, IssueStatus.Open>;

  priority: Default<Generic.Int64, 0>;

  estimate: Nullable<number>;

  dueOn: Nullable<Temporal.Date>;

  assignee: Nullable<Relation<Member, { onDelete: "SET NULL" }>>;

  createdAt: Temporal.DateTime;
  createdBy: Identity.UUID;
  updatedAt: Nullable<Temporal.DateTime>;
  updatedBy: Nullable<Identity.UUID>;
  deletedAt: Nullable<Temporal.DateTime>;
  deletedBy: Nullable<Identity.UUID>;

  // Who watches the issue, by id: the API's row rule reaches the issues
  // whose list holds the caller (#735).
  watchers: Nullable<Identity.UUID[]>;

  comments: HasMany<Comment>;
}

// A comment on an issue. A delete removes the row.
export abstract class Comment {
  @key
  id: AutoGenerate<Identity.UUID>;

  issue: Relation<Issue, { onDelete: "CASCADE" }>;

  body: Validate<string, { minLength: 1 }>;

  createdAt: Temporal.DateTime;
}

// A person's own note on an issue. The row names who it is for, and one
// other person it is shared with; the API's row rule reads both.
export abstract class Note {
  @key
  id: AutoGenerate<Identity.UUID>;

  issue: Relation<Issue, { onDelete: "CASCADE" }>;

  owner: Identity.UUID;

  sharedWith: Nullable<Identity.UUID>;

  text: Validate<string, { minLength: 1 }>;

  createdAt: Temporal.DateTime;
  createdBy: Identity.UUID;
}

// A label issues can be grouped under. Two labels that turn out to be one
// are merged (D147): any reference to the first repoints to the second and
// the first is deleted.
export abstract class Label implements Mergeable {
  @key
  id: AutoGenerate<Identity.UUID>;

  @unique
  name: Identity.Name;
}
