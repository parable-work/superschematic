import type { Context, Env, Hono } from 'hono';
import { isHiddenLifecycleHookName } from './agents-lifecycle.js';
import { authorize } from './auth.js';
import { callerKeyOf, withBridgedPrincipal } from './caller.js';
import { checkRoute, mountManualOperation, type RouterRuntimeOptions } from './hono.js';
import { IDEMPOTENCY_KEY_HEADER, IDEMPOTENT_REPLAY_HEADER, IdempotencyCode, isIdempotencyKey } from './idempotency.js';
import { logInternalError } from './internal-error.js';
import type { Logger } from './logger.js';
import {
  MCP_EVENTS_EXTENSION,
  McpEventError,
  type McpEventCaller,
  type McpEventSet,
} from './mcp-events.js';
import {
  DEFAULT_MCP_TASK_POLL_INTERVAL_MS,
  DEFAULT_MCP_TASK_TTL_MS,
  MCP_TASKS_EXTENSION,
  McpTaskError,
  mcpTaskCallerSnapshot,
  type McpTaskSet,
  type McpTaskToolConfig,
} from './mcp-tasks.js';
import {
  MCP_CONFIRMATION_ARGUMENT,
  MCP_CONFIRMATION_DECLINED,
  MCP_CONFIRMATION_INPUT,
  MCP_CONFIRMATION_REQUIRED,
  McpConfirmations,
  canonicalJson,
  type McpConfirmationBinding,
  type McpConfirmationRefusal,
  type McpConfirmationStore,
} from './mcpconfirm.js';
import type { Principal } from './auth.js';
import type { OperationSpec, RequestContext } from './operation.js';
import { ErrorCode, HttpProblem, problemBody, type ProblemBody } from './problem.js';
import { readCapped } from './read-capped.js';
import type { Revealable } from './secret.js';

export {
  DEFAULT_MCP_CONFIRMATION_TTL_SECONDS,
  MCP_CONFIRMATION_ARGUMENT,
  MCP_CONFIRMATION_DECLARATION,
  MCP_CONFIRMATION_DECLINED,
  MCP_CONFIRMATION_INPUT,
  MCP_CONFIRMATION_REQUIRED,
  MIN_MCP_CONFIRMATION_KEY_BYTES,
  McpConfirmations,
  MemoryMcpConfirmationStore,
  MemoryStoreMcpConfirmationStore,
  canonicalJson,
  memoryStoreConfirmationStore,
} from './mcpconfirm.js';
export type {
  McpConfirmationBinding,
  McpConfirmationMode,
  McpConfirmationOptions,
  McpConfirmationRefusal,
  McpConfirmationStore,
  McpConfirmationToken,
} from './mcpconfirm.js';
export {
  DEFAULT_MCP_TASK_POLL_INTERVAL_MS,
  DEFAULT_MCP_TASK_TTL_MS,
  MCP_RELATED_TASK_KEY,
  MCP_TASKS_EXTENSION,
  McpTaskError,
  MemoryMcpTaskStore,
  mcpTaskCallerSnapshot,
  relatedTaskMeta,
} from './mcp-tasks.js';
export type {
  McpCreateTaskResult,
  McpTaskCaller,
  McpTaskCreateRequest,
  McpTaskErrorPayload,
  McpTaskMode,
  McpTaskRecord,
  McpTaskSet,
  McpTaskStatus,
  McpTaskToolConfig,
  MemoryMcpTaskStoreOptions,
} from './mcp-tasks.js';
export {
  DEFAULT_MCP_EVENT_DELIVERY_MODES,
  DEFAULT_MCP_EVENT_WEBHOOK_MAX_TTL_SECONDS,
  DEFAULT_STANDARD_WEBHOOK_TOLERANCE_SECONDS,
  MCP_EVENTS_EXTENSION,
  McpEventError,
  MemoryMcpEventStore,
  mcpEventAuthorizer,
  signStandardWebhook,
  validateWebhookCallbackUrl,
  verifyStandardWebhook,
} from './mcp-events.js';
export {
  DEFAULT_MCP_TASK_TABLE,
  SqlMcpTaskStore,
  postgresMcpTaskStore,
  sqliteMcpTaskStore,
} from './mcp-tasks-sql.js';
export type { McpStoredTask, McpTaskTable, McpTaskTool, McpTaskWorkAction, McpTaskWorkMessage, SqlMcpTaskStoreOptions } from './mcp-tasks-sql.js';
export { intersectPermissions, mcpTaskCallerOf, mcpTaskPrincipal, mcpTaskPrincipalOf, mcpTaskRunner } from './mcp-task-runner.js';
export type { McpTaskCallResult, McpTaskPrincipalOf, McpTaskRunner, McpTaskRunnerOptions } from './mcp-task-runner.js';
export type { McpPgPool, McpSql, McpSqlTx } from './mcp-sql.js';
export { mcpTxOf, ormMcpSql } from './mcp-sql.js';
export {
  DEFAULT_MCP_WEBHOOK_MAX_DEAD_LETTERS,
  DEFAULT_MCP_WEBHOOK_TIMEOUT_MS,
  mcpWebhookDeliverer,
} from './mcp-webhook-deliveries.js';
export type { McpWebhookDeliverer, McpWebhookDeliveryClaim, McpWebhookDelivererOptions, McpWebhookTarget } from './mcp-webhook-deliveries.js';
export {
  DEFAULT_WEBHOOK_SECRET_OVERLAP_SECONDS,
  WEBHOOK_TEST_EVENT,
  WebhookEndpoints,
  webhookEndpointOperation,
} from './webhook-endpoints.js';
export type {
  CreateWebhookEndpointInput,
  RotateWebhookEndpointSecretInput,
  UpdateWebhookEndpointInput,
  WebhookDelivery,
  WebhookDeliveryState,
  WebhookEndpoint,
  WebhookEndpointCaller,
  WebhookEndpointDisabledReason,
  WebhookEndpointOperationName,
  WebhookEndpointRequest,
  WebhookEndpointSecret,
  WebhookEndpointsOptions,
  WebhookEvent,
} from './webhook-endpoints.js';
export { DeadLetter, isDeadLetter } from './queue-core.js';
export type { PermissionMatcher } from './auth.js';
/** The database a durable MCP set is built over: a pg Pool, a SqlDatabase (SQLite, D1), or a runner (ormMcpSql). */
export type McpStoreDatabase = import('./mcp-sql.js').McpPgPool | import('./d1.js').SqlDatabase | import('./mcp-sql.js').McpSql;
export {
  DEFAULT_MCP_EVENT_LOG_TABLE,
  DEFAULT_MCP_EVENT_RETENTION_SECONDS,
  DEFAULT_MCP_EVENT_SUBSCRIPTION_TABLE,
  DEFAULT_MCP_EVENT_WAKE_INTERVAL_MS,
  SqlMcpEventStore,
  mcpEventBridge,
  mcpEventRowId,
  mcpEventSubscriberOf,
  mcpEventSubscriberPrincipalOf,
  postgresMcpEventStore,
  readsSubjectAs,
  sqliteMcpEventStore,
} from './mcp-events-sql.js';
export type {
  McpEventBridgeOptions,
  McpEventDeliveryMessage,
  McpEventLogTable,
  McpEventPublishOptions,
  McpEventSubjectAuthorizer,
  McpRaisedEvent,
  McpEventSubject,
  McpEventSource,
  McpEventSubscriber,
  McpEventSubscriberLookup,
  McpEventSubscriptionTable,
  McpWebhookBody,
  PerMcpEvent,
  SqlMcpEventStoreOptions,
} from './mcp-events-sql.js';
export type {
  McpEventAuthorizer,
  McpEventCaller,
  McpEventDefinition,
  McpEventDeliveryMode,
  McpEventOccurrence,
  McpEventPollRequest,
  McpEventPollResult,
  McpEventRequirement,
  McpEventSet,
  McpEventStreamRequest,
  McpEventSubscribeRequest,
  McpEventSubscribeResult,
  McpEventUnsubscribeResult,
  MemoryMcpEventStoreOptions,
  StandardWebhookHeaders,
} from './mcp-events.js';
export {
  checkWebhookAddress,
  checkWebhookUrl,
  loadWebhookPolicy,
  MCP_WEBHOOK_ALLOW_CIDRS,
  MCP_WEBHOOK_ALLOW_HOSTS,
  MCP_WEBHOOK_ALLOW_HTTP,
  parseWebhookPolicy,
  postWebhook,
  WEBHOOK_REFUSAL_REASONS,
  webhookLookup,
  WebhookRefusal,
} from './mcp-webhook-policy.js';
export type { McpWebhookPolicy, WebhookPost, WebhookRefusalReason, WebhookResolver, WebhookResponse } from './mcp-webhook-policy.js';

/*
The MCP endpoint of a generated API (D81): POST /api/mcp serves the API's
visible @mcp operations as MCP tools over the streamable HTTP transport,
statelessly, with the conventions this file copied from the engine's own
endpoint, which went with the engine (D103, #587):

- The 2025 revisions (a request with no per-request _meta envelope):
  initialize, negotiating one of MCP_INITIALIZE_VERSIONS, ping, tools/list
  and tools/call, alone or in a batch. A request answers 200 with a
  text/event-stream body of one `message` event per request; notifications
  and posted responses alone answer 202.
- 2026-07-28 (a request whose params._meta carries the
  io.modelcontextprotocol/protocolVersion claim): server/discover, ping,
  tools/list and tools/call, each answered as one JSON body, every result
  marked complete and stamped with the server's identity.
- GET and DELETE answer 405: a stateless server keeps no session and opens
  no stream.

serveMcp is the transport over any tool set; mountMcp mounts it on a
generated router with the router's own tools. The endpoint goes through
the runtime like every route: its auth gate, with the router's
authenticator or identity service, establishes the caller, and the list
holds the tools whose routes that caller may call. A tools/call runs in
process through the router, as a request to its operation's route that
carries the caller's credentials, so the route's rate limit, body limit,
service step, permission check, validation and timeout apply unchanged. A
call the route refuses returns a tool error (isError) whose structured
content is the problem document the route answered; a tool the caller has
not got is a JSON-RPC invalid-params error.

A tool whose invocation policy is ask runs only once the person confirms
the call (D93; McpToolSet.confirms, mcpconfirm.ts):

- A 2026-07-28 client whose envelope's capabilities elicit forms is asked
  in band: the call answers input_required with one elicitation/create,
  whose message is the call's summary, and its requestState a confirmation
  the client sends back with the person's answer. accept runs the call;
  decline and cancel are a tool error, confirmation_declined, and run
  nothing.
- Any other client, every client of the 2025 revisions among them, gets a
  two-step confirmation: the call answers a tool error,
  confirmation_required, whose details hold the summary and a
  confirmationToken, and runs nothing; the same call with that token in
  its confirmationToken argument runs. A stateless 2025 server keeps no
  session, so it neither remembers the capabilities a client declared at
  initialize nor routes the answer to a request it sent mid-call back to
  the call that waits for it, which may be on another replica; 2026-07-28
  carries the request and the answer in the call itself.

A token binds the tool, the caller and the exact arguments, expires, is
claimed once, and is an HMAC under the endpoint's confirmation key; one
that does not redeem asks again, saying why.

Only a call that would reach the tool's implementation is confirmed (D98):
before the endpoint mints a confirmation, asks a client to elicit, or
redeems a token or a requestState, it checks the call (McpToolSet.check),
on a generated router through its route's own checks (hono.ts's
checkRoute): the arguments decoded and validated as the route decodes them,
and the route's body limit, service step, authenticator and permission
gate. A call they refuse answers their refusal at once, a tool error
carrying the route's problem, and mints and claims nothing.
*/

/** The 2025 revisions initialize negotiates, the newest first: the one a client asks for when it is here, else the first. */
export const MCP_INITIALIZE_VERSIONS: readonly string[] = ['2025-11-25', '2025-06-18', '2025-03-26', '2024-11-05', '2024-10-07'];

/** The revisions server/discover offers: those a request names in its _meta envelope. */
export const MCP_DISCOVER_VERSIONS: readonly string[] = ['2026-07-28'];

/** The largest body the endpoint reads, the official SDK's limit. */
export const MCP_MAX_BODY_BYTES = 4 * 1024 * 1024;

/** Where a generated router serves its MCP endpoint. */
export const MCP_PATH = '/api/mcp';

// The first revision that carries its version in each request's envelope;
// revisions are dates, so a later one compares greater.
const FIRST_MODERN = '2026-07-28';
const MAX_BATCH = 100;

const VERSION_KEY = 'io.modelcontextprotocol/protocolVersion';
const CLIENT_INFO_KEY = 'io.modelcontextprotocol/clientInfo';
const CLIENT_CAPABILITIES_KEY = 'io.modelcontextprotocol/clientCapabilities';
const SERVER_INFO_KEY = 'io.modelcontextprotocol/serverInfo';

const PARSE_ERROR = -32700;
const INVALID_REQUEST = -32600;
const METHOD_NOT_FOUND = -32601;
const INVALID_PARAMS = -32602;
const INTERNAL_ERROR = -32603;
const SERVER_ERROR = -32000;
const HEADER_MISMATCH = -32020;
const UNSUPPORTED_VERSION = -32022;

/** The name and version initialize and every 2026-07-28 result report. */
export interface McpServerInfo {
  readonly name: string;
  readonly version: string;
}

/** What the transport says about the server. */
export interface McpServerOptions {
  readonly serverInfo: McpServerInfo;
  /** Instructions initialize gives the client; none when absent or empty. */
  readonly instructions?: string;
  /**
   * Mints and redeems the confirmations of the tools the tool set's
   * confirms names (D93). Without it a call of such a tool is refused and
   * runs nothing.
   */
  readonly confirmations?: McpConfirmations;
  /** Who is calling, which a confirmation is bound to: empty for no one. */
  readonly caller?: string;
  /**
   * The caller's principal, null for none, and the calling service's
   * deployable: a durable task records what bounds the principal
   * (callerJson, #1106), and an event set checks each event's permissions
   * against it.
   */
  readonly principal?: Principal | null;
  readonly deployable?: string | null;
  /** The request id a confirmation's problem carries; a fresh one unless given. */
  readonly requestId?: string;
  /** Optional MCP Tasks extension backend (`io.modelcontextprotocol/tasks`, SEP-2663). */
  readonly tasks?: McpTaskSet;
  /** Optional MCP Events extension backend (`io.modelcontextprotocol/events`, SEP-3415). */
  readonly events?: McpEventSet;
  /**
   * Where an unexpected error is logged (#1170): one line at error level
   * with the request id, the MCP method, the tool's name for tools/call,
   * and the error as logInternalError writes it, before the endpoint
   * answers -32603 "Internal error". Nothing of the error reaches the
   * client. mountMcp passes the router's logger; absent, createLogger()'s
   * JSON lines on stdout.
   */
  readonly logger?: Logger;
}

/** A tool as tools/list answers it. */
export interface McpTool {
  /** The tool's handle, its wire identifier. */
  readonly name: string;
  readonly title?: string;
  readonly description?: string;
  /** The JSON Schema of its arguments. */
  readonly inputSchema: unknown;
  /** Optional JSON Schema describing the tool's structured output (MCP 2025-06-18+). */
  readonly outputSchema?: unknown;
  readonly annotations?: Readonly<Record<string, unknown>>;
  readonly _meta?: Readonly<Record<string, unknown>>;
}

/** One item of a tool result's content. */
export type McpContent =
  | { readonly type: 'text'; readonly text: string }
  | { readonly type: 'resource'; readonly resource: { readonly uri: string; readonly mimeType: string; readonly blob: string } };

/**
 * What a tool call came to: a JSON result, sent as text and, for an
 * object, as structured content; content of another kind, sent as it is;
 * or a refusal, sent as a tool error whose structured content is the
 * problem document.
 */
export type McpCallOutcome = { readonly result: unknown } | { readonly content: readonly McpContent[] } | { readonly problem: ProblemBody };

/** Thrown by a tool set for a tool it has not got: the JSON-RPC invalid-params error. */
export class McpUnknownToolError extends Error {
  constructor(message: string) {
    super(message);
    this.name = 'McpUnknownToolError';
  }
}

export { isHiddenLifecycleHookName };

/** The tools one request is served: those its caller is offered, and how a call runs. */
export interface McpToolSet {
  /** Optional server-level domain instructions (e.g., `outputs.api.mcpInstructions`). */
  readonly instructions?: string;
  /** Optional OpenAPI 3.x document (JSON string or parsed object) for response-shape projection. */
  readonly openAPI?: string | Readonly<Record<string, unknown>>;
  list(): readonly McpTool[] | Promise<readonly McpTool[]>;
  call(name: string, args: Readonly<Record<string, unknown>>): Promise<McpCallOutcome>;
  /**
   * Optional hidden lifecycle hooks (`_Stop`, `_PostCompact`, etc.) registered on this tool set (#941).
   * Never returned to the model in `tools/list` and never callable via model-facing `tools/call`.
   */
  hooks?(): readonly McpTool[] | Promise<readonly McpTool[]>;
  /**
   * Invokes a registered hidden lifecycle hook by name (`_Stop`, `_PostCompact`) exclusively from
   * the internal agent dispatcher (#941). Returns undefined if this tool set has no such hook.
   */
  callHook?(name: string, args: Readonly<Record<string, unknown>>): Promise<McpCallOutcome | undefined>;
  /**
   * The tool name names when a call of it runs only once the person
   * confirms it, its invocation policy being ask (D93); undefined for a
   * tool that runs as called, or one the set has not got, whose call
   * refuses it. The endpoint confirms the call before it calls call, which
   * never sees the confirmationToken argument.
   */
  confirms?(name: string): McpTool | undefined | Promise<McpTool | undefined>;
  /**
   * Checks a call of tool name with args before its implementation runs (D98,
   * #594): returns the refusal (ProblemBody or McpCallOutcome) or a cached
   * idempotent replay outcome, or undefined when the call would reach the
   * implementation and needs confirmation. Throws McpUnknownToolError for a
   * tool the set has not got, as call does.
   */
  check?(
    name: string,
    args: Readonly<Record<string, unknown>>
  ): McpCallOutcome | ProblemBody | undefined | Promise<McpCallOutcome | ProblemBody | undefined>;
  /**
   * Optional per-tool MCP Tasks configuration (`@mcp({ task })`, SEP-2663).
   */
  taskConfig?(name: string): McpTaskToolConfig | undefined | Promise<McpTaskToolConfig | undefined>;
}

// A JSON-RPC error: its code, message and data.
interface RpcError {
  readonly code: number;
  readonly message: string;
  readonly data?: unknown;
}

function rpcError(code: number, message: string, data?: unknown): RpcError {
  return data === undefined ? { code, message } : { code, message, data };
}

// mismatch is the SDK's refusal of headers and a body that disagree.
function mismatch(header: string, body: string): RpcError {
  return rpcError(HEADER_MISMATCH, `Bad Request: the request headers and body disagree: ${body}`, { mismatch: { header, body } });
}

function errorValue(error: RpcError): Record<string, unknown> {
  return error.data === undefined ? { code: error.code, message: error.message } : { code: error.code, message: error.message, data: error.data };
}

type Era =
  | { readonly kind: 'refused'; readonly status: number; readonly error: RpcError }
  | { readonly kind: 'legacy' }
  | { readonly kind: 'modern'; readonly revision: string; readonly notification: boolean };

function isObject(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

/**
 * Serves one request to the MCP endpoint with tools, its caller already
 * authenticated: the JSON-RPC exchange as the official SDK's stateless
 * transport answers it.
 */
export async function serveMcp(request: Request, tools: McpToolSet, options: McpServerOptions): Promise<Response> {
  if (request.method.toUpperCase() !== 'POST') {
    return entryError(405, rpcError(SERVER_ERROR, 'Method not allowed.'), null);
  }
  if (!isJson(request.headers.get('content-type'))) {
    return entryError(415, rpcError(SERVER_ERROR, 'Unsupported Media Type: Content-Type must be application/json'), null);
  }
  const bytes = await readRequestBody(request, MCP_MAX_BODY_BYTES);
  if (bytes === undefined) {
    return entryError(413, rpcError(SERVER_ERROR, `Payload Too Large: Request body must not exceed ${MCP_MAX_BODY_BYTES} bytes`), null);
  }
  const text = new TextDecoder().decode(bytes);
  let body: unknown;
  let parsed = false;
  if (text !== '') {
    try {
      body = JSON.parse(text);
      parsed = true;
    } catch {
      // Not JSON: the 2025 transport refuses it below.
    }
  }
  if (!parsed) {
    return refuseAccept(request) ?? entryError(400, rpcError(PARSE_ERROR, 'Parse error: Invalid JSON'), null);
  }
  const header = (name: string): string | undefined => request.headers.get(name)?.trim();
  const versionHeader = header('mcp-protocol-version');
  const era = classify(body, versionHeader, header('mcp-method'));
  const server = new Server(tools, options);
  switch (era.kind) {
    case 'refused':
      return entryError(era.status, era.error, echoableId(body));
    case 'legacy':
      return server.legacy(request, body, versionHeader);
    case 'modern':
      return server.modern(request, body, era.revision, era.notification, versionHeader);
  }
}

class Server {
  constructor(
    private readonly tools: McpToolSet,
    private readonly options: McpServerOptions
  ) {}

  // legacy serves the 2025 revisions as the SDK's stateless transport
  // does: every request's response as one event of a stream that ends with
  // the last.
  async legacy(request: Request, body: unknown, versionHeader: string | undefined): Promise<Response> {
    const refused = refuseAccept(request);
    if (refused) return refused;
    const messages: unknown[] = Array.isArray(body) ? body : [body];
    if (messages.length > MAX_BATCH) {
      return entryError(400, rpcError(INVALID_REQUEST, `Invalid Request: Batch must not exceed ${MAX_BATCH} messages`), null);
    }
    if (!messages.every(isMessage)) {
      return entryError(400, rpcError(PARSE_ERROR, 'Parse error: Invalid JSON-RPC message'), null);
    }
    const initializes = messages.some(message => isRequest(message) && message.method === 'initialize');
    if (initializes && messages.length > 1) {
      return entryError(400, rpcError(INVALID_REQUEST, 'Invalid Request: Only one initialization request is allowed'), null);
    }
    if (!initializes && versionHeader !== undefined && !MCP_INITIALIZE_VERSIONS.includes(versionHeader)) {
      return entryError(
        400,
        rpcError(SERVER_ERROR, `Bad Request: Unsupported protocol version: ${versionHeader} (supported versions: ${MCP_INITIALIZE_VERSIONS.join(', ')})`),
        null
      );
    }
    let frames = '';
    for (const message of messages) {
      if (!isRequest(message)) continue;
      const id = message.id;
      let reply: Record<string, unknown>;
      try {
        reply = resultMessage(await this.dispatch(message, false), id);
      } catch (error) {
        reply = errorMessage(this.rpcErrorOf(error, message), id);
      }
      frames += `event: message\ndata: ${JSON.stringify(reply)}\n\n`;
    }
    // Notifications and responses alone: nothing to answer.
    if (frames === '') return accepted();
    return new Response(frames, {
      status: 200,
      headers: { 'content-type': 'text/event-stream', 'cache-control': 'no-cache, no-transform', 'x-accel-buffering': 'no' },
    });
  }

  // modern serves one 2026-07-28 message as one JSON body (or an SSE stream for events/stream).
  async modern(request: Request, body: unknown, revision: string, notification: boolean, versionHeader: string | undefined): Promise<Response> {
    if (!MCP_DISCOVER_VERSIONS.includes(revision)) {
      return entryError(
        400,
        rpcError(UNSUPPORTED_VERSION, `Unsupported protocol version: ${revision}`, { supported: MCP_DISCOVER_VERSIONS, requested: revision }),
        echoableId(body)
      );
    }
    if (notification) return accepted();
    if (versionHeader === undefined) {
      return entryError(
        400,
        mismatch('(missing)', `the body envelope names protocol version ${revision} but the required MCP-Protocol-Version header is absent`),
        echoableId(body)
      );
    }
    const message = body as Record<string, unknown>;
    const id = message.id;
    const method = typeof message.method === 'string' ? message.method : '';
    if (!this.supportsModernMethod(method)) {
      // A method the era (or enabled extensions) does not define is refused
      // before any handler runs, with the ladder's status.
      return jsonResponse(404, errorMessage(rpcError(METHOD_NOT_FOUND, 'Method not found'), id));
    }
    if (method === 'events/stream') {
      return this.streamEvents(request, message.params, id);
    }
    let reply: Record<string, unknown>;
    try {
      const result = await this.dispatch(message, true);
      if (isObject(result)) {
        const { _meta, ...rest } = result;
        // Preserve polymorphic resultType (e.g. input_required, task), defaulting to complete.
        const out: Record<string, unknown> = { ...rest, resultType: typeof rest.resultType === 'string' ? rest.resultType : 'complete' };
        if (method === 'server/discover' || method === 'tools/list' || method === 'events/list') {
          // Cache hints: none, and for this caller alone.
          out.ttlMs = 0;
          out.cacheScope = 'private';
        }
        out._meta = { ...(isObject(_meta) ? _meta : {}), [SERVER_INFO_KEY]: this.serverInfo() };
        reply = resultMessage(out, id);
      } else {
        reply = resultMessage(result, id);
      }
    } catch (error) {
      reply = errorMessage(this.rpcErrorOf(error, message), id);
    }
    return jsonResponse(200, reply);
  }

  supportsModernMethod(method: string): boolean {
    if (['server/discover', 'ping', 'tools/list', 'tools/call'].includes(method)) return true;
    if (this.options.tasks && ['tasks/get', 'tasks/update', 'tasks/cancel'].includes(method)) return true;
    if (this.options.events && ['events/list', 'events/poll', 'events/stream', 'events/subscribe', 'events/unsubscribe'].includes(method)) return true;
    return false;
  }

  // dispatch runs one request's method; a refusal throws its RpcError.
  async dispatch(message: Record<string, unknown>, modern: boolean): Promise<unknown> {
    const method = typeof message.method === 'string' ? message.method : '';
    const params = message.params;
    if (method === 'initialize' && !modern) return this.initialize(params);
    if (method === 'server/discover' && modern) return this.discover();
    if (method === 'ping') return {};
    if (method === 'tools/list') return this.list();
    if (method === 'tools/call') return this.call(params, modern);
    if (this.options.tasks) {
      if (method === 'tasks/get') return this.tasksGet(params);
      if (method === 'tasks/update') return this.tasksUpdate(params);
      if (method === 'tasks/cancel') return this.tasksCancel(params);
    }
    if (this.options.events) {
      if (method === 'events/list') return this.eventsList();
      if (method === 'events/poll') return this.eventsPoll(params);
      if (method === 'events/subscribe') return this.eventsSubscribe(params);
      if (method === 'events/unsubscribe') return this.eventsUnsubscribe(params);
    }
    throw rpcError(METHOD_NOT_FOUND, 'Method not found');
  }

  serverInfo(): McpServerInfo {
    return { name: this.options.serverInfo.name, version: this.options.serverInfo.version };
  }

  serverCapabilities(): Record<string, unknown> {
    const caps: Record<string, unknown> = { tools: { listChanged: false } };
    const extensions: Record<string, unknown> = {};
    if (this.options.tasks) {
      extensions[MCP_TASKS_EXTENSION] = {};
    }
    if (this.options.events) {
      extensions[MCP_EVENTS_EXTENSION] = { deliveryModes: [...this.options.events.deliveryModes()] };
    }
    if (Object.keys(extensions).length > 0) {
      caps.extensions = extensions;
    }
    return caps;
  }

  initialize(params: unknown): Record<string, unknown> {
    const requested = isObject(params) ? params.protocolVersion : undefined;
    if (typeof requested !== 'string') {
      throw rpcError(INVALID_PARAMS, 'Invalid params for initialize: protocolVersion must be a string');
    }
    const version = MCP_INITIALIZE_VERSIONS.includes(requested) ? requested : MCP_INITIALIZE_VERSIONS[0];
    return this.withInstructions({ protocolVersion: version, capabilities: this.serverCapabilities(), serverInfo: this.serverInfo() });
  }

  discover(): Record<string, unknown> {
    return this.withInstructions({ supportedVersions: MCP_DISCOVER_VERSIONS, capabilities: this.serverCapabilities() });
  }

  withInstructions(result: Record<string, unknown>): Record<string, unknown> {
    const instructions = this.options.instructions;
    return instructions ? { ...result, instructions } : result;
  }

  async list(): Promise<Record<string, unknown>> {
    try {
      const listed = await this.tools.list();
      return { tools: listed.filter(tool => !isHiddenLifecycleHookName(tool.name)) };
    } catch (error) {
      throw this.failure(error, 'tools/list');
    }
  }

  // call runs a tool: its result as text and, for an object, structured
  // content; a refusal as a tool error carrying the problem document. A
  // tool that asks the person first runs only once they confirm the call.
  async call(params: unknown, modern: boolean): Promise<Record<string, unknown>> {
    const name = isObject(params) ? params.name : undefined;
    if (typeof name !== 'string') {
      throw rpcError(INVALID_PARAMS, 'Invalid params for tools/call: name must be a string');
    }
    if (isHiddenLifecycleHookName(name)) {
      throw rpcError(INVALID_PARAMS, `Unknown tool: ${JSON.stringify(name)}`);
    }
    const message = params as Record<string, unknown>;
    const args = message.arguments;
    if (!(args === undefined || args === null || isObject(args))) {
      throw rpcError(INVALID_PARAMS, 'Invalid params for tools/call: arguments must be an object');
    }
    let callArgs: Readonly<Record<string, unknown>> = isObject(args) ? args : {};
    let confirmedToken: unknown;
    let outcome: McpCallOutcome;
    try {
      const asks = await this.tools.confirms?.(name);
      if (asks) {
        const gate = await this.confirm(asks, callArgs, message, modern);
        if ('result' in gate) return gate.result;
        callArgs = gate.args;
        confirmedToken = gate.confirmedToken;
      }
      const taskCfg = await this.tools.taskConfig?.(name);
      if (taskCfg) {
        const clientHasTasks = modern && supportsExtension(clientCapabilities(message), MCP_TASKS_EXTENSION);
        if (clientHasTasks && this.options.tasks) {
          // Run pre-flight route check (auth, validation, idempotency replay) before creating a task.
          if (!asks && this.tools.check) {
            const checked = await this.tools.check(name, callArgs);
            if (checked) return isCallOutcome(checked) ? outcomeResult(checked) : toolError(checked);
          }
          const idempotencyKey = typeof callArgs[MCP_IDEMPOTENCY_ARGUMENT] === 'string' ? callArgs[MCP_IDEMPOTENCY_ARGUMENT] : undefined;
          const created = await this.options.tasks.create({
            caller: this.options.caller ?? '',
            callerPrincipal: mcpTaskCallerSnapshot(this.options.principal ?? null, this.options.deployable ?? null),
            tool: name,
            args: callArgs,
            ...(idempotencyKey ? { idempotencyKey } : {}),
            pollIntervalMs: taskCfg.pollIntervalMs ?? DEFAULT_MCP_TASK_POLL_INTERVAL_MS,
            ttlMs: taskCfg.ttlSeconds !== undefined ? taskCfg.ttlSeconds * 1000 : DEFAULT_MCP_TASK_TTL_MS,
            cancellable: taskCfg.cancellable ?? true,
          });
          return created as unknown as Record<string, unknown>;
        }
        if (taskCfg.mode === 'required') {
          const problem = new HttpProblem(400, `Tool ${name} requires the ${MCP_TASKS_EXTENSION} extension`, {
            code: 'task_extension_required',
          });
          return toolError(problemBody(problem, this.requestId()));
        }
      }
      outcome = await this.tools.call(name, callArgs);
      // A confirmation survives a clean refusal (e.g. 429 rate limit, 4xx, or
      // 503 unavailable) by releasing the single-use claim (#675). Ambiguous
      // 5xx errors stay claimed so side-effecting calls cannot double-execute.
      if (confirmedToken !== undefined && 'problem' in outcome && isReleasableRefusal(outcome.problem.status)) {
        try {
          await this.options.confirmations?.release(confirmedToken);
        } catch {
          // Best-effort undo: keep the route's original refusal problem.
        }
      }
    } catch (error) {
      if (error instanceof McpUnknownToolError) throw rpcError(INVALID_PARAMS, error.message);
      if (error instanceof McpTaskError) throw rpcError(error.code, error.message, error.data);
      throw this.failure(error, 'tools/call', name);
    }
    return outcomeResult(outcome);
  }

  // confirm is the confirmation of a call of tool, which asks the person
  // first (D93): the arguments it runs with, the token's taken out, once
  // the call carries a confirmation that redeems, else what the call
  // answers instead, the refusal or idempotent replay its check met (#594),
  // a confirmation to ask for or the person's refusal.
  async confirm(
    tool: McpTool,
    args: Readonly<Record<string, unknown>>,
    params: Record<string, unknown>,
    modern: boolean
  ): Promise<{ readonly args: Readonly<Record<string, unknown>>; readonly confirmedToken?: unknown } | { readonly result: Record<string, unknown> }> {
    const { [MCP_CONFIRMATION_ARGUMENT]: token, ...rest } = args;
    // A call that would not reach the implementation (or already has a cached
    // idempotent replay) is answered before anyone is asked, and mints and
    // claims nothing (D98, #594). It is checked with the arguments the binding
    // covers and the call runs with.
    const checked = await this.tools.check?.(tool.name, rest);
    if (checked) return { result: isCallOutcome(checked) ? outcomeResult(checked) : toolError(checked) };
    const confirmations = this.options.confirmations;
    if (!confirmations) {
      const problem = new HttpProblem(500, `${tool.name} runs only once the person confirms it, and this endpoint has no confirmation key`, {
        code: ErrorCode.INTERNAL_ERROR,
      });
      return { result: toolError(problemBody(problem, this.requestId())) };
    }
    const binding: McpConfirmationBinding = { tool: tool.name, caller: this.options.caller ?? '', args: rest };
    const elicits = modern && elicitsForms(clientCapabilities(params));
    let refused: McpConfirmationRefusal | undefined;
    if (token !== undefined) {
      refused = await confirmations.redeem(token, 'token', binding);
      if (!refused) return { args: rest, confirmedToken: token };
    } else if (elicits && params.requestState !== undefined) {
      const answer = isObject(params.inputResponses) ? params.inputResponses[MCP_CONFIRMATION_INPUT] : undefined;
      const action = isObject(answer) ? answer.action : undefined;
      if (action === 'accept' || action === 'decline' || action === 'cancel') {
        refused = await confirmations.redeem(params.requestState, 'elicit', binding);
        if (!refused && action === 'accept') return { args: rest, confirmedToken: params.requestState };
        if (!refused) {
          const what = action === 'decline' ? 'declined' : 'dismissed the confirmation of';
          const problem = new HttpProblem(403, `The person ${what} ${tool.name}, which did not run`, {
            code: MCP_CONFIRMATION_DECLINED,
            details: { tool: tool.name, action },
          });
          return { result: toolError(problemBody(problem, this.requestId())) };
        }
      }
    }
    const summary = confirmationSummary(tool, rest);
    const why = refused ? `${REFUSALS[refused]} ` : '';
    if (elicits) {
      const { token: requestState } = await confirmations.mint('elicit', binding);
      const ask = {
        method: 'elicitation/create',
        params: { mode: 'form', message: `${why}Run ${summary}?`, requestedSchema: { type: 'object', properties: {} } },
      };
      return { result: { resultType: 'input_required', inputRequests: { [MCP_CONFIRMATION_INPUT]: ask }, requestState } };
    }
    const minted = await confirmations.mint('token', binding);
    const detail =
      `${why}${tool.name} runs only once the person confirms it: ${summary}. Show them the call, and once they confirm, ` +
      `call ${tool.name} again with the same arguments and ${MCP_CONFIRMATION_ARGUMENT} set to details.${MCP_CONFIRMATION_ARGUMENT}, before ${minted.expiresAt}`;
    const problem = new HttpProblem(428, detail, {
      code: MCP_CONFIRMATION_REQUIRED,
      details: {
        tool: tool.name,
        summary,
        [MCP_CONFIRMATION_ARGUMENT]: minted.token,
        expiresAt: minted.expiresAt,
        ...(refused ? { refused } : {}),
      },
    });
    return { result: toolError(problemBody(problem, this.requestId())) };
  }

  async tasksGet(params: unknown): Promise<Record<string, unknown>> {
    const taskId = isObject(params) ? params.taskId : undefined;
    if (typeof taskId !== 'string' || taskId === '') {
      throw rpcError(INVALID_PARAMS, 'Invalid params for tasks/get: taskId must be a non-empty string');
    }
    const record = await this.options.tasks!.get(this.options.caller ?? '', taskId);
    if (!record) {
      throw rpcError(INVALID_PARAMS, `Unknown task: ${JSON.stringify(taskId)}`);
    }
    return record as unknown as Record<string, unknown>;
  }

  async tasksUpdate(params: unknown): Promise<Record<string, unknown>> {
    const taskId = isObject(params) ? params.taskId : undefined;
    const inputResponses = isObject(params) ? params.inputResponses : undefined;
    if (typeof taskId !== 'string' || taskId === '') {
      throw rpcError(INVALID_PARAMS, 'Invalid params for tasks/update: taskId must be a non-empty string');
    }
    if (!isObject(inputResponses)) {
      throw rpcError(INVALID_PARAMS, 'Invalid params for tasks/update: inputResponses must be an object');
    }
    const record = await this.options.tasks!.update(this.options.caller ?? '', taskId, inputResponses);
    return record as unknown as Record<string, unknown>;
  }

  async tasksCancel(params: unknown): Promise<Record<string, unknown>> {
    const taskId = isObject(params) ? params.taskId : undefined;
    if (typeof taskId !== 'string' || taskId === '') {
      throw rpcError(INVALID_PARAMS, 'Invalid params for tasks/cancel: taskId must be a non-empty string');
    }
    const record = await this.options.tasks!.cancel(this.options.caller ?? '', taskId);
    return record as unknown as Record<string, unknown>;
  }

  async eventsList(): Promise<Record<string, unknown>> {
    const events = await this.options.events!.list(this.options.caller ?? '', this.eventCaller());
    return { events };
  }

  async eventsPoll(params: unknown): Promise<Record<string, unknown>> {
    if (!isObject(params) || typeof params.name !== 'string' || params.name === '') {
      throw rpcError(INVALID_PARAMS, 'Invalid params for events/poll: name must be a non-empty string');
    }
    const args = params.arguments;
    if (args !== undefined && args !== null && !isObject(args)) {
      throw rpcError(INVALID_PARAMS, 'Invalid params for events/poll: arguments must be an object');
    }
    const cursor = params.cursor;
    if (cursor !== undefined && cursor !== null && typeof cursor !== 'string') {
      throw rpcError(INVALID_PARAMS, 'Invalid params for events/poll: cursor must be a string or null');
    }
    const limit = params.limit;
    if (limit !== undefined && (typeof limit !== 'number' || !Number.isInteger(limit) || limit < 1)) {
      throw rpcError(INVALID_PARAMS, 'Invalid params for events/poll: limit must be a positive integer');
    }
    const res = await this.options.events!.poll(
      this.options.caller ?? '',
      {
        name: params.name,
        arguments: isObject(args) ? args : undefined,
        cursor: cursor ?? null,
        limit,
      },
      this.eventCaller()
    );
    return res as unknown as Record<string, unknown>;
  }

  async eventsSubscribe(params: unknown): Promise<Record<string, unknown>> {
    const events = this.options.events!;
    if (!events.subscribe) {
      throw rpcError(METHOD_NOT_FOUND, 'Webhook delivery is not enabled on this server');
    }
    if (!isObject(params) || typeof params.name !== 'string' || params.name === '') {
      throw rpcError(INVALID_PARAMS, 'Invalid params for events/subscribe: name must be a non-empty string');
    }
    if (typeof params.callbackUrl !== 'string' || params.callbackUrl === '') {
      throw rpcError(INVALID_PARAMS, 'Invalid params for events/subscribe: callbackUrl must be a non-empty string');
    }
    if (typeof params.secret !== 'string' || params.secret === '') {
      throw rpcError(INVALID_PARAMS, 'Invalid params for events/subscribe: secret must be a non-empty string');
    }
    const args = params.arguments;
    if (args !== undefined && args !== null && !isObject(args)) {
      throw rpcError(INVALID_PARAMS, 'Invalid params for events/subscribe: arguments must be an object');
    }
    const ttlSeconds = params.ttlSeconds;
    if (ttlSeconds !== undefined && (typeof ttlSeconds !== 'number' || !Number.isInteger(ttlSeconds))) {
      throw rpcError(INVALID_PARAMS, 'Invalid params for events/subscribe: ttlSeconds must be an integer');
    }
    const res = await events.subscribe(
      this.options.caller ?? '',
      {
        name: params.name,
        arguments: isObject(args) ? args : undefined,
        callbackUrl: params.callbackUrl,
        secret: params.secret,
        ttlSeconds,
      },
      this.eventCaller()
    );
    return res as unknown as Record<string, unknown>;
  }

  /** Who reads the event set: the request's principal. */
  private eventCaller(): McpEventCaller {
    return { principal: this.options.principal ?? null };
  }

  async eventsUnsubscribe(params: unknown): Promise<Record<string, unknown>> {
    const events = this.options.events!;
    if (!events.unsubscribe) {
      throw rpcError(METHOD_NOT_FOUND, 'Webhook delivery is not enabled on this server');
    }
    const subscriptionId = isObject(params) ? params.subscriptionId : undefined;
    if (typeof subscriptionId !== 'string' || subscriptionId === '') {
      throw rpcError(INVALID_PARAMS, 'Invalid params for events/unsubscribe: subscriptionId must be a non-empty string');
    }
    const res = await events.unsubscribe(this.options.caller ?? '', subscriptionId);
    return res as unknown as Record<string, unknown>;
  }

  async streamEvents(request: Request, params: unknown, id: unknown): Promise<Response> {
    const events = this.options.events;
    if (!events || !events.stream) {
      return jsonResponse(200, errorMessage(rpcError(METHOD_NOT_FOUND, 'Push streaming is not enabled on this server'), id));
    }
    if (!isObject(params) || typeof params.name !== 'string' || params.name === '') {
      return jsonResponse(200, errorMessage(rpcError(INVALID_PARAMS, 'Invalid params for events/stream: name must be a non-empty string'), id));
    }
    const args = params.arguments;
    if (args !== undefined && args !== null && !isObject(args)) {
      return jsonResponse(200, errorMessage(rpcError(INVALID_PARAMS, 'Invalid params for events/stream: arguments must be an object'), id));
    }
    const cursor = params.cursor;
    if (cursor !== undefined && cursor !== null && typeof cursor !== 'string') {
      return jsonResponse(200, errorMessage(rpcError(INVALID_PARAMS, 'Invalid params for events/stream: cursor must be a string or null'), id));
    }
    // Validate event & mode before committing to 200 SSE headers.
    let iter: AsyncIterator<unknown>;
    const iterable = events.stream(
      this.options.caller ?? '',
      { name: params.name, arguments: isObject(args) ? args : undefined, cursor: cursor ?? null },
      request.signal,
      this.eventCaller()
    );
    try {
      iter = iterable[Symbol.asyncIterator]();
      // Eagerly check authorization by verifying event exists in list & supports push.
      const allowed = await events.list(this.options.caller ?? '', this.eventCaller());
      const def = allowed.find(e => e.name === params.name);
      if (!def) {
        await iter.return?.();
        return jsonResponse(200, errorMessage(rpcError(INVALID_PARAMS, `Unknown event: ${JSON.stringify(params.name)}`), id));
      }
      if (!def.deliveryModes.includes('push')) {
        await iter.return?.();
        return jsonResponse(200, errorMessage(rpcError(INVALID_PARAMS, `Event ${JSON.stringify(params.name)} does not support delivery mode "push"`), id));
      }
    } catch (error) {
      return jsonResponse(200, errorMessage(this.rpcErrorOf(error, { method: 'events/stream' }), id));
    }
    const serverInfo = this.serverInfo();
    const failed = (error: unknown) => this.rpcErrorOf(error, { method: 'events/stream' });
    const encoder = new TextEncoder();
    let keepalive: ReturnType<typeof setInterval> | undefined;
    // Set once the client ends the stream (cancel): the controller takes
    // nothing more, so start writes nothing and logs nothing for a stream
    // that ended as it should (#1270).
    let ended = false;
    const stream = new ReadableStream<Uint8Array>({
      async start(controller) {
        let lastCursor = cursor ?? '0';
        // A comment every few seconds while no occurrence comes: the
        // response's headers go out, and a server's idle timeout (Bun's,
        // 10 seconds) does not close a quiet stream.
        keepalive = setInterval(() => {
          try {
            controller.enqueue(encoder.encode(': keepalive\n\n'));
          } catch {
            clearInterval(keepalive);
          }
        }, MCP_EVENT_STREAM_KEEPALIVE_MS);
        try {
          while (true) {
            const step = await iter.next();
            // The client went while the store was read: what came is dropped.
            if (ended) return;
            if (step.done) break;
            const occ = step.value as Record<string, unknown>;
            if (typeof occ.cursor === 'string') lastCursor = occ.cursor;
            const frame = { jsonrpc: '2.0', method: 'notifications/events/occurrence', params: occ };
            controller.enqueue(encoder.encode(`event: message\ndata: ${JSON.stringify(frame)}\n\n`));
          }
          const doneMsg = resultMessage(
            { resultType: 'complete', cursor: lastCursor, _meta: { [SERVER_INFO_KEY]: serverInfo } },
            id
          );
          controller.enqueue(encoder.encode(`event: message\ndata: ${JSON.stringify(doneMsg)}\n\n`));
        } catch (error) {
          // An error of the store while the stream is open is logged once
          // (failed) and sent as the stream's last message. One that comes
          // as the client leaves has no one to be sent to.
          if (ended) return;
          const errMsg = errorMessage(failed(error), id);
          controller.enqueue(encoder.encode(`event: message\ndata: ${JSON.stringify(errMsg)}\n\n`));
        } finally {
          clearInterval(keepalive);
          // A stream its client ended is closed already.
          if (!ended) controller.close();
        }
      },
      async cancel() {
        ended = true;
        clearInterval(keepalive);
        await iter.return?.();
      },
    });
    return new Response(stream, {
      status: 200,
      headers: { 'content-type': 'text/event-stream', 'cache-control': 'no-cache, no-transform', 'x-accel-buffering': 'no' },
    });
  }

  requestId(): string {
    return this.options.requestId ?? crypto.randomUUID();
  }

  // rpcErrorOf is the JSON-RPC error a reply to message carries for error:
  // its own, or, for an unexpected one, the internal error, logged first.
  rpcErrorOf(error: unknown, message: Readonly<Record<string, unknown>>): RpcError {
    if (error instanceof McpTaskError || error instanceof McpEventError || isRpcError(error)) return rpcErrorOf(error);
    const method = typeof message.method === 'string' ? message.method : '';
    const name = method === 'tools/call' && isObject(message.params) && typeof message.params.name === 'string' ? message.params.name : undefined;
    return this.failure(error, method, name);
  }

  // failure is a handler's error that is no tool error: the SDK's internal
  // error, whose message stays off the wire. The error is logged once, at
  // error level, with the request id, the method and, for tools/call, the
  // tool (#1170), as a route's 500 is (#1124).
  failure(error: unknown, method: string, tool?: string): RpcError {
    if (isRpcError(error)) return error;
    logInternalError(this.options.logger, { requestId: this.requestId(), mcpMethod: method, ...(tool !== undefined ? { tool } : {}) }, error, 'mcp internal error');
    return rpcError(INTERNAL_ERROR, 'Internal error');
  }
}

/** How often a quiet events/stream sends an SSE comment, under a server's idle timeout. */
export const MCP_EVENT_STREAM_KEEPALIVE_MS = 5_000;

// What the person, or the agent, reads of a confirmation that did not
// redeem, before the call is asked about again.
const REFUSALS: Readonly<Record<McpConfirmationRefusal, string>> = {
  invalid: 'The confirmation sent is not one this endpoint gave.',
  expired: 'The confirmation sent has expired.',
  mismatch: 'The confirmation sent is for another call.',
  used: 'The confirmation sent was used already.',
};

function isCallOutcome(value: McpCallOutcome | ProblemBody): value is McpCallOutcome {
  return 'problem' in value || 'content' in value || 'result' in value;
}

/** Whether a tool call refusal status guarantees no mutation occurred and may undo the confirmation claim (#675). */
function isReleasableRefusal(status: number): boolean {
  return status >= 400 && (status < 500 || status === 503);
}

/**
 * The tool result tools/call answers for outcome: a route's value as its
 * structured content, its problem as a tool error. A durable task keeps
 * the same as its result (mcp-task-runner.ts).
 */
export function mcpToolCallResult(outcome: McpCallOutcome): Record<string, unknown> {
  return outcomeResult(outcome);
}

function outcomeResult(outcome: McpCallOutcome): Record<string, unknown> {
  if ('problem' in outcome) return toolError(outcome.problem);
  if ('content' in outcome) return { content: outcome.content };
  const result = outcome.result ?? null;
  return isObject(result)
    ? { content: [{ type: 'text', text: JSON.stringify(result) }], structuredContent: result }
    : { content: [{ type: 'text', text: JSON.stringify(result) }] };
}

// The longest arguments' text a confirmation's summary shows.
const SUMMARY_ARGUMENTS = 2000;

// confirmationSummary is what the person confirms: the tool's title and
// handle, and its arguments as JSON with sorted keys, the part past
// SUMMARY_ARGUMENTS characters counted rather than shown. The token binds
// every argument, whatever the summary shows.
function confirmationSummary(tool: McpTool, args: Readonly<Record<string, unknown>>): string {
  const name = tool.title && tool.title !== tool.name ? `${tool.title} (${tool.name})` : tool.name;
  if (Object.keys(args).length === 0) return `${name} with no arguments`;
  const text = canonicalJson(args);
  if (text.length <= SUMMARY_ARGUMENTS) return `${name} with ${text}`;
  return `${name} with ${text.slice(0, SUMMARY_ARGUMENTS)}… (${text.length - SUMMARY_ARGUMENTS} more characters)`;
}

// clientCapabilities is the capabilities a 2026-07-28 request's envelope
// declares.
function clientCapabilities(params: Record<string, unknown>): unknown {
  return isObject(params._meta) ? params._meta[CLIENT_CAPABILITIES_KEY] : undefined;
}

// elicitsForms is whether capabilities let the server elicit a form: an
// elicitation capability that names form, or, as the 2025 revisions
// declared it, one that names neither form nor url.
function elicitsForms(capabilities: unknown): boolean {
  if (!isObject(capabilities) || !isObject(capabilities.elicitation)) return false;
  const elicitation = capabilities.elicitation;
  return 'form' in elicitation ? isObject(elicitation.form) : !('url' in elicitation);
}

// supportsExtension checks whether a 2026-07-28 client declared support for
// the named MCP extension inside clientCapabilities.extensions.
function supportsExtension(capabilities: unknown, extId: string): boolean {
  if (!isObject(capabilities) || !isObject(capabilities.extensions)) return false;
  const entry = capabilities.extensions[extId];
  return entry === true || isObject(entry);
}

function toolError(problem: ProblemBody): Record<string, unknown> {
  return { content: [{ type: 'text', text: JSON.stringify(problem) }], structuredContent: problem, isError: true };
}

function isRpcError(value: unknown): value is RpcError {
  return isObject(value) && typeof value.code === 'number' && typeof value.message === 'string' && !(value instanceof Error);
}

// rpcErrorOf is a known error as its JSON-RPC error; Server.rpcErrorOf
// answers, and logs, any other.
function rpcErrorOf(error: McpTaskError | McpEventError | RpcError): RpcError {
  if (error instanceof McpTaskError) return rpcError(error.code, error.message, error.data);
  if (error instanceof McpEventError) return rpcError(error.code, error.message, error.data);
  return error;
}

// classify routes a parsed body as the SDK's entry does.
function classify(body: unknown, versionHeader: string | undefined, methodHeader: string | undefined): Era {
  const invalid = (message: string): Era => ({ kind: 'refused', status: 400, error: rpcError(INVALID_REQUEST, message) });
  const refused = (error: RpcError): Era => ({ kind: 'refused', status: 400, error });
  if (Array.isArray(body)) {
    if (body.length === 0) return invalid('Bad Request: empty JSON-RPC batch');
    for (const element of body) {
      if (claimOf(isObject(element) ? element.params : undefined) !== undefined) {
        return invalid('Bad Request: JSON-RPC batches may not contain requests for protocol revision 2026-07-28 or later');
      }
      if (!isMessage(element)) return invalid('Bad Request: JSON-RPC batch contains an invalid message');
    }
    return { kind: 'legacy' };
  }
  if (isResponse(body)) return { kind: 'legacy' };
  const message = isObject(body) ? body : {};
  const params = message.params;
  const method = typeof message.method === 'string' ? message.method : '';
  const headerModern = versionHeader !== undefined && versionHeader >= FIRST_MODERN;
  if (isRequest(body)) {
    if (method === 'initialize' && !validModernClaim(params)) {
      if (headerModern) {
        return refused(mismatch(versionHeader, 'an initialize request (legacy handshake) was sent with a modern MCP-Protocol-Version header'));
      }
      return { kind: 'legacy' };
    }
    const claim = claimOf(params);
    if (claim !== undefined) {
      const [issue] = envelopeIssues(params);
      if (issue) {
        const [key, problem] = issue;
        return refused(
          rpcError(INVALID_PARAMS, `Invalid _meta envelope for protocol revision 2026-07-28: ${key}: ${problem}`, { envelope: { key, problem } })
        );
      }
      const claimed = typeof claim === 'string' ? claim : '';
      if (versionHeader !== undefined && versionHeader !== claimed) {
        return refused(mismatch(versionHeader, `the body envelope names protocol version ${claimed} but the MCP-Protocol-Version header names ${versionHeader}`));
      }
      const methodRefused = methodMismatch(methodHeader, method, 'body');
      if (methodRefused) return methodRefused;
      return { kind: 'modern', revision: claimed, notification: false };
    }
    if (headerModern) {
      let missing: string[];
      if (!isObject(params) || !('_meta' in params)) {
        missing = ['_meta'];
      } else {
        const absent = envelopeIssues(params)
          .filter(([, problem]) => problem === 'missing')
          .map(([key]) => key);
        missing = absent.length > 0 ? absent : [VERSION_KEY];
      }
      return refused(
        rpcError(
          INVALID_PARAMS,
          `Invalid params: the MCP-Protocol-Version header names protocol revision ${versionHeader}, but the request is missing the required per-request envelope key(s): ${missing.join(', ')}`,
          { envelope: { missing } }
        )
      );
    }
    return { kind: 'legacy' };
  }
  if (isNotification(body)) {
    const claim = claimOf(params);
    if (claim !== undefined) {
      if (typeof claim !== 'string') {
        const problem = 'expected a protocol version string';
        return refused(
          rpcError(INVALID_PARAMS, `Invalid _meta envelope for protocol revision 2026-07-28: ${VERSION_KEY}: ${problem}`, {
            envelope: { key: VERSION_KEY, problem },
          })
        );
      }
      if (versionHeader !== undefined && versionHeader !== claim) {
        return refused(mismatch(versionHeader, `the notification envelope names protocol version ${claim} but the MCP-Protocol-Version header names ${versionHeader}`));
      }
      if (claim >= FIRST_MODERN) {
        const methodRefused = methodMismatch(methodHeader, method, 'notification body');
        if (methodRefused) return methodRefused;
      }
      return { kind: 'modern', revision: claim, notification: true };
    }
    if (headerModern) {
      const methodRefused = methodMismatch(methodHeader, method, 'notification body');
      if (methodRefused) return methodRefused;
      return { kind: 'modern', revision: versionHeader, notification: true };
    }
    return { kind: 'legacy' };
  }
  return invalid('Bad Request: the request body is not a valid JSON-RPC message');
}

function methodMismatch(header: string | undefined, method: string, what: string): Era | undefined {
  if (header === undefined || header === method) return undefined;
  return { kind: 'refused', status: 400, error: mismatch(header, `the ${what} names method ${method} but the Mcp-Method header names ${header}`) };
}

// claimOf is the envelope's protocol-version claim, when the params carry
// one.
function claimOf(params: unknown): unknown {
  if (!isObject(params) || !isObject(params._meta)) return undefined;
  return params._meta[VERSION_KEY];
}

// validModernClaim is whether the params carry a well-formed envelope that
// names a 2026 revision, which makes even initialize a 2026 request.
function validModernClaim(params: unknown): boolean {
  const claim = claimOf(params);
  return typeof claim === 'string' && claim >= FIRST_MODERN && envelopeIssues(params).length === 0;
}

// envelopeIssues lists what is wrong with a 2026 request's envelope: each
// required key that is missing, then each that is malformed.
function envelopeIssues(params: unknown): Array<[string, string]> {
  const meta = isObject(params) && isObject(params._meta) ? params._meta : {};
  const issues: Array<[string, string]> = [];
  for (const key of [VERSION_KEY, CLIENT_INFO_KEY, CLIENT_CAPABILITIES_KEY]) {
    if (!(key in meta)) issues.push([key, 'missing']);
  }
  if (VERSION_KEY in meta && typeof meta[VERSION_KEY] !== 'string') issues.push([VERSION_KEY, 'expected string']);
  if (CLIENT_INFO_KEY in meta) {
    const info = meta[CLIENT_INFO_KEY];
    if (!isObject(info) || typeof info.name !== 'string' || typeof info.version !== 'string') {
      issues.push([CLIENT_INFO_KEY, 'expected an object with a name and a version']);
    }
  }
  if (CLIENT_CAPABILITIES_KEY in meta && !isObject(meta[CLIENT_CAPABILITIES_KEY])) issues.push([CLIENT_CAPABILITIES_KEY, 'expected object']);
  return issues;
}

function isRpc(message: unknown): message is Record<string, unknown> {
  return isObject(message) && message.jsonrpc === '2.0';
}

function isId(id: unknown): boolean {
  return typeof id === 'string' || (typeof id === 'number' && Number.isInteger(id));
}

function paramsOk(message: Record<string, unknown>): boolean {
  return !('params' in message) || isObject(message.params);
}

function isRequest(message: unknown): message is Record<string, unknown> {
  return isRpc(message) && typeof message.method === 'string' && 'id' in message && isId(message.id) && paramsOk(message);
}

function isNotification(message: unknown): message is Record<string, unknown> {
  return isRpc(message) && typeof message.method === 'string' && !('id' in message) && paramsOk(message);
}

function isResponse(message: unknown): boolean {
  if (!isRpc(message) || 'method' in message) return false;
  const result = 'id' in message && isId(message.id) && isObject(message.result);
  const error = isObject(message.error) && Number.isInteger(message.error.code) && typeof message.error.message === 'string';
  return result || error;
}

function isMessage(message: unknown): boolean {
  return isRequest(message) || isNotification(message) || isResponse(message);
}

// echoableId is the id an entry-built error answers with: a single
// request's, else null.
function echoableId(body: unknown): unknown {
  return isObject(body) && typeof body.method === 'string' && 'id' in body && isId(body.id) ? body.id : null;
}

// isJson is whether a Content-Type is JSON's, parameters aside.
function isJson(contentType: string | null): boolean {
  return (contentType ?? '').split(';')[0].trim().toLowerCase() === 'application/json';
}

// refuseAccept is the transport's 406 for a client that does not take both
// JSON and an event stream.
function refuseAccept(request: Request): Response | undefined {
  const accept = request.headers.get('accept') ?? '';
  if (accept.includes('application/json') && accept.includes('text/event-stream')) return undefined;
  return entryError(406, rpcError(SERVER_ERROR, 'Not Acceptable: Client must accept both application/json and text/event-stream'), null);
}

// readRequestBody reads the body, or undefined once it passes limit bytes,
// or its Content-Length says it will; it stops reading there, so an
// oversized body is never held.
async function readRequestBody(request: Request, limit: number): Promise<Uint8Array | undefined> {
  const declared = Number(request.headers.get('content-length') ?? '');
  if (Number.isFinite(declared) && declared > limit) return undefined;
  return readCapped(request.body, limit);
}

function resultMessage(result: unknown, id: unknown): Record<string, unknown> {
  return { result, jsonrpc: '2.0', id };
}

function errorMessage(error: RpcError, id: unknown): Record<string, unknown> {
  return { jsonrpc: '2.0', id, error: errorValue(error) };
}

// entryError is an error the entry or the transport answers before any
// method runs, as the SDK writes it.
function entryError(status: number, error: RpcError, id: unknown): Response {
  return jsonResponse(status, { jsonrpc: '2.0', error: errorValue(error), id });
}

function jsonResponse(status: number, value: unknown): Response {
  return new Response(JSON.stringify(value), { status, headers: { 'content-type': 'application/json' } });
}

function accepted(): Response {
  return new Response(null, { status: 202 });
}

// The router's endpoint.

/** Where one tool argument goes in the request to its operation's route. */
export interface McpToolArgument {
  /** The argument's key in the tool's arguments: its property in inputSchema. */
  readonly key: string;
  /**
   * path: a path parameter; query: a query parameter, once per element of a
   * list; body: a member of the JSON body object; filter: the operation's
   * filter (FilterBy, D106), an object with a member per field, which goes
   * to the query string as the bracket form (filterQuery).
   */
  readonly in: 'path' | 'query' | 'body' | 'filter';
  /** The parameter's or the member's wire name; a filter's is the parameter its brackets follow, filter. */
  readonly name: string;
}

/** One tool of a generated router: what tools/list answers, and the operation whose route a call runs through. */
export interface McpRouteTool extends McpTool {
  /** The operation's key in the router's operation table. */
  readonly operation: string;
  readonly arguments: readonly McpToolArgument[];
  /**
   * Whether the route requires a body none of whose members is required: a
   * call that gives none sends {} (#1360).
   */
  readonly emptyBody?: boolean;
  /**
   * Whether a call runs only once the person confirms it: true for a tool
   * whose invocation policy is one the build's policy confirms, ask in the
   * core's (D93).
   */
  readonly confirm?: boolean;
  /** Optional MCP Tasks configuration (`@mcp({ task })`, SEP-2663). */
  readonly task?: McpTaskToolConfig;
  /**
   * What the operation is to an agent's autonomy policy (D158), its
   * @autonomy: its class, and its mode when no policy row names it.
   */
  readonly autonomy?: { readonly class: 'read' | 'internalWrite' | 'messageParty' | 'moneyMovement' | 'externalEgress'; readonly mode?: 'auto' | 'tell' | 'ask' };
}

/**
 * A check of a tool's call before its route runs (D158): the problem the
 * call answers instead, or undefined to run it. An agent run's autonomy
 * policy is one: createAgents's mcpGate.
 */
export type McpCallGate = (ctx: RequestContext, tool: McpRouteTool, args: Readonly<Record<string, unknown>>) => Promise<ProblemBody | undefined>;

/**
 * A tool the endpoint serves beside its routes' (D152, D155): the calendar
 * and search across tables, say, which read as the caller themselves. It
 * is offered to every caller the endpoint admits, and its call runs as the
 * caller's principal, which it holds to what that principal reads. A
 * refusal is its problem's status, title and detail.
 */
export interface McpServedTool {
  readonly tool: McpTool;
  call(
    principal: Principal | null,
    args: Readonly<Record<string, unknown>>
  ): Promise<{ readonly result: unknown } | { readonly problem: { readonly status: number; readonly title: string; readonly detail: string } }>;
}

/** The router options of an API's MCP endpoint. */
export interface McpOptions {
  /** The name and version initialize reports; the API's name and its served OpenAPI version by default. */
  readonly serverInfo?: McpServerInfo;
  /** Instructions initialize gives the client. */
  readonly instructions?: string;
  /** Requests per minute per client on the endpoint itself; absent or 0 for none. Each call's route keeps its own @rateLimit. */
  readonly rateLimitPerMinute?: number;
  /** Seconds a request to the endpoint may take before it answers 504; absent or 0 for none. Each call's route keeps its own @timeout. */
  readonly timeoutSeconds?: number;
  /**
   * The key the endpoint signs its confirmations with (D93): at least 32
   * bytes, random, the same on every replica. Required when a tool
   * confirms; the generated entrypoint passes the @envVars secret
   * outputs.api.mcpConfirmationKey names.
   */
  readonly confirmationKey?: string | Revealable<string>;
  /** Seconds a confirmation is good for; 600 unless set. */
  readonly confirmationTtlSeconds?: number;
  /**
   * Where a confirmation is claimed so it redeems once; a store in process
   * memory unless given, so a token is single-use per replica. A
   * deployment with several replicas passes one they share.
   */
  readonly confirmationStore?: McpConfirmationStore;
  /**
   * A check of every call before its route runs (D158), after the
   * person's confirmation (D93): an agent run's autonomy policy, whose ask
   * answers 428 approval_required until the call's approval is approved.
   */
  readonly callGate?: McpCallGate;
  /**
   * The tools served beside the routes' (McpServedTool): the generated
   * server serves the calendar's and search's here for a database that
   * declares them. A name a route's tool takes is refused at mount.
   */
  readonly tools?: readonly McpServedTool[];
  /**
   * The WWW-Authenticate value of the endpoint's 401, for an API that is
   * its own OAuth authorization server (#695): the identity runtime's
   * oauthChallenge(identity), which names the protected resource metadata
   * a client discovers the server by (RFC 9728 section 5.1). Without it the
   * 401 carries none.
   */
  readonly challenge?: ((request: Request) => string | undefined) | undefined;
  /** Optional MCP Tasks extension backend (`io.modelcontextprotocol/tasks`, SEP-2663). */
  readonly tasks?: McpTaskSet;
  /** Optional MCP Events extension backend (`io.modelcontextprotocol/events`, SEP-3415). */
  readonly events?: McpEventSet;
}

/** What the generated router says about its endpoint. */
export interface McpMount {
  /** The API's name: the server's default name, and the name in an unknown tool's error. */
  readonly api: string;
  /** The server's default version. */
  readonly version: string;
  /**
   * Whether the endpoint needs a caller: true when a route of the API
   * does, so the endpoint authenticates as those routes do and answers 401
   * without a credential.
   */
  readonly requiresAuth: boolean;
}

/**
 * Headers of the endpoint's request a call's request does not carry: its
 * own body's, its conditions, the MCP transport's and the connection's.
 * Every other one goes on, so an authenticator that reads its own header
 * (an API key, say) authenticates the call as it did the endpoint.
 */
const UNFORWARDED = new Set([
  'accept',
  // A key is one call's: the tool's idempotencyKey argument (D140), never
  // the key of the request that carries the call.
  'idempotency-key',
  'connection',
  'content-encoding',
  'content-length',
  'content-type',
  'expect',
  'host',
  'if-match',
  'if-modified-since',
  'if-none-match',
  'if-range',
  'if-unmodified-since',
  'keep-alive',
  'last-event-id',
  'mcp-method',
  'mcp-name',
  'mcp-protocol-version',
  'mcp-session-id',
  'range',
  'te',
  'trailer',
  'transfer-encoding',
  'upgrade',
]);

/** The operation of each tool, checked when the router mounts the endpoint. */
function toolOperations(operations: Readonly<Record<string, OperationSpec>>, tools: readonly McpRouteTool[]): Map<string, { tool: McpRouteTool; spec: OperationSpec }> {
  const byName = new Map<string, { tool: McpRouteTool; spec: OperationSpec }>();
  for (const tool of tools) {
    const spec = Object.hasOwn(operations, tool.operation) ? operations[tool.operation] : undefined;
    if (!spec) throw new Error(`mountMcp: tool ${tool.name} names operation ${tool.operation}, which the router does not have`);
    if (byName.has(tool.name)) throw new Error(`mountMcp: two tools are named ${tool.name}`);
    if (tool.confirm && tool.arguments.some(argument => argument.key === MCP_CONFIRMATION_ARGUMENT)) {
      throw new Error(`mountMcp: tool ${tool.name} asks the person before it runs, and takes an argument ${MCP_CONFIRMATION_ARGUMENT}, which carries its confirmation`);
    }
    byName.set(tool.name, { tool, spec });
  }
  return byName;
}

/**
 * Mounts the API's MCP endpoint on app, the generated router whose
 * operation table is operations: POST /api/mcp, and GET and DELETE, which
 * answer 405, each behind the runtime's auth gate with runtime, the
 * router's options. Each request lists the tools whose routes its caller
 * may call, by the route's auth requirement and the router's permission
 * matcher, and runs a call through app in process, a call of a tool that
 * confirms once the person confirms it, bound to the caller (D93), and
 * only once its route's check, which the route's mount recorded on app,
 * admits it (checkRoute, D98). Throws when a tool names an operation the
 * router does not have, and when a tool confirms and
 * options.confirmationKey is absent or short.
 */
export function mountMcp<E extends Env>(
  app: Hono<E>,
  operations: Readonly<Record<string, OperationSpec>>,
  tools: readonly McpRouteTool[],
  runtime: RouterRuntimeOptions,
  mount: McpMount,
  options: McpOptions = {}
): void {
  const byName = toolOperations(operations, tools);
  const served = new Map<string, McpServedTool>();
  for (const extra of options.tools ?? []) {
    if (byName.has(extra.tool.name) || served.has(extra.tool.name)) throw new Error(`mountMcp: two tools are named ${extra.tool.name}`);
    served.set(extra.tool.name, extra);
  }
  const confirming = tools.find(tool => tool.confirm);
  if (confirming && options.confirmationKey === undefined) {
    throw new Error(
      `mountMcp: tool ${confirming.name} runs only once the person confirms it, so options.mcp.confirmationKey is required: a random secret of at least 32 bytes, the same on every replica (D93)`
    );
  }
  const confirmations = confirming
    ? new McpConfirmations({
        key: options.confirmationKey as string | Revealable<string>,
        scope: mount.api,
        ...(options.confirmationTtlSeconds !== undefined ? { ttlSeconds: options.confirmationTtlSeconds } : {}),
        ...(options.confirmationStore ? { store: options.confirmationStore } : {}),
      })
    : undefined;
  const server: McpServerOptions = {
    serverInfo: options.serverInfo ?? { name: mount.api, version: mount.version },
    ...(options.instructions ? { instructions: options.instructions } : {}),
    ...(confirmations ? { confirmations } : {}),
    ...(options.tasks ? { tasks: options.tasks } : {}),
    ...(options.events ? { events: options.events } : {}),
    // The error behind an internal error is logged where the routes log theirs (#1170).
    ...(runtime.logger ? { logger: runtime.logger } : {}),
  };
  // Each request is served as its caller, whom a confirmation is bound to.
  // A share link alone calls the tools of the routes open to links (#1360)
  // and nothing beside them: a served tool, a durable task and an event
  // subscription are of a caller who is somebody, and outlive its request.
  const { tasks: _tasks, events: _events, ...linkServer } = server;
  const none: ReadonlyMap<string, McpServedTool> = new Map();
  const serve = (c: Context<E>, ctx: RequestContext) => {
    const alone = ctx.principal?.kind === 'link';
    return serveMcp(c.req.raw, withServedTools(routerTools(app, byName, runtime, mount, c, ctx, options.callGate), alone ? none : served, ctx), {
      ...(alone ? linkServer : server),
      caller: callerKeyOf(ctx),
      principal: ctx.principal,
      deployable: ctx.serviceCaller?.deployable ?? null,
      requestId: ctx.requestId,
    });
  };
  const linkTools = [...byName.values()].some(({ spec }) => spec.auth.public || spec.auth.links === true);
  // The 401 tells a client where to sign in (#695): middleware before the
  // routes, so it sees the gate's answer.
  const challenge = options.challenge;
  if (challenge) {
    app.use(MCP_PATH, async (c, next) => {
      await next();
      if (c.res.status !== 401 || c.res.headers.has('www-authenticate')) return;
      const value = challenge(c.req.raw);
      if (value) c.res.headers.set('www-authenticate', value);
    });
  }
  for (const method of ['POST', 'GET', 'DELETE'] as const) {
    const spec: OperationSpec = {
      name: '$mcp',
      namespace: 'mcp',
      method,
      path: MCP_PATH,
      pathParams: [],
      queryParams: [],
      bodyParams: [],
      auth: { public: !mount.requiresAuth, required: mount.requiresAuth, permissions: [], ...(linkTools ? { links: true } : {}) },
      manual: true,
    };
    mountManualOperation(app, spec, serve, runtime, {
      rateLimitPerMinute: options.rateLimitPerMinute,
      timeoutSeconds: options.timeoutSeconds,
    });
  }
}

/**
 * The argument the tool of an @idempotent operation takes the call's key
 * in (D140): a tool call has no headers, so the endpoint sends the
 * argument to the route as its Idempotency-Key. A repeat of the call with
 * the same key and arguments runs nothing and is answered what the first
 * was.
 */
export const MCP_IDEMPOTENCY_ARGUMENT = 'idempotencyKey';

/**
 * Whether the tool takes the key argument: its operation is @idempotent,
 * and no argument of its own has the name, which then stays the
 * operation's.
 */
function takesIdempotencyKey(tool: McpRouteTool, spec: OperationSpec): boolean {
  return spec.idempotent !== undefined && !tool.arguments.some(argument => argument.key === MCP_IDEMPOTENCY_ARGUMENT);
}

/**
 * The input schema of an @idempotent operation's tool (D140), with the
 * argument its key goes in, required when the operation requires one.
 */
function withIdempotencyArgument(inputSchema: unknown, required: boolean): unknown {
  if (!isObject(inputSchema)) return inputSchema;
  const properties = isObject(inputSchema.properties) ? inputSchema.properties : {};
  const listed = Array.isArray(inputSchema.required) ? inputSchema.required : [];
  return {
    ...inputSchema,
    properties: {
      ...properties,
      [MCP_IDEMPOTENCY_ARGUMENT]: {
        type: 'string',
        minLength: 1,
        maxLength: 255,
        description:
          'A key you make for this call, a UUID say. Send the same key with the same arguments to repeat the call safely: it runs once, and the repeat is answered what the first call was. Use a new key for a new call.',
      },
    },
    ...(required
      ? { required: listed.includes(MCP_IDEMPOTENCY_ARGUMENT) ? listed : [...listed, MCP_IDEMPOTENCY_ARGUMENT] }
      : {}),
  };
}

/**
 * The input schema tools/list gives a tool: its own, with the key argument
 * of an @idempotent operation (D140) and the token argument of a tool that
 * confirms (D93).
 */
function listedSchema(tool: McpRouteTool, spec: OperationSpec): unknown {
  const schema = takesIdempotencyKey(tool, spec) ? withIdempotencyArgument(tool.inputSchema, spec.idempotent?.required === true) : tool.inputSchema;
  return tool.confirm ? withConfirmationArgument(schema) : schema;
}

/** The tools one request to the endpoint is served, as its caller. */
function routerTools<E extends Env>(
  app: Hono<E>,
  byName: ReadonlyMap<string, { tool: McpRouteTool; spec: OperationSpec }>,
  runtime: RouterRuntimeOptions,
  mount: McpMount,
  c: Context<E>,
  ctx: RequestContext,
  gate?: McpCallGate
): McpToolSet {
  return buildRouterToolSet(app, byName, runtime, mount, c.req.raw, c.env, ctx, gate);
}

function defaultAutonomyForSpec(spec: OperationSpec): { readonly class: 'read' | 'internalWrite' | 'messageParty' | 'moneyMovement' } {
  const method = spec.method.toUpperCase();
  return { class: method === 'GET' || method === 'HEAD' || method === 'OPTIONS' ? 'read' : 'internalWrite' };
}

function buildRouterToolSet<E extends Env>(
  app: Hono<E>,
  byName: ReadonlyMap<string, { tool: McpRouteTool; spec: OperationSpec }>,
  runtime: RouterRuntimeOptions,
  mount: McpMount,
  rawRequest: Request,
  env: E['Bindings'],
  ctx: RequestContext,
  gate?: McpCallGate,
  includeAutonomyMeta = false,
  bridgePrincipal = false
): McpToolSet {
  const dispatch = <T>(fn: () => T): T => (bridgePrincipal && ctx.principal ? withBridgedPrincipal(ctx.principal, fn) : fn());
  // A tool whose route the caller may call: its auth requirement, by the
  // router's permission matcher, admits the caller the gate established.
  const offered = (spec: OperationSpec): boolean => {
    try {
      authorize(ctx.principal, spec.auth, runtime.permissionMatcher);
      return true;
    } catch {
      return false;
    }
  };
  return {
    list: () =>
      [...byName.values()]
        .filter(({ tool, spec }) => !isHiddenLifecycleHookName(tool.name) && offered(spec))
        .map(({ tool, spec }) => {
          const autonomy = tool.autonomy ?? defaultAutonomyForSpec(spec);
          const meta = includeAutonomyMeta
            ? {
                ...(tool._meta ?? {}),
                autonomy,
                method: spec.method,
                operation: tool.operation,
                ...(spec.namespace ? { namespace: spec.namespace } : {}),
              }
            : tool._meta;
          return {
            name: tool.name,
            ...(tool.title !== undefined ? { title: tool.title } : {}),
            ...(tool.description !== undefined ? { description: tool.description } : {}),
            inputSchema: listedSchema(tool, spec),
            ...(tool.outputSchema !== undefined ? { outputSchema: tool.outputSchema } : {}),
            ...(tool.annotations !== undefined ? { annotations: tool.annotations } : {}),
            ...(meta !== undefined ? { _meta: meta } : {}),
          };
        }),
    hooks: () =>
      [...byName.values()]
        .filter(({ tool, spec }) => isHiddenLifecycleHookName(tool.name) && offered(spec))
        .map(({ tool, spec }) => ({
          name: tool.name,
          ...(tool.title !== undefined ? { title: tool.title } : {}),
          ...(tool.description !== undefined ? { description: tool.description } : {}),
          inputSchema: listedSchema(tool, spec),
          ...(tool.annotations !== undefined ? { annotations: tool.annotations } : {}),
        })),
    confirms: name => {
      if (isHiddenLifecycleHookName(name)) return undefined;
      const entry = byName.get(name);
      return entry?.tool.confirm && offered(entry.spec) ? entry.tool : undefined;
    },
    taskConfig: name => {
      if (isHiddenLifecycleHookName(name)) return undefined;
      const entry = byName.get(name);
      return entry?.tool.task && offered(entry.spec) ? entry.tool.task : undefined;
    },
    // The call's request through its route's check (D98, #594): the same
    // request call makes, and every step of the route before the
    // implementation but its rate limit, peeking @idempotent stores read-only.
    check: async (name, args) => {
      if (isHiddenLifecycleHookName(name)) throw new McpUnknownToolError(`${mount.api} has no tool ${JSON.stringify(name)}`);
      const entry = byName.get(name);
      if (!entry || !offered(entry.spec)) throw new McpUnknownToolError(`${mount.api} has no tool ${JSON.stringify(name)}`);
      const request = toolRequest(entry.tool, entry.spec, args, rawRequest, ctx);
      if (request instanceof HttpProblem) return { problem: problemBody(request, ctx.requestId) };
      const checked = await dispatch(() => checkRoute(app, request, env));
      if (!checked) return undefined;
      if (checked.headers.get(IDEMPOTENT_REPLAY_HEADER) === 'true') {
        return outcomeOf(checked, ctx.requestId, new URL(request.url).pathname);
      }
      return { problem: await problemOf(checked, ctx.requestId) };
    },
    call: async (name, args) => {
      if (isHiddenLifecycleHookName(name)) throw new McpUnknownToolError(`${mount.api} has no tool ${JSON.stringify(name)}`);
      const entry = byName.get(name);
      if (!entry || !offered(entry.spec)) throw new McpUnknownToolError(`${mount.api} has no tool ${JSON.stringify(name)}`);
      const request = toolRequest(entry.tool, entry.spec, args, rawRequest, ctx);
      if (request instanceof HttpProblem) return { problem: problemBody(request, ctx.requestId) };
      const gated = gate ? await gate(ctx, entry.tool, args) : undefined;
      if (gated) return { problem: gated };
      return outcomeOf(await dispatch(() => app.fetch(request, env)), ctx.requestId, new URL(request.url).pathname);
    },
    callHook: async (name, args) => {
      if (!isHiddenLifecycleHookName(name)) return undefined;
      const entry = byName.get(name);
      if (!entry || !offered(entry.spec)) return undefined;
      const request = toolRequest(entry.tool, entry.spec, args, rawRequest, ctx);
      if (request instanceof HttpProblem) return { problem: problemBody(request, ctx.requestId) };
      return outcomeOf(await dispatch(() => app.fetch(request, env)), ctx.requestId, new URL(request.url).pathname);
    },
  };
}

/** Configuration for bridging a generated service's MCP CRUD catalog directly into createAgents({ mcp }). */
export interface RouterMcpBridgeOptions<E extends Env = any> {
  readonly app: Hono<E>;
  readonly operations: Readonly<Record<string, OperationSpec>>;
  readonly tools: readonly McpRouteTool[];
  readonly runtime: RouterRuntimeOptions;
  readonly mount?: Partial<McpMount>;
  readonly env?: E['Bindings'];
  readonly baseUrl?: string;
  readonly served?: readonly McpServedTool[];
  readonly gate?: McpCallGate;
  /** Optional server-level MCP domain instructions (`outputs.api.mcpInstructions`). */
  readonly instructions?: string;
  /** Optional OpenAPI 3.x document (JSON string or parsed object) for response-shape projection. */
  readonly openAPI?: string | Readonly<Record<string, unknown>>;
}

/** Per-invocation context passed to a RouterMcpBridge factory (e.g., from createAgents). */
export interface RouterMcpBridgeContext {
  readonly principal: Principal | null;
  readonly request?: Request;
  readonly headers?: HeadersInit;
  readonly requestId?: string;
  readonly gate?: McpCallGate;
}

/**
 * Builds a reusable factory that delegates generated API CRUD MCP tools (`schemas/dist/api/<service>/mcp.ts`)
 * directly into an in-process Hono router (`app.fetch`), preserving RBAC (`authorize`), `@autonomy` metadata,
 * row-level `Grant` reach, and `@audience` enforcement.
 */
export function createRouterMcpBridge<E extends Env = any>(
  options: RouterMcpBridgeOptions<E>
): (context: RouterMcpBridgeContext) => McpToolSet {
  const byName = toolOperations(options.operations, options.tools);
  const served = new Map<string, McpServedTool>();
  for (const extra of options.served ?? []) {
    if (byName.has(extra.tool.name) || served.has(extra.tool.name)) {
      throw new Error(`createRouterMcpBridge: two tools are named ${extra.tool.name}`);
    }
    served.set(extra.tool.name, extra);
  }
  const mount: McpMount = {
    api: options.mount?.api ?? 'api',
    version: options.mount?.version ?? '1.0.0',
    requiresAuth: options.mount?.requiresAuth ?? true,
  };
  const baseUrl = options.baseUrl ?? 'http://mcp.internal/';
  return context => {
    const rawRequest = context.request ?? new Request(baseUrl, { headers: context.headers });
    const parsedUrl = new URL(rawRequest.url);
    const requestId = context.requestId ?? rawRequest.headers.get('x-request-id') ?? crypto.randomUUID();
    const bridgeOp: OperationSpec = {
      name: '$mcpBridge',
      namespace: 'mcp',
      method: 'POST',
      path: parsedUrl.pathname,
      pathParams: [],
      queryParams: [],
      bodyParams: [],
      auth: { public: !mount.requiresAuth, required: mount.requiresAuth, permissions: [] },
      manual: true,
    };
    const ctx: RequestContext = {
      requestId,
      operation: bridgeOp,
      method: rawRequest.method,
      path: parsedUrl.pathname,
      headers: rawRequest.headers,
      raw: rawRequest,
      signal: rawRequest.signal,
      pathParams: {},
      query: parsedUrl.searchParams,
      principal: context.principal,
      serviceCaller: null,
      responseHeaders: new Headers(),
    };
    const set = buildRouterToolSet(
      options.app,
      byName,
      options.runtime,
      mount,
      rawRequest,
      options.env as E['Bindings'],
      ctx,
      context.gate ?? options.gate,
      true,
      true
    );
    const combined = withServedTools(set, served, ctx);
    if (!options.instructions && !options.openAPI) return combined;
    return {
      ...combined,
      ...(options.instructions ? { instructions: options.instructions } : {}),
      ...(options.openAPI ? { openAPI: options.openAPI } : {}),
    };
  };
}

/** Convenience wrapper creating a single-use McpToolSet over a generated Hono router. */
export function createRouterMcpToolSet<E extends Env = any>(
  options: RouterMcpBridgeOptions<E> & RouterMcpBridgeContext
): McpToolSet {
  const bridge = createRouterMcpBridge(options);
  return bridge({
    principal: options.principal,
    ...(options.request ? { request: options.request } : {}),
    ...(options.headers ? { headers: options.headers } : {}),
    ...(options.requestId ? { requestId: options.requestId } : {}),
    ...(options.gate ? { gate: options.gate } : {}),
  });
}

/**
 * tools with served beside them, each called as ctx's principal: none of
 * them confirms, is checked before its call, or makes a task.
 *
 * @internal Exported for unit testing.
 */
export function withServedTools(tools: McpToolSet, served: ReadonlyMap<string, McpServedTool>, ctx: RequestContext): McpToolSet {
  if (served.size === 0) return tools;
  const visibleServed = new Map<string, McpServedTool>();
  const hiddenServed = new Map<string, McpServedTool>();
  for (const [name, entry] of served) {
    if (isHiddenLifecycleHookName(name)) hiddenServed.set(name, entry);
    else visibleServed.set(name, entry);
  }
  // Every member of McpToolSet is written here, so one added to the
  // interface and not passed through does not compile. taskConfig was
  // optional and left out, and a task tool beside a served tool then ran as
  // an ordinary call, a required one unrefused (#1268).
  const members: { readonly [K in keyof Required<McpToolSet>]: McpToolSet[K] } = {
    instructions: tools.instructions,
    openAPI: tools.openAPI,
    list: async () => [
      ...(await tools.list()).filter(t => !isHiddenLifecycleHookName(t.name)),
      ...[...visibleServed.values()].map(extra => extra.tool),
    ],
    hooks: async () => [
      ...((await tools.hooks?.()) ?? []),
      ...[...hiddenServed.values()].map(extra => extra.tool),
    ],
    confirms: name => (visibleServed.has(name) || isHiddenLifecycleHookName(name) ? undefined : tools.confirms?.(name)),
    // A route's tool keeps its task config; a served tool has none, and
    // neither has a hidden lifecycle hook, which tools/call never runs.
    taskConfig: name => (visibleServed.has(name) || isHiddenLifecycleHookName(name) ? undefined : tools.taskConfig?.(name)),
    check: (name, args) => {
      if (isHiddenLifecycleHookName(name)) throw new McpUnknownToolError(`Unknown tool: ${JSON.stringify(name)}`);
      return visibleServed.has(name) ? undefined : tools.check?.(name, args);
    },
    call: async (name, args) => {
      if (isHiddenLifecycleHookName(name)) throw new McpUnknownToolError(`Unknown tool: ${JSON.stringify(name)}`);
      const extra = visibleServed.get(name);
      if (!extra) return tools.call(name, args);
      const outcome = await extra.call(ctx.principal, args);
      if ('result' in outcome) return { result: outcome.result };
      const { status, title, detail } = outcome.problem;
      return { problem: { type: 'about:blank', title, status, detail, requestId: ctx.requestId } };
    },
    callHook: async (name, args) => {
      if (!isHiddenLifecycleHookName(name)) return undefined;
      const extra = hiddenServed.get(name);
      if (extra) {
        const outcome = await extra.call(ctx.principal, args);
        if ('result' in outcome) return { result: outcome.result };
        const { status, title, detail } = outcome.problem;
        return { problem: { type: 'about:blank', title, status, detail, requestId: ctx.requestId } };
      }
      return tools.callHook?.(name, args);
    },
  };
  // The two values are left out when the set has none, as before.
  const { instructions, openAPI, ...rest } = members;
  return {
    ...(instructions !== undefined ? { instructions } : {}),
    ...(openAPI !== undefined ? { openAPI } : {}),
    ...rest,
  };
}

/**
 * The input schema of a tool that confirms (D93), with the optional
 * argument a confirmation token comes back in, so a client that checks
 * arguments against it sends the token, and a model reads where it goes.
 */
function withConfirmationArgument(inputSchema: unknown): unknown {
  if (!isObject(inputSchema)) return inputSchema;
  const properties = isObject(inputSchema.properties) ? inputSchema.properties : {};
  return {
    ...inputSchema,
    properties: {
      ...properties,
      [MCP_CONFIRMATION_ARGUMENT]: {
        type: 'string',
        description: 'The confirmation token a call of this tool answered with confirmation_required, sent once the person confirms the call; leave it out to ask for one.',
      },
    },
  };
}

/** A path or query value as the route reads it. */
function wireText(value: unknown): string {
  if (typeof value === 'string') return value;
  if (typeof value === 'number' || typeof value === 'boolean' || typeof value === 'bigint') return String(value);
  return JSON.stringify(value);
}

/** What a filter's member or operand may be beside an object or a list: a value the query string carries as its text. */
function isWireValue(value: unknown): value is string | number | boolean {
  return typeof value === 'string' || typeof value === 'number' || typeof value === 'boolean';
}

/** The most values a filter's in or notIn may list, the routes' reader's limit (MAX_FILTER_IN_VALUES). */
const MAX_FILTER_IN = 100;

/** The most groups a filter's or may list (#816), the routes' reader's limit. */
const MAX_FILTER_GROUPS = 5;

/** The space the routes' reader trims an in's values of, at either end of one. */
const OUTER_SPACE = /^[\s\u0085]|[\s\u0085]$/u;

/** Whether an operator takes a list, joined by commas on the wire: in and notIn (D112). */
function isListOperator(operator: string): boolean {
  return operator === 'in' || operator === 'notIn';
}

/**
 * Writes a tool's filter argument (FilterBy, D106) into the query of its
 * route's request as the bracket form the route's reader reads, under
 * name, the parameter the brackets follow: a member that holds a value is
 * equality, name[field]=value, and one that holds an object of operators
 * is name[field][op]=value for each, an in's and a notIn's list joined by
 * commas, as the wire lists it. A field or an operator the operation does not take goes
 * to the route as it is, whose reader refuses it with the 400 it answers
 * any caller. It returns what is wrong with a filter that has no bracket
 * form, after the argument's name: a filter that is no object, a member
 * that is null or a list, an operand that is null, an object, or a list
 * for any operator but in and notIn, and what the form would read as
 * another filter than the caller sent, as the SDKs refuse it before a
 * request: an in or a notIn of more than 100 values, a value of one that
 * is blank or holds a comma or a space at either end, which the route
 * would split, drop or trim, and a contains of no text.
 *
 * A member or that holds a list is the filter's groups (#816), each
 * written as a filter under name[or][n]; no field's member is a list. More
 * than five groups, a group that is no object or holds no member, which
 * would keep every item and is sent as nothing, and a group's own groups
 * are refused.
 */
function filterQuery(query: URLSearchParams, name: string, filter: unknown, groups = true): string | undefined {
  if (!isObject(filter)) return ' is an object with a member per field';
  for (const [field, member] of Object.entries(filter)) {
    if (groups && field === 'or' && Array.isArray(member)) {
      if (member.length > MAX_FILTER_GROUPS) return `.or holds more than ${MAX_FILTER_GROUPS} groups`;
      for (const [place, group] of member.entries()) {
        if (isObject(group) && Object.keys(group).length === 0) return `.or[${place}] must hold at least one filter`;
        const wrong = filterQuery(query, `${name}[or][${place}]`, group, false);
        if (wrong !== undefined) return `.or[${place}]${wrong}`;
      }
      continue;
    }
    if (isWireValue(member)) {
      query.append(`${name}[${field}]`, wireText(member));
      continue;
    }
    if (!isObject(member)) return `.${field} is a value, for equality, or an object of operators`;
    for (const [operator, operand] of Object.entries(member)) {
      const key = `${name}[${field}][${operator}]`;
      const at = `.${field}.${operator}`;
      if (isListOperator(operator) && (isWireValue(operand) || (Array.isArray(operand) && operand.every(isWireValue)))) {
        const items = (Array.isArray(operand) ? operand : [operand]).map(wireText);
        if (items.length > MAX_FILTER_IN) return `${at} holds more than ${MAX_FILTER_IN} values`;
        const unsendable = items.findIndex(item => item === '' || item.includes(',') || OUTER_SPACE.test(item));
        if (unsendable >= 0) return `${at}[${unsendable}] must not be blank or hold a comma or a space at either end`;
        query.append(key, items.join(','));
      } else if (operator === 'contains' && operand === '') {
        return `${at} must not be empty`;
      } else if (!isListOperator(operator) && isWireValue(operand)) {
        query.append(key, wireText(operand));
      } else {
        return `${at} is ${isListOperator(operator) ? 'a list of values' : 'a value'}`;
      }
    }
  }
  return undefined;
}

/**
 * The request to the tool's route that a call with args makes, carrying
 * the endpoint request's credentials and request id, or the refusal of
 * args that name an argument the tool does not take, leave out a path
 * parameter, or hold a filter with no bracket form.
 */
function toolRequest(tool: McpRouteTool, spec: OperationSpec, args: Readonly<Record<string, unknown>>, raw: Request, ctx: RequestContext): Request | HttpProblem {
  const keys = new Set(tool.arguments.map(argument => argument.key));
  // An @idempotent operation's tool takes the call's key as an argument,
  // which goes to the route as the header a request carries it in (D140).
  let idempotencyKey: string | undefined;
  if (takesIdempotencyKey(tool, spec)) {
    keys.add(MCP_IDEMPOTENCY_ARGUMENT);
    const key = args[MCP_IDEMPOTENCY_ARGUMENT];
    if (key !== undefined && key !== null) {
      if (typeof key !== 'string' || !isIdempotencyKey(key)) {
        return new HttpProblem(400, `${tool.name}: ${MCP_IDEMPOTENCY_ARGUMENT} is 1 to 255 printable ASCII characters`, { code: IdempotencyCode.INVALID });
      }
      idempotencyKey = key;
    }
  }
  for (const key of Object.keys(args)) {
    if (!keys.has(key)) {
      const takes = keys.size > 0 ? `takes ${[...keys].join(', ')}` : 'takes no arguments';
      return new HttpProblem(400, `${tool.name} ${takes}, not ${JSON.stringify(key)}`, { code: ErrorCode.BAD_REQUEST });
    }
  }
  let path = spec.path;
  const query = new URLSearchParams();
  const body: Record<string, unknown> = {};
  let hasBody = tool.emptyBody ?? false;
  for (const argument of tool.arguments) {
    const value = args[argument.key];
    switch (argument.in) {
      case 'path':
        if (value === undefined || value === null) {
          return new HttpProblem(400, `${tool.name}: ${argument.key} is required`, { code: ErrorCode.BAD_REQUEST });
        }
        path = path.split(`{${argument.name}}`).join(encodeURIComponent(wireText(value)));
        break;
      case 'query':
        if (value === undefined || value === null) break;
        for (const item of Array.isArray(value) ? value : [value]) query.append(argument.name, wireText(item));
        break;
      case 'filter': {
        if (value === undefined || value === null) break;
        const wrong = filterQuery(query, argument.name, value);
        if (wrong !== undefined) {
          return new HttpProblem(400, `${tool.name}: ${argument.key}${wrong}`, { code: ErrorCode.BAD_REQUEST });
        }
        break;
      }
      case 'body':
        if (value === undefined) break;
        body[argument.name] = value;
        hasBody = true;
        break;
    }
  }
  const url = new URL(raw.url);
  url.pathname = path;
  url.search = query.toString();
  const headers = new Headers();
  raw.headers.forEach((value, name) => {
    if (!UNFORWARDED.has(name.toLowerCase())) headers.append(name, value);
  });
  headers.set('accept', 'application/json');
  headers.set('x-request-id', ctx.requestId);
  if (hasBody) headers.set('content-type', 'application/json');
  if (idempotencyKey !== undefined) headers.set(IDEMPOTENCY_KEY_HEADER, idempotencyKey);
  return new Request(url, {
    method: spec.method,
    headers,
    signal: ctx.signal,
    ...(hasBody ? { body: JSON.stringify(body) } : {}),
  });
}

function mediaType(response: Response): string {
  return (response.headers.get('content-type') ?? '').split(';')[0].trim().toLowerCase();
}

function isJsonMedia(type: string): boolean {
  return type === 'application/json' || type.endsWith('+json');
}

function isTextMedia(type: string): boolean {
  return type === '' || type.startsWith('text/') || type === 'application/xml' || type.endsWith('+xml');
}

function base64(bytes: Uint8Array): string {
  let binary = '';
  for (let i = 0; i < bytes.length; i += 0x8000) binary += String.fromCharCode(...bytes.subarray(i, i + 0x8000));
  return btoa(binary);
}

/**
 * A route's refusal (4xx or 5xx) as its problem document, or one made of
 * its status and text when the route answered another body.
 */
async function problemOf(response: Response, requestId: string): Promise<ProblemBody> {
  const text = await response.text();
  if (isJsonMedia(mediaType(response))) {
    try {
      const problem: unknown = JSON.parse(text);
      if (isObject(problem)) return problem as ProblemBody;
    } catch {
      // Not JSON after all: made from its text below.
    }
  }
  return problemBody(new HttpProblem(response.status, text.trim() || 'Request failed'), requestId);
}

/**
 * What the route's response comes to: a refusal as its problem document
 * (problemOf); a success's envelope data, a JSON body that is no envelope
 * as it is, text as text content, and any other body as a resource at the
 * route's path.
 */
async function outcomeOf(response: Response, requestId: string, uri: string): Promise<McpCallOutcome> {
  if (response.status >= 400) return { problem: await problemOf(response, requestId) };
  const type = mediaType(response);
  const bytes = new Uint8Array(await response.arrayBuffer());
  const text = new TextDecoder().decode(bytes);
  if (bytes.length === 0) return { result: null };
  if (isJsonMedia(type)) {
    try {
      const value: unknown = JSON.parse(text);
      return { result: isObject(value) && 'data' in value && isObject(value.meta) ? value.data : value };
    } catch {
      return { content: [{ type: 'text', text }] };
    }
  }
  if (isTextMedia(type)) return { content: [{ type: 'text', text }] };
  return { content: [{ type: 'resource', resource: { uri, mimeType: type, blob: base64(bytes) } }] };
}
