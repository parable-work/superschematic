/**
 * Read-only Perceptions API client for standalone applications authenticated
 * with a delegated OIDC Bearer access token (`perceptions:read` scope).
 *
 * Uses standard Web `fetch` only so it runs identically on Bun, Node, Deno,
 * and Cloudflare Workers (`workerd`).
 */

export type PerceptionFilterOp = 'eq' | 'in' | 'contains';

export interface PerceptionFilter {
  readonly column: string;
  readonly op: PerceptionFilterOp;
  readonly value?: unknown;
  readonly values?: readonly unknown[];
}

export type PerceptionSortDirection = 'ASC' | 'DESC';

export interface PerceptionSortTerm {
  readonly column: string;
  readonly dir: PerceptionSortDirection;
}

export interface PerceptionColumn {
  readonly name: string;
  readonly scalarRef: string | null;
  readonly primitive: string;
  readonly sortable: boolean;
}

export interface PerceptionSummary {
  readonly concept: string;
  readonly handle: string;
  readonly entityKey: string;
  readonly sourceSlug: string;
  readonly sourceId: string;
  readonly rootRefId: string;
  readonly idColumn?: string | null;
  readonly labelColumn?: string | null;
  readonly columns: readonly PerceptionColumn[];
  readonly updatedAt?: string | null;
}

export interface PerceptionListResult {
  readonly sourceSlug: string;
  readonly sourceId: string;
  readonly rootRefId: string;
  readonly defaultLevelPath: readonly string[];
  readonly perceptions: readonly PerceptionSummary[];
}

export interface PerceptionLevelSummary {
  readonly key: string;
  readonly name: string;
  readonly path: readonly string[];
}

export interface PerceptionSchemaResult {
  readonly concept: string;
  readonly handle: string;
  readonly entityKey: string;
  readonly sourceSlug: string;
  readonly sourceId: string;
  readonly rootRefId: string;
  readonly idColumn?: string | null;
  readonly labelColumn?: string | null;
  readonly columns: readonly PerceptionColumn[];
  readonly levels: readonly PerceptionLevelSummary[];
  readonly defaultLevelPath: readonly string[];
  readonly updatedAt?: string | null;
}

export interface PerceptionQueryInput {
  readonly q?: string;
  readonly ids?: readonly string[];
  readonly filters?: readonly PerceptionFilter[];
  readonly columns?: readonly string[];
  readonly sort?: readonly PerceptionSortTerm[];
  readonly level?: readonly string[];
  readonly source?: string;
  readonly limit?: number;
  readonly cursor?: string;
}

export interface PerceptionQueryResult<TRow = Record<string, unknown>> {
  readonly concept: string;
  readonly sourceSlug: string;
  readonly idColumn?: string | null;
  readonly labelColumn?: string | null;
  readonly columns: readonly PerceptionColumn[];
  readonly rows: readonly TRow[];
  readonly totalReturned: number;
  readonly nextCursor?: string | null;
  readonly materialized: boolean;
  readonly refreshedAt?: string | null;
}

export interface PerceptionOption<TRow = Record<string, unknown>> {
  readonly value: string;
  readonly label: string;
  readonly row: TRow;
}

export interface PerceptionsClientOptions {
  /** Base origin of the API server (e.g. `https://api.example.com`). */
  readonly apiBaseUrl: string;
  /** Optional custom path prefix. Defaults to `/api/v1/perceptions`. */
  readonly pathPrefix?: string;
  /** Optional custom `fetch` implementation for tests or custom transports. */
  readonly fetch?: typeof globalThis.fetch;
}

export class PerceptionsClientError extends Error {
  readonly status: number;
  readonly code: string;

  constructor(status: number, code: string, message: string) {
    super(message);
    this.name = 'PerceptionsClientError';
    this.status = status;
    this.code = code;
  }
}

const DEFAULT_PATH_PREFIX = '/api/v1/perceptions';
const MAX_IDS_BATCH = 200;

/**
 * Derives the API base URL from an OIDC issuer URL by stripping a trailing
 * `/api/oauth` or `/oauth` mount segment.
 */
export function deriveApiBaseUrlFromIssuer(issuerUrl: string): string {
  const trimmed = issuerUrl.trim().replace(/\/+$/u, '');
  if (trimmed.endsWith('/api/oauth')) {
    return trimmed.slice(0, -'/api/oauth'.length);
  }
  if (trimmed.endsWith('/oauth')) {
    return trimmed.slice(0, -'/oauth'.length);
  }
  return trimmed;
}

export class PerceptionsClient {
  private readonly baseUrl: string;
  private readonly pathPrefix: string;
  private readonly fetchFn: typeof globalThis.fetch;

  constructor(options: PerceptionsClientOptions) {
    const base = options.apiBaseUrl.trim().replace(/\/+$/u, '');
    if (!base) {
      throw new Error('PerceptionsClient requires a non-empty apiBaseUrl');
    }
    this.baseUrl = base;
    this.pathPrefix = (options.pathPrefix ?? DEFAULT_PATH_PREFIX).replace(/\/+$/u, '');
    this.fetchFn = options.fetch ?? globalThis.fetch;
  }

  /** Lists all readable Perception Concepts for the token's Workspace. */
  async list(
    accessToken: string,
    options: { readonly source?: string; readonly signal?: AbortSignal } = {},
  ): Promise<PerceptionListResult> {
    const qs = options.source ? `?source=${encodeURIComponent(options.source)}` : '';
    return this.request<PerceptionListResult>('GET', `${this.pathPrefix}${qs}`, accessToken, undefined, options.signal);
  }

  /** Reads the typed schema and readable Versioned Levels for one Concept. */
  async schema(
    accessToken: string,
    concept: string,
    options: { readonly source?: string; readonly signal?: AbortSignal } = {},
  ): Promise<PerceptionSchemaResult> {
    const qs = options.source ? `?source=${encodeURIComponent(options.source)}` : '';
    return this.request<PerceptionSchemaResult>(
      'GET',
      `${this.pathPrefix}/${encodeURIComponent(concept)}/schema${qs}`,
      accessToken,
      undefined,
      options.signal,
    );
  }

  /** Executes a governed, read-only query against one Concept. */
  async query<TRow = Record<string, unknown>>(
    accessToken: string,
    concept: string,
    input: PerceptionQueryInput = {},
    options: { readonly signal?: AbortSignal } = {},
  ): Promise<PerceptionQueryResult<TRow>> {
    return this.request<PerceptionQueryResult<TRow>>(
      'POST',
      `${this.pathPrefix}/${encodeURIComponent(concept)}/query`,
      accessToken,
      input,
      options.signal,
    );
  }

  /**
   * Convenience helper for dropdowns and typeahead selectors: queries a Concept
   * with optional `q` search text and maps rows to `{ value, label, row }`
   * using the server's inferred `idColumn` and `labelColumn`.
   */
  async searchOptions<TRow extends Record<string, unknown> = Record<string, unknown>>(
    accessToken: string,
    concept: string,
    q?: string,
    options: {
      readonly limit?: number;
      readonly level?: readonly string[];
      readonly filters?: readonly PerceptionFilter[];
      readonly source?: string;
      readonly signal?: AbortSignal;
    } = {},
  ): Promise<readonly PerceptionOption<TRow>[]> {
    const result = await this.query<TRow>(
      accessToken,
      concept,
      {
        ...(q ? { q } : {}),
        ...(options.limit !== undefined ? { limit: options.limit } : {}),
        ...(options.level ? { level: options.level } : {}),
        ...(options.filters ? { filters: options.filters } : {}),
        ...(options.source ? { source: options.source } : {}),
      },
      { signal: options.signal },
    );
    const idCol = result.idColumn ?? result.columns[0]?.name;
    const labelCol = result.labelColumn ?? idCol;
    const out: PerceptionOption<TRow>[] = [];
    for (const row of result.rows) {
      const rawId = idCol ? row[idCol] : undefined;
      if (rawId === undefined || rawId === null) continue;
      const value = String(rawId);
      const rawLabel = labelCol ? row[labelCol] : undefined;
      const label = rawLabel !== undefined && rawLabel !== null && String(rawLabel).length > 0 ? String(rawLabel) : value;
      out.push({ value, label, row });
    }
    return out;
  }

  /**
   * Batch-hydrates Concept rows by foreign-key IDs, chunking requests in
   * batches of 200 and indexing the returned rows by `idColumn`.
   */
  async hydrateByIds<TRow extends Record<string, unknown> = Record<string, unknown>>(
    accessToken: string,
    concept: string,
    ids: readonly string[],
    options: {
      readonly columns?: readonly string[];
      readonly level?: readonly string[];
      readonly source?: string;
      readonly signal?: AbortSignal;
    } = {},
  ): Promise<Map<string, TRow>> {
    const unique = [...new Set(ids.map(id => id.trim()).filter(Boolean))];
    const map = new Map<string, TRow>();
    if (unique.length === 0) {
      return map;
    }
    for (let i = 0; i < unique.length; i += MAX_IDS_BATCH) {
      const chunk = unique.slice(i, i + MAX_IDS_BATCH);
      const result = await this.query<TRow>(
        accessToken,
        concept,
        {
          ids: chunk,
          limit: chunk.length,
          ...(options.columns ? { columns: options.columns } : {}),
          ...(options.level ? { level: options.level } : {}),
          ...(options.source ? { source: options.source } : {}),
        },
        { signal: options.signal },
      );
      const idCol = result.idColumn ?? result.columns[0]?.name;
      if (!idCol) continue;
      for (const row of result.rows) {
        const rawId = row[idCol];
        if (rawId !== undefined && rawId !== null) {
          map.set(String(rawId), row);
        }
      }
    }
    return map;
  }

  private async request<T>(
    method: 'GET' | 'POST',
    path: string,
    accessToken: string,
    body: unknown,
    signal?: AbortSignal,
  ): Promise<T> {
    const token = accessToken.trim();
    if (!token) {
      throw new PerceptionsClientError(401, 'invalid_token', 'an access token is required');
    }
    const headers: Record<string, string> = {
      Authorization: `Bearer ${token}`,
      Accept: 'application/json',
    };
    let serializedBody: string | undefined;
    if (method === 'POST') {
      headers['Content-Type'] = 'application/json';
      serializedBody = JSON.stringify(body ?? {});
    }
    const res = await this.fetchFn(`${this.baseUrl}${path}`, {
      method,
      headers,
      body: serializedBody,
      signal,
    });
    if (!res.ok) {
      let code = 'request_failed';
      let message = `perceptions API returned HTTP ${res.status}`;
      try {
        const errBody = (await res.json()) as { error?: string; error_description?: string; message?: string };
        if (typeof errBody.error === 'string' && errBody.error) code = errBody.error;
        if (typeof errBody.error_description === 'string' && errBody.error_description) {
          message = errBody.error_description;
        } else if (typeof errBody.message === 'string' && errBody.message) {
          message = errBody.message;
        }
      } catch {
        // Non-JSON error body; keep status message.
      }
      throw new PerceptionsClientError(res.status, code, message);
    }
    return (await res.json()) as T;
  }
}

export function createPerceptionsClient(options: PerceptionsClientOptions): PerceptionsClient {
  return new PerceptionsClient(options);
}
