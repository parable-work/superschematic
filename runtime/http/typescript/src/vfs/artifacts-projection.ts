// Lazy read-only `/artifacts/` virtual mount for run attachments & extracted documents.
//
// Security & taint invariants:
// - Strictly read-only (all writes/deletes/mkdirs fail with EROFS).
// - Zero `list()` or `loadText()` calls execute at mount time; both are lazy and cached per session.
// - Never calls `loadText()` for an attachment ID absent from the caller's authorized `list()`.
// - `/artifacts/<id>/meta.json` ALWAYS includes `"untrusted": true`.
// - Every `readFile` / `readFileBuffer` under `/artifacts/` (BOTH first lazy fetch AND every
//   subsequent cached re-read) invokes `onRead` with `untrusted: true` so per-exec taint
//   propagation never misses cached re-reads.
// Zero `node:*` imports — compatible with Node, Bun, and Cloudflare Workers.
import { InMemoryFs, type FsStat } from 'just-bash/browser';
import { ReadOnlyFs } from './readonly-fs.js';

type ReadFileOpts = Parameters<ReadOnlyFs['readFile']>[1];
type DirentList = Awaited<ReturnType<ReadOnlyFs['readdirWithFileTypes']>>;

const textEncoder = new TextEncoder();

export interface VfsArtifactSummary {
  readonly id: string;
  readonly filename: string;
  readonly mediaType: string;
  readonly pageCount?: number | null;
  readonly bytes?: number | null;
  readonly table?: string;
  readonly key?: string;
  readonly caption?: string;
  readonly extraction?: string;
  readonly provenance?: Readonly<Record<string, unknown>>;
}

export interface VfsArtifactTextResult {
  /** Full extracted text (may contain `--- Page N ---` markers if `pages` is not provided). */
  readonly text?: string;
  /** Optional explicit per-page texts (1-indexed via Map or Record<number, string>, or string[] where index 0 = page 1). */
  readonly pages?: readonly string[] | Readonly<Record<number, string>> | ReadonlyMap<number, string>;
  /** Optional metadata overrides / provenance. */
  readonly meta?: Readonly<Record<string, unknown>>;
}

export interface VfsArtifactReadRecord {
  readonly path: string;
  readonly artifactId?: string;
  readonly page?: number;
  readonly durationMs: number;
  readonly bytes: number;
  readonly cached: boolean;
  readonly ok: boolean;
  readonly untrusted: true;
  readonly error?: string;
}

export interface VfsArtifactsConfig {
  /** Lists permission-scoped attachments for this run (called lazily on first access and cached per session). */
  readonly list: () => Promise<readonly VfsArtifactSummary[]> | readonly VfsArtifactSummary[];
  /** Permission-checked attachment loader; called lazily on first read of text/pages and cached per session. */
  readonly loadText: (id: string, page?: number) => Promise<VfsArtifactTextResult | string | null>;
  /** Telemetry hook fired on every artifact read (including cached re-reads so taint propagation ALWAYS fires). */
  readonly onRead?: (record: VfsArtifactReadRecord) => void;
  /** Optional custom EROFS write-refusal reason. */
  readonly readOnlyReason?: string;
}

export interface BuiltVfsArtifactsFs {
  readonly fs: ReadOnlyFs;
  readonly advertisedPaths: readonly string[];
}

const PAGE_MARKER_RE = /^--- Page (\d+) ---$/gmu;
const META_PATH_RE = /^\/([^/]+)\/meta\.json$/u;
const TEXT_PATH_RE = /^\/([^/]+)\/text\.txt$/u;
const PAGES_DIR_RE = /^\/([^/]+)\/pages$/u;
const PAGE_FILE_RE = /^\/([^/]+)\/pages\/(\d+)\.txt$/u;
const ARTIFACT_DIR_RE = /^\/([^/]+)$/u;

function normalizeMountPath(path: string): string {
  const parts = path.split('/').filter(seg => seg.length > 0 && seg !== '.');
  const out: string[] = [];
  for (const seg of parts) {
    if (seg === '..') out.pop();
    else out.push(seg);
  }
  return `/${out.join('/')}`;
}

function isSafeArtifactId(id: string): boolean {
  return typeof id === 'string' && id.length > 0 && id !== '.' && id !== '..' && !/[\\/\0]/u.test(id);
}

function sanitizeTsvCell(value: string): string {
  return value.replace(/[\t\r\n]+/gu, ' ').trim();
}

function byteLengthUtf8(text: string): number {
  return textEncoder.encode(text).byteLength;
}

function enoentError(op: string, path: string): Error {
  return new Error(`ENOENT: no such file or directory, ${op} '${path}'`);
}

function enotdirError(op: string, path: string): Error {
  return new Error(`ENOTDIR: not a directory, ${op} '${path}'`);
}

function eisdirError(op: string, path: string): Error {
  return new Error(`EISDIR: illegal operation on a directory, ${op} '${path}'`);
}

function ensureTrailingNewline(text: string): string {
  if (text.length === 0) return '';
  return text.endsWith('\n') ? text : `${text}\n`;
}

/** Splits `--- Page N ---` marked extracted text into a 1-indexed page map (matching `agents.ts`). */
export function parseExtractedPages(extractedText: string): Map<number, string> | null {
  const markers: { page: number; start: number; bodyStart: number }[] = [];
  PAGE_MARKER_RE.lastIndex = 0;
  let m: RegExpExecArray | null;
  while ((m = PAGE_MARKER_RE.exec(extractedText)) !== null) {
    markers.push({ page: Number(m[1]), start: m.index, bodyStart: m.index + m[0].length });
  }
  if (markers.length === 0) return null;
  const byPage = new Map<number, string>();
  for (let i = 0; i < markers.length; i++) {
    const cur = markers[i]!;
    const next = markers[i + 1];
    byPage.set(cur.page, extractedText.slice(cur.bodyStart, next ? next.start : extractedText.length).trim());
  }
  return byPage;
}

function normalizePagesInput(
  pages: readonly string[] | Readonly<Record<number, string>> | ReadonlyMap<number, string>
): Map<number, string> {
  const map = new Map<number, string>();
  if (Array.isArray(pages)) {
    for (let i = 0; i < pages.length; i++) {
      map.set(i + 1, pages[i] ?? '');
    }
  } else if (pages instanceof Map) {
    for (const [k, v] of pages) {
      if (Number.isInteger(k) && k >= 1 && typeof v === 'string') {
        map.set(k, v);
      }
    }
  } else {
    for (const [k, v] of Object.entries(pages)) {
      const num = Number(k);
      if (Number.isInteger(num) && num >= 1 && typeof v === 'string') {
        map.set(num, v);
      }
    }
  }
  return map;
}

function joinPagesWithMarkers(byPage: ReadonlyMap<number, string>): string {
  const nums = [...byPage.keys()].sort((a, b) => a - b);
  if (nums.length === 0) return '';
  return `${nums.map(p => `--- Page ${p} ---\n${byPage.get(p) ?? ''}`).join('\n\n')}\n`;
}

function formatArtifactsIndexTsv(summaries: readonly VfsArtifactSummary[]): string {
  const header = 'id\tfilename\tmedia_type\tpage_count\tbytes';
  const rows = summaries.map(s => {
    const pageCount = typeof s.pageCount === 'number' && Number.isFinite(s.pageCount) ? String(s.pageCount) : '';
    const bytes = typeof s.bytes === 'number' && Number.isFinite(s.bytes) ? String(s.bytes) : '';
    return [
      sanitizeTsvCell(s.id),
      sanitizeTsvCell(s.filename),
      sanitizeTsvCell(s.mediaType),
      pageCount,
      bytes,
    ].join('\t');
  });
  return `${[header, ...rows].join('\n')}\n`;
}

function formatArtifactMetaJson(summary: VfsArtifactSummary, metaOverride?: Readonly<Record<string, unknown>>): string {
  const payload: Record<string, unknown> = {
    ...(metaOverride ?? {}),
    id: summary.id,
    filename: summary.filename,
    mediaType: summary.mediaType,
    ...(summary.pageCount !== undefined ? { pageCount: summary.pageCount } : {}),
    ...(summary.bytes !== undefined ? { bytes: summary.bytes } : {}),
    ...(summary.table !== undefined ? { table: summary.table } : {}),
    ...(summary.key !== undefined ? { key: summary.key } : {}),
    ...(summary.caption !== undefined ? { caption: summary.caption } : {}),
    ...(summary.extraction !== undefined ? { extraction: summary.extraction } : {}),
    ...(summary.provenance !== undefined ? { provenance: summary.provenance } : {}),
    untrusted: true,
  };
  return `${JSON.stringify(payload, null, 2)}\n`;
}

function formatPageFilename(pageNum: number, totalPages?: number | null): string {
  const width = Math.max(3, totalPages && totalPages > 0 ? String(totalPages).length : 3);
  return `${String(pageNum).padStart(width, '0')}.txt`;
}

type ParsedArtifactPath =
  | { readonly kind: 'root' }
  | { readonly kind: 'index' }
  | { readonly kind: 'dir'; readonly id: string }
  | { readonly kind: 'meta'; readonly id: string }
  | { readonly kind: 'text'; readonly id: string }
  | { readonly kind: 'pagesDir'; readonly id: string }
  | { readonly kind: 'page'; readonly id: string; readonly page: number }
  | { readonly kind: 'unknown' };

function parseArtifactPath(normPath: string): ParsedArtifactPath {
  if (normPath === '/') return { kind: 'root' };
  if (normPath === '/INDEX.tsv') return { kind: 'index' };

  const metaMatch = META_PATH_RE.exec(normPath);
  if (metaMatch && isSafeArtifactId(metaMatch[1]!)) {
    return { kind: 'meta', id: metaMatch[1]! };
  }
  const textMatch = TEXT_PATH_RE.exec(normPath);
  if (textMatch && isSafeArtifactId(textMatch[1]!)) {
    return { kind: 'text', id: textMatch[1]! };
  }
  const pagesDirMatch = PAGES_DIR_RE.exec(normPath);
  if (pagesDirMatch && isSafeArtifactId(pagesDirMatch[1]!)) {
    return { kind: 'pagesDir', id: pagesDirMatch[1]! };
  }
  const pageMatch = PAGE_FILE_RE.exec(normPath);
  if (pageMatch && isSafeArtifactId(pageMatch[1]!)) {
    const pageNum = Number(pageMatch[2]);
    if (Number.isInteger(pageNum) && pageNum >= 1) {
      return { kind: 'page', id: pageMatch[1]!, page: pageNum };
    }
    return { kind: 'unknown' };
  }
  const dirMatch = ARTIFACT_DIR_RE.exec(normPath);
  if (dirMatch && isSafeArtifactId(dirMatch[1]!)) {
    return { kind: 'dir', id: dirMatch[1]! };
  }
  return { kind: 'unknown' };
}

class ArtifactsFs extends ReadOnlyFs {
  private readonly mem: InMemoryFs;
  private readonly createdAt = new Date();
  private listLoaded = false;
  private listInflight: Promise<void> | null = null;
  private summaries: VfsArtifactSummary[] = [];
  private readonly byId = new Map<string, VfsArtifactSummary>();

  // Per-session caches so loadText is not re-invoked unnecessarily.
  private readonly materializedFiles = new Set<string>();
  private readonly statPreMaterialized = new Set<string>();
  private readonly inflightFiles = new Map<string, Promise<boolean>>();
  private readonly fullTextCache = new Map<string, string | null>();
  private readonly fullTextInflight = new Map<string, Promise<string | null>>();
  private readonly pageCache = new Map<string, Map<number, string>>();
  private readonly metaOverrideCache = new Map<string, Readonly<Record<string, unknown>>>();

  constructor(private readonly config: VfsArtifactsConfig) {
    const mem = new InMemoryFs();
    super(
      mem,
      config.readOnlyReason ?? '/artifacts is a read-only attachment mount; use /tmp for scratch files'
    );
    this.mem = mem;
  }

  private async ensureListed(): Promise<void> {
    if (this.listLoaded) return;
    if (this.listInflight) return this.listInflight;
    this.listInflight = (async () => {
      try {
        const raw = await this.config.list();
        const safe: VfsArtifactSummary[] = [];
        for (const item of raw) {
          if (!item || !isSafeArtifactId(item.id)) continue;
          if (this.byId.has(item.id)) continue;
          this.byId.set(item.id, item);
          safe.push(item);
        }
        this.summaries = safe;
        this.listLoaded = true;
      } finally {
        this.listInflight = null;
      }
    })();
    return this.listInflight;
  }

  private getOrCreatePageMap(id: string): Map<number, string> {
    let map = this.pageCache.get(id);
    if (!map) {
      map = new Map<number, string>();
      this.pageCache.set(id, map);
    }
    return map;
  }

  private async writeCachedFile(normPath: string, content: string): Promise<void> {
    const parent = normPath.slice(0, normPath.lastIndexOf('/')) || '/';
    if (parent !== '/' && !(await this.mem.exists(parent))) {
      await this.mem.mkdir(parent, { recursive: true });
    }
    await this.mem.writeFile(normPath, content);
    this.materializedFiles.add(normPath);
  }

  private ingestLoadedResult(
    id: string,
    requestedPage: number | undefined,
    raw: VfsArtifactTextResult | string | null
  ): { fullText?: string; pageText?: string } {
    if (raw === null) return {};

    if (typeof raw === 'string') {
      const parsedPages = parseExtractedPages(raw);
      if (parsedPages && parsedPages.size > 0) {
        const pageMap = this.getOrCreatePageMap(id);
        for (const [p, body] of parsedPages) {
          pageMap.set(p, body);
        }
        if (requestedPage === undefined) {
          return { fullText: raw };
        }
        const hit = parsedPages.get(requestedPage);
        return hit !== undefined ? { pageText: ensureTrailingNewline(hit) } : {};
      }
      if (requestedPage === undefined) {
        this.getOrCreatePageMap(id).set(1, raw);
        return { fullText: raw };
      }
      this.getOrCreatePageMap(id).set(requestedPage, raw);
      return { pageText: ensureTrailingNewline(raw) };
    }

    if (raw.meta) {
      this.metaOverrideCache.set(id, raw.meta);
    }

    let pagesMap: Map<number, string> | null = null;
    if (raw.pages !== undefined) {
      pagesMap = normalizePagesInput(raw.pages);
      const cache = this.getOrCreatePageMap(id);
      for (const [p, body] of pagesMap) {
        cache.set(p, body);
      }
    }

    if (typeof raw.text === 'string') {
      const parsed = parseExtractedPages(raw.text);
      if (parsed && parsed.size > 0) {
        const cache = this.getOrCreatePageMap(id);
        for (const [p, body] of parsed) {
          if (!cache.has(p)) cache.set(p, body);
        }
      } else if (pagesMap === null && requestedPage === undefined) {
        this.getOrCreatePageMap(id).set(1, raw.text);
      } else if (pagesMap === null && requestedPage !== undefined) {
        this.getOrCreatePageMap(id).set(requestedPage, raw.text);
      }
    }

    if (requestedPage === undefined) {
      if (typeof raw.text === 'string') {
        return { fullText: raw.text };
      }
      if (pagesMap) {
        return { fullText: joinPagesWithMarkers(pagesMap) };
      }
      return { fullText: '' };
    }

    const cache = this.pageCache.get(id);
    if (cache?.has(requestedPage)) {
      return { pageText: ensureTrailingNewline(cache.get(requestedPage)!) };
    }
    return {};
  }

  private async fetchFullText(id: string): Promise<string | null> {
    if (this.fullTextCache.has(id)) {
      return this.fullTextCache.get(id) ?? null;
    }
    const existing = this.fullTextInflight.get(id);
    if (existing) return existing;

    const promise = (async () => {
      try {
        const raw = await this.config.loadText(id);
        const ingested = this.ingestLoadedResult(id, undefined, raw);
        const full = ingested.fullText ?? null;
        this.fullTextCache.set(id, full);
        return full;
      } finally {
        this.fullTextInflight.delete(id);
      }
    })();
    this.fullTextInflight.set(id, promise);
    return promise;
  }

  private async fetchPageText(id: string, pageNum: number, summary: VfsArtifactSummary): Promise<{ content: string | null; fromCache: boolean }> {
    if (pageNum < 1) return { content: null, fromCache: false };
    if (typeof summary.pageCount === 'number' && summary.pageCount >= 0 && pageNum > summary.pageCount) {
      return { content: null, fromCache: false };
    }

    const existingMap = this.pageCache.get(id);
    if (existingMap?.has(pageNum)) {
      return { content: ensureTrailingNewline(existingMap.get(pageNum)!), fromCache: true };
    }

    // If full text was already fetched and didn't include this page, avoid redundant fetch.
    if (this.fullTextCache.has(id)) {
      return { content: null, fromCache: true };
    }

    const raw = await this.config.loadText(id, pageNum);
    const ingested = this.ingestLoadedResult(id, pageNum, raw);
    if (ingested.pageText !== undefined) {
      return { content: ingested.pageText, fromCache: false };
    }
    return { content: null, fromCache: false };
  }

  private async materializeFile(
    normPath: string,
    parsed: ParsedArtifactPath
  ): Promise<{ exists: boolean; fromCache: boolean }> {
    if (this.materializedFiles.has(normPath)) {
      const fromStatOnly = this.statPreMaterialized.delete(normPath);
      return { exists: true, fromCache: !fromStatOnly };
    }

    const existing = this.inflightFiles.get(normPath);
    if (existing) {
      const ok = await existing;
      return { exists: ok, fromCache: false };
    }

    let servedFromCache = false;
    const promise = (async (): Promise<boolean> => {
      try {
        await this.ensureListed();
        if (parsed.kind === 'index') {
          const tsv = formatArtifactsIndexTsv(this.summaries);
          await this.writeCachedFile(normPath, tsv);
          return true;
        }
        if (parsed.kind === 'meta') {
          const summary = this.byId.get(parsed.id);
          if (!summary) return false;
          const json = formatArtifactMetaJson(summary, this.metaOverrideCache.get(parsed.id));
          await this.writeCachedFile(normPath, json);
          return true;
        }
        if (parsed.kind === 'text') {
          const summary = this.byId.get(parsed.id);
          if (!summary) return false;
          servedFromCache = this.fullTextCache.has(parsed.id);
          const full = await this.fetchFullText(parsed.id);
          if (full === null) return false;
          await this.writeCachedFile(normPath, full);
          return true;
        }
        if (parsed.kind === 'page') {
          const summary = this.byId.get(parsed.id);
          if (!summary) return false;
          const res = await this.fetchPageText(parsed.id, parsed.page, summary);
          servedFromCache = res.fromCache;
          if (res.content === null) return false;
          await this.writeCachedFile(normPath, res.content);
          return true;
        }
        return false;
      } finally {
        this.inflightFiles.delete(normPath);
      }
    })();

    this.inflightFiles.set(normPath, promise);
    const exists = await promise;
    return { exists, fromCache: servedFromCache };
  }

  private makeDirStat(): FsStat {
    return {
      isFile: false,
      isDirectory: true,
      isSymbolicLink: false,
      mode: 0o555,
      size: 0,
      mtime: this.createdAt,
    };
  }

  private makeFileStat(size: number): FsStat {
    return {
      isFile: true,
      isDirectory: false,
      isSymbolicLink: false,
      mode: 0o444,
      size,
      mtime: this.createdAt,
    };
  }

  private emitRead(
    normPath: string,
    parsed: ParsedArtifactPath,
    startedAt: number,
    bytes: number,
    cached: boolean,
    ok: boolean,
    error?: string
  ): void {
    const artifactId =
      parsed.kind === 'meta' || parsed.kind === 'text' || parsed.kind === 'page' ? parsed.id : undefined;
    const page = parsed.kind === 'page' ? parsed.page : undefined;
    this.config.onRead?.({
      path: `/artifacts${normPath}`,
      ...(artifactId !== undefined ? { artifactId } : {}),
      ...(page !== undefined ? { page } : {}),
      durationMs: Date.now() - startedAt,
      bytes,
      cached,
      ok,
      untrusted: true,
      ...(error !== undefined ? { error } : {}),
    });
  }

  override async exists(path: string): Promise<boolean> {
    const norm = normalizeMountPath(path);
    const parsed = parseArtifactPath(norm);
    if (parsed.kind === 'root') return true;
    if (parsed.kind === 'unknown') return false;

    await this.ensureListed();
    if (parsed.kind === 'index') return true;
    if (parsed.kind === 'dir' || parsed.kind === 'pagesDir' || parsed.kind === 'meta' || parsed.kind === 'text') {
      return this.byId.has(parsed.id);
    }
    if (parsed.kind === 'page') {
      const summary = this.byId.get(parsed.id);
      if (!summary) return false;
      if (this.materializedFiles.has(norm)) return true;
      if (typeof summary.pageCount === 'number') {
        return parsed.page >= 1 && parsed.page <= summary.pageCount;
      }
      const res = await this.materializeFile(norm, parsed);
      if (res.exists && !res.fromCache) {
        this.statPreMaterialized.add(norm);
      }
      return res.exists;
    }
    return false;
  }

  override async stat(path: string): Promise<FsStat> {
    const norm = normalizeMountPath(path);
    const parsed = parseArtifactPath(norm);
    if (parsed.kind === 'root') return this.makeDirStat();
    if (parsed.kind === 'unknown') throw enoentError('stat', path);

    await this.ensureListed();
    if (this.materializedFiles.has(norm)) {
      return this.mem.stat(norm);
    }
    if (parsed.kind === 'index') {
      return this.makeFileStat(byteLengthUtf8(formatArtifactsIndexTsv(this.summaries)));
    }
    if (parsed.kind === 'dir' || parsed.kind === 'pagesDir') {
      if (!this.byId.has(parsed.id)) throw enoentError('stat', path);
      return this.makeDirStat();
    }
    if (parsed.kind === 'meta') {
      const summary = this.byId.get(parsed.id);
      if (!summary) throw enoentError('stat', path);
      return this.makeFileStat(byteLengthUtf8(formatArtifactMetaJson(summary, this.metaOverrideCache.get(parsed.id))));
    }
    if (parsed.kind === 'text') {
      const summary = this.byId.get(parsed.id);
      if (!summary) throw enoentError('stat', path);
      // Do NOT call loadText() on stat/ls so browsing remains strictly lazy.
      const estSize = typeof summary.bytes === 'number' && summary.bytes >= 0 ? summary.bytes : 0;
      return this.makeFileStat(estSize);
    }
    if (parsed.kind === 'page') {
      const summary = this.byId.get(parsed.id);
      if (!summary) throw enoentError('stat', path);
      if (typeof summary.pageCount === 'number') {
        if (parsed.page < 1 || parsed.page > summary.pageCount) {
          throw enoentError('stat', path);
        }
        return this.makeFileStat(0);
      }
      const res = await this.materializeFile(norm, parsed);
      if (!res.exists) throw enoentError('stat', path);
      if (!res.fromCache) this.statPreMaterialized.add(norm);
      return this.mem.stat(norm);
    }
    throw enoentError('stat', path);
  }

  override async lstat(path: string): Promise<FsStat> {
    return this.stat(path);
  }

  override async readdir(path: string): Promise<string[]> {
    const entries = await this.readdirWithFileTypes(path);
    return entries.map(e => e.name);
  }

  override async readdirWithFileTypes(path: string): Promise<DirentList> {
    const norm = normalizeMountPath(path);
    const parsed = parseArtifactPath(norm);

    await this.ensureListed();

    if (parsed.kind === 'root') {
      const entries: DirentList = [
        { name: 'INDEX.tsv', isFile: true, isDirectory: false, isSymbolicLink: false },
        ...this.summaries
          .map(s => s.id)
          .sort()
          .map(id => ({ name: id, isFile: false, isDirectory: true, isSymbolicLink: false })),
      ];
      return entries;
    }

    if (parsed.kind === 'dir') {
      if (!this.byId.has(parsed.id)) throw enoentError('scandir', path);
      return [
        { name: 'meta.json', isFile: true, isDirectory: false, isSymbolicLink: false },
        { name: 'pages', isFile: false, isDirectory: true, isSymbolicLink: false },
        { name: 'text.txt', isFile: true, isDirectory: false, isSymbolicLink: false },
      ];
    }

    if (parsed.kind === 'pagesDir') {
      const summary = this.byId.get(parsed.id);
      if (!summary) throw enoentError('scandir', path);
      const names = new Set<string>();
      if (typeof summary.pageCount === 'number' && summary.pageCount > 0) {
        for (let p = 1; p <= summary.pageCount; p++) {
          names.add(formatPageFilename(p, summary.pageCount));
        }
      }
      const cachedPages = this.pageCache.get(parsed.id);
      if (cachedPages) {
        const maxPage = Math.max(summary.pageCount ?? 0, ...cachedPages.keys());
        for (const p of cachedPages.keys()) {
          names.add(formatPageFilename(p, maxPage));
        }
      }
      return [...names]
        .sort()
        .map(name => ({ name, isFile: true, isDirectory: false, isSymbolicLink: false }));
    }

    if (parsed.kind === 'index' || parsed.kind === 'meta' || parsed.kind === 'text' || parsed.kind === 'page') {
      if (await this.exists(norm)) throw enotdirError('scandir', path);
      throw enoentError('scandir', path);
    }

    throw enoentError('scandir', path);
  }

  override async readFile(path: string, options?: ReadFileOpts): Promise<string> {
    const norm = normalizeMountPath(path);
    const parsed = parseArtifactPath(norm);
    const startedAt = Date.now();

    if (parsed.kind === 'root' || parsed.kind === 'dir' || parsed.kind === 'pagesDir') {
      if (await this.exists(norm)) throw eisdirError('read', path);
      throw enoentError('open', path);
    }
    if (parsed.kind === 'unknown') {
      throw enoentError('open', path);
    }

    try {
      const { exists, fromCache } = await this.materializeFile(norm, parsed);
      if (!exists) {
        throw enoentError('open', path);
      }
      const content = await this.mem.readFile(norm, options);
      this.emitRead(norm, parsed, startedAt, byteLengthUtf8(content), fromCache, true);
      return content;
    } catch (err) {
      const msg = err instanceof Error ? err.message : String(err);
      if (!msg.startsWith('ENOENT:')) {
        this.emitRead(norm, parsed, startedAt, 0, false, false, msg);
      }
      throw err;
    }
  }

  override async readFileBuffer(path: string): Promise<Uint8Array> {
    const norm = normalizeMountPath(path);
    const parsed = parseArtifactPath(norm);
    const startedAt = Date.now();

    if (parsed.kind === 'root' || parsed.kind === 'dir' || parsed.kind === 'pagesDir') {
      if (await this.exists(norm)) throw eisdirError('read', path);
      throw enoentError('open', path);
    }
    if (parsed.kind === 'unknown') {
      throw enoentError('open', path);
    }

    try {
      const { exists, fromCache } = await this.materializeFile(norm, parsed);
      if (!exists) {
        throw enoentError('open', path);
      }
      const buf = await this.mem.readFileBuffer(norm);
      this.emitRead(norm, parsed, startedAt, buf.byteLength, fromCache, true);
      return buf;
    } catch (err) {
      const msg = err instanceof Error ? err.message : String(err);
      if (!msg.startsWith('ENOENT:')) {
        this.emitRead(norm, parsed, startedAt, 0, false, false, msg);
      }
      throw err;
    }
  }

  override async realpath(path: string): Promise<string> {
    const norm = normalizeMountPath(path);
    if (!(await this.exists(norm))) {
      throw enoentError('realpath', path);
    }
    return norm;
  }

  override getAllPaths(): string[] {
    const paths = new Set<string>(['/', '/INDEX.tsv', ...this.mem.getAllPaths()]);
    if (this.listLoaded) {
      for (const s of this.summaries) {
        paths.add(`/${s.id}`);
        paths.add(`/${s.id}/meta.json`);
        paths.add(`/${s.id}/text.txt`);
        paths.add(`/${s.id}/pages`);
      }
    }
    return [...paths].sort();
  }
}

/**
 * Builds a lazy, strictly read-only `/artifacts/` virtual filesystem over
 * permission-scoped run attachments and extracted document text.
 */
export function createVfsArtifactsFs(config: VfsArtifactsConfig): BuiltVfsArtifactsFs {
  const fs = new ArtifactsFs(config);
  return {
    fs,
    advertisedPaths: [
      '/artifacts/INDEX.tsv',
      '/artifacts/<id>/meta.json',
      '/artifacts/<id>/text.txt',
      '/artifacts/<id>/pages/001.txt',
    ],
  };
}
