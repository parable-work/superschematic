import type { HttpMethod } from "./enums";

/**
 * The keys a `@rateLimit` may count per (D131). `ip`, the default, counts
 * per client IP address; `principal` per the principal the auth provider
 * resolves for the request, in a store every replica shares. An extension
 * that registers a principal key of its own adds it here by declaration
 * merging: `declare module "@superschematic/api" { interface RateLimitKeys { key: true } }`.
 */
export interface RateLimitKeys {
  readonly ip: true;
  readonly principal: true;
}

export type RateLimitKey = keyof RateLimitKeys;

export type RateLimitConfig = {
  readonly requestsPerMinute: number;
  readonly key?: RateLimitKey;
};

export type BodyLimitConfig = {
  readonly megabytes: number;
};

export type TimeoutConfig = {
  readonly seconds: number;
};

/**
 * What `@idempotent` takes (D140). `ttl` is how long a key's answer is
 * kept, a duration such as "24h", "90m" or "30s", "24h" when absent.
 * `required: true` answers a call without an Idempotency-Key header 400;
 * without it such a call runs as any other.
 */
export type IdempotentConfig = {
  readonly ttl?: string;
  readonly required?: boolean;
};

export type HmacVerifiedConfig = {
  readonly provider: string;
};

/**
 * What `@httpBinaryStream` takes (D167). `contentType` is the success
 * body's media type, lowercase and without parameters, such as
 * "application/vnd.apache.arrow.stream"; JSON is refused. `responseHeaders`
 * names the headers the stream answers with, which the OpenAPI document
 * lists.
 */
export type HttpBinaryStreamConfig = {
  readonly contentType: string;
  readonly responseHeaders?: readonly string[];
};

/**
 * An API service's handle: the sentinel an API service exports from its
 * src/service.generated.ts, built by service() in
 * @superschematic/schema-config. Every ServiceHandle<"API"> is one, and a
 * handle of another kind is not. The shape is restated here because the
 * authoring packages do not depend on one another.
 */
export type ServiceHandleRef = {
  readonly __brand: "ServiceHandle";
  readonly name: string;
  readonly kind: "API";
};

/** The services an operation's service clause admits. */
export type ServiceCallersConfig = {
  /**
   * API service handles: the servers that serve those APIs may call. Each
   * must be an API service. Without from, every server with a calls edge
   * to this API in the stack may; from narrows the edges, never widens
   * them.
   */
  readonly from?: readonly ServiceHandleRef[];
};

export type DocsLifecycle = "draft" | "experimental" | "active" | "deprecated" | "retired";

export type DocsVisibility = "public" | "internal" | "preview";

export type DocsMappingStatus = "mapped" | "uncertain";

/** The replay guarantee an operation gives a caller that repeats a call. */
export type DocsReplayMode = "read_only" | "idempotent" | "compare_and_swap";

/** The reader-facing documentation of one operation. */
export type DocsConfig = {
  /** Short name: the OpenAPI summary. */
  readonly title: string;
  /** The OpenAPI description; it replaces the operation's comment there. */
  readonly description: string;
  /** Stable dotted identifier, at least two segments of lowercase letters, digits and hyphens (never underscores): "orders.returns.create", "finances.line-items.list". */
  readonly capability: string;
  /** deprecated and retired mark the OpenAPI operation deprecated. */
  readonly lifecycle: DocsLifecycle;
  /** How the operation appears in documentation; it grants no access. */
  readonly visibility: DocsVisibility;
  /** The primary reader. Open to any value unless an extension restricts it. */
  readonly audience?: string;
  /** Defaults to "mapped". */
  readonly mappingStatus?: DocsMappingStatus;
  /** What replaces a deprecated or retired operation. */
  readonly replacement?: string;
  /** The date the operation stops being served, YYYY-MM-DD. */
  readonly sunset?: string;
  /** The replay guarantee; generators never infer one. */
  readonly replayMode?: DocsReplayMode;
  /** RFC 6901 pointers into the generated tool arguments to the idempotency keys. */
  readonly idempotencyKeyPointers?: readonly string[];
  /** RFC 6901 pointers into the generated tool arguments to the expected revision. */
  readonly expectedRevisionPointers?: readonly string[];
  /** When a caller, a person or a model, should choose this operation. */
  readonly useWhen?: string;
  /** When a caller should choose another operation instead. */
  readonly doNotUseWhen?: string;
  /** The outcome a caller should expect after a successful call. */
  readonly success?: string;
  /** The operation's expected errors and the usual correction for each. */
  readonly errors?: readonly DocsError[];
};

/** One expected error of an operation. Codes are unique, ignoring case. */
export type DocsError = {
  readonly code: string;
  readonly description: string;
  readonly commonCorrection: string;
};

/**
 * The core's invocation policy values: "auto" (the default) lets an MCP
 * client run the tool when a model calls it; "ask" has the client ask the
 * person first.
 */
export type MCPInvocationPolicy = "auto" | "ask";

/**
 * The options a visible tool's @mcp takes besides its handle and _meta. The
 * core declares its invocation policy key here.
 *
 * An extension that registers its own invocation policy
 * (Registry.RegisterToolInvocationPolicy) adds its key from its authoring
 * package by module augmentation:
 *
 *     declare module "@superschematic/api" {
 *       interface MCPToolOptions {
 *         readonly review?: "never" | "always";
 *       }
 *     }
 *
 * The registry decides which key a build accepts. With an extension's policy
 * registered the core key still type-checks and fails the load.
 */
export interface MCPToolOptions {
  /** Whether an MCP client runs the tool when a model calls it ("auto", the default) or asks the person first ("ask"). */
  readonly invocationPolicy?: MCPInvocationPolicy;
}

/** Execution mode for an MCP task-enabled tool (`io.modelcontextprotocol/tasks`, SEP-2663). */
export type MCPTaskMode = "optional" | "required";

/**
 * Asynchronous MCP Tasks configuration on a visible `@mcp` tool (SEP-2663).
 * An API declaring any task-enabled tool must depend on a DB service declaring
 * `@mcpTasks("tasks")` and `@queue() @mcpTasks("work")`.
 */
export type MCPTaskConfig = {
  /** `"optional"` (default): return a task handle when the client supports tasks, else run synchronously. `"required"`: always run as a task. */
  readonly mode?: MCPTaskMode;
  /** Suggested client polling interval in milliseconds. Defaults to 2000. */
  readonly pollIntervalMs?: number;
  /** Task state retention TTL as a duration string (e.g. `"24h"`, `"30m"`). Defaults to `"24h"`. */
  readonly ttl?: string;
  /** Task state retention TTL in seconds (alternative to `ttl`). */
  readonly ttlSeconds?: number;
  /** Whether clients may call `tasks/cancel`. Defaults to true. */
  readonly cancellable?: boolean;
};

/**
 * An operation's MCP classification. A visible tool takes its title and
 * description from @docs and its icon from @icon; a hidden operation says
 * why it is not a tool.
 */
export type MCPConfig =
  | (MCPToolOptions & {
      /** The tool's wire identifier: lowercase snake_case, at most 48 characters, unique in the API. */
      readonly handle: string;
      readonly hidden?: false;
      /**
       * The operation writes only by adding: it never changes or deletes
       * data that exists. Its tool's annotations say destructiveHint false.
       * Not for a read_only operation (D123).
       */
      readonly additive?: true;
      /**
       * Configures asynchronous MCP Tasks execution (`io.modelcontextprotocol/tasks`, SEP-2663).
       * Requires DB backing via `@mcpTasks("tasks")` and `@queue() @mcpTasks("work")`.
       */
      readonly task?: MCPTaskConfig;
      /** Copied into the tool's MCP _meta object as written. */
      readonly _meta?: Readonly<Record<string, unknown>>;
    })
  | {
      readonly hidden: true;
      /** Why the operation is not a tool. */
      readonly reason: string;
    };

/**
 * Per-kind MCP invocation policy on an operation-set class of
 * `@tableOperation` methods (D111, #683). Operations in the set that
 * declare no `@mcp` inherit the most specific matching policy:
 * exact kind (`list`, `read`, `create`, `update`, `delete`, `merge`,
 * `restore`),
 * then `reads` / `writes`, then `default` (or `invocationPolicy`),
 * then the build's default invocation policy.
 */
export interface OperationSetMCPConfig extends MCPToolOptions {
  /** Fallback policy for every `@tableOperation` in the set without its own `@mcp`. */
  readonly default?: MCPInvocationPolicy;
  /** Policy for read-only `@tableOperation`s (`list`, `read`). */
  readonly reads?: MCPInvocationPolicy;
  /** Policy for mutating `@tableOperation`s (`create`, `update`, `delete`, `merge`, `restore`, `add`, `remove`). */
  readonly writes?: MCPInvocationPolicy;
  readonly list?: MCPInvocationPolicy;
  readonly read?: MCPInvocationPolicy;
  readonly create?: MCPInvocationPolicy;
  readonly update?: MCPInvocationPolicy;
  readonly delete?: MCPInvocationPolicy;
  readonly merge?: MCPInvocationPolicy;
  readonly restore?: MCPInvocationPolicy;
}

const noopClassDecorator: ClassDecorator = () => {};
const noopMethodDecorator: MethodDecorator = () => {};
const noopPropertyDecorator: PropertyDecorator = () => {};
const noopClassOrMethodDecorator: ClassDecorator & MethodDecorator = () => {};

/** The route's HTTP method and path, under `/api`. */
export function rest(_method: HttpMethod, _path?: string): MethodDecorator {
  return noopMethodDecorator;
}

/** The operation's documentation. */
export function docs(_config: DocsConfig): MethodDecorator {
  return noopMethodDecorator;
}

/**
 * Publishes an operation as an MCP tool (or hides it), or sets a per-kind
 * MCP invocation policy on a class of `@tableOperation` methods (D111, #683).
 */
export function mcp(_config: MCPConfig): MethodDecorator;
export function mcp(_config: OperationSetMCPConfig): ClassDecorator;
export function mcp(_config: MCPConfig | OperationSetMCPConfig): ClassDecorator & MethodDecorator {
  return noopClassOrMethodDecorator;
}

/**
 * The class a policy row may name an operation by (D158, #924): it reads,
 * writes the app's rows, messages a party, moves money, or crosses an
 * external egress trust boundary.
 */
export type AutonomyClass = "read" | "internalWrite" | "messageParty" | "moneyMovement" | "externalEgress";

/** The autonomy an agent has over an operation (D158). */
export type AutonomyMode = "auto" | "tell" | "ask";

/**
 * Says what the operation is to an agent's autonomy policy (D158): its
 * class, and the autonomy an agent has over it when no policy row names
 * it. A read and an internal write default to auto, a message to a party
 * and a money movement to ask. An operation that moves money is ask and
 * nothing else: the build refuses another mode.
 */
export function autonomy(_class: AutonomyClass, _mode?: AutonomyMode): MethodDecorator {
  return noopMethodDecorator;
}

/** The glyph of the operation's MCP tool. Any name unless an extension restricts it. */
export function icon(_name: string): MethodDecorator {
  return noopMethodDecorator;
}

/**
 * The route needs a caller holding one of the permissions. On a
 * @behaviorOperations or @graphOperations class, every route the set serves.
 */
export function requirePermission(_perms: readonly string[]): ClassDecorator & MethodDecorator {
  return noopClassOrMethodDecorator;
}

/**
 * The route needs a caller; the implementation checks that the caller owns
 * what it touches. A @behaviorOperations class takes none: its routes run no
 * implementation that could check it.
 */
export const requireOwnership: MethodDecorator = noopMethodDecorator;
/** The route needs a caller. On a @behaviorOperations or @graphOperations class, every route the set serves. */
export const auth: ClassDecorator & MethodDecorator = noopClassOrMethodDecorator;
/** The route's request body travels as an encrypted envelope. */
export const encrypted: MethodDecorator = noopMethodDecorator;
/** Options for `@publicRoute(...)` (#923). */
export type PublicRouteOptions = {
  /**
   * Allows this public route to open the tenant database outside a tenant
   * scope (for example, to query `@tenantGlobal` tables on a public signup or
   * discovery route). Defaults to false.
   */
  readonly allowTenantGlobalDb?: boolean;
};

/**
 * Anyone may call the route, in an `Authenticated` set too. Refused with
 * `@auth`, `@requirePermission` or `@requireOwnership`. On a
 * @behaviorOperations or @graphOperations class, every route the set serves.
 *
 * May be used bare (`@publicRoute`) or called with optional options
 * (`@publicRoute()`, `@publicRoute({ allowTenantGlobalDb: true })`).
 */
export function publicRoute<TFunction extends Function>(target: TFunction): void;
export function publicRoute<T>(
  target: object,
  propertyKey: string | symbol,
  descriptor: TypedPropertyDescriptor<T>
): void;
export function publicRoute(_options?: PublicRouteOptions): ClassDecorator & MethodDecorator;
export function publicRoute(
  _targetOrOptions?: Function | object | PublicRouteOptions,
  _propertyKey?: string | symbol,
  _descriptor?: PropertyDescriptor
): (ClassDecorator & MethodDecorator) | void {
  if (typeof _targetOrOptions === "function" || _propertyKey !== undefined) {
    return;
  }
  return noopClassOrMethodDecorator;
}
/** An operation a third party calls: no SDK has a method or a tool for it. */
export const webhook: MethodDecorator = noopMethodDecorator;

/**
 * Every server checks the request's signature with the provider's verifier
 * first, before the rate limit, the body limit and the permission check.
 */
export function hmacVerified(_cfg: HmacVerifiedConfig): MethodDecorator {
  return noopMethodDecorator;
}

/**
 * The operation's success body is a stream of `contentType`, not the JSON
 * envelope (D167). Every SDK method returns the stream unread, with its
 * headers; a refusal is still an RFC 9457 problem and the SDK's usual
 * error. The declared result type stays the operation's result in the
 * tool documents, the value a tool binding hands its caller after it reads
 * the stream. The generated routes answer JSON, so the operation is also
 * `@manualRouteRegistration`, and your handler writes the stream. Its
 * input is an input type or none, beside path and query parameters.
 */
export function httpBinaryStream(_cfg: HttpBinaryStreamConfig): MethodDecorator {
  return noopMethodDecorator;
}

/** The operation's list result pages by an opaque cursor (@paginated): it takes the query parameters cursor and limit and answers {items, next}. A member left out takes its default. */
export type PaginatedConfig = {
  /**
   * How many items a page holds when the caller sends no limit: 20, or maxLimit when that is less.
   * @multipleOf 1
   * @minimum 1
   * @maximum 1000
   */
  readonly defaultLimit?: number;
  /**
   * The most items a caller may ask a page to hold: 1 to 1000, 100 when left out.
   * @multipleOf 1
   * @minimum 1
   * @maximum 1000
   */
  readonly maxLimit?: number;
  /**
   * The order of a request that sends no sort: one or more comma-separated sort terms from the SortBy argument's fields, each a field or - and a field, with no duplicate fields. Required with a SortBy argument, and refused without one.
   * @pattern ^-?[A-Za-z_][A-Za-z0-9_]*(,-?[A-Za-z_][A-Za-z0-9_]*)*$
   */
  readonly defaultSort?: string;
};

/**
 * The operation's list result pages by an opaque cursor (D60): a GET whose
 * result is a list takes the query parameters `cursor` and `limit` and
 * answers `{ items, next }`, `next` null after the last page.
 */
export function paginated(_cfg?: PaginatedConfig): MethodDecorator {
  return noopMethodDecorator;
}

/** Delivery mode for an MCP Event (`io.modelcontextprotocol/events`, SEP-3415). */
export type MCPEventMode = "poll" | "push" | "webhook";

/**
 * Configuration for `@mcpEvent({...})` on a method of an `@mcpEvents(Table)` class (SEP-3415).
 * Delivery modes default to `["poll", "push"]`; `"webhook"` (Standard Webhooks) is opt-in and
 * requires DB `@mcpEvents("subscriptions")`, `@queue() @mcpEvents("deliveries")`, and `outputs.sql.encryption`.
 */
export type MCPEventConfig = {
  /** Wire event type name exposed via `events/list` (e.g. `"ticket.assigned"`). */
  readonly name: string;
  /** DB `@event` kind on the enclosing `@mcpEvents(Table)` table. */
  readonly event: string;
  /** Optional description for agents discovering events via `events/list`. */
  readonly description?: string;
  /** Enabled delivery modes; defaults to `["poll", "push"]`. `"webhook"` is opt-in. */
  readonly modes?: readonly MCPEventMode[];
  /** Event log retention window as a duration string (e.g. `"24h"`). Defaults to `"24h"`. */
  readonly retention?: string;
  /** Event log retention window in seconds (alternative to `retention`). */
  readonly retentionSeconds?: number;
  /** Maximum renewable webhook subscription TTL as a duration string (e.g. `"24h"`). Only valid with `"webhook"`. */
  readonly webhookMaxTtl?: string;
  /** Maximum renewable webhook subscription TTL in seconds (alternative to `webhookMaxTtl`). */
  readonly webhookMaxTtlSeconds?: number;
};

/**
 * Projects a `@subscribable({ mode: "delta" })` GET read into an MCP Event (SEP-3415)
 * supporting `"poll"` and/or `"push"`.
 */
export type SubscribableMCPEventConfig = {
  /** Wire event type name exposed via `events/list` (e.g. `"orders.changed"`). */
  readonly name: string;
  /** Optional description override for `events/list`. */
  readonly description?: string;
  /** Delivery modes; defaults to `["poll", "push"]`. */
  readonly modes?: readonly ("poll" | "push")[];
};

/**
 * Marks an API operation set class as declaring MCP Events (`io.modelcontextprotocol/events`,
 * SEP-3415) projected from a DB table's `@event` declarations. Each method in the class carries
 * `@mcpEvent({...})`, takes an optional typed filter input (`inputSchema`), and returns a
 * `@source(Table)` view (`payloadSchema`).
 */
export function mcpEvents(_table: abstract new (...args: never[]) => unknown): ClassDecorator {
  return noopClassDecorator;
}

/**
 * Publishes a DB `@event` on the enclosing `@mcpEvents(Table)` class as an MCP Event (SEP-3415).
 */
export function mcpEvent(_config: MCPEventConfig): MethodDecorator {
  return noopMethodDecorator;
}

/**
 * Delivery mode for `@subscribable` (#696, #927):
 * - `"snapshot"` (default): emits the full view payload when changed.
 * - `"delta"`: cursor-based row/item diffs with overlap-safe `eose` and `gone`
 *   redaction frames.
 */
export type SubscribableMode = "snapshot" | "delta";

/** A database table class, as `@subscribable`'s `watches` names one. */
export type SubscribableWatchTable = abstract new (...args: never[]) => unknown;

/**
 * A `watches` entry that names a key (#1052): a watched table narrowed to the
 * operation's path parameters, as a `@tableOperation` read's watch is. A
 * write to the table wakes a stream only when the row it wrote holds the
 * values of the stream's own path. Give `key`, `by`, or both.
 */
export type SubscribableKeyedWatch = {
  /** The database table class whose writes wake the subscription. */
  readonly table: SubscribableWatchTable;
  /**
   * The path parameter that holds the key of the one row of `table` the
   * operation reads (`"id"` for `/lists/{id}/summary`): only a write to that
   * row wakes the stream.
   */
  readonly key?: string;
  /**
   * Members of `table` held to path parameters, member to parameter
   * (`{ listId: "id" }`): only a write to a row whose member holds the path's
   * value wakes the stream. Each member is one the table's
   * `@notifyChanges({ by: [...] })` lists, since a notice carries no other.
   * A row that moves from one value to another wakes the streams of both.
   */
  readonly by?: Readonly<Record<string, string>>;
};

/**
 * Options for `@subscribable` (#696, #927): marks a GET read operation as
 * subscribable over Server-Sent Events when a caller sends
 * `Accept: text/event-stream` (and over the optional multiplexed WebSocket
 * endpoint when `outputs.api.subscriptions.multiplexWebSocket` is set).
 */
export type SubscribableOptions = {
  /**
   * Database tables whose writes wake this subscription. Optional for
   * `@tableOperation` reads and operations returning a `@source` view, where
   * the watched table is derived automatically; required for operations whose
   * result has no `@source`. An entry is a table class, which wakes every
   * open stream of the operation on any write to the table, or
   * `{ table, key?, by? }`, which narrows the table to the operation's path
   * parameters (#1052): `watches: [{ table: Task, by: { listId: "id" } }]`.
   */
  readonly watches?: readonly (SubscribableWatchTable | SubscribableKeyedWatch)[];
  /** Delivery mode: `"snapshot"` (default) or `"delta"` (cursor-based row/item diffs). */
  readonly mode?: SubscribableMode;
  /** Monotonic catch-up cursor field (e.g. `"updatedAt"`), required when `mode: "delta"`. */
  readonly cursorField?: string;
  /** Maximum backfill rows emitted before `eose` on open/resume. Defaults to 500. */
  readonly maxBackfillRows?: number;
  /** Change-log retention window in seconds; cursors older than this emit `reset("cursor_expired")`. */
  readonly retentionWindowSeconds?: number;
  /** Optional shorthand for retention window (duration string such as `"1h"` or seconds). */
  readonly retentionWindow?: string | number;
  /** Maximum concurrent open subscription streams per caller. Defaults to 8. */
  readonly maxStreamsPerCaller?: number;
  /** Minimum interval in milliseconds between re-executions of a stream. Defaults to 250. */
  readonly minIntervalMs?: number;
  /** Maximum lifetime in seconds of one SSE stream before asking the client to reconnect. Defaults to 300. */
  readonly maxLifetimeSeconds?: number;
  /**
   * Runs the operation again on the clock (#1053), for a read whose answer
   * changes with time and no write ("gone quiet for two minutes"): a stream
   * whose last run is this many seconds old runs once more. Such a run is a
   * run like any other: it checks the caller again and sends nothing when
   * the answer did not change. A whole number of seconds, at least 1, no
   * shorter than `minIntervalMs` and shorter than `maxLifetimeSeconds`.
   * Unset, a stream runs only when a watched table changes.
   */
  readonly rerunIntervalSeconds?: number;
  /** Optional MCP Events (`io.modelcontextprotocol/events`, SEP-3415) projection for delta subscriptions. */
  readonly mcpEvent?: SubscribableMCPEventConfig;
};

/**
 * Serves a GET read operation as a Server-Sent Events stream when the caller
 * sends `Accept: text/event-stream` (#696), while keeping standard JSON
 * responses unchanged. The server re-runs the operation as the authenticated
 * caller whenever a watched table notifies of a matching change and pushes a
 * new `data` event only when the serialized result changed.
 */
export function subscribable(_options?: SubscribableOptions): MethodDecorator {
  return noopMethodDecorator;
}

/**
 * A batch of an operation that writes one row (#819): `true` for at most
 * 100 rows a request, or `{ max }`, from 1 to 1000.
 */
export type BatchOption = true | { readonly max?: number };

/** The routes a table operation adds beside its own, and which rows a list holds. */
export type TableOperationRoutes = {
  /**
   * On an update, a delete or a restore: a second route, `POST <collection>/batch-<operation>`,
   * that runs it for each id of `{ ids, input, onError? }` in one
   * transaction (#819).
   */
  readonly batch?: BatchOption;
  /**
   * On a list: a second route, `GET <list>/export-<rows>`, that streams
   * every row the list holds under its filter, order and guards, one JSON
   * value a line (#820).
   */
  readonly export?: true;
  /**
   * On a list of a table with `deletedAt`: the list is of the soft-deleted
   * rows alone, the last deleted first unless the request sorts them (#1360).
   */
  readonly deleted?: true;
};

/**
 * A table operation's options: its row rule (D108) and/or member-list
 * mutation target (#814).
 */
export type TableOperationRule =
  | {
      /**
       * The row's members that name who may reach it, each as a view names
       * it: an own field that holds a subject (`string`, `Identity.UUID` or
       * `Identity.UserID`), a to-one relation's key (`assigneeId`) or
       * `createdBy`. The caller reaches a row one of them holds its subject
       * in. A create sets each but `createdBy` to the caller, and its body may
       * not carry one.
       */
      readonly by: readonly string[];
      /** The permission whose holder reaches every row, as an operation without `by` does. */
      readonly overridePermission?: string;
      readonly member?: never;
      readonly of?: never;
      readonly max?: never;
    }
  | {
      /** The ID-list column on the table to add to (`PUT`) or remove from (`DELETE`) (#814). */
      readonly member: string;
      /** `"caller"` operates on the authenticated caller's subject instead of a `{member}` path parameter. */
      readonly of?: "caller";
      /** Maximum list length enforced on `PUT` (add); defaults to 500. Refused on `DELETE`. */
      readonly max?: number;
      readonly by?: never;
      readonly overridePermission?: never;
    }
  | {
      /** The ID-list column on the table to add to (`PUT`) or remove from (`DELETE`) (#814). */
      readonly member: string;
      /** `"caller"` operates on the authenticated caller's subject instead of a `{member}` path parameter. */
      readonly of?: "caller";
      /** Maximum list length enforced on `PUT` (add); defaults to 500. Refused on `DELETE`. */
      readonly max?: number;
      /**
       * The row's members that name who may reach it, each as a view names
       * it (D108).
       */
      readonly by: readonly string[];
      /** The permission whose holder reaches every row, as an operation without `by` does. */
      readonly overridePermission?: string;
    };

/**
 * The build writes the operation's handler (D106): the method's views are
 * `@source` views of one table of the API's database, and the generated
 * server reads or writes that table through the database's repositories,
 * so the implementation has no method for it. The HTTP method and the
 * shape say what it does: a GET whose path holds the table's key reads a
 * row, a GET whose result is a list pages the rows (it needs @paginated),
 * a POST with one body argument creates a row, a PATCH with the key and
 * one body argument updates one, a DELETE with the key deletes one, a POST
 * whose path holds the key and ends in `/restore` brings a soft-deleted one
 * back, with the members its body sets when it takes one (#1360), and a PUT
 * or DELETE with `{ member }` adds to or removes from an ID-list column
 * (#814). Nothing is served that a view does not list. A caller the
 * route's guards admit reaches every row, unless the decorator names a row
 * rule (D108): `by` lists the row's members that name who may reach it,
 * and the operation then reads, lists, updates, deletes, restores, adds or
 * removes only on the rows one of them names the caller in, a row it does not
 * being the 404 of one that is not there, and a create sets each of them
 * but `createdBy` to the caller. `batch: true` on an update, a delete
 * or a restore adds a route that runs it for a list of ids (#819), and
 * `export: true` on a list one that streams every row (#820). A list with
 * `deleted: true` is the table's trash: its soft-deleted rows. Take the decorator off and the
 * operation is one you implement, with the same route and types.
 *
 * ```ts
 * @rest(HttpMethod.PATCH, "issues/{id}")
 * @requirePermission(["issues.write"])
 * @tableOperation()
 * updateIssue(id: Identity.UUID, input: UpdateIssueInput): IssueView {
 *   throw new Error("schema declaration only");
 * }
 *
 * // The caller's own notifications: the rows whose user is the caller.
 * @rest(HttpMethod.GET, "me/notifications")
 * @paginated()
 * @tableOperation({ by: ["userId"] })
 * listMyNotifications(): NotificationView[] {
 *   throw new Error("schema declaration only");
 * }
 *
 * // Close up to 200 issues in one request: POST issues/batch-close-issue.
 * @rest(HttpMethod.PATCH, "issues/{id}/closed")
 * @tableOperation({ batch: { max: 200 } })
 * closeIssue(id: Identity.UUID, input: CloseIssueInput): IssueView {
 *   throw new Error("schema declaration only");
 * }
 *
 * // The deleted issues, and one of them live again.
 * @rest(HttpMethod.GET, "trash/issues")
 * @paginated()
 * @tableOperation({ deleted: true })
 * listDeletedIssues(): IssueView[] {
 *   throw new Error("schema declaration only");
 * }
 *
 * @rest(HttpMethod.POST, "issues/{id}/restore")
 * @tableOperation()
 * restoreIssue(id: Identity.UUID): IssueView {
 *   throw new Error("schema declaration only");
 * }
 *
 * // Self-subscribe to an issue's watchers list (#814).
 * @rest(HttpMethod.PUT, "issues/{id}/watch")
 * @tableOperation({ member: "watchers", of: "caller" })
 * watchIssue(id: Identity.UUID): IssueView {
 *   throw new Error("schema declaration only");
 * }
 * ```
 */
export function tableOperation(_options?: (TableOperationRule & TableOperationRoutes) | TableOperationRoutes): MethodDecorator {
  return noopMethodDecorator;
}

/**
 * Only a listed service may call. With a user clause (@auth, an
 * Authenticated set, @requirePermission, @requireOwnership), it must forward
 * an end user who meets it; without one, no end user is looked at. On a
 * class, every operation without its own clause that is not @publicRoute.
 */
export function requireService(_cfg?: ServiceCallersConfig): ClassDecorator & MethodDecorator {
  return noopClassOrMethodDecorator;
}

/**
 * Beside the operation's user clause, which it needs: an end user who meets
 * the clause, or a listed service with no end user, which then stands in
 * for the user. On a class, every operation without its own clause that is
 * not @publicRoute.
 */
export function allowService(_cfg?: ServiceCallersConfig): ClassDecorator & MethodDecorator {
  return noopClassOrMethodDecorator;
}

/** Bounds a route's requests per minute; on a class, each route of the set's. */
export function rateLimit(_cfg: RateLimitConfig): ClassDecorator & MethodDecorator {
  return noopClassOrMethodDecorator;
}

/**
 * Makes a repeated call answer what the first one answered (D140): a
 * caller sends an Idempotency-Key header, and the server keeps the key
 * with the answer, in the table the API's database declares with
 * `export abstract class IdempotencyKey implements IdempotencyKeys {}`. On
 * a POST, PUT, PATCH or DELETE operation that answers the JSON envelope.
 */
export function idempotent(_cfg?: IdempotentConfig): MethodDecorator {
  return noopClassOrMethodDecorator;
}

/** Bounds the size of a route's request body; on a class, each route of the set's. */
export function bodyLimit(_cfg: BodyLimitConfig): ClassDecorator & MethodDecorator {
  return noopClassOrMethodDecorator;
}

/**
 * Bounds how long a route's request may take; on a class, each route of the
 * set's. The generated SDKs wait as long: an attempt of a call may take five
 * seconds more than this, and 30 seconds at least.
 */
export function timeout(_cfg: TimeoutConfig): ClassDecorator & MethodDecorator {
  return noopClassOrMethodDecorator;
}

/** The class is a view of a table: its fields are checked against the table's. */
export function source(_target: unknown): ClassDecorator {
  return noopClassDecorator;
}

/**
 * The routes @userSessions adds. `path` prefixes them, "auth" by default.
 * `login`, true by default, adds login, logout and changePassword; false
 * leaves me and capabilities, for an API whose users sign in through
 * another API of the same authDb. `passwords`, true by default, says
 * whether the API takes passwords; false is for a project that signs
 * people in itself, at Google or Okta for one, and starts their session
 * with the identity service's issueSession. The API then has no login,
 * register or changePassword, @userAdministration has no setUserPassword
 * and its createUser takes no password, and the identity runtime checks
 * and stores none. logout, me, capabilities, listSessions, revokeSession
 * and the routes of `apiKeys`, `oauth` and `emailConfirmation` stay.
 * `register`, false by default, adds
 * register, which anyone may call, and needs the login; the
 * RegistrationConfig members shape it. `apiKeys`, false by default, adds
 * createApiKey, listApiKeys and revokeApiKey (D114), with which a user
 * signed in with a session makes, lists and revokes API keys: named,
 * long-lived tokens a program calls as them with. It needs the login.
 * `oauth` (#695) makes the API its own OAuth 2.1 authorization server, so
 * Claude's connectors, and any client that speaks the protocol, sign a
 * person in with the API's logins and hold a grant that narrows their
 * permissions as an API key does. It needs the login and an API that
 * serves MCP (outputs.api.mcp), in TypeScript for now.
 * `emailConfirmation` (#815) adds sendEmailConfirmation and confirmEmail,
 * with which a user signed in with a session has a six-digit code sent to
 * the email address that is their login, through the environment's email
 * channel, and confirms it, so the notifier may mail them. `true` writes
 * the login's channel identity unverified until then; `"trusted"` writes
 * it entered, for a deployment whose administrator creates the users or
 * whose sign-in is another system's. It needs the login, an email login,
 * and a @channelIdentities table in the authDb.
 */
export type UserSessionsConfig =
  | {
      readonly path?: string;
      readonly login?: true;
      readonly passwords?: boolean;
      readonly register?: false;
      readonly apiKeys?: boolean;
      readonly oauth?: boolean | OAuthConfig;
      readonly emailConfirmation?: boolean | 'trusted';
    }
  | ({
      readonly path?: string;
      readonly login?: true;
      readonly passwords?: true;
      readonly register: true;
      readonly apiKeys?: boolean;
      readonly oauth?: boolean | OAuthConfig;
      readonly emailConfirmation?: boolean | 'trusted';
    } & RegistrationConfig)
  | {
      readonly path?: string;
      readonly login: false;
      readonly passwords?: true;
      readonly register?: false;
    };

/**
 * How register admits a user (D81).
 *
 * - `registration`: "open", the default, signs the user in. "approval"
 *   creates them pending: register answers 202 with no session, and login
 *   refuses them with 403 pending_approval until an administrator calls
 *   approveUser.
 * - `defaultRoles`: the roles each new user holds, by name, each created
 *   with no permissions when no role has the name. Under approval they
 *   take effect at approval.
 * - `firstUser`: the registration that finds no role grant, as `identity
 *   bootstrap` would, makes the database's first administrator, active
 *   even under approval, holding `role`, created with `permissions` when
 *   no role has the name, beside the default roles. Two at once make one.
 *
 * defaultRoles and firstUser need a UserRole table in the authDb.
 */
export type RegistrationConfig = {
  readonly registration?: 'open' | 'approval';
  readonly defaultRoles?: readonly string[];
  readonly firstUser?: { readonly role: string; readonly permissions: readonly string[] };
};

/**
 * @userSessions' `oauth` (#695); `oauth: true` is every default.
 *
 * - `accessTokenTtlSeconds`: how long an access token lasts; 3600 (1 h).
 * - `refreshTokenTtlSeconds`: how long a refresh token lasts, renewed on
 *   each rotation; 2592000 (30 d). Longer than an access token's.
 * - `grantMaxTtlSeconds`: the longest a grant lasts, however often its
 *   refresh token rotates; 31536000 (365 d). At least a refresh token's.
 * - `clients`: whether a client may name itself by a Client ID Metadata
 *   Document's URL (`metadataDocuments`) and register through Dynamic
 *   Client Registration (`registration`); both by default, and not both
 *   off.
 * - `consentPath`: the project's own consent page, a path from the site's
 *   origin or a URL, which takes `?request=<id>` and drives the consent
 *   routes; the runtime's page by default.
 * - `signInPath`: with `passwords: false`, the path on the API's own
 *   origin that signs a person in, such as "/auth/start". The runtime's
 *   consent page sends a browser with no session there with
 *   `?return_to=<path>`, the page's own path, to go back to once the
 *   session cookie is set. Without it the page asks the person to sign in
 *   and open the link again. It takes no `consentPath`.
 */
export type OAuthConfig = {
  readonly accessTokenTtlSeconds?: number;
  readonly refreshTokenTtlSeconds?: number;
  readonly grantMaxTtlSeconds?: number;
  readonly clients?: { readonly metadataDocuments?: boolean; readonly registration?: boolean };
  readonly consentPath?: string;
  readonly signInPath?: string;
};

/**
 * Review policy for role edits and role grants (#625): updateRole and
 * grantRole open a pending proposal instead of mutating immediately, and a
 * different caller holding `permission` approves or denies it through the
 * role-proposal routes.
 */
export type RoleReviewConfig = {
  readonly permission: string;
};

/**
 * Configuration for `@userAdministration`: `path` prefixes its routes
 * ("auth/admin" when absent). `apiKeys`, false by default, adds
 * listUserApiKeys and revokeUserApiKey (D114), to list and revoke
 * any user's API keys. `oauth`, false by default, adds listUserOAuthGrants
 * and revokeUserOAuthGrant (#695), the same for a user's OAuth grants.
 * `review`, unset by default, requires a reviewer holding `review.permission`
 * to approve updateRole and grantRole proposals (#625), matching the authDb's
 * UserRole trait review config.
 */
export type UserAdministrationConfig = {
  readonly path?: string;
  readonly apiKeys?: boolean;
  readonly oauth?: boolean;
  readonly review?: RoleReviewConfig;
};

/**
 * The user model's session routes, on a class with no methods:
 * superschematic adds login, logout, me, capabilities and changePassword
 * under the path, register with `register: true`, the API key routes
 * with `apiKeys: true`, and the OAuth consent and connected-app routes
 * with `oauth`. With `passwords: false` it adds no route that takes a
 * password. The identity runtime
 * serves them, so the implementation has no method for them. The API's
 * authDb must name a DB schema with a User table, and an API takes one
 * such class. The class takes no Authenticated or Encrypted base and no
 * service clause: each route's rule is the model's.
 */
export function userSessions(_cfg?: UserSessionsConfig): ClassDecorator {
  return noopClassDecorator;
}

/**
 * The user model's administration routes, on a class with no methods:
 * superschematic adds the routes that create, list, disable and enable
 * users and set a password; list, create, update and delete roles; and
 * grant and revoke them. Beside `@userSessions({ passwords: false })` none
 * takes or sets a password. Each needs a permission under the naming key
 * identity_permission_prefix: identity.users.read or .users.write,
 * identity.roles.read or .roles.write. The identity runtime serves them,
 * so the implementation has no method for them. The API's authDb must name
 * a DB schema with a User and a UserRole table, and an API takes one such
 * class, which takes no Authenticated or Encrypted base and no service
 * clause.
 */
export function userAdministration(_cfg?: UserAdministrationConfig): ClassDecorator {
  return noopClassDecorator;
}

/**
 * MCP override for one behavior operation in `@behaviorOperations`.
 * A hidden entry names why it is hidden; a visible entry may unhide an
 * operation from a hidden set or behavior (`hidden: false`) and/or override
 * its invocation policy.
 */
export type BehaviorOperationMCP =
  | {
      readonly hidden: true;
      /** Why the operation is not an MCP tool. */
      readonly reason: string;
    }
  | {
      readonly hidden?: false;
      /** Invocation policy for this operation ("auto" or "ask"). */
      readonly invocationPolicy?: MCPInvocationPolicy;
    };

/**
 * MCP override for one behavior use in `@behaviorOperations` (keyed by the
 * use's member name, such as `"comments"`, `"recurrence"`, or `"status"`).
 */
export type BehaviorOperationsBehaviorMCP =
  | {
      readonly hidden: true;
      /** Why the behavior's operations are not MCP tools. */
      readonly reason: string;
    }
  | {
      readonly hidden?: false;
      /** Invocation policy for every visible operation of this behavior. */
      readonly invocationPolicy?: MCPInvocationPolicy;
      /** Invocation policy for visible write operations of this behavior. */
      readonly writeInvocationPolicy?: MCPInvocationPolicy;
    };

/**
 * MCP visibility and invocation policy overrides for a `@behaviorOperations`
 * set. More specific entries replace less specific ones (`operations` >
 * `behaviors` > set level), so a set or behavior can be hidden while
 * selectively exposing individual operations (`hidden: false`).
 */
export type BehaviorOperationsMCP = (
  | {
      readonly hidden: true;
      /** Why the set's operations are not MCP tools. */
      readonly reason: string;
    }
  | {
      readonly hidden?: false;
      /** Invocation policy for every visible operation of the set. */
      readonly invocationPolicy?: MCPInvocationPolicy;
      /** Invocation policy for visible write operations of the set. */
      readonly writeInvocationPolicy?: MCPInvocationPolicy;
    }
) & {
  /** Per-behavior overrides, keyed by the use's member name (e.g. `"comments"`, `"status"`). */
  readonly behaviors?: Readonly<Record<string, BehaviorOperationsBehaviorMCP>>;
  /** Per-operation overrides, keyed by `"<use>.<operation>"` (e.g. `"comments.list"`) or expanded name (`"commentsList"`). */
  readonly operations?: Readonly<Record<string, BehaviorOperationMCP>>;
};

/** Options for `@behaviorOperations(Table, options)`. */
export type BehaviorOperationsOptions = {
  /** MCP visibility and invocation policy overrides for the set's generated tools. */
  readonly mcp?: BehaviorOperationsMCP;
  /**
   * The operations that also take a batch of rows (#819), keyed by
   * `"<use>.<operation>"` (`"status.transition"`) or expanded name
   * (`"statusTransition"`): each gains a route,
   * `POST <table>/<use>/batch-<operation>`, that runs it for each id of
   * `{ ids, input, onError? }` in one transaction.
   */
  readonly batch?: Readonly<Record<string, BatchOption>>;
};

/**
 * Serves the operations of a table's behaviors (D103), on a class with no
 * members: superschematic adds, for each field of the table whose type is a
 * behavior and each operation that behavior declares, a route
 * (POST /api/<table>/{<key>}/<field>/<operation>), an SDK method
 * (sdk.<namespace>.<field>.<operation>) and an MCP tool
 * (<table>_<field>_<operation>), each run through the behaviors' core by the
 * generated server, so the implementation has no method for them. The table
 * is a class of the API's database, its authDb or its one DB dependency,
 * imported from that service's package, and an API serves a table from one
 * such class. The class's @auth, @requirePermission and @publicRoute, its
 * service clause, rate limit, body limit and timeout apply to every route it
 * serves; a permission the behavior's config names (a Workflow transition's)
 * is the core's to check. Optional `options.mcp` controls MCP visibility and
 * invocation policy at the set, behavior, or operation level, and
 * `options.batch` names the operations that also take a batch of rows
 * (#819). Name the class
 * <Table>Actions to put the SDK methods under the table's name.
 *
 * ```ts
 * @behaviorOperations(Order, {
 *   mcp: { writeInvocationPolicy: "ask" }
 * })
 * @requirePermission(["orders.write"])
 * export abstract class OrderActions {}
 * ```
 */
export function behaviorOperations(
  _table: abstract new (...args: never[]) => unknown,
  _options?: BehaviorOperationsOptions
): ClassDecorator {
  return noopClassDecorator;
}

/** The operations a @graphOperations set serves (D138), each a route under the graph's root. */
export type GraphOperationName =
  | "branch"
  | "save"
  | "arrange"
  | "commit"
  | "seal"
  | "merge"
  | "rebase"
  | "revert"
  | "discard"
  | "ref"
  | "history"
  | "compose"
  | "release"
  | "released"
  | "materialize"
  | "diff"
  | "entityHistory";

/** The options of a @graphOperations set (D138). */
export type GraphOperationsOptions = {
  /** The operations the set serves; every one unless set. */
  readonly operations?: readonly GraphOperationName[];
  /**
   * The permissions an operation needs, by operation: a caller holding one
   * of them is admitted. They replace the class's @requirePermission for
   * that operation.
   */
  readonly permissions?: Readonly<Partial<Record<GraphOperationName, readonly string[]>>>;
  /**
   * The members of a change set's ref that name who may write it:
   * `["createdBy"]` keeps save, arrange, commit, seal, rebase, revert and
   * discard to the caller who branched it, and a merge into a change set
   * too; a merge into a primary line is not held. Another caller's change
   * set is the 404 of one that is not there.
   */
  readonly by?: readonly "createdBy"[];
  /** The permission whose holder `by` does not hold back. */
  readonly overridePermission?: string;
};

/**
 * Serves a version graph's operations (D138), on a class with no members:
 * superschematic adds a route for each operation of the graph the root
 * declares with @versionGraph, under the root's plural and its key
 * (POST /api/recipes/{id}/refs, PUT /api/recipes/{id}/refs/{ref}/edits and
 * the rest), an SDK method and an MCP tool each, with generated input and
 * result types, each run through the graph's generated facade by the
 * generated server, so the implementation has no method for them. The root
 * is a class of the API's database, imported from that service's package,
 * and an API serves a root from one such class. The class's @auth,
 * @requirePermission and @publicRoute, its service clause, rate limit,
 * body limit and timeout apply to every route it serves. The actor of
 * every write is the caller's subject.
 *
 * ```ts
 * @graphOperations(Recipe, {
 *   permissions: { release: ["recipes.release"] },
 *   by: ["createdBy"],
 *   overridePermission: "recipes.admin"
 * })
 * @requirePermission(["recipes.write"])
 * export abstract class RecipeOperations {}
 * ```
 */
export function graphOperations(
  _root: abstract new (...args: never[]) => unknown,
  _options?: GraphOperationsOptions
): ClassDecorator {
  return noopClassDecorator;
}

/** The operations a @rowFeatureOperations set serves (#723), each a route under the table's row. */
export type RowFeatureOperationName =
  | "references"
  | "addReference"
  | "removeReference"
  | "backlinks"
  | "attachments"
  | "beginUpload"
  | "completeUpload"
  | "download"
  | "captionAttachment"
  | "fileAttachment"
  | "removeAttachment"
  | "mentions"
  | "access";

/** The options of a @rowFeatureOperations set (#723). */
export type RowFeatureOperationsOptions = {
  /** The operations the set serves; every one the table offers unless set. */
  readonly operations?: readonly RowFeatureOperationName[];
  /**
   * The permissions an operation needs, by operation: a caller holding one
   * of them is admitted. They replace the class's @requirePermission for
   * that operation.
   */
  readonly permissions?: Readonly<Partial<Record<RowFeatureOperationName, readonly string[]>>>;
  /**
   * The Bucket service that holds the files, by its name: one of the API's
   * buckets. The API's one bucket unless set; required when it lists
   * several and the set serves a file's upload or download.
   */
  readonly bucket?: string;
};

/**
 * Serves a table's references and files (D154, #723), on a class with no
 * members: superschematic adds a route for each operation the table offers,
 * under the table and its key (GET /api/issue/{id}/references, POST
 * /api/issue/{id}/references, GET /api/issue/{id}/backlinks, POST
 * /api/issue/{id}/files, POST /api/issue/{id}/files/{file}/complete and the
 * rest), an SDK method each, and an MCP tool for the reads and for adding a
 * reference, with generated input and result types, each run through the
 * database's references and attachments by the generated server as the
 * request's caller, so every read keeps to the rows the caller may read and
 * the implementation has no method for them. A @references table offers its
 * references, one a reference may point at its backlinks, and an
 * @attachments table its files, which a browser uploads straight to the
 * bucket through a URL the begin signs; a @mentions table lists the people
 * its documents mention, to whoever may edit the row (#1348); and a table
 * whose @audience has levels answers what the caller may do with the row, GET
 * /api/issue/{id}/access, to whoever reads it (#1400). The table is a class of
 * the API's database, imported from that service's package, and an API serves
 * a table from one such class. The class's @auth, @requirePermission and
 * @publicRoute, its service clause, rate limit, body limit and timeout apply
 * to every route it serves.
 *
 * ```ts
 * @rowFeatureOperations(Issue, { permissions: { beginUpload: ["issues.upload"] } })
 * @requirePermission(["issues.read"])
 * export abstract class IssueLinks {}
 * ```
 */
export function rowFeatureOperations(
  _table: abstract new (...args: never[]) => unknown,
  _options?: RowFeatureOperationsOptions
): ClassDecorator {
  return noopClassDecorator;
}

/** The options of a @triageOperations set (#746). */
export type TriageOperationsOptions = {
  /**
   * The API's type the settle's party refers to (D61), a class one of the
   * API's operations lists: a UI offers those rows to pick the party from.
   * Unset, the party is its key.
   */
  readonly refersTo?: abstract new (...args: never[]) => unknown;
};

/**
 * Serves the inbound path's triage (D157, #746), on a class with no
 * members: superschematic adds the routes a staff member settles held
 * messages through, GET /api/triage (the messages held in triage, newest
 * first, a page at a time, those of one channel when asked), GET
 * /api/triage/{message} (one message: its sender, channel, body and files),
 * POST /api/triage/{message}/settle (settles it onto a row of the party
 * table, its sender's address entered by hand or verified by a code) and
 * POST /api/triage/{message}/dismiss (closes its triage), an SDK method
 * each and an MCP tool for the two reads, with generated input and result
 * types, each run through the database's inbound path by the generated
 * TypeScript server as the request's caller, so the implementation has no
 * method for them. The party table is a @party class of the API's
 * database, imported from that service's package; the database declares
 * the @conversations tables. Every route needs the class's
 * @requirePermission, parties.triage when it names none, and its @auth,
 * service clause, rate limit, body limit and timeout apply to each.
 *
 * ```ts
 * @triageOperations(Contact, { refersTo: ContactView })
 * @requirePermission(["parties.triage"])
 * export abstract class Triage {}
 * ```
 */
export function triageOperations(
  _party: abstract new (...args: never[]) => unknown,
  _options?: TriageOperationsOptions
): ClassDecorator {
  return noopClassDecorator;
}

/** The options of an @accessGrantsOperations set (#735). */
export type AccessGrantsOperationsOptions = {
  /**
   * The permission whose holder lists every active grant (a grant of a
   * permission that covers it does too); access.admin unless set.
   */
  readonly permission?: string;
};

/**
 * Lists the grants active now (D156, #735), on a class with no members:
 * superschematic adds GET /api/grants/active, whose query's holder,
 * targetType and targetId keep the grants whose members hold them, an SDK
 * method and an MCP tool, active_grants, with a generated AccessGrant
 * type that holds no token's hash, each run by the generated TypeScript,
 * Go and Rust servers over the API's database's @accessGrants table, so
 * the implementation has no method for it. Who may list: a caller who
 * holds the permission lists every active grant; the owner of the row
 * targetType and targetId name (its @audience owner, else its createdBy)
 * lists the grants on it; and a holder lists its own, with holder its own
 * id. Any other request is refused 403. The class's @requirePermission,
 * service clause, rate limit and timeout apply to the route too.
 *
 * ```ts
 * @accessGrantsOperations({ permission: "access.admin" })
 * export abstract class Grants {}
 * ```
 */
export function accessGrantsOperations(_options?: AccessGrantsOperationsOptions): ClassDecorator {
  return noopClassDecorator;
}

/** The options of a @shareLinkOperations and an @invitationOperations set (#1360). */
export type ShareOperationsOptions = {
  /** The one segment the set's routes are under below the row's, in kebab case: links or invitations unless set. */
  readonly path?: string;
};

/**
 * Serves the share links of a table's rows (#1360), on a class with no
 * members. superschematic adds create (POST /api/page/{id}/links), which
 * answers the link and, once, its token; list (GET), an MCP tool too; revoke
 * (POST /api/page/{id}/links/{link}/revoke); accept (POST
 * /api/page/links/accept), with which a signed-in person who holds a link
 * joins the row's list; and opened (GET /api/page/links/opened), which
 * answers the row the request's link opens, and at which level, to whoever
 * sends it (#1401). The first three are for whoever may change whom the
 * row is shared with: its owner, or an editor with the @audience's
 * sharePermission. The table is one of the API's database whose @audience has
 * links. The class needs @auth or @requirePermission; its service clause,
 * rate limit and timeout apply to every route.
 *
 * ```ts
 * @shareLinkOperations(Page)
 * @auth
 * export abstract class PageLinks {}
 * ```
 */
export function shareLinkOperations(
  _table: abstract new (...args: never[]) => unknown,
  _options?: ShareOperationsOptions
): ClassDecorator {
  return noopClassDecorator;
}

/**
 * Serves the invitations to a table's rows (#1360), on a class with no
 * members. superschematic adds invite (POST /api/page/{id}/invitations),
 * which never says whether the address has an account; list (GET), an MCP
 * tool too; and revoke (POST
 * /api/page/{id}/invitations/{invitation}/revoke), each for whoever may
 * change whom the row is shared with. The table is one of the API's database
 * whose @audience has levels and links, or levels and public when its rows
 * inherit no audience: on any other, a guest invited to a row for everyone
 * would see nothing. The database has an @invitations class. The class needs
 * @auth or @requirePermission.
 *
 * ```ts
 * @invitationOperations(Page)
 * @auth
 * export abstract class PageInvitations {}
 * ```
 */
export function invitationOperations(
  _table: abstract new (...args: never[]) => unknown,
  _options?: ShareOperationsOptions
): ClassDecorator {
  return noopClassDecorator;
}

/**
 * Lets a request that carries a share link and no other credential reach a
 * hand-written operation (#1360), which otherwise answers it 401. The
 * caller's kind is then link, it holds no permission, and the repositories
 * give it the rows the link opens and no others. Generated reads of a table
 * whose @audience has links need no mark, nor does posting or reacting to a
 * comment where the link's level admits it. What goes by who wrote it, such
 * as editing a comment, stays closed: everyone who holds a link is one
 * caller. Refused beside @publicRoute, @requirePermission and
 * @requireService.
 */
export function linkAccess(): MethodDecorator {
  return noopMethodDecorator;
}

/**
 * Serves the operator and owner routes of an @erasureRoot table (#926), on a
 * class with no members: submit, status, inventory, approve, abort, and drain
 * under /api/erasure/<root_snake>. The class's @requirePermission, service
 * clause, rate limit, and timeout apply to every route.
 *
 * ```ts
 * @erasureOperations(Workspace)
 * @requirePermission(["erasure.admin"])
 * export abstract class WorkspaceErasure {}
 * ```
 */
export function erasureOperations(_root: abstract new (...args: never[]) => unknown): ClassDecorator {
  return noopClassDecorator;
}

/** The options of a @webhookEndpointOperations set (#821). */
export type WebhookEndpointOperationsOptions = {
  /**
   * The permission whose holder lists every endpoint of the tenant, reads one and its delivery log, and disables
   * or deletes it. Without it, an endpoint is its owner's alone.
   */
  readonly managePermission?: string;
};

/**
 * Serves webhook endpoints over REST (#821), on a class with no members:
 * another system registers a URL for one of the API's events and gets a
 * signed POST each time it happens. superschematic adds listWebhookEvents
 * (GET /api/webhook-events) and, under /api/webhook-endpoints, the routes
 * that create, list, read, update and delete an endpoint, rotate its secret,
 * enable, disable and test it, and list, read and send again its deliveries.
 * An endpoint is the caller's who registered it, and receives what that
 * caller may read. The table is the class of the API's database marked
 * @mcpEvents("subscriptions", { endpoints: true }), and the events are the
 * API's @mcpEvent operations whose modes list "webhook". The class's
 * @requirePermission, service clause, rate limit and timeout apply to every
 * route; with no permission, any signed-in caller may use them.
 *
 * ```ts
 * @webhookEndpointOperations(McpEventSubscription, { managePermission: "webhooks.manage" })
 * @requirePermission(["webhooks.use"])
 * export abstract class Webhooks {}
 * ```
 */
export function webhookEndpointOperations(
  _table: abstract new (...args: never[]) => unknown,
  _options?: WebhookEndpointOperationsOptions
): ClassDecorator {
  return noopClassDecorator;
}

/**
 * Where a parameter of an event sink's target takes its value from (#1096):
 * the row's key, when the command that emitted the event ran in epoch
 * milliseconds, the event's id, which is the same on every delivery, or one
 * field of the kind's payload by name. A source is one of these strings and
 * nothing else: no path, expression or function.
 */
export type EventSinkSource = "event.key" | "event.at" | "event.id" | `payload.${string}`;

/** A value an event sink's target takes that the schema writes. */
export type EventSinkConstant = string | number | boolean;

/** What every event sink names: the event it takes and the mapping to its target. */
type EventSinkBase = {
  /** The use that emits the event: the behavior's name for one the table implements ("Schedules"), the field's for one on a field. */
  readonly use: string;
  /** The event's kind in the behavior's declaration ("run"). */
  readonly kind: string;
  /** Each parameter of the target and its source in the event. */
  readonly map?: Readonly<Record<string, EventSinkSource>>;
  /** Each parameter of the target the schema gives a value: a string, a number or a boolean. */
  readonly constants?: Readonly<Record<string, EventSinkConstant>>;
};

/**
 * An event sink that runs an operation of the schema (#1096): one a
 * @behaviorOperations set serves and that writes, named by its set and its
 * name joined by a dot ("ProblemActions.statusTransition"). The worker runs
 * it as itself, holding the permissions @behaviorWorker lists, in the
 * transaction that completes the event.
 */
export type OperationEventSink = EventSinkBase & {
  readonly operation: `${string}.${string}`;
  readonly host?: never;
  readonly payload?: never;
};

/**
 * An event sink that hands the event to a sink the host registers by name
 * (#1096), with a payload of a type the schema declares. The host is called
 * before the event is marked complete, at least once, with the event's id
 * to tell a repeat by.
 */
export type HostEventSink = EventSinkBase & {
  readonly host: string;
  /** The class of what the host sink is handed, a type of the schema. */
  readonly payload: abstract new (...args: never[]) => unknown;
  readonly operation?: never;
};

/** An event sink of a behavior worker (#1096): data alone, checked when the schema loads. */
export type EventSink = OperationEventSink | HostEventSink;

/** The options of a behavior worker (D103). */
export type BehaviorWorkerOptions = {
  /** How many messages of each of the table's behavior queues an instance handles at a time; one unless set. An environment's settings change it. */
  readonly concurrency?: number;
  /** How long a stopping worker lets its running handlers finish before it gives their messages back, a duration of whole seconds; eight seconds unless set. */
  readonly grace?: string;
  /** The permissions the worker's commands hold, which the core checks a move's permission against (a Workflow transition's that a Timers deadline's then makes); none unless set. */
  readonly permissions?: readonly string[];
  /**
   * Binds events the table's behaviors emit to targets the schema names
   * (#1096), with no handler of the project's: each an operation of the
   * schema or a named host sink. An event with no sink is handed to its
   * method of the API's Workers, as before.
   */
  readonly sinks?: readonly EventSink[];
};

/**
 * Runs a table's behaviors' timed work (D103) on a class with no members:
 * its deadlines, each claimed from the table's deadline queue as it falls
 * due and run through the behaviors' core in one transaction with the
 * message's completion, as the worker (subject <API>/<class>, holding the
 * permissions set here). The class is a worker of the API, a deployable of
 * kind worker named after the API and the class, as @worker's is; its
 * handler is generated, so the API's Workers and its implementation have no
 * method for it. The table is a class of the API's database, its authDb or
 * its one DB dependency, imported from that service's package, and one
 * class runs a table.
 *
 * ```ts
 * @behaviorWorker(Ticket, { concurrency: 2 })
 * export abstract class TicketTimers {}
 * ```
 *
 * A table whose behaviors emit events hands each to a method of the API's
 * Workers, unless sinks binds its kind to an operation of the schema or to
 * a named host sink (#1096):
 *
 * ```ts
 * @behaviorWorker(Problem, {
 *   permissions: ["problems.schedule"],
 *   sinks: [
 *     { use: "Schedules", kind: "run", operation: "ProblemActions.statusTransition", map: { id: "event.key" }, constants: { to: "working" } },
 *     { use: "Schedules", kind: "run", host: "wake", payload: ProblemWoke, map: { problem: "event.key", schedule: "payload.name" } },
 *   ],
 * })
 * export abstract class ProblemWakeUps {}
 * ```
 */
export function behaviorWorker(_table: abstract new (...args: never[]) => unknown, _options?: BehaviorWorkerOptions): ClassDecorator {
  return noopClassDecorator;
}

/** The options of a job: when it runs, and how long and how often it tries. */
export type JobOptions = {
  /**
   * A five-field cron: minute, hour, day of the month, month and day of the
   * week (`"*\/15 * * * *"`). Without one the job runs only on demand. An
   * environment's settings change it or turn it off.
   */
  readonly schedule?: string;
  /** The IANA time zone the schedule is read in (`"Europe/Paris"`); UTC unless set. */
  readonly timeZone?: string;
  /** Bounds one run, a duration of whole seconds (`"90s"`, `"10m"`, `"1h30m"`); ten minutes unless set. */
  readonly timeout?: string;
  /** How many times a failed run is run again; none unless set. */
  readonly retries?: number;
};

/**
 * Declares a job of the API service: a run to completion that does the
 * API's background work with the API's Deps (docs/stack-model.md, section
 * 8.7). The class's name is the job's, and the class holds nothing:
 *
 * ```ts
 * @job({ schedule: "*\/15 * * * *", timeout: "10m" })
 * export abstract class ExpireCarts {}
 * ```
 */
export function job(_options?: JobOptions): ClassDecorator {
  return noopClassDecorator;
}

/** The options of a worker: the queue it handles, and how. */
export type WorkerOptions = {
  /** The `@queue` class whose messages the worker handles, imported from the API's database. */
  readonly queue: abstract new (...args: never[]) => unknown;
  /** How many messages an instance handles at a time; one unless set. An environment's settings change it. */
  readonly concurrency?: number;
  /** How long a stopping worker lets its running handlers finish before it gives their messages back, a duration of whole seconds; eight seconds unless set. */
  readonly grace?: string;
  /**
   * When true, the generated worker entrypoints (`main.ts` and Cloudflare `drain.ts`)
   * build the API's in-process router and wire `deps.agents.attachMcp(mcpBridge(router, ...))`,
   * matching `fetch.ts` and server `main.ts` so worker handlers can call `deps.agents.userMcpTools(...)`.
   */
  readonly mcp?: boolean;
};

/**
 * Declares a worker of the API service: a deployable that claims the
 * messages of a queue of the API's database and handles each with the API's
 * Deps (docs/stack-model.md, section 8.8). The class's name is the
 * worker's, and the class holds nothing:
 *
 * ```ts
 * @worker({ queue: OrderPlaced, concurrency: 4 })
 * export abstract class FulfilOrders {}
 * ```
 */
export function worker(_options: WorkerOptions): ClassDecorator {
  return noopClassDecorator;
}

/** The options of a deriver: the tables or the engine types whose Derived fields it fills, and how. */
export type DeriverOptions = {
  /** The names of the types of the API's database whose Derived fields the deriver fills, tables that implement Derived or engine types that compose it, one kind per deriver; every type of it that composes Derived unless set. An API imports no engine type, so it names them. */
  readonly schemas?: readonly string[];
  /** How many answers an instance runs at a time; four unless set. An environment's settings change it. */
  readonly concurrency?: number;
  /** How many stale fields a pull asks for, 1 to 100; fifty unless set. */
  readonly batchSize?: number;
};

/**
 * Declares a deriver of the API service: a deployable that fills the
 * Derived fields of types of the API's database, its tables that implement
 * Derived or its engine types (D74, D146). It pulls the stale fields, calls
 * the project's generated Derivers for each, which asks a model, and
 * settles the answers. The class's name is the deriver's, and the class
 * holds nothing:
 *
 * ```ts
 * @deriver({ schemas: ["Ticket"], concurrency: 4 })
 * export abstract class TriageTickets {}
 * ```
 */
export function deriver(_options?: DeriverOptions): ClassDecorator {
  return noopClassDecorator;
}

/** The options of an app: the extensions its build needs, and the path that says it is ready. */
export type AppOptions = {
  /** The names of the superschematic extensions the app's build needs (`["topcoat"]`). A binary that does not link one refuses to build the app, and resolves and plans the stack as usual. */
  readonly extensions?: readonly string[];
  /** The path the app's program answers with 200 once it is ready to take traffic, and with another status until then (`"/readyz"`): an absolute path with no query. `stack dev` waits for a GET of it to answer 200, and Cloud Run's startup probe asks it. Without it the app is ready once its port accepts a connection. */
  readonly readiness?: string;
  /** Whether the app serves HTTP traffic (default `true`). Set `false` for non-HTTP companion daemons or controllers (such as a Kubernetes controller) that deploy without a Service or HTTP probes. */
  readonly http?: boolean;
  /** Whether the app calls its own API's server over HTTP (default `false`), as a front door that serves a site and passes `/api` on does. The stack then gives the app an edge to that server, with a service credential of the app's own, so the API need not be exposed, and the app's parts hold the server's endpoint as `api` (`API` in Go). */
  readonly callsApi?: boolean;
};

/**
 * Declares an app of the API service: the project's own HTTP program over
 * the API's Deps, implementations, identity and engine, which the stack
 * runs as a deployable of its own where the API's servers run (D78). The
 * program is a package the project writes in the API's language, Go,
 * TypeScript or Rust, exporting `serve` (`Serve` in Go), which takes the
 * app's parts. The class's name is the app's, and the class holds nothing:
 *
 * ```ts
 * @app({ extensions: ["topcoat"], readiness: "/readyz" })
 * export abstract class Backoffice {}
 * ```
 */
export function app(_options?: AppOptions): ClassDecorator {
  return noopClassDecorator;
}

/** A column of a table as an importer names it: a field, or a to-one relation's key (`teamId`). */
export type ImporterField<Table> = (keyof Table & string) | `${keyof Table & string}Id`;

/** Options for `@importer<Table>(options)` (#820). */
export type ImporterOptions<Table> = {
  /** What says which row a line is of: a unique field of the table, or the fields of one of its unique sets. */
  readonly key: ImporterField<Table> | readonly ImporterField<Table>[];
  /** What a file may set, the key's fields among them. */
  readonly fields: readonly ImporterField<Table>[];
  /** Where the routes are, below `/api`. The default is the table's name and `-imports`: `contact-imports`. */
  readonly path?: string;
  /** The Bucket service the file is kept in until its lines are settled. The default is the API's one. */
  readonly bucket?: string;
  /** The largest file, in bytes. The default is 100 MiB. */
  readonly maxBytes?: number;
  /** The most lines a file holds. The default is 100000. */
  readonly maxLines?: number;
  /** The longest line, in bytes. The default is 1 MiB, and the most 8 MiB. */
  readonly maxLineBytes?: number;
  /** How long an import and its results are kept after it ends, a duration such as `"720h"`, the default. */
  readonly retention?: string;
  /** The permission whose holder reads and cancels every import. Without one, only the person who started it does. */
  readonly readPermission?: string;
  /** The row rule of a row that exists, as `@tableOperation`'s: a line changes only the rows one of these names the importing person in. */
  readonly by?: readonly string[];
  /** The permission whose holder `by` does not hold back. */
  readonly overridePermission?: string;
};

/**
 * Imports rows of a table from a file (#820), on a class with no members. A
 * person sends CSV or NDJSON to `POST <path>`, and a `@worker` of the
 * database's `@imports("work")` queue creates or updates a row for each
 * line, as that person and through the table's own path, and keeps what came
 * of it.
 *
 * ```ts
 * @importer<Contact>({ key: "handle", fields: ["handle", "name"] })
 * @requirePermission(["contacts.write"])
 * export abstract class ContactImports {}
 * ```
 */
export function importer<Table>(_options: ImporterOptions<Table>): ClassDecorator {
  return noopClassDecorator;
}

/** Options for `@moderationOperations(Table, options)` (#931). */
export type ModerationOperationsOptions = {
  /** Additional permission whose holder may restrict peer moderators or owners. Overrides the table's Moderation ownerPermission when set. */
  readonly ownerPermission?: string;
};

/**
 * Serves the moderation routes for a reportable table implementing `Moderation`
 * (#931), on a class with no members:
 * - `POST /api/<table>/{id}/report` (any authenticated reader of the row)
 * - `GET /api/moderation/queue` (requires `moderatorPermission`)
 * - `POST /api/moderation/act` (requires `moderatorPermission`; `escalate` also checks `escalatePermission`)
 *
 * ```ts
 * @moderationOperations(Post)
 * @auth
 * export abstract class PostModeration {}
 * ```
 */
export function moderationOperations(
  _table: abstract new (...args: never[]) => unknown,
  _options?: ModerationOperationsOptions
): ClassDecorator {
  return noopClassDecorator;
}

/** A field of a `@source` view with no column behind it, which the implementation fills in. */
export const virtual: PropertyDecorator = noopPropertyDecorator;
/**
 * A field of a `@source` view that carries the plaintext of its table's
 * `Encrypted<T>` field (D85). A view leaves such a field out unless it says
 * so: whatever the view holds, a response sends.
 */
export function decrypted(target: object, propertyKey: string | symbol): void;
/**
 * Reveal is its own permission (D156): a caller without `permission` gets
 * the field masked, and each value a generated operation opens is recorded
 * in the access log.
 */
export function decrypted(options: { readonly permission: string }): PropertyDecorator;
export function decrypted(_target: object, _propertyKey?: string | symbol): void | PropertyDecorator {
  if (_propertyKey === undefined) return noopPropertyDecorator;
}
/**
 * A field of a `@source` view that holds a value a behavior of its table
 * computes at a read (#812): `"<use>.<field>"`, the use's member (its
 * field, or the behavior's storage key for a behavior the table
 * implements) and the behavior's field. No column holds it: a generated
 * read and list fill it from the use's view, read through the behaviors'
 * core as the caller, so a count leaves out the rows the caller may not
 * read. It takes no filter and no sort.
 *
 * ```ts
 * @source(Project)
 * export abstract class ProjectView {
 *   id: Identity.UUID;
 *   @computed("rollups.values") progress: Generic.JSON;
 * }
 * ```
 */
export function computed(_path: string): PropertyDecorator {
  return noopPropertyDecorator;
}
/** A UI schema renderer hides the field. */
export const uiHidden: PropertyDecorator = noopPropertyDecorator;
/**
 * Each router gates the route and hands it to a handler the implementation
 * writes: TypeScript's from `manualRoutes`, Go's from `Config.ManualRoutes`,
 * Rust's from `build_router_with_manual_routes`.
 */
export const manualRouteRegistration: MethodDecorator = noopMethodDecorator;
