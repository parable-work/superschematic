/**
 * Optional SQL table and column name overrides for a table the User or
 * UserRole trait adds (#661). Keys in `columns` are schema field names (e.g.
 * `tokenHash`, `user`).
 */
export interface IdentityTableNaming {
  readonly table?: string;
  readonly columns?: Readonly<Record<string, string>>;
}

/**
 * The User trait's configuration. `login` names the field a user signs in
 * with: a @unique field typed by a case-insensitive scalar, such as
 * Contact.Email or Identity.Slug. `name` names the field a user's display
 * name comes from, a string or a scalar whose values are strings; the login
 * when absent. `guest` names a required boolean, false by default: the
 * caller who is such a user is a guest, who sees what names them and what is
 * public, and nothing shared with everyone (#1360). `session`, `credential`, `apiKey`, `oauthClient`,
 * `oauthGrant`, `oauthCode` and `oauthToken` override the SQL table and
 * column names of the added `Session`, `UserCredential`, `UserApiKey`,
 * `OAuthClient`, `OAuthGrant`, `OAuthCode` and `OAuthToken` tables (#661).
 * `externalIdentity` does for `UserExternalIdentity`, which the schema has
 * when the oidc auth provider's `users` is `"login"` or `"directory"` (#1323).
 */
export interface UserConfig {
  readonly login: string;
  readonly name?: string;
  readonly guest?: string;
  readonly session?: IdentityTableNaming;
  readonly credential?: IdentityTableNaming;
  readonly apiKey?: IdentityTableNaming;
  readonly oauthClient?: IdentityTableNaming;
  readonly oauthGrant?: IdentityTableNaming;
  readonly oauthCode?: IdentityTableNaming;
  readonly oauthToken?: IdentityTableNaming;
  readonly externalIdentity?: IdentityTableNaming;
}

/**
 * Marks the DB table whose rows are the project's users, the core user
 * model's User trait: `implements User<{ login: "email" }>`, with `name`
 * beside `login` when the display name is another field. A DB schema has at
 * most one. superschematic adds the Session and UserCredential tables beside
 * it.
 *
 * Like Trait<T>, User resolves to an empty object type, so the compiler
 * imposes no members; superschematic reads the configuration from the type
 * argument, a type literal of string literals. A class implements User beside
 * other traits and still extends a base class.
 */
export type User<Config extends UserConfig> = NonNullable<unknown>;

/**
 * Configuration for requiring a reviewer on role edits and role grants (#625).
 * When set on a UserRole table, superschematic adds the UserRoleProposal table
 * beside UserRoleGrant, and updateRole and grantRole open pending proposals
 * that a different caller holding `permission` approves or denies.
 */
export interface UserRoleReviewConfig {
  readonly permission: string;
}

/**
 * The UserRole trait's optional configuration (#625, #661). `grant` and
 * `proposal` override the SQL table and column names of the added
 * `UserRoleGrant` and `UserRoleProposal` tables; `proposal` needs `review`.
 */
export interface UserRoleConfig {
  readonly review?: UserRoleReviewConfig;
  readonly grant?: IdentityTableNaming;
  readonly proposal?: IdentityTableNaming;
}

/**
 * Marks the DB table whose rows are roles, the core user model's UserRole
 * trait: `implements UserRole`, or `implements UserRole<{ review: { permission: "identity.roles.review" } }>`
 * to require review on role edits and grants (#625). The table needs a User
 * table in the same schema, a @unique text `name` and a `permissions` list of
 * strings, and a schema has at most one. superschematic adds the UserRoleGrant
 * table that grants each user their roles, and UserRoleProposal when `review`
 * is set. Like User, it resolves to an empty object type.
 */
export type UserRole<_Config extends UserRoleConfig = Record<string, never>> = NonNullable<unknown>;

/**
 * Marks the DB table that keeps idempotency keys (D140):
 * `export abstract class IdempotencyKey implements IdempotencyKeys {}`.
 * The class declares no field: superschematic adds the table's key and
 * columns, a row per operation, principal and key with the answer the
 * first request got. An API over the database with an `@idempotent`
 * operation needs it, and a schema has at most one. Like UserRole, it
 * resolves to an empty object type and takes no type argument.
 */
export type IdempotencyKeys = NonNullable<unknown>;

/** A role `@seedRoles` declares: its name and the permissions it carries, each dotted segments such as `orders.read`. */
export interface RoleSeed {
  readonly name: string;
  readonly permissions: readonly string[];
}

/**
 * The roles the UserRole table holds from its first migration on, so a user approved into a default role can use
 * what it permits with no administrator's step first:
 *
 * ```ts
 * @seedRoles([{ name: "member", permissions: ["finances.read", "finances.write"] }])
 * export abstract class Role implements UserRole { ... }
 * ```
 *
 * `create.sql` inserts each. A migration plan inserts a new one, gives a role of its name that has no permissions,
 * as the first registration creates a default role, the seed's, and sets the permissions of one whose declaration
 * changes, a step the plan marks destructive. It never deletes a role. An API whose authDb this is checks the
 * permissions against its own.
 */
export function seedRoles(_roles: readonly RoleSeed[]): ClassDecorator {
  return () => {};
}
