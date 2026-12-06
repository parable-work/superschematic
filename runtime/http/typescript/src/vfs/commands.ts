// Composable virtual CLI commands for `./vfs` sessions (`web-search`, `fetch-text`,
// and caller-supplied custom commands).
// Zero `node:*` imports — compatible with Node, Bun, and Cloudflare Workers.
import { defineCommand, type CustomCommand } from 'just-bash/browser';
import type { SandboxToolContext } from '../providers/agent-runner.js';
import { assertAllowedOutboundUrl, extractReadableHtmlText } from '../providers/sandbox-tools.js';
import type { SearchProvider, SearchQuery } from '../providers/search.js';
import { readCapped } from '../read-capped.js';
import { byteLengthUtf8, formatSpillPreview, type SpillAndFormatResult, type SpillPreviewOptions } from './spill.js';

const VFS_COMMAND_NAME_RE = /^[a-zA-Z0-9][a-zA-Z0-9_-]*$/u;
const BLOCKED_ENV_KEYS = new Set(['__proto__', 'constructor', 'prototype']);
const REDIRECT_STATUSES = new Set([301, 302, 303, 307, 308]);
const RECENCY_DAYS: Readonly<Record<string, number>> = {
  day: 1,
  week: 7,
  month: 30,
  year: 365,
};

const DEFAULT_WEB_SEARCH_LIMIT = 5;
const DEFAULT_WEB_SEARCH_MAX_LIMIT = 25;
const DEFAULT_FETCH_MAX_BYTES = 128_000;
const DEFAULT_FETCH_MAX_REDIRECTS = 5;
const DEFAULT_FETCH_TIMEOUT_MS = 15_000;

export interface VfsVirtualCommandContext {
  readonly stdin: string;
  readonly cwd: string;
  readonly env: Readonly<Record<string, string>>;
  readonly markUntrusted: () => void;
  readonly spillOutput: (content: string, opts?: SpillPreviewOptions) => Promise<SpillAndFormatResult>;
  readonly readFile?: (path: string) => Promise<string | undefined>;
  readonly listTmpFiles?: () => Promise<Readonly<Record<string, string>>>;
  readonly writeTmpFile?: (path: string, content: string) => Promise<void>;
}

export interface VfsVirtualCommandResult {
  readonly stdout: string;
  readonly stderr?: string;
  readonly exitCode?: number;
  /** Mark this command invocation and the enclosing VfsSession.exec() as untrusted. */
  readonly untrusted?: boolean;
}

export interface VfsVirtualCommand {
  readonly name: string;
  readonly description?: string;
  readonly usage?: string;
  /** If true, every invocation automatically marks the enclosing exec() untrusted. */
  readonly untrusted?: boolean;
  readonly execute: (
    args: readonly string[],
    ctx: VfsVirtualCommandContext
  ) => Promise<VfsVirtualCommandResult> | VfsVirtualCommandResult;
}

export interface VfsCommandCallRecord {
  readonly command: string;
  readonly args: readonly string[];
  readonly durationMs: number;
  readonly exitCode: number;
  readonly ok: boolean;
  readonly untrusted: boolean;
  readonly stdoutBytes: number;
  readonly error?: string;
}

export interface WrapVfsVirtualCommandOptions {
  readonly markUntrusted?: () => void;
  readonly spillOutput?: (content: string, opts?: SpillPreviewOptions) => Promise<SpillAndFormatResult>;
  readonly readFile?: (path: string) => Promise<string | undefined>;
  readonly listTmpFiles?: () => Promise<Readonly<Record<string, string>>>;
  readonly writeTmpFile?: (path: string, content: string) => Promise<void>;
  readonly onCall?: (record: VfsCommandCallRecord) => void;
  readonly reservedNames?: ReadonlySet<string> | readonly string[];
}

export interface VfsWebSearchCommandOptions {
  readonly provider: Pick<SearchProvider, 'search'>;
  readonly name?: string;
  readonly enableInternet?: boolean;
  readonly defaultLimit?: number;
  readonly maxLimit?: number;
  readonly allowedDomains?: readonly string[];
  readonly beforeSearch?: (query: SearchQuery) => Promise<void> | void;
}

export interface VfsFetchTextCommandOptions {
  readonly name?: string;
  readonly enableInternet?: boolean;
  readonly allowedHosts?: readonly string[];
  readonly blockedHosts?: readonly string[];
  readonly maxBytes?: number;
  readonly maxRedirects?: number;
  readonly timeoutMs?: number;
  readonly userAgent?: string;
  readonly fetchImpl?: typeof fetch;
  readonly beforeFetch?: (url: string) => Promise<void> | void;
}

/** Validates a virtual CLI command name and rejects collisions with built-in or reserved commands. */
export function validateVfsCommandName(
  name: string,
  reservedNames?: ReadonlySet<string> | readonly string[]
): void {
  if (typeof name !== 'string' || !VFS_COMMAND_NAME_RE.test(name)) {
    throw new Error(
      `Invalid VFS command name ${JSON.stringify(name)}: must match ${VFS_COMMAND_NAME_RE.source}`
    );
  }
  if (reservedNames) {
    const reserved = reservedNames instanceof Set ? reservedNames : new Set(reservedNames);
    if (reserved.has(name)) {
      throw new Error(`VFS command name "${name}" collides with an existing or built-in command`);
    }
  }
}

function decodeStdinUtf8(rawStdin: unknown): string {
  const stdinRaw = rawStdin ? String(rawStdin) : '';
  if (!stdinRaw) return '';
  // If already a JS string with non-latin1 code units, return directly; otherwise decode UTF-8 bytes from latin1 ByteString.
  for (let i = 0; i < stdinRaw.length; i++) {
    if (stdinRaw.charCodeAt(i) > 0xff) return stdinRaw;
  }
  return new TextDecoder().decode(Uint8Array.from(stdinRaw, ch => ch.charCodeAt(0) & 0xff));
}

function snapshotEnv(rawEnv: unknown): Readonly<Record<string, string>> {
  const out: Record<string, string> = {};
  if (rawEnv instanceof Map) {
    for (const [k, v] of rawEnv) {
      if (typeof k === 'string' && !BLOCKED_ENV_KEYS.has(k)) {
        out[k] = String(v);
      }
    }
  } else if (rawEnv && typeof rawEnv === 'object') {
    for (const [k, v] of Object.entries(rawEnv as Record<string, unknown>)) {
      if (!BLOCKED_ENV_KEYS.has(k)) {
        out[k] = String(v);
      }
    }
  }
  return out;
}

function defaultFallbackSpill(content: string, opts?: SpillPreviewOptions): Promise<SpillAndFormatResult> {
  const path = opts?.path || '/tmp/out-disabled.txt';
  const preview = formatSpillPreview(content, { ...(opts ?? {}), path });
  return Promise.resolve({
    preview,
    spill: {
      path,
      bytes: byteLengthUtf8(content),
      truncatedToMaxSpillBytes: false,
      isJson: path.endsWith('.json'),
      evictedPaths: [],
    },
  });
}

/**
 * Wraps a composable `VfsVirtualCommand` into a `just-bash/browser` `CustomCommand`,
 * handling UTF-8 stdin decoding, static & dynamic untrusted taint propagation,
 * exception containment, and telemetry recording.
 */
export function wrapVfsVirtualCommand(
  command: VfsVirtualCommand,
  options: WrapVfsVirtualCommandOptions = {}
): CustomCommand {
  validateVfsCommandName(command.name, options.reservedNames);

  return defineCommand(command.name, async (args, ctx) => {
    const startedAt = Date.now();
    let untrusted = command.untrusted === true;

    const markUntrusted = (): void => {
      untrusted = true;
      options.markUntrusted?.();
    };

    // Static untrusted commands taint the enclosing exec() immediately so even
    // exceptions thrown mid-execution preserve untrusted provenance.
    if (untrusted) {
      options.markUntrusted?.();
    }

    const vfsCtx: VfsVirtualCommandContext = {
      stdin: decodeStdinUtf8(ctx.stdin),
      cwd: ctx.cwd || '/',
      env: snapshotEnv(ctx.env),
      markUntrusted,
      spillOutput: options.spillOutput ?? defaultFallbackSpill,
      ...(options.readFile ? { readFile: options.readFile } : {}),
      ...(options.listTmpFiles ? { listTmpFiles: options.listTmpFiles } : {}),
      ...(options.writeTmpFile ? { writeTmpFile: options.writeTmpFile } : {}),
    };

    try {
      const result = await command.execute(args, vfsCtx);
      if (result.untrusted === true) {
        markUntrusted();
      }
      const stdout = result.stdout ?? '';
      const stderr = result.stderr ?? '';
      const exitCode = result.exitCode ?? 0;
      const durationMs = Date.now() - startedAt;
      const stdoutBytes = byteLengthUtf8(stdout);
      const ok = exitCode === 0;
      const trimmedErr = stderr.trim();

      options.onCall?.({
        command: command.name,
        args: [...args],
        durationMs,
        exitCode,
        ok,
        untrusted,
        stdoutBytes,
        ...(!ok && trimmedErr ? { error: trimmedErr } : {}),
      });

      return { stdout, stderr, exitCode };
    } catch (err) {
      const durationMs = Date.now() - startedAt;
      const msg = err instanceof Error ? err.message : String(err);
      if (untrusted) {
        options.markUntrusted?.();
      }
      options.onCall?.({
        command: command.name,
        args: [...args],
        durationMs,
        exitCode: 1,
        ok: false,
        untrusted,
        stdoutBytes: 0,
        error: msg,
      });
      return {
        stdout: '',
        stderr: `${command.name}: ${msg}\n`,
        exitCode: 1,
      };
    }
  });
}

function normalizeDomain(raw: string): string {
  return raw.trim().replace(/^\./u, '').toLowerCase();
}

function isDomainAllowed(domain: string, allowedDomains: readonly string[]): boolean {
  for (const allowed of allowedDomains) {
    if (domain === allowed || domain.endsWith(`.${allowed}`)) {
      return true;
    }
  }
  return false;
}

function parsePositiveInt(raw: string): number | null {
  if (!/^\d+$/u.test(raw.trim())) return null;
  const n = Number(raw.trim());
  if (!Number.isSafeInteger(n) || n < 1) return null;
  return n;
}

/**
 * Built-in virtual CLI command factory for web search backed by a `SearchProvider`.
 * Always marks the enclosing `VfsSession.exec()` as untrusted.
 */
export function createWebSearchCommand(options: VfsWebSearchCommandOptions): VfsVirtualCommand {
  const name = options.name ?? 'web-search';
  const enableInternet = options.enableInternet ?? true;
  const maxLimit = Math.max(1, Math.floor(options.maxLimit ?? DEFAULT_WEB_SEARCH_MAX_LIMIT));
  const defaultLimit = Math.min(
    maxLimit,
    Math.max(1, Math.min(25, Math.floor(options.defaultLimit ?? DEFAULT_WEB_SEARCH_LIMIT)))
  );
  const allowedDomains = (options.allowedDomains ?? []).map(normalizeDomain).filter(Boolean);

  const usageText = [
    `Usage: ${name} [options] <query>`,
    `       echo "<query>" | ${name} [options]`,
    '',
    'Options:',
    `  --limit <N>, -n <N>           Max search results (default: ${defaultLimit}, max: ${maxLimit})`,
    '  --domains <a,b>               Restrict results to comma-separated domains',
    '  --recency <day|week|month|year>  Restrict results by recency',
    '  --compact                     Emit JSONL (one result JSON object per line)',
    '  --help, -h                    Show this help message',
  ].join('\n');

  return {
    name,
    description: 'Search the web and output JSON results (or JSONL with --compact) to stdout.',
    usage: '<query> [--limit N] [--domains a,b] [--recency day|week|month|year] [--compact]',
    untrusted: true,
    execute: async (args, ctx): Promise<VfsVirtualCommandResult> => {
      let limit = defaultLimit;
      const requestedDomains: string[] = [];
      let recencyDays: number | undefined;
      let compact = false;
      const queryTokens: string[] = [];
      let afterDoubleDash = false;

      for (let i = 0; i < args.length; i++) {
        const token = args[i]!;
        if (afterDoubleDash) {
          queryTokens.push(token);
          continue;
        }
        if (token === '--') {
          afterDoubleDash = true;
          continue;
        }
        if (token === '--help' || token === '-h') {
          return { stdout: `${usageText}\n`, stderr: '', exitCode: 0, untrusted: true };
        }
        if (token === '--compact') {
          compact = true;
          continue;
        }
        if (token === '--limit' || token === '-n' || token.startsWith('--limit=') || token.startsWith('-n=')) {
          let rawVal: string | undefined;
          if (token.startsWith('--limit=')) {
            rawVal = token.slice('--limit='.length);
          } else if (token.startsWith('-n=')) {
            rawVal = token.slice('-n='.length);
          } else {
            rawVal = args[++i];
          }
          if (rawVal === undefined) {
            return { stdout: '', stderr: `${name}: flag ${token} requires a positive integer\n`, exitCode: 1, untrusted: true };
          }
          const parsed = parsePositiveInt(rawVal);
          if (parsed === null) {
            return {
              stdout: '',
              stderr: `${name}: invalid limit ${JSON.stringify(rawVal)}; expected a positive integer\n`,
              exitCode: 1,
              untrusted: true,
            };
          }
          limit = Math.min(maxLimit, parsed);
          continue;
        }
        if (token === '--domains' || token.startsWith('--domains=')) {
          const rawVal = token.startsWith('--domains=') ? token.slice('--domains='.length) : args[++i];
          if (rawVal === undefined) {
            return { stdout: '', stderr: `${name}: flag --domains requires a comma-separated list\n`, exitCode: 1, untrusted: true };
          }
          const parts = rawVal.split(',').map(normalizeDomain).filter(Boolean);
          if (parts.length === 0) {
            return { stdout: '', stderr: `${name}: flag --domains requires at least one domain\n`, exitCode: 1, untrusted: true };
          }
          requestedDomains.push(...parts);
          continue;
        }
        if (token === '--recency' || token.startsWith('--recency=')) {
          const rawVal = token.startsWith('--recency=') ? token.slice('--recency='.length) : args[++i];
          if (rawVal === undefined) {
            return {
              stdout: '',
              stderr: `${name}: flag --recency requires one of: day, week, month, year\n`,
              exitCode: 1,
              untrusted: true,
            };
          }
          const days = RECENCY_DAYS[rawVal.trim().toLowerCase()];
          if (days === undefined) {
            return {
              stdout: '',
              stderr: `${name}: invalid recency ${JSON.stringify(rawVal)}; expected one of: day, week, month, year\n`,
              exitCode: 1,
              untrusted: true,
            };
          }
          recencyDays = days;
          continue;
        }
        if (token.startsWith('-') && token.length > 1) {
          return {
            stdout: '',
            stderr: `${name}: unknown option ${JSON.stringify(token)}\n${usageText}\n`,
            exitCode: 1,
            untrusted: true,
          };
        }
        queryTokens.push(token);
      }

      if (!enableInternet) {
        return {
          stdout: '',
          stderr: `${name}: outbound internet egress is disabled\n`,
          exitCode: 1,
          untrusted: true,
        };
      }

      const query = queryTokens.join(' ').trim() || ctx.stdin.trim();
      if (!query) {
        return {
          stdout: '',
          stderr: `${name}: search query is required\n${usageText}\n`,
          exitCode: 1,
          untrusted: true,
        };
      }

      let includeDomains: string[] | undefined;
      if (allowedDomains.length > 0) {
        if (requestedDomains.length > 0) {
          for (const d of requestedDomains) {
            if (!isDomainAllowed(d, allowedDomains)) {
              return {
                stdout: '',
                stderr: `${name}: domain "${d}" is not permitted by allowedDomains\n`,
                exitCode: 1,
                untrusted: true,
              };
            }
          }
          includeDomains = [...new Set(requestedDomains)];
        } else {
          includeDomains = [...allowedDomains];
        }
      } else if (requestedDomains.length > 0) {
        includeDomains = [...new Set(requestedDomains)];
      }

      const searchQuery: SearchQuery = {
        query,
        limit,
        ...(recencyDays !== undefined ? { recencyDays } : {}),
        ...(includeDomains && includeDomains.length > 0 ? { includeDomains } : {}),
      };

      if (options.beforeSearch) {
        await options.beforeSearch(searchQuery);
      }

      const results = await options.provider.search(searchQuery);
      const stdout = compact
        ? results.length === 0
          ? ''
          : `${results.map(r => JSON.stringify(r)).join('\n')}\n`
        : `${JSON.stringify(results)}\n`;

      return { stdout, stderr: '', exitCode: 0, untrusted: true };
    },
  };
}

function matchesBlockedHost(hostname: string, blockedHosts: readonly string[]): boolean {
  const host = hostname.replace(/^\[|\]$/gu, '').toLowerCase();
  for (const raw of blockedHosts) {
    const entry = raw.trim().replace(/^\./u, '').replace(/^\[|\]$/gu, '').toLowerCase();
    if (!entry) continue;
    if (host === entry || host.endsWith(`.${entry}`)) {
      return true;
    }
  }
  return false;
}

function extractMimeType(contentType: string): string {
  return contentType.split(';', 1)[0]?.trim().toLowerCase() ?? '';
}

function isHtmlMime(mime: string): boolean {
  return mime === 'text/html' || mime === 'application/xhtml+xml';
}

function isAllowedTextMime(mime: string): boolean {
  if (mime === '') return true;
  if (mime.startsWith('text/')) return true;
  if (mime === 'application/xhtml+xml') return true;
  if (mime === 'application/json' || mime.endsWith('+json')) return true;
  if (mime === 'application/xml' || mime.endsWith('+xml')) return true;
  if (
    mime === 'application/javascript' ||
    mime === 'application/x-ndjson' ||
    mime === 'application/yaml' ||
    mime === 'application/x-yaml'
  ) {
    return true;
  }
  return false;
}

/**
 * Built-in virtual CLI command factory for hardened, SSRF-protected HTTP(S) text fetching.
 * Always marks the enclosing `VfsSession.exec()` as untrusted.
 */
export function createFetchTextCommand(options: VfsFetchTextCommandOptions = {}): VfsVirtualCommand {
  const name = options.name ?? 'fetch-text';
  const enableInternet = options.enableInternet ?? true;
  const configuredMaxBytes = Math.max(1, Math.floor(options.maxBytes ?? DEFAULT_FETCH_MAX_BYTES));
  const maxRedirects = Math.max(0, Math.floor(options.maxRedirects ?? DEFAULT_FETCH_MAX_REDIRECTS));
  const timeoutMs = Math.max(1, Math.floor(options.timeoutMs ?? DEFAULT_FETCH_TIMEOUT_MS));
  const fetchImpl = options.fetchImpl ?? globalThis.fetch;
  const allowedHosts = options.allowedHosts;
  const blockedHosts = options.blockedHosts;

  const sandboxCtx: SandboxToolContext = {
    enableInternet,
    credentials: [],
    useCredential: async () => {
      throw new Error('credentials are not available in fetch-text');
    },
  };

  const validateUrl = (rawUrl: string): URL => {
    const parsed = assertAllowedOutboundUrl(rawUrl, sandboxCtx, {
      ...(allowedHosts ? { allowedHosts } : {}),
    });
    if (blockedHosts && blockedHosts.length > 0 && matchesBlockedHost(parsed.hostname, blockedHosts)) {
      throw new Error(`host ${parsed.hostname.toLowerCase()} is blocked by blockedHosts policy`);
    }
    return parsed;
  };

  const usageText = [
    `Usage: ${name} [options] <url...>`,
    `       echo "https://..." | ${name} [options]`,
    '',
    'Options:',
    `  --max-bytes <N>  Cap response body size in bytes (default/max: ${configuredMaxBytes})`,
    '  --raw            Skip HTML-to-text extraction and return raw UTF-8 body',
    '  --json           Output JSON object { url, status, contentType, text, untrusted: true }',
    '  --help, -h       Show this help message',
  ].join('\n');

  const fetchSingleUrl = async (
    rawUrl: string,
    effectiveMaxBytes: number,
    rawMode: boolean
  ): Promise<{ readonly url: string; readonly status: number; readonly contentType: string; readonly text: string }> => {
    let currentUrl = validateUrl(rawUrl);

    for (let hop = 0; ; hop++) {
      if (options.beforeFetch) {
        await options.beforeFetch(currentUrl.toString());
      }

      const headers = new Headers({
        accept: 'text/html,application/xhtml+xml,text/plain,application/json,application/xml;q=0.9,*/*;q=0.1',
      });
      if (options.userAgent) {
        headers.set('user-agent', options.userAgent);
      }

      const controller = new AbortController();
      const timer = setTimeout(() => {
        controller.abort(new Error(`request timed out after ${timeoutMs}ms`));
      }, timeoutMs);

      try {
        const res = await fetchImpl(currentUrl.toString(), {
          method: 'GET',
          headers,
          redirect: 'manual',
          signal: controller.signal,
        });

        if (REDIRECT_STATUSES.has(res.status)) {
          await res.body?.cancel().catch(() => undefined);
          const location = res.headers.get('location');
          if (!location) {
            throw new Error(`HTTP ${res.status} redirect missing Location header`);
          }
          if (hop >= maxRedirects) {
            throw new Error(`too many redirects (max ${maxRedirects})`);
          }
          const nextRaw = new URL(location, currentUrl).toString();
          currentUrl = validateUrl(nextRaw);
          continue;
        }

        if (res.status >= 400) {
          await res.body?.cancel().catch(() => undefined);
          throw new Error(`HTTP ${res.status} fetching ${currentUrl.toString()}`);
        }

        const contentType = res.headers.get('content-type') ?? '';
        const mime = extractMimeType(contentType);
        if (!isAllowedTextMime(mime)) {
          await res.body?.cancel().catch(() => undefined);
          throw new Error(`unsupported binary or non-text media type "${mime}"`);
        }

        const contentLengthHeader = res.headers.get('content-length');
        if (contentLengthHeader !== null && /^\d+$/u.test(contentLengthHeader.trim())) {
          const declaredLength = Number(contentLengthHeader.trim());
          if (declaredLength > effectiveMaxBytes) {
            await res.body?.cancel().catch(() => undefined);
            throw new Error(`response body exceeded max-bytes limit (${effectiveMaxBytes} bytes)`);
          }
        }

        let decoded: string;
        if (res.body) {
          const capped = await readCapped(res.body, effectiveMaxBytes);
          if (capped === undefined) {
            throw new Error(`response body exceeded max-bytes limit (${effectiveMaxBytes} bytes)`);
          }
          decoded = new TextDecoder().decode(capped);
        } else {
          const textBody = await res.text();
          if (byteLengthUtf8(textBody) > effectiveMaxBytes) {
            throw new Error(`response body exceeded max-bytes limit (${effectiveMaxBytes} bytes)`);
          }
          decoded = textBody;
        }

        const text = !rawMode && isHtmlMime(mime) ? extractReadableHtmlText(decoded) : decoded;
        return {
          url: currentUrl.toString(),
          status: res.status,
          contentType,
          text,
        };
      } finally {
        clearTimeout(timer);
      }
    }
  };

  return {
    name,
    description: 'Fetch public HTTP(S) URLs with SSRF protection and extract readable text.',
    usage: '<url...> [--max-bytes N] [--raw] [--json]',
    untrusted: true,
    execute: async (args, ctx): Promise<VfsVirtualCommandResult> => {
      let effectiveMaxBytes = configuredMaxBytes;
      let rawMode = false;
      let jsonMode = false;
      const urls: string[] = [];
      let afterDoubleDash = false;

      for (let i = 0; i < args.length; i++) {
        const token = args[i]!;
        if (afterDoubleDash) {
          urls.push(token);
          continue;
        }
        if (token === '--') {
          afterDoubleDash = true;
          continue;
        }
        if (token === '--help' || token === '-h') {
          return { stdout: `${usageText}\n`, stderr: '', exitCode: 0, untrusted: true };
        }
        if (token === '--raw') {
          rawMode = true;
          continue;
        }
        if (token === '--json') {
          jsonMode = true;
          continue;
        }
        if (token === '--max-bytes' || token.startsWith('--max-bytes=')) {
          const rawVal = token.startsWith('--max-bytes=') ? token.slice('--max-bytes='.length) : args[++i];
          if (rawVal === undefined) {
            return { stdout: '', stderr: `${name}: flag --max-bytes requires a positive integer\n`, exitCode: 1, untrusted: true };
          }
          const parsed = parsePositiveInt(rawVal);
          if (parsed === null) {
            return {
              stdout: '',
              stderr: `${name}: invalid max-bytes ${JSON.stringify(rawVal)}; expected a positive integer\n`,
              exitCode: 1,
              untrusted: true,
            };
          }
          effectiveMaxBytes = Math.min(configuredMaxBytes, parsed);
          continue;
        }
        if (token.startsWith('-') && token.length > 1) {
          return {
            stdout: '',
            stderr: `${name}: unknown option ${JSON.stringify(token)}\n${usageText}\n`,
            exitCode: 1,
            untrusted: true,
          };
        }
        urls.push(token);
      }

      if (!enableInternet) {
        return {
          stdout: '',
          stderr: `${name}: outbound internet egress is disabled\n`,
          exitCode: 1,
          untrusted: true,
        };
      }

      const targetUrls =
        urls.length > 0
          ? urls.map(u => u.trim()).filter(Boolean)
          : ctx.stdin
              .split(/\r?\n/u)
              .map(line => line.trim())
              .filter(Boolean);

      if (targetUrls.length === 0) {
        return {
          stdout: '',
          stderr: `${name}: at least one URL is required (as argument or via stdin)\n${usageText}\n`,
          exitCode: 1,
          untrusted: true,
        };
      }

      const outputs: string[] = [];
      for (const targetUrl of targetUrls) {
        const fetched = await fetchSingleUrl(targetUrl, effectiveMaxBytes, rawMode);
        if (jsonMode) {
          outputs.push(
            `${JSON.stringify({
              url: fetched.url,
              status: fetched.status,
              contentType: fetched.contentType,
              text: fetched.text,
              untrusted: true,
            })}\n`
          );
        } else if (fetched.text.length > 0) {
          outputs.push(fetched.text.endsWith('\n') ? fetched.text : `${fetched.text}\n`);
        }
      }

      return {
        stdout: outputs.join(''),
        stderr: '',
        exitCode: 0,
        untrusted: true,
      };
    },
  };
}
