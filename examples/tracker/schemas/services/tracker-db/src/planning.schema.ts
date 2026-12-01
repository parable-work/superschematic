import { Identity, Ordering, Temporal, Text } from "superscalar";
import { Default, Nullable } from "@superschematic/schema";
import { AutoGenerate, Reactions, Relation, Timers, Workflow, calendarSource, index, key, searchField, searchable, unique } from "@superschematic/db";
import { User } from "./identity.schema";
import { Team } from "./teams.schema";
import { SearchIndexing } from "./platform.schema";
import { cycleFlow, projectFlow } from "./flows";

// An initiative: a goal several projects serve.
export abstract class Initiative {
  @key
  id: AutoGenerate<Identity.UUID>;

  @unique
  name: Identity.Name;

  description: Nullable<Text.Markdown>;

  owner: Nullable<Relation<User, { onDelete: "SET NULL" }>>;

  targetDate: Nullable<Temporal.Date>;

  createdAt: Temporal.DateTime;
  createdBy: Identity.UUID;
}

// A project: a body of work across teams, with a lead and a target date.
// Its status is a Workflow. It is completed once every issue of it has
// closed, at least one as done, which the rule hears through issue.project
// whoever writes the issue.
@searchable<Project>({ title: "name", body: "description", queue: SearchIndexing })
@calendarSource<Project>({ field: "targetDate", title: "name", kind: "target" })
export abstract class Project implements Reactions<Project, {
  rules: [
    { when: { allTerminal: { schema: "Issue"; link: "project" } }; then: { transition: "completed" } }
  ];
}> {
  @key
  id: AutoGenerate<Identity.UUID>;

  @unique
  @searchField
  name: Identity.Name;

  @searchField
  description: Nullable<Text.Markdown>;

  status: Workflow<typeof projectFlow>;

  initiative: Nullable<Relation<Initiative, { onDelete: "SET NULL" }>>;

  lead: Nullable<Relation<User, { onDelete: "SET NULL" }>>;

  startDate: Nullable<Temporal.Date>;

  targetDate: Nullable<Temporal.Date>;

  createdAt: Temporal.DateTime;
  createdBy: Identity.UUID;
  updatedAt: Nullable<Temporal.DateTime>;
  updatedBy: Nullable<Identity.UUID>;
  deletedAt: Nullable<Temporal.DateTime>;
  deletedBy: Nullable<Identity.UUID>;
}

// A stage of a project that issues are planned into.
@index<ProjectMilestone>(["project", "name"], { unique: true })
export abstract class ProjectMilestone {
  @key
  id: AutoGenerate<Identity.UUID>;

  project: Relation<Project, { onDelete: "CASCADE" }>;

  name: Identity.Name;

  description: Nullable<string>;

  targetDate: Nullable<Temporal.Date>;

  position: Default<Ordering.Rank, 1>;
}

// How a project is going, as its update says.
export enum ProjectHealth {
  OnTrack = "on_track",
  AtRisk = "at_risk",
  OffTrack = "off_track"
}

// A status update a person posts on a project.
@index<ProjectUpdate>(["project", "createdAt"])
export abstract class ProjectUpdate {
  @key
  id: AutoGenerate<Identity.UUID>;

  project: Relation<Project, { onDelete: "CASCADE" }>;

  health: ProjectHealth;

  body: Text.Markdown;

  createdAt: Temporal.DateTime;
  createdBy: Identity.UUID;
}

// A document of a project: a spec, a brief, notes. The search across
// tables finds it beside issues and projects.
@searchable<Document>({ title: "title", body: "content", queue: SearchIndexing })
export abstract class Document {
  @key
  id: AutoGenerate<Identity.UUID>;

  project: Nullable<Relation<Project, { onDelete: "CASCADE" }>>;

  title: Identity.Name;

  content: Nullable<Text.Markdown>;

  createdAt: Temporal.DateTime;
  createdBy: Identity.UUID;
  updatedAt: Nullable<Temporal.DateTime>;
  updatedBy: Nullable<Identity.UUID>;
}

// A team's cycle: a time box issues are planned into. Its Timers start it
// when startsAt falls due and complete it at endsAt, with no job and no
// code: the API's behavior worker runs both.
@index<Cycle>(["team", "startsAt"])
@calendarSource<Cycle>({ field: "startsAt", end: "endsAt", title: "name", kind: "cycle" })
export abstract class Cycle implements Timers<Cycle, {
  deadlines: {
    begin: { start: { field: "startsAt" }; then: { transition: "active"; from: ["upcoming"] } };
    finish: { start: { field: "endsAt" }; then: { transition: "completed"; from: ["active"] } };
  };
  permission: "planning.write";
}> {
  @key
  id: AutoGenerate<Identity.UUID>;

  team: Relation<Team, { onDelete: "CASCADE" }>;

  name: Identity.Name;

  startsAt: Temporal.DateTime;

  endsAt: Temporal.DateTime;

  status: Workflow<typeof cycleFlow>;

  createdAt: Temporal.DateTime;
  createdBy: Identity.UUID;
}
