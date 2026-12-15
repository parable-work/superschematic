import { parseFieldScopedRef } from '../agent-actions.js';
import type { AgentSandboxTool } from '../agents.js';
import type { SandboxToolContext, SandboxToolHandler } from './agent-runner.js';

/*
First-party hardened sandbox tool packs (browser + HTTP fetch).

Every tool here enforces:
- Strict URL scheme validation (http/https only) and private-network SSRF blocking
  by default (loopback, link-local / cloud metadata 169.254.169.254, RFC1918, ULA IPv6).
- Egress enforcement (refuses outbound calls when ctx.enableInternet === false).
- Sealed credential handling: HTTP credentialed calls prefer out-of-process
  ctx.brokeredFetch() (so secret values never cross into a bash-capable container)
  and fall back to sealed ctx.useCredential() in non-bash credentialed/browser profiles;
  browser field fills always use sealed ctx.useCredential({ kind: 'fill', ... }).
- Untrusted provenance: every returned payload carries `untrusted: true`.
*/

/** Common SSRF / egress policy options shared by fetch and browser sandbox tools. */
export interface HardenedNetworkOptions {
  /** Block loopback, link-local/metadata, and RFC1918/ULA private hosts; defaults to true. */
  readonly blockPrivateNetworks?: boolean;
  /** Optional explicit host allowlist (exact hostname, bypassing private-network block for local tests). */
  readonly allowedHosts?: readonly string[];
  /** Custom fetch implementation; defaults to globalThis.fetch. */
  readonly fetch?: typeof fetch;
  /** Maximum response body size in bytes; defaults to 262144 (256 KiB). */
  readonly maxResponseBytes?: number;
  /** Request timeout in milliseconds; defaults to 15000. */
  readonly timeoutMs?: number;
}

/** Checks whether hostname points to a loopback, link-local/metadata, or private RFC1918/ULA address. */
export function isPrivateOrMetadataHost(hostname: string): boolean {
  const host = hostname.replace(/^\[|\]$/gu, '').toLowerCase();
  if (!host) return true;
  if (host === 'localhost' || host.endsWith('.localhost') || host.endsWith('.local') || host.endsWith('.internal')) {
    return true;
  }
  if (host === '::1' || host === '::' || host.startsWith('fe80:') || host.startsWith('fc') || host.startsWith('fd') || host.startsWith('::ffff:')) {
    return true;
  }
  const ipv4 = /^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})$/u.exec(host);
  if (ipv4) {
    const a = Number(ipv4[1]);
    const b = Number(ipv4[2]);
    const c = Number(ipv4[3]);
    const d = Number(ipv4[4]);
    if (a > 255 || b > 255 || c > 255 || d > 255) return true;
    if (a === 0 || a === 10 || a === 127) return true;
    if (a === 169 && b === 254) return true; // Cloud metadata / link-local
    if (a === 172 && b >= 16 && b <= 31) return true;
    if (a === 192 && b === 168) return true;
    if (a === 100 && b >= 64 && b <= 127) return true; // CGNAT
  }
  return false;
}

/** Validates an outbound URL against scheme, egress, and SSRF controls. */
export function assertAllowedOutboundUrl(rawUrl: string, ctx: SandboxToolContext, options: HardenedNetworkOptions = {}): URL {
  if (ctx.enableInternet === false) {
    throw new Error('outbound internet egress is disabled for this agent');
  }
  let parsed: URL;
  try {
    parsed = new URL(rawUrl);
  } catch {
    throw new Error(`invalid URL: ${rawUrl}`);
  }
  if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') {
    throw new Error(`disallowed URL protocol: ${parsed.protocol}`);
  }
  const host = parsed.hostname.toLowerCase();
  const explicitAllow = (options.allowedHosts ?? []).some(h => h.toLowerCase() === host);
  if (options.allowedHosts && options.allowedHosts.length > 0 && !explicitAllow) {
    throw new Error(`host ${host} is not in allowedHosts`);
  }
  if (!explicitAllow && (options.blockPrivateNetworks ?? true) && isPrivateOrMetadataHost(host)) {
    throw new Error(`host ${host} is blocked by private-network SSRF policy`);
  }
  return parsed;
}

/** Metadata + handlers produced by a sandbox tool pack for wiring into both createAgents() and runPiAgentInstance(). */
export interface SandboxToolPack {
  readonly definitions: readonly AgentSandboxTool[];
  readonly handlers: Readonly<Record<string, SandboxToolHandler>>;
  readonly schemas: Readonly<Record<string, { readonly description: string; readonly inputSchema: Record<string, unknown> }>>;
}

/** Default maximum response body size in characters for read-only `fetch` (32 KiB). */
const DEFAULT_FETCH_MAX_BYTES = 32_768;

/** Extracts readable plain text from an HTML document, stripping scripts, styles, SVGs, and markup. */
export function extractReadableHtmlText(html: string): string {
  const titleMatch = /<title[^>]*>([\s\S]*?)<\/title>/iu.exec(html);
  const title = titleMatch?.[1]?.replace(/\s+/gu, ' ').trim();
  const body = html
    .replace(/<!--[\s\S]*?-->/gu, ' ')
    .replace(/<(script|style|noscript|svg|template)\b[^>]*>[\s\S]*?<\/\1>/giu, ' ')
    .replace(/<(?:br|hr)\s*\/?>/giu, '\n')
    .replace(/<\/(?:p|div|li|tr|h[1-6]|section|article|header|footer|nav|main|aside|blockquote|pre|dt|dd)>/giu, '\n')
    .replace(/<[^>]+>/gu, ' ')
    .replace(/&nbsp;/giu, ' ')
    .replace(/&amp;/giu, '&')
    .replace(/&lt;/giu, '<')
    .replace(/&gt;/giu, '>')
    .replace(/&quot;/giu, '"')
    .replace(/&#39;|&apos;/giu, "'")
    .replace(/&#(\d+);/gu, (_, code: string) => {
      const n = Number(code);
      return Number.isFinite(n) && n > 0 && n <= 0x10ffff ? String.fromCodePoint(n) : '';
    })
    .replace(/&#x([0-9a-f]+);/giu, (_, hex: string) => {
      const n = Number.parseInt(hex, 16);
      return Number.isFinite(n) && n > 0 && n <= 0x10ffff ? String.fromCodePoint(n) : '';
    })
    .replace(/[ \t\r\f\v]+/gu, ' ')
    .replace(/ *\n */gu, '\n')
    .replace(/\n{3,}/gu, '\n\n')
    .trim();
  if (title && !body.startsWith(title)) {
    return `${title}\n\n${body}`.trim();
  }
  return body;
}

function isHtmlContentType(contentType: string): boolean {
  const mime = contentType.split(';', 1)[0]?.trim().toLowerCase() ?? '';
  return mime === 'text/html' || mime === 'application/xhtml+xml';
}

/** Builds hardened `fetch` (read-only GET/HEAD) and `http_request` (general HTTP + credentialed broker support) tools. */
export function createHardenedFetchTools(options: HardenedNetworkOptions = {}): SandboxToolPack {
  const callFetch = options.fetch ?? globalThis.fetch;
  const maxBytesHttp = options.maxResponseBytes ?? 262_144;
  const maxBytesFetch = options.maxResponseBytes ?? DEFAULT_FETCH_MAX_BYTES;
  const timeoutMs = options.timeoutMs ?? 15_000;

  const formatResponseBody = (
    raw: string,
    contentType: string,
    readOnly: boolean,
    rawRequested: boolean
  ): { readonly body: string; readonly truncated: boolean } => {
    const limit = readOnly ? maxBytesFetch : maxBytesHttp;
    const text = readOnly && !rawRequested && isHtmlContentType(contentType) ? extractReadableHtmlText(raw) : raw;
    return {
      body: text.length > limit ? text.slice(0, limit) : text,
      truncated: text.length > limit,
    };
  };

  const executeHttp = async (
    input: Readonly<Record<string, unknown>>,
    ctx: SandboxToolContext,
    defaultMethod: string,
    readOnly: boolean
  ): Promise<Record<string, unknown>> => {
    const rawUrl = String(input.url ?? '').trim();
    if (!rawUrl) throw new Error('url is required');
    const url = assertAllowedOutboundUrl(rawUrl, ctx, options);
    const method = String(input.method ?? defaultMethod).trim().toUpperCase();
    const rawRequested = input.raw === true;
    if (readOnly && method !== 'GET' && method !== 'HEAD') {
      throw new Error(`fetch only permits GET or HEAD (received ${method}); use http_request for mutations`);
    }
    const inputHeaders: Record<string, string> = {};
    if (input.headers && typeof input.headers === 'object') {
      for (const [k, v] of Object.entries(input.headers as Record<string, unknown>)) {
        if (typeof v === 'string') inputHeaders[k] = v;
      }
    }
    const body = typeof input.body === 'string' && method !== 'GET' && method !== 'HEAD' ? input.body : undefined;
    const credentialRef = typeof input.credentialRef === 'string' && input.credentialRef.trim() ? input.credentialRef.trim() : undefined;
    const headerName = typeof input.credentialHeader === 'string' && input.credentialHeader.trim() ? input.credentialHeader.trim() : undefined;

    if (credentialRef) {
      if (ctx.brokeredFetch) {
        try {
          const brokered = await ctx.brokeredFetch({
            ref: credentialRef,
            url: url.toString(),
            method,
            headers: inputHeaders,
            ...(body !== undefined ? { body } : {}),
            ...(headerName ? { headerName } : {}),
          });
          return {
            status: brokered.status,
            url: url.toString(),
            headers: brokered.headers,
            body: brokered.body,
            untrusted: true,
          };
        } catch (err) {
          // If no server broker is configured (501) and local credential provider exists, fall through to sealed useCredential.
          const msg = err instanceof Error ? err.message : String(err);
          if (!msg.includes('501') && !msg.includes('broker_not_configured')) throw err;
        }
      }
      const headers = new Headers(inputHeaders);
      const credEntry = ctx.credentials.find(c => c.ref === credentialRef);
      const targetHeader = credEntry?.header ?? headerName ?? 'authorization';
      await ctx.useCredential(
        credentialRef,
        { kind: 'header', site: url.origin, name: targetHeader },
        { fill() {}, setHeader: (n, v) => headers.set(n, v) }
      );
      const controller = new AbortController();
      const timer = setTimeout(() => controller.abort(), timeoutMs);
      try {
        const res = await callFetch(url.toString(), { method, headers, ...(body !== undefined ? { body } : {}), redirect: 'manual', signal: controller.signal });
        const raw = await res.text();
        const contentType = res.headers.get('content-type') ?? '';
        const formatted = formatResponseBody(raw, contentType, readOnly, rawRequested);
        return {
          status: res.status,
          url: url.toString(),
          contentType,
          body: formatted.body,
          truncated: formatted.truncated,
          untrusted: true,
        };
      } finally {
        clearTimeout(timer);
      }
    }

    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), timeoutMs);
    try {
      const res = await callFetch(url.toString(), {
        method,
        headers: new Headers(inputHeaders),
        ...(body !== undefined ? { body } : {}),
        redirect: 'manual',
        signal: controller.signal,
      });
      const raw = await res.text();
      const contentType = res.headers.get('content-type') ?? '';
      const formatted = formatResponseBody(raw, contentType, readOnly, rawRequested);
      return {
        status: res.status,
        url: url.toString(),
        contentType,
        body: formatted.body,
        truncated: formatted.truncated,
        untrusted: true,
      };
    } finally {
      clearTimeout(timer);
    }
  };

  const fetchSchema: Record<string, unknown> = {
    type: 'object',
    required: ['url'],
    properties: {
      url: { type: 'string', description: 'Absolute http(s) URL to fetch.' },
      headers: { type: 'object', additionalProperties: { type: 'string' } },
      raw: { type: 'boolean', description: 'When true, return raw HTML markup instead of extracted readable text.' },
      credentialRef: { type: 'string', description: 'Optional credential reference to inject into a header via broker or sealed provider.' },
      credentialHeader: { type: 'string', description: 'Header name for credential injection (defaults to credential spec or authorization).' },
    },
  };

  const httpRequestSchema: Record<string, unknown> = {
    type: 'object',
    required: ['url'],
    properties: {
      url: { type: 'string', description: 'Absolute http(s) URL.' },
      method: { type: 'string', enum: ['GET', 'HEAD', 'POST', 'PUT', 'PATCH', 'DELETE'] },
      headers: { type: 'object', additionalProperties: { type: 'string' } },
      body: { type: 'string' },
      credentialRef: { type: 'string', description: 'Optional credential reference to inject via out-of-process broker or sealed provider.' },
      credentialHeader: { type: 'string' },
    },
  };

  const definitions: AgentSandboxTool[] = [
    {
      name: 'fetch',
      description: 'Performs a read-only HTTP GET fetch of an external URL (SSRF-hardened; result is untrusted data).',
      inputSchema: fetchSchema,
      class: 'read',
      untrusted: true,
    },
    {
      name: 'http_request',
      description: 'Performs an HTTP request to an external URL with optional brokered/sealed credential injection (result is untrusted data).',
      inputSchema: httpRequestSchema,
      class: 'internalWrite',
      untrusted: true,
    },
  ];

  return {
    definitions,
    handlers: {
      fetch: (input, ctx) => executeHttp(input, ctx, 'GET', true),
      http_request: (input, ctx) => executeHttp(input, ctx, 'POST', false),
    },
    schemas: {
      fetch: { description: definitions[0]!.description, inputSchema: fetchSchema },
      http_request: { description: definitions[1]!.description, inputSchema: httpRequestSchema },
    },
  };
}

/** Interactive element summary returned by BrowserDriver.snapshot(). */
export interface BrowserSnapshotElement {
  readonly ref: string;
  readonly role: string;
  readonly name: string;
  readonly selector: string;
  readonly href?: string;
  readonly frame?: string;
}

/** Accessibility/DOM snapshot returned by BrowserDriver.snapshot(). */
export interface BrowserSnapshotResult {
  readonly url: string;
  readonly title: string;
  readonly tree: string;
  readonly elements: readonly BrowserSnapshotElement[];
}

/** Encoded image returned by BrowserDriver.screenshot(). */
export interface BrowserScreenshotResult {
  readonly mediaType: 'image/jpeg' | 'image/png';
  readonly dataBase64: string;
  readonly width?: number;
  readonly height?: number;
}

/** Frame descriptor returned by BrowserDriver.listFrames(). */
export interface BrowserFrameInfo {
  readonly name: string;
  readonly url: string;
}

/** Minimal Playwright-compatible page driver interface (injectable for tests or backed by lazy playwright). */
export interface BrowserDriver {
  currentUrl(): string;
  goto(url: string): Promise<{ readonly url: string; readonly title: string; readonly status?: number }>;
  click(selector: string, opts?: { readonly frameSelector?: string; readonly timeoutMs?: number }): Promise<void>;
  fill(selector: string, value: string, opts?: { readonly frameSelector?: string; readonly timeoutMs?: number }): Promise<void>;
  textContent(selector?: string): Promise<string>;
  snapshot?(opts?: {
    readonly maxElements?: number;
    readonly selector?: string;
    readonly filter?: string;
    readonly exclude?: string;
  }): Promise<BrowserSnapshotResult>;
  screenshot?(opts?: { readonly fullPage?: boolean; readonly selector?: string; readonly quality?: number }): Promise<BrowserScreenshotResult>;
  waitFor?(opts: {
    readonly selector?: string;
    readonly text?: string;
    readonly state?: 'visible' | 'attached' | 'hidden';
    readonly timeoutMs?: number;
    readonly frameSelector?: string;
  }): Promise<void>;
  selectOption?(selector: string, value: string, opts?: { readonly frameSelector?: string; readonly timeoutMs?: number }): Promise<void>;
  press?(key: string, selector?: string, opts?: { readonly frameSelector?: string; readonly timeoutMs?: number }): Promise<void>;
  scroll?(opts: { readonly direction?: 'down' | 'up'; readonly amount?: number; readonly selector?: string }): Promise<void>;
  listFrames?(): Promise<readonly BrowserFrameInfo[]>;
  exportStorageState?(): Promise<unknown>;
  restoreStorageState?(state: unknown): Promise<void>;
  close?(): Promise<void>;
}

/** Options for createBrowserTool. */
export interface BrowserToolOptions extends HardenedNetworkOptions {
  /** Custom or mocked BrowserDriver (or async factory); lazily loads `playwright` chromium when omitted. */
  readonly driver?: BrowserDriver | (() => Promise<BrowserDriver>);
  /** Optional remote Chrome DevTools Protocol (CDP) endpoint URL (e.g. `https://browser.example.com` or `wss://...`). Falls back to local headless Chromium if unreachable. */
  readonly cdpUrl?: string;
  /** Optional HTTP headers sent when connecting to `cdpUrl` (e.g. `Authorization: Bearer ...`). */
  readonly cdpHeaders?: Readonly<Record<string, string>>;
  /** Timeout in ms for connecting to `cdpUrl` before falling back to local headless Chromium; defaults to 10000. */
  readonly cdpTimeoutMs?: number;
  /** Maximum characters returned from extract_text; defaults to 65536. */
  readonly maxTextChars?: number;
}

/** Return type of createBrowserTool including lifecycle and Playwright storageState hooks. */
export interface BrowserToolPack extends SandboxToolPack {
  currentUrl(): string;
  exportStorageState(): Promise<unknown>;
  restoreStorageState(state: unknown): Promise<void>;
  close(): Promise<void>;
}

function uint8ToBase64(bytes: Uint8Array): string {
  let bin = '';
  for (let i = 0; i < bytes.length; i += 0x8000) {
    bin += String.fromCharCode(...bytes.subarray(i, Math.min(i + 0x8000, bytes.length)));
  }
  return btoa(bin);
}

async function createPlaywrightDriver(options?: {
  readonly cdpUrl?: string;
  readonly cdpHeaders?: Readonly<Record<string, string>>;
  readonly cdpTimeoutMs?: number;
}): Promise<BrowserDriver> {
  // Runtime-constructed specifier so browser/Workers bundlers never statically trace playwright-core.
  const modName = ['play', 'wright'].join('');
  const pw = (await import(modName).catch(() => null)) as {
    chromium?: {
      launch(opts?: Record<string, unknown>): Promise<any>;
      connectOverCDP?(endpointURL: string, opts?: Record<string, unknown>): Promise<any>;
    };
  } | null;
  if (!pw?.chromium) {
    throw new Error('playwright is not installed in this sandbox container; install playwright or supply a BrowserDriver');
  }
  const cdpUrl = options?.cdpUrl?.trim();
  let browser: any = null;
  if (cdpUrl && typeof pw.chromium.connectOverCDP === 'function') {
    try {
      browser = await pw.chromium.connectOverCDP(cdpUrl, {
        ...(options?.cdpHeaders ? { headers: { ...options.cdpHeaders } } : {}),
        timeout: options?.cdpTimeoutMs ?? 10_000,
      });
    } catch (err) {
      console.warn(
        `[sandbox-tools] connectOverCDP(${cdpUrl}) failed, falling back to local headless Chromium:`,
        err instanceof Error ? err.message : String(err)
      );
    }
  }
  if (!browser) {
    browser = await pw.chromium.launch({ headless: true });
  }
  let context = await browser.newContext();
  let page = await context.newPage();

  const locatorOf = (selector: string, frameSelector?: string) =>
    frameSelector ? page.frameLocator(frameSelector).locator(selector) : page.locator(selector);

  const DEFAULT_ACTION_TIMEOUT_MS = 8_000;
  const clampActionTimeout = (raw: number | undefined): number =>
    typeof raw === 'number' && Number.isFinite(raw) ? Math.max(500, Math.min(30_000, Math.floor(raw))) : DEFAULT_ACTION_TIMEOUT_MS;

  return {
    currentUrl: () => String(page.url() || ''),
    async goto(url: string) {
      const resp = await page.goto(url, { waitUntil: 'domcontentloaded' });
      let title = '';
      try {
        title = String(await page.title());
      } catch {
        // Client-side redirects right after domcontentloaded can destroy the execution context.
        await page.waitForLoadState?.('domcontentloaded', { timeout: 5000 }).catch(() => undefined);
        title = String(await page.title().catch(() => ''));
      }
      return { url: String(page.url()), title, ...(resp ? { status: Number(resp.status()) } : {}) };
    },
    async click(selector: string, opts?: { readonly frameSelector?: string; readonly timeoutMs?: number }) {
      await locatorOf(selector, opts?.frameSelector).click({ timeout: clampActionTimeout(opts?.timeoutMs) });
    },
    async fill(selector: string, value: string, opts?: { readonly frameSelector?: string; readonly timeoutMs?: number }) {
      await locatorOf(selector, opts?.frameSelector).fill(value, { timeout: clampActionTimeout(opts?.timeoutMs) });
    },
    async textContent(selector?: string) {
      const text = selector ? await page.textContent(selector) : await page.innerText('body');
      return String(text ?? '');
    },
    async snapshot(opts?: {
      readonly maxElements?: number;
      readonly selector?: string;
      readonly filter?: string;
      readonly exclude?: string;
    }): Promise<BrowserSnapshotResult> {
      const maxElements = Math.max(1, Math.min(opts?.maxElements ?? 200, 500));
      const scopeSelector = opts?.selector?.trim() || '';
      const filterNeedle = (opts?.filter ?? '').trim().toLowerCase();
      const excludeNeedle = (opts?.exclude ?? '').trim().toLowerCase();
      const url = String(page.url() || '');
      let title = '';
      try {
        title = String(await page.title());
      } catch {
        title = '';
      }
      const elements = (await page.evaluate(
        (params: { limit: number; scopeSelector: string; filterNeedle: string; excludeNeedle: string }) => {
          const doc = (globalThis as any).document;
          // Clear stale refs across the entire document so scoped snapshots never collide with earlier full-page refs.
          for (const prev of Array.from(doc.querySelectorAll('[data-ss-ref]'))) {
            try {
              (prev as any).removeAttribute?.('data-ss-ref');
            } catch {
              // Ignore read-only elements.
            }
          }
          const root = params.scopeSelector ? doc.querySelector(params.scopeSelector) || doc : doc;
          const nodes = Array.from(
            root.querySelectorAll('a, button, input, select, textarea, [role="button"], [role="link"], [role="textbox"], [role="combobox"], [role="checkbox"], [role="radio"]')
          );
          const cssEscape = (v: string) =>
            typeof (globalThis as any).CSS?.escape === 'function'
              ? (globalThis as any).CSS.escape(v)
              : v.replace(/[^a-zA-Z0-9_-]/gu, '\\$&');
          const out: { ref: string; role: string; name: string; selector: string; href?: string }[] = [];
          for (let i = 0; i < nodes.length && out.length < params.limit; i++) {
            const el = nodes[i] as any;
            const tag = String(el.tagName || '').toLowerCase();
            const role = el.getAttribute?.('role') || (tag === 'a' ? 'link' : tag === 'button' ? 'button' : tag === 'select' ? 'combobox' : 'textbox');
            const name = String(el.getAttribute?.('aria-label') || el.innerText || el.placeholder || el.name || el.id || '')
              .replace(/\s+/gu, ' ')
              .trim()
              .slice(0, 120);
            const rawHref = tag === 'a' && typeof el.href === 'string' && /^https?:\/\//iu.test(el.href) ? el.href.slice(0, 240) : undefined;
            if (!name && !rawHref) continue;
            const hay = `${role} ${name} ${rawHref ?? ''}`.toLowerCase();
            if (params.excludeNeedle && hay.includes(params.excludeNeedle)) continue;
            if (params.filterNeedle && !hay.includes(params.filterNeedle)) continue;
            const ref = `e${out.length + 1}`;
            try {
              el.setAttribute?.('data-ss-ref', ref);
            } catch {
              // Ignore read-only elements.
            }
            let selector = `[data-ss-ref="${ref}"]`;
            if (el.id && typeof el.id === 'string') {
              try {
                const idSel = `#${cssEscape(el.id)}`;
                if (doc.querySelectorAll(idSel).length === 1) selector = idSel;
              } catch {
                // Keep data-ss-ref selector.
              }
            }
            out.push({ ref, role, name, selector, ...(rawHref ? { href: rawHref } : {}) });
          }
          return out;
        },
        { limit: maxElements, scopeSelector, filterNeedle, excludeNeedle }
      )) as BrowserSnapshotElement[];
      const tree = elements
        .map(e => `[${e.ref}] ${e.role} ${JSON.stringify(e.name)} (${e.selector})${e.href ? ` -> ${e.href}` : ''}`)
        .join('\n');
      return { url, title, tree, elements };
    },
    async screenshot(opts?: { readonly fullPage?: boolean; readonly selector?: string; readonly quality?: number }): Promise<BrowserScreenshotResult> {
      const isJpeg = typeof opts?.quality === 'number';
      const mediaType: 'image/jpeg' | 'image/png' = isJpeg ? 'image/jpeg' : 'image/png';
      const shotOpts: Record<string, unknown> = {
        type: isJpeg ? 'jpeg' : 'png',
        ...(isJpeg ? { quality: Math.max(1, Math.min(100, Math.floor(opts!.quality!))) } : {}),
        ...(opts?.fullPage !== undefined && !opts?.selector ? { fullPage: Boolean(opts.fullPage) } : {}),
      };
      const buf = (opts?.selector ? await page.locator(opts.selector).screenshot(shotOpts) : await page.screenshot(shotOpts)) as Uint8Array;
      const viewport = typeof page.viewportSize === 'function' ? (page.viewportSize() as { width?: number; height?: number } | null) : null;
      return {
        mediaType,
        dataBase64: uint8ToBase64(buf instanceof Uint8Array ? buf : new Uint8Array(buf)),
        ...(viewport?.width ? { width: viewport.width } : {}),
        ...(viewport?.height ? { height: viewport.height } : {}),
      };
    },
    async waitFor(opts) {
      const timeout = opts.timeoutMs ?? 15_000;
      if (opts.selector) {
        await locatorOf(opts.selector, opts.frameSelector).waitFor({ state: opts.state ?? 'visible', timeout });
        return;
      }
      if (opts.text) {
        const scope = opts.frameSelector ? page.frameLocator(opts.frameSelector) : page;
        await scope.getByText(opts.text).first().waitFor({ state: opts.state ?? 'visible', timeout });
        return;
      }
      await page.waitForLoadState('domcontentloaded', { timeout });
    },
    async selectOption(selector: string, value: string, opts?: { readonly frameSelector?: string; readonly timeoutMs?: number }) {
      await locatorOf(selector, opts?.frameSelector).selectOption(value, { timeout: clampActionTimeout(opts?.timeoutMs) });
    },
    async press(key: string, selector?: string, opts?: { readonly frameSelector?: string; readonly timeoutMs?: number }) {
      if (selector) {
        await locatorOf(selector, opts?.frameSelector).press(key, { timeout: clampActionTimeout(opts?.timeoutMs) });
      } else {
        await page.keyboard.press(key);
      }
    },
    async scroll(opts) {
      const delta = (opts.amount ?? 600) * (opts.direction === 'up' ? -1 : 1);
      if (opts.selector) {
        await page.locator(opts.selector).scrollIntoViewIfNeeded();
      } else {
        await page.mouse.wheel(0, delta);
      }
    },
    async listFrames(): Promise<readonly BrowserFrameInfo[]> {
      const frames = (typeof page.frames === 'function' ? page.frames() : []) as { name(): string; url(): string }[];
      return frames.map(f => ({ name: String(f.name() || ''), url: String(f.url() || '') }));
    },
    async exportStorageState(): Promise<unknown> {
      return context.storageState();
    },
    async restoreStorageState(state: unknown): Promise<void> {
      const prevUrl = String(page.url() || '');
      const oldContext = context;
      context = await browser.newContext(state ? { storageState: state } : undefined);
      page = await context.newPage();
      await oldContext.close().catch(() => undefined);
      if (prevUrl && /^https?:\/\//iu.test(prevUrl)) {
        await page.goto(prevUrl, { waitUntil: 'domcontentloaded' }).catch(() => undefined);
      }
    },
    async close() {
      await context.close().catch(() => undefined);
      await browser.close();
    },
  };
}

/** Builds a hardened Playwright-compatible `browser` sandbox tool with sealed credential/card form filling, snapshots, screenshots, iframe support, and storageState hooks. */
export function createBrowserTool(options: BrowserToolOptions = {}): BrowserToolPack {
  const maxTextChars = options.maxTextChars ?? 65_536;
  let activeDriver: BrowserDriver | null = null;
  let pendingRestoreState: unknown = undefined;
  let hasPendingRestore = false;

  const getDriver = async (): Promise<BrowserDriver> => {
    if (activeDriver) return activeDriver;
    if (typeof options.driver === 'function') {
      activeDriver = await options.driver();
    } else if (options.driver) {
      activeDriver = options.driver;
    } else {
      activeDriver = await createPlaywrightDriver({
        ...(options.cdpUrl ? { cdpUrl: options.cdpUrl } : {}),
        ...(options.cdpHeaders ? { cdpHeaders: options.cdpHeaders } : {}),
        ...(options.cdpTimeoutMs !== undefined ? { cdpTimeoutMs: options.cdpTimeoutMs } : {}),
      });
    }
    if (hasPendingRestore && activeDriver.restoreStorageState) {
      const state = pendingRestoreState;
      pendingRestoreState = undefined;
      hasPendingRestore = false;
      await activeDriver.restoreStorageState(state);
    }
    return activeDriver;
  };

  const browserSchema: Record<string, unknown> = {
    type: 'object',
    required: ['action'],
    properties: {
      action: {
        type: 'string',
        enum: [
          'navigate',
          'click',
          'submit',
          'fill',
          'fill_credential',
          'fill_secret',
          'fill_card',
          'extract_text',
          'snapshot',
          'screenshot',
          'wait_for',
          'select_option',
          'press',
          'scroll',
          'list_frames',
          'get_url',
        ],
      },
      url: { type: 'string', description: 'Target http(s) URL for navigate (or current page origin hint for checkout gating).' },
      origin: { type: 'string', description: 'Optional current page origin for checkout/payment authorization gating.' },
      selector: { type: 'string', description: 'CSS selector for click, submit, fill, fill_secret/fill_credential, select_option, press, wait_for, scroll, screenshot, or extract_text.' },
      frameSelector: { type: 'string', description: 'Optional iframe CSS selector (e.g. Stripe/Braintree payment iframe) for click, submit, fill, fill_credential, fill_secret, fill_card, select_option, press, or wait_for.' },
      value: { type: 'string', description: 'Plain text value for fill or select_option.' },
      ref: { type: 'string', description: 'Opaque credential or ephemeral:// reference for sealed fill_secret.' },
      credentialRef: { type: 'string', description: 'Alias of ref for sealed fill_credential.' },
      cardRef: { type: 'string', description: 'Vault or ephemeral:// payment card base reference for fill_card.' },
      fields: {
        type: 'object',
        description: 'Map of card sub-field names (number, expMonth, expYear, expiry, expiryMMYYYY, cvv, cardholder, postalCode) to CSS selectors for fill_card.',
        additionalProperties: { type: 'string' },
      },
      maxElements: { type: 'integer', minimum: 1, maximum: 500, description: 'Maximum interactive elements returned by snapshot.' },
      filter: { type: 'string', description: 'Optional case-insensitive substring filter for snapshot (keeps only matching elements).' },
      exclude: { type: 'string', description: 'Optional case-insensitive substring exclusion for snapshot (e.g. "Occupied" on seat maps).' },
      fullPage: { type: 'boolean', description: 'Capture full scrollable page in screenshot.' },
      quality: { type: 'integer', minimum: 1, maximum: 100, description: 'Optional JPEG quality (1-100) for screenshot.' },
      text: { type: 'string', description: 'Visible text to wait for in wait_for.' },
      state: { type: 'string', enum: ['visible', 'attached', 'hidden'], description: 'Target element state for wait_for.' },
      timeoutMs: { type: 'integer', minimum: 100, maximum: 60000, description: 'Timeout in milliseconds for wait_for (default 15000) or click/submit/fill/select_option/press (default 8000, max 30000).' },
      key: { type: 'string', description: 'Keyboard key name (e.g. Enter, Tab, Escape) for press.' },
      direction: { type: 'string', enum: ['down', 'up'], description: 'Scroll direction for scroll.' },
      amount: { type: 'integer', minimum: 1, maximum: 10000, description: 'Scroll pixel delta for scroll.' },
    },
  };

  const siteAllowedByEntry = (pageUrl: URL, site: string): boolean => {
    const siteNorm = site.trim();
    if (!siteNorm) return true;
    return /^https?:\/\//iu.test(siteNorm)
      ? pageUrl.origin === new URL(siteNorm).origin
      : pageUrl.hostname.toLowerCase() === siteNorm.toLowerCase();
  };

  const handler: SandboxToolHandler = async (input, ctx) => {
    const action = String(input.action ?? '');
    if (ctx.enableInternet === false) {
      throw new Error('outbound internet egress is disabled for this agent');
    }
    const driver = await getDriver();
    const frameSelector = typeof input.frameSelector === 'string' && input.frameSelector.trim() ? input.frameSelector.trim() : undefined;
    const actionTimeoutMs = typeof input.timeoutMs === 'number' && Number.isFinite(input.timeoutMs) && input.timeoutMs > 0 ? Math.floor(input.timeoutMs) : undefined;
    const frameOpts = frameSelector ? { frameSelector } : undefined;
    const actionOpts = frameSelector || actionTimeoutMs !== undefined
      ? { ...(frameSelector ? { frameSelector } : {}), ...(actionTimeoutMs !== undefined ? { timeoutMs: actionTimeoutMs } : {}) }
      : undefined;

    switch (action) {
      case 'navigate': {
        const url = assertAllowedOutboundUrl(String(input.url ?? ''), ctx, options);
        const nav = await driver.goto(url.toString());
        return { ...nav, untrusted: true };
      }
      case 'get_url': {
        return { url: driver.currentUrl(), untrusted: true };
      }
      case 'click':
      case 'submit': {
        const selector = String(input.selector ?? '').trim();
        if (!selector) throw new Error(`browser ${action} requires selector`);
        await driver.click(selector, actionOpts);
        return { ok: true, action, url: driver.currentUrl(), ...(frameSelector ? { frameSelector } : {}), untrusted: true };
      }
      case 'fill': {
        const selector = String(input.selector ?? '').trim();
        if (!selector) throw new Error('browser fill requires selector');
        await driver.fill(selector, String(input.value ?? ''), actionOpts);
        return { ok: true, url: driver.currentUrl(), ...(frameSelector ? { frameSelector } : {}), untrusted: true };
      }
      case 'fill_credential':
      case 'fill_secret': {
        const selector = String(input.selector ?? '').trim();
        const ref = String(input.ref ?? input.credentialRef ?? '').trim();
        if (!selector || !ref) throw new Error(`browser ${action} requires selector and ref`);
        const current = driver.currentUrl();
        if (!current) throw new Error(`browser has no active page; navigate before ${action}`);
        const pageUrl = assertAllowedOutboundUrl(current, ctx, options);
        const { baseRef, field } = parseFieldScopedRef(ref);
        const credEntry = ctx.credentials.find(c => c.ref === ref || (field !== undefined && c.ref === baseRef));
        if (!credEntry) throw new Error(`the run holds no credential ${ref}`);
        if (credEntry.site && !siteAllowedByEntry(pageUrl, credEntry.site)) {
          throw new Error(`credential ${ref} cannot be filled on ${pageUrl.origin} (restricted to ${credEntry.site})`);
        }
        if (credEntry.selector && credEntry.selector !== selector) {
          throw new Error(`credential ${ref} is restricted to selector ${credEntry.selector}`);
        }
        await ctx.useCredential(
          ref,
          {
            kind: 'fill',
            site: pageUrl.origin,
            selector,
            ...(frameSelector ? { frameSelector } : {}),
            ...(field ? { field } : {}),
          },
          {
            fill: async (sel, secretValue, fillOpts) => {
              await driver.fill(sel, secretValue, fillOpts ?? frameOpts);
            },
            setHeader() {},
          }
        );
        return {
          ok: true,
          filled: selector,
          ref,
          ...(frameSelector ? { frameSelector } : {}),
          url: pageUrl.toString(),
          untrusted: true,
        };
      }
      case 'fill_card': {
        const cardRef = String(input.cardRef ?? input.ref ?? input.credentialRef ?? '').trim();
        const rawFields = input.fields;
        if (!cardRef || !rawFields || typeof rawFields !== 'object' || Array.isArray(rawFields)) {
          throw new Error('browser fill_card requires cardRef and a fields object mapping card sub-fields to CSS selectors');
        }
        const entries = Object.entries(rawFields as Record<string, unknown>)
          .map(([k, v]) => [k.trim(), typeof v === 'string' ? v.trim() : ''] as const)
          .filter(([k, v]) => k.length > 0 && v.length > 0);
        if (entries.length === 0) {
          throw new Error('browser fill_card requires at least one non-empty selector in fields');
        }
        const current = driver.currentUrl();
        if (!current) throw new Error('browser has no active page; navigate before fill_card');
        const pageUrl = assertAllowedOutboundUrl(current, ctx, options);
        const { baseRef } = parseFieldScopedRef(cardRef);
        const filledFields: string[] = [];
        for (const [fieldName, selector] of entries) {
          const fieldRef = `${baseRef}#${fieldName}`;
          await ctx.useCredential(
            fieldRef,
            {
              kind: 'fill',
              site: pageUrl.origin,
              selector,
              field: fieldName,
              ...(frameSelector ? { frameSelector } : {}),
            },
            {
              fill: async (sel, secretValue, fillOpts) => {
                await driver.fill(sel, secretValue, fillOpts ?? frameOpts);
              },
              setHeader() {},
            }
          );
          filledFields.push(fieldName);
        }
        return {
          ok: true,
          filled: filledFields,
          cardRef: baseRef,
          ...(frameSelector ? { frameSelector } : {}),
          url: pageUrl.toString(),
          untrusted: true,
        };
      }
      case 'extract_text': {
        const selector = typeof input.selector === 'string' && input.selector.trim() ? input.selector.trim() : undefined;
        const text = await driver.textContent(selector);
        return {
          url: driver.currentUrl(),
          text: text.length > maxTextChars ? text.slice(0, maxTextChars) : text,
          truncated: text.length > maxTextChars,
          untrusted: true,
        };
      }
      case 'snapshot': {
        if (!driver.snapshot) throw new Error('browser driver does not support snapshot');
        const maxElements = typeof input.maxElements === 'number' && input.maxElements > 0 ? Math.floor(input.maxElements) : undefined;
        const selector = typeof input.selector === 'string' && input.selector.trim() ? input.selector.trim() : undefined;
        const filter = typeof input.filter === 'string' && input.filter.trim() ? input.filter.trim() : undefined;
        const exclude = typeof input.exclude === 'string' && input.exclude.trim() ? input.exclude.trim() : undefined;
        const snap = await driver.snapshot({
          ...(maxElements !== undefined ? { maxElements } : {}),
          ...(selector ? { selector } : {}),
          ...(filter ? { filter } : {}),
          ...(exclude ? { exclude } : {}),
        });
        // Avoid duplicating huge element arrays in model context when `tree` already carries every ref/name/selector/href.
        const compact = snap.elements.length > 25;
        return {
          url: snap.url,
          title: snap.title,
          tree: snap.tree,
          count: snap.elements.length,
          ...(!compact ? { elements: snap.elements } : {}),
          untrusted: true,
        };
      }
      case 'screenshot': {
        if (!driver.screenshot) throw new Error('browser driver does not support screenshot');
        const selector = typeof input.selector === 'string' && input.selector.trim() ? input.selector.trim() : undefined;
        const fullPage = typeof input.fullPage === 'boolean' ? input.fullPage : undefined;
        const quality = typeof input.quality === 'number' ? Math.floor(input.quality) : undefined;
        const shot = await driver.screenshot({
          ...(selector ? { selector } : {}),
          ...(fullPage !== undefined ? { fullPage } : {}),
          ...(quality !== undefined ? { quality } : {}),
        });
        return {
          contentBlocks: [
            {
              type: 'text',
              text: JSON.stringify({
                url: driver.currentUrl(),
                mediaType: shot.mediaType,
                ...(shot.width !== undefined ? { width: shot.width } : {}),
                ...(shot.height !== undefined ? { height: shot.height } : {}),
              }),
            },
            {
              type: 'image',
              mediaType: shot.mediaType,
              dataBase64: shot.dataBase64,
            },
          ],
          untrusted: true,
        };
      }
      case 'wait_for': {
        if (!driver.waitFor) throw new Error('browser driver does not support wait_for');
        const selector = typeof input.selector === 'string' && input.selector.trim() ? input.selector.trim() : undefined;
        const text = typeof input.text === 'string' && input.text.trim() ? input.text.trim() : undefined;
        const state = input.state === 'visible' || input.state === 'attached' || input.state === 'hidden' ? input.state : undefined;
        const timeoutMs = typeof input.timeoutMs === 'number' && input.timeoutMs > 0 ? Math.floor(input.timeoutMs) : undefined;
        await driver.waitFor({
          ...(selector ? { selector } : {}),
          ...(text ? { text } : {}),
          ...(state ? { state } : {}),
          ...(timeoutMs ? { timeoutMs } : {}),
          ...(frameSelector ? { frameSelector } : {}),
        });
        return { ok: true, url: driver.currentUrl(), untrusted: true };
      }
      case 'select_option': {
        if (!driver.selectOption) throw new Error('browser driver does not support select_option');
        const selector = String(input.selector ?? '').trim();
        const value = String(input.value ?? '');
        if (!selector) throw new Error('browser select_option requires selector');
        await driver.selectOption(selector, value, actionOpts);
        return { ok: true, selector, value, url: driver.currentUrl(), ...(frameSelector ? { frameSelector } : {}), untrusted: true };
      }
      case 'press': {
        if (!driver.press) throw new Error('browser driver does not support press');
        const key = String(input.key ?? '').trim();
        if (!key) throw new Error('browser press requires key');
        const selector = typeof input.selector === 'string' && input.selector.trim() ? input.selector.trim() : undefined;
        await driver.press(key, selector, actionOpts);
        return { ok: true, key, ...(selector ? { selector } : {}), url: driver.currentUrl(), ...(frameSelector ? { frameSelector } : {}), untrusted: true };
      }
      case 'scroll': {
        if (!driver.scroll) throw new Error('browser driver does not support scroll');
        const direction = input.direction === 'up' ? 'up' : 'down';
        const amount = typeof input.amount === 'number' && input.amount > 0 ? Math.floor(input.amount) : undefined;
        const selector = typeof input.selector === 'string' && input.selector.trim() ? input.selector.trim() : undefined;
        await driver.scroll({ direction, ...(amount !== undefined ? { amount } : {}), ...(selector ? { selector } : {}) });
        return { ok: true, direction, url: driver.currentUrl(), untrusted: true };
      }
      case 'list_frames': {
        if (!driver.listFrames) throw new Error('browser driver does not support list_frames');
        const frames = await driver.listFrames();
        return { url: driver.currentUrl(), frames, untrusted: true };
      }
      default:
        throw new Error(`unknown browser action: ${action}`);
    }
  };

  const definition: AgentSandboxTool = {
    name: 'browser',
    description:
      'Drives a headless Playwright browser (navigate, snapshot, screenshot, click, submit, fill, select_option, press, scroll, wait_for, list_frames, sealed fill_credential/fill_secret/fill_card, extract_text, get_url; results are untrusted data).',
    inputSchema: browserSchema,
    class: 'internalWrite',
    untrusted: true,
  };

  return {
    definitions: [definition],
    handlers: { browser: handler },
    schemas: { browser: { description: definition.description, inputSchema: browserSchema } },
    currentUrl() {
      return activeDriver?.currentUrl() ?? '';
    },
    async exportStorageState() {
      if (!activeDriver?.exportStorageState) return undefined;
      return activeDriver.exportStorageState();
    },
    async restoreStorageState(state: unknown) {
      if (!activeDriver) {
        pendingRestoreState = state;
        hasPendingRestore = true;
        return;
      }
      if (activeDriver.restoreStorageState) {
        await activeDriver.restoreStorageState(state);
      }
    },
    async close() {
      if (activeDriver?.close) await activeDriver.close();
      activeDriver = null;
      pendingRestoreState = undefined;
      hasPendingRestore = false;
    },
  };
}
