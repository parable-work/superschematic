import { Contact, Network, Temporal } from "superscalar";
import { Nullable, Secret, Validate } from "@superschematic/schema";
import { envVars } from "@superschematic/schema-config";
import { job } from "@superschematic/api";
import { TicketPriority } from "@desk/desk-db";

// desk-api's environment. The server and the job read it typed.
@envVars
export abstract class DeskApiConfig {
  MCP_CONFIRMATION_KEY: Secret<string>;

  // Where the old helpdesk serves its export. Unset, ImportHelpdesk does
  // nothing.
  HELPDESK_EXPORT_URL: Nullable<Network.Uri>;
}

// The old helpdesk's export. Declared like any other type, so the build
// writes the parser that checks it (parseHelpdeskExportJson) and the job
// holds no DTO and no shape check of its own.
export abstract class HelpdeskCustomer {
  name: Validate<string, { minLength: 1; maxLength: 200 }>;
  email: Contact.Email;
  company: Nullable<Validate<string, { minLength: 1; maxLength: 200 }>>;
}

export abstract class HelpdeskTicket {
  number: Validate<string, { minLength: 1; maxLength: 64 }>;
  customerEmail: Contact.Email;
  subject: Validate<string, { minLength: 1; maxLength: 200 }>;
  body: Validate<string, { minLength: 1; maxLength: 20000 }>;
  priority: TicketPriority;
  createdAt: Temporal.DateTime;
  updatedAt: Temporal.DateTime;
}

export abstract class HelpdeskExport {
  customers: HelpdeskCustomer[];
  tickets: HelpdeskTicket[];
}

// Copies the old helpdesk's customers and tickets while both run, each hour.
// A run may repeat: a customer that did not change is not written, and a
// ticket is copied once.
@job({ schedule: "0 * * * *", timeout: "10m", retries: 1 })
export abstract class ImportHelpdesk {}
