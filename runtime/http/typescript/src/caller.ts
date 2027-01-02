import { AsyncLocalStorage } from 'node:async_hooks';
import type { ActingFor, GrantReach, Principal, PrincipalKind } from './auth.js';
import type { RequestContext } from './operation.js';
import { refuseMembersPrincipal } from './share.js';

/*
The caller of the operation being run (D87). A generated router runs each
operation's implementation and each @manualRouteRegistration handler within
its caller, the principal its route established, and an ORM opened with no
user of its own (Deps.orm) acts as that caller: createdBy, updatedBy and
deletedBy record who called, with no orm.as(ctx.principal) in the handler.
A job, a worker, and anything else outside a mounted operation runs within
no caller. Note that on a streaming manual route, ReadableStream callbacks
(such as pull/cancel) that execute lazily after the handler returns run
outside the synchronous withCaller scope and must capture and re-enter
caller context with withCaller if they touch Deps.orm.

The caller is also whom the reads of the operation keep to (D156): an
@audience table's rows the caller is in the audience of, and for a party
or an agent run, the rows its grants reach. So the store holds the whole
principal as access needs it (currentAccess), and an operation with no
principal (including a public/unauthenticated route or manual route, where
withCaller(null, ...) binds ANONYMOUS) runs within an anonymous caller, who
sees only the rows everyone may: that is not the same as running outside
any operation, as a job does, which sees every row.

The caller travels in AsyncLocalStorage, which Bun and Node.js have and a
Worker has under the nodejs_als compatibility flag, which every Worker
version of a server names (D64, amended).
*/

/** Who an operation runs for: a principal, as ctx.principal holds one. */
export interface Caller {
  readonly subject: string;
  readonly kind?: PrincipalKind;
  readonly actingFor?: ActingFor;
  readonly grants?: readonly GrantReach[];
  readonly teams?: readonly string[];
  readonly guest?: boolean;
  readonly links?: readonly string[];
}

/**
 * The caller of the operation being run, as the reads hold it (D156): its
 * subject, its kind and whom it acts for, and the grants it calls through,
 * or no subject for an operation with no principal.
 */
export interface AccessCaller {
  readonly subject?: string;
  readonly kind: PrincipalKind;
  readonly actingFor?: ActingFor;
  readonly grants?: readonly GrantReach[];
  /** The teams the caller belongs to, by their ids (#735): an audience that names one admits it. */
  readonly teams?: readonly string[];
  /** Whether the caller is a guest, or an agent run that acts for one (#1360): a row open to everyone leaves it out. */
  readonly guest?: boolean;
  /**
   * Whether nothing says if the caller is a guest: an ORM opened with a
   * user's id alone, which is held as a guest wherever there may be one
   * (#1360), or a behavior's caller where no principal is named (#1260).
   * Neither is a member (isMember).
   */
  readonly unmarked?: boolean;
  /** The share links resolved for the request (#1360), by their ids: an audience that names one admits the caller. */
  readonly links?: readonly string[];
}

/**
 * Whether caller is one of the members everyone means on a table that has
 * public rows or links (#1360): signed in, no guest and no link alone. An id
 * alone, which nothing says the standing of, is not.
 */
export function isMember(caller: AccessCaller): boolean {
  return caller.subject !== undefined && caller.subject !== '' && caller.kind !== 'link' && !caller.guest && !caller.unmarked;
}

const callers = new AsyncLocalStorage<AccessCaller>();
const bridgedPrincipals = new AsyncLocalStorage<Principal | undefined>();

/** The anonymous caller: an operation with no principal. */
const ANONYMOUS: AccessCaller = Object.freeze({ kind: 'user' });

/** The access caller of a principal, or the anonymous one for none. Throws ReservedPrincipalError for one that claims the members' id. */
export function accessCallerOf(caller: Caller | null | undefined): AccessCaller {
  if (!caller) return ANONYMOUS;
  refuseMembersPrincipal(caller);
  return {
    subject: caller.subject,
    kind: caller.kind ?? 'user',
    ...(caller.actingFor ? { actingFor: caller.actingFor } : {}),
    ...(caller.grants ? { grants: caller.grants } : {}),
    ...(caller.teams && caller.teams.length > 0 ? { teams: caller.teams } : {}),
    ...(caller.guest ? { guest: true } : {}),
    ...(caller.links && caller.links.length > 0 ? { links: caller.links } : {}),
  };
}

/**
 * Runs fn within caller, the principal of the request it serves, or within
 * ANONYMOUS for null/undefined (so a public/unauthenticated route never
 * falls back to ambient/system access): an ORM opened with no user acts as
 * the caller in everything fn runs, awaits and starts, and its reads keep
 * to what the caller may see. Streaming ReadableStream callbacks that run
 * lazily after fn returns must capture and re-enter withCaller if they
 * touch deps.orm.
 */
export function withCaller<T>(caller: Caller | null | undefined, fn: () => T): T {
  return callers.run(accessCallerOf(caller), fn);
}

/** The subject of the caller of the operation being run, or undefined outside one or for an anonymous one. */
export function currentCaller(): string | undefined {
  return callers.getStore()?.subject;
}

/** The caller of the operation being run as the reads hold it (D156), or undefined outside any operation. */
export function currentAccess(): AccessCaller | undefined {
  return callers.getStore();
}

/**
 * Who is calling, as one text: the principal's subject and the calling
 * service's deployable the gate established, as JSON, null for each it did
 * not. A confirmation is bound to it (D93), and a webhook subscription's
 * subscriber holds it (#1106, #821).
 */
export function callerKeyOf(ctx: Pick<RequestContext, 'principal' | 'serviceCaller'>): string {
  return JSON.stringify([ctx.principal?.subject ?? null, ctx.serviceCaller?.deployable ?? null]);
}

/**
 * Binds an already-verified Principal to an in-process router dispatch (such as
 * `createRouterMcpBridge` calling Hono `app.fetch` on behalf of an authenticated
 * agent run). Never populated on external HTTP requests, and cleared by `runRoute`
 * before executing operation handlers so nested fetches never inherit it.
 */
export function withBridgedPrincipal<T>(principal: Principal | null | undefined, fn: () => T): T {
  return bridgedPrincipals.run(principal ?? undefined, fn);
}

/** Returns the in-process bridged Principal for the active dispatch, if any. */
export function currentBridgedPrincipal(): Principal | undefined {
  return bridgedPrincipals.getStore();
}
