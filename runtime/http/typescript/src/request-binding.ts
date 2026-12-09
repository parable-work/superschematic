import type { Principal } from './auth.js';
import type { RequestContext } from './operation.js';

/*
What one request runs with, resolved for that request alone (#1094, #1097).

A router mounted over one set of implementations and one ORM serves one
database schema as whoever its authenticator establishes. A host that
serves many schemas from one process, behind a gateway that has already
resolved who calls and what they may do, has none of that at startup: it
knows the schema, the caller and the caller's permissions once a request
arrives. So a router may be given a binder (RouterRuntimeOptions.bind,
./hono), which resolves a RequestBinding from the incoming request: the
implementations, the repositories or a transaction over them, and the
caller with the permissions it holds for this request.

The binding is held on the request's own RequestContext (ctx.binding) and
nowhere else, so nothing of one request reaches another: no module state,
and no closure of the router's. The generated router reads the request's
implementations and repositories through requestImplementations and
requestOrm, and the route's end-user step reads its caller.

It fails closed. A router with a binder runs nothing for a request whose
binding did not resolve, and takes the repositories from the binding
alone: never from the router's own options, which may be another schema's.
A binding's caller holds the permissions the binding names and no others,
so a missing set, an empty one and a permission the route does not name
all refuse a route that requires a permission, by the same check an
authenticator's principal goes through (authorize, ./auth).
*/

/** Why a request's binding was refused. */
export type RequestBindingReason =
  /** The router binds its requests, and this one's binding did not resolve to an object. */
  | 'unresolved'
  /** The binding names no implementations, and the router has none of its own. */
  | 'implementations'
  /** The binding names no repositories, which the operation runs through. */
  | 'orm'
  /** The binding's caller names no principal with a subject. */
  | 'caller';

/**
 * The error of a request whose binding was refused: thrown before the
 * operation runs, so the route answers its internal error (or what onError
 * makes of it) and nothing runs as another request's binding in its place.
 */
export class RequestBindingError extends Error {
  readonly reason: RequestBindingReason;

  constructor(reason: RequestBindingReason, message: string) {
    super(message);
    this.name = 'RequestBindingError';
    this.reason = reason;
  }
}

/**
 * A caller resolved outside the runtime for one request (#1097): who
 * calls, and the permissions it holds now, as a gateway's RBAC, policies or
 * delegation grants gave them.
 *
 * The route treats it as it treats a principal its authenticator
 * establishes: the permission gate, a @tableOperation's row rule and
 * reveal permissions, and the caller of a behavior's command all read the
 * one principal it becomes (externalPrincipal).
 */
export interface ExternalCaller {
  /** Who calls: a Principal's members but its permissions, which permissions alone names. */
  readonly principal: Omit<Principal, 'permissions'> & { readonly permissions?: never };
  /**
   * The permissions the caller holds for this request, each by its name,
   * dotted as a route's are: orders covers orders.read, and nothing covers
   * every permission. Absent, null or empty, the caller holds none, and a
   * route that requires a permission refuses it.
   */
  readonly permissions?: readonly string[] | null;
}

/**
 * The transaction of an ORM O: what its transaction hands its function,
 * which holds the ORM's repositories bound to the transaction.
 */
export type TransactionOf<O> = O extends { transaction(fn: (tx: infer Tx) => Promise<any>, ...rest: any[]): any } ? Tx : unknown;

/**
 * What one request runs with (#1094): I is the API's Implementations, O
 * its database's ORM.
 */
export interface RequestBinding<I = unknown, O = unknown> {
  /** The implementations the request's operation is a method of. Absent, the router's own, where it was built with some. */
  readonly implementations?: I;
  /**
   * The repositories the request's table, behavior, graph and row feature
   * operations run through: the ORM opened for the request's schema
   * (createOrm(pool, { schema })). A router that binds its requests takes
   * them from here alone, and refuses an operation that needs them
   * without.
   */
  readonly orm?: O;
  /**
   * A transaction the host opened for the request (orm.transaction), which
   * the operations run on in place of orm: each of them in a savepoint of
   * it, so the host commits or rolls back what the request wrote.
   */
  readonly tx?: TransactionOf<O>;
  /**
   * The request's caller, resolved outside the runtime (#1097). null is no
   * caller, and a route that requires one answers 401. Absent, the
   * router's authenticator establishes the caller, and with no
   * authenticator there is none.
   */
  readonly caller?: ExternalCaller | null;
}

/**
 * The permissions an external set names, each once, in its order. It fails
 * closed: what is no list names none, and a member that is no string, or
 * is empty, is dropped. A name is kept as it is written, so one no route
 * names covers nothing.
 */
export function externalPermissions(set: unknown): string[] {
  const out: string[] = [];
  if (!Array.isArray(set)) return out;
  for (const permission of set) {
    if (typeof permission === 'string' && permission !== '' && !out.includes(permission)) out.push(permission);
  }
  return out;
}

/**
 * The principal an external caller is to a route (#1097): its principal's
 * members with the permissions the caller names, and no others. Whatever
 * permissions the principal carries itself are dropped, never added, so the
 * set is the only source of what the caller may do. Throws
 * RequestBindingError for a caller whose principal has no subject.
 */
export function externalPrincipal(caller: ExternalCaller): Principal {
  const given: unknown = caller === null || typeof caller !== 'object' ? undefined : caller.principal;
  if (given === null || typeof given !== 'object' || typeof (given as { subject?: unknown }).subject !== 'string' || (given as { subject: string }).subject === '') {
    throw new RequestBindingError('caller', "the request binding's caller names no principal with a subject; a request with no caller binds caller: null");
  }
  const { permissions: _own, ...who } = given as Principal;
  return { ...who, permissions: externalPermissions(caller.permissions) };
}

/**
 * bind, refusing a binding that names no implementations: what a router
 * built with none of its own binds its requests with (a generated
 * buildRequestRouter), so a request the host resolved no implementations
 * for runs nothing.
 */
export function bindingImplementations<A extends unknown[], I, O>(
  bind: (...args: A) => RequestBinding<I, O> | Promise<RequestBinding<I, O>>
): (...args: A) => Promise<RequestBinding<I, O>> {
  return async (...args: A) => {
    const binding = await bind(...args);
    if (binding !== null && typeof binding === 'object' && (binding.implementations === undefined || binding.implementations === null)) {
      throw new RequestBindingError('implementations', "the request's binding names no implementations, and the router was built with none of its own");
    }
    return binding;
  };
}

/** What a request's binding is read against: whether the router binds its requests, and what it holds itself. */
export interface RequestBound<O = unknown> {
  readonly bind?: unknown;
  readonly orm?: O;
}

/** The binding of the request ctx serves, or undefined for a router that binds none. */
export function requestBindingOf<I = unknown, O = unknown>(ctx: RequestContext): RequestBinding<I, O> | undefined {
  return ctx.binding as RequestBinding<I, O> | undefined;
}

/** The binding a router that binds its requests resolved for ctx; throws RequestBindingError when it resolved none. */
function resolved(ctx: RequestContext): RequestBinding {
  const binding = ctx.binding;
  if (binding === undefined || binding === null || typeof binding !== 'object') {
    throw new RequestBindingError('unresolved', 'the router binds each request (RouterOptions.bind), and this one has no binding: nothing runs for it');
  }
  return binding;
}

/**
 * The implementations the request ctx serves runs: its binding's, else
 * the router's own, implementations. A router with no binder
 * (options.bind) runs its own. Throws RequestBindingError when the router
 * binds its requests and this one resolved no binding, or names no
 * implementations where the router has none.
 */
export function requestImplementations<I>(ctx: RequestContext, options: RequestBound, implementations: I | undefined): I {
  if (options.bind === undefined) return implementations as I;
  const bound = resolved(ctx).implementations as I | undefined | null;
  const out = bound ?? implementations;
  if (out === undefined || out === null) {
    throw new RequestBindingError('implementations', "the request's binding names no implementations, and the router was built with none of its own");
  }
  return out;
}

/**
 * The repositories the request ctx serves runs through. A router with no
 * binder (options.bind) runs through its own, options.orm. One that binds
 * its requests runs through the binding's transaction, else its ORM, and
 * through nothing else: options.orm may be another schema's, so it never
 * stands in. Throws RequestBindingError when the request resolved no
 * binding, or its binding names neither.
 */
export function requestOrm<O>(ctx: RequestContext, options: RequestBound<O>): O {
  if (options.bind === undefined) return options.orm as O;
  const binding = resolved(ctx);
  const out = (binding.tx ?? binding.orm) as O | undefined | null;
  if (out === undefined || out === null) {
    throw new RequestBindingError('orm', "the request's binding names no repositories (orm or tx), which the operation runs through; the router's own are never used in their place");
  }
  return out;
}
