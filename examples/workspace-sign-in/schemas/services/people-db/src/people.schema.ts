import { Contact, Identity, Temporal } from "superscalar";
import { AutoGenerate, User as UserTrait, UserRole, key, seedRoles, unique } from "@superschematic/db";

// Someone of the Workspace. The trait turns on the built-in user model: the
// build adds the tables of sessions, API keys and OAuth grants. The login is
// the address Google verified.
export abstract class User implements UserTrait<{ login: "email"; name: "name" }> {
  @key
  id: AutoGenerate<Identity.UUID>;

  @unique
  email: Contact.Email;

  name: Identity.Name;

  createdAt: Temporal.DateTime;
}

// Google says who a person is. What they may do is said here.
@seedRoles([{ name: "member", permissions: ["people.read"] }])
export abstract class Role implements UserRole {
  @key
  id: AutoGenerate<Identity.UUID>;

  @unique
  name: Identity.Slug;

  permissions: string[];
}
