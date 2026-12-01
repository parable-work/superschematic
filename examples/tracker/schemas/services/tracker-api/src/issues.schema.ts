import { Generic, Identity, Temporal, Text } from "superscalar";
import { Nullable, Validate } from "@superschematic/schema";
import { Authenticated, FilterBy, HttpMethod, SearchQuery, SortBy, idempotent, mcp, paginated, requirePermission, rest, source, tableOperation } from "@superschematic/api";
import { Issue, IssueLabel, SavedView } from "@tracker/tracker-db";

// ---- Issues ----

// An issue as the API shows it. number is its number within its team, so
// its identifier is the team's key and this, ENG-12.
@source(Issue)
export abstract class IssueView {
  id: Identity.UUID;
  teamId: Identity.UUID;
  number: Nullable<string>;
  title: Validate<string, { maxLength: 255 }>;
  description: Nullable<Text.Markdown>;
  status: string;
  stateId: Nullable<Identity.UUID>;
  priority: Generic.Int64;
  estimate: Nullable<Generic.Int64>;
  dueDate: Nullable<Temporal.Date>;
  assigneeId: Nullable<Identity.UUID>;
  subscribers: Nullable<Identity.UUID[]>;
  projectId: Nullable<Identity.UUID>;
  milestoneId: Nullable<Identity.UUID>;
  cycleId: Nullable<Identity.UUID>;
  parentId: Nullable<Identity.UUID>;
  createdAt: Temporal.DateTime;
  createdBy: Identity.UUID;
  updatedAt: Temporal.DateTime;
}

// What a caller sets to file an issue under a team. status is the state it
// starts in, when that is not the backlog: triage, todo or in_progress.
@source(Issue)
export abstract class CreateIssueInput {
  title: Validate<string, { minLength: 1; maxLength: 255 }>;
  description: Nullable<Text.Markdown>;
  status: Nullable<string>;
  stateId: Nullable<Identity.UUID>;
  priority: Nullable<Validate<Generic.Int64, { min: 0; max: 4 }>>;
  estimate: Nullable<Generic.Int64>;
  dueDate: Nullable<Temporal.Date>;
  assigneeId: Nullable<Identity.UUID>;
  subscribers: Nullable<Identity.UUID[]>;
  projectId: Nullable<Identity.UUID>;
  milestoneId: Nullable<Identity.UUID>;
  cycleId: Nullable<Identity.UUID>;
  parentId: Nullable<Identity.UUID>;
}

// What a caller may change of an issue. Its status moves through
// issue_status_transition, and its team stays.
@source(Issue)
export abstract class UpdateIssueInput {
  title: Nullable<Validate<string, { minLength: 1; maxLength: 255 }>>;
  description: Nullable<Text.Markdown>;
  stateId: Nullable<Identity.UUID>;
  priority: Nullable<Validate<Generic.Int64, { min: 0; max: 4 }>>;
  estimate: Nullable<Generic.Int64>;
  dueDate: Nullable<Temporal.Date>;
  assigneeId: Nullable<Identity.UUID>;
  subscribers: Nullable<Identity.UUID[]>;
  projectId: Nullable<Identity.UUID>;
  milestoneId: Nullable<Identity.UUID>;
  cycleId: Nullable<Identity.UUID>;
  parentId: Nullable<Identity.UUID>;
}

export class Issues extends Authenticated {
  // Every issue the caller sees, newest first unless sorted, searched by
  // its text and filtered by its fields: status, priority, assignee,
  // project, cycle, parent, who filed it, and its dates.
  @rest(HttpMethod.GET, "issues")
  @requirePermission(["issues.read"])
  @paginated({ defaultLimit: 50, maxLimit: 200, defaultSort: "-createdAt" })
  @tableOperation()
  listIssues(
    q: SearchQuery<Validate<string, { maxLength: 200 }>>,
    sort: SortBy<IssueView, ["createdAt", "updatedAt", "priority", "dueDate", "estimate", "title"]>,
    filter: FilterBy<IssueView, ["teamId", "status", "priority", "estimate", "assigneeId", "projectId", "milestoneId", "cycleId", "parentId", "stateId", "createdBy", "dueDate", "createdAt", "updatedAt", "title", "number"]>
  ): IssueView[] {
    throw new Error("schema declaration only");
  }

  // One team's issues.
  @rest(HttpMethod.GET, "teams/{teamId}/issues")
  @requirePermission(["issues.read"])
  @paginated({ defaultLimit: 50, maxLimit: 200, defaultSort: "-createdAt" })
  @tableOperation()
  listTeamIssues(
    teamId: Identity.UUID,
    q: SearchQuery<Validate<string, { maxLength: 200 }>>,
    sort: SortBy<IssueView, ["createdAt", "updatedAt", "priority", "dueDate", "estimate", "title"]>,
    filter: FilterBy<IssueView, ["status", "priority", "assigneeId", "projectId", "cycleId", "parentId", "createdBy", "dueDate", "number"]>
  ): IssueView[] {
    throw new Error("schema declaration only");
  }

  // An issue's sub-issues.
  @rest(HttpMethod.GET, "issues/{parentId}/sub-issues")
  @requirePermission(["issues.read"])
  @paginated({ defaultLimit: 50, maxLimit: 200, defaultSort: "createdAt" })
  @tableOperation()
  listSubIssues(parentId: Identity.UUID, sort: SortBy<IssueView, ["createdAt", "priority"]>, filter: FilterBy<IssueView, ["status"]>): IssueView[] {
    throw new Error("schema declaration only");
  }

  // The issues assigned to the caller.
  @rest(HttpMethod.GET, "my/issues")
  @requirePermission(["issues.read"])
  @paginated({ defaultLimit: 50, maxLimit: 200, defaultSort: "-updatedAt" })
  @tableOperation({ by: ["assigneeId"] })
  listMyIssues(sort: SortBy<IssueView, ["updatedAt", "priority", "dueDate"]>, filter: FilterBy<IssueView, ["status", "priority", "teamId", "projectId", "cycleId"]>): IssueView[] {
    throw new Error("schema declaration only");
  }

  // The issues the caller subscribes to.
  @rest(HttpMethod.GET, "watching/issues")
  @requirePermission(["issues.read"])
  @paginated({ defaultLimit: 50, maxLimit: 200, defaultSort: "-updatedAt" })
  @tableOperation({ by: ["subscribers"] })
  listWatchedIssues(sort: SortBy<IssueView, ["updatedAt"]>, filter: FilterBy<IssueView, ["status"]>): IssueView[] {
    throw new Error("schema declaration only");
  }

  // One issue.
  @rest(HttpMethod.GET, "issues/{id}")
  @requirePermission(["issues.read"])
  @tableOperation()
  getIssue(id: Identity.UUID): IssueView {
    throw new Error("schema declaration only");
  }

  // Files an issue under a team. It takes the team's next number. A client
  // that retries with its Idempotency-Key gets the issue it filed.
  @rest(HttpMethod.POST, "teams/{teamId}/issues")
  @requirePermission(["issues.write"])
  @idempotent()
  @tableOperation()
  createIssue(teamId: Identity.UUID, input: CreateIssueInput): IssueView {
    throw new Error("schema declaration only");
  }

  // Changes an issue's fields: assign it, plan it into a project or a
  // cycle, give it a parent, a priority, an estimate, a due date.
  @rest(HttpMethod.PATCH, "issues/{id}")
  @requirePermission(["issues.write"])
  @tableOperation()
  updateIssue(id: Identity.UUID, input: UpdateIssueInput): IssueView {
    throw new Error("schema declaration only");
  }

  // Moves an issue to the trash, and answers it as it was.
  @rest(HttpMethod.DELETE, "issues/{id}")
  @requirePermission(["issues.write"])
  @mcp({ handle: "delete_issue", invocationPolicy: "ask" })
  @tableOperation()
  deleteIssue(id: Identity.UUID): IssueView {
    throw new Error("schema declaration only");
  }
}

// ---- Labels on issues ----

@source(IssueLabel)
export abstract class IssueLabelView {
  id: Identity.UUID;
  issueId: Identity.UUID;
  labelId: Identity.UUID;
}

@source(IssueLabel)
export abstract class AddIssueLabelInput {
  labelId: Identity.UUID;
}

export class IssueLabels extends Authenticated {
  // The labels an issue carries.
  @rest(HttpMethod.GET, "issues/{issueId}/labels")
  @requirePermission(["issues.read"])
  @paginated({ defaultLimit: 100, maxLimit: 200 })
  @tableOperation()
  listIssueLabels(issueId: Identity.UUID): IssueLabelView[] {
    throw new Error("schema declaration only");
  }

  // The issues that carry a label.
  @rest(HttpMethod.GET, "labels/{labelId}/issues")
  @requirePermission(["issues.read"])
  @paginated({ defaultLimit: 100, maxLimit: 200 })
  @tableOperation()
  listLabelIssues(labelId: Identity.UUID): IssueLabelView[] {
    throw new Error("schema declaration only");
  }

  // Labels an issue.
  @rest(HttpMethod.POST, "issues/{issueId}/labels")
  @requirePermission(["issues.write"])
  @tableOperation()
  addIssueLabel(issueId: Identity.UUID, input: AddIssueLabelInput): IssueLabelView {
    throw new Error("schema declaration only");
  }

  // Takes a label off an issue.
  @rest(HttpMethod.DELETE, "issues/{issueId}/labels/{id}")
  @requirePermission(["issues.write"])
  @tableOperation()
  removeIssueLabel(issueId: Identity.UUID, id: Identity.UUID): IssueLabelView {
    throw new Error("schema declaration only");
  }
}

// ---- Saved views ----

// A saved view, with who may see it: private to its creator, everyone, or
// the people and teams audienceNamed lists.
@source(SavedView)
export abstract class SavedViewView {
  id: Identity.UUID;
  name: Identity.Name;
  teamId: Nullable<Identity.UUID>;
  filter: Generic.JSON;
  sort: Nullable<string>;
  audience: string;
  audienceNamed: Nullable<Identity.UUID[]>;
  createdAt: Temporal.DateTime;
  createdBy: Identity.UUID;
}

@source(SavedView)
export abstract class CreateSavedViewInput {
  name: Identity.Name;
  teamId: Nullable<Identity.UUID>;
  filter: Generic.JSON;
  sort: Nullable<string>;
  audience: Nullable<string>;
  audienceNamed: Nullable<Identity.UUID[]>;
}

@source(SavedView)
export abstract class UpdateSavedViewInput {
  name: Nullable<Identity.Name>;
  filter: Nullable<Generic.JSON>;
  sort: Nullable<string>;
  audience: Nullable<string>;
  audienceNamed: Nullable<Identity.UUID[]>;
}

export class Views extends Authenticated {
  // The views the caller sees: their own, and the ones shared with them.
  @rest(HttpMethod.GET, "views")
  @requirePermission(["views.read"])
  @paginated({ defaultLimit: 50, maxLimit: 200, defaultSort: "name" })
  @tableOperation()
  listViews(sort: SortBy<SavedViewView, ["name", "createdAt"]>, filter: FilterBy<SavedViewView, ["teamId", "createdBy"]>): SavedViewView[] {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "views")
  @requirePermission(["views.write"])
  @tableOperation()
  createView(input: CreateSavedViewInput): SavedViewView {
    throw new Error("schema declaration only");
  }

  // Changes a view of the caller's own.
  @rest(HttpMethod.PATCH, "views/{id}")
  @requirePermission(["views.write"])
  @tableOperation({ by: ["createdBy"] })
  updateView(id: Identity.UUID, input: UpdateSavedViewInput): SavedViewView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.DELETE, "views/{id}")
  @requirePermission(["views.write"])
  @tableOperation({ by: ["createdBy"] })
  deleteView(id: Identity.UUID): SavedViewView {
    throw new Error("schema declaration only");
  }
}
