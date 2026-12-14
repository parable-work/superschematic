// Lazy read-only `/scripts/` mount for `@superschematic/http-runtime/vfs`,
// backed by any `VfsScriptStore` (re-exported from `../agents-scripts.js`).
//
// Zero `node:*` or `bun:*` imports — compatible with Node, Bun, and Cloudflare Workers.
import type { InitialFiles } from 'just-bash/browser';
import {
  createMemoryScriptStore,
  DEFAULT_SCRIPT_MAX_BYTES,
  InMemoryVfsScriptStore,
  isReservedScriptMemorySlug,
  SCRIPT_MEMORY_SLUG_PREFIX,
  validateScriptSlug,
  VfsScriptError,
  type VfsScriptMeta,
  type VfsScriptRecord,
  type VfsScriptSaveInput,
  type VfsScriptScope,
  type VfsScriptStore,
} from '../agents-scripts.js';
import { DynamicLazyFs, type DynamicFileRule } from './readonly-fs.js';

export {
  createMemoryScriptStore,
  DEFAULT_SCRIPT_MAX_BYTES,
  InMemoryVfsScriptStore,
  isReservedScriptMemorySlug,
  SCRIPT_MEMORY_SLUG_PREFIX,
  validateScriptSlug,
  VfsScriptError,
  type VfsScriptMeta,
  type VfsScriptRecord,
  type VfsScriptSaveInput,
  type VfsScriptScope,
  type VfsScriptStore,
};

export interface VfsScriptsConfig {
  readonly store: VfsScriptStore;
  readonly scope: VfsScriptScope;
  /** Optional current run ID stamped on script saves. */
  readonly runId?: string | null;
  /** Optional policy hook invoked before saving/deleting a persistent script (may throw `VfsScriptError` with status 428). */
  readonly beforeMutate?: (op: 'save' | 'delete', slug: string) => Promise<void> | void;
}

export interface BuiltVfsScriptsFs {
  readonly fs: DynamicLazyFs;
  readonly advertisedPaths: readonly string[];
  invalidate(slug?: string): Promise<void>;
}

function sanitizeTsvCell(text: string): string {
  return text.replace(/[\t\r\n]+/gu, ' ').trim();
}

export function formatScriptsIndexTsv(entries: readonly VfsScriptMeta[]): string {
  const rows = ['slug\tversion\tbytes\tupdatedAt\tverified\tdescription'];
  for (const e of entries) {
    rows.push(
      [
        e.slug,
        String(e.version),
        String(e.bytes),
        e.updatedAt,
        e.verified === true ? 'true' : 'false',
        sanitizeTsvCell(e.description),
      ].join('\t')
    );
  }
  return `${rows.join('\n')}\n`;
}

const SLUG_TS_RE = /^\/([a-z0-9]+(?:[-_/][a-z0-9]+)*)\.ts$/u;
const SLUG_META_RE = /^\/([a-z0-9]+(?:[-_/][a-z0-9]+)*)\.meta\.json$/u;

/** Creates the lazy read-only `/scripts/` mount backed by a `VfsScriptStore`. */
export function createVfsScriptsFs(config: VfsScriptsConfig): BuiltVfsScriptsFs {
  const initialFiles: InitialFiles = {};
  const dynamicRules: DynamicFileRule[] = [
    {
      pattern: /^\/INDEX\.tsv$/u,
      load: async () => {
        try {
          const entries = await config.store.listIndex(config.scope);
          return formatScriptsIndexTsv(entries);
        } catch {
          return 'slug\tversion\tbytes\tupdatedAt\tverified\tdescription\n';
        }
      },
    },
    {
      pattern: SLUG_TS_RE,
      load: async match => {
        const slug = match[1];
        if (!slug) return null;
        try {
          const rec = await config.store.get(config.scope, slug);
          return rec ? rec.code : null;
        } catch {
          return null;
        }
      },
    },
    {
      pattern: SLUG_META_RE,
      load: async match => {
        const slug = match[1];
        if (!slug) return null;
        try {
          const rec = await config.store.get(config.scope, slug);
          if (!rec) return null;
          return `${JSON.stringify(
            {
              slug: rec.slug,
              description: rec.description,
              ...(rec.usage ? { usage: rec.usage } : {}),
              bytes: rec.bytes,
              version: rec.version,
              createdAt: rec.createdAt,
              updatedAt: rec.updatedAt,
              ...(rec.updatedByRunId !== undefined ? { updatedByRunId: rec.updatedByRunId } : {}),
              ...(rec.verified !== undefined ? { verified: rec.verified } : {}),
            },
            null,
            2
          )}\n`;
        } catch {
          return null;
        }
      },
    },
  ];

  const fs = new DynamicLazyFs(
    initialFiles,
    dynamicRules,
    '/scripts is read-only; write and test in /tmp/ then use save_script or delete_script to persist changes'
  );

  return {
    fs,
    advertisedPaths: ['/scripts/INDEX.tsv', '/scripts/<slug>.ts', '/scripts/<slug>.meta.json'],
    invalidate: async (slug?: string) => {
      await fs.invalidate('/INDEX.tsv');
      if (slug) {
        const normSlug = slug.replace(/^\/+/u, '').replace(/\.ts$/u, '');
        await fs.invalidate(`/${normSlug}.ts`);
        await fs.invalidate(`/${normSlug}.meta.json`);
      } else {
        await fs.invalidate();
      }
    },
  };
}
