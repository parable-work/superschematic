import { Identity } from "superscalar";
import { Nullable } from "@superschematic/schema";
import {
  Authenticated,
  FileUpload,
  HttpMethod,
  SortBy,
  paginated,
  requirePermission,
  rest,
  source,
  tableOperation,
  worker
} from "@superschematic/api";
import { ContactImportLine, ContactsUploaded } from "@schemas/fixture-batch-op-import-db";

// The contacts to import: a JSON object a line, {"handle", "name"}, at most
// 8 MiB of them.
export abstract class ImportContactsInput {
  contacts: FileUpload<{ maxBytes: 8388608; extensions: [".ndjson"] }>;
}

// An import: how many lines its file has, and how many are settled.
export abstract class ContactImportView {
  id: Identity.UUID;
  lineCount: number;
  settled: number;
}

// What came of one line: the contact it made, or why it made none.
@source(ContactImportLine)
export abstract class ContactImportLineView {
  id: Identity.UUID;
  line: number;
  contactId: Nullable<Identity.UUID>;
  problem: Nullable<string>;
}

export class ContactQueries extends Authenticated {
  @rest(HttpMethod.GET, "contact-imports/{id}")
  @requirePermission(["contacts.write"])
  getContactImport(id: Identity.UUID): ContactImportView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "contact-imports/{contactImportId}/lines")
  @requirePermission(["contacts.write"])
  @paginated({ defaultLimit: 100, maxLimit: 500, defaultSort: "line" })
  @tableOperation()
  listContactImportLines(contactImportId: Identity.UUID, sort: SortBy<ContactImportLineView, ["line"]>): ContactImportLineView[] {
    throw new Error("schema declaration only");
  }
}

export class ContactMutations extends Authenticated {
  @rest(HttpMethod.POST, "contact-imports")
  @requirePermission(["contacts.write"])
  importContacts(input: ImportContactsInput): ContactImportView {
    throw new Error("schema declaration only");
  }
}

// Makes a contact of each uploaded line.
@worker({ queue: ContactsUploaded, concurrency: 2 })
export abstract class ImportContacts {}
