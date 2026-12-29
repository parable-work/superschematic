# example.com/schemas/sdk/go/fixture-webhook-endpoints-api

Generated Go SDK for the `fixture-webhook-endpoints-api` API. Auto-generated from GraphQL schema by `superschematic`.

**Do not edit manually.** Regenerate via: `superschematic build schemas/fixture-webhook-endpoints-api/schema.json` (from the schemas root).

## Features

- Typed namespace clients and endpoint methods
- Auth header injection (static token or token provider callback)
- Timeout and base URL configuration: an attempt of a call may take 30 seconds, and five seconds more than the operation's `@timeout` when that is longer. `SDKConfig.Timeout` sets one time for every call
- Query/path/body request handling
- Encrypted payload helpers for encrypted endpoints
- Multipart file upload helpers
- Typed API errors by status code
- Idle connections: a client keeps an idle connection for half of the time the server states in the `Keep-Alive: timeout=N` header of its HTTP/1 responses, and for 30 seconds at most (`DefaultIdleConnTimeout`), so it writes no request to a connection the server is closing. The clients of the package share that transport, `SharedTransport()`. A `Transport` in `SDKConfig` is the caller's own, which the SDK never changes; one that wraps a transport wraps `SharedTransport()` to keep the rule
- Paged lists (`@paginated`): a paged method takes a `runtime.PageRequest` and returns one `runtime.Page`, and its `<Method>All` yields every item as an `iter.Seq2`, asking for each page as the loop reaches it
