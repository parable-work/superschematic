import type { OperationAuth, RequestContext } from './operation.js';
import { forbidden, unauthorized } from './problem.js';
import { SHARE_LINK_HEADER } from './share.js';

/*
The permission gate, with the semantics of the Go runtime's session
package: no principal on a route that needs one is 401 "Authentication
required"; a principal whose permissions cover none of the required ones is
403 "Insufficient permissions". Permissions are dotted paths. A granted
permission covers a required one when they are equal or the required one is
nested under it (`reports` covers `reports.export`; `report` does not).
There is no root permission that covers everything.

How a principal is established is the service's business: the router takes
an Authenticator. The Hono adapter extracts a Bearer token with
hono/bearer-auth and puts it on RequestContext.bearerToken; an authenticator
can read it, a header, or anything else on the request. A project with its
own permission vocabulary (a root permission, roles resolved elsewhere)
supplies a PermissionMatcher, the equivalent of the Go runtime's
RequirePermissionsWith.
*/

export interface Principal {
  /** Stable subject identifier: a user id, an API key's owner, a party's or an agent run's id. A calling service is ctx.serviceCaller, not a principal (D37). */
  readonly subject: string;
  readonly permissions: readonly string[];
  /** Verified claims for the implementation's own checks; never echoed. */
  readonly claims?: Readonly<Record<string, unknown>>;
  /**
   * What the principal is (D156): a user, signed in by a session or an API
   * key; a party, a row of an app table that holds a grant; an agent run;
   * or a runtime provider calling as itself (D159). Absent reads as user,
   * every authenticator's before D156.
   */
  readonly kind?: PrincipalKind;
  /**
   * Whom the principal acts for (D156): the user whose reply an agent run
   * interprets, the party it answers. The audit records both, and an
   * audience admits a row an agent run's principal or whom it acts for
   * may see. Absent for a principal that acts for itself.
   */
  readonly actingFor?: ActingFor;
  /**
   * The grants a party or an agent run calls through (D156): each one's
   * target and the relation paths its role reaches from it. A principal
   * with grants reaches, of a table, only the rows one of them reaches.
   * Absent for a user, who reaches rows through roles and row rules.
   */
  readonly grants?: readonly GrantReach[];
  /**
   * The teams the principal belongs to (#735), directly or through another
   * team, by their ids, which teamAuthenticator reads on every call: an
   * audience that names one of them admits the principal. Absent for a
   * principal in no team, and where the database has no @teamMembers table.
   */
  readonly teams?: readonly string[];
  /**
   * Whether the principal is a guest (#1360): a person of outside, whom a row
   * open to everyone leaves out and who sees what names them, a team of
   * theirs, or what is public. An authenticator of a project's may set it,
   * and the identity runtime reads it with the membership or the user; a
   * runtime adds the flag and never takes it off. An agent run is one when
   * whom it acts for is.
   */
  readonly guest?: boolean;
  /**
   * The share links resolved for this request (#1360), by their ids: an
   * audience that names one of them admits the principal. shareLinkAuthenticator
   * alone sets it, for one request; it is never taken from a client nor kept
   * in a session, a job or an agent run.
   */
  readonly links?: readonly string[];
  /**
   * The credential the call came with, for the access log (D114, D156): an
   * API key's, a grant's or an OAuth grant's id (#695); absent for a
   * session.
   */
  readonly credential?: { readonly kind: 'apiKey' | 'grant' | 'oauth'; readonly id: string };
  /**
   * How the authenticator verified the principal for this call (D200),
   * which an Approvals requirement's proof reads: when its session last
   * signed in, and whether the call carried a passkey assertion with user
   * verification bound to it. Absent proves nothing.
   */
  readonly assurance?: Assurance;
}

/** How an authenticator verified a principal for one call (D200). */
export interface Assurance {
  /** When the principal's session last signed in, in epoch milliseconds. */
  readonly signedInAt?: number;
  /** Whether the call carried a passkey assertion with user verification, over a challenge bound to it. */
  readonly userVerified?: boolean;
}

const principalSources = new WeakMap<Principal, Principal>();

/**
 * Records that derived carries the same underlying principal as base (for
 * example when teamAuthenticator copies a principal to attach teams), so
 * WeakMap lookups like identityPrincipalOf follow the derived principal back.
 */
export function derivePrincipal(base: Principal, derived: Principal): Principal {
  principalSources.set(derived, base);
  return derived;
}

/** Follows any derivePrincipal links back to the innermost principal. */
export function unwrapPrincipal(principal: Principal): Principal {
  let current = principal;
  while (principalSources.has(current)) current = principalSources.get(current)!;
  return current;
}

/**
 * The kinds of principal (D156): a user, a party, an agent run, or a
 * runtime provider (D159), which acts as itself with the narrow role its
 * package declares (extensionPrincipal in ./providers). A link is a request
 * that carries a share link and no other credential (#1360): its subject is
 * the link's id, which everyone who holds the link shares.
 */
export type PrincipalKind = 'user' | 'party' | 'agent' | 'extension' | 'link';

/**
 * Whom a principal acts for (D156): its kind and its subject. The engine's
 * principal names the subject alone (D77), and passes as this one, so an
 * absent kind reads as user, as the principal's own does.
 */
export interface ActingFor {
  readonly kind?: PrincipalKind;
  readonly subject: string;
}

/**
 * What one grant reaches (D156): its target row, by its table's type and
 * its key, and the relation paths its role reaches other rows by, by
 * table: { Request: ['unit.contract'] } reaches a request whose unit's
 * contract is the target. The target's own table reaches the target.
 */
export interface GrantReach {
  readonly id: string;
  readonly targetType: string;
  readonly targetId: string;
  readonly reaches: Readonly<Record<string, readonly string[]>>;
}

/**
 * Establishes the caller for a request that requires one; null when there is
 * none. One that sets `readsAuthorization` reads the Authorization header
 * itself and answers a malformed one with its own problem, so the Hono
 * adapter leaves the header to it: it does not run hono/bearer-auth, which
 * answers 400 to a malformed Bearer header, nor set ctx.bearerToken. One
 * that sets `resolvesShareLinks` (shareLinkAuthenticator, #1360) runs on a
 * public route too, for a request that carries the Share-Link header.
 */
export type Authenticator = ((ctx: RequestContext) => Promise<Principal | null>) & {
  readonly readsAuthorization?: boolean;
  readonly resolvesShareLinks?: boolean;
};

/** Whether a request with headers carries a share link that authenticate resolves (#1360). */
export function carriesShareLink(authenticate: Authenticator | undefined, headers: Headers): boolean {
  return authenticate?.resolvesShareLinks === true && headers.has(SHARE_LINK_HEADER);
}

/**
 * The authenticator of a route the router does not mount (D152, D153,
 * D155): authenticate, called for a request alone, with the request's
 * headers, its method and path, and its Bearer token as the Hono adapter
 * reads it. A route that is no operation has no operation spec, path
 * captures or request id of the router's, and an authenticator that reads
 * them reads them empty. The build opened none of these routes to a share
 * link, so a link with no other credential is no caller of theirs (#1360).
 */
export function requestAuthenticator(authenticate: Authenticator): (request: Request) => Promise<Principal | null> {
  return async request => {
    const url = new URL(request.url);
    const header = request.headers.get('authorization') ?? '';
    const bearer = header.startsWith('Bearer ') ? header.slice('Bearer '.length).trim() : '';
    const ctx = {
      requestId: request.headers.get('x-request-id') ?? '',
      method: request.method,
      path: url.pathname,
      headers: request.headers,
      raw: request,
      pathParams: {},
      query: url.searchParams,
      principal: null,
      signal: request.signal,
      ...(bearer !== '' && !authenticate.readsAuthorization ? { bearerToken: bearer } : {}),
    };
    const principal = await authenticate(ctx as unknown as RequestContext);
    return principal?.kind === 'link' ? null : principal;
  };
}

/** Reports whether `held` satisfies `required`; an empty `required` must be satisfied. */
export type PermissionMatcher = (held: readonly string[], required: readonly string[]) => boolean;

/** The permissions both lists grant: each one of either that the other covers. */
export function intersectPermissions(a: readonly string[], b: readonly string[]): string[] {
  const out = new Set<string>();
  for (const p of a) if (b.some(q => covers(q, p))) out.add(p);
  for (const q of b) if (a.some(p => covers(p, q))) out.add(q);
  return [...out];
}

/** Whether a granted permission covers a required one: equal, or the required one nested under it. */
export function covers(granted: string, required: string): boolean {
  return granted === required || required.startsWith(`${granted}.`);
}

/** The default PermissionMatcher: true when `required` is empty or any held permission covers any required one. */
export function hasAnyPermission(held: readonly string[], required: readonly string[]): boolean {
  if (required.length === 0) return true;
  for (const need of required) {
    for (const have of held) {
      if (covers(have, need)) return true;
    }
  }
  return false;
}

/**
 * The permissions of `catalog` that `matcher` grants a caller holding
 * `held`, each asked alone, in catalog's order and once each: the project's
 * own decisions, for a host that hands them to the behaviors' core as a
 * caller's exact permissions (D103). The core holds such a caller to these
 * names by equality, so it admits a permission only when `matcher` was
 * asked about that very permission and granted it. A held permission is
 * not in the result unless `catalog` names it and `matcher` grants it, and
 * a permission `catalog` does not name is one the core refuses: the result
 * can only narrow what `matcher` says, never widen it.
 */
export function matchedPermissions(held: readonly string[], catalog: readonly string[], matcher: PermissionMatcher): readonly string[] {
  const matched: string[] = [];
  for (const permission of catalog) {
    if (permission !== '' && !matched.includes(permission) && matcher(held, [permission])) {
      matched.push(permission);
    }
  }
  return matched;
}

/**
 * Applies an operation's auth requirements to the established principal,
 * throwing 401 or 403. A share link with no other credential reaches an
 * operation the build opened to links (auth.links, #1360) and is no caller
 * of any other, whatever it asks.
 */
export function authorize(principal: Principal | null, auth: OperationAuth, matches: PermissionMatcher = hasAnyPermission): void {
  if (auth.public) return;
  if (principal?.kind === 'link' && auth.links !== true) throw unauthorized();
  if (!auth.required) return;
  if (!principal) throw unauthorized();
  if (!matches(principal.permissions, auth.permissions)) throw forbidden();
}
