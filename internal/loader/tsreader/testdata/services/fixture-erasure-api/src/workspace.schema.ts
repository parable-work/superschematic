import { Identity } from "superscalar";
import { HttpMethod, auth, erasureOperations, requirePermission, rest, source, tableOperation } from "@superschematic/api";
import { Person, Workspace } from "@schemas/fixture-erasure-db";

// A workspace as its members see it.
@source(Workspace)
export abstract class WorkspaceView {
  id: Identity.UUID;
  name: string;
}

export class WorkspaceOperations {
  // Reads a workspace.
  @auth
  @rest(HttpMethod.GET, "workspaces/{id}")
  @tableOperation()
  getWorkspace(_id: Identity.UUID): WorkspaceView {
    throw new Error("schema declaration only");
  }
}

// Erases a workspace, for an operator who holds the default permission.
@erasureOperations(Workspace)
export abstract class WorkspaceErasure {}

// Erases a person, for an operator who holds the class's own permission.
@erasureOperations(Person)
@requirePermission(["people.erase"])
export abstract class PersonErasure {}
