import { Contact, Design, Identity, Network, Ordering, Temporal } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { Authenticated, FilterBy, HttpMethod, SortBy, docs, mcp, paginated, requirePermission, rest, source, tableOperation } from "@superschematic/api";
import { Label, StateCategory, Team, TeamMember, TeamState, User } from "@tracker/tracker-db";

// Every operation in this file is a @tableOperation: the build serves it
// from tracker-db's table through the views here, documents it and makes
// it an MCP tool, so the implementation has no method for any of them.

// ---- People ----

// A person as the workspace's directory shows them.
@source(User)
export abstract class UserView {
  id: Identity.UUID;
  email: Contact.Email;
  name: Identity.Name;
  avatarUrl: Nullable<Network.Url>;
}

export class Users extends Authenticated {
  // The workspace's people, a page at a time, filtered by name or email.
  @rest(HttpMethod.GET, "users")
  @paginated({ defaultLimit: 50, maxLimit: 200, defaultSort: "name" })
  @tableOperation()
  listUsers(sort: SortBy<UserView, ["name", "email"]>, filter: FilterBy<UserView, ["name", "email"]>): UserView[] {
    throw new Error("schema declaration only");
  }

  // One person.
  @rest(HttpMethod.GET, "users/{id}")
  @tableOperation()
  getUser(id: Identity.UUID): UserView {
    throw new Error("schema declaration only");
  }
}

// ---- Teams ----

// A team as the API shows it, with who may see it: everyone, or the
// people and teams audienceNamed lists.
@source(Team)
export abstract class TeamView {
  id: Identity.UUID;
  key: Identity.Slug;
  name: Identity.Name;
  description: Nullable<string>;
  audience: string;
  audienceNamed: Nullable<Identity.UUID[]>;
  createdAt: Temporal.DateTime;
  createdBy: Identity.UUID;
}

@source(Team)
export abstract class CreateTeamInput {
  key: Identity.Slug;
  name: Identity.Name;
  description: Nullable<string>;
}

// What may change of a team. Setting audience to "named" and audienceNamed
// to the team's own id makes it private: its members alone see it and its
// issues.
@source(Team)
export abstract class UpdateTeamInput {
  name: Nullable<Identity.Name>;
  description: Nullable<string>;
  audience: Nullable<string>;
  audienceNamed: Nullable<Identity.UUID[]>;
}

export class Teams extends Authenticated {
  // The teams the caller sees.
  @rest(HttpMethod.GET, "teams")
  @requirePermission(["teams.read"])
  @paginated({ defaultLimit: 50, maxLimit: 200, defaultSort: "name" })
  @tableOperation()
  listTeams(sort: SortBy<TeamView, ["name", "key", "createdAt"]>, filter: FilterBy<TeamView, ["key", "name"]>): TeamView[] {
    throw new Error("schema declaration only");
  }

  // One team.
  @rest(HttpMethod.GET, "teams/{id}")
  @requirePermission(["teams.read"])
  @tableOperation()
  getTeam(id: Identity.UUID): TeamView {
    throw new Error("schema declaration only");
  }

  // A new team.
  @rest(HttpMethod.POST, "teams")
  @requirePermission(["teams.write"])
  @tableOperation()
  createTeam(input: CreateTeamInput): TeamView {
    throw new Error("schema declaration only");
  }

  // Renames a team, or changes who may see it.
  @rest(HttpMethod.PATCH, "teams/{id}")
  @requirePermission(["teams.write"])
  @tableOperation()
  updateTeam(id: Identity.UUID, input: UpdateTeamInput): TeamView {
    throw new Error("schema declaration only");
  }

  // Deletes a team with no issues.
  @rest(HttpMethod.DELETE, "teams/{id}")
  @requirePermission(["teams.write"])
  @mcp({ handle: "delete_team", invocationPolicy: "ask" })
  @tableOperation()
  deleteTeam(id: Identity.UUID): TeamView {
    throw new Error("schema declaration only");
  }
}

// A membership: a person, or a team nested in the team. The build fills
// the table, whose team is an id and no relation, so its routes are not
// nested under the team's.
@source(TeamMember)
export abstract class TeamMemberView {
  id: Identity.UUID;
  team: Identity.UUID;
  member: Identity.UUID;
  createdAt: Temporal.DateTime;
}

@source(TeamMember)
export abstract class AddTeamMemberInput {
  team: Identity.UUID;
  member: Identity.UUID;
}

export class TeamMembers extends Authenticated {
  // The memberships: filter by team for a team's members, by member for a
  // person's teams.
  @rest(HttpMethod.GET, "team-members")
  @requirePermission(["teams.read"])
  @paginated({ defaultLimit: 100, maxLimit: 500 })
  @tableOperation()
  listTeamMembers(filter: FilterBy<TeamMemberView, ["team", "member"]>): TeamMemberView[] {
    throw new Error("schema declaration only");
  }

  // Adds a person, or a team, to a team.
  @rest(HttpMethod.POST, "team-members")
  @requirePermission(["teams.write"])
  @tableOperation()
  addTeamMember(input: AddTeamMemberInput): TeamMemberView {
    throw new Error("schema declaration only");
  }

  // Removes a member from a team.
  @rest(HttpMethod.DELETE, "team-members/{id}")
  @requirePermission(["teams.write"])
  @tableOperation()
  removeTeamMember(id: Identity.UUID): TeamMemberView {
    throw new Error("schema declaration only");
  }
}

// ---- A team's named states ----

@source(TeamState)
export abstract class TeamStateView {
  id: Identity.UUID;
  teamId: Identity.UUID;
  name: Identity.Name;
  category: StateCategory;
  color: Nullable<Design.Color>;
  position: Ordering.Rank;
}

@source(TeamState)
export abstract class CreateTeamStateInput {
  name: Identity.Name;
  category: StateCategory;
  color: Nullable<Design.Color>;
  position: Nullable<Ordering.Rank>;
}

@source(TeamState)
export abstract class UpdateTeamStateInput {
  name: Nullable<Identity.Name>;
  category: Nullable<StateCategory>;
  color: Nullable<Design.Color>;
  position: Nullable<Ordering.Rank>;
}

export class TeamStates extends Authenticated {
  // A team's named states, in board order.
  @rest(HttpMethod.GET, "teams/{teamId}/states")
  @requirePermission(["teams.read"])
  @paginated({ defaultLimit: 50, maxLimit: 200, defaultSort: "position" })
  @tableOperation()
  listTeamStates(teamId: Identity.UUID, sort: SortBy<TeamStateView, ["position", "name"]>, filter: FilterBy<TeamStateView, ["category"]>): TeamStateView[] {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "teams/{teamId}/states")
  @requirePermission(["teams.write"])
  @tableOperation()
  createTeamState(teamId: Identity.UUID, input: CreateTeamStateInput): TeamStateView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.PATCH, "teams/{teamId}/states/{id}")
  @requirePermission(["teams.write"])
  @tableOperation()
  updateTeamState(teamId: Identity.UUID, id: Identity.UUID, input: UpdateTeamStateInput): TeamStateView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.DELETE, "teams/{teamId}/states/{id}")
  @requirePermission(["teams.write"])
  @tableOperation()
  deleteTeamState(teamId: Identity.UUID, id: Identity.UUID): TeamStateView {
    throw new Error("schema declaration only");
  }
}

// ---- Labels ----

@source(Label)
export abstract class LabelView {
  id: Identity.UUID;
  name: Identity.Name;
  color: Nullable<Design.Color>;
  description: Nullable<string>;
  teamId: Nullable<Identity.UUID>;
}

@source(Label)
export abstract class CreateLabelInput {
  name: Identity.Name;
  color: Nullable<Design.Color>;
  description: Nullable<string>;
  teamId: Nullable<Identity.UUID>;
}

@source(Label)
export abstract class UpdateLabelInput {
  name: Nullable<Identity.Name>;
  color: Nullable<Design.Color>;
  description: Nullable<string>;
}

export class Labels extends Authenticated {
  // The labels, by name; filter by teamId for one team's.
  @rest(HttpMethod.GET, "labels")
  @requirePermission(["labels.read"])
  @paginated({ defaultLimit: 100, maxLimit: 500, defaultSort: "name" })
  @tableOperation()
  listLabels(sort: SortBy<LabelView, ["name"]>, filter: FilterBy<LabelView, ["name", "teamId"]>): LabelView[] {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "labels")
  @requirePermission(["labels.write"])
  @tableOperation()
  createLabel(input: CreateLabelInput): LabelView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.PATCH, "labels/{id}")
  @requirePermission(["labels.write"])
  @tableOperation()
  updateLabel(id: Identity.UUID, input: UpdateLabelInput): LabelView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.DELETE, "labels/{id}")
  @requirePermission(["labels.write"])
  @tableOperation()
  deleteLabel(id: Identity.UUID): LabelView {
    throw new Error("schema declaration only");
  }

  // Folds one label into another: every issue that carried it carries the
  // other, and the label is gone. Hand-written over the repository's
  // mergeInto: the TypeScript generator refuses a merge @tableOperation,
  // which check passes.
  @docs({ title: "Merge a label", description: "Folds the label into another: every issue that carried it carries the other, and the label is gone.", capability: "labels.merge", lifecycle: "active", visibility: "public" })
  @mcp({ handle: "merge_label", invocationPolicy: "ask" })
  @rest(HttpMethod.POST, "labels/{id}/merge/{into}")
  @requirePermission(["labels.write"])
  mergeLabel(id: Identity.UUID, into: Identity.UUID): LabelView {
    throw new Error("schema declaration only");
  }
}
