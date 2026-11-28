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

/** Builds hardened `fetch` (read-only GET/HEAD) and `http_request` (general HTTP + credentialed broker support) tools. */
export function createHardenedFetchTools(options: HardenedNetworkOptions = {}): SandboxToolPack {
  const callFetch = options.fetch ?? globalThis.fetch;
  const maxBytes = options.maxResponseBytes ?? 262_144;
  const timeoutMs = options.timeoutMs ?? 15_000;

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
        return {
          status: res.status,
          url: url.toString(),
          contentType: res.headers.get('content-type') ?? '',
          body: raw.length > maxBytes ? raw.slice(0, maxBytes) : raw,
          truncated: raw.length > maxBytes,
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
      return {
        status: res.status,
        url: url.toString(),
        contentType: res.headers.get('content-type') ?? '',
        body: raw.length > maxBytes ? raw.slice(0, maxBytes) : raw,
        truncated: raw.length > maxBytes,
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

/** Minimal Playwright-compatible page driver interface (injectable for tests or backed by lazy playwright). */
export interface BrowserDriver {
  currentUrl(): string;
  goto(url: string): Promise<{ readonly url: string; readonly title: string; readonly status?: number }>;
  click(selector: string): Promise<void>;
  fill(selector: string, value: string): Promise<void>;
  textContent(selector?: string): Promise<string>;
  close?(): Promise<void>;
}

/** Options for createBrowserTool. */
export interface BrowserToolOptions extends HardenedNetworkOptions {
  /** Custom or mocked BrowserDriver (or async factory); lazily loads `playwright` chromium when omitted. */
  readonly driver?: BrowserDriver | (() => Promise<BrowserDriver>);
  /** Maximum characters returned from extract_text; defaults to 65536. */
  readonly maxTextChars?: number;
}

async function createPlaywrightDriver(): Promise<BrowserDriver> {
  const modName = 'playwright';
  const pw = (await import(modName).catch(() => null)) as { chromium?: { launch(opts?: Record<string, unknown>): Promise<any> } } | null;
  if (!pw?.chromium) {
    throw new Error('playwright is not installed in this sandbox container; install playwright or supply a BrowserDriver');
  }
  const browser = await pw.chromium.launch({ headless: true });
  const page = await browser.newPage();
  return {
    currentUrl: () => String(page.url() || ''),
    async goto(url: string) {
      const resp = await page.goto(url, { waitUntil: 'domcontentloaded' });
      return { url: String(page.url()), title: String(await page.title()), ...(resp ? { status: Number(resp.status()) } : {}) };
    },
    async click(selector: string) {
      await page.click(selector);
    },
    async fill(selector: string, value: string) {
      await page.fill(selector, value);
    },
    async textContent(selector?: string) {
      const text = selector ? await page.textContent(selector) : await page.innerText('body');
      return String(text ?? '');
    },
    async close() {
      await browser.close();
    },
  };
}

/** Builds a hardened Playwright-compatible `browser` sandbox tool with sealed credential form filling. */
export function createBrowserTool(options: BrowserToolOptions = {}): SandboxToolPack & { close(): Promise<void> } {
  const maxTextChars = options.maxTextChars ?? 65_536;
  let activeDriver: BrowserDriver | null = null;

  const getDriver = async (): Promise<BrowserDriver> => {
    if (activeDriver) return activeDriver;
    if (typeof options.driver === 'function') {
      activeDriver = await options.driver();
    } else if (options.driver) {
      activeDriver = options.driver;
    } else {
      activeDriver = await createPlaywrightDriver();
    }
    return activeDriver;
  };

  const browserSchema: Record<string, unknown> = {
    type: 'object',
    required: ['action'],
    properties: {
      action: { type: 'string', enum: ['navigate', 'click', 'submit', 'fill', 'fill_credential', 'fill_secret', 'extract_text'] },
      url: { type: 'string', description: 'Target http(s) URL for navigate.' },
      selector: { type: 'string', description: 'CSS selector for click, submit, fill, fill_secret/fill_credential, or extract_text.' },
      value: { type: 'string', description: 'Plain text value for fill.' },
      ref: { type: 'string', description: 'Opaque credential or ephemeral:// reference for sealed fill_secret.' },
      credentialRef: { type: 'string', description: 'Alias of ref for sealed fill_credential.' },
    },
  };

  const handler: SandboxToolHandler = async (input, ctx) => {
    const action = String(input.action ?? '');
    if (ctx.enableInternet === false) {
      throw new Error('outbound internet egress is disabled for this agent');
    }
    const driver = await getDriver();
    switch (action) {
      case 'navigate': {
        const url = assertAllowedOutboundUrl(String(input.url ?? ''), ctx, options);
        const nav = await driver.goto(url.toString());
        return { ...nav, untrusted: true };
      }
      case 'click':
      case 'submit': {
        const selector = String(input.selector ?? '').trim();
        if (!selector) throw new Error(`browser ${action} requires selector`);
        await driver.click(selector);
        return { ok: true, action, url: driver.currentUrl(), untrusted: true };
      }
      case 'fill': {
        const selector = String(input.selector ?? '').trim();
        if (!selector) throw new Error('browser fill requires selector');
        await driver.fill(selector, String(input.value ?? ''));
        return { ok: true, url: driver.currentUrl(), untrusted: true };
      }
      case 'fill_credential':
      case 'fill_secret': {
        const selector = String(input.selector ?? '').trim();
        const ref = String(input.ref ?? input.credentialRef ?? '').trim();
        if (!selector || !ref) throw new Error(`browser ${action} requires selector and ref`);
        const current = driver.currentUrl();
        if (!current) throw new Error(`browser has no active page; navigate before ${action}`);
        const pageUrl = assertAllowedOutboundUrl(current, ctx, options);
        const credEntry = ctx.credentials.find(c => c.ref === ref);
        if (!credEntry) throw new Error(`the run holds no credential ${ref}`);
        if (credEntry.site) {
          const siteNorm = credEntry.site.trim();
          const matches = /^https?:\/\//iu.test(siteNorm)
            ? pageUrl.origin === new URL(siteNorm).origin
            : pageUrl.hostname.toLowerCase() === siteNorm.toLowerCase();
          if (!matches) throw new Error(`credential ${ref} cannot be filled on ${pageUrl.origin} (restricted to ${credEntry.site})`);
        }
        if (credEntry.selector && credEntry.selector !== selector) {
          throw new Error(`credential ${ref} is restricted to selector ${credEntry.selector}`);
        }
        await ctx.useCredential(
          ref,
          { kind: 'fill', site: pageUrl.origin, selector },
          {
            fill: async (sel, secretValue) => {
              await driver.fill(sel, secretValue);
            },
            setHeader() {},
          }
        );
        return { ok: true, filled: selector, ref, url: pageUrl.toString(), untrusted: true };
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
      default:
        throw new Error(`unknown browser action: ${action}`);
    }
  };

  const definition: AgentSandboxTool = {
    name: 'browser',
    description: 'Drives a headless Playwright browser (navigate, click, fill, sealed fill_credential, extract_text; results are untrusted data).',
    inputSchema: browserSchema,
    class: 'internalWrite',
    untrusted: true,
  };

  return {
    definitions: [definition],
    handlers: { browser: handler },
    schemas: { browser: { description: definition.description, inputSchema: browserSchema } },
    async close() {
      if (activeDriver?.close) await activeDriver.close();
      activeDriver = null;
    },
  };
}
