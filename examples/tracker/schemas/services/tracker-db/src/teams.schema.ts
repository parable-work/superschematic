import { Design, Identity, Ordering, Temporal } from "superscalar";
import { Default, Nullable } from "@superschematic/schema";
import { AutoGenerate, Mergeable, Relation, audience, index, key, team, teamMembers, unique } from "@superschematic/db";

// A team, which owns issues, cycles and its own named states. Its key
// prefixes its issues' numbers, ENG-12 for the team eng.
//
// - @team makes it a principal an audience names once for all its members.
// - @audience gives each team who may see it: everyone, or, for a private
//   team, the members a row names. An issue sees what its team sees.
@team()
@audience<Team>({})
export abstract class Team {
  @key
  id: AutoGenerate<Identity.UUID>;

  @unique
  key: Identity.Slug;

  name: Identity.Name;

  description: Nullable<string>;

  createdAt: Temporal.DateTime;
  createdBy: Identity.UUID;
  updatedAt: Nullable<Temporal.DateTime>;
}

// Who belongs to a team: a person, or another team nested in it. The
// build fills its fields, team, member and createdAt.
@teamMembers()
export abstract class TeamMember {}

// The category a team's named state belongs to.
export enum StateCategory {
  Triage = "triage",
  Backlog = "backlog",
  Unstarted = "unstarted",
  Started = "started",
  Completed = "completed",
  Canceled = "canceled"
}

// A state as a team names it, "Ready for QA" say, in one of the categories.
// An issue points at one beside its Workflow status.
@index<TeamState>(["team", "name"], { unique: true })
export abstract class TeamState {
  @key
  id: AutoGenerate<Identity.UUID>;

  team: Relation<Team, { onDelete: "CASCADE" }>;

  name: Identity.Name;

  category: StateCategory;

  color: Nullable<Design.Color>;

  position: Default<Ordering.Rank, 1>;
}

// A label issues carry, the workspace's when it names no team. Two labels
// that turn out to be one are merged: every issue's label follows.
export abstract class Label implements Mergeable {
  @key
  id: AutoGenerate<Identity.UUID>;

  @unique
  name: Identity.Name;

  color: Nullable<Design.Color>;

  description: Nullable<string>;

  team: Nullable<Relation<Team, { onDelete: "CASCADE" }>>;

  createdAt: Temporal.DateTime;
}
