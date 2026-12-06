// Pure-TypeScript `/tmp/` spill management, smart previews, byte-quota enforcement,
// and checkpoint snapshot export/restore for `./vfs` sessions.
// Zero `node:*` imports — compatible with Node, Bun, and Cloudflare Workers.
import type { InMemoryFs } from 'just-bash/browser';

const textEncoder = new TextEncoder();

export const DEFAULT_MAX_SPILL_FILES = 8;
export const DEFAULT_MAX_SPILL_BYTES = 2 * 1024 * 1024;
export const DEFAULT_MAX_TMP_BYTES = 6 * 1024 * 1024;
export const DEFAULT_SNAPSHOT_MAX_FILE_BYTES = 32_768;
export const DEFAULT_SNAPSHOT_MAX_TOTAL_BYTES = 128 * 1024;

const ENVELOPE_ARRAY_KEYS = ['items', 'data', 'results', 'records', 'rows'] as const;

export interface VfsTmpSnapshotFile {
  readonly path: string;
  readonly content: string;
  readonly bytes: number;
}

export interface ExportTmpSnapshotOptions {
  /** Maximum total UTF-8 bytes across all exported files (default: `128 * 1024`). */
  readonly maxTotalBytes?: number;
  /** Maximum UTF-8 bytes for any single exported file (default: `32_768`). */
  readonly maxFileBytes?: number;
  /** Whether to include spill files (`/tmp/_out/*` and `/tmp/out-*`); default `false`. */
  readonly includeSpills?: boolean;
  /** Additional `/tmp/...` paths or directory prefixes to skip. */
  readonly excludePaths?: readonly string[];
  /** Explicit paths or directory prefixes marked untrusted (always skipped). */
  readonly untrustedPaths?: ReadonlySet<string> | readonly string[];
}

export interface SpillPreviewOptions {
  /** Exact `/tmp/...` file path where full output was saved. */
  readonly path: string;
  /** Optional soft cap on total preview characters. */
  readonly maxPreviewChars?: number;
  /** Max lines included for text/JSONL previews (default: `10`). */
  readonly maxPreviewLines?: number;
  /** Max characters for sample JSON items (default: `360`). */
  readonly maxSampleChars?: number;
}

export interface VfsSpillManagerOptions {
  /** Max spill files kept in `/tmp/` before oldest-first FIFO eviction (default: `8`; `0` disables). */
  readonly maxSpillFiles?: number;
  /** Max UTF-8 bytes written to any single spill file (default: `2 * 1024 * 1024`). */
  readonly maxSpillBytes?: number;
  /** Max total UTF-8 bytes across ALL spill files in `/tmp/` (default: `6 * 1024 * 1024`). */
  readonly maxTmpBytes?: number;
}

export interface SpillWriteResult {
  readonly path: string;
  readonly bytes: number;
  readonly truncatedToMaxSpillBytes: boolean;
  readonly isJson: boolean;
  readonly evictedPaths: readonly string[];
}

export interface SpillAndFormatResult {
  readonly preview: string;
  readonly spill: SpillWriteResult;
}

interface SpillEntry {
  readonly relPath: string;
  readonly fullPath: string;
  readonly bytes: number;
}

export function byteLengthUtf8(text: string): number {
  return textEncoder.encode(text).byteLength;
}

export function sliceUtf8Bytes(text: string, maxBytes: number): string {
  if (maxBytes <= 0) return '';
  if (byteLengthUtf8(text) <= maxBytes) return text;
  let lo = 0;
  let hi = text.length;
  while (lo < hi) {
    const mid = Math.ceil((lo + hi) / 2);
    if (byteLengthUtf8(text.slice(0, mid)) <= maxBytes) lo = mid;
    else hi = mid - 1;
  }
  return text.slice(0, lo);
}

function isPlainObject(val: unknown): val is Record<string, unknown> {
  return val !== null && typeof val === 'object' && !Array.isArray(val);
}

function countLines(text: string): number {
  if (text.length === 0) return 0;
  let count = 0;
  for (let i = 0; i < text.length; i++) {
    if (text.charCodeAt(i) === 10) count++;
  }
  return text.endsWith('\n') ? count : count + 1;
}

function tryParseJsonStructured(text: string): { readonly ok: true; readonly value: unknown } | { readonly ok: false } {
  const trimmed = text.trim();
  if (!trimmed || (trimmed[0] !== '{' && trimmed[0] !== '[')) {
    return { ok: false };
  }
  try {
    return { ok: true, value: JSON.parse(trimmed) };
  } catch {
    return { ok: false };
  }
}

function summarizeKeys(keys: readonly string[], limit = 20): string {
  if (keys.length === 0) return '(none)';
  if (keys.length <= limit) return keys.join(', ');
  return `${keys.slice(0, limit).join(', ')} (+${keys.length - limit} more)`;
}

function trimSample(raw: string, maxChars: number): string {
  if (raw.length <= maxChars) return raw;
  const keep = Math.max(20, maxChars - 3);
  return `${raw.slice(0, keep)}...`;
}

function findPreviewArrayField(obj: Record<string, unknown>): string | null {
  for (const key of ENVELOPE_ARRAY_KEYS) {
    if (Array.isArray(obj[key])) return key;
  }
  for (const key of Object.keys(obj)) {
    if (Array.isArray(obj[key])) return key;
  }
  return null;
}

/**
 * Formats a compact, actionable preview for oversized output spilled to `/tmp/`.
 * Detects JSON arrays, JSON objects (including envelope array fields), JSONL, and plain text.
 */
export function formatSpillPreview(content: string, opts: SpillPreviewOptions): string {
  const bytes = byteLengthUtf8(content);
  const lines = countLines(content);
  const maxPreviewLines = Math.max(1, opts.maxPreviewLines ?? 10);
  const maxSampleChars = Math.max(40, opts.maxSampleChars ?? 360);

  const header = `[Output spilled to ${opts.path} (${bytes} bytes, ${lines} ${lines === 1 ? 'line' : 'lines'})]`;
  const bodyLines: string[] = [];
  let hint: string;

  const parsed = tryParseJsonStructured(content);
  if (parsed.ok) {
    if (Array.isArray(parsed.value)) {
      const arr = parsed.value;
      bodyLines.push(`Format: JSON array (${arr.length} ${arr.length === 1 ? 'item' : 'items'})`);
      if (arr.length > 0) {
        const first = arr[0];
        if (isPlainObject(first)) {
          bodyLines.push(`Item keys: ${summarizeKeys(Object.keys(first))}`);
        }
        bodyLines.push(`Sample [0]: ${trimSample(JSON.stringify(first), maxSampleChars)}`);
      }
      hint = `Inspect with: jq '.[0:5]' ${opts.path} | jq 'length' ${opts.path} | grep <pattern> ${opts.path} | wc -l ${opts.path}`;
    } else if (isPlainObject(parsed.value)) {
      const obj = parsed.value;
      const topKeys = Object.keys(obj);
      bodyLines.push(`Format: JSON object (keys: ${summarizeKeys(topKeys)})`);
      const arrKey = findPreviewArrayField(obj);
      if (arrKey) {
        const arr = obj[arrKey] as unknown[];
        const first = arr[0];
        if (arr.length > 0 && isPlainObject(first)) {
          bodyLines.push(
            `Array "${arrKey}": ${arr.length} ${arr.length === 1 ? 'item' : 'items'} (item keys: ${summarizeKeys(Object.keys(first))})`
          );
          bodyLines.push(`Sample ${arrKey}[0]: ${trimSample(JSON.stringify(first), maxSampleChars)}`);
        } else if (arr.length > 0) {
          bodyLines.push(`Array "${arrKey}": ${arr.length} ${arr.length === 1 ? 'item' : 'items'}`);
          bodyLines.push(`Sample ${arrKey}[0]: ${trimSample(JSON.stringify(first), maxSampleChars)}`);
        } else {
          bodyLines.push(`Array "${arrKey}": 0 items`);
        }
        hint = `Inspect with: jq '.${arrKey}[0:5]' ${opts.path} | jq 'keys' ${opts.path} | grep <pattern> ${opts.path} | wc -l ${opts.path}`;
      } else {
        bodyLines.push(`Sample: ${trimSample(JSON.stringify(obj), maxSampleChars)}`);
        hint = `Inspect with: jq 'keys' ${opts.path} | jq . ${opts.path} | grep <pattern> ${opts.path} | head -n 20 ${opts.path}`;
      }
    } else {
      bodyLines.push(`Sample: ${trimSample(JSON.stringify(parsed.value), maxSampleChars)}`);
      hint = `Inspect with: jq . ${opts.path} | head -n 20 ${opts.path} | wc -l ${opts.path}`;
    }
  } else {
    const rawLines = content.endsWith('\n') ? content.slice(0, -1).split('\n') : content.split('\n');
    const firstNonEmpty = rawLines.find(l => l.trim().length > 0)?.trim() ?? '';
    let firstJsonlObj: Record<string, unknown> | null = null;
    if (firstNonEmpty.startsWith('{')) {
      try {
        const maybe = JSON.parse(firstNonEmpty);
        if (isPlainObject(maybe)) firstJsonlObj = maybe;
      } catch {
        firstJsonlObj = null;
      }
    }
    if (firstJsonlObj) {
      bodyLines.push(
        `Format: JSONL (${lines} ${lines === 1 ? 'line' : 'lines'}; keys: ${summarizeKeys(Object.keys(firstJsonlObj))})`
      );
    } else {
      bodyLines.push(`Format: text (${lines} ${lines === 1 ? 'line' : 'lines'})`);
    }
    const previewCount = Math.min(rawLines.length, maxPreviewLines);
    const maxLineChars = Math.min(200, maxSampleChars);
    for (let i = 0; i < previewCount; i++) {
      bodyLines.push(`  ${trimSample(rawLines[i]!, maxLineChars)}`);
    }
    if (rawLines.length > previewCount) {
      bodyLines.push(`  ... (${rawLines.length - previewCount} more ${rawLines.length - previewCount === 1 ? 'line' : 'lines'})`);
    }
    hint = firstJsonlObj
      ? `Inspect with: head -n 20 ${opts.path} | grep <pattern> ${opts.path} | wc -l ${opts.path} | jq -s 'length' ${opts.path}`
      : `Inspect with: head -n 20 ${opts.path} | grep <pattern> ${opts.path} | wc -l ${opts.path}`;
  }

  const full = `${header}\n${bodyLines.join('\n')}\n${hint}\n`;
  if (opts.maxPreviewChars === undefined || full.length <= opts.maxPreviewChars) {
    return full;
  }

  const budget = Math.max(header.length + hint.length + 12, opts.maxPreviewChars);
  const bodyBudget = Math.max(0, budget - header.length - hint.length - 8);
  const joinedBody = bodyLines.join('\n');
  const trimmedBody = bodyBudget > 0 ? `${joinedBody.slice(0, Math.max(0, bodyBudget - 4))}...` : '';
  const capped = trimmedBody ? `${header}\n${trimmedBody}\n${hint}\n` : `${header}\n${hint}\n`;
  return capped.length <= opts.maxPreviewChars ? capped : capped.slice(0, opts.maxPreviewChars);
}

/**
 * Manages spill files in a VFS session's `/tmp/` filesystem, enforcing both file-count
 * ring limits (`maxSpillFiles`) and a total `/tmp/` spill byte quota (`maxTmpBytes`)
 * with oldest-first FIFO eviction.
 */
export class VfsSpillManager {
  private readonly maxSpillFiles: number;
  private readonly maxSpillBytes: number;
  private readonly maxTmpBytes: number;
  private legacySeq = 0;
  private smartSeq = 0;
  private readonly entries: SpillEntry[] = [];
  private readonly untrustedPaths = new Set<string>();
  private totalBytes = 0;

  constructor(
    private readonly tmpFs: InMemoryFs,
    options: VfsSpillManagerOptions = {}
  ) {
    this.maxSpillFiles = Math.max(0, Math.floor(options.maxSpillFiles ?? DEFAULT_MAX_SPILL_FILES));
    this.maxSpillBytes = Math.max(0, Math.floor(options.maxSpillBytes ?? DEFAULT_MAX_SPILL_BYTES));
    this.maxTmpBytes = Math.max(0, Math.floor(options.maxTmpBytes ?? DEFAULT_MAX_TMP_BYTES));
  }

  private async writeEntry(relPath: string, content: string, isJson: boolean): Promise<SpillWriteResult | undefined> {
    if (this.maxSpillFiles <= 0 || this.maxSpillBytes <= 0 || this.maxTmpBytes <= 0) {
      return undefined;
    }
    const perFileCap = Math.min(this.maxSpillBytes, this.maxTmpBytes);
    const rawBytes = byteLengthUtf8(content);
    const capped = rawBytes > perFileCap ? sliceUtf8Bytes(content, perFileCap) : content;
    const writtenBytes = rawBytes > perFileCap ? byteLengthUtf8(capped) : rawBytes;

    const parent = relPath.slice(0, relPath.lastIndexOf('/')) || '/';
    if (parent !== '/' && !(await this.tmpFs.exists(parent))) {
      await this.tmpFs.mkdir(parent, { recursive: true });
    }
    await this.tmpFs.writeFile(relPath, capped);

    const fullPath = `/tmp${relPath}`;
    this.entries.push({ relPath, fullPath, bytes: writtenBytes });
    this.totalBytes += writtenBytes;

    const evictedPaths: string[] = [];
    while (
      this.entries.length > this.maxSpillFiles ||
      (this.totalBytes > this.maxTmpBytes && this.entries.length > 1)
    ) {
      const oldest = this.entries.shift();
      if (!oldest) break;
      this.totalBytes = Math.max(0, this.totalBytes - oldest.bytes);
      evictedPaths.push(oldest.fullPath);
      this.untrustedPaths.delete(oldest.fullPath);
      await this.tmpFs.rm(oldest.relPath, { force: true }).catch(() => undefined);
    }

    return {
      path: fullPath,
      bytes: writtenBytes,
      truncatedToMaxSpillBytes: rawBytes > perFileCap,
      isJson,
      evictedPaths,
    };
  }

  /** Writes a `#940` legacy truncation spill file to `/tmp/_out/<seq>.txt`. */
  async writeLegacySpill(content: string): Promise<SpillWriteResult | undefined> {
    if (this.maxSpillFiles <= 0 || this.maxSpillBytes <= 0 || this.maxTmpBytes <= 0) {
      return undefined;
    }
    this.legacySeq += 1;
    return this.writeEntry(`/_out/${this.legacySeq}.txt`, content, false);
  }

  /** Writes a smart spill file to `/tmp/out-<seq>.json` (for valid JSON) or `/tmp/out-<seq>.txt`. */
  async writeSmartSpill(content: string, hint?: { readonly ext?: 'json' | 'txt' }): Promise<SpillWriteResult | undefined> {
    if (this.maxSpillFiles <= 0 || this.maxSpillBytes <= 0 || this.maxTmpBytes <= 0) {
      return undefined;
    }
    const ext: 'json' | 'txt' = hint?.ext ?? (tryParseJsonStructured(content).ok ? 'json' : 'txt');
    this.smartSeq += 1;
    return this.writeEntry(`/out-${this.smartSeq}.${ext}`, content, ext === 'json');
  }

  /** Spills oversized content to `/tmp/out-<seq>.json|.txt` and returns its formatted smart preview. */
  async spillAndFormat(
    content: string,
    options?: { readonly ext?: 'json' | 'txt'; readonly maxPreviewChars?: number }
  ): Promise<SpillAndFormatResult | undefined> {
    const spill = await this.writeSmartSpill(content, options?.ext ? { ext: options.ext } : undefined);
    if (!spill) return undefined;
    const preview = formatSpillPreview(content, {
      path: spill.path,
      ...(options?.maxPreviewChars !== undefined ? { maxPreviewChars: options.maxPreviewChars } : {}),
    });
    return { preview, spill };
  }

  /** Marks a `/tmp/...` spill or scratch path as untrusted so checkpoint exports always exclude it. */
  markUntrustedPath(path: string): void {
    const normalized = normalizeTmpFilterPath(path);
    if (normalized) this.untrustedPaths.add(normalized);
  }

  /** Returns the set of `/tmp/...` paths marked untrusted in this session. */
  getUntrustedPaths(): ReadonlySet<string> {
    return new Set(this.untrustedPaths);
  }

  /** Returns live spill accounting for diagnostics and quota verification. */
  getStats(): { readonly fileCount: number; readonly totalBytes: number; readonly paths: readonly string[] } {
    return {
      fileCount: this.entries.length,
      totalBytes: this.totalBytes,
      paths: this.entries.map(e => e.fullPath),
    };
  }
}

/** Returns true if a `/tmp/...` path is an auto-generated spill file (`/tmp/_out/*` or `/tmp/out-<seq>.json|txt`). */
export function isSpillTmpPath(fullPath: string): boolean {
  return fullPath.startsWith('/tmp/_out/') || /^\/tmp\/out-\d+\.(?:json|txt)$/u.test(fullPath);
}

/** Returns true if a `/tmp/...` path matches secret-bearing naming patterns (token, secret, password, credential, key, .env). */
export function isSecretTmpPath(fullPath: string): boolean {
  const normalized = fullPath.replace(/([a-z0-9])([A-Z])/gu, '$1_$2').toLowerCase();
  if (/(?:^|\/)\.env(?:[._-].*)?$/u.test(normalized)) return true;
  if (/\.(?:pem|p12|pfx|key|jks|keystore)$/u.test(normalized)) return true;
  if (/(?:^|[/._-])(?:token|secret|password|passwd|credential|creds|apikey|private|key)s?(?:$|[/._-])/u.test(normalized)) {
    return true;
  }
  return false;
}

function normalizeTmpFilterPath(raw: string): string {
  const trimmed = raw.trim().replace(/\/+$/u, '');
  if (!trimmed) return '';
  if (trimmed === '/tmp' || trimmed.startsWith('/tmp/')) return trimmed;
  return trimmed.startsWith('/') ? `/tmp${trimmed}` : `/tmp/${trimmed}`;
}

function matchesAnyPrefix(fullPath: string, prefixes: readonly string[]): boolean {
  for (const prefix of prefixes) {
    if (!prefix) continue;
    if (fullPath === prefix || fullPath.startsWith(`${prefix}/`)) return true;
  }
  return false;
}

function isImplicitUntrustedTmpPath(fullPath: string): boolean {
  return /^\/tmp\/_?untrusted(?:\/|$)/iu.test(fullPath);
}

/**
 * Exports small, non-secret, non-untrusted files from a session's `/tmp/` filesystem
 * for checkpoint persistence.
 */
export async function exportTmpSnapshot(
  tmpFs: InMemoryFs,
  options: ExportTmpSnapshotOptions = {}
): Promise<VfsTmpSnapshotFile[]> {
  const maxFileBytes = Math.max(0, Math.floor(options.maxFileBytes ?? DEFAULT_SNAPSHOT_MAX_FILE_BYTES));
  const maxTotalBytes = Math.max(0, Math.floor(options.maxTotalBytes ?? DEFAULT_SNAPSHOT_MAX_TOTAL_BYTES));
  const includeSpills = options.includeSpills ?? false;
  const excludePrefixes = (options.excludePaths ?? []).map(normalizeTmpFilterPath).filter(Boolean);
  const untrustedPrefixes = (options.untrustedPaths ? [...options.untrustedPaths] : [])
    .map(normalizeTmpFilterPath)
    .filter(Boolean);

  if (maxFileBytes === 0 || maxTotalBytes === 0) return [];

  const allPaths = [...tmpFs.getAllPaths()].sort();
  const out: VfsTmpSnapshotFile[] = [];
  let totalBytes = 0;

  for (const relPath of allPaths) {
    if (!relPath || relPath === '/') continue;
    let st;
    try {
      st = await tmpFs.lstat(relPath);
    } catch {
      continue;
    }
    if (!st.isFile || st.isSymbolicLink) continue;

    const cleanRel = relPath.startsWith('/') ? relPath : `/${relPath}`;
    const fullPath = `/tmp${cleanRel}`;

    if (!includeSpills && isSpillTmpPath(fullPath)) continue;
    if (isSecretTmpPath(fullPath)) continue;
    if (isImplicitUntrustedTmpPath(fullPath) || matchesAnyPrefix(fullPath, untrustedPrefixes)) continue;
    if (matchesAnyPrefix(fullPath, excludePrefixes)) continue;

    let content: string;
    try {
      content = await tmpFs.readFile(cleanRel);
    } catch {
      continue;
    }
    const bytes = byteLengthUtf8(content);
    if (bytes > maxFileBytes) continue;
    if (totalBytes + bytes > maxTotalBytes) continue;

    out.push({ path: fullPath, content, bytes });
    totalBytes += bytes;
  }

  return out;
}

function validateAndStripTmpPath(rawPath: string): string {
  if (typeof rawPath !== 'string' || rawPath.length === 0) {
    throw new Error('Invalid snapshot path: path must be a non-empty string inside /tmp/');
  }
  if (rawPath.includes('\0') || rawPath.includes('\\')) {
    throw new Error(`Invalid snapshot path "${rawPath}": illegal characters`);
  }
  if (!rawPath.startsWith('/tmp/')) {
    throw new Error(`Invalid snapshot path "${rawPath}": path must be inside /tmp/`);
  }
  const segments = rawPath.split('/');
  for (const seg of segments) {
    if (seg === '..' || seg === '.') {
      throw new Error(`Invalid snapshot path "${rawPath}": path traversal is not allowed`);
    }
  }
  const relSegments = segments.slice(2).filter(Boolean);
  if (relSegments.length === 0) {
    throw new Error(`Invalid snapshot path "${rawPath}": missing filename under /tmp/`);
  }
  return `/${relSegments.join('/')}`;
}

/**
 * Restores previously exported `/tmp/` snapshot files into `tmpFs`.
 * Validates every path upfront and rejects any path traversal (`..`, `.`) or path outside `/tmp/`.
 */
export async function restoreTmpSnapshot(
  tmpFs: InMemoryFs,
  files: readonly VfsTmpSnapshotFile[]
): Promise<void> {
  const validated: { relPath: string; content: string }[] = [];
  for (const file of files) {
    const relPath = validateAndStripTmpPath(file.path);
    validated.push({ relPath, content: file.content });
  }

  for (const { relPath, content } of validated) {
    const parent = relPath.slice(0, relPath.lastIndexOf('/')) || '/';
    if (parent !== '/' && !(await tmpFs.exists(parent))) {
      await tmpFs.mkdir(parent, { recursive: true });
    }
    await tmpFs.writeFile(relPath, content);
  }
}
