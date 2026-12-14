// Lazy read-only `/memory/` mount for ./vfs (#942):
// - `/memory/INDEX.tsv`: metadata-only index (never eager-loads cold bodies)
// - `/memory/core.md`: mounted only when core hydration succeeded ('present')
// - `/memory/<slug>.md`: lazy read-only projection backed by DynamicLazyFs
import type { InitialFiles } from 'just-bash/browser';
import {
  formatMemoryIndexTsv,
  hydrateCoreMemory,
  type AgentMemoryStore,
  type CoreMemoryHydrationResult,
  type MemoryScope,
} from '../agents-memory.js';
import { DynamicLazyFs, type DynamicFileRule } from './readonly-fs.js';
import { isReservedScriptMemorySlug } from './scripts-projection.js';

export interface VfsMemoryConfig {
  readonly store: AgentMemoryStore;
  readonly scope: MemoryScope;
  /** Optional pre-computed fail-closed core hydration result (reused without re-fetching). */
  readonly hydration?: CoreMemoryHydrationResult;
}

export interface BuiltVfsMemoryFs {
  readonly fs: DynamicLazyFs;
  readonly hydration: CoreMemoryHydrationResult;
  readonly advertisedPaths: readonly string[];
}

const SLUG_MD_RE = /^\/([a-z0-9]+(?:[-_/][a-z0-9]+)*)\.md$/u;

export async function createVfsMemoryFs(config: VfsMemoryConfig): Promise<BuiltVfsMemoryFs> {
  const hydration = config.hydration ?? (await hydrateCoreMemory(config.store, config.scope));
  const initialFiles: InitialFiles = {};
  const advertisedPaths: string[] = ['/memory/INDEX.tsv'];

  // `/memory/INDEX.tsv` lazily reads metadata only (never eager-loads cold bodies).
  initialFiles['/INDEX.tsv'] = async () => {
    try {
      const entries = (await config.store.listIndex(config.scope)).filter(e => !isReservedScriptMemorySlug(e.slug));
      return formatMemoryIndexTsv(entries);
    } catch {
      return 'slug\ttier\tbytes\tupdatedAt\tsource\n';
    }
  };

  // `/memory/core.md` is mounted strictly when hydration succeeded ('present'); omitted on 'absent' or 'failed'.
  if (hydration.status === 'present') {
    initialFiles['/core.md'] = hydration.body;
    advertisedPaths.push('/memory/core.md');
  }

  // Lazy `/memory/<slug>.md` reads backed by DynamicLazyFs on first `cat`/`grep`.
  const dynamicRules: DynamicFileRule[] = [
    {
      pattern: SLUG_MD_RE,
      load: async match => {
        const slug = match[1];
        if (!slug) return null;
        if (slug === 'core') {
          // Respect fail-closed hydration: if core failed or was absent, do not materialize a bogus core.md.
          return hydration.status === 'present' ? hydration.body : null;
        }
        try {
          const entry = await config.store.get(config.scope, slug);
          if (!entry || entry.deletedAt) return null;
          return entry.body;
        } catch {
          return null;
        }
      },
    },
  ];

  const fs = new DynamicLazyFs(
    initialFiles,
    dynamicRules,
    '/memory is read-only; use memory_set, memory_patch, or memory_delete tools to persist changes'
  );

  return { fs, hydration, advertisedPaths };
}
