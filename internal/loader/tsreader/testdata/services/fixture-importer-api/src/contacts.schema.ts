import { Identity, Temporal } from "superscalar";
import { Nullable, Validate } from "@superschematic/schema";
import {
  Authenticated,
  HttpMethod,
  SortBy,
  auth,
  importer,
  paginated,
  requirePermission,
  rest,
  source,
  tableOperation,
  worker
} from "@superschematic/api";
import { Contact, ContactKind, ImportWork, Label, Member, Team } from "@schemas/fixture-importer-db";

// A team.
@source(Team)
export abstract class TeamView {
  id: Identity.UUID;
  name: string;
}

// What a caller sets to make a team.
@source(Team)
export abstract class CreateTeamInput {
  name: string;
}

// A contact as its readers see it.
@source(Contact)
export abstract class ContactView {
  id: Identity.UUID;
  handle: string;
  name: string;
  note: Nullable<string>;
  score: number;
  vip: boolean;
  kind: Nullable<ContactKind>;
  birthday: Nullable<Temporal.DateTime>;
  tags: Nullable<string[]>;
  teamId: Nullable<Identity.UUID>;
  status: string;
  createdBy: Identity.UUID;
}

// What a caller sets to make a contact, and whom it shares it with.
@source(Contact)
export abstract class CreateContactInput {
  handle: Validate<string, { minLength: 1; maxLength: 40 }>;
  name: Validate<string, { minLength: 1; maxLength: 80 }>;
  note: Nullable<string>;
  audience: Nullable<string>;
  audienceEveryone: Nullable<string>;
  audienceNamed: Nullable<Identity.UUID[]>;
  audienceEdit: Nullable<Identity.UUID[]>;
}

// A member as its readers see it.
@source(Member)
export abstract class MemberView {
  id: Identity.UUID;
  teamId: Identity.UUID;
  externalId: string;
  title: string;
  createdBy: Identity.UUID;
}

// A label as its readers see it.
@source(Label)
export abstract class LabelView {
  code: Identity.Slug;
  title: string;
}

export class Directory extends Authenticated {
  // A new team.
  @rest(HttpMethod.POST, "teams")
  @tableOperation()
  createTeam(input: CreateTeamInput): TeamView {
    throw new Error("schema declaration only");
  }

  // The contacts its caller may read, by handle, and every one of them as a
  // stream, which an import takes back.
  @rest(HttpMethod.GET, "contacts")
  @paginated({ defaultLimit: 50, maxLimit: 100, defaultSort: "handle" })
  @tableOperation({ export: true })
  listContacts(sort: SortBy<ContactView, ["handle"]>): ContactView[] {
    throw new Error("schema declaration only");
  }

  // A new contact.
  @rest(HttpMethod.POST, "contacts")
  @requirePermission(["contacts.write"])
  @tableOperation()
  createContact(input: CreateContactInput): ContactView {
    throw new Error("schema declaration only");
  }

  // Every member.
  @rest(HttpMethod.GET, "members")
  @paginated({ defaultLimit: 50, maxLimit: 100, defaultSort: "externalId" })
  @tableOperation()
  listMembers(sort: SortBy<MemberView, ["externalId"]>): MemberView[] {
    throw new Error("schema declaration only");
  }

  // One label.
  @rest(HttpMethod.GET, "labels/{code}")
  @tableOperation()
  getLabel(code: Identity.Slug): LabelView {
    throw new Error("schema declaration only");
  }
}

// Contacts from a file. The limits are small, for a test to meet them.
@importer<Contact>({
  key: "handle",
  fields: ["handle", "name", "note", "score", "vip", "kind", "birthday", "tags", "about", "teamId", "status"],
  maxBytes: 200000,
  maxLines: 1000,
  maxLineBytes: 2000,
  readPermission: "imports.read"
})
@requirePermission(["contacts.write"])
export abstract class ContactImports {}

// Members from a file, each found by its team and its number there. A line
// changes only a member its importer made.
@importer<Member>({
  key: ["teamId", "externalId"],
  fields: ["teamId", "externalId", "title"],
  by: ["createdBy"],
  overridePermission: "members.admin"
})
@auth
export abstract class MemberImports {}

// Labels from a file, by the code that is their key.
@importer<Label>({ key: "code", fields: ["code", "title"], retention: "1h" })
@auth
export abstract class LabelImports {}

// Settles the lines of every import.
@worker({ queue: ImportWork, concurrency: 2 })
export abstract class RunImports {}
