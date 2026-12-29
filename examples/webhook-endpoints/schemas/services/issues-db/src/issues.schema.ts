import { Identity, Temporal } from "superscalar";
import { Default, Nullable, Validate } from "@superschematic/schema";
import { AutoGenerate, audience, event, key } from "@superschematic/db";

export enum IssueStatus {
  Open = "open",
  Closed = "closed"
}

// An issue. A write raises its event in its own transaction: no handler says
// so, and no change goes untold.
//
// @audience: an issue is everyone's unless its opener makes it private. An
// endpoint is sent what its owner may read, so a private issue's events go to
// its opener's endpoints alone.
@audience<Issue>({ owner: "createdBy" })
@event<Issue>({ kind: "issue.opened", title: "title", raise: { on: ["insert"] } })
@event<Issue>({ kind: "issue.changed", title: "title", raise: { on: ["update"], fields: ["title", "status"] } })
export abstract class Issue {
  @key
  id: AutoGenerate<Identity.UUID>;

  title: Validate<string, { minLength: 1; maxLength: 200 }>;

  status: Default<IssueStatus, "open">;

  createdAt: Temporal.DateTime;
  createdBy: Nullable<Identity.UUID>;
  updatedAt: Temporal.DateTime;
}
