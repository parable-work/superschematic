import { AsyncLocalStorage } from 'node:async_hooks';
import type { Context, MiddlewareHandler } from 'hono';
import { armSeam, hashConformanceLabel, setConformanceTenant } from './conformance.js';
import { requestIdOf } from './envelope.js';
import { notFound, problemResponse } from './problem.js';

/*
Multi-tenancy runtime primitives (#923): opaque TenantContext with private
symbol branding, AsyncLocalStorage ambient propagation, trusted constructors
for workers and tests, and Hono tenant-resolution middleware.

Only node:async_hooks is imported from node:, matching ./caller so Cloudflare
Workers bundles this module cleanly under nodejs_als. Hono types are imported
with `import type` so the package's root entry has zero runtime Hono dependency.
*/

const TENANT_BRAND = Symbol('superschematic.tenant');
const INTERNAL_CONSTRUCT = Symbol('superschematic.tenant.construct');

const MAX_TENANT_ID_BYTES = 128;
const FORBIDDEN_TENANT_CHARS = new Set([...'/:*?[]@\\'].map(ch => ch.charCodeAt(0)));
const encoder = new TextEncoder();

/** How a TenantContext was established. */
export type TenantResolvedFrom = 'host' | 'path-prefix' | 'issuer-claim' | 'worker' | 'test';

/**
 * Validates that id is a safe tenant identifier: non-empty UTF-8 up to 128
 * bytes, with no control bytes, whitespace, '/', '\\', '..', ':', '*', '?',
 * '[', ']', or '@'.
 */
export function checkTenantId(id: string): void {
  if (typeof id !== 'string') {
    throw new Error(`tenantId must be a string, not ${typeof id}`);
  }
  const bytes = encoder.encode(id);
  if (bytes.length === 0) {
    throw new Error('tenantId must not be empty');
  }
  if (bytes.length > MAX_TENANT_ID_BYTES) {
    throw new Error(`tenantId is ${bytes.length} bytes; maximum is ${MAX_TENANT_ID_BYTES}`);
  }
  if (/\s/u.test(id)) {
    throw new Error('tenantId must not contain whitespace');
  }
  if (id.includes('..')) {
    throw new Error('tenantId must not contain ".."');
  }
  for (let i = 0; i < bytes.length; i++) {
    const b = bytes[i]!;
    if (b < 0x20 || b === 0x7f) {
      throw new Error(`tenantId contains control byte 0x${b.toString(16).padStart(2, '0')}`);
    }
    if (FORBIDDEN_TENANT_CHARS.has(b)) {
      throw new Error(`tenantId contains forbidden character ${JSON.stringify(String.fromCharCode(b))}`);
    }
  }
}

/**
 * Opaque, unforgeable tenant context. Cannot be constructed directly from
 * client input or serialized via JSON.stringify.
 */
export class TenantContext {
  readonly [TENANT_BRAND] = true;
  readonly tenantId: string;
  readonly resolvedFrom: TenantResolvedFrom;
  readonly host?: string;

  constructor(token: symbol, tenantId: string, resolvedFrom: TenantResolvedFrom, host?: string) {
    if (token !== INTERNAL_CONSTRUCT) {
      throw new TypeError('TenantContext cannot be constructed directly from client input');
    }
    checkTenantId(tenantId);
    this.tenantId = tenantId;
    this.resolvedFrom = resolvedFrom;
    if (host !== undefined) {
      this.host = host;
    }
    Object.freeze(this);
  }

  toJSON(): never {
    throw new TypeError('TenantContext is opaque and cannot be serialized as client data');
  }
}

/** Reports whether value is a genuine branded TenantContext instance. */
export function isTenantContext(value: unknown): value is TenantContext {
  return value instanceof TenantContext && (value as unknown as Record<symbol, unknown>)[TENANT_BRAND] === true;
}

/** Thrown when a tenant-scoped operation executes without an active TenantContext or system bypass. */
export class NoTenantError extends Error {
  constructor(message = 'no active tenant context: resolve a TenantContext or run with system bypass') {
    super(message);
    this.name = 'NoTenantError';
  }
}

const tenantStore = new AsyncLocalStorage<TenantContext | undefined>();
const systemBypassStore = new AsyncLocalStorage<boolean>();

/** Runs fn with tenant bound as the active ambient TenantContext. */
export function withTenant<T>(tenant: TenantContext, fn: () => T): T {
  if (!isTenantContext(tenant)) {
    throw new TypeError('withTenant requires a valid TenantContext');
  }
  return tenantStore.run(tenant, fn);
}

/** Returns the active ambient TenantContext, or undefined if none is bound. */
export function currentTenant(): TenantContext | undefined {
  return tenantStore.getStore();
}

/**
 * Runs fn with tenant system bypass enabled and no ambient TenantContext.
 * Reads, updates, and deletes on tenant-scoped tables bypass tenant filtering;
 * inserts still require an explicit TenantContext.
 */
export function withSystemBypass<T>(fn: () => T): T {
  return tenantStore.run(undefined, () => systemBypassStore.run(true, fn));
}

/** Reports whether ambient tenant system bypass is active. */
export function isSystemBypass(): boolean {
  return systemBypassStore.getStore() === true;
}

/** Restores a TenantContext from a claimed tenant-scoped worker message. */
export function restoreWorkerTenantContext(tenantId: string): TenantContext {
  return new TenantContext(INTERNAL_CONSTRUCT, tenantId, 'worker');
}

/** Constructs a TenantContext for tests. */
export function createTestTenantContext(tenantId: string, host?: string): TenantContext {
  return new TenantContext(INTERNAL_CONSTRUCT, tenantId, 'test', host);
}

/** Normalizes a Host header value: trims whitespace, strips :port, lowercases, and drops a trailing dot. */
export function normalizeTenantHost(raw: string): string {
  let host = raw.trim().toLowerCase();
  if (host === '') return '';
  if (host.startsWith('[')) {
    const end = host.indexOf(']');
    if (end >= 0) {
      host = host.slice(0, end + 1);
    }
  } else {
    const colon = host.indexOf(':');
    if (colon >= 0) {
      host = host.slice(0, colon);
    }
  }
  if (host.endsWith('.')) {
    host = host.slice(0, -1);
  }
  return host;
}

function hostFromUrl(rawUrl: string): string {
  try {
    return new URL(rawUrl).host;
  } catch {
    return '';
  }
}

function firstPathSegment(path: string): string {
  const trimmed = path.startsWith('/') ? path.slice(1) : path;
  if (trimmed === '') return '';
  const slash = trimmed.indexOf('/');
  const segment = slash >= 0 ? trimmed.slice(0, slash) : trimmed;
  if (segment === '') return '';
  try {
    return decodeURIComponent(segment);
  } catch {
    return '';
  }
}

/** Options for Hono tenant-resolution middleware. */
export interface TenantMiddlewareOptions {
  readonly mode: 'host' | 'path-prefix' | 'issuer-claim';
  /** Return uniform RFC 9457 404 when no tenant resolves; defaults to true. */
  readonly failClosedOnUnknownHost?: boolean;
  /** Claim name to read in 'issuer-claim' mode; defaults to 'tenant_id'. */
  readonly issuerClaim?: string;
  /** Exact paths that bypass tenant resolution; defaults to ['/healthz', '/readyz']. */
  readonly skipPaths?: readonly string[];
  /** Resolves a normalized hostname to a tenantId in 'host' mode. */
  readonly lookupHost?: (host: string) => Promise<string | null> | string | null;
  /** Resolves a leading path key to a tenantId in 'path-prefix' mode. */
  readonly lookupKey?: (key: string) => Promise<string | null> | string | null;
  /** Extracts the tenantId claim from the request in 'issuer-claim' mode. */
  readonly extractClaim?: (c: Context, claim: string) => Promise<string | null> | string | null;
}

const DEFAULT_SKIP_PATHS: readonly string[] = ['/healthz', '/readyz'];

/**
 * Hono middleware that resolves the active TenantContext before auth, routing,
 * rate limiting, and MCP dispatch. Unknown tenants fail closed with a uniform
 * RFC 9457 404 response by default.
 */
export function tenantMiddleware(options: TenantMiddlewareOptions): MiddlewareHandler {
  const skipPaths = new Set(options.skipPaths ?? DEFAULT_SKIP_PATHS);
  const failClosed = options.failClosedOnUnknownHost !== false;
  const claimName = options.issuerClaim ?? 'tenant_id';

  return async (c, next) => {
    if (skipPaths.has(c.req.path)) {
      return next();
    }

    const seam = armSeam('tenant_resolve');
    let tenantId: string | null = null;
    let resolvedHost: string | undefined;
    let claimedTenant: string | undefined;
    let resolvedCtx: TenantContext | undefined;

    try {
      if (options.mode === 'host') {
        const rawHost = c.req.header('host') ?? hostFromUrl(c.req.url);
        const normalized = normalizeTenantHost(rawHost);
        resolvedHost = normalized !== '' ? normalized : undefined;
        if (normalized !== '' && options.lookupHost) {
          tenantId = await options.lookupHost(normalized);
        }
      } else if (options.mode === 'path-prefix') {
        const key = firstPathSegment(c.req.path);
        if (key !== '' && options.lookupKey) {
          tenantId = await options.lookupKey(key);
        }
      } else if (options.mode === 'issuer-claim') {
        if (options.extractClaim) {
          const claim = await options.extractClaim(c, claimName);
          if (claim !== null && claim !== undefined && claim !== '') {
            claimedTenant = claim;
            tenantId = options.lookupKey ? await options.lookupKey(claim) : claim;
          }
        }
      }

      if (tenantId === null || tenantId === undefined || tenantId === '') {
        seam.record({
          type: 'TenantResolve',
          bound_host_label: resolvedHost ? hashConformanceLabel(resolvedHost) : '',
          ...(claimedTenant ? { claimed_tenant: claimedTenant } : {}),
          resolved_tenant: '',
          verdict: 'deny',
        });
        if (failClosed) {
          return problemResponse(notFound('Not found'), requestIdOf(c.req.raw));
        }
        return next();
      }

      resolvedCtx = new TenantContext(INTERNAL_CONSTRUCT, tenantId, options.mode, resolvedHost);
      setConformanceTenant(tenantId);
      seam.record({
        type: 'TenantResolve',
        bound_host_label: resolvedHost ? hashConformanceLabel(resolvedHost) : '',
        ...(claimedTenant ? { claimed_tenant: claimedTenant } : {}),
        resolved_tenant: tenantId,
        verdict: 'allow',
      });
    } finally {
      seam.close();
    }

    (c as unknown as { set(key: string, value: unknown): void }).set('tenant', resolvedCtx);
    return withTenant(resolvedCtx, () => next());
  };
}
