import { Contact, Identity, Temporal } from "superscalar";
import { AutoGenerate, User as UserTrait, UserRole, key, seedRoles, unique } from "@superschematic/db";

// Someone who signs in: the built-in user model, whose tables and routes the
// build writes. An endpoint is its owner's, and an owner is one of these.
export abstract class User implements UserTrait<{ login: "email"; name: "name" }> {
  @key
  id: AutoGenerate<Identity.UUID>;

  @unique
  email: Contact.Email;

  name: Identity.Name;

  createdAt: Temporal.DateTime;
}

// A member keeps webhook endpoints of their own. The first person to register
// is given webhooks.manage too, by issues-api's sign-in.
@seedRoles([{ name: "member", permissions: ["issues.read", "issues.write", "webhooks.use"] }])
export abstract class Role implements UserRole {
  @key
  id: AutoGenerate<Identity.UUID>;

  @unique
  name: Identity.Slug;

  permissions: string[];
}
