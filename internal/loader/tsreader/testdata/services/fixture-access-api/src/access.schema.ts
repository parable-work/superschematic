import { Identity, Temporal } from "superscalar";
import { Nullable, Validate } from "@superschematic/schema";
import {
  Authenticated,
  accessGrantsOperations,
  FilterBy,
  HttpMethod,
  SearchQuery,
  decrypted,
  paginated,
  requirePermission,
  rest,
  source,
  tableOperation
} from "@superschematic/api";
import { AccessEntry, Contract, Document, Folder, Grant, Request, TeamMember, Unit } from "@schemas/fixture-access-db";

// A folder, with who may see it.
@source(Folder)
export abstract class FolderView {
  id: Identity.UUID;
  name: string;
  owner: Identity.UUID;
  audience: string;
  audienceNamed: Nullable<Identity.UUID[]>;
}

// What a caller sets to make a folder: it owns it.
@source(Folder)
export abstract class CreateFolderInput {
  name: string;
  owner: Identity.UUID;
  audience: Nullable<string>;
  audienceNamed: Nullable<Identity.UUID[]>;
}

// What a caller may change of a folder: its name and who may see it.
@source(Folder)
export abstract class UpdateFolderInput {
  name: Nullable<string>;
  audience: Nullable<string>;
  audienceNamed: Nullable<Identity.UUID[]>;
}

// A document, with who may see it and what an agent run may do with it.
@source(Document)
export abstract class DocumentView {
  id: Identity.UUID;
  folderId: Nullable<Identity.UUID>;
  title: string;
  audience: string;
  agentAccess: string;
  createdBy: Identity.UUID;
}

// What a caller sets to write a document.
@source(Document)
export abstract class CreateDocumentInput {
  folderId: Nullable<Identity.UUID>;
  title: string;
  audience: Nullable<string>;
  audienceNamed: Nullable<Identity.UUID[]>;
  agentAccess: Nullable<string>;
}

// What a caller may change of a document.
@source(Document)
export abstract class UpdateDocumentInput {
  title: Nullable<string>;
  audience: Nullable<string>;
  agentAccess: Nullable<string>;
}

// A contract, its terms opened only for a caller who may reveal them.
@source(Contract)
export abstract class ContractView {
  id: Identity.UUID;
  name: string;
  status: string;
  @decrypted({ permission: "contracts.reveal" })
  terms: Nullable<string>;
}

// A unit of a contract.
@source(Unit)
export abstract class UnitView {
  id: Identity.UUID;
  name: string;
  contractId: Identity.UUID;
}

// A request about a unit.
@source(Request)
export abstract class RequestView {
  id: Identity.UUID;
  unitId: Identity.UUID;
  title: string;
}

// What a caller sets to make a request of the unit the path names.
@source(Request)
export abstract class CreateRequestInput {
  title: Validate<string, { minLength: 1 }>;
}

// A grant of the database's @accessGrants table, whose fields the build
// fills, without the hash of its token.
@source(Grant)
export abstract class GrantView {
  id: Identity.UUID;
  holder: Identity.UUID;
  holderKind: string;
  role: string;
  targetType: string;
  targetId: Identity.UUID;
  startsAt: Temporal.DateTime;
  endsAt: Nullable<Temporal.DateTime>;
  revokedAt: Nullable<Temporal.DateTime>;
}

// A row of the database's @accessLog table, whose fields the build fills.
@source(AccessEntry)
export abstract class AccessEntryView {
  id: Identity.UUID;
  at: Temporal.DateTime;
  kind: string;
  principal: Nullable<string>;
  principalKind: Nullable<string>;
  operation: Nullable<string>;
  targetType: Nullable<string>;
  targetId: Nullable<string>;
  field: Nullable<string>;
}

// A member of a team (#809): team is a relation, so a view reads teamId.
@source(TeamMember)
export abstract class TeamMemberView {
  id: Identity.UUID;
  teamId: Identity.UUID;
  member: Identity.UUID;
}

// What a caller sets to add a member to the team the path names.
@source(TeamMember)
export abstract class AddTeamMemberInput {
  member: Identity.UUID;
}

// What a caller sets to add a member with the team named in the body.
@source(TeamMember)
export abstract class CreateTeamMemberInput {
  teamId: Identity.UUID;
  member: Identity.UUID;
}

export class Folders extends Authenticated {
  // The folders the caller may see.
  @rest(HttpMethod.GET, "folders")
  @paginated()
  @tableOperation()
  listFolders(): FolderView[] {
    throw new Error("schema declaration only");
  }

  // A new folder.
  @rest(HttpMethod.POST, "folders")
  @tableOperation()
  createFolder(input: CreateFolderInput): FolderView {
    throw new Error("schema declaration only");
  }

  // Changes a folder's name or who may see it: its owner alone.
  @rest(HttpMethod.PATCH, "folders/{id}")
  @tableOperation({ by: ["owner"] })
  updateFolder(id: Identity.UUID, input: UpdateFolderInput): FolderView {
    throw new Error("schema declaration only");
  }
}

export class Documents extends Authenticated {
  // The documents the caller may see, searched by their titles, and
  // filtered by their folder's name (#811), of a folder the caller may
  // see.
  @rest(HttpMethod.GET, "documents")
  @paginated()
  @tableOperation()
  listDocuments(q: SearchQuery<string>, filter: FilterBy<DocumentView, [], { folderName: "folder.name" }>): DocumentView[] {
    throw new Error("schema declaration only");
  }

  // One document.
  @rest(HttpMethod.GET, "documents/{id}")
  @tableOperation()
  getDocument(id: Identity.UUID): DocumentView {
    throw new Error("schema declaration only");
  }

  // A new document.
  @rest(HttpMethod.POST, "documents")
  @tableOperation()
  createDocument(input: CreateDocumentInput): DocumentView {
    throw new Error("schema declaration only");
  }

  // Changes a document.
  @rest(HttpMethod.PATCH, "documents/{id}")
  @tableOperation()
  updateDocument(id: Identity.UUID, input: UpdateDocumentInput): DocumentView {
    throw new Error("schema declaration only");
  }
}

export class Contracts extends Authenticated {
  // One contract.
  @rest(HttpMethod.GET, "contracts/{id}")
  @requirePermission(["contracts.read"])
  @tableOperation()
  getContract(id: Identity.UUID): ContractView {
    throw new Error("schema declaration only");
  }

  // The units the caller reaches.
  @rest(HttpMethod.GET, "units")
  @requirePermission(["requests.read"])
  @paginated()
  @tableOperation()
  listUnits(): UnitView[] {
    throw new Error("schema declaration only");
  }
}

export class Requests extends Authenticated {
  // The requests about the units of the contracts the caller is a party
  // to: a row rule through three relations (D108).
  @rest(HttpMethod.GET, "my/requests")
  @requirePermission(["requests.read"])
  @paginated()
  @tableOperation({ by: ["unit.contract.parties.party"], overridePermission: "requests.admin" })
  listMyRequests(): RequestView[] {
    throw new Error("schema declaration only");
  }

  // The requests the caller reaches.
  @rest(HttpMethod.GET, "requests")
  @requirePermission(["requests.read"])
  @paginated()
  @tableOperation()
  listRequests(): RequestView[] {
    throw new Error("schema declaration only");
  }

  // One request.
  @rest(HttpMethod.GET, "requests/{id}")
  @requirePermission(["requests.read"])
  @tableOperation()
  getRequest(id: Identity.UUID): RequestView {
    throw new Error("schema declaration only");
  }

  // A new request about the unit the path names.
  @rest(HttpMethod.POST, "units/{unitId}/requests")
  @requirePermission(["requests.write"])
  @tableOperation()
  createRequest(unitId: Identity.UUID, input: CreateRequestInput): RequestView {
    throw new Error("schema declaration only");
  }
}

export class Access extends Authenticated {
  // The grants, for an administrator of access.
  @rest(HttpMethod.GET, "access/grants")
  @requirePermission(["access.admin"])
  @paginated()
  @tableOperation()
  listGrants(): GrantView[] {
    throw new Error("schema declaration only");
  }

  // The access log, for an administrator of access.
  @rest(HttpMethod.GET, "access/log")
  @requirePermission(["access.admin"])
  @paginated()
  @tableOperation()
  listAccessLog(): AccessEntryView[] {
    throw new Error("schema declaration only");
  }
}

export class Teams extends Authenticated {
  // The members of the team the path names.
  @rest(HttpMethod.GET, "teams/{teamId}/members")
  @paginated()
  @tableOperation()
  listTeamMembers(teamId: Identity.UUID): TeamMemberView[] {
    throw new Error("schema declaration only");
  }

  // Adds a member, a user or another team, to the team the path names.
  @rest(HttpMethod.POST, "teams/{teamId}/members")
  @tableOperation()
  addTeamMember(teamId: Identity.UUID, input: AddTeamMemberInput): TeamMemberView {
    throw new Error("schema declaration only");
  }

  // Removes a member from the team the path names.
  @rest(HttpMethod.DELETE, "teams/{teamId}/members/{id}")
  @tableOperation()
  removeTeamMember(teamId: Identity.UUID, id: Identity.UUID): TeamMemberView {
    throw new Error("schema declaration only");
  }

  // Adds a member with the team named in the body.
  @rest(HttpMethod.POST, "team-members")
  @tableOperation()
  createTeamMember(input: CreateTeamMemberInput): TeamMemberView {
    throw new Error("schema declaration only");
  }
}

// The grants active now (#735): an administrator of access lists every
// one, the owner of a grant's target the grants on it, and a holder its
// own.
@accessGrantsOperations({ permission: "access.admin" })
export abstract class Grants {}
