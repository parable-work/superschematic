import { ErrorCode, HttpProblem, badRequest } from '../problem.js';

/*
The problems the identity runtime answers with, the statuses, codes and
details the Go runtime's identity package answers: RFC 9457 bodies through
the runtime's HttpProblem. A refused input is 400 bad_request with its field
errors in the top-level errors member, as every generated server sends it.
*/

/** The code member of an identity problem's body. */
export const IdentityErrorCode = {
  /** A login, or changePassword's current password, that does not verify, for whatever reason. 401. */
  INVALID_CREDENTIALS: 'invalid_credentials',
  /**
   * A route that needs a caller, without a usable session or API key: none,
   * an unusable Authorization header, a session that is unknown, expired,
   * revoked or idle, an API key that is unknown, expired or revoked, or a
   * user who is disabled. 401.
   */
  UNAUTHORIZED: ErrorCode.UNAUTHORIZED,
  /**
   * The caller lacks the route's permission, grants what they do not hold,
   * or is an API key on a route that acts on its own account. 403.
   */
  FORBIDDEN: ErrorCode.FORBIDDEN,
  /** A cookie request, or a cookie login, the cross-origin check refuses. 403. */
  CROSS_ORIGIN: 'cross_origin',
  /** No user or role has the id, the user has no live API key with it, or the database holds no API key table. 404. */
  NOT_FOUND: ErrorCode.NOT_FOUND,
  /** The login or the role name is taken. 409. */
  CONFLICT: ErrorCode.CONFLICT,
  /**
   * A role's permission, or one an API key names, is not dotted segments of
   * letters, digits, '_' and '-', or an API key names one twice. 422, with
   * the permissions in details.
   */
  INVALID_PERMISSION: 'invalid_permission',
  /** A login whose password verifies for a user who waits for an administrator's approval (D81). 403. */
  PENDING_APPROVAL: 'pending_approval',
  /** approveUser for a user who is not waiting for approval (D81). 409. */
  NOT_PENDING: 'not_pending',
} as const;

export function invalidCredentials(cause?: unknown): HttpProblem {
  return new HttpProblem(401, 'Invalid login or password', { code: IdentityErrorCode.INVALID_CREDENTIALS, cause });
}

/** A pending user's login once the password verifies (D81). */
export function pendingApproval(): HttpProblem {
  return new HttpProblem(403, "The user waits for an administrator's approval", { code: IdentityErrorCode.PENDING_APPROVAL });
}

/** approveUser for a user who is not pending (D81). */
export function notPending(): HttpProblem {
  return new HttpProblem(409, 'The user is not waiting for approval', { code: IdentityErrorCode.NOT_PENDING });
}

export function unauthenticated(cause?: unknown, headers?: Record<string, string>): HttpProblem {
  return new HttpProblem(401, 'Authentication required', {
    code: IdentityErrorCode.UNAUTHORIZED,
    cause,
    ...(headers ? { headers } : {}),
  });
}

export function identityForbidden(message: string, details?: unknown): HttpProblem {
  return new HttpProblem(403, message, { code: IdentityErrorCode.FORBIDDEN, ...(details !== undefined ? { details } : {}) });
}

/** A write to a user who holds permissions the caller does not, listing them. */
export function notCovered(permissions: string[]): HttpProblem {
  return identityForbidden('No one administers a user holding a permission they do not hold', { permissions });
}

/** The 403 of an operation that takes a password on a service without them (IdentityServiceOptions.passwords), the same text in every runtime. */
export const NO_PASSWORDS_MESSAGE = 'This API takes no passwords';

/** The 403 of issueSession for a disabled user, the same text in every runtime. */
export const DISABLED_MESSAGE = 'The user is disabled';

/** The 403 of issueSession on a service whose auth provider signs its users in (#1323), the same text in every runtime. */
export const EXTERNAL_SESSIONS_MESSAGE = 'This API issues no session: its auth provider signs its users in';

// The refusals of the API key operations (D114), the same text in every
// runtime.

/**
 * The 403 of a caller an API key authenticated on a route that acts on its
 * own account: the key routes of the session set, logout and
 * changePassword.
 */
export const SESSION_ONLY_MESSAGE = 'An API key does not act on its own account: sign in with a session';

/** The 403 of a route that acts on the caller's own account, called with an API key or an OAuth token (#695). */
export const OAUTH_TOKEN_NOT_HELD_MESSAGE = 'An API key or an OAuth token does not act on its own account: sign in with a session';

/** The 403 of a createApiKey naming a permission the caller does not hold. */
export const API_KEY_NOT_HELD_MESSAGE = 'An API key names only permissions its user holds';

/** The 404 of an API key operation over a store whose descriptor names no API key table. */
export const NO_API_KEYS_MESSAGE = "API keys are not available: this database's types hold no API key table";

/** The 404 when createApiKey asks for bindings on a store whose API key table omits binding columns. */
export const NO_API_KEY_BINDINGS_MESSAGE = "API key bindings are not available: this database's API key table holds no binding columns";

/** The 404 of a role proposal operation over a store whose descriptor names no role proposal table (#625). */
export const NO_ROLE_PROPOSALS_MESSAGE = "Role proposals are not available: this database's types hold no role proposal table";

/** The 403 when a proposer attempts to approve their own role proposal (#625). */
export const SELF_APPROVAL_MESSAGE = 'The proposer cannot approve their own role proposal';

/** The 409 when approving or denying a role proposal that is already decided (#625). */
export const PROPOSAL_NOT_PENDING_MESSAGE = 'The role proposal is already decided';

export function noApiKeys(cause?: unknown): HttpProblem {
  return new HttpProblem(404, NO_API_KEYS_MESSAGE, { code: IdentityErrorCode.NOT_FOUND, cause });
}

export function noApiKeyBindings(cause?: unknown): HttpProblem {
  return new HttpProblem(404, NO_API_KEY_BINDINGS_MESSAGE, { code: IdentityErrorCode.NOT_FOUND, cause });
}

export function noRoleProposals(cause?: unknown): HttpProblem {
  return new HttpProblem(404, NO_ROLE_PROPOSALS_MESSAGE, { code: IdentityErrorCode.NOT_FOUND, cause });
}

export function proposalNotPending(cause?: unknown): HttpProblem {
  return new HttpProblem(409, PROPOSAL_NOT_PENDING_MESSAGE, { code: IdentityErrorCode.NOT_PENDING, cause });
}

export function crossOrigin(): HttpProblem {
  return new HttpProblem(403, 'Cross-origin request refused', { code: IdentityErrorCode.CROSS_ORIGIN });
}

export function identityNotFound(what: string, cause?: unknown): HttpProblem {
  return new HttpProblem(404, `${what} not found`, { code: IdentityErrorCode.NOT_FOUND, cause });
}

export function identityConflict(message: string): HttpProblem {
  return new HttpProblem(409, message, { code: IdentityErrorCode.CONFLICT });
}

export function invalidPermissions(permissions: readonly string[]): HttpProblem {
  return new HttpProblem(422, "A permission is dotted segments of letters, digits, '_' and '-'", {
    code: IdentityErrorCode.INVALID_PERMISSION,
    details: { permissions: [...permissions] },
  });
}

/** The refusals of an input's fields, answered as one 400. */
export class FieldErrors {
  private readonly errors: Record<string, { validator: string; message: string }[]> = {};

  add(field: string, validator: string, message: string): void {
    (this.errors[field] ??= []).push({ validator, message });
  }

  /** Throws the 400 the fields' refusals are, when there are any. */
  throwIfAny(): void {
    if (Object.keys(this.errors).length > 0) throw badRequest('Validation failed', { extensions: { errors: this.errors } });
  }
}

/** A body that is not the operation's JSON input: 400 bad_request. */
export function bodyRefusal(reason: string): HttpProblem {
  return badRequest(`The body is not the operation's JSON input: ${reason}`);
}
