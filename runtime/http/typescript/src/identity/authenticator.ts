import { unwrapPrincipal, type Authenticator, type PermissionMatcher, type Principal } from '../auth.js';
import { ImportStop, type ImportPersonOf } from '../importer.js';
import type { RequestContext } from '../operation.js';
import { currentTenant } from '../tenancy.js';
import { isHyphenatedUUID, uuidFromDb } from '../uuid.js';
import { requestHost } from './crossorigin.js';
import { effectivePermissions } from './permissions.js';
import type { IdentityPrincipal, IdentityService } from './service.js';
import { IdentityStoreError, isStoreError, membershipOf, type IdentityStore, type StoredUser } from './store.js';
import { extractCredential } from './token.js';

/*
The identity service as the router's Authenticator (D50): the principal's
subject is the user's id, its permissions are the user's roles', and its
claims carry the session id, the login, the name, the transport and the
roles, so @requirePermission, the permission matcher and every
implementation that reads ctx.principal work unchanged. It reads the
Authorization header itself (readsAuthorization), so a malformed one is 401
unauthorized, as in the Go runtime, rather than hono/bearer-auth's 400.
An API key in that header authenticates as a session token does (D114):
its principal has an empty session id, and its permissions and roles are
the ones the key holds, narrowed to those it names. identityPrincipalOf
answers the key's id.

A service whose users an external issuer signs in (#1323) authenticates the
issuer's tokens instead: the subject is still the user's id, the permissions
are the token's, and the claims are the token's own, sub among them, with
localUser beside them, the login and name the user's row has.
*/

const identityPrincipals = new WeakMap<Principal, IdentityPrincipal>();

/** The runtime's Principal for an identity principal. */
export function principalOf(p: IdentityPrincipal): Principal {
  const principal: Principal = {
    subject: p.id,
    permissions: [...p.permissions],
    claims: p.external
      ? { ...p.external.claims, localUser: { login: p.login, name: p.name, transport: p.transport } }
      : {
          sessionId: p.sessionId,
          login: p.login,
          name: p.name,
          transport: p.transport,
          roles: p.roles.map(role => ({ id: role.id, name: role.name, permissions: [...role.permissions] })),
        },
    // A user, and the key it called with, which the access log records (D114, D156).
    kind: 'user',
    ...((p.apiKeyId ?? '') !== '' ? { credential: { kind: 'apiKey' as const, id: p.apiKeyId } } : {}),
    // An OAuth access token's grant (#695), which the access log records as an API key's.
    ...((p.oauthGrantId ?? '') !== '' ? { credential: { kind: 'oauth' as const, id: p.oauthGrantId! } } : {}),
    // The issuer's grant an external token is of (#1323).
    ...(p.external?.credential ? { credential: p.external.credential } : {}),
    // When the session signed in, which an Approvals requirement's
    // recent-sign-in proof reads (D200); an API key proves none.
    ...(p.signedInAt !== undefined ? { assurance: { signedInAt: p.signedInAt } } : {}),
    ...(p.guest ? { guest: true } : {}),
  };
  identityPrincipals.set(principal, p);
  return principal;
}

/** The identity principal an identityAuthenticator established, or undefined for any other principal. */
export function identityPrincipalOf(principal: Principal | null | undefined): IdentityPrincipal | undefined {
  return principal ? identityPrincipals.get(unwrapPrincipal(principal)) : undefined;
}

/** What was recorded of a caller who is looked up later: whom, and with which permissions. */
interface Recorded {
  readonly subject: string | null;
  readonly permissions?: readonly string[];
}

/**
 * The user a subject names as the identity store holds it now, as a
 * principal with the roles the user holds now (in the active tenant, for a
 * role granted in one): null for a subject that names none. A user since
 * disabled, or waiting for approval, is refused. The permissions of a user
 * an external issuer signs in (#1323) are their token's, which the store
 * does not hold, so such a user passes the checks as null too, which keeps
 * what was recorded of them. One who is a guest now (#1360) is answered as
 * one, with the permissions recorded.
 */
function userNow(service: { readonly store: IdentityStore }, member?: (userId: string, subject: string) => Promise<boolean>): (caller: string, recorded?: Recorded) => Promise<Principal | null> {
  return async (caller, recorded) => {
    let subject: unknown = recorded ? recorded.subject : caller;
    if (!recorded) {
      try {
        const parsed: unknown = JSON.parse(caller);
        if (Array.isArray(parsed)) subject = parsed[0];
      } catch {
        // A bare subject.
      }
    }
    if (typeof subject !== 'string' || subject === '') return null;
    const user = await service.store.getUser(subject);
    if (user.disabled) throw new Error(`user ${subject} is disabled`);
    if (user.pending) throw new Error(`user ${subject} waits for approval`);
    const guest = (await (member ? member(user.id, subject) : guestHere(service.store, user.id))) || user.guest === true;
    if (service.store.hasExternalIdentities?.()) {
      // What was recorded holds, but for a member who is a guest by now.
      return guest && recorded?.permissions ? { subject: user.id, permissions: [...recorded.permissions], guest: true } : null;
    }
    return principalOf({
      id: user.id,
      login: user.login,
      name: user.name,
      roles: user.roles,
      permissions: effectivePermissions(user.roles),
      sessionId: '',
      apiKeyId: '',
      transport: 'bearer',
      ...(guest ? { guest: true } : {}),
    });
  };
}

/** Whether the user is a guest of the active tenant (#1360): one who is no member of it, where nobody refuses them, sees no more than a guest. */
async function guestHere(store: IdentityStore, userId: string): Promise<boolean> {
  const tenant = currentTenant();
  if (!tenant || !store.hasTenantMembers?.()) return false;
  return (await membershipOf(store, tenant.tenantId, userId))?.guest !== false;
}

/**
 * The principal a durable MCP task's subject holds now (SEP-2663,
 * #1106): the user the subject names, with the roles the user holds when
 * the task runs. The task runner keeps of its permissions only those the
 * creating caller was granted (callerJson), an API key's narrowed among
 * them, so a role taken away since the call is not held and nothing is
 * gained. A user since disabled, or waiting for approval, is refused, and
 * the task fails.
 *
 * A task made in a tenant runs in it (#1269): the worker restores the
 * tenant of the task's work message, and the user's roles are those
 * granted in it. A task whose tenant is gone, or whose user is no longer
 * a member of it (@tenantMembers), is refused as a request of that user
 * at the tenant's host is, and the task fails without running.
 */
export function identityTaskPrincipal(service: { readonly store: IdentityStore }): (caller: string, recorded?: Recorded) => Promise<Principal | null> {
  const { store } = service;
  return userNow(service, async (userId, subject) => {
    const tenant = currentTenant();
    if (!tenant) return false;
    if (store.hasTenants?.() && (await store.resolveTenantByKey?.(tenant.tenantId)) === null) {
      throw new Error(`tenant ${tenant.tenantId}, which the task was made in, is gone`);
    }
    if (!store.hasTenantMembers?.()) return false;
    const membership = await membershipOf(store, tenant.tenantId, userId);
    if (!membership) throw new Error(`user ${subject} is no longer a member of tenant ${tenant.tenantId}, which the task was made in`);
    return membership.guest;
  });
}

/**
 * The principal a webhook subscriber is now (#1106), as the event store's
 * fan-out narrows it: a user, as identityTaskPrincipal looks one up, with
 * the roles the user holds now, of whose permissions the store keeps those
 * the subscriber was granted when it subscribed. A user since disabled, or
 * waiting for approval, is refused, and gets no delivery. Another kind of
 * subscriber, a party or an agent run, is not the identity store's: null,
 * which keeps what it subscribed with. The user's teams are not the
 * identity store's either: the fan-out reads them (#1167).
 */
export function identityEventSubscriberPrincipal(service: { readonly store: IdentityStore }): (subscriber: { readonly subject?: string; readonly kind?: string }) => Promise<Principal | null> {
  const lookup = userNow(service);
  return async subscriber => {
    if (subscriber.subject === undefined || (subscriber.kind !== undefined && subscriber.kind !== 'user')) return null;
    return lookup('', { subject: subscriber.subject });
  };
}

/**
 * The permissions a user holds now by their roles (in the active tenant,
 * for a role granted in one), which the moderation service asks of a
 * restriction's subject to refuse a peer moderator or an owner (#931,
 * CreateModerationOptions.permissionsOf). principalId is the author as a
 * row holds it, a UUID hyphenated. Someone the store has no user for holds
 * none, and so does a user an external issuer signs in (#1323), whose
 * permissions are their token's.
 */
export function identityPermissionsOf(service: { readonly store: IdentityStore }): (principalId: string) => Promise<readonly string[]> {
  return async principalId => {
    const forms = isHyphenatedUUID(principalId) ? [uuidFromDb(principalId), principalId] : [principalId];
    for (const id of forms) {
      try {
        return effectivePermissions((await service.store.getUser(id)).roles);
      } catch (error) {
        if (!isStoreError(error, 'not_found')) throw error;
      }
    }
    return [];
  };
}

/**
 * The person an import acts as (#820), as the identity store holds them
 * now, with the roles they hold now, in the active tenant for a role
 * granted in one. A user who is gone, disabled or waiting for approval, who
 * is no longer a member of the import's tenant, or whose API key the import
 * was started with is revoked or past its expiry, may no longer act, which
 * an ImportStop says. A user an external issuer signs in is null: their
 * permissions are their token's, which the store does not hold, so no
 * import can act for them later.
 */
export function identityImportPerson(service: { readonly store: IdentityStore }): ImportPersonOf {
  const { store } = service;
  const now = userNow(service);
  return async caller => {
    let user: StoredUser;
    try {
      user = await store.getUser(caller.subject);
    } catch (error) {
      if (!(error instanceof IdentityStoreError) || error.kind !== 'not_found') throw error;
      throw new ImportStop('person_gone', 'The person who started the import is no longer a user');
    }
    if (user.disabled || user.pending) throw new ImportStop('person_disabled', 'The person who started the import may no longer sign in');
    const tenant = currentTenant();
    if (tenant) {
      const gone = store.hasTenants?.() && (await store.resolveTenantByKey?.(tenant.tenantId)) === null;
      if (gone || (store.hasTenantMembers?.() && !(await store.isTenantMember!(tenant.tenantId, user.id)))) {
        throw new ImportStop('person_not_member', 'The person who started the import is no longer a member of its tenant');
      }
    }
    if (caller.apiKeyId !== undefined) {
      const key = store.hasApiKeys() ? (await store.listApiKeys(user.id)).find(held => held.id === caller.apiKeyId) : undefined;
      if (!key || key.expiresAt.getTime() <= Date.now()) {
        throw new ImportStop('key_revoked', 'The API key the import was started with is revoked or past its expiry');
      }
    }
    return now('', { subject: caller.subject });
  };
}

/**
 * The router's Authenticator over the identity service. A request with no
 * credential has no principal (null), so the route's gate answers 401, and
 * a service the engine lets stand in for an end user still can; any other
 * refusal is the service's problem: 401 unauthorized (clearing a refused
 * cookie) or 403 cross_origin.
 */
export function identityAuthenticator(service: IdentityService): Authenticator {
  const authenticate = async (ctx: RequestContext): Promise<Principal | null> => {
    if (service.signIn) {
      const caller = await service.authenticateExternal({ method: ctx.method, host: requestHost(ctx.raw), headers: ctx.headers });
      return caller && principalOf(caller);
    }
    if (extractCredential(ctx.headers, service.cookieName).outcome === 'none') return null;
    const clientIp = ctx.clientIp ?? ctx.remoteAddress;
    return principalOf(
      await service.authenticate({
        method: ctx.method,
        host: requestHost(ctx.raw),
        headers: ctx.headers,
        ...(clientIp !== undefined ? { clientIp } : {}),
      })
    );
  };
  return Object.assign(authenticate, { readsAuthorization: true });
}

/**
 * The router options of a server of an API whose authDb has a User table
 * (D50): options with identityAuthenticator(options.identity) as
 * authenticate, optionally wrapped by options.wrapAuthenticate (for grants,
 * teams, or provider caller keys), keeping identityAuthenticator as the inner
 * authenticator. A generated router's buildRouter, and the engine's engineApp
 * and engineMcp, pass their options through it, and name themselves as who in
 * its refusals: options without the service, and options with a raw
 * authenticate beside it.
 */
export function identityRouterOptions<
  O extends {
    readonly authenticate?: Authenticator;
    readonly identity?: IdentityService;
    readonly wrapAuthenticate?: (inner: Authenticator) => Authenticator;
    readonly permissionMatcher?: PermissionMatcher;
  },
>(
  options: O,
  who = 'buildRouter'
): Omit<O, 'authenticate' | 'wrapAuthenticate'> & {
  readonly identity: IdentityService;
  readonly authenticate: Authenticator;
  readonly permissionMatcher?: PermissionMatcher;
} {
  const identity = options?.identity;
  if (identity === undefined || identity === null || typeof identity.authenticate !== 'function') {
    throw new TypeError(`${who}: options.identity is required: the API's authDb has a User table, so the identity service authenticates every route (D50)`);
  }
  if (options.authenticate !== undefined) {
    throw new TypeError(`${who}: options.authenticate is refused beside options.identity, which authenticates every route (D50)`);
  }
  if (options.wrapAuthenticate !== undefined && typeof options.wrapAuthenticate !== 'function') {
    throw new TypeError(`${who}: options.wrapAuthenticate must be a function when provided`);
  }
  const inner = identityAuthenticator(identity);
  const authenticate = options.wrapAuthenticate ? options.wrapAuthenticate(inner) : inner;
  const { authenticate: _auth, wrapAuthenticate: _wrap, ...rest } = options;
  const permissionMatcher = options.permissionMatcher ?? identity.permissionMatcher;
  return {
    ...rest,
    identity,
    authenticate,
    ...(permissionMatcher !== undefined ? { permissionMatcher } : {}),
  };
}
