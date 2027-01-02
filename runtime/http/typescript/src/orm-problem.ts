import { HttpProblem, badRequest, conflict, forbidden, notFound, refusedCheck, unauthorized, unprocessableEntity } from './problem.js';

/** Also recognizes another bundle's copy of the ORM errors. */
export function repositoryStatus(error: unknown): 403 | 404 | undefined {
  return error instanceof Error ? rowStatus(error.name) : undefined;
}

function rowStatus(name: unknown): 403 | 404 | undefined {
  if (name === 'NotFoundError') return 404;
  if (name === 'AccessRefusedError') return 403;
  return undefined;
}

/** A missing tenant must be answered before calling any custom error mapper. */
export function tenantRefusal(error: unknown): HttpProblem | undefined {
  if (error instanceof Error && error.name === 'NoTenantError') return forbidden('Tenant context is required', { cause: error });
  return undefined;
}

function accessRefusal(error: object, message?: string): HttpProblem {
  const { needs } = error as { needs?: unknown };
  return forbidden(message, { cause: error, ...(typeof needs === 'string' ? { details: { needs } } : {}) });
}

/**
 * Generated routes choose how much of a row error to disclose. Table
 * operations hide row keys, sharing reports the repository's wording,
 * and row features accept structured errors with an optional access level.
 * Leave operation-specific errors and unknown failures to the caller.
 */
export function repositoryProblem(error: unknown, type: string, route: 'table' | 'share' | 'feature'): HttpProblem | undefined {
  if (error instanceof HttpProblem) return error;
  if (error === null || typeof error !== 'object') return undefined;
  const { name, message } = error as { name?: unknown; message?: unknown };
  if (route === 'feature') {
    const detail = typeof message === 'string' ? message : undefined;
    switch (rowStatus(name)) {
      case 404: return notFound(detail || `${type} not found`, { cause: error });
      case 403: return accessRefusal(error, detail);
      default: return undefined;
    }
  }
  if (!(error instanceof Error)) return undefined;
  const table = route === 'table';
  switch (repositoryStatus(error)) {
    case 404: return notFound(`${type} not found`, { cause: error });
    case 403: return forbidden(table ? `${type}: the row is not one the caller's grants reach` : error.message, { cause: error });
  }
  switch (name) {
    case 'NoUserError':
      return unauthorized(undefined, { cause: error });
    case 'VersionConflictError':
      return conflict(table && !error.message ? `${type} conflicts with a concurrent write` : error.message, { cause: error });
    case 'ListLimitError':
      return table
        ? unprocessableEntity(error.message || `${type} list limit exceeded`, { cause: error })
        : new HttpProblem(422, error.message, { cause: error });
    default:
      return tenantRefusal(error);
  }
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

/** An implemented route may report the level the caller lacks, never the row's name. */
export function handlerRefusal(error: unknown, includeAccess: boolean): HttpProblem | undefined {
  return refusedValue(error) ?? refusedCheck(error) ??
    (includeAccess && error instanceof Error && repositoryStatus(error) === 403 ? accessRefusal(error) : undefined);
}
