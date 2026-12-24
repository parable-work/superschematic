import { Contact, Identity, Temporal } from "superscalar";
import { AutoGenerate, User as UserTrait, UserRole, key, seedRoles, unique } from "@superschematic/db";

// Someone who works at the desk. The trait turns on the built-in user model:
// the build adds the tables of sessions, passwords, API keys and OAuth
// grants, and desk-api serves their routes with no code of ours.
export abstract class User implements UserTrait<{ login: "email"; name: "name" }> {
  @key
  id: AutoGenerate<Identity.UUID>;

  @unique
  email: Contact.Email;

  name: Identity.Name;

  createdAt: Temporal.DateTime;
}

// What a person may do. The first migration inserts these roles, so an
// approved registrant works at once; an administrator edits them later in
// the Roles page. The permissions are the ones desk-api's operations name:
// `check` warns when a seeded one matches none. Name each in full: "tickets"
// would pass every tickets.* route on the server, but the generated pages
// compare whole names, and would hide what its holder may do.
@seedRoles([
  { name: "agent", permissions: ["customers.read", "customers.write", "tickets.read", "tickets.write", "tickets.close"] },
  {
    name: "lead",
    permissions: [
      "customers.read",
      "customers.write",
      "tickets.read",
      "tickets.write",
      "tickets.close",
      "tickets.reopen",
      "tickets.delete",
      "reports.read"
    ]
  },
  { name: "viewer", permissions: ["customers.read", "tickets.read"] }
])
export abstract class Role implements UserRole {
  @key
  id: AutoGenerate<Identity.UUID>;

  @unique
  name: Identity.Slug;

  permissions: string[];
}
