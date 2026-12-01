import { Generic, Identity } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { Authenticated, HttpMethod, behaviorOperations, behaviorWorker, job, paginated, requirePermission, rest, rowFeatureOperations, source, tableOperation, worker } from "@superschematic/api";
import { Cycle, FileReleased, Issue, IssueAssigned, IssueMoved, NoticeRoute, NoticeWork, Project, ReferenceCleared, SearchIndexing } from "@tracker/tracker-db";

// The operations of what tracker-db's tables compose. Each class has no
// members and no implementation: the build adds a route, an SDK method and
// an MCP tool per operation.

// An issue's status transition, its conversation (post, reply, edit,
// react, pin, resolve, read markers, follows), its blockers, its
// revisions and its deadlines.
@behaviorOperations(Issue)
@requirePermission(["issues.write"])
export abstract class IssueActions {}

// An issue's references to other rows, the rows that point at it, and its
// files, uploaded straight to the bucket.
@rowFeatureOperations(Issue)
@requirePermission(["issues.write"])
export abstract class IssueOperations {}

// A project's status transition.
@behaviorOperations(Project)
@requirePermission(["planning.write"])
export abstract class ProjectActions {}

// A cycle's status transition and its deadlines.
@behaviorOperations(Cycle)
@requirePermission(["planning.write"])
export abstract class CycleActions {}

// ---- Who hears of what ----

// A route of the notifier: the event kind it matches, a filter on the
// record, its recipients, an urgency and an escalation.
@source(NoticeRoute)
export abstract class NoticeRouteView {
  id: Identity.UUID;
  name: string;
  eventKind: string;
  subjectTable: Nullable<string>;
  filter: Nullable<Generic.JSON>;
  recipients: Generic.JSON;
  urgency: Nullable<string>;
  enabled: boolean;
}

@source(NoticeRoute)
export abstract class NoticeRouteInput {
  name: string;
  eventKind: string;
  subjectTable: Nullable<string>;
  filter: Nullable<Generic.JSON>;
  recipients: Generic.JSON;
  urgency: Nullable<string>;
}

export class NoticeRoutes extends Authenticated {
  // The notifier's routes: who hears of which event.
  @rest(HttpMethod.GET, "notifications/routes")
  @requirePermission(["notifications.routes"])
  @paginated()
  @tableOperation()
  listNoticeRoutes(): NoticeRouteView[] {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "notifications/routes")
  @requirePermission(["notifications.routes"])
  @tableOperation()
  createNoticeRoute(input: NoticeRouteInput): NoticeRouteView {
    throw new Error("schema declaration only");
  }
}

// ---- Workers ----

// Runs Issue's queues: the rule that closes a parent once its sub-issues
// are done, the rule that starts an issue's project, the stale deadline,
// and its conversation's mentions and replies, which go to the notifier.
@behaviorWorker(Issue, { concurrency: 2, permissions: ["issues", "planning"] })
export abstract class IssueRules {}

// Runs Project's change queue: a project completes with its issues.
@behaviorWorker(Project, { permissions: ["planning"] })
export abstract class ProjectRules {}

// Runs Cycle's deadlines: a cycle starts at startsAt and completes at
// endsAt.
@behaviorWorker(Cycle, { permissions: ["planning"] })
export abstract class CycleRules {}

// Raise issue.assigned and issue.statusChanged from each change of an
// issue. Each handler is one line of the tracker's hand-written code.
@worker({ queue: IssueAssigned, concurrency: 2 })
export abstract class RaiseAssigned {}

@worker({ queue: IssueMoved, concurrency: 2 })
export abstract class RaiseMoved {}

// Runs the notifier: routes each event, writes each inbox notice and sends
// each delivery. The generated server hands each message to it.
@worker({ queue: NoticeWork, concurrency: 2 })
export abstract class Notify {}

// Keeps the search index current. The generated server hands each message
// to indexSearch.
@worker({ queue: SearchIndexing, concurrency: 2 })
export abstract class IndexSearch {}

// Records a deleted row on each issue that referred to it.
@worker({ queue: ReferenceCleared })
export abstract class HearCleared {}

// Deletes a file's object once no file names it.
@worker({ queue: FileReleased })
export abstract class ReleaseFiles {}

// Reads the text of the files uploaded since its last run, which the
// search then indexes with their issue. Its body is one line of the
// tracker's code: the generated processPendingFiles.
@job({ schedule: "* * * * *", timeout: "2m" })
export abstract class ProcessFiles {}
