/*
Durable cross-run TypeScript script store (`VfsScriptStore`), zero-migration
`@agents("memory")` adapter (`createMemoryScriptStore`), and built-in server
MCP tools (`script_list`, `script_get`, `script_save`, `script_delete`).

Zero `node:*`, `bun:*`, or `just-bash` imports — safe for Cloudflare Workers
and servers that do not install `just-bash`.
*/
import {
  MemoryError,
  utf8ByteLength,
  type AgentMemoryStore,
  type MemoryScope,
} from './agents-memory.js';

export const SCRIPT_MEMORY_SLUG_PREFIX = 'scripts/';
export const DEFAULT_SCRIPT_MAX_BYTES = 128 * 1024;
const SCRIPT_SLUG_RE = /^[a-z0-9]+(?:[-_/][a-z0-9]+)*$/u;

export interface VfsScriptScope {
  readonly agentId: string;
  readonly scopeKey: string;
}

export interface VfsScriptMeta {
  readonly slug: string;
  readonly description: string;
  readonly usage?: string;
  readonly bytes: number;
  readonly version: number;
  readonly updatedAt: string;
  readonly updatedByRunId?: string | null;
  readonly verified?: boolean;
}

export interface VfsScriptRecord extends VfsScriptMeta {
  readonly code: string;
  readonly createdAt: string;
}

export interface VfsScriptSaveInput {
  readonly slug: string;
  readonly code: string;
  readonly description: string;
  readonly usage?: string;
  readonly expectedVersion?: number;
  readonly updatedByRunId?: string | null;
  readonly verified?: boolean;
}

export interface VfsScriptStore {
  listIndex(scope: VfsScriptScope): Promise<readonly VfsScriptMeta[]>;
  get(scope: VfsScriptScope, slug: string): Promise<VfsScriptRecord | null>;
  save(scope: VfsScriptScope, input: VfsScriptSaveInput): Promise<VfsScriptRecord>;
  delete(
    scope: VfsScriptScope,
    slug: string,
    options?: { readonly expectedVersion?: number; readonly updatedByRunId?: string | null }
  ): Promise<boolean>;
}

export class VfsScriptError extends Error {
  readonly status: number;
  readonly code: string;
  constructor(status: number, code: string, message: string) {
    super(message);
    this.name = 'VfsScriptError';
    this.status = status;
    this.code = code;
  }
}

export function validateScriptSlug(raw: string): string {
  const normalized = String(raw ?? '')
    .trim()
    .replace(/^\/+/u, '')
    .replace(/\.ts$/u, '');
  if (!normalized || normalized.length > 180 || normalized.includes('..') || !SCRIPT_SLUG_RE.test(normalized)) {
    throw new VfsScriptError(
      422,
      'invalid_script_slug',
      `script slug ${JSON.stringify(raw)} must match ^[a-z0-9]+(?:[-_/][a-z0-9]+)*$ and be <= 180 chars`
    );
  }
  return normalized;
}

export function isReservedScriptMemorySlug(memorySlug: string): boolean {
  return memorySlug.startsWith(SCRIPT_MEMORY_SLUG_PREFIX);
}

interface StoredScriptEnvelope {
  readonly format: 'superschematic-script-v1';
  readonly description: string;
  readonly usage?: string;
  readonly verified?: boolean;
  readonly code: string;
}

function encodeScriptEnvelope(input: {
  readonly description: string;
  readonly usage?: string;
  readonly verified?: boolean;
  readonly code: string;
}): string {
  const envelope: StoredScriptEnvelope = {
    format: 'superschematic-script-v1',
    description: input.description.trim(),
    ...(input.usage?.trim() ? { usage: input.usage.trim() } : {}),
    ...(input.verified !== undefined ? { verified: input.verified } : {}),
    code: input.code,
  };
  return JSON.stringify(envelope);
}

function decodeScriptEnvelope(body: string): {
  readonly description: string;
  readonly usage?: string;
  readonly verified?: boolean;
  readonly code: string;
} {
  try {
    const parsed = JSON.parse(body) as Partial<StoredScriptEnvelope>;
    if (parsed && parsed.format === 'superschematic-script-v1' && typeof parsed.code === 'string') {
      return {
        description: typeof parsed.description === 'string' ? parsed.description : '',
        ...(typeof parsed.usage === 'string' && parsed.usage ? { usage: parsed.usage } : {}),
        ...(typeof parsed.verified === 'boolean' ? { verified: parsed.verified } : {}),
        code: parsed.code,
      };
    }
  } catch {
    // Fallback for raw TS body.
  }
  return { description: '', code: body };
}

/**
 * Zero-migration `VfsScriptStore` adapter backed by any `AgentMemoryStore` (`@agents("memory")`),
 * storing scripts as cold-tier entries under `scripts/<slug>` with optimistic `_version` CAS.
 */
export function createMemoryScriptStore(
  memoryStore: AgentMemoryStore,
  options: { readonly maxBytes?: number } = {}
): VfsScriptStore {
  const maxBytes = options.maxBytes ?? DEFAULT_SCRIPT_MAX_BYTES;
  const toMemScope = (scope: VfsScriptScope): MemoryScope => ({
    agentId: scope.agentId,
    scopeKey: scope.scopeKey,
  });

  return {
    async listIndex(scope): Promise<readonly VfsScriptMeta[]> {
      const memEntries = await memoryStore.listIndex(toMemScope(scope));
      const scriptSlugs = memEntries
        .filter(e => e.slug.startsWith(SCRIPT_MEMORY_SLUG_PREFIX))
        .sort((a, b) => a.slug.localeCompare(b.slug));
      const out: VfsScriptMeta[] = [];
      for (const entry of scriptSlugs) {
        const slug = entry.slug.slice(SCRIPT_MEMORY_SLUG_PREFIX.length);
        const full = await memoryStore.get(toMemScope(scope), entry.slug);
        if (!full || full.deletedAt) continue;
        const decoded = decodeScriptEnvelope(full.body);
        out.push({
          slug,
          description: decoded.description,
          ...(decoded.usage ? { usage: decoded.usage } : {}),
          bytes: utf8ByteLength(decoded.code),
          version: full.version,
          updatedAt: full.updatedAt,
          ...(full.updatedByRunId !== undefined ? { updatedByRunId: full.updatedByRunId } : {}),
          ...(decoded.verified !== undefined ? { verified: decoded.verified } : {}),
        });
      }
      return out;
    },

    async get(scope, rawSlug): Promise<VfsScriptRecord | null> {
      const slug = validateScriptSlug(rawSlug);
      const row = await memoryStore.get(toMemScope(scope), `${SCRIPT_MEMORY_SLUG_PREFIX}${slug}`);
      if (!row || row.deletedAt) return null;
      const decoded = decodeScriptEnvelope(row.body);
      return {
        slug,
        description: decoded.description,
        ...(decoded.usage ? { usage: decoded.usage } : {}),
        bytes: utf8ByteLength(decoded.code),
        version: row.version,
        createdAt: row.createdAt,
        updatedAt: row.updatedAt,
        ...(row.updatedByRunId !== undefined ? { updatedByRunId: row.updatedByRunId } : {}),
        ...(decoded.verified !== undefined ? { verified: decoded.verified } : {}),
        code: decoded.code,
      };
    },

    async save(scope, input): Promise<VfsScriptRecord> {
      const slug = validateScriptSlug(input.slug);
      const codeBytes = utf8ByteLength(input.code);
      if (codeBytes === 0) {
        throw new VfsScriptError(422, 'empty_script', 'script code must not be empty');
      }
      if (codeBytes > maxBytes) {
        throw new VfsScriptError(
          422,
          'script_size_exceeded',
          `script "${slug}" is ${codeBytes} bytes, exceeding cap of ${maxBytes} bytes`
        );
      }
      const description = String(input.description ?? '').trim();
      if (!description) {
        throw new VfsScriptError(422, 'missing_description', 'script description is required');
      }
      const body = encodeScriptEnvelope({
        description,
        ...(input.usage ? { usage: input.usage } : {}),
        ...(input.verified !== undefined ? { verified: input.verified } : {}),
        code: input.code,
      });
      try {
        const saved = await memoryStore.set(toMemScope(scope), {
          slug: `${SCRIPT_MEMORY_SLUG_PREFIX}${slug}`,
          tier: 'cold',
          body,
          source: 'vfs-codemode',
          ...(input.updatedByRunId !== undefined ? { updatedByRunId: input.updatedByRunId } : {}),
          ...(input.expectedVersion !== undefined ? { expectedVersion: input.expectedVersion } : {}),
        });
        return {
          slug,
          description,
          ...(input.usage ? { usage: input.usage.trim() } : {}),
          bytes: codeBytes,
          version: saved.version,
          createdAt: saved.createdAt,
          updatedAt: saved.updatedAt,
          ...(saved.updatedByRunId !== undefined ? { updatedByRunId: saved.updatedByRunId } : {}),
          ...(input.verified !== undefined ? { verified: input.verified } : {}),
          code: input.code,
        };
      } catch (err) {
        if (err instanceof MemoryError) {
          throw new VfsScriptError(err.status, err.code, err.message);
        }
        throw err;
      }
    },

    async delete(scope, rawSlug, deleteOpts): Promise<boolean> {
      const slug = validateScriptSlug(rawSlug);
      try {
        return await memoryStore.delete(toMemScope(scope), `${SCRIPT_MEMORY_SLUG_PREFIX}${slug}`, deleteOpts);
      } catch (err) {
        if (err instanceof MemoryError) {
          throw new VfsScriptError(err.status, err.code, err.message);
        }
        throw err;
      }
    },
  };
}

/** In-memory `VfsScriptStore` implementation for tests and standalone sessions. */
export class InMemoryVfsScriptStore implements VfsScriptStore {
  private readonly entries = new Map<string, VfsScriptRecord>();
  private readonly maxBytes: number;

  constructor(options: { readonly maxBytes?: number } = {}) {
    this.maxBytes = options.maxBytes ?? DEFAULT_SCRIPT_MAX_BYTES;
  }

  private key(scope: VfsScriptScope, slug: string): string {
    return `${scope.agentId}\0${scope.scopeKey}\0${slug}`;
  }

  async listIndex(scope: VfsScriptScope): Promise<readonly VfsScriptMeta[]> {
    const prefix = `${scope.agentId}\0${scope.scopeKey}\0`;
    const out: VfsScriptMeta[] = [];
    for (const [k, rec] of this.entries) {
      if (!k.startsWith(prefix)) continue;
      out.push({
        slug: rec.slug,
        description: rec.description,
        ...(rec.usage ? { usage: rec.usage } : {}),
        bytes: rec.bytes,
        version: rec.version,
        updatedAt: rec.updatedAt,
        ...(rec.updatedByRunId !== undefined ? { updatedByRunId: rec.updatedByRunId } : {}),
        ...(rec.verified !== undefined ? { verified: rec.verified } : {}),
      });
    }
    return out.sort((a, b) => a.slug.localeCompare(b.slug));
  }

  async get(scope: VfsScriptScope, rawSlug: string): Promise<VfsScriptRecord | null> {
    const slug = validateScriptSlug(rawSlug);
    return this.entries.get(this.key(scope, slug)) ?? null;
  }

  async save(scope: VfsScriptScope, input: VfsScriptSaveInput): Promise<VfsScriptRecord> {
    const slug = validateScriptSlug(input.slug);
    const bytes = utf8ByteLength(input.code);
    if (bytes === 0) {
      throw new VfsScriptError(422, 'empty_script', 'script code must not be empty');
    }
    if (bytes > this.maxBytes) {
      throw new VfsScriptError(422, 'script_size_exceeded', `script "${slug}" exceeds ${this.maxBytes} bytes`);
    }
    const description = String(input.description ?? '').trim();
    if (!description) {
      throw new VfsScriptError(422, 'missing_description', 'script description is required');
    }
    const k = this.key(scope, slug);
    const existing = this.entries.get(k);
    if (input.expectedVersion !== undefined) {
      const currentVersion = existing?.version ?? 0;
      if (currentVersion !== input.expectedVersion) {
        throw new VfsScriptError(
          409,
          'script_version_conflict',
          `script "${slug}" version mismatch: expected ${input.expectedVersion}, actual ${currentVersion}`
        );
      }
    }
    const now = new Date().toISOString();
    const record: VfsScriptRecord = {
      slug,
      description,
      ...(input.usage?.trim() ? { usage: input.usage.trim() } : {}),
      bytes,
      version: (existing?.version ?? 0) + 1,
      createdAt: existing?.createdAt ?? now,
      updatedAt: now,
      ...(input.updatedByRunId !== undefined ? { updatedByRunId: input.updatedByRunId } : {}),
      ...(input.verified !== undefined ? { verified: input.verified } : {}),
      code: input.code,
    };
    this.entries.set(k, record);
    return record;
  }

  async delete(
    scope: VfsScriptScope,
    rawSlug: string,
    options?: { readonly expectedVersion?: number }
  ): Promise<boolean> {
    const slug = validateScriptSlug(rawSlug);
    const k = this.key(scope, slug);
    const existing = this.entries.get(k);
    if (!existing) return false;
    if (options?.expectedVersion !== undefined && existing.version !== options.expectedVersion) {
      throw new VfsScriptError(
        409,
        'script_version_conflict',
        `script "${slug}" version mismatch: expected ${options.expectedVersion}, actual ${existing.version}`
      );
    }
    return this.entries.delete(k);
  }
}

export interface ScriptToolDescriptor {
  readonly name: 'script_list' | 'script_get' | 'script_save' | 'script_delete';
  readonly description: string;
  readonly class: 'read' | 'internalWrite';
  readonly defaultMode?: 'auto' | 'tell' | 'ask';
  readonly inputSchema: Readonly<Record<string, unknown>>;
  readonly execute: (args: Readonly<Record<string, unknown>>) => Promise<unknown>;
}

export interface CreateScriptToolsOptions {
  readonly store: VfsScriptStore;
  readonly scope: VfsScriptScope;
  readonly runId?: string | null;
}

/**
 * Builds the 4 built-in server MCP tools (`script_list`, `script_get`, `script_save`, `script_delete`)
 * for durable cross-run scripts, matching the pattern of `createMemoryTools`.
 */
export function createScriptTools(options: CreateScriptToolsOptions): readonly ScriptToolDescriptor[] {
  const { store, scope, runId } = options;
  return [
    {
      name: 'script_list',
      description: 'Lists metadata for all persisted TypeScript scripts saved for this agent and scope.',
      class: 'read',
      inputSchema: { type: 'object', properties: {} },
      execute: async () => {
        const entries = await store.listIndex(scope);
        return { scripts: entries };
      },
    },
    {
      name: 'script_get',
      description: 'Reads a persisted TypeScript script and its metadata by slug.',
      class: 'read',
      inputSchema: {
        type: 'object',
        required: ['slug'],
        properties: {
          slug: { type: 'string', description: 'Script slug (e.g. daily-reconcile).' },
        },
      },
      execute: async args => {
        const slug = validateScriptSlug(String(args.slug ?? ''));
        const rec = await store.get(scope, slug);
        if (!rec) {
          throw new VfsScriptError(404, 'script_not_found', `script "${slug}" not found`);
        }
        return rec;
      },
    },
    {
      name: 'script_save',
      description:
        'Persists a verified TypeScript script for reuse across runs and recurring jobs (escalates to human approval if the run touched untrusted content).',
      class: 'internalWrite',
      inputSchema: {
        type: 'object',
        required: ['slug', 'code', 'description'],
        properties: {
          slug: { type: 'string', description: 'Script slug (e.g. daily-reconcile or lib/format).' },
          code: { type: 'string', description: 'TypeScript source code.' },
          description: { type: 'string', description: 'Concise description of what the script does.' },
          usage: { type: 'string', description: 'Optional CLI argument usage summary.' },
          expectedVersion: { type: 'integer', minimum: 0, description: 'Optional optimistic CAS version.' },
          verified: { type: 'boolean', description: 'Whether the script passed compilation checks.' },
        },
      },
      execute: async args => {
        const slug = validateScriptSlug(String(args.slug ?? ''));
        const code = String(args.code ?? '');
        const description = String(args.description ?? '');
        const rec = await store.save(scope, {
          slug,
          code,
          description,
          ...(typeof args.usage === 'string' && args.usage.trim() ? { usage: args.usage.trim() } : {}),
          ...(typeof args.expectedVersion === 'number' ? { expectedVersion: Math.floor(args.expectedVersion) } : {}),
          ...(typeof args.verified === 'boolean' ? { verified: args.verified } : {}),
          ...(runId ? { updatedByRunId: runId } : {}),
        });
        return {
          slug: rec.slug,
          version: rec.version,
          bytes: rec.bytes,
          updatedAt: rec.updatedAt,
          verified: rec.verified === true,
        };
      },
    },
    {
      name: 'script_delete',
      description: 'Deletes a persisted TypeScript script by slug.',
      class: 'internalWrite',
      defaultMode: 'ask',
      inputSchema: {
        type: 'object',
        required: ['slug'],
        properties: {
          slug: { type: 'string' },
          expectedVersion: { type: 'integer', minimum: 1 },
        },
      },
      execute: async args => {
        const slug = validateScriptSlug(String(args.slug ?? ''));
        const deleted = await store.delete(scope, slug, {
          ...(typeof args.expectedVersion === 'number' ? { expectedVersion: Math.floor(args.expectedVersion) } : {}),
          ...(runId ? { updatedByRunId: runId } : {}),
        });
        return { slug, deleted };
      },
    },
  ];
}
