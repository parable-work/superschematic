# @schemas/fixture-comments-api-api

Generated TypeScript API server for the `fixture-comments-api` schema. Built on
`@superschematic/http-runtime` and Hono 4.13.26.

**Do not edit manually.** Regenerate it by building the `fixture-comments-api` schema.

## Layout

- `interfaces.ts`: one `<Namespace>Implementation` interface per operation
  class with typed arguments (path params as scalar types, query params
  optional unless required, the input type from the generated types package)
  and the `Implementations` record the router takes.
- `router.ts`: `buildRouter(implementations, options)` returns a Hono router
  that mounts every `@rest` operation under `/api`, decodes parameters,
  parses JSON bodies through the generated strict `parse<Input>FromJSON`
  validators, applies the `@requirePermission` / `@publicRoute` gate, wraps
  results in the `{data, meta: {requestId}}` envelope and failures in
  RFC 9457 `application/problem+json`. `operationSpecs` is the operation table.
  `buildRequestRouter(bind, options)` builds the same router for a host
  that resolves what each request runs with (`options.bind`): its
  implementations and its caller with the permissions it holds, and the
  repositories opened for its schema.
  The operations of its `@behaviorOperations` sets (D103) have no
  implementation method: each runs the operation of a behavior of
  a table of `fixture-comments-db` through `options.orm`, the database's
  repositories (`Deps.orm`), in a transaction of its own and as the
  request's caller, and answers a refusal of the behaviors' core as the
  problem of its status, code and message.
- `deps.ts`: `Deps`, what the implementation is built from (its `config`
  when it has one, a `pg` Pool `db` for its database, an SDK client per API
  it calls, and a `logger`), and `Constructor`, the type of the
  implementation's `create`. `AuthenticatorFactory` is the type of its
  `authenticate`, which builds the end-user `Authenticator` from `Deps`.
- `openapi.json`: the OpenAPI document shared with the Go and Rust generators,
  and `openapi.ts`, the same document as a module: `buildRouter` serves it at
  `GET /api/openapi.json`, with a RapiDoc page at `GET /api/docs`, unless
  `serveOpenAPI` is false.
- `mcp.ts`: the MCP tools (`outputs.api.mcp`): `buildRouter` serves the
  visible `@mcp` operations at `POST /api/mcp`, and runs each call through
  its operation's route.
- `values-schema.json`: the env-var contract, when the schema declares an
  `@envVars` class or its edges derive config fields.

The implementation is a package of its own, `@schemas/fixture-comments-api-implementation`, at
the naming file's `[implementation_paths] typescript` template, which a
stack's build (or `build --scaffold`) writes once when it is missing. Its
`create` is a `Constructor`.

## Routes

| Method | Path | Operation | Auth |
| --- | --- | --- | --- |
| `POST` | `/api/ticket/{id}/comments/delete-message` | `ticket-comments.commentsDeleteMessage` (behavior: Ticket.Comments, a Comments) | authenticated |
| `POST` | `/api/ticket/{id}/comments/edit` | `ticket-comments.commentsEdit` (behavior: Ticket.Comments, a Comments) | authenticated |
| `POST` | `/api/ticket/{id}/comments/follow` | `ticket-comments.commentsFollow` (behavior: Ticket.Comments, a Comments) | authenticated |
| `POST` | `/api/ticket/{id}/comments/get-message` | `ticket-comments.commentsGetMessage` (behavior: Ticket.Comments, a Comments) | authenticated |
| `POST` | `/api/ticket/{id}/comments/list-edits` | `ticket-comments.commentsListEdits` (behavior: Ticket.Comments, a Comments) | authenticated |
| `POST` | `/api/ticket/{id}/comments/list-messages` | `ticket-comments.commentsListMessages` (behavior: Ticket.Comments, a Comments) | authenticated |
| `POST` | `/api/ticket/{id}/comments/list-pinned` | `ticket-comments.commentsListPinned` (behavior: Ticket.Comments, a Comments) | authenticated |
| `POST` | `/api/ticket/{id}/comments/list-reactions` | `ticket-comments.commentsListReactions` (behavior: Ticket.Comments, a Comments) | authenticated |
| `POST` | `/api/ticket/{id}/comments/mark-read` | `ticket-comments.commentsMarkRead` (behavior: Ticket.Comments, a Comments) | authenticated |
| `POST` | `/api/ticket/{id}/comments/pin` | `ticket-comments.commentsPin` (behavior: Ticket.Comments, a Comments) | authenticated |
| `POST` | `/api/ticket/{id}/comments/post` | `ticket-comments.commentsPost` (behavior: Ticket.Comments, a Comments) | authenticated |
| `POST` | `/api/ticket/{id}/comments/purge` | `ticket-comments.commentsPurge` (behavior: Ticket.Comments, a Comments) | authenticated |
| `POST` | `/api/ticket/{id}/comments/react` | `ticket-comments.commentsReact` (behavior: Ticket.Comments, a Comments) | authenticated |
| `POST` | `/api/ticket/{id}/comments/reopen` | `ticket-comments.commentsReopen` (behavior: Ticket.Comments, a Comments) | authenticated |
| `POST` | `/api/ticket/{id}/comments/resolve` | `ticket-comments.commentsResolve` (behavior: Ticket.Comments, a Comments) | authenticated |
| `POST` | `/api/ticket/{id}/comments/unpin` | `ticket-comments.commentsUnpin` (behavior: Ticket.Comments, a Comments) | authenticated |
| `POST` | `/api/ticket/{id}/comments/unreact` | `ticket-comments.commentsUnreact` (behavior: Ticket.Comments, a Comments) | authenticated |
| `GET` | `/api/ticket/{id}/comments/view` | `ticket-comments.commentsView` (behavior: Ticket.Comments, a Comments) | authenticated |

## Usage

```ts
import { Hono } from 'hono';
import { errorHandler, notFoundHandler } from '@superschematic/http-runtime/hono';
import { buildRouter, type Implementations } from '@schemas/fixture-comments-api-api';

const implementations: Implementations = { /* one object per operation class */ };
const app = new Hono();
app.route('/', buildRouter(implementations, {
  authenticate: async ctx => /* the caller, or null */ null,
  orm: createOrm(pool), // the repositories of fixture-comments-db (D103), from @schemas/fixture-comments-db-types/orm
}));
app.notFound(notFoundHandler());
app.onError(errorHandler());
```

Peer dependencies (`@superschematic/http-runtime`, the generated types packages,
`hono`) are resolved by the consuming service, the way it resolves the scalar
library.
