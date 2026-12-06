import { Generic, Identity } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { Authenticated, HttpMethod, auth, behaviorOperations, rest, source, tableOperation } from "@superschematic/api";
import { Issue, Team, TeamState, TeamStateCategory } from "@schemas/fixture-workflow-named-db";

// An issue's status operations (#817), for any signed-in caller: transition
// takes state, a named state's key, in place of to, and the core decides
// who may make each move.
@behaviorOperations(Issue)
@auth
export abstract class IssueActions {}

// A team as the API shows it.
@source(Team)
export abstract class TeamView {
  id: Identity.UUID;
  name: string;
}

// What a caller sets to create a team.
@source(Team)
export abstract class CreateTeamInput {
  name: string;
}

// A team's named state as the API shows it.
@source(TeamState)
export abstract class TeamStateView {
  id: Identity.UUID;
  teamId: Identity.UUID;
  name: string;
  category: TeamStateCategory;
  position: Generic.Int64;
}

// What a caller sets to name a state of the team the path names.
@source(TeamState)
export abstract class CreateTeamStateInput {
  name: string;
  category: TeamStateCategory;
  position: Generic.Int64;
}

// An issue as the API shows it: where its status Workflow stands, and the
// named state it is in, which only the Workflow's operations change.
@source(Issue)
export abstract class IssueView {
  id: Identity.UUID;
  teamId: Identity.UUID;
  title: string;
  status: string;
  stateId: Nullable<Identity.UUID>;
}

// What a caller sets to create an issue under a team: its title and, when
// it starts in one, a named state of the initial state's category (#817).
@source(Issue)
export abstract class CreateIssueInput {
  title: string;
  stateId: Nullable<Identity.UUID>;
}

export class Teams extends Authenticated {
  // A new team.
  @rest(HttpMethod.POST, "teams")
  @tableOperation()
  createTeam(input: CreateTeamInput): TeamView {
    throw new Error("schema declaration only");
  }

  // A new named state of the team the path names.
  @rest(HttpMethod.POST, "teams/{teamId}/states")
  @tableOperation()
  createTeamState(teamId: Identity.UUID, input: CreateTeamStateInput): TeamStateView {
    throw new Error("schema declaration only");
  }
}

export class Issues extends Authenticated {
  // A new issue of the team the path names. A body that names a state
  // reaches the behaviors' core as it is: the issue starts in a named state
  // of the initial state's category, and any other is refused (#817).
  @rest(HttpMethod.POST, "teams/{teamId}/issues")
  @tableOperation()
  createIssue(teamId: Identity.UUID, input: CreateIssueInput): IssueView {
    throw new Error("schema declaration only");
  }

  // One issue.
  @rest(HttpMethod.GET, "issues/{id}")
  @tableOperation()
  getIssue(id: Identity.UUID): IssueView {
    throw new Error("schema declaration only");
  }
}
