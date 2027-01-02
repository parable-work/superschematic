//! Shared runtime crate for generated Rust REST APIs.

/// The schema runtime the generated types crates validate with: its
/// `Pattern`, `ParseError` and `UnknownFields` are the ones a parameter
/// spec and an input parse share with them.
pub use superschematic_schema_runtime as schema;

/// Re-exported `bytes::Bytes` so generated API crates can build and answer
/// whole `http::Request<Bytes>` / `http::Response<Bytes>` without naming a
/// separate `bytes` or `axum` dependency.
pub use bytes::Bytes;

/// Re-exported `http` crate for transport-free request and response types.
pub use http;

// Per-record access (D156): the access log of calls and reveals, and with
// the postgres feature the grants a party or an agent run reaches rows
// through.
pub mod access;
/// Tamper-evident hash-chained audit logs (`@auditChain`) and signed decision receipts (#925).
pub mod audit;
/// Postgres and SQLite runtime stores for `@auditChain` and decision receipts (#925).
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub mod audit_store;
mod auth;
// An operation run once for each id a request names (#819).
pub mod batch;
mod body;
// The provider-neutral interface of a bucket an API lists (D54).
pub mod bucket;
mod civil;
/// The oldest version of each client an API serves, and the 426 that
/// turns an older one away (D143).
pub mod client_version;
mod context;
#[cfg(feature = "server")]
mod controls;
// A site's CORS (D55), which a stack server answers for the APIs it serves.
pub mod cors;
// A FileDownload result (D81, D141): Content-Disposition, ETag, Last-Modified,
// 304 conditional responses, and sandbox headers.
pub mod download;
/// Durable staged cross-store erasure pipeline (`@erasureRoot`) and heartbeated
/// `ServingWriteGuard` runtime primitive (#926).
pub mod erasure;
mod error;
// Every row of a list, streamed as lines (#820).
pub mod export;
// The filters of a list operation (FilterBy, D106): the router's reader,
// and the typed filter an implementation takes.
pub mod filter;
// A bucket on Google Cloud Storage (D54), with the `gcs` feature.
#[cfg(feature = "gcs")]
pub mod gcs;
// What a generated router's graph operations share (D138): the refusals'
// problems, the bodies, and the rows of a tree as the API's types hold them.
pub mod graph_routes;
#[cfg(feature = "http-client")]
mod http_client;
/// The user model's runtime (D50), with the `identity` feature.
#[cfg(feature = "identity")]
pub mod identity;
// A call from one API of a process to another through the callee's handle
// (D116), with the `http-client` feature, whose client the SDKs build
// their requests with.
/// Idempotency keys (D140): the route step of an `@idempotent` operation
/// and the stores of its keys.
pub mod idempotency;
// Information-flow control (IFC) confidentiality lattice and egress checker (#924).
pub mod ifc;
/// A declared importer (#820): the start and cancel routes of an
/// `@importer` class, and the worker of its queue.
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub mod importer;
#[cfg(feature = "http-client")]
pub mod in_process;
mod jws;
mod jwt;
/// Request-bound keypair HTTP signing (KeySig v1), immutable agent owner
/// pinning, and stateless federated identity vouchers (#929).
pub mod keysig;
/// Live Data Lake HTTP protocol (`/.well-known/superschematic-lake` and
/// `/_lake/query`) for exposing read-only application tables.
pub mod lake;
/// Standard OIDC / OAuth 2.1 JWT verifier (ES256, RS256), encrypted HTTP-only
/// session cookie cipher, `Authenticator`, optional Axum BFF routes, and
/// sign-in routes that start a session of the project's own.
pub mod oidc;
/// Read-only Perceptions API client authenticated with a delegated OIDC
/// Bearer access token (`perceptions:read` scope).
pub mod perceptions;
// A request in and a response out with no transport, and the block_on a
// host with no runtime drives it with (D116).
pub mod handle;
mod loopback;
// An API's MCP endpoint (D81, D116): the stateless transport over a tool
// set, a call's confirmation (D93, D98), and a router's tools as requests
// to their routes.
pub mod mcp;
// The memory store an API lists (D75): the interface, a disabled and an
// in-process store and the typed channels and keys, and with the
// `memorystore-redis` feature the Redis client.
pub mod memorystore;
// Composable Moderation runtime, identity-seam enforcement, and tombstones (#931).
pub mod moderation;
// A stack server's JSON-line log (D57), with the `logging` feature.
#[cfg(feature = "logging")]
pub mod logging;
mod openapi;
mod operation;
// The page of a @paginated operation (D60): the router's reader, the
// cursor, and the page an implementation returns.
pub mod page;
mod params;
mod path;
// A stack server's database (D57), with the `postgres` feature.
#[cfg(feature = "postgres")]
pub mod postgres;
// A queue's client (D53, D65), with the `postgres` feature, and on SQLite
// with the `sqlite` feature (D53, amended).
mod principal_ratelimit;
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub mod queue;
mod ratelimit;
mod request_id;
mod response;
// A database's repositories (D79, D116), with the `postgres` or `sqlite`
// feature.
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub mod orm;
// A deriver's loop over tables that implement Derived (D146), over the
// repositories, with the `postgres` or `sqlite` feature.
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub mod deriver;
// The runtime extension points (D159, D185): the five provider interfaces
// and the providers an environment configures.
pub mod providers;
// Zero-dependency magic-byte sniffer and header-only image dimension reader (#933);
// always compiled so file processor provider crates can use it without DB features.
pub mod media_sniff;
// Pure semantic activity-feed projection (`Verb -> Object -> Outcome`) for
// `@agents("runs")` transcripts (#943); always compiled so hostless/API crates
// and Topcoat apps can project runs without enabling DB features.
pub mod agent_activity;
// The words, LIKE patterns and case folding of a SearchQuery (D62).
pub mod search;
mod service_auth;
// What a database says of its share links, invitations and mentions (#1360).
pub mod share;
// Process startup, HTTP serving and ordered cleanup for generated hosts.
#[cfg(feature = "server")]
pub mod entrypoint;
// The cancellation a stack's job and worker stop on (D65).
mod shutdown;
mod sql_text;
// Singleflight auth/team coalescing cache (#927).
#[cfg(feature = "server")]
pub mod singleflight;
// The readers of the config fields an API's edges derive in a stack (D57).
pub mod stackconfig;
// SSE subscriptions for @subscribable GET read operations (#696, #927).
pub mod subscribe;
// The bounded queue between a subscription and its transport (#927).
#[cfg(feature = "server")]
pub mod subscribe_outbound;
// Multiplexed WebSocket subscriptions (#927).
#[cfg(feature = "server")]
pub mod subscribe_ws;
// A stack deployable's trace export over OTLP (D67), with the `otel`
// feature.
#[cfg(feature = "otel")]
pub mod telemetry;
// The one TLS stack (rustls on aws-lc-rs) of every HTTP client the
// runtime builds, its Redis memory store and its Postgres pool.
#[cfg(feature = "http-client")]
pub mod tls;
// Multi-tenancy primitives, opaque TenantContext, and tenant resolution
// middleware (#923).
pub mod conformance;
pub mod tenancy;
#[cfg(all(test, any(feature = "logging", feature = "sqlite")))]
mod test_log;
mod token_source;
// Multipart file uploads (D81): extraction, per-field constraints, and JSON
// field parsing with upload fields set aside.
pub mod upload;
// A UUID's two forms: what the identity store and queues convert with, and
// what a subscription's watch compares a notice with (#1078).
mod uuid62;
// The wake a queue client sends after an enqueue (D145), with the
// `postgres` feature.
#[cfg(feature = "postgres")]
pub mod wake;
// A webhook verifier over a JWT carrying the body's SHA-256 (D81).
#[cfg(feature = "server")]
mod webhook;
// A worker's claim loop (D53, D65), with the `postgres` or `sqlite`
// feature.
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub mod worker;

/// The error a job's or a worker's method returns (D65), and any other
/// error a generated crate passes on without naming its type.
pub type BoxError = Box<dyn std::error::Error + Send + Sync>;

#[cfg(feature = "server")]
pub use auth::check_route_gate;
pub use auth::{
    admit, admit_open_to_links, bearer_token, caller_of_public_request, check_route_gate_bytes,
    covers, has_any_permission, matched_permissions, person_of_request, route_gate_args, ActingFor,
    Authenticator, Credential, CredentialKind, GrantReach, McpGated, Principal, PrincipalKind,
    RouteAutonomy, RouteGate, TaskPrincipal,
};
#[cfg(feature = "server")]
pub use body::{json_body, query_values, raw_body_bytes};
pub use body::{json_body_bytes, query_values_from_uri};
pub use context::RequestContext;
#[cfg(feature = "server")]
pub use controls::RouteControls;
#[cfg(feature = "server")]
pub use download::download_response;
pub use download::{download_bytes_response, FileDownload, FileSpec};
pub use error::ApiError;
#[cfg(feature = "server")]
pub use handle::handle;
pub use handle::{
    block_on, check_service_and_auth, check_service_and_auth_open_to_links, check_service_and_link,
    decode_path_captures, match_route, match_route_path, method_not_allowed_response,
    not_found_response, RouteMatch,
};
#[cfg(feature = "http-client")]
pub use http_client::HttpFetcher;
#[cfg(feature = "identity")]
pub use identity::IdentityAuthenticator;
pub use jws::{ed25519_public_jwk_from_pem, is_pem, JwsAlgorithm};
pub use jwt::{JwtServiceAuthenticator, KeyFetcher};
pub use loopback::{is_loopback_url, Loopback, LOOPBACK_LIFETIME_SECONDS};
#[cfg(feature = "server")]
pub use openapi::openapi_router;
pub use openapi::{
    handle_openapi, openapi_document, rapidoc_html, RouterOptions, DEFAULT_OPENAPI_BASE_URL,
    DEFAULT_OPENAPI_VERSION,
};
#[cfg(feature = "server")]
pub use operation::operation_response;
pub use operation::{
    body_fields, body_limit_for, check_input, input, input_bytes, input_refusal,
    operation_bytes_response, required_input, required_input_bytes, InputBytesParse, InputParse,
    OperationInfo, ServiceClause, ServiceMode, DEFAULT_BODY_LIMIT,
};
pub use params::{
    decode_json_param, decode_param, ObjectPrepare, ParamKind, ParamLocation, ParamSpec,
    QueryValues, ScalarCheck, ScalarConstraints, ScalarParse,
};
pub use path::path_is_percent_encoded;
pub use principal_ratelimit::{
    check_principal_rate_limit, check_principal_rate_limit_of, PrincipalRateLimitStore,
    RateLimitDecision,
};
pub use ratelimit::{client_key, ClientIp, RateLimiter, RateLimits};
#[cfg(feature = "server")]
pub use request_id::request_ids;
pub use request_id::{request_id_of, stamp_request_id};
pub use response::{
    error_bytes_response, json_bytes_response, problem_body, problem_bytes_response,
    request_id_from_headers, status_title, wrap_envelope, PROBLEM_CONTENT_TYPE, REQUEST_ID_HEADER,
};
#[cfg(feature = "server")]
pub use response::{error_response, json_response, problem_response};
pub use service_auth::{
    ServiceAuthConfig, ServiceAuthenticator, ServiceCaller, ServiceCallerConfig, ServiceIssuer,
    SERVICE_AUTHORIZATION,
};
#[cfg(any(
    feature = "server",
    feature = "postgres",
    feature = "sqlite",
    feature = "memorystore-redis"
))]
pub use shutdown::CancellationToken;
pub use shutdown::Shutdown;
pub use tenancy::{
    check_tenant_id, normalize_host, tenant_from_extensions, tenant_from_parts, ResolvedFrom,
    TenancyMode, TenantClaimExtractor, TenantContext, TenantError, TenantHostLookup,
    TenantKeyLookup, TenantResolutionConfig,
};
#[cfg(feature = "server")]
pub use tenancy::{tenant_layer, TenantLayer, TenantMiddleware};
pub use token_source::{
    GoogleIdTokenSource, HttpGetter, SignedKeySource, TokenFileSource, TokenFuture, TokenSource,
};
#[cfg(feature = "server")]
pub use upload::decode_uploads_server;
pub use upload::{
    check_upload_input, decode_uploads_bytes, parse_upload_input, required_upload_input,
    upload_body_limit_bytes, DecodedUpload, UploadFieldSpec, UploadedFile, UploadedFiles,
};
#[cfg(feature = "server")]
pub use webhook::{
    JwtBodyHashOptions, JwtBodyHashVerifier, WebhookKeyLookup, WebhookKeys, INVALID_SIGNATURE_CODE,
};
