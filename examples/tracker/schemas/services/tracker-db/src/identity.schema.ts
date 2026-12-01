import { Contact, Identity, Network, Temporal } from "superscalar";
import { Nullable } from "@superschematic/schema";
import { AutoGenerate, User as UserTrait, UserRole, key, seedRoles, unique } from "@superschematic/db";

// A person of the workspace. The User trait makes the table the core user
// model's: the build adds the sessions, credentials, role grants, API keys
// and OAuth grants beside it, and the API signs people in with no code.
export abstract class User implements UserTrait<{ login: "email"; name: "name" }> {
  @key
  id: AutoGenerate<Identity.UUID>;

  @unique
  email: Contact.Email;

  name: Identity.Name;

  avatarUrl: Nullable<Network.Url>;

  createdAt: Temporal.DateTime;
}

// The workspace's roles. An admin manages people, teams and everything
// below them; a member works on issues and plans; a guest reads.
@seedRoles([
  { name: "admin", permissions: ["identity", "teams", "issues", "planning", "labels", "views", "notifications"] },
  { name: "member", permissions: ["teams.read", "issues.read", "issues.write", "issues.close", "planning.read", "planning.write", "labels", "views"] },
  { name: "guest", permissions: ["teams.read", "issues.read", "planning.read"] },
])
export abstract class Role implements UserRole {
  @key
  id: AutoGenerate<Identity.UUID>;

  @unique
  name: Identity.Slug;

  permissions: string[];
}
