import { Identity, Temporal } from "superscalar";
import { Nullable, Validate } from "@superschematic/schema";
import { AutoGenerate, Relation, index, key, queue, unique } from "@superschematic/db";

// A person someone keeps in touch with, by a handle no two contacts share.
export abstract class Contact {
  @key
  id: AutoGenerate<Identity.UUID>;
  @unique
  handle: Validate<string, { minLength: 1; maxLength: 40 }>;
  name: Validate<string, { minLength: 1; maxLength: 80 }>;
  createdBy: Identity.UUID;
  createdAt: Temporal.DateTime;
}

// One file of contacts someone uploaded, and how many lines it has.
export abstract class ContactImport {
  @key
  id: AutoGenerate<Identity.UUID>;
  lineCount: number;
  createdBy: Identity.UUID;
  createdAt: Temporal.DateTime;
}

// What came of one line of an import: the contact it made, or why it made
// none. A line is written once, so a message handled again skips it.
@index<ContactImportLine>(["contactImport", "line"], { unique: true })
export abstract class ContactImportLine {
  @key
  id: AutoGenerate<Identity.UUID>;
  contactImport: Relation<ContactImport, { onDelete: "CASCADE" }>;
  line: number;
  contactId: Nullable<Identity.UUID>;
  problem: Nullable<string>;
}

// Some of an import's lines, for ImportContacts to make contacts of.
@queue({ retries: 5, backoff: "10s", lease: "5m" })
export abstract class ContactsUploaded {
  contactImportId: Identity.UUID;
  uploadedBy: Identity.UUID;
  firstLine: number;
  lines: string[];
}
