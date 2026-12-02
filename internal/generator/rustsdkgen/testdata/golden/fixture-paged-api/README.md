# Generated Rust SDK: fixture-paged-api

This crate contains an auto-generated Rust SDK for the `fixture-paged-api` API schema.

**Do not edit manually.** Re-generate with `superschematic build` for the target schema.

## Installation

Add this crate and its generated types crate to your workspace dependencies.

```toml
[dependencies]
schemas-fixture-paged-api-sdk = { path = "./dist/sdk/rust/fixture-paged-api" }
schemas-fixture-paged-api-types = { path = "./dist/types/rust/fixture-paged-api" }
```

## Quick Start

```rust
use your_sdk_crate::{ClientConfig, FixturePagedApiSdk};

let sdk = FixturePagedApiSdk::new(ClientConfig {
    base_url: "https://api.example.com".to_string(),
    timeout_ms: Some(30_000),
    auth_token: None,
    auth_token_provider: None,
    refresh_auth_token: None,
    ..ClientConfig::default()
})?;
```

## Request Options

Use `RequestOptions` for per-request timeout overrides or to attach a request hook.

```rust
use std::sync::Arc;
use your_sdk_crate::RequestOptions;

let request_options = RequestOptions {
    timeout_ms: Some(5_000),
    request_hook: Some(Arc::new(|request| request.header("x-trace-id", "trace-123"))),
    ..Default::default()
};
```

## Filters

A list that takes a filter has a typed one, `<Operation>Filter`, as the field
of its query struct named for the operation's argument (`filter` here), beside
its sort and its page: a member per field a caller may filter by, `None` or
the field's operators as an `Equals`, an `Ordered` (which adds `gt`, `gte`,
`lt` and `lte`) or a `Text` (which adds `contains`). The operators set hold at
once. `one_of` is the wire's `in`, at most 100 values, and an empty one is
left out; `ne` and `not_in` (the wire's `notIn`) keep the items `eq` and
`one_of` leave out, an item whose field is null among them; `is_null` is for a
field that may be null. The SDK writes the filter as `filter[field]=value` and
`filter[field][op]=value`, and a `*_all` method sends it with every page.

```rust
use your_sdk_crate::namespaces::issues::{ListIssuesFilter, ListIssuesQueryParams, ListIssuesSortTerm};
use your_sdk_crate::{Equals, Ordered, Text};

let query = ListIssuesQueryParams {
    filter: Some(ListIssuesFilter {
        state_id: Some(Equals { one_of: vec![open, in_review], ..Default::default() }),
        priority: Some(Ordered { gte: Some(2), lt: Some(5), ..Default::default() }),
        title: Some(Text { contains: Some("crash".to_string()), ..Default::default() }),
        label_id: Some(Equals { not_in: vec![wontfix, duplicate], ..Default::default() }),
        assignee_id: Some(Equals { is_null: Some(true), ..Default::default() }),
        ..Default::default()
    }),
    sort: Some(ListIssuesSortTerm::CreatedAtDesc.into()),
    limit: Some(50),
    ..Default::default()
};
// filter[stateId][in]=…,…&filter[priority][gte]=2&filter[priority][lt]=5
// &filter[title][contains]=crash&filter[labelId][notIn]=…,…
// &filter[assigneeId][isNull]=true
let page = sdk.issues.list_issues(Some(&query), None).await?;
```

## Encrypted Endpoints

For encrypted endpoints, pass `EncryptedRequestOptions` with a `PublicEncryptionKey`.

```rust
use your_sdk_crate::{EncryptedRequestOptions, PublicEncryptionKey, RequestOptions};

let encrypted_options = EncryptedRequestOptions {
    public_encryption_key: Some(PublicEncryptionKey {
        public_key: "-----BEGIN PUBLIC KEY-----...".to_string(),
        algorithm: "AES_256_GCM_RSA_OAEP_256".to_string(),
        key_id: "server-key-id".to_string(),
    }),
    request_options: Some(RequestOptions {
        timeout_ms: Some(10_000),
        ..Default::default()
    }),
};
```

## Multipart Uploads

Generated upload methods include a typed helper and a `_raw` variant for advanced multipart use cases.

```rust
use std::collections::BTreeMap;
use your_sdk_crate::{MultipartBody, UploadFile};

let mut files = BTreeMap::new();
files.insert(
    "file".to_string(),
    UploadFile {
        filename: "report.csv".to_string(),
        bytes: std::fs::read("./report.csv")?,
        content_type: Some("text/csv".to_string()),
    },
);

let body = MultipartBody {
    json_data: None,
    files,
};

// Use an endpoint-specific `*_raw` method with this body.
```

## Tool-Calling Artifacts

When tool metadata generation is enabled, these files are emitted:

- `tools/openai.json` - OpenAI-compatible function metadata
- `tools/anthropic.json` - Anthropic tool definitions
- `tools/schema.json` - provider-neutral schema + SDK invocation metadata

## Error Handling

All request failures return `SDKError`, including:

- configuration/auth failures
- network/request failures
- non-2xx API responses
- serialization/validation failures

## Rate Limits

A call that gets a `429` is sent again, up to 3 times
(`DEFAULT_RATE_LIMIT_RETRIES`), as the Go SDK sends it. Before each send the
client waits for the response's `Retry-After`, a number of seconds or an HTTP
date, and without one for 1 second, then 2, then 4. No wait is longer than 300
seconds (`MAX_RATE_LIMIT_WAIT`). After the last send the `429` is the call's
error, and `retry_after()` holds the seconds its `Retry-After` names.

```rust
// Up to five sends after a 429, in place of three.
let sdk = FixturePagedApiSdk::new(ClientConfig {
    base_url: "https://api.example.com".to_string(),
    max_rate_limit_retries: Some(5),
    ..ClientConfig::default()
})?;

// An SDK over the same connections that returns the first 429.
let no_retries = sdk.with_max_rate_limit_retries(0);
```

## Idle Connections

A server closes a connection that was idle for its idle timeout, and a request
the client writes to the connection at that moment fails with "error sending
request". So the client keeps an idle connection for 30 seconds
(`client::POOL_IDLE_TIMEOUT`), where reqwest keeps one for 90. A server that
states its idle timeout in the `Keep-Alive: timeout=N` header of an HTTP/1
response, as a generated TypeScript server does and a Go server whose
`http.Server` has one, is followed: the client then keeps an idle connection
for half of N, and never longer than 30 seconds. The time only goes down, and
every SDK made from one with a `with_` method shares it.
`sdk.client().pool_idle_timeout()` is the time now.

## Redirects and Response Data

`FixturePagedApiSdk::new_without_redirects(config)` builds an SDK that follows
no redirect, so a `3xx` is the call's error.
`sdk.with_json_response_observer(observer)` gives an SDK whose `observer` sees
the data of each successful JSON response before it is decoded.
`sdk.with_response_observer(observer)` gives one whose `observer` sees the
status and the headers of every response before its body is read.

## Route Constants

Each namespace module holds two constants for each operation, named for it in
upper snake case: `<OPERATION>_HTTP_METHOD` and `<OPERATION>_PATH_TEMPLATE`,
the path as the schema declares it with a `{name}` placeholder for each path
parameter. A caller that sends an operation's request itself, through
`sdk.client().request_json(...)`, reads the route from them and writes each
path value with `runtime::path_segment`.

## Generated Files

- `Cargo.toml` - crate manifest
- `README.md` - usage documentation
- `src/lib.rs` - module exports
- `src/client.rs` - HTTP client implementation
- `src/errors.rs` - typed SDK errors
- `src/runtime.rs` - multipart + encryption + validation helpers
- `src/sdk.rs` - main SDK entrypoint
- `src/namespaces/*.rs` - namespace endpoint clients
- `tools/*.json` - tool-calling metadata (when enabled)
