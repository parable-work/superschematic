import { Generic, Identity, Temporal, Text } from "superscalar";
import { Default, Nullable, Validate } from "@superschematic/schema";
import {
  AutoGenerate,
  Comments,
  Dependencies,
  Numbering,
  Reactions,
  Relation,
  Revisions,
  Timers,
  Workflow,
  attachments,
  audience,
  calendarSource,
  enqueueOnChange,
  event,
  index,
  key,
  queue,
  references,
  searchField,
  searchable
} from "@superschematic/db";
import { User } from "./identity.schema";
import { Label, Team, TeamState } from "./teams.schema";
import { Cycle, Project, ProjectMilestone } from "./planning.schema";
import { FileReleased, ReferenceCleared, SearchIndexing } from "./platform.schema";
import { issueFlow } from "./flows";

// An issue that was assigned, and one whose status moved: the database
// enqueues each in the transaction of the write, whatever makes it. Their
// workers raise the events the notifier routes.
@queue({ retries: 5, backoff: "10s" })
export abstract class IssueAssigned {
  issueId: Identity.UUID;
}

@queue({ retries: 5, backoff: "10s" })
export abstract class IssueMoved {
  issueId: Identity.UUID;
}

// An issue of a team. Everything below is a declaration: the tracker has
// no SQL and no handler for any of it.
//
// - number is a Numbering: 1, 2, 3 within its team, taken in the create's
//   transaction, so ENG-12 is the team's key and this.
// - status is a Workflow: only its transition moves it.
// - Comments keeps its conversation: threads, edits, reactions, mentions,
//   each reader's unread count and the threads they follow.
// - Dependencies keeps what blocks it; a blocked issue is not done.
// - Revisions keeps every change of its fields: its activity.
// - Reactions close a parent once every sub-issue is done, and start an
//   issue's project when the issue starts.
// - Timers cancel an issue that sat in the backlog for 180 days.
// - @audience shows it to whoever sees its team, so a private team's
//   issues are its members' alone, on every read, write and search.
// - @references and @attachments give it links to any row and files.
// - @searchable puts it in the search across tables.
// - @event names what the notifier tells people about it.
// - A delete keeps the row, deletedAt stamped: the trash.
@audience<Issue>({ inheritFrom: "team" })
@references<Issue>({ cleared: ReferenceCleared })
@attachments<Issue>({ released: FileReleased, maxFileBytes: 26214400 })
@searchable<Issue>({ title: "title", body: "description", scope: "team", queue: SearchIndexing })
@calendarSource<Issue>({ field: "dueDate", title: "title", kind: "due" })
@event<Issue>({ kind: "issue.assigned", payload: ["title", "status"], title: "title" })
@event<Issue>({ kind: "issue.statusChanged", payload: ["title", "status"], title: "title", urgency: "record" })
@enqueueOnChange<IssueAssigned, Issue>(IssueAssigned, {
  on: ["insert", "update"],
  fields: ["assignee"],
  when: [{ field: "assignee", notNull: true }],
  message: { issueId: "id" },
})
@enqueueOnChange<IssueMoved, Issue>(IssueMoved, {
  on: ["update"],
  fields: ["status"],
  message: { issueId: "id" },
})
@index<Issue>(["team", "number"], { unique: true })
@index<Issue>(["team", "status"])
@index<Issue>(["assignee", "status"])
@index<Issue>(["project"])
@index<Issue>(["cycle"])
@index<Issue>(["parent"])
export abstract class Issue
  implements
    Comments<Issue, { events: true; moderatePermission: "issues.moderate"; attachments: { maxBytes: 26214400; schemes: ["attachment"] } }>,
    Dependencies<Issue, { gatedStates: ["done"] }>,
    Revisions<Issue, {}>,
    Reactions<Issue, {
      rules: [
        { when: { allTerminal: { schema: "Issue"; link: "parent"; outcomes: ["success"] } }; then: { transition: "done" } },
        { when: { enters: "in_progress" }; then: { link: "project"; transition: "started" } }
      ];
    }>,
    Timers<Issue, {
      deadlines: {
        stale: { start: { enters: "backlog" }; afterMs: 15552000000; then: { transition: "canceled" } };
      };
      permission: "issues.admin";
    }>
{
  @key
  id: AutoGenerate<Identity.UUID>;

  team: Relation<Team, { onDelete: "RESTRICT" }>;

  number: Numbering<{ format: "{seq}"; scope: { link: "team" } }>;

  @searchField
  title: Validate<string, { minLength: 1; maxLength: 255 }>;

  @searchField
  description: Nullable<Text.Markdown>;

  status: Workflow<typeof issueFlow>;

  state: Nullable<Relation<TeamState, { onDelete: "SET NULL" }>>;

  priority: Default<Validate<Generic.Int64, { min: 0; max: 4 }>, 0>;

  estimate: Nullable<Generic.Int64>;

  dueDate: Nullable<Temporal.Date>;

  assignee: Nullable<Relation<User, { onDelete: "SET NULL" }>>;

  subscribers: Nullable<Identity.UUID[]>;

  project: Nullable<Relation<Project, { onDelete: "SET NULL" }>>;

  milestone: Nullable<Relation<ProjectMilestone, { onDelete: "SET NULL" }>>;

  cycle: Nullable<Relation<Cycle, { onDelete: "SET NULL" }>>;

  parent: Nullable<Relation<Issue, { onDelete: "SET NULL" }>>;

  createdAt: Temporal.DateTime;
  createdBy: Identity.UUID;
  updatedAt: Temporal.DateTime;
  updatedBy: Nullable<Identity.UUID>;
  deletedAt: Nullable<Temporal.DateTime>;
  deletedBy: Nullable<Identity.UUID>;
}

// A label on an issue: one row per issue and label, seen by whoever sees
// the issue.
@audience<IssueLabel>({ inheritFrom: "issue" })
@index<IssueLabel>(["issue", "label"], { unique: true })
@index<IssueLabel>(["label"])
export abstract class IssueLabel {
  @key
  id: AutoGenerate<Identity.UUID>;

  issue: Relation<Issue, { onDelete: "CASCADE" }>;

  label: Relation<Label, { onDelete: "CASCADE" }>;

  createdAt: Temporal.DateTime;
  createdBy: Identity.UUID;
}

// A saved view: a named filter over issues. Its audience is the sharing:
// private to its creator until they show it to everyone, or to the people
// and teams they name.
@audience<SavedView>({ default: "private" })
export abstract class SavedView {
  @key
  id: AutoGenerate<Identity.UUID>;

  name: Identity.Name;

  team: Nullable<Relation<Team, { onDelete: "CASCADE" }>>;

  filter: Generic.JSON;

  sort: Nullable<string>;

  createdAt: Temporal.DateTime;
  createdBy: Identity.UUID;
  updatedAt: Nullable<Temporal.DateTime>;
}
