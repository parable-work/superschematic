# HTTP runtime test data

Files the Go, TypeScript and Rust HTTP runtimes all read, so the three
behave alike.

| Path | What it holds |
|---|---|
| `serviceauth_parity.json` | The service step's vectors (D37), and in `signing` the signed-token source's, over a private JWK and an Ed25519 key's PKCS#8 and SubjectPublicKeyInfo PEMs (D63). Its `comment` states the harness; `runtime/http/go/README.md` describes it. |
| `cors_parity.json` | The decisions of a site's CORS (D55, amended): Go's `cors.Policy.Decide`, TypeScript's `corsDecision` and Rust's `cors::Policy::decide`. Its `comment` states the harness; `runtime/http/go/cors` writes it with `-update`. |
| `stackconfig_parity.json` | The vectors of the readers of a stack's derived fields (D51, D57): `LoadDatabase`, `LoadService`, `LoadBucket`, `LoadMemoryStore` (D75), `LoadCallers` and `LoadCORS` and their TypeScript and Rust twins. Its `comment` states the harness; `runtime/http/go/stackconfig` writes it with `-update`. |
| `memorystore_parity.json` | The memory store's vectors (D75): `names`, a declaration's name built from its parts' wire strings and refused when a segment breaks the rule, with the store's or a member's prefix; `rateLimit`, the shared rate limit's sliding window (`windows`) and its counters' names (`keys`); and `sets`, a set key's adds, removes and reads at given clock times, with the members each read answers (#1036), which each runtime's in-process store runs, and its Redis store against Valkey. Its `comment` states the harness; `ir` writes it with `go test -run TestWriteMemoryStoreParityVectors -update`. |
| `page_parity.json` | The page of a `@paginated` operation (D60): the reader of `cursor`, `limit` and a sort (Go's `paging.Parse`, TypeScript's `readPage`, Rust's `PageSpec::query` then `PageSpec::unbind`), cursors encoded and read back, cursors refused, and pages built from rows; and a sorted operation's cursor (D60, amended) bound to its sort and back (`bindings`), refused under another sort or as no envelope (`refusedBindings`), and past 1024 characters once bound (`unbindable`). Its `comment` states the harness; `runtime/http/go/paging` writes it with `-update`. |
| `filter_parity.json` | The filters of a `FilterBy` list (D106): the reader of the bracket form, `filter[field]=value` and `filter[field][op]=value` (Go's `filterparse.Parse`, TypeScript's `readFilters`, Rust's `FilterSpec::query`), the filters it answers in the spec's field order and the operators', and the 400 it refuses a request with (`reads`); and filters written as the bracket form's pairs, which each SDK's writer sends (`queries`). Its `comment` states the harness; `runtime/http/go/filterparse` writes it with `-update`. |
| `search_parity.json` | The answers of the search helpers (D62): Go's `search.Terms`, `LikePattern`, `Fold` and `Matches`, TypeScript's `searchTerms`, `likePattern`, `foldText` and `searchMatches`, and Rust's `search::terms`, `like_pattern`, `fold` and `matches`. Its `comment` states the harness; `runtime/http/go/search` writes it with `-update`. |
| `search_tables_parity.json` | Search across tables' query syntax and answers (#740, D155): the plan a query reads as, with the Postgres query and the FTS5 match it renders (`plans`), which TypeScript's `searchPlan`, `postgresQuery` and `ftsQuery`, Go's `crosstable.ReadSearchQuery`, `PostgresQuery` and `FTSQuery`, and Rust's `orm::search_tables::query` run; and a corpus of index rows with the titles and the total each search answers on Postgres and on SQLite, or null where the database refuses it (`corpus`, `searches`), which each runtime's search tests over the generated repositories run, and TypeScript's `searchEnvironment` over the environment's index too (`search_environment.test.ts`). Its `comment` states the harness; `runtime/http/typescript` writes the plans with `SEARCH_TABLES_PARITY_WRITE=1 bun test src/search-tables-parity.test.ts`, and the searches' answers are written by hand. |
| `webhook_jwt_parity.json` | The JWT body-hash webhook verifier's vectors (D81): Go's `webhook.JWTBodyHashVerifier`, TypeScript's `jwtBodyHashVerifier` and Rust's `JwtBodyHashVerifier`. It holds no key: each runtime signs the tokens with keys it generates for the run. Its `comment` states the harness; `runtime/http/go/webhook` writes it with `-update`. |
| `content_disposition_parity.json` | The `Content-Disposition` of a `FileDownload` result (D81) for each filename: TypeScript's `contentDisposition` and Go's `response.ContentDisposition`. Its `description` states the rule. |
| `file_answer_parity.json` | What a `FileDownload` result answers past its filename (D141): the `ETag` of a tag an implementation names (`etags`), the time an HTTP date names (`dates`), whether an `If-None-Match` names a tag (`matches`), and a route's status and headers for a schema's download, the implementation's file and a request (`answers`): TypeScript's `entityTag`, `parseHttpDate`, `ifNoneMatchNames` and `downloadResponse`, and Go's `response.EntityTag`, `ParseHTTPDate`, `IfNoneMatchNames` and `ServeFile`. Its `description` states each section. |
| `client_version_parity.json` | The oldest version of each client an API serves (D143): how two semantic versions compare (`versions`), what `MIN_CLIENT_VERSIONS` reads as (`settings`), and whether a request's `X-Client-Version` is turned away (`decisions`): Go's `clientversion` package, TypeScript's `compareVersions`, `parseMinClientVersions` and `clientTooOld`, and Rust's `client_version` module. Its `description` states each section. |
| `content_bucket_parity.json` | A content bucket (D142): the hash, size and `created` each put of a sequence answers, with the object it wrote, or that a body past `maxBytes` is refused (`puts`); what a content hash is (`hashes`); and which of the hashes asked about a bucket lacks (`missing`): Go's `bucket.ContentBucket` and TypeScript's `contentBucket`, each over a bucket its test keeps in memory. Its `description` states each section. |
| `idempotency_parity.json` | The keys of `@idempotent` operations (D140): which keys a caller may send (`keys`), the name of a row, the SHA-256 of its operation, principal and key (`lookups`), the hash of a request, its method, path with query and body (`hashes`), and what a sequence of requests under keys is answered, with the rows it leaves (`scenarios`): Go's `idempotency.IsKey`, `Lookup`, `RequestHash` and `Middleware`, and TypeScript's `isIdempotencyKey`, `idempotencyLookup`, `idempotencyRequestHash` and `runIdempotent`, each over its SQL store on SQLite and Postgres. Rust has no reader of it yet. |
| `import_files_parity.json` | An import's file (#820), CSV or NDJSON: the columns, the records and the lines it is read as, however its bytes are cut into chunks, or why it is refused. Go's `runtime/http/go/importer`, TypeScript's `import-file.ts` and Rust's `importer` read it. |
| `runtime_contracts.json` | The runtime interfaces and the operations a provider of each must and may implement (D159): Go's `ir.RuntimeContracts` and TypeScript's `RUNTIME_CONTRACTS`. `ir` writes it with `go test -run TestRuntimeContractsMatchTheTypeScriptRuntime -update`. |
| `access_parity.json` | Per-record access (D156, D180): a grant token's stored hash (`tokenHashes`), a role's reaches read by type (`reaches`) and the access-log entry of a call (`callEntries`): Go's `access.GrantTokenHash`, `ReachesOf` and `CallEntry` (`runtime/schema/go/access`), and TypeScript's `grantTokenHash`, `reachesOf` and `callEntry`. Its `comment` states the harness; `runtime/schema/go/access` writes it with `go test -run TestAccessParityVectors -update`. |
| `calendar_parity.json` | The calendar's pure parts (D152, #616): a busy entry's reference number, eight characters of base32 of the SHA-256 of its source, key and occurrence key (`references`), and the iCalendar text of entries in full and busy, stamped at a time under a calendar's name, folded at 75 octets on a character's boundary (`feeds`): Go's `crosstable.CalendarReference` and `CalendarICS` (`runtime/schema/go/crosstable`), TypeScript's `calendarReference` and `calendarIcs`, and Rust's `orm::calendar::calendar_reference` and `calendar_ics`. Its `comment` states the harness; `runtime/schema/go/crosstable` writes it with `go test -run TestCalendarParityVectors -update`, the file kept ASCII. |
| `notify_parity.json` | The notifier's pure parts (D153, D191): an address normalised by its kind (`addresses`), a reply's words read and whether its text is shaped as a code (`replies`), the seconds a wall time waits out quiet hours (`quietHours`), a channel's trust over a principal's permissions (`trust`), a code's stored hash (`codeHashes`) and an id in one form (`sameIds`): TypeScript's `normaliseAddress`, `readReply`, `looksLikeCode`, `quietDelaySeconds`, `replyAllows`, `narrowedPermissions`, `codeHash` and `sameId`, and Rust's `orm::notify` twins. Its `comment` states the harness; `runtime/http/typescript` writes it with `NOTIFY_PARITY_WRITE=1 bun test src/notify-parity.test.ts`. |
| `agents_parity.json` | The agent orchestration's and the inbound path's pure parts (D157, D158, D183, D193): a class's default autonomy (`defaultAutonomy`), a message's trust (`trustOf`), the autonomy a run has over an operation (`effectiveAutonomy`), a party's paths narrowing a run's (`narrowReaches`), an agent's permissions narrowed to whom it acts for (`narrowPermissions`), the hash an approval is bound to (`paramsHash`), the policy row that wins (`bestPolicy`), what a use crosses of a budget (`budgetCrossing`), a transcript entry's redaction (`redactText`) and whether an email's authentication passes (`emailAuthenticated`): TypeScript's `agents.ts` and `inbound.ts` exports, Rust's `orm::agents` and `orm::inbound` twins, and Go's `agents` and `inbound` (D192). Its `comment` states the harness; `runtime/http/typescript` writes it with `AGENTS_PARITY_WRITE=1 bun test src/agents-parity.test.ts`. |
| `attachments_parity.json` | The rules of a file of a row (D154): whether a text is a file's name, 1 to 255 code points (D14, amended) with no `/`, `\` or control character and not white space alone (`names`), whether a media type is one a file may have (`mediaTypes`), and whether a declaration's `mediaTypes` admit one (`allowed`): Go's `rowrefs` (`runtime/schema/go`) and TypeScript's `isFileName`, `MEDIA_TYPE` and `mediaTypeAllowed`. Its `comment` states the harness; `runtime/schema/go/rowrefs` writes it with `go test -run TestAttachmentsParityVectors -update`. |
| `rules_contract.json` | The behaviors' core's JSON contract (D103): one value of each type a host's adapter writes or reads, by the name of its TypeScript copy in `runtime/http/typescript/src/rules.ts`, every optional member present and every variant of each enum, as `superschematic-rules` writes it. TypeScript's `src/rules-contract.test.ts` holds the `Core*` types to it. Its `comment` states the harness; `runtime/engine/rust` writes it with `UPDATE_RULES_CONTRACT=1 cargo test -p superschematic-rules --test contract_vectors`. |
| `file_processing_parity.json` | The file processor's pass (D154, D159, #603): scenarios of files, objects and processors in slot order, each run twice, with the counts of each pass, the files after them, the previews put, each call into a processor and the reason each failure is logged with: Go's `fileprocessing.Process`, TypeScript's `processFiles` and Rust's `orm::file_processing::process_files`. Its `comment` states the harness; `runtime/http/go/fileprocessing` writes it with `go test -run TestFileProcessingParity -update`. |
| `mcp_tools_parity.json` | The MCP descriptors for the five durable memory tools, calendar, database search and environment search. All three runtimes compare the names, descriptions, argument schemas and annotations. Both searches are called `search` on the wire. To regenerate the fixture from TypeScript, run `MCP_TOOLS_PARITY_WRITE=1 bun test src/agents-resilience.test.ts -t 'MCP tools match'` in `runtime/http/typescript`. |
| `mcp_webhook_policy_parity.json` | The SSRF policy of outbound MCP Events webhooks (#1106): the policies its cases name (`policies`), whether a callback URL is allowed under a policy or the reason it is refused (`urls`), the same for an address a target's host resolved to (`addresses`), and the policy read from `MCP_WEBHOOK_ALLOW_HOSTS`, `MCP_WEBHOOK_ALLOW_CIDRS` and `MCP_WEBHOOK_ALLOW_HTTP` or the variable a refusal names (`env`): Go's `mcp.WebhookPolicy` and `ParseWebhookPolicy`, TypeScript's `checkWebhookUrl`, `checkWebhookAddress` and `parseWebhookPolicy`, and Rust's `mcp::WebhookPolicy`. Its `comment` states the harness; it is written by hand. |
| `webhook_endpoints_parity.json` | Webhook endpoints over REST (#821): `scenarios` of steps, each with a clock, a principal, a tenant or none, one of the thirteen operations and its answer or refusal, or a publish, an MCP client's subscribe and unsubscribe, a row to read or messages to put on the queue; the `webhook-signature` of one secret and of two (`signatures`); and what the webhook deliverer leaves of a message and its endpoint for each answer of a receiver (`deliveries`). The three runtimes run it on SQLite and on Postgres. Its `comment` states the harness, and that the file's `evt_<hex>` and `sub_<hex>` stand for the same UUID in each runtime's own wire form. Written by hand; `loader`'s `TestWebhookEndpointsParityFile` holds it to what the loader declares. |
| `identity_parity.json` | The identity runtime's vectors (D50), described below. |
| `oauth_parity.json` | The OAuth authorization server's pure parts (#695): the access and refresh tokens' text and hashes (`tokens`), the credential each is on a request (`credentials`), the config's `oauth` member (`config`), PKCE (`verifiers`, `pkce`), redirect matching with the port ignored on loopback (`redirects`, `redirectKinds`), the public base (`publicBases`), the two discovery documents, their paths and the MCP endpoint's challenge (`metadata`), a scope's names (`scopes`), a metadata document's URL (`metadataUrls`), the addresses its fetch refuses (`privateAddresses`) and how long a document is kept (`cacheSeconds`): TypeScript's `identity` exports. Its `comment` states the harness; `runtime/http/typescript` writes it with `OAUTH_PARITY_WRITE=1 bun test src/identity/oauth-parity.test.ts`. Rust and Go have no reader of it yet. |
| `oidc_return_parity.json` | Where the callback of the OIDC routes sends a browser: the `Location` for a login's `return_to` or the default (`returns`) and for a refusal (`refusals`), each a URL on the redirect URI's origin: TypeScript's `createOidcAuthRoutes` and `createOidcSignInRoutes`, and Rust's `oidc_router` and `oidc_sign_in_router`. Go has no such routes. Its `comment` states the harness; it is written by hand. |
| `scim_parity.json` | SCIM 2.0 over the users and teams an issuer's directory keeps (#1323): scenarios of requests, sign-ins and an administrator's disables, each step with its answer, which the identity runtimes give on every database their store tests run on. Its `comment` states the harness; `runtime/http/typescript` writes the answers with `SCIM_PARITY_WRITE=1 bun test src/identity/scim-parity.test.ts`. Go has no reader of it, having no such sign-in. |
| `identity/directory/` | The fixture they run against: the descriptor `people-db.json` and the DDL of a schema whose users and teams the issuer's directory keeps. `extensions/oidc`'s `TestDirectoryStoreFixtureIsCurrent` fails when they are stale. |
| `identity/` | The fixture the identity stores run against: `fixture-user-model-db.json` (its identity descriptor), `create.sql` (its Postgres DDL) and `sqlite/create.sql` (its SQLite DDL). `TestIdentityStoreFixtureIsCurrent` in `internal/generator` fails when they are stale and rewrites them with `-update`. |

## identity_parity.json

The Go identity package (`runtime/http/go/identity`) writes it:

```
cd runtime/http/go && go test ./identity -run TestWriteParityVectors -update
```

A normal run fails when the committed file is stale. Every value is
computed from fixed inputs, so `-update` on an unchanged corpus writes the
same bytes. The file is one JSON object; `comment` is prose, and every
other member is a section. A section is a list of cases (`capabilities`
holds one), and a case's `name` is unique in its section (in
`permissionNames`, the `permission` is). A runtime runs every case of
every section and compares what it computes with the case's `want` (or the
member the section names), as JSON values: objects by member, lists in
order.

### config

`{name, input, want}`. Read `input`, a JSON value, as the identity config.
`want` null means the runtime refuses it; the reason is not compared.
Otherwise `want` is the config the runtime runs with, every member present:

```json
{
  "sessionTtlSeconds": 1209600, "idleTimeoutSeconds": 0, "touchIntervalSeconds": 60,
  "apiKeyMaxTtlSeconds": 31536000,
  "cookie": {"name": "__Host-session", "domain": "", "secure": true, "sameSite": "Lax"},
  "trustedOrigins": [],
  "password": {"argon2": {"memoryKiB": 19456, "iterations": 2, "parallelism": 1}},
  "oauth": {"publicBaseUrl": ""},
  "rateLimits": {"enabled": true, "perMinute": 0}
}
```

The rules the cases pin:

- A member left out, or null, takes its default: the values above, with
  `cookie.name` resolved as below. Every member is optional.
- Unknown members are refused, at every level. A number must be an
  integer (`1.5` and `"3600"` are refused). The config must be an object.
- `sessionTtlSeconds` must be positive. `idleTimeoutSeconds` and
  `touchIntervalSeconds` must not be negative; an idle timeout of 0 is
  off, and a touch interval of 0 writes `lastSeenAt` on every request.
  With an idle timeout, the touch interval must be less than it.
- `apiKeyMaxTtlSeconds` must be positive. It is the longest an API key
  lasts and how long one lasts when its create names no lifetime (D114),
  365 days by default; no member of a session's bounds it.
- `cookie.sameSite` is exactly `Lax`, `Strict` or `None` (case matters).
  `None` needs `cookie.secure`.
- `cookie.domain`, when set, is dot-separated labels of ASCII letters,
  digits and hyphens: none empty, longer than 63 bytes, or starting or
  ending with a hyphen; at most 253 bytes. So no leading dot, port or
  scheme.
- `cookie.name`, when set, is an RFC 6265 token (visible ASCII without
  `()<>@,;:\"/[]?={}`). One starting `__Host-` needs `secure` and no
  `domain`; one starting `__Secure-` needs `secure`.
- The cookie's name without `cookie.name`: `session` when `secure` is
  false; otherwise `__Secure-session` with a domain, else `__Host-session`.
- Each trusted origin is `scheme://host[:port]`: a scheme and a host, and
  no user, path (a trailing `/` is a path), query or fragment.
- `password.argon2`: `iterations` at least 1, `parallelism` 1 to 255,
  `memoryKiB` at least 8 times `parallelism` and at most 4194304 (4 GiB).
- `rateLimits` (#1039): `enabled` is a boolean, `perMinute` an integer
  from 0 to 1000000, and `enabled` false with `perMinute` above 0 is
  refused, since one turns off what the other raises.

### passwordRule

`{name, password, valid}`: whether a password is an `Auth.Password`, 8 to
128 characters, counted as Unicode code points (not bytes or UTF-16
units), with no trimming and no composition rule.

### hashes

`{name, password, salt, params, phc}`: argon2id (version 19, 0x13) of the
password's UTF-8 bytes, unnormalized, with the salt (standard base64, no
padding, here 16 bytes) at `params` (`memoryKiB`, `iterations`,
`parallelism`), to a 32-byte hash, written as the PHC string

```
$argon2id$v=19$m=<memoryKiB>,t=<iterations>,p=<parallelism>$<salt>$<hash>
```

with the salt and hash in standard base64 without padding, is `phc`,
exactly. A runtime writes new hashes this way, with 16 random salt bytes
and the config's cost.

### verify

`{name, phc, password, current, want}`: verifying `password` against the
stored `phc` when the config's cost is `current`. `want` is
`{malformed, ok, rehash}`:

- `malformed`: the runtime cannot read `phc`, so it matches nothing (`ok`
  and `rehash` false). It reads only the form `hashes` writes: exactly six
  `$`-separated fields, the first empty, then `argon2id`, `v=19`, the three
  parameters as `m=`, `t=` and `p=` in that order, each a decimal integer
  without sign or leading zero, then the salt and the hash in standard
  base64 without padding (no `=`, and not the URL-safe alphabet). The salt
  is at least 8 bytes and the hash at least 4. The cost must be one the
  config takes (the `config` rules above). Anything else is malformed,
  whitespace included.
- `ok`: the argon2id of the password with the stored salt and cost, to the
  stored hash's length, equals the stored hash, compared in constant time.
- `rehash`, only when `ok`: the stored hash's `m`, `t` or `p` differs from
  `current`'s, or its salt is not 16 bytes, or its hash not 32. A login
  that verifies a hash with `rehash` writes it again at the config's cost.

### tokens

`{name, bytes, token, hash}`: a session token is 32 random bytes (`bytes`,
hex), encoded as base64url without padding (`token`, 43 characters). The
database keeps `hash`, the lowercase hexadecimal SHA-256 of the token's
text (its 43 ASCII bytes, not the decoded bytes).

### apiKeys

`{name, bytes, token, hash}`: an API key (D114) is `key_` followed by 32
random bytes (`bytes`, hex) encoded as base64url without padding (`token`,
47 characters). The database keeps `hash`, the lowercase hexadecimal
SHA-256 of the key's whole text, its prefix included.

### cookies

`{name, config, token, maxAgeSeconds, want}`. Under `config` (an input as
in `config`), the `Set-Cookie` value a cookie login answers for `token`
with `maxAgeSeconds` left in its session is `want.set`, and the one logout
answers is `want.clear`. Both are compared exactly, attributes in this
order:

```
<name>=<token>; Path=/; Domain=<domain>; Max-Age=<seconds>; HttpOnly; Secure; SameSite=<sameSite>
```

`Domain` is there only when the config names one, and `Secure` only when
`secure` is true. The clear has an empty value and `Max-Age=0`. No cookie
carries `Expires`.

### credentials

`{name, cookieName, headers, want}`. `headers` are the request's headers
as `[name, value]` pairs, in order, a name repeated when the request
repeats it; names are case-insensitive. The session cookie is named
`cookieName`. `want` is `{outcome, transport, token, apiKey}`:

- `outcome` `usable`: `token` is the session token or the API key the
  request carries, `transport` (`bearer` or `cookie`) says where, and
  `apiKey` is true when it is an API key.
- `outcome` `invalid`: the request carries a credential that is no token
  (`token` null), and `transport` says which. The route answers 401
  `unauthorized` and does not look further; a refused cookie is cleared.
- `outcome` `none`: no credential (`transport` and `token` null).

`apiKey` is false with every outcome but a usable API key.

The rule: when the request has an `Authorization` header, it is the
credential and the cookie is not read, even when the header is unusable.
It is usable only when it appears once and is the scheme `Bearer` in any
case, one or more spaces (not tabs), and either a session token, exactly
43 characters of `A-Z a-z 0-9 - _`, or an API key, `key_` in that case
exactly and 43 such characters after it. Without `Authorization`, the
credential is the first cookie named `cookieName` (names compare exactly)
across every `Cookie` header, usable when its value is a session token;
none such is `none`. The cookie carries no API key: one there is `invalid`,
as any value that is no session token.

### crossOrigin

`{name, method, host, headers, trustedOrigins, want}`: the cross-origin
check, with the config's `trustedOrigins`, on a request with `method`, the
`Host` header `host` and `headers` (none of them repeated), answers `allow`
or `refuse`. It is Go's `net/http.CrossOriginProtection`:

1. `GET`, `HEAD` and `OPTIONS` are allowed.
2. With a `Sec-Fetch-Site` header: `same-origin` and `none` are allowed;
   any other value is allowed only when `Origin` is one of the trusted
   origins, compared as strings, exactly.
3. Without one: no `Origin` is allowed; an `Origin` whose host (with its
   port, if any) is `host` is allowed, whatever its scheme; a trusted
   `Origin` is allowed; anything else, `null` included, is refused.

A runtime runs the check on a request the session cookie authenticates and
on a login or register asking for a cookie session, before it reads the
database, and answers a refusal with 403 `cross_origin`. A bearer request
skips it.

### permissionNames

`{permission, valid}`: a permission is dotted segments of ASCII letters,
digits, `_` and `-`, no segment empty. A role is written only with valid
permissions; another is 422 `invalid_permission`.

### effectivePermissions

`{name, roles, want}`: a principal's permissions from its roles (each
`{name, permissions}`), in the order given (a store lists a user's roles by
name, in byte order): each role's permissions in its order, a permission
kept where it first appears, compared exactly. A permission another covers
is still listed.

### grants

`{name, held, given, want}`: no one grants what they do not hold. A
caller whose permissions are `held` may write a role with the permissions
`given`, or grant a role that carries them, when `want.allowed`;
`want.uncovered` lists, in `given`'s order and once each, the permissions
no held permission covers. A held permission covers a required one when
they are equal or the required one continues it after a dot (`orders`
covers `orders.read`, not `ordersx` or `order`). Refused, the route
answers 403 `forbidden`.

### userWrites

`{name, held, roles, want}`: no one sets the password of, disables or
enables a user who holds what they do not. A caller whose permissions are
`held` may write a user holding `roles` (each `{name, permissions}`) when
`want.allowed`; `want.uncovered` lists, in the order of the roles'
effective permissions (`effectivePermissions`) and once each, the ones no
held permission covers, by the rule of `grants`. Refused, the route
answers 403 `forbidden` with `details.permissions` the uncovered ones, after
`users.write` is checked, and a password's rule, and 404 for a user that
is not there.

### keyPermissions

`{name, held, named, want}`: what an API key made with the permissions
`named` holds of a role that carries `held` (D114). `want` lists, in
`named`'s order and once each, the named permissions some held permission
covers, by the rule of `grants`. So a key holds each permission it names
while the role holds it, and no part of one it names more broadly than the
role does (`issues` named, `issues.read` held: nothing).

The principal of a key made with permissions holds each of its user's
roles narrowed so, in the roles' order, a role left with no permission
dropped, and its permissions are those roles' (`effectivePermissions`). A
key made without permissions holds its user's roles as they are.

### capabilities

`{routes, callers}`. `routes` are the route requirements a server passes:
`{operationId, requiresAuth, permissions, requireOwnership, serviceOnly}`.
For each caller `{name, permissions, want}`, an authenticated principal
holding `permissions`, `capabilities` answers `want`: a member per route
that is not `serviceOnly`, keyed by `operationId`, true when the route
admits the caller. A route with no permissions admits every authenticated
caller (`requireOwnership` and `requiresAuth` need only that); one with
permissions admits a caller who holds a permission covering any of them.
A `serviceOnly` route is left out.

### loginAddresses

`{name, login, address}` (#815): the address of the email channel identity
a store writes for a user whose login is `login`, the login trimmed of
white space and in lower case, or none when `address` is null: a login
with no `@` has no identity.

### rateLimits

`{name, config, limit, want, relaxed}` (#1039). `config` is an identity
config and `limit` a session route's own requests a minute, 0 for a route
with none. `want` is the requests a minute the route allows a client
under the config, 0 for no limit: 0 when `rateLimits.enabled` is false,
the higher of `limit` and `rateLimits.perMinute` otherwise, and 0 for a
route with no limit whatever the config says. `relaxed` is whether the
config raises the limits or turns them off, which is what a stack's
resolution refuses off the `local` platform and what the Go and Rust
services refuse to start with.

### loginRules

`{name, rules, login, want}` (#1035). `rules` is a descriptor's
`user.loginRules`, or null for none, and `login` the scalar's parse of a
login a store is about to write. `want` null means the runtime refuses
the rules themselves: a pattern without its `patternJavaScript` or the
other way round, a minimum above the maximum, a pattern that does not
compile. Otherwise `want.refusal` is why the rules refuse the login, the
first of `minLength`, `maxLength` and `pattern` it breaks, or null when
they take it. A length counts code points, and a pattern matches anywhere
unless it anchors itself. The Go and Rust runtimes compile `pattern` and
the TypeScript runtime `patternJavaScript`, which each case writes out as
the build writes it: identitydesc's
`TestLoginRulesVectorsHoldTheBuildsJavaScript` holds them to the build's
translator.

## The identity runtimes beyond the vectors

What the vectors cannot hold, which the runtimes keep the same:

- A session ends when `now >= expiresAt`, when `revokedAt` is set, when
  the idle timeout is on and `now - (lastSeenAt or createdAt) >=` it, or
  when its user is disabled (the credential's `disabledAt` is set). Each is
  401 `unauthorized`. `lastSeenAt` is written when it is null or at least
  the touch interval old, by an update that also requires it to be null or
  older than `now - interval`.
- An API key (D114) authenticates as its user, in `Authorization: Bearer`
  alone. Its row is found by its hash, and it ends, checked in this order,
  when no row has the hash, when `revokedAt` is set, when
  `now >= expiresAt`, when its user is disabled, and when its user waits
  for approval. Each is 401 `unauthorized`. No idle timeout ends a key, and
  the cross-origin check does not run. `lastUsedAt` is written as
  `lastSeenAt` is: when it is null or at least the touch interval old, by
  an update that also requires it to be null or older than
  `now - interval`. The principal has the key's id and no session id.
- A key does not act on its own account. `createApiKey`, `listApiKeys`,
  `revokeApiKey`, `logout` and `changePassword` answer a key's principal
  403 `forbidden` with the detail
  `An API key does not act on its own account: sign in with a session`,
  once the body is read as the operation's input (a body that is not is
  400 first) and before any member of it is checked. `me`, `capabilities`
  and every other route, the administration routes included, answer it by
  its roles and permissions (`keyPermissions`).
- `createApiKey` refuses its input in this order. 400 `bad_request` with
  `errors` by member, every refused member at once: `name`, trimmed of
  surrounding white space (the characters of Unicode's White_Space
  property, so U+0085 and not U+FEFF), is 1 to 100 characters (`required`,
  `maxLength`; characters are Unicode code points, and the trimmed name is
  the one kept); `expiresInSeconds`, when present, is 1 to
  `apiKeyMaxTtlSeconds` (`min`, `max`); `permissions`, when present, are 1
  to 100 (`listMin`, `listMax`). Then 422 `invalid_permission`, with
  `details.permissions` each permission that has not a permission's form
  and each that repeats an earlier one, in the order given. Then 403
  `forbidden` with the detail
  `An API key names only permissions its user holds` and
  `details.permissions` the ones the caller's permissions do not cover
  (`grants`). A member that is null is one left out. The key's
  `createdAt` is now to the millisecond, and its `expiresAt` that plus
  `expiresInSeconds`, or plus `apiKeyMaxTtlSeconds` without it. The token
  is answered this once, and the row keeps its hash.
- `listApiKeys` and `listUserApiKeys` answer the user's keys whose
  `revokedAt` is null, expired ones included, by `createdAt` descending and
  then by the row's key descending, as the database orders it (the UUID,
  not its base62 form). An `ApiKey` and a `CreatedApiKey` leave out
  `permissions` for a key that holds every permission of its user, and an
  `ApiKey` leaves out `lastUsedAt` until the key's first request; neither
  is ever null. `listUserApiKeys` of a user that is not there is 404
  `not_found`, `User not found`.
- `revokeApiKey` and `revokeUserApiKey` set `revokedAt` on the user's key
  with the id when it is null. A key that is not there, is another
  user's or is revoked already, and an id that is no key's, is 404
  `not_found`, `API key not found`. The administration routes need
  `users.read` and `users.write` alone, and act on any user's keys.
- Disabling a user revokes their live keys in the transaction that
  revokes their sessions, and enabling them brings none back. Deleting a
  user deletes their keys. A password change, the user's own or an
  administrator's, ends no key.
- A store whose descriptor has no `apiKey` has no API keys: a bearer API
  key is 401 `unauthorized`, and each key operation answers 404
  `not_found` with the detail
  `API keys are not available: this database's types hold no API key table`,
  once its caller is admitted (401 and 403 come first).
- Every failed login (unknown login, a login its scalar refuses, no
  password, a wrong one, a disabled user) is 401 `invalid_credentials`,
  after a verify against a hash at the config's cost.
- A store whose descriptor has `channelIdentity` (#815) writes a user's
  login as their email identity: kind `email`, the address
  `loginAddresses` gives, principal kind `user`, the user's key as the
  principal, and trust `unverified`, or `entered` with `verifiedAt` set
  under `emailConfirmation: "trusted"`; `createdAt` is the user's. It
  writes it in the transaction that creates the user (register and
  `createUser`), and a sign-in writes it for a user who has no live row of
  kind `email` with that address and principal, a user created before the
  table or one whose login changed. A login with no address writes none.
- `sendEmailConfirmation` and `confirmEmail` (#815) answer a principal
  that is no session's 403 `forbidden` as `listSessions` does, and a caller
  whose login has no identity 404 `not_found`. `sendEmailConfirmation`
  starts the notifier's verification on the login's identity, unless it is
  verified already. `confirmEmail` refuses an empty `code` 400
  `bad_request` (`required`), and a code the notifier's `confirmIdentity`
  does not verify 400 `bad_request` (`invalid`); an identity verified
  already answers true. Both are rate limited as `login` is.
- On SQLite a store writes a timestamp as text in UTC to the millisecond,
  `YYYY-MM-DDTHH:MM:SS.sssZ` (the DDL's `strftime('%Y-%m-%dT%H:%M:%fZ',
  'now')`), and a role's permissions as a JSON array. An API key's
  permissions are stored as a role's are, a JSON array on SQLite and a
  `TEXT[]` on Postgres, or null for a key that holds every permission of
  its user; a list, an empty one included, is the permissions it names. A
  key of a scalar whose SQL type is `UUID` (`Identity.UUID`) is hyphenated
  lowercase text in the database and its base62 form on the wire.
