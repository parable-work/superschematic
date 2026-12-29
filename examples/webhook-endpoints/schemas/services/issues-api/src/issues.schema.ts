import { Identity, Temporal } from "superscalar";
import { Default, Nullable, Validate } from "@superschematic/schema";
import { Authenticated, HttpMethod, requirePermission, rest, source, tableOperation } from "@superschematic/api";
import { Issue, IssueStatus } from "@issues/issues-db";

@source(Issue)
export abstract class IssueView {
  id: Identity.UUID;
  title: string;
  status: IssueStatus;
  updatedAt: Temporal.DateTime;
}

@source(Issue)
export abstract class OpenIssueInput {
  title: Validate<string, { minLength: 1; maxLength: 200 }>;
  // everyone unless set, or private.
  audience: Nullable<Validate<string, { pattern: "^(everyone|private)$" }>>;
}

@source(Issue)
export abstract class UpdateIssueInput {
  title: Nullable<Validate<string, { minLength: 1; maxLength: 200 }>>;
  status: Nullable<IssueStatus>;
}

export class Issues extends Authenticated {
  // Opens an issue.
  @rest(HttpMethod.POST, "issues")
  @requirePermission(["issues.write"])
  @tableOperation()
  openIssue(input: OpenIssueInput): IssueView {
    throw new Error("schema declaration only");
  }

  // Changes an issue's title or status.
  @rest(HttpMethod.PATCH, "issues/{id}")
  @requirePermission(["issues.write"])
  @tableOperation()
  updateIssue(id: Identity.UUID, input: UpdateIssueInput): IssueView {
    throw new Error("schema declaration only");
  }
}
