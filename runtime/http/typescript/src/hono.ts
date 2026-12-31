import { Hono, type Context, type Env, type MiddlewareHandler } from 'hono';
import { bearerAuth } from 'hono/bearer-auth';
import { bodyLimit } from 'hono/body-limit';
import { HTTPException } from 'hono/http-exception';
import { authorize, carriesShareLink, hasAnyPermission, type Authenticator, type PermissionMatcher, type Principal } from './auth.js';
import { enforceAttachedModeration } from './moderation.js';
import { callEntry, type AccessLog } from './access.js';
import { currentBridgedPrincipal, withBridgedPrincipal, withCaller } from './caller.js';
import {
  armSeam,
  conformanceMiddleware,
  conformanceSinkFromEnv,
  setConformanceActor,
  setConformanceAuthVerdict,
  setConformanceRoute,
  type ConformanceSink,
  type ConformanceActorKind,
} from './conformance.js';
import { OperationResult, envelopeResponse, requestIdOf } from './envelope.js';
import type { OperationSpec, RequestContext, ResponseHeaders } from './operation.js';
import { AnsweredFailure, type FailureAnswer } from './batch-routes.js';
import { exportStream } from './export-routes.js';
import type { Page, PageRequest, PageSpec } from './page.js';
import { decodeJsonParam, decodeParams } from './params.js';
import {
  HttpProblem,
  badRequest,
  forbidden,
  gatewayTimeout,
  internal,
  notFound,
  notImplemented,
  payloadTooLarge,
  problemResponse,
  refusedCheck,
  serviceUnauthorized,
  tooManyRequests,
  unauthorized,
} from './problem.js';
import { MemoryRateLimitStore, clientIpOf, remoteAddressKey, type PrincipalRateLimitStore, type RateLimitOptions, type RateLimitStore } from './ratelimit.js';
import { authorizeService, type ServiceAuthenticator } from './serviceauth.js';
import { RequestBindingError, externalPrincipal, type RequestBinding } from './request-binding.js';
import { CLIENT_VERSION_HEADER, clientTooOld, clientTooOldProblem, type MinClientVersions } from './client-version.js';
import { downloadResponse } from './download.js';
import { IDEMPOTENT_REPLAY_HEADER, peekIdempotent, runIdempotent, type IdempotencyStore } from './idempotency.js';
import { decodeUploads, uploadBodyLimitBytes, type UploadedFiles } from './upload.js';
import { acceptsEventStream, createSubscriptionHub, serveSubscription, type SubscriptionHub } from './subscribe.js';
import { failureSiteOf, logInternalError } from './internal-error.js';
import type { Logger } from './logger.js';
import type { MultiplexTenantResolver } from './multiplex.js';
import { currentTenant, tenantMiddleware, type TenantContext, type TenantMiddlewareOptions } from './tenancy.js';

// What an operation runs within: its caller, whom an ORM opened with no
// user acts as (D87). Both mountOperation and mountManualOperation bind
// ctx.principal; streaming callbacks that run lazily after a manual handler
// returns may re-enter caller context with withCaller.
export { accessCallerOf, currentAccess, currentCaller, withCaller, type AccessCaller, type Caller } from './caller.js';
export {
  NoTenantError,
  TenantContext,
  checkTenantId,
  createTestTenantContext,
  currentTenant,
  isSystemBypass,
  isTenantContext,
  normalizeTenantHost,
  restoreWorkerTenantContext,
  tenantMiddleware,
  withSystemBypass,
  withTenant,
  type TenantMiddlewareOptions,
  type TenantResolvedFrom,
} from './tenancy.js';

export {
  CONFORMANCE_ENV_VAR,
  CONFORMANCE_SCHEMA_VERSION,
  FileConformanceSink,
  MemoryConformanceSink,
  armSeam,
  conformanceMiddleware,
  conformanceSinkFromEnv,
  currentConformance,
  hashConformanceLabel,
  recordConformanceAction,
  recordConformanceError,
  setConformanceActor,
  setConformanceAuthVerdict,
  setConformanceRoute,
  setConformanceTenant,
  withConformanceContext,
  type ConformanceAbstractState,
  type ConformanceAction,
  type ConformanceActorKind,
  type ConformanceRowLabel,
  type ConformanceSink,
  type ConformanceTraceStep,
  type SeamGuard,
} from './conformance.js';

// What one request runs with, on a router that binds each request (#1094,
// #1097): RouterRuntimeOptions.bind resolves it, and a generated router
// reads its implementations and repositories from it.
export {
  RequestBindingError,
  bindingImplementations,
  externalPermissions,
  externalPrincipal,
  requestBindingOf,
  requestImplementations,
  requestOrm,
  type ExternalCaller,
  type RequestBinding,
  type RequestBindingReason,
  type RequestBound,
  type TransactionOf,
} from './request-binding.js';

// A built-in WebhookVerifier: a JWT carrying the body's SHA-256 (D81).
export { INVALID_SIGNATURE_CODE, jwtBodyHashVerifier } from './webhook.js';
export type { JwtBodyHashVerifierOptions, JwtWebhookAlgorithm, WebhookJwk, WebhookKeyLookup } from './webhook.js';

/*
The Hono binding of the http runtime. A generated router calls
mountOperation once per @rest operation with the operation's spec and a
handler that forwards decoded arguments to the service's implementation; the
adapter owns the request pipeline, in the Go router's order (D36):

  request id -> @hmacVerified -> @rateLimit -> hono/body-limit ->
  service step -> hono/bearer-auth + permission gate -> [@timeout:
  path/query decoding -> JSON parse -> strict input parser ->
  implementation] -> envelope

and turns every failure into the problem envelope. The cheap refusals come
first: a request without a valid signature costs nothing else, one over the
rate limit is not read, and one over the body cap is not authenticated.
hono/body-limit answers 413 to a declared Content-Length over the cap, and
reads a body without one up front, answering 413 once it passes the cap.
Operations marked @manualRouteRegistration are mounted through
mountManualOperation: the webhook verifier, rate limit, body limit (when
declared), service step, gate and timeout still run, then the service's own
handler receives the Hono context (a streaming response cannot be expressed
as a JSON result).

Both mountOperation and mountManualOperation run the handler within its
caller (withCaller, ./caller), the principal the gate established (or
ANONYMOUS when ctx.principal is null on a public/unauthenticated route), so
an ORM opened with no user of its own, an API's Deps.orm, acts as that
caller in the operation's reads and writes (D87, D156). On a manual route
that returns a streaming Response, ReadableStream callbacks (start/pull/
cancel) run lazily after the handler returns and must capture and re-enter
caller context with withCaller if they touch deps.orm.

A router with a binder (RouterRuntimeOptions.bind, #1094) resolves each
request's binding after the body limit and before the service step: the
implementations and repositories the request runs with, and, when the
binding names one, its caller and the permissions it holds (#1097), which
the end-user step establishes in place of the authenticator's and holds to
the same permission gate. The binding is the request's context's
(ctx.binding), so it reaches no other request.

The service step (D37) runs before the end-user step: with a service
authenticator it verifies Service-Authorization on every route and puts the
caller on ctx.serviceCaller, then applies the operation's @requireService
or @allowService clause. A listed caller on an @allowService route stands
in for the end user, so the route skips hono/bearer-auth and the permission
gate.

@rateLimit stays in this package (Go uses httprate); the body cap is
hono/body-limit, and Bearer extraction hono/bearer-auth. The timeout covers
the decoding and the implementation, as the Go router's covers its handler:
it answers 504 when they have not produced a response in time, and aborts
ctx.signal so an implementation that honours it stops early.

An operation whose input has file parts (D81) reads a multipart/form-data
body (upload.ts), capped by its files' limits beside the JSON cap unless
it declares @bodyLimit, and one whose result is a FileDownload answers the
file (download.ts). A streaming request, or a response no FileDownload
describes, is a manual route.

A route adds the headers of its request's ctx.responseHeaders to whatever
it answers, a refusal as a success, where the answer does not carry the
header itself (#1051). RouterRuntimeOptions.responseHeaders names such
headers for every route mounted with the options, before every step above,
the client-version refusal and the webhook verifier among them.

Each mount also records its route's check (D98), which checkRoute runs: the
same steps, on a router of their own that no client reaches, but the rate
limit, which counts the runs alone; then the decoding, and no
implementation. The MCP endpoint checks a call of a tool that asks the
person this way, so only a call that would reach the implementation is
confirmed.
*/

/** Default JSON body cap for operations without @bodyLimit: 1 MiB. The Go router has no default; only @bodyLimit caps its routes. */
export const DEFAULT_BODY_LIMIT_BYTES = 1024 * 1024;

export interface RouterRuntimeOptions {
  /** Establishes the caller on routes that require one. Absent means every such route answers 401. */
  authenticate?: Authenticator;
  /**
   * Establishes the calling service from Service-Authorization, on every
   * route, before the end-user step (D37); serviceAuthenticator is the
   * standard one. Absent means a route with a service clause answers 401
   * service_unauthorized, and other routes ignore the header.
   */
  authenticateService?: ServiceAuthenticator;
  /**
   * Decides whether the caller's permissions satisfy an operation's
   * @requirePermission list. Absent means hasAnyPermission: dotted-path
   * coverage with no root permission.
   */
  permissionMatcher?: PermissionMatcher;
  /**
   * The permissions the API's operations and behaviors name: behaviorCaller
   * asks a custom permissionMatcher about each one, and the behaviors' core
   * holds the caller to the ones it grants, by name (D103).
   */
  behaviorPermissions?: readonly string[];
  /**
   * Maps a failure that is not an HttpProblem (an upstream SDK error, say) to
   * a problem or a finished response. Anything else, or no mapping, is a 500
   * with code internal_error; the failure itself never reaches the wire.
   */
  onError?: (error: unknown, ctx: RequestContext) => HttpProblem | Response | undefined | Promise<HttpProblem | Response | undefined>;
  /**
   * Where a failure that answers 500 internal_error is logged (#1124): one
   * line at error level with the request id, the operation, the error, its
   * cause chain and, for a database error, its SQLSTATE, written before the
   * answer, as the Go runtime logs it; a stream's terminal internal_error
   * too. Nothing of the error reaches the client. A generated entrypoint
   * hands the router the server's logger; absent, createLogger()'s JSON
   * lines on stdout.
   */
  logger?: Logger;
  /** JSON body cap for operations without @bodyLimit; DEFAULT_BODY_LIMIT_BYTES otherwise. */
  bodyLimitBytes?: number;
  /**
   * How @rateLimit buckets are kept and keyed. Absent means an in-memory
   * store shared by every operation mounted with these options, keyed by
   * the transport's peer address (remoteAddressKey).
   */
  rateLimit?: RateLimitOptions;
  /**
   * Counts the requests of every route whose @rateLimit counts per
   * principal (D131), so each limit holds across replicas. Mounting such a
   * route without one throws.
   */
  principalRateLimitStore?: PrincipalRateLimitStore;
  /**
   * The oldest version of each client the API serves (D143): a request
   * whose X-Client-Version names a listed client at a lower version is
   * answered 426 client_too_old, before any other step. Absent serves
   * every client. A generated EnvConfig reads it from MIN_CLIENT_VERSIONS
   * for an API whose config says clientVersions.
   */
  minClientVersions?: MinClientVersions;
  /**
   * Keeps the keys of every route declared @idempotent (D140): the
   * reserved table of the API's database, which a generated entrypoint
   * opens (postgresIdempotencyStore, sqliteIdempotencyStore). Mounting
   * such a route without one throws.
   */
  idempotencyStore?: IdempotencyStore;
  /**
   * Where the calls the access log records are written (D156): each call
   * made with an API key (D114) or a grant's token, and each read an agent
   * run makes, once its caller is established and before its permissions
   * are checked, so a refused call is recorded too. accessLogOf(orm) writes
   * the database's @accessLog table. Absent, nothing is recorded.
   */
  accessLog?: AccessLog;
  /**
   * Optional conformance trace sink (#928). When omitted on routers compiled
   * with outputs.api.conformanceTrace: true, SUPERSCHEMATIC_CONFORMANCE_TRACE
   * is consulted once at router construction time. Absent, tracing is a no-op.
   */
  conformanceSink?: ConformanceSink;
  /**
   * Shared subscription hub for @subscribable read routes (#696, #927), fed by
   * Postgres LISTEN (createPostgresSubscriptionListener in ./postgres.ts).
   * Absent uses an in-process hub shared across routes mounted with these options.
   */
  subscriptions?: SubscriptionHub;
  /**
   * Enables per-route SSE (`Accept: text/event-stream`) on @subscribable routes.
   * Defaults to true; set to false when outputs.api.subscriptions.sse is false (#927).
   */
  subscriptionsSse?: boolean;
  /**
   * What a @subscribable route's stream holds that its caller has not read
   * yet, in frames and in bytes, before it ends with closed("slow_consumer")
   * (outputs.api.subscriptions.maxQueueFrames and maxQueueBytes, #927).
   * Absent, DEFAULT_MAX_QUEUE_FRAMES and DEFAULT_MAX_QUEUE_BYTES.
   */
  subscriptionsMaxQueueFrames?: number;
  subscriptionsMaxQueueBytes?: number;
  /**
   * Optional dry-run pre-checks keyed by operation name (D98, #675): run
   * during checkRoute (before MCP asks the person for confirmation) after
   * request decoding, inside withCaller(ctx.principal, ...), so
   * implementation-only refusals (e.g. row owner or revision mismatch) are
   * returned immediately without prompting or mutating.
   */
  operationChecks?: Readonly<Record<string, OperationPrecheck>>;
  /**
   * Names headers every route mounted with these options adds to its
   * answer (#1051), such as the newest version of a client. It is called
   * for each request before every other step, so each answer carries what
   * it names: a success, a file, a manual route's response, and a refusal,
   * whether of a client under its minimum, a rate limit, the body limit or
   * the permission gate. What it returns is set on ctx.responseHeaders,
   * where a later step may add to it or change it. It reads the request's
   * headers and not its body, which the route has yet to read. One that
   * throws is the route's failure, a 500 or what onError makes of it. A
   * generated router takes it from Implementations.responseHeaders.
   */
  responseHeaders?: ResponseHeaders;
  /**
   * Resolves what each request runs with (#1094, #1097): from the
   * incoming Hono context, the implementations, the repositories opened
   * for the request's schema or a transaction over them, and the caller
   * with the permissions it holds now. The route calls it once for each
   * request, after the rate limit and the body limit and before the
   * service step and the permission gate, on a route with no caller too,
   * and sets what it resolves on ctx.binding, the request's own context.
   * It is called again before a subscription's caller is checked anew, so
   * a caller revoked since the stream opened loses it.
   *
   * A binding's caller is established as an authenticator's principal is,
   * and held to the same permission gate; with no caller in the binding,
   * authenticate establishes it. A binder that throws is the request's
   * failure: an HttpProblem it throws is the answer, and anything else a
   * 500, or what onError makes of it. One that resolves to no object
   * fails the request the same way (RequestBindingError), and nothing
   * runs for it.
   *
   * It runs for each request the router dispatches in process too, an
   * MCP tool's call among them, with that request's context: resolve from
   * the request's headers or the bindings, not from a variable only a
   * middleware outside the router set. A multiplexed socket's
   * subscriptions have no Hono context to resolve from, so a router with
   * a binder refuses them.
   */
  bind?: RequestBinder<any, any, any>;
}

/**
 * Resolves one request's binding from its Hono context and its request
 * context (RouterRuntimeOptions.bind): I is the API's Implementations, O
 * its database's ORM.
 */
export type RequestBinder<E extends Env = Env, I = unknown, O = unknown> = (c: Context<E>, ctx: RequestContext) => RequestBinding<I, O> | Promise<RequestBinding<I, O>>;

export type { ResponseHeaders } from './operation.js';

export interface MountOptions {
  /** Mount at this path instead of the spec's (a compatibility alias). */
  path?: string;
  /** JSON body cap for this mount, overriding the spec and the runtime default. */
  bodyLimitBytes?: number;
  /** Requests per minute for this mount, overriding the spec's @rateLimit; 0 disables the limit. */
  rateLimitPerMinute?: number;
  /** Seconds for this mount, overriding the spec's @timeout; 0 disables the timeout. */
  timeoutSeconds?: number;
  /** Checks the request before every other step. Required when the spec names a webhookProvider. */
  webhookVerifier?: WebhookVerifier;
  /**
   * Optional dry-run pre-check for mountOperation (D98, #675): runs during
   * checkRoute after decoding, inside withCaller(ctx.principal, ...), to catch
   * implementation-only refusals before confirmation.
   */
  check?: OperationPrecheck;
  /**
   * Optional pre-check for mountManualOperation (D98, #675): validates a
   * manual route's own request reading during checkRoute without side effects.
   */
  manualCheck?: ManualRouteCheck<any>;
}

/**
 * Checks a webhook's signature (@hmacVerified) before every other step of
 * its route. It is Hono middleware: it answers a request it refuses, or
 * throws an HttpProblem, and calls next() for one it accepts. It may read
 * the body (c.req.text(), c.req.arrayBuffer()); the route reads a copy taken
 * before it ran. It runs before the body limit, so it reads a body of any
 * size.
 */
export type WebhookVerifier = MiddlewareHandler;

/** The decoded arguments of one request, keyed by wire name. */
export interface DecodedRequest {
  readonly path: Readonly<Record<string, unknown>>;
  readonly query: Readonly<Record<string, unknown>>;
  readonly body: Readonly<Record<string, unknown>>;
  /** The parsed input type, undefined when the operation declares none or the body was optional and absent. */
  readonly input: unknown;
  /** The files of a multipart input (D81), by field name; absent for an operation without file parts. */
  readonly files?: UploadedFiles;
}

/**
 * Dry-run pre-check for a mounted operation (D98, #675): return a Response or
 * HttpProblem (or throw an HttpProblem) to refuse the request before MCP
 * prompts for confirmation; return void/undefined when the call would proceed.
 */
export type OperationPrecheck = (
  ctx: RequestContext,
  request: DecodedRequest
) => void | Response | HttpProblem | Promise<void | Response | HttpProblem>;

/**
 * Dry-run pre-check for a manual route (D98, #675): validates the route's own
 * request reading (body/query/params) without side effects during checkRoute.
 */
export type ManualRouteCheck<E extends Env = Env> = (
  c: Context<E>,
  ctx: RequestContext
) => void | Response | HttpProblem | Promise<void | Response | HttpProblem>;

/**
 * Establishes the caller of a request anew, as its route did, for an answer
 * that goes on after the check that let it begin: the request's binding, the
 * service step and the end-user step with its permission gate. It sets
 * ctx.principal and ctx.serviceCaller, and throws the route's 401 or 403.
 */
export type RecheckCaller = () => Promise<void>;

export type OperationHandler = ((ctx: RequestContext, request: DecodedRequest, recheck?: RecheckCaller) => Promise<unknown>) & {
  /** Optional dry-run pre-check invoked by checkRoute (D98, #675). */
  readonly check?: OperationPrecheck;
};

export type ManualRouteHandler<E extends Env = Env> = ((c: Context<E>, ctx: RequestContext) => Response | Promise<Response>) & {
  /** Optional dry-run pre-check invoked by checkRoute (D98, #675). */
  readonly check?: ManualRouteCheck<E>;
  /**
   * The requests a minute the route runs with, given the limit its spec
   * and its mount name; 0 is none. A handler whose runtime has a setting of
   * its own for the limit states it here, as an identity route's handler
   * does from the identity config's rateLimits (#1039). A route with no
   * limit is not asked.
   */
  readonly rateLimitPerMinute?: (limitPerMinute: number) => number;
};

/** `/api/orders/{id}` -> `/api/orders/:id`. */
export function honoPath(path: string): string {
  return path.replace(/\{([^{}]+)\}/gu, ':$1');
}

/**
 * Parses a JSON body the adapter (or the caller) has already capped.
 * Empty input is `undefined` so the caller decides whether a body was required.
 */
export async function parseJsonBody(request: Request): Promise<unknown> {
  const text = await request.text();
  if (text === '') return undefined;
  try {
    return JSON.parse(text);
  } catch {
    throw badRequest('Request body is not valid JSON');
  }
}

/** hono/body-limit that answers the problem envelope on overflow. */
export function jsonBodyLimit(limitBytes: number): MiddlewareHandler {
  return bodyLimit({
    maxSize: limitBytes,
    onError: c => problemResponse(payloadTooLarge(), requestIdOf(c.req.raw)),
  });
}

/**
 * Where a request's peer address comes from: @hono/node-server's bindings,
 * or Bun's server, which a generated TypeScript server hands app.fetch as
 * its bindings (D51).
 */
interface SocketBindingsLike {
  incoming?: { socket?: { remoteAddress?: string } };
  requestIP?: (request: Request) => { address?: string } | null;
  waitUntil?: (promise: Promise<unknown>) => void;
}

function waitUntilOf<E extends Env>(c: Context<E>, bindings: SocketBindingsLike): ((promise: Promise<unknown>) => void) | undefined {
  if (typeof bindings.waitUntil === 'function') {
    const fn = bindings.waitUntil;
    return promise => fn(promise);
  }
  try {
    const ec = c.executionCtx;
    if (ec && typeof ec.waitUntil === 'function') {
      return promise => ec.waitUntil(promise);
    }
  } catch {
    // Hono throws when accessed outside a host that supplied an ExecutionContext.
  }
  return undefined;
}

function remoteAddressOf(bindings: SocketBindingsLike, raw: Request): string | undefined {
  let address = bindings.incoming?.socket?.remoteAddress;
  if (address === undefined && typeof bindings.requestIP === 'function') {
    address = bindings.requestIP(raw)?.address;
  }
  return address?.trim() || undefined;
}

/**
 * Builds the RequestContext for a Hono request against one operation. With
 * a timeout the context's signal also aborts when it elapses, so the
 * implementation sees one signal for "stop now" whatever the reason. `raw`
 * is the Hono request when it is read: the route builds the context before
 * the body limit, and the webhook verifier and hono/body-limit each hand
 * the route a fresh copy of the request.
 */
export function requestContextOf<E extends Env>(
  c: Context<E>,
  operation: OperationSpec,
  abort?: AbortSignal,
  runtime?: Pick<RouterRuntimeOptions, 'permissionMatcher' | 'behaviorPermissions'>
): RequestContext {
  const raw = c.req.raw;
  const url = new URL(raw.url);
  const pathParams: Record<string, string> = {};
  for (const [name, value] of Object.entries(c.req.param() as Record<string, string | undefined>)) {
    if (value !== undefined) pathParams[name] = value;
  }
  const bindings = (c.env ?? {}) as SocketBindingsLike;
  const remoteAddress = remoteAddressOf(bindings, raw);
  const clientIp = clientIpOf(raw.headers, remoteAddress);
  const waitUntil = waitUntilOf(c, bindings);
  return {
    requestId: requestIdOf(raw),
    operation,
    method: raw.method,
    path: url.pathname,
    headers: raw.headers,
    get raw() {
      return c.req.raw;
    },
    signal: abort ? AbortSignal.any([raw.signal, abort]) : raw.signal,
    ...(remoteAddress !== undefined ? { remoteAddress } : {}),
    ...(clientIp !== undefined ? { clientIp } : {}),
    pathParams,
    query: url.searchParams,
    principal: null,
    serviceCaller: null,
    ...(runtime?.permissionMatcher ? { permissionMatcher: runtime.permissionMatcher } : {}),
    ...(runtime?.behaviorPermissions?.length ? { behaviorPermissions: runtime.behaviorPermissions } : {}),
    ...(waitUntil ? { waitUntil } : {}),
    responseHeaders: new Headers(),
  };
}

/** Sets each header of named on headers; a Set-Cookie is added beside the ones there. */
function setHeaders(headers: Headers, named: Headers | Readonly<Record<string, string>>): void {
  const source = named instanceof Headers ? named : new Headers({ ...named });
  for (const cookie of source.getSetCookie()) headers.append('set-cookie', cookie);
  source.forEach((value, name) => {
    if (name !== 'set-cookie') headers.set(name, value);
  });
}

/**
 * The headers that describe an answer's body, which are the answer's alone:
 * a response the runtime gives its Content-Type as it is sent does not
 * hold the header yet, and the context's would stand in for it.
 */
const BODY_HEADERS: ReadonlySet<string> = new Set(['content-type', 'content-length', 'content-encoding', 'transfer-encoding']);

/**
 * response with the headers a request's context adds to its answer
 * (RequestContext.responseHeaders, #1051): each one the answer does not
 * carry itself, but those that describe its body, and every Set-Cookie. A
 * response whose headers cannot change, as one a fetch answered, is
 * answered as a copy that holds them.
 */
function withResponseHeaders(response: Response, added: Headers | undefined): Response {
  if (!added) return response;
  const missing = new Headers();
  for (const cookie of added.getSetCookie()) missing.append('set-cookie', cookie);
  added.forEach((value, name) => {
    if (name !== 'set-cookie' && !BODY_HEADERS.has(name) && !response.headers.has(name)) missing.set(name, value);
  });
  if ([...missing.keys()].length === 0) return response;
  try {
    setHeaders(response.headers, missing);
    return response;
  } catch {
    // The headers are immutable: nothing was set.
  }
  try {
    const copy = new Response(response.body, response);
    setHeaders(copy.headers, missing);
    return copy;
  } catch {
    // A response no copy stands in for, as a protocol switch, goes as it is.
    return response;
  }
}

/** The store every mount without an explicit one shares, keyed by the options object it was mounted with. */
const defaultStores = new WeakMap<RouterRuntimeOptions, RateLimitStore>();

/** The subscription hub every mount without an explicit one shares, keyed by the options object. */
const defaultSubscriptionHubs = new WeakMap<RouterRuntimeOptions, SubscriptionHub>();

function subscriptionHubOf(options: RouterRuntimeOptions): SubscriptionHub {
  if (options.subscriptions) return options.subscriptions;
  let hub = defaultSubscriptionHubs.get(options);
  if (!hub) {
    hub = createSubscriptionHub();
    defaultSubscriptionHubs.set(options, hub);
  }
  return hub;
}

function rateLimitStoreOf(options: RouterRuntimeOptions): RateLimitStore {
  if (options.rateLimit?.store) return options.rateLimit.store;
  let store = defaultStores.get(options);
  if (!store) {
    store = new MemoryRateLimitStore();
    defaultStores.set(options, store);
  }
  return store;
}

/** Takes one token for the request, or throws the 429 problem. */
async function admit(ctx: RequestContext, limitPerMinute: number, options: RouterRuntimeOptions): Promise<void> {
  const keyOf = options.rateLimit?.keyOf ?? remoteAddressKey;
  const now = options.rateLimit?.now ?? Date.now;
  // `<namespace>.<name>`, the operation's name across the runtimes, which
  // the shared rate limit counts under (D75); neither holds a ':'.
  const key = `${ctx.operation.namespace}.${ctx.operation.name}:${keyOf(ctx)}`;
  const decision = await rateLimitStoreOf(options).take(key, limitPerMinute, now());
  if (!decision.allowed) throw tooManyRequests(decision.retryAfterSeconds);
}

/**
 * Counts the request against its route's principal limit (D131), after the
 * permission gate admitted ctx.principal: a request with no principal is
 * refused 400, a store failure 503, and one past the limit 429 with
 * Retry-After.
 */
async function admitPrincipal(ctx: RequestContext, limitPerMinute: number, store: PrincipalRateLimitStore, options: RouterRuntimeOptions): Promise<void> {
  const credential = ctx.principal?.credential;
  const principal = credential?.kind === 'apiKey' && credential.id ? `key:${credential.id}` : callerCountKey(ctx, options);
  if (!principal) {
    throw new HttpProblem(400, 'This operation is limited per principal and the request names none', { code: 'rate_limit_principal_missing' });
  }
  let decision: Awaited<ReturnType<PrincipalRateLimitStore['take']>>;
  try {
    decision = await store.take(`${ctx.operation.method} ${ctx.operation.path}`, principal, limitPerMinute, 60_000);
  } catch {
    throw new HttpProblem(503, 'Rate limit check is unavailable; try again shortly', { code: 'rate_limit_unavailable' });
  }
  if (!decision.allowed) {
    throw tooManyRequests(Math.max(1, Math.ceil(decision.retryAfterSeconds)), `This principal exceeded ${limitPerMinute} requests per minute`);
  }
}

/** A route declared @idempotent is never mounted without the store of its keys, so a missing one fails at startup. */
function requireIdempotencyStore(spec: OperationSpec, options: RouterRuntimeOptions): void {
  if (spec.idempotent && !options.idempotencyStore) {
    throw new Error(`${spec.name} is @idempotent and was mounted without an idempotencyStore, which keeps its keys (D140)`);
  }
}

/** Throws when a route that counts per principal is mounted without the store it counts in (D131). */
function requirePrincipalStore(spec: OperationSpec, rateLimitPerMinute: number | undefined, options: RouterRuntimeOptions): void {
  if (rateLimitPerMinute && spec.rateLimitKey === 'principal' && !options.principalRateLimitStore) {
    throw new Error(`${spec.namespace}.${spec.name}: its @rateLimit counts per principal, and principalRateLimitStore is required`);
  }
}

/** The effective @rateLimit and @timeout of one mount, after the mount's overrides; 0 or absent disables. */
function directivesOf(spec: OperationSpec, mount: MountOptions): { rateLimitPerMinute?: number; timeoutSeconds?: number } {
  const rateLimitPerMinute = mount.rateLimitPerMinute ?? spec.rateLimitPerMinute;
  const timeoutSeconds = mount.timeoutSeconds ?? spec.timeoutSeconds;
  return {
    ...(rateLimitPerMinute && rateLimitPerMinute > 0 ? { rateLimitPerMinute } : {}),
    ...(timeoutSeconds && timeoutSeconds > 0 ? { timeoutSeconds } : {}),
  };
}

/**
 * Runs `work` under the route's @timeout: past it, aborts `deadline` (and so
 * ctx.signal) and throws the 504 problem. The work itself cannot be
 * stopped; an implementation that honours ctx.signal stops early.
 */
async function withTimeout(timeoutSeconds: number | undefined, deadline: AbortController, work: () => Promise<Response>): Promise<Response> {
  if (!timeoutSeconds) return work();
  let timer: ReturnType<typeof setTimeout> | undefined;
  const elapsed = new Promise<never>((_resolve, reject) => {
    timer = setTimeout(() => {
      deadline.abort();
      reject(gatewayTimeout());
    }, timeoutSeconds * 1000);
  });
  try {
    return await Promise.race([work(), elapsed]);
  } finally {
    clearTimeout(timer);
  }
}

/** The Bearer scheme, which hono/bearer-auth parses (and answers 400 when malformed). */
const BEARER_SCHEME = /^bearer(?:\s|$)/iu;

/**
 * Reads a Bearer token with hono/bearer-auth into ctx.bearerToken. A request
 * without an Authorization header, or with another scheme (Basic, an API
 * key scheme), goes on to authenticate + authorize untouched, so an
 * Authenticator that does not use Bearer still sees it.
 */
function bearerMiddleware(contextOf: () => RequestContext): MiddlewareHandler {
  const parse = bearerAuth({
    verifyToken: async token => {
      contextOf().bearerToken = token;
      return true;
    },
  });
  return async (c, next) => {
    const header = c.req.header('authorization');
    if (!header || !BEARER_SCHEME.test(header.trim())) return next();
    return parse(c, next);
  };
}

/** Runs Hono middleware then `work`, so mount keeps the original `app.on(method, path, handler)` types. */
async function through<E extends Env>(c: Context<E>, middleware: MiddlewareHandler[], work: () => Promise<Response>): Promise<Response> {
  let response: Response | undefined;
  const dispatch = async (index: number): Promise<void> => {
    const current = middleware[index];
    if (!current) {
      response = await work();
      return;
    }
    const result = await current(c, () => dispatch(index + 1));
    if (result instanceof Response && response === undefined) {
      response = result;
    }
  };
  await dispatch(0);
  if (!response) throw new Error('route produced no response');
  return response;
}

function hasBody(spec: OperationSpec): boolean {
  return spec.method !== 'GET' && (spec.input !== undefined || spec.bodyParams.length > 0);
}

/**
 * The service step: establishes ctx.serviceCaller, then applies the route's
 * service clause. Resolves true when the caller stands in for the end user,
 * so the end-user step is skipped.
 */
async function establishServiceCaller(ctx: RequestContext, options: RouterRuntimeOptions): Promise<boolean> {
  const { service } = ctx.operation;
  if (options.authenticateService) ctx.serviceCaller = await options.authenticateService(ctx);
  else if (service) throw serviceUnauthorized('Service credential required');
  return authorizeService(ctx.serviceCaller, service);
}

/**
 * Resolves the binding of the request c carries and sets it on ctx
 * (RouterRuntimeOptions.bind, #1094); nothing for a router with no binder.
 * The binding ctx held is dropped first, so a binder that fails leaves
 * none behind. Throws what the binder throws, and RequestBindingError for
 * one that resolves to no object.
 */
async function bindRequest<E extends Env>(c: Context<E>, ctx: RequestContext, options: RouterRuntimeOptions): Promise<void> {
  const bind = options.bind;
  if (!bind) return;
  ctx.binding = undefined;
  const binding: unknown = await bind(c, ctx);
  if (binding === null || typeof binding !== 'object' || Array.isArray(binding)) {
    throw new RequestBindingError('unresolved', 'RouterOptions.bind resolved no binding for the request: nothing runs for it');
  }
  ctx.binding = binding as RequestBinding;
}

/**
 * The caller of the request, before the permission gate. On a router that
 * binds its requests, the binding's caller when it names one (#1097), with
 * the permissions the binding gives it and no others, and no one for
 * null; a request whose binding did not resolve has no caller to
 * establish and throws RequestBindingError. Otherwise the authenticator's,
 * and no one without an authenticator.
 */
async function callerOf(ctx: RequestContext, options: RouterRuntimeOptions): Promise<Principal | null> {
  if (options.bind) {
    const binding = ctx.binding;
    if (binding === undefined || binding === null || typeof binding !== 'object') {
      throw new RequestBindingError('unresolved', 'the router binds each request (RouterOptions.bind), and this one has no binding: no caller is established for it');
    }
    if (binding.caller === null) return null;
    if (binding.caller !== undefined) return externalPrincipal(binding.caller);
  }
  return options.authenticate ? options.authenticate(ctx) : null;
}

/** The kind a conformance record gives a principal: a share link alone is a party's, somebody of outside who came with a credential (#1360). */
function conformanceKindOf(principal: Principal): ConformanceActorKind {
  return principal.kind === 'link' ? 'party' : (principal.kind ?? 'user');
}

/**
 * Whether the end-user step establishes a caller for the request: on a route
 * that requires one, and on any route for a request with a share link
 * (#1360), which a public route holds to its end and opens rows by.
 */
function needsCaller(ctx: RequestContext, options: RouterRuntimeOptions): boolean {
  const { auth } = ctx.operation;
  return (!auth.public && auth.required) || carriesShareLink(options.authenticate, ctx.headers);
}

/**
 * How a limit counts the request's caller: by its subject, and for a share
 * link alone by the client's address too (#1360), since everyone who holds
 * the link is one subject.
 */
function callerCountKey(ctx: RequestContext, options: RouterRuntimeOptions): string | undefined {
  const principal = ctx.principal;
  return principal?.kind === 'link' ? `link:${principal.subject}:${(options.rateLimit?.keyOf ?? remoteAddressKey)(ctx)}` : principal?.subject;
}

/** The end-user step. */
async function establishCaller(ctx: RequestContext, options: RouterRuntimeOptions): Promise<void> {
  const { auth } = ctx.operation;
  const route = `${ctx.operation.method} ${ctx.operation.path}`;
  setConformanceRoute(route, ctx.operation.name);
  if (!needsCaller(ctx, options)) {
    setConformanceAuthVerdict('allow');
    return;
  }
  const seam = armSeam('auth_gate');
  try {
    const bridged = currentBridgedPrincipal();
    ctx.principal = bridged ?? (await callerOf(ctx, options));
    enforceAttachedModeration(ctx.principal, ctx.method, ctx.path);
    if (ctx.principal) {
      setConformanceActor(ctx.principal.subject, conformanceKindOf(ctx.principal), ctx.principal.actingFor?.subject);
    } else {
      setConformanceActor(undefined, 'anonymous');
    }
    const entry = options.accessLog ? callEntry(ctx.principal, ctx.operation.name, ctx.method) : undefined;
    if (entry) await options.accessLog!.record(entry);
    try {
      authorize(ctx.principal, auth, options.permissionMatcher);
    } catch (err) {
      setConformanceAuthVerdict('deny');
      seam.record({
        type: 'AuthCheck',
        route,
        operation: ctx.operation.name,
        required_permissions: [...auth.permissions],
        ...(ctx.principal ? { granted_permissions: [...ctx.principal.permissions] } : {}),
        verdict: 'deny',
      });
      throw err;
    }
    setConformanceAuthVerdict('allow');
    seam.record({
      type: 'AuthCheck',
      route,
      operation: ctx.operation.name,
      required_permissions: [...auth.permissions],
      ...(ctx.principal ? { granted_permissions: [...ctx.principal.permissions] } : {}),
      verdict: 'allow',
    });
  } finally {
    seam.close();
  }
}

function problemFromHttpException(error: HTTPException): HttpProblem {
  if (error.status === 413) return payloadTooLarge();
  if (error.status === 401) return unauthorized();
  if (error.status === 504 || error.status === 408) return gatewayTimeout();
  if (error.status === 400) return badRequest(error.message || 'Bad Request');
  return new HttpProblem(error.status, error.message || 'Request failed');
}

function httpExceptionResponse(error: HTTPException, requestId: string): Response {
  const prepared = error.getResponse();
  if (prepared && prepared.headers.get('content-type') === 'application/problem+json') {
    return prepared;
  }
  return problemResponse(problemFromHttpException(error), requestId);
}

/**
 * The 400 of a write whose value its column refuses, such as a document a
 * RichText field may not hold (InvalidValueError), for an operation the
 * implementation writes, or undefined for any other error. It names the
 * field as the body's own check does (#1348).
 */
function refusedValue(error: unknown): HttpProblem | undefined {
  if (!(error instanceof Error) || error.name !== 'InvalidValueError') return undefined;
  // By its name, since a bundle may hold the class twice, and by its members,
  // since an app may have an error of that name.
  const { field, reasons } = error as Error & { field?: unknown; reasons?: unknown };
  if (typeof field !== 'string' || !Array.isArray(reasons)) return undefined;
  return badRequest('A value does not fit its field', {
    cause: error,
    details: { reason: 'validation failed' },
    extensions: { errors: { [field]: reasons.map(message => ({ validator: 'richText', message })) } },
  });
}

/**
 * The 403 of a write the repositories refuse its caller, for an operation the
 * implementation writes: a share link alone writes no row whatever runs
 * behind @linkAccess() (#1360), and neither does a caller who only reads the
 * row. Its words stay in the server, since they name the row; needs is what
 * the caller lacks.
 */
function refusedAccess(error: unknown): HttpProblem | undefined {
  if (!(error instanceof Error) || error.name !== 'AccessRefusedError') return undefined;
  const { needs } = error as Error & { needs?: unknown };
  return forbidden(undefined, { cause: error, ...(typeof needs === 'string' ? { details: { needs } } : {}) });
}

async function failureResponse(error: unknown, ctx: RequestContext, options: RouterRuntimeOptions): Promise<Response> {
  // Answered already, by this function, for a row of a batch (#819).
  if (error instanceof AnsweredFailure) return error.response;
  if (error instanceof HTTPException) {
    return httpExceptionResponse(error, ctx.requestId);
  }
  if (error instanceof HttpProblem) {
    const response = problemResponse(error, ctx.requestId);
    const retryAfter = (error.details as { retryAfterSeconds?: unknown } | undefined)?.retryAfterSeconds;
    if (error.status === 429 && typeof retryAfter === 'number') response.headers.set('retry-after', String(retryAfter));
    return response;
  }
  if (error instanceof Error && error.name === 'NoTenantError') {
    return problemResponse(forbidden('Tenant context is required', { cause: error }), ctx.requestId);
  }
  if (options.onError) {
    const mapped = await options.onError(error, ctx);
    if (mapped instanceof Response) return mapped;
    if (mapped instanceof HttpProblem) return problemResponse(mapped, ctx.requestId);
  }
  const refused = refusedValue(error) ?? refusedCheck(error) ?? refusedAccess(error);
  if (refused) return problemResponse(refused, ctx.requestId);
  logInternalError(options.logger, failureSiteOf(ctx), error);
  return problemResponse(internal(undefined, { cause: error }), ctx.requestId);
}

/**
 * Refuses a request whose path does not decode once the route has captured
 * a path parameter. Hono decodes each capture once, but leaves an escape it
 * cannot decode (bad hex, or bytes that are not UTF-8) as text, so `%ZZ`
 * and `%25ZZ` would otherwise reach the implementation as the same value.
 */
function refuseUndecodablePath(ctx: RequestContext): void {
  if (Object.keys(ctx.pathParams).length === 0) return;
  try {
    decodeURIComponent(ctx.path);
  } catch (error) {
    throw badRequest('The request path is not valid percent-encoding', { cause: error, details: { location: 'path' } });
  }
}

async function decode(ctx: RequestContext, spec: OperationSpec): Promise<DecodedRequest> {
  // ctx.pathParams is already decoded: decoding it again would turn a
  // value such as `100%` into a URIError and `a%2541` into `aA`.
  refuseUndecodablePath(ctx);
  const path = decodeParams('path', spec.pathParams, name => {
    const value = ctx.pathParams[name];
    return value === undefined ? undefined : [value];
  });
  const query = decodeParams('query', spec.queryParams, name => {
    const values = ctx.query.getAll(name);
    return values.length > 0 ? values : undefined;
  });
  if (!hasBody(spec)) {
    return { path, query, body: {}, input: undefined };
  }
  if (spec.uploads) {
    // A multipart input (D81): its files, then its other fields.
    try {
      return { path, query, body: {}, ...(await decodeUploads(ctx, spec)) };
    } catch (error) {
      throw error instanceof HttpProblem ? error : inputRefusal(error);
    }
  }
  const raw = await parseJsonBody(ctx.raw);
  let input: unknown;
  if (spec.input) {
    if (raw === undefined) {
      if (spec.input.required) throw badRequest('Request body is required');
    } else {
      try {
        input = spec.input.parse(raw);
      } catch (error) {
        throw inputRefusal(error);
      }
    }
  }
  const body: Record<string, unknown> = {};
  if (spec.bodyParams.length > 0) {
    if (raw === undefined && spec.bodyParams.some(param => param.required)) {
      throw badRequest('Request body is required');
    }
    if (raw !== undefined && (typeof raw !== 'object' || raw === null || Array.isArray(raw))) {
      throw badRequest('Request body must be a JSON object');
    }
    const object = (raw ?? {}) as Record<string, unknown>;
    // Every body parameter is decoded from its JSON value, never through
    // the string decoding of path and query values: a list element is not
    // split on commas, and a value of the wrong JSON type is refused.
    for (const param of spec.bodyParams) {
      const value = decodeJsonParam('body', param, object[param.name]);
      if (value !== undefined) body[param.name] = value;
    }
  }
  return { path, query, body, input };
}

/**
 * The 400 of a body the input type refuses, as every generated server
 * answers it: `details` says where (`body`) and why, from the generated
 * parser's ParseError (`expected an object`, `unknown fields: a, b`,
 * `validation failed`), and the top-level `errors` member holds an
 * undeclared key's or a broken rule's field errors, keyed by path, as the
 * SDKs read them.
 */
function inputRefusal(error: unknown): HttpProblem {
  const parsed = (typeof error === 'object' && error !== null ? error : {}) as { reason?: unknown; errors?: unknown };
  const reason = typeof parsed.reason === 'string' ? parsed.reason : 'does not match the declared type';
  const errors = typeof parsed.errors === 'object' && parsed.errors !== null ? parsed.errors : undefined;
  return badRequest('Request body does not match the declared input', {
    cause: error,
    details: { location: 'body', reason },
    ...(errors !== undefined ? { extensions: { errors } } : {}),
  });
}

/** A list-of-lists result with every nullish list as []: an inner list is never null on the wire. */
function listOfListsResult(data: unknown): unknown {
  if (data === undefined || data === null) return [];
  return Array.isArray(data) ? data.map((row: unknown) => row ?? []) : data;
}

function successResponse(result: unknown, requestId: string, spec: OperationSpec, request?: Request, context?: Headers): Response {
  if (result instanceof Response) return result;
  // A sandboxed file answer merges the context's Content-Security-Policy
  // into its own; the route adds the context's other headers (runRoute).
  if (spec.download) return downloadResponse(result, spec.download, requestId, request, context);
  const shape = spec.outputIsArrayOfArrays ? listOfListsResult : (data: unknown) => data;
  if (result instanceof OperationResult) {
    return envelopeResponse(shape(result.data), requestId, result.status, result.headers);
  }
  return envelopeResponse(shape(result) ?? null, requestId);
}

/**
 * The mount's webhook verifier. An @hmacVerified operation is never mounted
 * without one, so a missing verifier fails at startup, not on a request.
 */
function webhookVerifierOf(spec: OperationSpec, mount: MountOptions): WebhookVerifier | undefined {
  if (spec.webhookProvider !== undefined && !mount.webhookVerifier) {
    throw new Error(`${spec.name} is @hmacVerified({ provider: '${spec.webhookProvider}' }) and was mounted without a webhook verifier`);
  }
  return mount.webhookVerifier;
}

/**
 * Runs the webhook verifier. It may read the body to check the signature,
 * so the rest of the route reads a copy of the request taken before it ran.
 */
function webhookMiddleware(verifier: WebhookVerifier): MiddlewareHandler {
  return async (c, next) => {
    const unread = c.req.raw.clone();
    return verifier(c, async () => {
      c.req.raw = unread;
      await next();
    });
  };
}

/** The steps of one mount, after its overrides; undefined skips a step. */
interface RouteSteps {
  readonly webhookVerifier: WebhookVerifier | undefined;
  readonly rateLimitPerMinute: number | undefined;
  readonly bodyLimitBytes: number | undefined;
  readonly timeoutSeconds: number | undefined;
  /** The route's check (D98), which runs no implementation and so keeps no idempotency key. */
  readonly check?: boolean;
}

/**
 * Runs one route: the webhook verifier, the rate limit, the body limit, the
 * service step and the permission gate, in the Go router's order, then
 * `work` (decoding and the implementation, or a manual handler) under the
 * timeout. Every refusal is the problem envelope. One RequestContext serves
 * every step, so the callers the steps establish reach the implementation.
 */
async function runRoute<E extends Env>(
  c: Context<E>,
  spec: OperationSpec,
  options: RouterRuntimeOptions,
  steps: RouteSteps,
  work: (ctx: RequestContext) => Promise<Response>
): Promise<Response> {
  const deadline = new AbortController();
  let built: RequestContext | undefined;
  // Built by the first step that needs it, after the verifier has handed
  // the route its copy of the request.
  const contextOf = (): RequestContext => (built ??= requestContextOf(c, spec, steps.timeoutSeconds ? deadline.signal : undefined, options));
  const refusing =
    (step: (ctx: RequestContext) => Promise<void>): MiddlewareHandler =>
    async (_c, next) => {
      const ctx = contextOf();
      try {
        await step(ctx);
      } catch (error) {
        return failureResponse(error, ctx, options);
      }
      await next();
    };
  const middleware: MiddlewareHandler[] = [];
  const { minClientVersions, responseHeaders } = options;
  if (responseHeaders) {
    // Before every other step, so each refusal carries them too (#1051).
    // It reads no body, so the verifier still takes its copy unread.
    middleware.push(
      refusing(async ctx => {
        const named = await responseHeaders(ctx);
        if (named) setHeaders(ctx.responseHeaders, named);
      })
    );
  }
  if (minClientVersions) {
    // Reads one header, so it runs before the verifier takes its copy of
    // the request (D143).
    middleware.push(async (current, next) => {
      const refusal = clientTooOld(minClientVersions, current.req.header(CLIENT_VERSION_HEADER));
      if (refusal) return problemResponse(clientTooOldProblem(refusal), requestIdOf(current.req.raw.headers));
      await next();
    });
  }
  if (steps.webhookVerifier) middleware.push(webhookMiddleware(steps.webhookVerifier));
  const { rateLimitPerMinute } = steps;
  const perPrincipal = spec.rateLimitKey === 'principal';
  if (rateLimitPerMinute && !perPrincipal) middleware.push(refusing(ctx => admit(ctx, rateLimitPerMinute, options)));
  if (steps.bodyLimitBytes !== undefined) middleware.push(jsonBodyLimit(steps.bodyLimitBytes));
  // What the request runs with (#1094): resolved once, for a route with no
  // caller too, since its operation runs with the binding's implementations
  // and repositories.
  if (options.bind) middleware.push(refusing(ctx => bindRequest(c, ctx, options)));
  // A service caller that stands in for the end user skips the end-user step: no Bearer parse, no gate.
  let standsIn = false;
  if (options.authenticateService || spec.service) {
    middleware.push(
      refusing(async ctx => {
        standsIn = await establishServiceCaller(ctx, options);
      })
    );
  }
  const requiresCaller = !spec.auth.public && spec.auth.required;
  if (requiresCaller || carriesShareLink(options.authenticate, c.req.raw.headers)) {
    // An authenticator that reads Authorization itself gets the header as
    // the client sent it. In-process bridged dispatches (createRouterMcpBridge)
    // carry an already-verified Principal via AsyncLocalStorage and skip Bearer
    // extraction while still running accessLog and authorize(). So does a
    // request whose binding names its caller (#1097): the header is the
    // gateway's, in whatever form it forwards it, and is not parsed.
    if (!options.authenticate?.readsAuthorization) {
      const bearer = bearerMiddleware(contextOf);
      const bound = (): boolean => options.bind !== undefined && contextOf().binding?.caller !== undefined;
      middleware.push(async (current, next) => (standsIn || currentBridgedPrincipal() || bound() ? next() : bearer(current, next)));
    }
    middleware.push(
      refusing(async ctx => {
        if (!standsIn) await establishCaller(ctx, options);
      })
    );
  }
  const principalStore = options.principalRateLimitStore;
  if (rateLimitPerMinute && perPrincipal && principalStore) {
    middleware.push(refusing(ctx => admitPrincipal(ctx, rateLimitPerMinute, principalStore, options)));
  }
  const idempotent = spec.idempotent;
  const idempotencyStore = options.idempotencyStore;
  let response: Response;
  try {
    response = await through(c, middleware, async () => {
      const ctx = contextOf();
      const respond = async (): Promise<Response> => {
        try {
          // Clear any outer bridged Principal before executing user handler code
          // so nested in-process fetches never inherit the caller implicitly.
          return await withTimeout(steps.timeoutSeconds, deadline, () => withBridgedPrincipal(undefined, () => work(ctx)));
        } catch (error) {
          return failureResponse(error, ctx, options);
        }
      };
      if (!idempotent || !idempotencyStore) return respond();
      // After the permission gate, so a key is read for a caller it let
      // in alone, and around the timeout, whose 504 stores nothing (D140).
      // During a route check (D98, #594), peek read-only without inserting
      // or taking over a row so replays short-circuit confirmation.
      try {
        const url = new URL(ctx.raw.url);
        const idempotentRequest = {
          operation: `${spec.namespace}.${spec.name}`,
          principal: ctx.principal?.subject ?? (ctx.serviceCaller ? `service:${ctx.serviceCaller.deployable}` : ''),
          method: ctx.method,
          pathAndQuery: url.pathname + url.search,
          headers: ctx.headers,
          body: async () => new Uint8Array(await ctx.raw.clone().arrayBuffer()),
          requestId: ctx.requestId,
          timeoutSeconds: steps.timeoutSeconds,
        };
        if (steps.check) {
          return await peekIdempotent(idempotentRequest, idempotent, idempotencyStore, respond);
        }
        return await runIdempotent(idempotentRequest, idempotent, idempotencyStore, respond);
      } catch (error) {
        return failureResponse(error, ctx, options);
      }
    });
  } catch (error) {
    deadline.abort();
    response = await failureResponse(error, contextOf(), options);
  }
  // What the request's context adds to the answer, whatever the answer is
  // (#1051): outside the idempotency step, so a stored answer holds none
  // of it and its replay carries this request's.
  return withResponseHeaders(response, built?.responseHeaders);
}

/**
 * The check of one mounted route (D98): the route's steps but the rate
 * limit, then what its work does before the implementation, and nothing
 * after.
 */
interface RouteCheck {
  readonly method: string;
  readonly path: string;
  readonly run: (c: Context) => Promise<Response>;
}

/** The checks of the routes mounted on each app, in the order they were mounted. */
const routeChecks = new WeakMap<object, RouteCheck[]>();

/** The router each app's checks run on, built for the number of checks it holds. */
const checkRouters = new WeakMap<object, { readonly checks: number; readonly router: Hono }>();

/**
 * Records the check of the route mounted on app at method and path: its
 * steps but the rate limit, which counts the runs alone, so a call that is
 * checked, confirmed and run takes one token, as a request does; then
 * work, what the route does before its implementation.
 */
function addRouteCheck<E extends Env>(
  app: Hono<E>,
  method: string,
  path: string,
  spec: OperationSpec,
  options: RouterRuntimeOptions,
  steps: RouteSteps,
  work: (ctx: RequestContext, c: Context<E>) => void | Response | HttpProblem | Promise<void | Response | HttpProblem>
): void {
  const checkSteps: RouteSteps = { ...steps, rateLimitPerMinute: undefined, check: true };
  const run = (c: Context<E>) =>
    runRoute(c, spec, options, checkSteps, async ctx => {
      const outcome = await work(ctx, c);
      if (outcome instanceof Response) return outcome;
      if (outcome instanceof HttpProblem) return problemResponse(outcome, ctx.requestId);
      return reached();
    });
  const check: RouteCheck = { method, path, run: run as unknown as RouteCheck['run'] };
  const checks = routeChecks.get(app);
  if (checks) checks.push(check);
  else routeChecks.set(app, [check]);
}

/** What a check answers a request nothing refused: it would reach the implementation. */
function reached(): Response {
  return new Response(null, { status: 204 });
}

/**
 * The router app's checks run on, which no client reaches: built on first
 * use, and again once more routes are mounted, since a Hono router takes no
 * route after it first matches.
 */
function checkRouterOf(app: object): Hono | undefined {
  const checks = routeChecks.get(app);
  if (!checks) return undefined;
  const built = checkRouters.get(app);
  if (built?.checks === checks.length) return built.router;
  const router = new Hono();
  for (const check of checks) router.on(check.method, check.path, check.run);
  // A request no route of app answers leaves nothing to check.
  router.notFound(() => reached());
  checkRouters.set(app, { checks: checks.length, router });
  return router;
}

/**
 * Runs request through the check of the route app mounted for it with
 * mountOperation or mountManualOperation (D98): every step the route runs
 * before its implementation but the rate limit (the webhook verifier, the
 * body limit, the service step, the authenticator and the permission
 * gate), then the decoding of the path, the query and the body by the
 * operation's strict parser, or a manual route's check of its path, and no
 * implementation or handler. Answers the route's refusal, its problem
 * response, or undefined when the request would reach the implementation,
 * or when app mounted no route for it, which leaves nothing to check. The
 * MCP endpoint checks the call of a tool that asks the person this way
 * before it asks them.
 */
export async function checkRoute<E extends Env>(app: Hono<E>, request: Request, env?: E['Bindings']): Promise<Response | undefined> {
  const router = checkRouterOf(app);
  if (!router) return undefined;
  const response = await router.fetch(request, env);
  return response.status >= 400 || response.headers.get(IDEMPOTENT_REPLAY_HEADER) === 'true' ? response : undefined;
}

/**
 * The caller check of a subscription on the multiplexed socket (#696): the
 * service step and the end-user step of the route of ctx.operation, as
 * mountOperation runs them and as a per-route stream runs them again before
 * each run, over the socket's headers. It sets ctx.principal and
 * ctx.serviceCaller, and throws the route's 401 or 403. A public route, or
 * one that does not require a caller, leaves ctx.principal null.
 */
export function subscriptionCallerCheck(options: RouterRuntimeOptions = {}): (ctx: RequestContext) => Promise<void> {
  return async ctx => {
    const spec = ctx.operation;
    ctx.principal = null;
    ctx.serviceCaller = null;
    let standsIn = false;
    if (options.authenticateService || spec.service) {
      standsIn = await establishServiceCaller(ctx, options);
    }
    if (standsIn || !needsCaller(ctx, options)) return;
    if (!options.authenticate?.readsAuthorization) {
      const header = ctx.headers.get('authorization')?.trim() ?? '';
      ctx.bearerToken = BEARER_SCHEME.test(header) ? header.slice('bearer'.length).trim() || undefined : undefined;
    }
    await establishCaller(ctx, options);
  };
}

/**
 * The tenant resolver of a multiplexed socket (#927, #923): runs
 * tenantMiddleware with options over the socket's upgrade request, as the
 * API's router runs it ahead of its routes, and answers the tenant it
 * resolved, undefined when it resolved none (a skipped path, or a tenant
 * failClosedOnUnknownHost false lets through), or the middleware's answer,
 * the uniform 404 of an unknown tenant or the 500 of a failed lookup, which
 * refuses the upgrade.
 */
export function requestTenantResolver(
  options: TenantMiddlewareOptions,
  errors: { readonly logger?: Logger } = {}
): MultiplexTenantResolver {
  const resolved = new WeakMap<Request, TenantContext | undefined>();
  const app = new Hono();
  app.onError(errorHandler(undefined, errors));
  app.use('*', tenantMiddleware(options));
  app.all('*', c => {
    resolved.set(c.req.raw, currentTenant());
    return c.body(null, 204);
  });
  return async request => {
    const response = await app.fetch(request);
    return resolved.has(request) ? resolved.get(request) : response;
  };
}

/**
 * Mounts one generated operation: the full pipeline around `handler`, which
 * receives the decoded request and returns the implementation's result (a
 * view, an OperationResult, or a finished Response). Records the route's
 * check, which decodes a request and runs no handler (checkRoute, D98).
 */
export function mountOperation<E extends Env>(
  app: Hono<E>,
  spec: OperationSpec,
  handler: OperationHandler,
  options: RouterRuntimeOptions = {},
  mount: MountOptions = {}
): void {
  const jsonLimitBytes = options.bodyLimitBytes ?? DEFAULT_BODY_LIMIT_BYTES;
  // An input with file parts (D81) is capped by its files' limits beside the JSON cap.
  const limitBytes =
    mount.bodyLimitBytes ?? spec.bodyLimitBytes ?? (spec.uploads ? uploadBodyLimitBytes(spec.uploads, jsonLimitBytes) : jsonLimitBytes);
  const { rateLimitPerMinute, timeoutSeconds } = directivesOf(spec, mount);
  requirePrincipalStore(spec, rateLimitPerMinute, options);
  requireIdempotencyStore(spec, options);
  const steps: RouteSteps = {
    webhookVerifier: webhookVerifierOf(spec, mount),
    rateLimitPerMinute,
    bodyLimitBytes: hasBody(spec) ? limitBytes : undefined,
    timeoutSeconds,
  };
  const path = honoPath(mount.path ?? spec.path);
  app.on(spec.method, path, c =>
    runRoute(c, spec, options, steps, async ctx => {
      const request = await decode(ctx, spec);
      const recheckAuth: RecheckCaller = async () => {
        // The binding anew (#1094, #1097), so the run that follows is
        // the caller's as it is now, not as the stream opened.
        await bindRequest(c, ctx, options);
        let standsIn = false;
        if (options.authenticateService || spec.service) {
          standsIn = await establishServiceCaller(ctx, options);
        }
        if (!standsIn && needsCaller(ctx, options)) {
          await establishCaller(ctx, options);
        }
      };
      if (spec.subscribable && options.subscriptionsSse !== false && acceptsEventStream(ctx.headers)) {
        const hub = subscriptionHubOf(options);
        const clientSignal = disconnectSignal(c);
        return serveSubscription({
          ctx,
          spec,
          subscribable: spec.subscribable,
          hub,
          signal: clientSignal,
          permissionMatcher: options.permissionMatcher ?? hasAnyPermission,
          recheckAuth,
          run: () => handler(ctx, request),
          onError: options.onError,
          logger: options.logger,
          ...(options.subscriptionsMaxQueueFrames !== undefined ? { maxQueueFrames: options.subscriptionsMaxQueueFrames } : {}),
          ...(options.subscriptionsMaxQueueBytes !== undefined ? { maxQueueBytes: options.subscriptionsMaxQueueBytes } : {}),
        });
      }
      return successResponse(await withCaller(ctx.principal, () => handler(ctx, request, recheckAuth)), ctx.requestId, spec, ctx.raw, ctx.responseHeaders);
    })
  );
  const precheck = mount.check ?? options.operationChecks?.[spec.name] ?? handler.check;
  addRouteCheck(app, spec.method, path, spec, options, steps, async ctx => {
    const request = await decode(ctx, spec);
    if (precheck) return withCaller(ctx.principal, () => precheck(ctx, request));
  });
}

/**
 * Mounts a @manualRouteRegistration operation: the webhook verifier, rate
 * limit, body limit (when the spec or the mount declares one), service step
 * and auth gate run, then the service's handler owns the request and
 * response, under the timeout and bound to ctx.principal via withCaller
 * (matching mountOperation: authenticated routes see their principal, and
 * public/unauthenticated routes with null principal run within ANONYMOUS).
 * A timeout covers the handler's return of a Response; a streaming body it
 * has started is not cut, and lazy ReadableStream callbacks running after
 * return must capture and re-enter caller context with withCaller if they
 * touch deps.orm. Without a handler the route answers 501 so a forgotten
 * hook is visible, not a 404. Records the route's check, which runs the
 * steps and no handler, which reads the request itself (checkRoute, D98).
 */
export function mountManualOperation<E extends Env>(
  app: Hono<E>,
  spec: OperationSpec,
  handler: ManualRouteHandler<E> | undefined,
  options: RouterRuntimeOptions = {},
  mount: MountOptions = {}
): void {
  const directives = directivesOf(spec, mount);
  const { timeoutSeconds } = directives;
  // The handler's own setting of the limit, when it has one (#1039).
  const limit =
    directives.rateLimitPerMinute && handler?.rateLimitPerMinute ? handler.rateLimitPerMinute(directives.rateLimitPerMinute) : directives.rateLimitPerMinute;
  const rateLimitPerMinute = limit && limit > 0 ? limit : undefined;
  requirePrincipalStore(spec, rateLimitPerMinute, options);
  requireIdempotencyStore(spec, options);
  const steps: RouteSteps = {
    webhookVerifier: webhookVerifierOf(spec, mount),
    rateLimitPerMinute,
    bodyLimitBytes: mount.bodyLimitBytes ?? spec.bodyLimitBytes,
    timeoutSeconds,
  };
  // What the route does before the handler, which then owns the request.
  const prepare = (ctx: RequestContext): ManualRouteHandler<E> => {
    if (!handler) throw notImplemented(`${spec.name} has no manual route handler`);
    refuseUndecodablePath(ctx);
    return handler;
  };
  const path = honoPath(mount.path ?? spec.path);
  app.on(spec.method, path, c => runRoute(c, spec, options, steps, async ctx => withCaller(ctx.principal, () => prepare(ctx)(c, ctx))));
  const precheck: ManualRouteCheck<E> | undefined = (mount.manualCheck as ManualRouteCheck<E> | undefined) ?? handler?.check;
  addRouteCheck(app, spec.method, path, spec, options, steps, async (ctx, c) => {
    prepare(ctx);
    if (precheck) return withCaller(ctx.principal, () => precheck(c, ctx));
  });
}

/**
 * The answer of a generated export (#820): every row read answers, a page
 * at a time, as lines (exportStream), a failure told as the route tells it.
 * recheck, which the route hands its handler, runs before each page after
 * the first, which then is the caller's as it is now.
 */
export function exportOperation(
  ctx: RequestContext,
  options: RouterRuntimeOptions,
  spec: PageSpec,
  read: (page: PageRequest) => Promise<Page<unknown>>,
  recheck?: RecheckCaller
): Promise<Response> {
  return exportStream(
    ctx,
    spec,
    async page => {
      if (page.cursor !== undefined) await recheck?.();
      return withCaller(ctx.principal, () => read(page));
    },
    failureAnswer(ctx, options)
  );
}

/** How the route of ctx answers a failure, for a batch (#819) and an export (#820), which read a failure of their own before the route does. */
export function failureAnswer(ctx: RequestContext, options: RouterRuntimeOptions): FailureAnswer {
  return error => failureResponse(error, ctx, options);
}

/** A notFound handler for the application root: the problem envelope with code not_found. */
export function notFoundHandler<E extends Env>(): (c: Context<E>) => Response {
  return c => problemResponse(notFound(), requestIdOf(c.req.raw));
}

/**
 * An onError handler for the application root, for failures raised outside a
 * generated route (hand-mounted routes, middleware). Same mapping as the
 * generated routes minus the operation context; a failure that answers 500
 * is logged through options.logger as a route's is (#1124).
 */
export function errorHandler<E extends Env>(
  map?: (error: unknown, requestId: string) => HttpProblem | Response | undefined,
  options: { readonly logger?: Logger } = {}
): (error: Error, c: Context<E>) => Response {
  return (error, c) => {
    const requestId = requestIdOf(c.req.raw);
    if (error instanceof HTTPException) return httpExceptionResponse(error, requestId);
    if (error instanceof HttpProblem) return problemResponse(error, requestId);
    if (error instanceof Error && error.name === 'NoTenantError') {
      return problemResponse(forbidden('Tenant context is required', { cause: error }), requestId);
    }
    const mapped = map?.(error, requestId);
    if (mapped instanceof Response) return mapped;
    if (mapped instanceof HttpProblem) return problemResponse(mapped, requestId);
    const refused = refusedValue(error) ?? refusedCheck(error);
    if (refused) return problemResponse(refused, requestId);
    logInternalError(options.logger, { requestId, method: c.req.method, path: c.req.path }, error);
    return problemResponse(internal(undefined, { cause: error }), requestId);
  };
}

interface NodeBindingsLike {
  incoming?: { once(event: 'aborted', listener: () => void): unknown };
  outgoing?: { writableEnded: boolean; once(event: 'close', listener: () => void): unknown };
}

/**
 * An AbortSignal that fires when the client goes away. On @hono/node-server
 * the socket is reachable through the bindings (`incoming`/`outgoing`) and
 * covers what the fetch Request's own signal misses for a streaming
 * response; elsewhere it is the request signal alone.
 */
export function disconnectSignal<E extends Env>(c: Context<E>): AbortSignal {
  const disconnected = new AbortController();
  const bindings = (c.env ?? {}) as NodeBindingsLike;
  const abort = () => {
    if (!bindings.outgoing || !bindings.outgoing.writableEnded) {
      disconnected.abort(new DOMException('Client disconnected', 'AbortError'));
    }
  };
  bindings.incoming?.once('aborted', abort);
  bindings.outgoing?.once('close', abort);
  return AbortSignal.any([c.req.raw.signal, disconnected.signal]);
}
