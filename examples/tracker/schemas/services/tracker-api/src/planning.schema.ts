import { Identity, Ordering, Temporal, Text } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { Authenticated, FilterBy, HttpMethod, SearchQuery, SortBy, paginated, requirePermission, rest, source, tableOperation } from "@superschematic/api";
import { Cycle, Document, Initiative, Project, ProjectHealth, ProjectMilestone, ProjectUpdate } from "@tracker/tracker-db";

// ---- Initiatives ----

@source(Initiative)
export abstract class InitiativeView {
  id: Identity.UUID;
  name: Identity.Name;
  description: Nullable<Text.Markdown>;
  ownerId: Nullable<Identity.UUID>;
  targetDate: Nullable<Temporal.Date>;
}

@source(Initiative)
export abstract class CreateInitiativeInput {
  name: Identity.Name;
  description: Nullable<Text.Markdown>;
  ownerId: Nullable<Identity.UUID>;
  targetDate: Nullable<Temporal.Date>;
}

@source(Initiative)
export abstract class UpdateInitiativeInput {
  name: Nullable<Identity.Name>;
  description: Nullable<Text.Markdown>;
  ownerId: Nullable<Identity.UUID>;
  targetDate: Nullable<Temporal.Date>;
}

export class Initiatives extends Authenticated {
  @rest(HttpMethod.GET, "initiatives")
  @requirePermission(["planning.read"])
  @paginated({ defaultLimit: 50, maxLimit: 200, defaultSort: "name" })
  @tableOperation()
  listInitiatives(sort: SortBy<InitiativeView, ["name", "targetDate"]>): InitiativeView[] {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "initiatives")
  @requirePermission(["planning.write"])
  @tableOperation()
  createInitiative(input: CreateInitiativeInput): InitiativeView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.PATCH, "initiatives/{id}")
  @requirePermission(["planning.write"])
  @tableOperation()
  updateInitiative(id: Identity.UUID, input: UpdateInitiativeInput): InitiativeView {
    throw new Error("schema declaration only");
  }
}

// ---- Projects ----

@source(Project)
export abstract class ProjectView {
  id: Identity.UUID;
  name: Identity.Name;
  description: Nullable<Text.Markdown>;
  status: string;
  initiativeId: Nullable<Identity.UUID>;
  leadId: Nullable<Identity.UUID>;
  startDate: Nullable<Temporal.Date>;
  targetDate: Nullable<Temporal.Date>;
  createdAt: Temporal.DateTime;
  createdBy: Identity.UUID;
}

@source(Project)
export abstract class CreateProjectInput {
  name: Identity.Name;
  description: Nullable<Text.Markdown>;
  status: Nullable<string>;
  initiativeId: Nullable<Identity.UUID>;
  leadId: Nullable<Identity.UUID>;
  startDate: Nullable<Temporal.Date>;
  targetDate: Nullable<Temporal.Date>;
}

@source(Project)
export abstract class UpdateProjectInput {
  name: Nullable<Identity.Name>;
  description: Nullable<Text.Markdown>;
  initiativeId: Nullable<Identity.UUID>;
  leadId: Nullable<Identity.UUID>;
  startDate: Nullable<Temporal.Date>;
  targetDate: Nullable<Temporal.Date>;
}

export class Projects extends Authenticated {
  // The projects, searched by name and description.
  @rest(HttpMethod.GET, "projects")
  @requirePermission(["planning.read"])
  @paginated({ defaultLimit: 50, maxLimit: 200, defaultSort: "name" })
  @tableOperation()
  listProjects(
    q: SearchQuery<string>,
    sort: SortBy<ProjectView, ["name", "targetDate", "createdAt"]>,
    filter: FilterBy<ProjectView, ["status", "leadId", "initiativeId", "targetDate"]>
  ): ProjectView[] {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "projects/{id}")
  @requirePermission(["planning.read"])
  @tableOperation()
  getProject(id: Identity.UUID): ProjectView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "projects")
  @requirePermission(["planning.write"])
  @tableOperation()
  createProject(input: CreateProjectInput): ProjectView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.PATCH, "projects/{id}")
  @requirePermission(["planning.write"])
  @tableOperation()
  updateProject(id: Identity.UUID, input: UpdateProjectInput): ProjectView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.DELETE, "projects/{id}")
  @requirePermission(["planning.write"])
  @tableOperation()
  deleteProject(id: Identity.UUID): ProjectView {
    throw new Error("schema declaration only");
  }
}

// ---- Milestones, updates and documents of a project ----

@source(ProjectMilestone)
export abstract class MilestoneView {
  id: Identity.UUID;
  projectId: Identity.UUID;
  name: Identity.Name;
  description: Nullable<string>;
  targetDate: Nullable<Temporal.Date>;
  position: Ordering.Rank;
}

@source(ProjectMilestone)
export abstract class CreateMilestoneInput {
  name: Identity.Name;
  description: Nullable<string>;
  targetDate: Nullable<Temporal.Date>;
  position: Nullable<Ordering.Rank>;
}

@source(ProjectUpdate)
export abstract class ProjectUpdateView {
  id: Identity.UUID;
  projectId: Identity.UUID;
  health: ProjectHealth;
  body: Text.Markdown;
  createdAt: Temporal.DateTime;
  createdBy: Identity.UUID;
}

@source(ProjectUpdate)
export abstract class PostProjectUpdateInput {
  health: ProjectHealth;
  body: Text.Markdown;
}

@source(Document)
export abstract class DocumentView {
  id: Identity.UUID;
  projectId: Nullable<Identity.UUID>;
  title: Identity.Name;
  content: Nullable<Text.Markdown>;
  createdAt: Temporal.DateTime;
  createdBy: Identity.UUID;
}

@source(Document)
export abstract class CreateDocumentInput {
  projectId: Nullable<Identity.UUID>;
  title: Identity.Name;
  content: Nullable<Text.Markdown>;
}

@source(Document)
export abstract class UpdateDocumentInput {
  title: Nullable<Identity.Name>;
  content: Nullable<Text.Markdown>;
}

export class ProjectParts extends Authenticated {
  @rest(HttpMethod.GET, "projects/{projectId}/milestones")
  @requirePermission(["planning.read"])
  @paginated({ defaultLimit: 50, maxLimit: 200, defaultSort: "position" })
  @tableOperation()
  listMilestones(projectId: Identity.UUID, sort: SortBy<MilestoneView, ["position", "targetDate"]>): MilestoneView[] {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "projects/{projectId}/milestones")
  @requirePermission(["planning.write"])
  @tableOperation()
  createMilestone(projectId: Identity.UUID, input: CreateMilestoneInput): MilestoneView {
    throw new Error("schema declaration only");
  }

  // A project's status updates, newest first.
  @rest(HttpMethod.GET, "projects/{projectId}/updates")
  @requirePermission(["planning.read"])
  @paginated({ defaultLimit: 20, maxLimit: 100, defaultSort: "-createdAt" })
  @tableOperation()
  listProjectUpdates(projectId: Identity.UUID, sort: SortBy<ProjectUpdateView, ["createdAt"]>, filter: FilterBy<ProjectUpdateView, ["health"]>): ProjectUpdateView[] {
    throw new Error("schema declaration only");
  }

  // Posts how a project is going.
  @rest(HttpMethod.POST, "projects/{projectId}/updates")
  @requirePermission(["planning.write"])
  @tableOperation()
  postProjectUpdate(projectId: Identity.UUID, input: PostProjectUpdateInput): ProjectUpdateView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "documents")
  @requirePermission(["planning.read"])
  @paginated({ defaultLimit: 50, maxLimit: 200, defaultSort: "title" })
  @tableOperation()
  listDocuments(sort: SortBy<DocumentView, ["title", "createdAt"]>, filter: FilterBy<DocumentView, ["projectId"]>): DocumentView[] {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "documents")
  @requirePermission(["planning.write"])
  @tableOperation()
  createDocument(input: CreateDocumentInput): DocumentView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.PATCH, "documents/{id}")
  @requirePermission(["planning.write"])
  @tableOperation()
  updateDocument(id: Identity.UUID, input: UpdateDocumentInput): DocumentView {
    throw new Error("schema declaration only");
  }
}

// ---- Cycles ----

@source(Cycle)
export abstract class CycleView {
  id: Identity.UUID;
  teamId: Identity.UUID;
  name: Identity.Name;
  startsAt: Temporal.DateTime;
  endsAt: Temporal.DateTime;
  status: string;
}

@source(Cycle)
export abstract class CreateCycleInput {
  name: Identity.Name;
  startsAt: Temporal.DateTime;
  endsAt: Temporal.DateTime;
}

@source(Cycle)
export abstract class UpdateCycleInput {
  name: Nullable<Identity.Name>;
  startsAt: Nullable<Temporal.DateTime>;
  endsAt: Nullable<Temporal.DateTime>;
}

export class Cycles extends Authenticated {
  // A team's cycles, by start.
  @rest(HttpMethod.GET, "teams/{teamId}/cycles")
  @requirePermission(["planning.read"])
  @paginated({ defaultLimit: 50, maxLimit: 200, defaultSort: "-startsAt" })
  @tableOperation()
  listCycles(teamId: Identity.UUID, sort: SortBy<CycleView, ["startsAt", "endsAt"]>, filter: FilterBy<CycleView, ["status", "startsAt", "endsAt"]>): CycleView[] {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "cycles/{id}")
  @requirePermission(["planning.read"])
  @tableOperation()
  getCycle(id: Identity.UUID): CycleView {
    throw new Error("schema declaration only");
  }

  // Plans a cycle. It starts and ends by itself, at startsAt and endsAt.
  @rest(HttpMethod.POST, "teams/{teamId}/cycles")
  @requirePermission(["planning.write"])
  @tableOperation()
  createCycle(teamId: Identity.UUID, input: CreateCycleInput): CycleView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.PATCH, "cycles/{id}")
  @requirePermission(["planning.write"])
  @tableOperation()
  updateCycle(id: Identity.UUID, input: UpdateCycleInput): CycleView {
    throw new Error("schema declaration only");
  }
}
