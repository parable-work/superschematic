# Identity descriptor

The identity descriptor tells an identity store which tables hold a
schema's users, their sessions, credentials, roles and role grants, and
which column of each plays which part (D50). The
DB build writes one for each schema with a `User` table. Package
`identitydesc` builds it from the expanded IR; the Go types write it as
`identity/<schema>.json` in the Go types module and as the constant
`IdentityDescriptor`, the TypeScript types export it as
`identityDescriptor`, and the Rust types hold it as `IDENTITY_DESCRIPTOR`.
All four are the same document. A schema without a `User` table has no
descriptor, and none of its outputs change.

This page is the contract the identity runtimes read the descriptor by.

## Descriptor

The descriptor is version 1.

```json
{
  "version": 1,
  "user": {
    "type": "Account",
    "table": "account",
    "columns": { "key": "id", "login": "email", "name": "display_name" },
    "keyScalar": "Identity.UUID",
    "loginScalar": "Contact.Email",
    "nameScalar": "Identity.Name"
  },
  "session": {
    "table": "session",
    "columns": {
      "id": "id", "user": "user_id", "tokenHash": "token_hash",
      "createdAt": "created_at", "expiresAt": "expires_at",
      "lastSeenAt": "last_seen_at", "revokedAt": "revoked_at"
    }
  },
  "credential": {
    "table": "user_credential",
    "columns": {
      "id": "id", "user": "user_id", "passwordHash": "password_hash",
      "passwordChangedAt": "password_changed_at", "disabledAt": "disabled_at",
      "pendingAt": "pending_at"
    }
  },
  "role": {
    "type": "Role",
    "table": "role",
    "columns": { "key": "id", "name": "name", "permissions": "permissions" },
    "keyScalar": "Identity.UUID"
  },
  "roleGrant": {
    "table": "user_role_grant",
    "columns": { "id": "id", "user": "user_id", "role": "role_id", "grantedAt": "granted_at" }
  }
}
```

| Member | Meaning |
|---|---|
| `version` | `1`. A store refuses any other version. |
| `user.type` | The name of the type with the `User` trait, which the generated types carry. |
| `user.table` | The table that holds the users. |
| `user.columns.key` | The user table's key column. Every `user` column below holds its values. |
| `user.columns.login` | The login column: `@unique`, of a scalar superscalar declares case-insensitive, stored as `CITEXT` in Postgres and `TEXT COLLATE NOCASE` in SQLite. A store parses the login it is given with `loginScalar`, through the scalar binding of its language, and looks the result up by equality. |
| `user.columns.name` | The column a principal's display name comes from. It is the login column when the trait names no `name`. |
| `user.keyScalar` | The key field's type as the schema names it: a scalar's canonical name, such as `Identity.UUID`, or a builtin type, such as `string`. A principal's id is a value of it. |
| `user.loginScalar` | The login field's scalar, such as `Contact.Email` or `Identity.Slug`. |
| `user.nameScalar` | The name field's type, a scalar's canonical name such as `Identity.Name` or a builtin type such as `string`; the login's when the name is the login. A store parses a display name it writes with it, when it is a scalar, so a name outside the column's bounds is refused before the write. |
| `user.loginRules` | Absent unless the login field declares a `Validate` (#1035). Its members, each absent when the field does not set it: `minLength` and `maxLength`, a login's length in characters, counted as code points; `pattern`, the field's pattern as the schema writes it, RE2 syntax, which the Go and Rust stores compile; and `patternJavaScript`, `{ "source", "flags" }`, the same pattern as a RegExp that matches what RE2 matches, which the TypeScript store compiles. `pattern` and `patternJavaScript` are present together. A store holds the scalar's parse of a login to the rules before it writes one, a new user's or a changed login, in the order `minLength`, `maxLength`, `pattern`, and refuses it as it refuses one the scalar does not parse. It holds no login it only looks up to them. A store refuses a descriptor whose rules it cannot compile. `identity_parity.json`'s `loginRules` hold the three stores to one answer. |
| `session.table` | The `Session` table the loader adds: one row per session. |
| `session.columns` | `id`, the row's key. `user`, the session's user. `tokenHash`, unique: the lowercase hexadecimal SHA-256 of the session's token (`Crypto.SHA256`); the token itself is never stored. `createdAt` and `expiresAt`. `lastSeenAt`, nullable: when a request last used the session. `revokedAt`, null until logout or a revocation ends the session. |
| `credential.table` | The `UserCredential` table the loader adds: a user's password, apart from the user row. |
| `credential.columns` | `id`, the row's key. `user`, unique, so a user has at most one. `passwordHash`, the password's PHC string (`$argon2id$v=19$...`). `passwordChangedAt`. `disabledAt`, null unless the user is disabled. `pendingAt`, null unless the user registered under `registration: "approval"` and waits for an administrator (D81). |
| `externalIdentity` | The `UserExternalIdentity` table, which the loader adds when the project's auth provider signs its users in (#1323). Its columns: `id`. `user`. `issuer` and `subject`, unique together: the token's `iss` and `sub`. `createdAt`. `lastSeenAt`, nullable. No other project's descriptor has it, and a store built from one signs in no user of an issuer's. A project whose users the issuer's directory creates has two more, both nullable, and a store refuses a descriptor with one of them alone: `deactivatedAt`, when the directory said the user is not active, which equals `credential.disabledAt` while the directory is who disabled them; and `removedAt`, when the user left the directory. |
| `directory` | The tables the directory sync keeps teams in (#1323). Absent unless the issuer's directory creates the project's users and the schema has a `@team` table. |
| `directory.team` | The `@team` table: `table`; `nameScalar`, the name field's type, as `user.nameScalar` is the user table's; and `columns`: `key`; `name`, which holds a group's display name; `externalId`, nullable and unique: the group's id at the issuer; `syncedAt`, null for a team of the app's own. |
| `directory.teamMember` | The `@teamMembers` table. Its columns: `id`. `team`. `member`, a user's key or another team's. `createdAt`. `syncedAt`, null for a membership of the app's own. |
| `directory.sync` | The `DirectorySync` table. Its columns: `id` and `startedAt`. The triggers on the two tables above refuse a write of a row whose `syncedAt` is set, or of a member of such a team, unless this table holds a row. A store writes one first and deletes it last in each transaction that writes such a row. |
| `apiKey.table` | The `UserApiKey` table the loader adds (D114): one row per API key. A descriptor written before D114 has no `apiKey`, and a store built from one has no API keys. |
| `apiKey.columns` | `id`, the row's key. `user`, the key's user. `name`, what its user calls it. `tokenHash`, unique: the lowercase hexadecimal SHA-256 of the key's token, `key_` and 43 characters of base64url; the token itself is never stored. `tokenHint`, optional and nullable: trailing characters of the token for display. `permissions`, nullable: the list of permissions the key was made with (`TEXT[]` in Postgres), null for a key that holds every permission of its user. `allowedOrigins`, optional and nullable: HTTP origins allowed to use the key (`TEXT[]` in Postgres). `allowedAddresses`, optional and nullable: client IP addresses or CIDRs allowed to use the key (`TEXT[]` in Postgres). `createdAt` and `expiresAt`. `lastUsedAt`, nullable: when a request last used the key. `revokedAt`, null until a revocation, or its user being disabled, ends the key. |
| `oauth` | The four tables of the API's OAuth authorization server (#695), which the loader adds beside every `User` table. A descriptor written before them has no `oauth`, and a store built from one serves no OAuth. |
| `oauth.client` | `oauth_client`, one row per client. Columns: `id`. `clientId`, unique: the `client_id` the client is known by, its metadata document's `https` URL or the id registration made. `kind`, `metadataDocument` or `registered`. `name`. `uri`, nullable. `redirectUris`, a list of text (`TEXT[]` in Postgres). `createdAt`. `refreshedAt` and `freshUntil`, nullable: when a metadata document was last fetched, and until when its cache headers keep it. `lastUsedAt`, nullable. |
| `oauth.grant` | `oauth_grant`, one row per grant a person gave a client. Columns: `id`. `user`. `client`, the client row's key. `permissions`, nullable, as an API key's. `resource`, the URL the grant was given for. `createdAt` and `expiresAt`. `lastUsedAt` and `revokedAt`, nullable. |
| `oauth.code` | `oauth_code`, one row per authorization request. Columns: `id`, the id the consent routes take. `client`. `user` and `grant`, nullable until the person approves. `redirectUri`, `codeChallenge`, `state` (nullable), `scope` (nullable) and `resource`, as the request named them. `nonce`. `codeHash`, nullable and unique: the SHA-256 of the code approval made, as a token's. `createdAt`, `expiresAt`, and `usedAt`, nullable. |
| `oauth.token` | `oauth_token`, one row per access or refresh token. Columns: `id`. `grant`. `kind`, `access` or `refresh`. `tokenHash`, unique: the SHA-256 of the token's text, `oat_` or `ort_` and 43 characters of base64url. `createdAt` and `expiresAt`. `usedAt`, nullable: when a refresh token rotated. `revokedAt`, nullable. |
| `role` | Absent when the schema has no `UserRole` table, and `roleGrant` with it. `type` and `table` name the type with the `UserRole` trait and its table. |
| `role.columns` | `key`, the role table's key column. `name`, the role's unique name. `permissions`, a list of permission strings (`TEXT[]` in Postgres). |
| `role.keyScalar` | The role table's key field's type, as `user.keyScalar` is the user table's. A role's id is a value of it. |
| `roleGrant.table` | The `UserRoleGrant` table the loader adds beside a `UserRole` table: one row per role a user holds. |
| `roleGrant.columns` | `id`, the row's key. `user`, the user. `role`, the role's key. `grantedAt`. The pair (`user`, `role`) is unique. |
| `roleProposal` | Absent unless the `UserRole` table declares `review` (#625). When present, names the `UserRoleProposal` table the loader adds beside `UserRoleGrant`. |
| `roleProposal.columns` | `id`, the row's key. `kind` (`updateRole` or `grantRole`). `status` (`pending`, `approved` or `denied`). `role`, the role. `user`, nullable (set for `grantRole`). `roleName` and `permissions`, nullable (set for `updateRole`). `proposedBy` and `proposedAt`. `decidedBy` and `decidedAt`, nullable. |
| `channelIdentity` | The schema's `@channelIdentities` table, where a login that is an email address is written as its user's email identity (#815). Absent unless the schema has the table, the login is a `Contact.Email` and the user table's key a UUID. `table` names it. |
| `channelIdentity.columns` | `id`, the row's key. `kind`, `email`. `address`, the login as `Contact.Email` normalizes it. `principalKind`, `user`, and `principal`, the user's key. `trust`. `verifiedAt`, nullable. `createdAt`. `revokedAt`, nullable. `loginOwned`, optional: whether the row is the login's own, which a changed login revokes. `tenant`, optional: the tenant's column when the table is `@tenantScoped` (#923). A store then writes and reads the login's row in the request's tenant alone, and refuses to write one in no tenant or under a system bypass. |
| `user.columns.guest`, `tenancy.members.columns.guest` | The column that says a user, or a member of a tenant, is a guest (#1360), `NOT NULL` and false by default. Absent unless the `User` trait names one, or `@tenantMembers` has `guests: true`. |
| `invitation` | The `@invitations` table (#1360). Absent unless the schema declares one. `table`, and `columns`: `id`. `email`, normalized as the login is. `targetType` and `targetId`, the row it invites to. `level`. `invitedBy` and `createdAt`. `endsAt`, `acceptedAt`, `acceptedBy` and `revokedAt`, nullable. `tenant`, optional: the tenant's column. |
| `invitation.targets` | The tables an invitation may name a row of, by type, each as the ORM's share descriptor has it (`sharedesc.Target`): its `table`, `key` and whether that is a `uuid`; `tenant`, `version`, `deletedAt` and `updatedAt`, each absent for a table without the column; `audience`, `everyone` and `owner`; and `levels`, in order, each with its `level`, the `field` and the `column` of the row's own list, and the `resolved` column a trigger writes. A type that is not among them opens nothing. |

The members are always in this order, and every member but
`user.loginRules`, `role`, `roleGrant`, `roleProposal` and
`channelIdentity` is present; a
backtick in a pattern is written as its JSON escape, so the document sits
in the Go types' raw string. A store also reads a descriptor
without `apiKey`, which a build before D114 wrote, and one without `oauth`,
which a build before #695 wrote. Every name is non-empty.

The key of each table the loader adds is an `AutoGenerate<Identity.UUID>`,
which the column's default fills in when a row is written without one. Every
`user` and `role` column is a foreign key to the user or role table's key
that cascades on delete: deleting a user deletes their sessions,
credential, API keys, OAuth grants and role grants, and deleting a role
deletes its grants. So does every `client` and `grant` column of the OAuth
tables: deleting a client deletes its grants and requests, and deleting a
grant its tokens. The
timestamps are `Temporal.DateTime`, stored as `TIMESTAMPTZ` in Postgres.

## Names

Every table and column is named as the sql generator names it, so a store
reads and writes the tables `create.sql` (Postgres) and `sqlite/create.sql`
(SQLite) create. A table is its type's name in snake_case. A column is its
field's name in snake_case (`emailAddress` is `email_address`), and a
to-one relation's column is that name with `_id` (`user` is `user_id`).
The tables are not qualified with a Postgres schema: a store finds them on
the connection's `search_path`.

A name is written as the identifier, unquoted. A store quotes every name
it writes into a statement: a double quote, the name with each double
quote doubled, and a double quote, as the version-graph storage adapters
do. The DDL leaves a name unquoted only when it is lowercase letters,
digits and underscores and not a reserved word, which names the same
identifier as the quoted name, and quotes every other name (`"session"`,
`"user"`, `"name"`), so the quoted name is always the one the DDL created.
