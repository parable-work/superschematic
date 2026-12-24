import type { Context, Env, Hono, MiddlewareHandler } from 'hono';
import { envelopeResponse, requestIdOf } from '../envelope.js';
import { honoPath, mountManualOperation, type RouterRuntimeOptions } from '../hono.js';
import type { OperationAuth, OperationSpec, RequestContext } from '../operation.js';
import { HttpProblem, badRequest, forbidden, internal, problemResponse } from '../problem.js';
import { clientIpOf } from '../ratelimit.js';
import { readCapped } from '../read-capped.js';
import { idKey } from '../uuid.js';
import { identityAuthenticator, identityPrincipalOf } from './authenticator.js';
import { hasNonIntegerLexeme, identityRateLimit } from './config.js';
import { corsAnswer, requestHost, type CorsAnswer } from './crossorigin.js';
import { bodyRefusal, crossOrigin, identityNotFound, unauthenticated } from './errors.js';
import type { ApproveOAuthRequestInput, DenyOAuthRequestInput, OAuthServer } from './oauth.js';
import { oauthBaseOf } from './oauth-hono.js';
import {
  PERMISSION_ROLES_READ,
  PERMISSION_ROLES_WRITE,
  PERMISSION_USERS_READ,
  PERMISSION_USERS_WRITE,
  type ChangePasswordInput,
  type ConfirmEmailInput,
  type CreateApiKeyInput,
  type CreateUserInput,
  type IdentityPrincipal,
  type IdentityService,
  type IssuedSession,
  type LoginInput,
  type RegisterInput,
  registerResultOf,
  type RoleInput,
  type SetPasswordInput,
} from './service.js';

/*
The user model's routes as Hono handlers (D50), one per operation of
ir/identity_routes.go, with the contract's JSON field names. A handler is
(c, ctx?): the generated router mounts each through mountManualOperation,
so the rate limit, the body limit, the service step and the auth gate run
first and ctx carries the principal identityAuthenticator established;
without one, the handler authenticates the request itself. A success is
the {data, meta} envelope with 200: logout, changePassword,
setUserPassword, deleteRole, revokeApiKey and revokeUserApiKey, which the
contract types as returning a boolean, answer data true. A refusal is the
problem document. A body is JSON of at most 64 KiB, its members exactly the
input's, each a string (permissions a list of strings, expiresInSeconds an
integer) or null for its zero value, as the Go runtime decodes it.

mountIdentityRoutes mounts them on a Hono app as the Go runtime's
Service.Routes lists them, for a server that does not go through the
generated router: a set has its API key routes (D114) only when the service
turns them on for it, while identityHandler has the handler of each
whatever the service's options, since a generated router mounts the
operations its schema declares one by one. mountIdentityOperations mounts
the same routes through the router runtime's pipeline, each with the
operation table entry identityOperationSpec writes from the contract's
rules, for a server whose router does not generate a table (the engine).
identityCors is the credentialed CORS middleware for the config's trusted
origins, and identityCorsRoutes the same answer scoped to an app's own
routes, for an app a server mounts beside others.
*/

/**
 * Who may call a route: anyone (public), any authenticated caller (caller),
 * or a caller holding an administration permission, one of the
 * PERMISSION_* names under the service's prefix. The API key operations of
 * the session set are a caller's at the gate; their handlers refuse one an
 * API key authenticated.
 */
export type IdentityRule =
  | 'public'
  | 'caller'
  | 'roleReview'
  | typeof PERMISSION_USERS_READ
  | typeof PERMISSION_USERS_WRITE
  | typeof PERMISSION_ROLES_READ
  | typeof PERMISSION_ROLES_WRITE;

/**
 * One of the user model's routes: its name, its set, its method, its path
 * under the set's path ({id}, {roleId} and {keyId} its parameters), its
 * rule and, for login, register, changePassword and createApiKey, its rate
 * limit.
 */
export interface IdentityOperation {
  readonly name: IdentityOperationName;
  /** @userAdministration's, under its path (auth/admin by default); otherwise @userSessions', under auth by default. */
  readonly administration: boolean;
  /**
   * True for an API key operation (D114), which its set has only when the
   * service turns them on for it (IdentityServiceOptions.apiKeys and
   * apiKeyAdministration).
   */
  readonly apiKeys?: boolean;
  /**
   * True for an OAuth operation (#695), which its set has only when the
   * service turns OAuth on for it (IdentityServiceOptions.oauth and
   * oauthAdministration).
   */
  readonly oauth?: boolean;
  /**
   * True for a reviewed role-proposal operation (#625), which the
   * administration set has only when IdentityServiceOptions.roleReview is set.
   */
  readonly roleReview?: boolean;
  /**
   * True for an email confirmation operation (#815), which the session set
   * has only when IdentityServiceOptions.emailConfirmation turns it on.
   */
  readonly emailConfirmation?: boolean;
  /** True for an operation that takes a password and does nothing without one, which a service without passwords does not serve (IdentityServiceOptions.passwords). */
  readonly password?: boolean;
  readonly method: 'GET' | 'POST' | 'PUT' | 'DELETE';
  readonly path: string;
  readonly rule: IdentityRule;
  /** The requests per minute the route allows per client; absent for a route the contract does not rate-limit. */
  readonly rateLimitPerMinute?: number;
}

export type IdentityOperationName =
  | 'login'
  | 'logout'
  | 'me'
  | 'capabilities'
  | 'changePassword'
  | 'listSessions'
  | 'revokeSession'
  | 'register'
  | 'createApiKey'
  | 'listApiKeys'
  | 'rotateApiKey'
  | 'revokeApiKey'
  | 'createUser'
  | 'listUsers'
  | 'getUser'
  | 'disableUser'
  | 'enableUser'
  | 'approveUser'
  | 'setUserPassword'
  | 'listRoles'
  | 'createRole'
  | 'updateRole'
  | 'deleteRole'
  | 'grantRole'
  | 'revokeRole'
  | 'listUserApiKeys'
  | 'revokeUserApiKey'
  | 'getOAuthRequest'
  | 'approveOAuthRequest'
  | 'denyOAuthRequest'
  | 'listOAuthGrants'
  | 'revokeOAuthGrant'
  | 'sendEmailConfirmation'
  | 'confirmEmail'
  | 'listUserOAuthGrants'
  | 'revokeUserOAuthGrant'
  | 'listRoleProposals'
  | 'approveRoleProposal'
  | 'denyRoleProposal';

/** The requests per minute login, register, changePassword and createApiKey allow per client, as ir/identity_routes.go states them. */
export const LOGIN_RATE_LIMIT = 10;
export const REGISTER_RATE_LIMIT = 5;
export const CHANGE_PASSWORD_RATE_LIMIT = 10;
export const CREATE_API_KEY_RATE_LIMIT = 10;
export const ROTATE_API_KEY_RATE_LIMIT = 10;
/** sendEmailConfirmation's and confirmEmail's (#815): login's. */
export const EMAIL_CONFIRMATION_RATE_LIMIT = LOGIN_RATE_LIMIT;

/**
 * Every route of the user model, in ir/identity_routes.go's order, each
 * set's API key operations after its others, with its rule and rate limit.
 */
export const identityOperations: readonly IdentityOperation[] = [
  { name: 'login', administration: false, password: true, method: 'POST', path: 'login', rule: 'public', rateLimitPerMinute: LOGIN_RATE_LIMIT },
  { name: 'logout', administration: false, method: 'POST', path: 'logout', rule: 'caller' },
  { name: 'me', administration: false, method: 'GET', path: 'me', rule: 'caller' },
  { name: 'capabilities', administration: false, method: 'GET', path: 'capabilities', rule: 'caller' },
  { name: 'changePassword', administration: false, password: true, method: 'POST', path: 'password', rule: 'caller', rateLimitPerMinute: CHANGE_PASSWORD_RATE_LIMIT },
  { name: 'listSessions', administration: false, method: 'GET', path: 'sessions', rule: 'caller' },
  { name: 'revokeSession', administration: false, method: 'DELETE', path: 'sessions/{id}', rule: 'caller' },
  { name: 'register', administration: false, password: true, method: 'POST', path: 'register', rule: 'public', rateLimitPerMinute: REGISTER_RATE_LIMIT },
  { name: 'createApiKey', administration: false, apiKeys: true, method: 'POST', path: 'keys', rule: 'caller', rateLimitPerMinute: CREATE_API_KEY_RATE_LIMIT },
  { name: 'listApiKeys', administration: false, apiKeys: true, method: 'GET', path: 'keys', rule: 'caller' },
  { name: 'rotateApiKey', administration: false, apiKeys: true, method: 'POST', path: 'keys/{id}/rotate', rule: 'caller', rateLimitPerMinute: ROTATE_API_KEY_RATE_LIMIT },
  { name: 'revokeApiKey', administration: false, apiKeys: true, method: 'DELETE', path: 'keys/{id}', rule: 'caller' },
  { name: 'createUser', administration: true, method: 'POST', path: 'users', rule: PERMISSION_USERS_WRITE },
  { name: 'listUsers', administration: true, method: 'GET', path: 'users', rule: PERMISSION_USERS_READ },
  { name: 'getUser', administration: true, method: 'GET', path: 'users/{id}', rule: PERMISSION_USERS_READ },
  { name: 'disableUser', administration: true, method: 'POST', path: 'users/{id}/disable', rule: PERMISSION_USERS_WRITE },
  { name: 'enableUser', administration: true, method: 'POST', path: 'users/{id}/enable', rule: PERMISSION_USERS_WRITE },
  { name: 'approveUser', administration: true, method: 'POST', path: 'users/{id}/approve', rule: PERMISSION_USERS_WRITE },
  { name: 'setUserPassword', administration: true, password: true, method: 'PUT', path: 'users/{id}/password', rule: PERMISSION_USERS_WRITE },
  { name: 'listRoles', administration: true, method: 'GET', path: 'roles', rule: PERMISSION_ROLES_READ },
  { name: 'createRole', administration: true, method: 'POST', path: 'roles', rule: PERMISSION_ROLES_WRITE },
  { name: 'updateRole', administration: true, method: 'PUT', path: 'roles/{id}', rule: PERMISSION_ROLES_WRITE },
  { name: 'deleteRole', administration: true, method: 'DELETE', path: 'roles/{id}', rule: PERMISSION_ROLES_WRITE },
  { name: 'grantRole', administration: true, method: 'PUT', path: 'users/{id}/roles/{roleId}', rule: PERMISSION_ROLES_WRITE },
  { name: 'revokeRole', administration: true, method: 'DELETE', path: 'users/{id}/roles/{roleId}', rule: PERMISSION_ROLES_WRITE },
  { name: 'listUserApiKeys', administration: true, apiKeys: true, method: 'GET', path: 'users/{id}/keys', rule: PERMISSION_USERS_READ },
  { name: 'revokeUserApiKey', administration: true, apiKeys: true, method: 'DELETE', path: 'users/{id}/keys/{keyId}', rule: PERMISSION_USERS_WRITE },
  { name: 'getOAuthRequest', administration: false, oauth: true, method: 'GET', path: 'oauth/requests/{id}', rule: 'caller' },
  { name: 'approveOAuthRequest', administration: false, oauth: true, method: 'POST', path: 'oauth/requests/{id}/approve', rule: 'caller' },
  { name: 'denyOAuthRequest', administration: false, oauth: true, method: 'POST', path: 'oauth/requests/{id}/deny', rule: 'caller' },
  { name: 'listOAuthGrants', administration: false, oauth: true, method: 'GET', path: 'oauth/grants', rule: 'caller' },
  { name: 'revokeOAuthGrant', administration: false, oauth: true, method: 'DELETE', path: 'oauth/grants/{id}', rule: 'caller' },
  {
    name: 'sendEmailConfirmation',
    administration: false,
    emailConfirmation: true,
    method: 'POST',
    path: 'email/code',
    rule: 'caller',
    rateLimitPerMinute: EMAIL_CONFIRMATION_RATE_LIMIT,
  },
  {
    name: 'confirmEmail',
    administration: false,
    emailConfirmation: true,
    method: 'POST',
    path: 'email/confirm',
    rule: 'caller',
    rateLimitPerMinute: EMAIL_CONFIRMATION_RATE_LIMIT,
  },
  { name: 'listUserOAuthGrants', administration: true, oauth: true, method: 'GET', path: 'users/{id}/oauth/grants', rule: PERMISSION_USERS_READ },
  { name: 'revokeUserOAuthGrant', administration: true, oauth: true, method: 'DELETE', path: 'users/{id}/oauth/grants/{grantId}', rule: PERMISSION_USERS_WRITE },
  { name: 'listRoleProposals', administration: true, roleReview: true, method: 'GET', path: 'role-proposals', rule: 'roleReview' },
  { name: 'approveRoleProposal', administration: true, roleReview: true, method: 'POST', path: 'role-proposals/{id}/approve', rule: 'roleReview' },
  { name: 'denyRoleProposal', administration: true, roleReview: true, method: 'POST', path: 'role-proposals/{id}/deny', rule: 'roleReview' },
];

/** The default route prefixes of the two sets. */
export const DEFAULT_USER_SESSIONS_PATH = 'auth';
export const DEFAULT_USER_ADMINISTRATION_PATH = 'auth/admin';

/** A handler of one identity route; ManualRouteHandler's shape, so mountManualOperation mounts it. */
export type IdentityHandler<E extends Env = Env> = ((c: Context<E>, ctx?: RequestContext) => Promise<Response>) & {
  /** Dry-run pre-check validating request body/params/query without mutating state (D98, #675). */
  readonly check?: (c: Context<E>, ctx: RequestContext) => Promise<void> | void;
  /**
   * The requests a minute the route runs with under the service's config,
   * given its own limit (#1039): identityRateLimit. mountManualOperation
   * asks it of a route that has a limit.
   */
  readonly rateLimitPerMinute?: (limitPerMinute: number) => number;
};

/** The cap on an identity route's JSON body. */
const MAX_BODY_BYTES = 64 * 1024;

// A member's kind: a string or a list of strings, whose zero values are ''
// and [], or an integer or a list of strings that is absent when the body
// leaves it out or gives null.
type FieldKind = 'string' | 'strings' | 'optionalInteger' | 'optionalStrings';

const LOGIN_FIELDS = { login: 'string', password: 'string', session: 'string' } as const;
const REGISTER_FIELDS = { login: 'string', name: 'string', password: 'string', session: 'string' } as const;
const CHANGE_PASSWORD_FIELDS = { current: 'string', password: 'string' } as const;
const CREATE_USER_FIELDS = { login: 'string', name: 'string', password: 'string' } as const;
/** createUser's on a service without passwords, whose CreateUserInput has none. */
const CREATE_USER_WITHOUT_PASSWORD_FIELDS = { login: 'string', name: 'string' } as const;
const SET_PASSWORD_FIELDS = { password: 'string' } as const;
const ROLE_FIELDS = { name: 'string', permissions: 'strings' } as const;
const CREATE_API_KEY_FIELDS = {
  name: 'string',
  expiresInSeconds: 'optionalInteger',
  permissions: 'optionalStrings',
  allowedOrigins: 'optionalStrings',
  allowedAddresses: 'optionalStrings',
} as const;
const APPROVE_OAUTH_FIELDS = { nonce: 'string', permissions: 'optionalStrings' } as const;
const DENY_OAUTH_FIELDS = { nonce: 'string' } as const;
const CONFIRM_EMAIL_FIELDS = { code: 'string' } as const;

/** The bound of the int64 Go reads an integer member into: a number at or past it is no member's value. */
const INT64_BOUND = 2 ** 63;

/** Reads the request's body, at most MAX_BODY_BYTES of it. */
async function readBody(request: Request): Promise<string> {
  const bytes = await readCapped(request.body, MAX_BODY_BYTES);
  if (!bytes) throw bodyRefusal('http: request body too large');
  return new TextDecoder().decode(bytes);
}

/**
 * Decodes a body as Go's json decoder fills the input's struct: an object
 * (null fills nothing), no unknown member, a string member a string, a
 * list member a list of strings, an integer member a number written
 * without a fraction or an exponent, null leaving a member's zero value,
 * which for an optional member is its absence.
 */
async function decodeBody<T>(request: Request, fields: Readonly<Record<string, FieldKind>>): Promise<T> {
  const text = await readBody(request);
  if (text.trim() === '') throw bodyRefusal('EOF');
  let value: unknown;
  try {
    value = JSON.parse(text);
  } catch (error) {
    throw bodyRefusal((error as Error).message);
  }
  const out: Record<string, string | string[] | number> = {};
  for (const [name, kind] of Object.entries(fields)) {
    if (kind === 'string') out[name] = '';
    else if (kind === 'strings') out[name] = [];
  }
  if (value === null) return out as T;
  if (typeof value !== 'object' || Array.isArray(value)) throw bodyRefusal('the input is a JSON object');
  for (const [name, member] of Object.entries(value as Record<string, unknown>)) {
    const kind = Object.hasOwn(fields, name) ? fields[name] : undefined;
    if (kind === undefined) throw bodyRefusal(`unknown field ${JSON.stringify(name)}`);
    if (member === null) continue;
    if (kind === 'string') {
      if (typeof member !== 'string') throw bodyRefusal(`${name} is a string`);
      out[name] = member;
      continue;
    }
    if (kind === 'optionalInteger') {
      // Any other member that is a number is refused, so a number written
      // with a fraction or an exponent anywhere in the body is this one.
      if (typeof member !== 'number' || !Number.isInteger(member) || Math.abs(member) >= INT64_BOUND || hasNonIntegerLexeme(text)) {
        throw bodyRefusal(`${name} is an integer`);
      }
      out[name] = member;
      continue;
    }
    if (!Array.isArray(member) || member.some(item => item !== null && typeof item !== 'string')) {
      throw bodyRefusal(`${name} is a list of strings`);
    }
    out[name] = member.map(item => (item === null ? '' : (item as string)));
  }
  return out as T;
}

/** A path parameter, decoded once; 400 when it is empty or the path is not percent-encoded UTF-8. */
function pathParam(c: Context, name: string): string {
  try {
    decodeURIComponent(new URL(c.req.url).pathname);
  } catch (error) {
    throw badRequest(`${name} must be percent-encoded UTF-8`, { cause: error });
  }
  const value = c.req.param(name) ?? '';
  if (value === '') throw badRequest(`${name} is required`);
  return value;
}

/** listUsers' ?pending: absent, or true or false; 400 for any other value (D81). */
function pendingParam(c: Context): boolean | undefined {
  const values = c.req.queries('pending');
  if (values === undefined) return undefined;
  if (values.length === 1 && values[0] === 'true') return true;
  if (values.length === 1 && values[0] === 'false') return false;
  throw badRequest('pending must be true or false');
}

/** listRoleProposals' optional ?status query parameter (#625). */
function statusParam(c: Context): string | undefined {
  const values = c.req.queries('status');
  if (values === undefined) return undefined;
  if (values.length !== 1) throw badRequest('status must be pending, approved or denied');
  return values[0];
}

/** The answer of an operation the contract types as returning true: the envelope with data true. */
function done(requestId: string, headers: Record<string, string> = {}): Response {
  return envelopeResponse(true, requestId, 200, headers);
}

function failure(error: unknown, requestId: string): Response {
  if (error instanceof HttpProblem) return problemResponse(error, requestId);
  if (error instanceof Error && error.name === 'NoTenantError') {
    return problemResponse(forbidden('Tenant context is required', { cause: error }), requestId);
  }
  return problemResponse(internal(undefined, { cause: error }), requestId);
}

/**
 * The handler of the operation named op, or undefined for a name the
 * contract does not have. An API key operation has its handler whether
 * the service turns the operations on or not; identityRoutes is what
 * leaves it out. A service without passwords has no handler of an operation
 * that takes one.
 */
export function identityHandler<E extends Env = Env>(service: IdentityService, op: string): IdentityHandler<E> | undefined {
  if (!service.passwords && identityOperations.some(o => o.name === op && o.password)) return undefined;
  return limitedHandlerOf<E>(service, op);
}

function limitedHandlerOf<E extends Env = Env>(service: IdentityService, op: string): IdentityHandler<E> | undefined {
  const handler = handlerOf<E>(service, op);
  if (!handler) return undefined;
  // The route's limit follows the config's rateLimits (#1039), whichever
  // router mounts the handler.
  return Object.assign(handler, { rateLimitPerMinute: (limitPerMinute: number) => identityRateLimit(service.config, limitPerMinute) });
}

function handlerOf<E extends Env = Env>(service: IdentityService, op: string): IdentityHandler<E> | undefined {
  type Work = (c: Context<E>, requestId: string, ctx: RequestContext | undefined) => Promise<Response>;
  const handle =
    (work: Work): IdentityHandler<E> =>
    async (c, ctx) => {
      const requestId = ctx?.requestId ?? requestIdOf(c.req.raw);
      try {
        return await work(c, requestId, ctx);
      } catch (error) {
        return failure(error, requestId);
      }
    };
  // The caller: the principal the router's gate established, or one
  // authenticated now. Non-identity principals (such as provider extension
  // keys or grant tokens established by a wrapped authenticator) are refused.
  const principal = async (c: Context<E>, ctx: RequestContext | undefined): Promise<IdentityPrincipal> => {
    const established = identityPrincipalOf(ctx?.principal);
    if (established) return established;
    if (ctx?.principal) throw unauthenticated();
    const raw = c.req.raw;
    const remote = (c.env as { incoming?: { socket?: { remoteAddress?: string } } } | undefined)?.incoming?.socket?.remoteAddress;
    const clientIp = ctx?.clientIp ?? clientIpOf(raw.headers, remote);
    return service.authenticate({
      method: raw.method,
      host: requestHost(raw),
      headers: raw.headers,
      ...(clientIp !== undefined ? { clientIp } : {}),
    });
  };
  const authed = (work: (c: Context<E>, requestId: string, p: IdentityPrincipal) => Promise<Response>): IdentityHandler<E> =>
    handle(async (c, requestId, ctx) => work(c, requestId, await principal(c, ctx)));
  const ok = (data: unknown, requestId: string, headers: Record<string, string> = {}) => envelopeResponse(data, requestId, 200, headers);
  const issued = (session: IssuedSession, requestId: string) =>
    ok(session.result, requestId, session.transport === 'cookie' ? { 'set-cookie': service.sessionCookie(session.token) } : {});
  // A login that asks for a cookie session passes the cross-origin check,
  // since its cookie would sign the browser in.
  const checkCookieLogin = (c: Context<E>, session: string | undefined) => {
    const raw = c.req.raw;
    if (session === 'cookie' && !service.crossOriginAllowed({ method: raw.method, host: requestHost(raw), headers: raw.headers })) {
      throw crossOrigin();
    }
  };

  const withCheck = (
    handler: IdentityHandler<E>,
    check?: (c: Context<E>, ctx: RequestContext) => Promise<void> | void
  ): IdentityHandler<E> => {
    if (!check) return handler;
    return Object.assign(handler, { check });
  };

  switch (op) {
    case 'login':
      return withCheck(
        handle(async (c, requestId) => {
          const input = await decodeBody<LoginInput>(c.req.raw, LOGIN_FIELDS);
          checkCookieLogin(c, input.session);
          return issued(await service.login(input), requestId);
        }),
        async c => {
          const input = await decodeBody<LoginInput>(c.req.raw, LOGIN_FIELDS);
          checkCookieLogin(c, input.session);
        }
      );
    case 'register':
      return withCheck(
        handle(async (c, requestId) => {
          const input = await decodeBody<RegisterInput>(c.req.raw, REGISTER_FIELDS);
          checkCookieLogin(c, input.session);
          const registered = await service.register(input);
          if (!service.registration.approval) {
            if (registered.pending) throw new Error('identity: open registration left the user pending');
            return issued(registered.session, requestId);
          }
          // Under approval register answers RegisterResult (D81): 202 with
          // no session for a pending user, 200 with one otherwise.
          if (registered.pending) return envelopeResponse(registerResultOf(registered), requestId, 202);
          const cookie: Record<string, string> =
            registered.session.transport === 'cookie' ? { 'set-cookie': service.sessionCookie(registered.session.token) } : {};
          return envelopeResponse(registerResultOf(registered), requestId, 200, cookie);
        }),
        async c => {
          const input = await decodeBody<RegisterInput>(c.req.raw, REGISTER_FIELDS);
          checkCookieLogin(c, input.session);
        }
      );
    case 'logout':
      return authed(async (_c, requestId, p) => {
        await service.logout(p);
        return done(requestId, p.transport === 'cookie' ? { 'set-cookie': service.clearCookie() } : {});
      });
    case 'me':
      return authed(async (_c, requestId, p) => ok(service.me(p), requestId));
    case 'capabilities':
      return authed(async (_c, requestId, p) => ok(await service.capabilities(p), requestId));
    case 'changePassword':
      return withCheck(
        authed(async (c, requestId, p) => {
          await service.changePassword(p, await decodeBody<ChangePasswordInput>(c.req.raw, CHANGE_PASSWORD_FIELDS));
          return done(requestId);
        }),
        async c => {
          await decodeBody<ChangePasswordInput>(c.req.raw, CHANGE_PASSWORD_FIELDS);
        }
      );
    case 'listSessions':
      return authed(async (_c, requestId, p) => ok(await service.listSessions(p), requestId));
    case 'revokeSession':
      return withCheck(
        authed(async (c, requestId, p) => {
          const id = pathParam(c, 'id');
          await service.revokeSession(p, id);
          return done(requestId, p.transport === 'cookie' && idKey(id) === idKey(p.sessionId) ? { 'set-cookie': service.clearCookie() } : {});
        }),
        c => {
          pathParam(c, 'id');
        }
      );
    case 'sendEmailConfirmation':
      return authed(async (_c, requestId, p) => {
        await service.sendEmailConfirmation(p);
        return done(requestId);
      });
    case 'confirmEmail':
      return withCheck(
        authed(async (c, requestId, p) => {
          await service.confirmEmail(p, await decodeBody<ConfirmEmailInput>(c.req.raw, CONFIRM_EMAIL_FIELDS));
          return done(requestId);
        }),
        async c => {
          await decodeBody<ConfirmEmailInput>(c.req.raw, CONFIRM_EMAIL_FIELDS);
        }
      );
    case 'createUser': {
      const fields = service.passwords ? CREATE_USER_FIELDS : CREATE_USER_WITHOUT_PASSWORD_FIELDS;
      return withCheck(
        authed(async (c, requestId, p) => ok(await service.createUser(p, await decodeBody<CreateUserInput>(c.req.raw, fields)), requestId)),
        async c => {
          await decodeBody<CreateUserInput>(c.req.raw, fields);
        }
      );
    }
    case 'listUsers':
      return withCheck(
        authed(async (c, requestId, p) => ok(await service.listUsers(p, pendingParam(c)), requestId)),
        c => {
          pendingParam(c);
        }
      );
    case 'getUser':
      return withCheck(
        authed(async (c, requestId, p) => ok(await service.getUser(p, pathParam(c, 'id')), requestId)),
        c => {
          pathParam(c, 'id');
        }
      );
    case 'disableUser':
      return withCheck(
        authed(async (c, requestId, p) => ok(await service.disableUser(p, pathParam(c, 'id')), requestId)),
        c => {
          pathParam(c, 'id');
        }
      );
    case 'enableUser':
      return withCheck(
        authed(async (c, requestId, p) => ok(await service.enableUser(p, pathParam(c, 'id')), requestId)),
        c => {
          pathParam(c, 'id');
        }
      );
    case 'approveUser':
      return withCheck(
        authed(async (c, requestId, p) => ok(await service.approveUser(p, pathParam(c, 'id')), requestId)),
        c => {
          pathParam(c, 'id');
        }
      );
    case 'setUserPassword':
      return withCheck(
        authed(async (c, requestId, p) => {
          const id = pathParam(c, 'id');
          await service.setUserPassword(p, id, await decodeBody<SetPasswordInput>(c.req.raw, SET_PASSWORD_FIELDS));
          return done(requestId);
        }),
        async c => {
          pathParam(c, 'id');
          await decodeBody<SetPasswordInput>(c.req.raw, SET_PASSWORD_FIELDS);
        }
      );
    case 'listRoles':
      return authed(async (_c, requestId, p) => ok(await service.listRoles(p), requestId));
    case 'createRole':
      return withCheck(
        authed(async (c, requestId, p) => ok(await service.createRole(p, await decodeBody<RoleInput>(c.req.raw, ROLE_FIELDS)), requestId)),
        async c => {
          await decodeBody<RoleInput>(c.req.raw, ROLE_FIELDS);
        }
      );
    case 'updateRole':
      return withCheck(
        authed(async (c, requestId, p) => {
          const id = pathParam(c, 'id');
          const input = await decodeBody<RoleInput>(c.req.raw, ROLE_FIELDS);
          return ok(service.roleReview ? await service.proposeRoleUpdate(p, id, input) : await service.updateRole(p, id, input), requestId);
        }),
        async c => {
          pathParam(c, 'id');
          await decodeBody<RoleInput>(c.req.raw, ROLE_FIELDS);
        }
      );
    case 'deleteRole':
      return withCheck(
        authed(async (c, requestId, p) => {
          await service.deleteRole(p, pathParam(c, 'id'));
          return done(requestId);
        }),
        c => {
          pathParam(c, 'id');
        }
      );
    case 'grantRole':
      return withCheck(
        authed(async (c, requestId, p) => {
          const id = pathParam(c, 'id');
          const roleId = pathParam(c, 'roleId');
          return ok(service.roleReview ? await service.proposeRoleGrant(p, id, roleId) : await service.grantRole(p, id, roleId), requestId);
        }),
        c => {
          pathParam(c, 'id');
          pathParam(c, 'roleId');
        }
      );
    case 'revokeRole':
      return withCheck(
        authed(async (c, requestId, p) => ok(await service.revokeRole(p, pathParam(c, 'id'), pathParam(c, 'roleId')), requestId)),
        c => {
          pathParam(c, 'id');
          pathParam(c, 'roleId');
        }
      );
    case 'listRoleProposals':
      return withCheck(
        authed(async (c, requestId, p) => ok(await service.listRoleProposals(p, statusParam(c)), requestId)),
        c => {
          statusParam(c);
        }
      );
    case 'approveRoleProposal':
      return withCheck(
        authed(async (c, requestId, p) => ok(await service.approveRoleProposal(p, pathParam(c, 'id')), requestId)),
        c => {
          pathParam(c, 'id');
        }
      );
    case 'denyRoleProposal':
      return withCheck(
        authed(async (c, requestId, p) => ok(await service.denyRoleProposal(p, pathParam(c, 'id')), requestId)),
        c => {
          pathParam(c, 'id');
        }
      );
    case 'createApiKey':
      return withCheck(
        authed(async (c, requestId, p) =>
          ok(await service.createApiKey(p, await decodeBody<CreateApiKeyInput>(c.req.raw, CREATE_API_KEY_FIELDS)), requestId)
        ),
        async c => {
          await decodeBody<CreateApiKeyInput>(c.req.raw, CREATE_API_KEY_FIELDS);
        }
      );
    case 'listApiKeys':
      return authed(async (_c, requestId, p) => ok(await service.listApiKeys(p), requestId));
    case 'rotateApiKey':
      return withCheck(
        authed(async (c, requestId, p) => ok(await service.rotateApiKey(p, pathParam(c, 'id')), requestId)),
        c => {
          pathParam(c, 'id');
        }
      );
    case 'revokeApiKey':
      return withCheck(
        authed(async (c, requestId, p) => {
          await service.revokeApiKey(p, pathParam(c, 'id'));
          return done(requestId);
        }),
        c => {
          pathParam(c, 'id');
        }
      );
    case 'listUserApiKeys':
      return withCheck(
        authed(async (c, requestId, p) => ok(await service.listUserApiKeys(p, pathParam(c, 'id')), requestId)),
        c => {
          pathParam(c, 'id');
        }
      );
    case 'revokeUserApiKey':
      return withCheck(
        authed(async (c, requestId, p) => {
          const id = pathParam(c, 'id');
          await service.revokeUserApiKey(p, id, pathParam(c, 'keyId'));
          return done(requestId);
        }),
        c => {
          pathParam(c, 'id');
          pathParam(c, 'keyId');
        }
      );
    case 'getOAuthRequest':
      return withCheck(
        authed(async (c, requestId, p) => ok(await oauthOf(service).getRequest(p, pathParam(c, 'id')), requestId)),
        c => {
          oauthOf(service);
          pathParam(c, 'id');
        }
      );
    case 'approveOAuthRequest':
      return withCheck(
        authed(async (c, requestId, p) => {
          const id = pathParam(c, 'id');
          const input = await decodeBody<ApproveOAuthRequestInput>(c.req.raw, APPROVE_OAUTH_FIELDS);
          return ok(await oauthOf(service).approve(p, id, input, oauthBaseOf(service, c.req.raw)), requestId);
        }),
        async c => {
          oauthOf(service);
          pathParam(c, 'id');
          await decodeBody<ApproveOAuthRequestInput>(c.req.raw, APPROVE_OAUTH_FIELDS);
        }
      );
    case 'denyOAuthRequest':
      return withCheck(
        authed(async (c, requestId, p) => {
          const id = pathParam(c, 'id');
          const input = await decodeBody<DenyOAuthRequestInput>(c.req.raw, DENY_OAUTH_FIELDS);
          return ok(await oauthOf(service).deny(p, id, input, oauthBaseOf(service, c.req.raw)), requestId);
        }),
        async c => {
          oauthOf(service);
          pathParam(c, 'id');
          await decodeBody<DenyOAuthRequestInput>(c.req.raw, DENY_OAUTH_FIELDS);
        }
      );
    case 'listOAuthGrants':
      return withCheck(
        authed(async (_c, requestId, p) => ok(await oauthOf(service).listGrants(p), requestId)),
        () => {
          oauthOf(service);
        }
      );
    case 'revokeOAuthGrant':
      return withCheck(
        authed(async (c, requestId, p) => {
          await oauthOf(service).revokeGrant(p, pathParam(c, 'id'));
          return done(requestId);
        }),
        c => {
          oauthOf(service);
          pathParam(c, 'id');
        }
      );
    case 'listUserOAuthGrants':
      return withCheck(
        authed(async (c, requestId, p) =>
          ok(await oauthOf(service).listUserGrants(p, pathParam(c, 'id'), PERMISSION_USERS_READ), requestId)
        ),
        c => {
          oauthOf(service);
          pathParam(c, 'id');
        }
      );
    case 'revokeUserOAuthGrant':
      return withCheck(
        authed(async (c, requestId, p) => {
          const id = pathParam(c, 'id');
          await oauthOf(service).revokeUserGrant(p, id, pathParam(c, 'grantId'), PERMISSION_USERS_WRITE);
          return done(requestId);
        }),
        c => {
          oauthOf(service);
          pathParam(c, 'id');
          pathParam(c, 'grantId');
        }
      );
    default:
      return undefined;
  }
}

/** The service's OAuth server; one without is the 404 of an OAuth route. */
function oauthOf(service: IdentityService): OAuthServer {
  if (!service.oauth) throw identityNotFound('OAuth is not available: this API serves no OAuth');
  return service.oauth;
}

/** Every operation's handler, by name. On a service without passwords, those of the operations that take one answer 403 forbidden. */
export function identityHandlers<E extends Env = Env>(service: IdentityService): Record<IdentityOperationName, IdentityHandler<E>> {
  return Object.fromEntries(identityOperations.map(op => [op.name, limitedHandlerOf<E>(service, op.name)!])) as Record<
    IdentityOperationName,
    IdentityHandler<E>
  >;
}

/** The sets an API declares: @userSessions' and @userAdministration's options, each absent when the API does not declare it. */
export interface IdentityRoutesOptions {
  /** @userSessions: path (auth by default), noLogin ({ login: false }: me and capabilities alone), register ({ register: true }). */
  readonly sessions?: { readonly path?: string; readonly noLogin?: boolean; readonly register?: boolean };
  /** @userAdministration: path (auth/admin by default). */
  readonly administration?: { readonly path?: string };
}

/** One route to mount: the operation, its method, its full path from "/" with {id}, {roleId} and {keyId}, and its handler. */
export interface IdentityRouteEntry<E extends Env = Env> {
  readonly operation: IdentityOperationName;
  readonly method: IdentityOperation['method'];
  readonly path: string;
  readonly handler: IdentityHandler<E>;
}

/**
 * The routes of the sets an API declares, as the Go runtime's
 * Service.Routes lists them: the session routes without login, logout and
 * changePassword under noLogin, with register only under register, and
 * the administration routes. A set has its API key routes (D114) only when
 * the service turns them on for it (IdentityServiceOptions.apiKeys and
 * apiKeyAdministration), and none that takes a password when the service
 * has none (IdentityServiceOptions.passwords). Paths start with "/"; the
 * caller adds its server's own prefix.
 */
export function identityRoutes<E extends Env = Env>(service: IdentityService, options: IdentityRoutesOptions): IdentityRouteEntry<E>[] {
  const { sessions, administration } = options;
  const out: IdentityRouteEntry<E>[] = [];
  for (const op of identityOperations) {
    if (op.password && !service.passwords) continue;
    let base: string;
    if (op.administration) {
      if (!administration) continue;
      if (op.apiKeys && !service.apiKeyAdministration) continue;
      if (op.oauth && !(service.oauth && service.oauthAdministration)) continue;
      if (op.roleReview && !service.roleReview) continue;
      base = administration.path || DEFAULT_USER_ADMINISTRATION_PATH;
    } else {
      if (!sessions) continue;
      if (
        sessions.noLogin &&
        (op.name === 'login' ||
          op.name === 'logout' ||
          op.name === 'changePassword' ||
          op.name === 'listSessions' ||
          op.name === 'revokeSession' ||
          op.name === 'register')
      ) {
        continue;
      }
      if (!sessions.register && op.name === 'register') continue;
      if (op.apiKeys && !service.apiKeys) continue;
      if (op.oauth && (sessions.noLogin || !service.oauth)) continue;
      if (op.emailConfirmation && (sessions.noLogin || !service.emailConfirmation)) continue;
      base = sessions.path || DEFAULT_USER_SESSIONS_PATH;
    }
    out.push({ operation: op.name, method: op.method, path: `/${base.replace(/^\/+|\/+$/gu, '')}/${op.path}`, handler: identityHandler<E>(service, op.name)! });
  }
  return out;
}

/** Mounts identityRoutes on app, each path after basePath ("" by default; "/api" under the generated routers' prefix). */
export function mountIdentityRoutes<E extends Env = Env>(
  app: Hono<E>,
  service: IdentityService,
  options: IdentityRoutesOptions & { readonly basePath?: string }
): void {
  const base = (options.basePath ?? '').replace(/\/+$/u, '');
  for (const route of identityRoutes<E>(service, options)) {
    app.on(route.method, `${base}${route.path}`.replace(/\{([^{}]+)\}/gu, ':$1'), c => route.handler(c));
  }
}

/** What identityOperationSpec and mountIdentityOperations put in an entry beside the contract. */
export interface IdentityOperationSpecOptions {
  /** Prefixes each path ("" by default). */
  readonly basePath?: string;
  /** The entries' namespace: identity by default. */
  readonly namespace?: string;
  /** Requests per minute per client on a route the contract does not rate-limit; absent or 0 for none. */
  readonly rateLimitPerMinute?: number;
  /** Seconds a route may take before it answers 504; absent or 0 for none. */
  readonly timeoutSeconds?: number;
}

/** The auth requirement of a rule: none for a public route, a caller, or a caller holding the permission under the service's prefix. */
function authOf(service: IdentityService, rule: IdentityRule): OperationAuth {
  if (rule === 'public') return { public: true, required: false, permissions: [] };
  if (rule === 'roleReview') return { public: false, required: true, permissions: service.roleReview ? [service.roleReview.permission] : [] };
  return { public: false, required: true, permissions: rule === 'caller' ? [] : [service.permission(rule)] };
}

/**
 * The operation table entry of one identity route, for a server whose
 * router does not generate a table (the engine): the route's method and
 * path after basePath, its {id}, {roleId} and {keyId} as path parameters,
 * the contract's rule as its auth requirement, and the contract's rate limit
 * where it has one. It is a manual entry with no input: the handler
 * decodes the body and the path itself.
 */
export function identityOperationSpec(
  service: IdentityService,
  route: Pick<IdentityRouteEntry, 'operation' | 'method' | 'path'>,
  options: IdentityOperationSpecOptions = {}
): OperationSpec {
  const op = identityOperations.find(candidate => candidate.name === route.operation);
  if (!op) throw new Error(`identity: ${JSON.stringify(route.operation)} is not an operation of the user model`);
  const path = `${(options.basePath ?? '').replace(/\/+$/u, '')}${route.path}`;
  const rateLimitPerMinute = op.rateLimitPerMinute ?? options.rateLimitPerMinute;
  return {
    name: op.name,
    namespace: options.namespace ?? 'identity',
    method: route.method,
    path,
    pathParams: [...path.matchAll(/\{([^{}]+)\}/gu)].map(match => ({ name: match[1]!, kind: 'string', required: true })),
    queryParams: [],
    bodyParams: [],
    auth: authOf(service, op.rule),
    ...(rateLimitPerMinute ? { rateLimitPerMinute } : {}),
    ...(options.timeoutSeconds ? { timeoutSeconds: options.timeoutSeconds } : {}),
    manual: true,
  };
}

/**
 * Mounts identityRoutes on app through the router runtime's pipeline, each
 * with its identityOperationSpec, so the request id, the rate limit, the
 * auth gate and the timeout run before the handler, and the gate
 * authenticates with identityAuthenticator(service) whatever runtime
 * names. It returns the entries it mounted.
 */
export function mountIdentityOperations<E extends Env = Env>(
  app: Hono<E>,
  service: IdentityService,
  options: IdentityRoutesOptions & IdentityOperationSpecOptions,
  runtime: RouterRuntimeOptions = {}
): OperationSpec[] {
  // One options object for every mount, so the routes share the runtime's
  // default rate-limit store.
  const router: RouterRuntimeOptions = { ...runtime, authenticate: identityAuthenticator(service) };
  const specs: OperationSpec[] = [];
  for (const route of identityRoutes<E>(service, options)) {
    const spec = identityOperationSpec(service, route, options);
    mountManualOperation(app, spec, route.handler, router);
    specs.push(spec);
  }
  return specs;
}

/** What the CORS helpers read of a service: its config's trusted origins. */
type TrustedOrigins = IdentityService | { readonly config: { readonly trustedOrigins: readonly string[] } };

/** The 204 that answers a trusted origin's preflight. */
function preflightResponse(answer: CorsAnswer): Response {
  const headers = new Headers();
  for (const [name, value] of answer.headers) headers.append(name, value);
  return new Response(null, { status: 204, headers });
}

/** Adds a non-preflight answer's headers to the response the route made. */
function addCorsHeaders(c: Context, answer: CorsAnswer): void {
  for (const [name, value] of answer.headers) {
    if (name === 'vary') c.res.headers.append(name, value);
    else c.res.headers.set(name, value);
  }
}

/**
 * Credentialed CORS for the config's trusted origins, as Hono middleware: a
 * trusted origin's request gets Access-Control-Allow-Origin and
 * Access-Control-Allow-Credentials, its preflight is answered here with
 * 204, and any other request passes through without CORS headers. Every
 * request with an Origin gets Vary: Origin. It answers every request it
 * runs for, so an app mounted beside others on one server takes
 * identityCorsRoutes instead, which answers for the app's own routes.
 */
export function identityCors<E extends Env = Env>(service: TrustedOrigins): MiddlewareHandler<E> {
  const trusted = [...service.config.trustedOrigins];
  return async (c, next) => {
    const answer = corsAnswer(trusted, c.req.method, c.req.raw.headers);
    if (answer.preflight) return preflightResponse(answer);
    await next();
    addCorsHeaders(c, answer);
  };
}

/**
 * A route identityCorsRoutes answers CORS on: an operation's method and its
 * path in the operation table's form, {name} for a parameter, relative to
 * where the app is mounted. An OperationSpec is one.
 */
export interface CorsRoute {
  readonly method: string;
  readonly path: string;
}

/**
 * identityCorsRoutes is identityCors scoped to app's own routes (D50). A
 * server that mounts several apps, the routers of the APIs it serves or an
 * API's router beside the engine's app, merges their routes into one, so
 * middleware on a path pattern runs for every app's request under it: a
 * trusted origin of one would get credentialed CORS on another's routes.
 * The Go server instead hands each request to the router of the API that
 * registers its method and path, a preflight by the method it asks about,
 * and only that router's CORS answers it.
 *
 * It returns register, which takes a route of app's own, before the route's
 * handler is mounted on app. A trusted origin's request that the route
 * answers gets the CORS headers; a trusted origin's preflight of the
 * route's path that asks for a method app registers there is answered with
 * 204. A preflight for a method app does not register there passes on, to
 * the app that does or to not found, and a request of any other app's route
 * gets none of app's CORS.
 */
export function identityCorsRoutes<E extends Env = Env>(app: Hono<E>, service: TrustedOrigins): (route: CorsRoute) => void {
  const trusted = [...service.config.trustedOrigins];
  // The methods app registers on each path, by the path with its
  // parameters unnamed, as a router matches them whatever their names.
  const methods = new Map<string, Set<string>>();
  const answer: MiddlewareHandler<E> = async (c, next) => {
    const cors = corsAnswer(trusted, c.req.method, c.req.raw.headers);
    await next();
    addCorsHeaders(c, cors);
  };
  return route => {
    const path = honoPath(route.path);
    const key = route.path.replace(/\{[^{}]*\}/gu, '{}');
    let owned = methods.get(key);
    if (owned === undefined) {
      // One preflight handler per path, which reads the methods the app
      // registers there when a preflight comes.
      const registered = new Set<string>();
      methods.set(key, registered);
      owned = registered;
      app.on('OPTIONS', path, async (c, next) => {
        if (!registered.has(c.req.header('access-control-request-method') ?? '')) return next();
        const cors = corsAnswer(trusted, 'OPTIONS', c.req.raw.headers);
        return cors.preflight ? preflightResponse(cors) : next();
      });
    }
    owned.add(route.method);
    app.on(route.method, path, answer);
  };
}
