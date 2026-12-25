import type { PermissionMatcher, Principal } from './auth.js';
import type { ParamSpec } from './params.js';
import type { RequestBinding } from './request-binding.js';
import type { ServiceCaller } from './serviceauth.js';
import type { OperationIdempotency } from './idempotency.js';
import type { OperationSubscribable } from './subscribe.js';

/*
The operation table the generated router carries. One OperationSpec per @rest
operation: the schema is the source of every field here, and the adapter reads
nothing else about an operation.
*/

export interface OperationAuth {
  /** @publicRoute: intentionally unauthenticated. */
  readonly public: boolean;
  /** @auth, @requirePermission or @requireOwnership: a principal is required (401 otherwise). */
  readonly required: boolean;
  /** @requirePermission: the principal must cover one of these (403 otherwise). */
  readonly permissions: readonly string[];
  /** The build opened the operation to a share link with no other credential (#1360); any other answers one 401. A public one is open to it anyway. */
  readonly links?: boolean;
}

/**
 * @requireService or @allowService (D37): which services may call. The
 * service step applies it before the end-user step; see authorizeService.
 */
export interface OperationServiceCallers {
  /**
   * require: only a listed service, then the user clause when there is one.
   * allow: a listed service stands in for the end user and skips the user
   * clause; any other request goes through the user clause.
   */
  readonly mode: 'require' | 'allow';
  /** The API services whose servers are listed; empty lists every caller the server's service config knows. */
  readonly from: readonly string[];
}

/** Expected JSON value kind of a declared field for untagged union matching. */
export type InputValueKind = 'string' | 'number' | 'integer' | 'boolean' | 'array' | 'object' | 'null' | 'any';

/**
 * How a nested field's value is walked when stripping undeclared keys from a
 * @webhook input (D87): a reference to a named object type or union in the
 * shape table, optionally wrapped in map and/or list levels, or a sibling-
 * discriminated variant (Variant<By, Arms>, D149).
 */
export type InputFieldShape =
  | { readonly ref: string; readonly depth?: number; readonly map?: boolean }
  | { readonly union: string; readonly depth?: number; readonly map?: boolean }
  | { readonly variant: Readonly<Record<string, string>>; readonly by: string; readonly defaultBy?: string };

/**
 * One object type in a @webhook input's recursive field-shape table (D87):
 * its declared wire keys, whether it is closed (@strictJSON or
 * @denyUnknownFields), and the nested fields whose values are walked too.
 */
export interface InputObjectShape {
  /** Every declared wire key of the object type. */
  readonly keys: readonly string[];
  /**
   * Closed contract:
   * - 'strict': @strictJSON (keep unknown keys intact so the validator refuses them).
   * - 'deny' or true: @denyUnknownFields (reject unknown keys directly).
   * Absent or false means open: drop any key not in keys.
   */
  readonly closed?: boolean | 'strict' | 'deny';
  /** Nested fields that hold object types, lists/maps of objects, unions, or variants. */
  readonly fields?: Readonly<Record<string, InputFieldShape>>;
  /** Required wire keys for untagged union member selection. */
  readonly required?: readonly string[];
  /** Expected JSON kinds of declared fields for untagged union member selection. */
  readonly kinds?: Readonly<Record<string, InputValueKind>>;
  /** Allowed serialized values of single enum fields for untagged union member selection. */
  readonly enums?: Readonly<Record<string, readonly string[]>>;
}

/** One union member in an InputUnionShape. */
export interface InputUnionMemberShape {
  readonly type: string;
  readonly tag?: string;
  readonly tags?: readonly (readonly [string, string])[];
}

/** One union in a @webhook input's recursive field-shape table (D87). */
export interface InputUnionShape {
  readonly discriminator?: string;
  readonly members: readonly InputUnionMemberShape[];
}

/**
 * Recursive field-shape specification for stripping undeclared keys from a
 * @webhook input before its generated parser validates and converts it (D87).
 * Using flat name-keyed tables handles cyclic type graphs cleanly.
 */
export interface InputShapeSpec {
  readonly root: string;
  readonly types: Readonly<Record<string, InputObjectShape>>;
  readonly unions?: Readonly<Record<string, InputUnionShape>>;
}

function isPlainObject(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === 'object' && !Array.isArray(value);
}

function joinFieldPath(parent: string, child: string): string {
  return parent === '' ? child : `${parent}.${child}`;
}

function matchesJsonKind(kind: InputValueKind, value: unknown): boolean {
  switch (kind) {
    case 'string':
      return typeof value === 'string';
    case 'number':
      return typeof value === 'number' && Number.isFinite(value);
    case 'integer':
      return typeof value === 'number' && Number.isInteger(value);
    case 'boolean':
      return typeof value === 'boolean';
    case 'array':
      return Array.isArray(value);
    case 'object':
      return isPlainObject(value);
    case 'null':
      return value === null;
    case 'any':
      return true;
  }
}

function unionTagsAllow(tags: readonly (readonly [string, string])[] | undefined, payload: Record<string, unknown>): boolean {
  if (!tags || tags.length === 0) return true;
  return tags.every(([field, expected]) => !Object.prototype.hasOwnProperty.call(payload, field) || payload[field] === expected);
}

function matchesFieldLevels(
  field: Exclude<InputFieldShape, { readonly variant: Readonly<Record<string, string>> }>,
  value: unknown,
  depth: number,
  spec: InputShapeSpec,
  checkUnknown: boolean,
  active: WeakSet<object>
): boolean {
  if (depth > 0) {
    if (!Array.isArray(value)) return false;
    if (active.has(value)) return true;
    active.add(value);
    try {
      return value.every(item => item !== null && item !== undefined && matchesFieldLevels(field, item, depth - 1, spec, checkUnknown, active));
    } finally {
      active.delete(value);
    }
  }
  if ('ref' in field) {
    if (!isPlainObject(value)) return false;
    const nested = spec.types[field.ref];
    return matchesObjectShape(field.ref, value, spec, checkUnknown || Boolean(nested?.closed), active);
  }
  if (!isPlainObject(value)) return false;
  return matchesUnionShape(field.union, value, spec, active);
}

function matchesFieldShape(
  field: InputFieldShape,
  value: unknown,
  spec: InputShapeSpec,
  checkUnknown: boolean,
  active: WeakSet<object>
): boolean {
  if ('variant' in field) {
    return isPlainObject(value);
  }
  if (field.map) {
    if (!isPlainObject(value)) return false;
    if (active.has(value)) return true;
    active.add(value);
    try {
      return Object.values(value).every(
        entry => entry !== null && entry !== undefined && matchesFieldLevels(field, entry, field.depth ?? 0, spec, checkUnknown, active)
      );
    } finally {
      active.delete(value);
    }
  }
  return matchesFieldLevels(field, value, field.depth ?? 0, spec, checkUnknown, active);
}

function matchesUnionShape(unionName: string, payload: Record<string, unknown>, spec: InputShapeSpec, active: WeakSet<object>): boolean {
  const union = spec.unions?.[unionName];
  if (!union) return true;
  if (union.discriminator !== undefined) {
    const tag = payload[union.discriminator];
    if (typeof tag !== 'string') return false;
    const member = union.members.find(m => m.tag === tag);
    if (!member) return false;
    return matchesObjectShape(member.type, payload, spec, Boolean(spec.types[member.type]?.closed), active);
  }
  for (const member of union.members) {
    if (unionTagsAllow(member.tags, payload) && matchesObjectShape(member.type, payload, spec, true, active)) {
      return true;
    }
  }
  for (const member of union.members) {
    if (spec.types[member.type]?.closed) continue;
    if (unionTagsAllow(member.tags, payload) && matchesObjectShape(member.type, payload, spec, false, active)) {
      return true;
    }
  }
  return false;
}

function matchesObjectShape(
  typeName: string,
  payload: Record<string, unknown>,
  spec: InputShapeSpec,
  checkUnknown: boolean,
  active: WeakSet<object>
): boolean {
  const shape = spec.types[typeName];
  if (!shape) return true;
  if (active.has(payload)) return true;
  active.add(payload);
  try {
    if (checkUnknown) {
      const known = new Set(shape.keys);
      for (const key of Object.keys(payload)) {
        if (!known.has(key)) return false;
      }
    }
    if (shape.required) {
      for (const req of shape.required) {
        const has = Object.prototype.hasOwnProperty.call(payload, req);
        const val = payload[req];
        if (shape.kinds?.[req] === 'null') {
          if (!has || val !== null) return false;
        } else if (!has || val === null || val === undefined) {
          return false;
        }
      }
    }
    if (shape.kinds) {
      for (const [key, kind] of Object.entries(shape.kinds)) {
        if (!Object.prototype.hasOwnProperty.call(payload, key)) continue;
        const val = payload[key];
        if (kind === 'null') {
          if (val !== null) return false;
          continue;
        }
        if (val === null || val === undefined) continue;
        if (!matchesJsonKind(kind, val)) return false;
      }
    }
    if (shape.enums) {
      for (const [key, allowed] of Object.entries(shape.enums)) {
        if (!Object.prototype.hasOwnProperty.call(payload, key)) continue;
        const val = payload[key];
        if (val === null || val === undefined) continue;
        if (typeof val !== 'string' || !allowed.includes(val)) return false;
      }
    }
    if (shape.fields) {
      for (const [key, nested] of Object.entries(shape.fields)) {
        if (!Object.prototype.hasOwnProperty.call(payload, key)) continue;
        const val = payload[key];
        if (val === null || val === undefined) continue;
        if (!matchesFieldShape(nested, val, spec, checkUnknown, active)) return false;
      }
    }
    return true;
  } finally {
    active.delete(payload);
  }
}

function stripUnion(value: unknown, unionName: string, spec: InputShapeSpec, path: string, active: WeakSet<object>): unknown {
  if (!isPlainObject(value)) return value;
  const union = spec.unions?.[unionName];
  if (!union) return value;
  if (union.discriminator !== undefined) {
    const tag = value[union.discriminator];
    if (typeof tag !== 'string') return value;
    const member = union.members.find(m => m.tag === tag);
    if (!member) return value;
    return stripObject(value, member.type, spec, path, active);
  }
  for (const member of union.members) {
    if (unionTagsAllow(member.tags, value) && matchesObjectShape(member.type, value, spec, true, new WeakSet())) {
      return stripObject(value, member.type, spec, path, active);
    }
  }
  for (const member of union.members) {
    if (spec.types[member.type]?.closed) continue;
    if (unionTagsAllow(member.tags, value) && matchesObjectShape(member.type, value, spec, false, new WeakSet())) {
      return stripObject(value, member.type, spec, path, active);
    }
  }
  for (const member of union.members) {
    if (!spec.types[member.type]?.closed) continue;
    if (unionTagsAllow(member.tags, value) && matchesObjectShape(member.type, value, spec, false, new WeakSet())) {
      return stripObject(value, member.type, spec, path, active);
    }
  }
  return value;
}

function stripLevels(
  value: unknown,
  field: Exclude<InputFieldShape, { readonly variant: Readonly<Record<string, string>> }>,
  depth: number,
  spec: InputShapeSpec,
  path: string,
  active: WeakSet<object>
): unknown {
  if (value === null || value === undefined) return value;
  if (depth > 0) {
    if (!Array.isArray(value)) return value;
    if (active.has(value)) return value;
    active.add(value);
    try {
      return value.map((item, index) => stripLevels(item, field, depth - 1, spec, `${path}[${index}]`, active));
    } finally {
      active.delete(value);
    }
  }
  if ('ref' in field) {
    return stripObject(value, field.ref, spec, path, active);
  }
  return stripUnion(value, field.union, spec, path, active);
}

function stripField(
  value: unknown,
  field: Exclude<InputFieldShape, { readonly variant: Readonly<Record<string, string>> }>,
  spec: InputShapeSpec,
  path: string,
  active: WeakSet<object>
): unknown {
  if (value === null || value === undefined) return value;
  if (field.map) {
    if (!isPlainObject(value)) return value;
    if (active.has(value)) return value;
    active.add(value);
    try {
      const out: Record<string, unknown> = {};
      for (const [key, entry] of Object.entries(value)) {
        out[key] = stripLevels(entry, field, field.depth ?? 0, spec, joinFieldPath(path, key), active);
      }
      return out;
    } finally {
      active.delete(value);
    }
  }
  return stripLevels(value, field, field.depth ?? 0, spec, path, active);
}

function stripObjectField(
  owner: Record<string, unknown>,
  ownerShape: InputObjectShape,
  fieldVal: unknown,
  fieldShape: InputFieldShape,
  spec: InputShapeSpec,
  childPath: string,
  active: WeakSet<object>
): unknown {
  if ('variant' in fieldShape) {
    const hasBy = Object.prototype.hasOwnProperty.call(owner, fieldShape.by);
    const rawBy = hasBy ? owner[fieldShape.by] : undefined;
    let by: string | undefined = typeof rawBy === 'string' ? rawBy : undefined;
    if (by === undefined && fieldShape.defaultBy !== undefined && (!hasBy || (rawBy === null && ownerShape.closed !== 'strict'))) {
      by = fieldShape.defaultBy;
    }
    const armType = by !== undefined ? fieldShape.variant[by] : undefined;
    return armType !== undefined ? stripObject(fieldVal, armType, spec, childPath, active) : fieldVal;
  }
  return stripField(fieldVal, fieldShape, spec, childPath, active);
}

function stripObject(value: unknown, typeName: string, spec: InputShapeSpec, path: string, active: WeakSet<object>): unknown {
  if (!isPlainObject(value)) return value;
  const shape = spec.types[typeName];
  if (!shape) return value;
  if (active.has(value)) return value;
  active.add(value);
  try {
    if (shape.closed) {
      const known = new Set(shape.keys);
      const unknownKeys = Object.keys(value).filter(key => !known.has(key));
      if (unknownKeys.length > 0) {
        if (shape.closed === 'strict') {
          // @strictJSON: leave unknown keys intact so the generated validator refuses them.
          return value;
        }
        // @denyUnknownFields: reject unknown keys directly.
        const paths = unknownKeys.map(key => joinFieldPath(path, key));
        const errors: Record<string, Array<{ validator: string; message: string }>> = {};
        for (const p of paths) {
          errors[p] = [{ validator: 'unknown', message: 'unknown field' }];
        }
        throw Object.assign(new Error(`unknown fields: ${paths.join(', ')}`), {
          reason: `unknown fields: ${paths.join(', ')}`,
          errors,
        });
      }
      if (!shape.fields) return value;
      const kept: Record<string, unknown> = { ...value };
      for (const [key, fieldShape] of Object.entries(shape.fields)) {
        if (Object.prototype.hasOwnProperty.call(value, key)) {
          kept[key] = stripObjectField(value, shape, value[key], fieldShape, spec, joinFieldPath(path, key), active);
        }
      }
      return kept;
    }

    const kept: Record<string, unknown> = {};
    for (const key of shape.keys) {
      if (!Object.prototype.hasOwnProperty.call(value, key)) continue;
      const fieldVal = value[key];
      const fieldShape = shape.fields?.[key];
      kept[key] = fieldShape ? stripObjectField(value, shape, fieldVal, fieldShape, spec, joinFieldPath(path, key), active) : fieldVal;
    }
    return kept;
  } finally {
    active.delete(value);
  }
}

/**
 * A copy of value, a JSON object, with only the keys declared lists, which
 * a router hands an input's parser when the input accepts the keys its type
 * does not declare (D87): a @webhook's. Accepts either a flat list of
 * top-level keys (backwards compatible) or a recursive InputShapeSpec that
 * strips open nested objects, arrays, arrays of arrays, maps, unions, and
 * variants while stopping at closed nested types (@strictJSON or
 * @denyUnknownFields). Any non-object value is returned as-is, which the
 * parser then refuses.
 */
export function declaredKeysOnly(value: unknown, declared: readonly string[] | InputShapeSpec): unknown {
  if (Array.isArray(declared)) {
    if (!isPlainObject(value)) return value;
    const kept: Record<string, unknown> = {};
    for (const key of declared) {
      if (Object.prototype.hasOwnProperty.call(value, key)) kept[key] = value[key];
    }
    return kept;
  }
  return stripObject(value, (declared as InputShapeSpec).root, declared as InputShapeSpec, '', new WeakSet());
}

export interface OperationInput {
  /** The generated strict parser of the input type (parse<Input>FromJSON). */
  readonly parse: (value: unknown) => unknown;
  readonly required: boolean;
  /**
   * The input type's wire-to-runtime conversion alone (parse<Input>FromJSON),
   * for an input with file parts (D81): the router validates the JSON
   * fields with parse, sets aside the errors at the file fields, which the
   * JSON never holds, and converts with this.
   */
  readonly fromJSON?: (value: unknown) => unknown;
}

/**
 * A file part of a multipart input (D81): a FileUpload field of the input
 * type, or one of a file-upload scalar, sent as a part named as the field.
 */
export interface OperationUpload {
  /** The part's name, the input type's field. */
  readonly name: string;
  readonly required: boolean;
  /** The largest file the part may hold, in bytes. */
  readonly maxBytes: number;
  /** The media types the part's Content-Type may name, without parameters; empty admits any. */
  readonly contentTypes: readonly string[];
  /** The extensions the part's filename may end in, with the dot, matched without case; empty admits any. */
  readonly extensions: readonly string[];
}

/** A FileDownload result (D81, D141): the file the route answers in place of the envelope. */
export interface OperationDownload {
  /** The Content-Type the route answers with. */
  readonly contentType: string;
  /** The media types the implementation may name in contentType's place (D141). */
  readonly contentTypes?: readonly string[];
  /** The filename Content-Disposition offers when the implementation names none. */
  readonly filename?: string;
  /** Content-Disposition's type (D141); attachment when absent. */
  readonly disposition?: 'attachment' | 'inline';
  /** The answer's Cache-Control, sent as written (D141); no-store when absent. */
  readonly cacheControl?: string;
  /**
   * true adds Content-Security-Policy: sandbox and
   * Cross-Origin-Resource-Policy: same-origin (D141); a list adds its
   * tokens to the policy. The other directives of a policy the
   * implementation names follow the sandbox (sandboxedPolicy).
   */
  readonly sandbox?: boolean | readonly string[];
}

export interface OperationSpec {
  /** Operation name as declared in the schema (camelCase). */
  readonly name: string;
  /** Kebab-case namespace derived from the operation class name. */
  readonly namespace: string;
  readonly method: 'GET' | 'POST' | 'PUT' | 'PATCH' | 'DELETE';
  /** Full route path with `{param}` placeholders, `/api/...` like the Go and Rust routers. */
  readonly path: string;
  readonly pathParams: readonly ParamSpec[];
  readonly queryParams: readonly ParamSpec[];
  /** Undecorated scalar arguments of a non-GET operation, read from the JSON body object. */
  readonly bodyParams: readonly ParamSpec[];
  readonly input?: OperationInput;
  /**
   * The input's file parts (D81): the body is multipart/form-data, its
   * `data` part the input's other fields as JSON, or JSON alone with no
   * file. Absent for an operation whose input holds no file.
   */
  readonly uploads?: readonly OperationUpload[];
  /** The result is a file (D81): the adapter answers its bytes, not the envelope. */
  readonly download?: OperationDownload;
  /** The result is a list of lists (T[][]): the adapter sends a nullish outer or inner list as []. */
  readonly outputIsArrayOfArrays?: boolean;
  readonly auth: OperationAuth;
  /** @requireService or @allowService; absent when the operation has neither. */
  readonly service?: OperationServiceCallers;
  /** @bodyLimit in bytes; the adapter's default applies when absent. */
  readonly bodyLimitBytes?: number;
  /** @rateLimit: requests per minute per client (the Go runtime's per-route, per-IP limiter); 429 past it. */
  readonly rateLimitPerMinute?: number;
  /**
   * What @rateLimit counts per: absent for the client, 'principal' for the
   * caller the permission gate admits (D131), counted in
   * RouterRuntimeOptions.principalRateLimitStore under `<METHOD> <path>`.
   */
  readonly rateLimitKey?: 'principal';
  /**
   * @idempotent (D140): a request that sends Idempotency-Key runs once per
   * key, and a repeat is answered what the first request was, from
   * RouterRuntimeOptions.idempotencyStore. Absent for an operation that is
   * not @idempotent.
   */
  readonly idempotent?: OperationIdempotency;
  /** @timeout: seconds the operation may take before the adapter answers 504 (the Go runtime's Timeout middleware). */
  readonly timeoutSeconds?: number;
  /** @hmacVerified: the provider whose webhook verifier checks the request before every other step. */
  readonly webhookProvider?: string;
  /** @manualRouteRegistration: the service supplies the handler through the router options. */
  readonly manual: boolean;
  /** @subscribable (#696): SSE subscription metadata for live read streams. */
  readonly subscribable?: OperationSubscribable;
}

/** What an implementation learns about the request beside its decoded arguments. */
export interface RequestContext {
  readonly requestId: string;
  readonly operation: OperationSpec;
  readonly method: string;
  /** The request URL's path as received (the route pattern is operation.path). */
  readonly path: string;
  readonly headers: Headers;
  readonly raw: Request;
  /** Bearer token extracted by hono/bearer-auth; absent when the request carried none. The adapter sets it before the permission gate. */
  bearerToken?: string;
  /** Aborts when the caller goes away, or when the operation's @timeout elapses. */
  readonly signal: AbortSignal;
  /** The transport's peer address; absent when the runtime reports none. The default @rateLimit key. */
  readonly remoteAddress?: string;
  /**
   * The client IP as a proxy reports it: X-Forwarded-For's first hop, X-Real-IP, then the peer address; absent when
   * unknown. The headers are the client's to write unless a proxy in front of the service sets them.
   */
  readonly clientIp?: string;
  /** Path captures by wire name, each percent-decoded once. */
  readonly pathParams: Readonly<Record<string, string>>;
  readonly query: URLSearchParams;
  /** The authenticated caller, null on public and unauthenticated routes. */
  principal: Principal | null;
  /**
   * The calling service, verified from Service-Authorization on any route
   * (D37); null when the request carried no service credential or the
   * router has no service authenticator.
   */
  serviceCaller: ServiceCaller | null;
  /** Custom permission matcher configured on the router, when any. */
  readonly permissionMatcher?: PermissionMatcher;
  /** Catalog of permissions named by the API's operations and behaviors, when any. */
  readonly behaviorPermissions?: readonly string[];
  /**
   * Headers the route adds to its answer, whatever it answers: the
   * envelope, a problem, a file or a manual route's response (#1051). It is
   * empty unless RouterRuntimeOptions.responseHeaders names some, and
   * whatever runs for the request may set more: the authenticator, the
   * implementation, onError.
   *
   * The answer's own headers win: one the answer carries is kept, so the
   * route's X-Request-Id, a file's nosniff and an OperationResult's headers
   * stand, and the headers that describe its body are never taken from
   * here: Content-Type, Content-Length, Content-Encoding and
   * Transfer-Encoding. Set-Cookie is added beside the answer's. A
   * sandboxed file answer keeps its sandbox and takes the other directives
   * of a Content-Security-Policy set here (sandboxedPolicy), unless the
   * file names a policy of its own.
   */
  readonly responseHeaders: Headers;
  /**
   * Registers background work that should outlive the HTTP response (for example,
   * Cloudflare Workers `ExecutionContext.waitUntil` for detached durable streams
   * on `@manualRouteRegistration` routes, #793). Absent when the host provides none.
   */
  readonly waitUntil?: (promise: Promise<unknown>) => void;
  /**
   * What the request runs with, on a router that binds each request
   * (RouterRuntimeOptions.bind, #1094): its implementations, its
   * repositories or a transaction over them, and its caller. The route
   * sets it once the binder resolves, before the service step and the
   * permission gate, and again before a subscription's caller is checked
   * anew. It is this request's alone. Absent on a router with no binder,
   * and until the binder has resolved.
   */
  binding?: RequestBinding;
}

/** What a ResponseHeaders names: headers by name, or none. */
export type NamedResponseHeaders = Headers | Readonly<Record<string, string>> | undefined | void;

/**
 * Names the headers a request's answer carries beside its own (#1051):
 * RouterRuntimeOptions.responseHeaders, and the responseHeaders of a
 * generated API's Implementations. The route calls it for each request
 * before every other step and sets what it returns on
 * ctx.responseHeaders.
 */
export type ResponseHeaders = (ctx: RequestContext) => NamedResponseHeaders | Promise<NamedResponseHeaders>;
