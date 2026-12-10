import type { IncomingMessage, RequestOptions } from 'node:http';
import { StackConfigError, type StackEnv } from './stackconfig.js';

/*
The targets an outbound webhook may reach (SSRF policy).

A callback URL is checked twice: when a client subscribes
(checkWebhookUrl, on the URL's text) and when the delivery worker connects
(checkWebhookAddress, on each address the name resolves to). The second
check catches DNS rebinding: a name that passed the first but now resolves
to a refused address.

By default a target must use https and must not be, or resolve to, a
private, loopback, link-local, CGNAT, multicast, unspecified, reserved or
cloud metadata address, nor be a local name (localhost, *.localhost,
*.local, *.internal or a name without a dot). An operator opts in to
internal targets with allowHosts (exact names, or ".suffix" for any name
under suffix) and allowCidrs, and to plain http for those targets alone
with allowHttp. Cloud metadata (169.254.169.254, fd00:ec2::254,
metadata.google.internal), link-local (169.254.0.0/16, fe80::/10, where
metadata services answer), multicast and unspecified addresses are refused
whatever the allowlist says.

postWebhook is the delivery worker's POST. It sends over node:http and
node:https with a `lookup` of its own: the name is resolved once, every
address is checked, and the socket connects to the checked addresses, with
TLS still verifying the certificate against the name. Nothing re-resolves
the name between the check and the connect, so DNS rebinding has no
window. Bun's fetch has no such hook: a worker that checks the addresses
and then calls fetch leaves the window between its own lookup and fetch's,
in which the name can resolve elsewhere. Use postWebhook, not fetch.

The Go (mcp/webhook_policy.go) and Rust (mcp/webhook_policy.rs) runtimes
decide alike: runtime/http/testdata/mcp_webhook_policy_parity.json.
*/

/** Why a webhook target is refused, the same in every runtime. */
export type WebhookRefusalReason =
  | 'invalid_url'
  | 'credentials'
  | 'https_required'
  | 'metadata'
  | 'link_local'
  | 'loopback'
  | 'private'
  | 'cgnat'
  | 'multicast'
  | 'unspecified'
  | 'reserved'
  | 'local_name'
  | 'unresolved';

/** Every refusal reason. */
export const WEBHOOK_REFUSAL_REASONS: readonly WebhookRefusalReason[] = [
  'invalid_url',
  'credentials',
  'https_required',
  'metadata',
  'link_local',
  'loopback',
  'private',
  'cgnat',
  'multicast',
  'unspecified',
  'reserved',
  'local_name',
  'unresolved',
];

/** The environment variables loadWebhookPolicy reads. */
export const MCP_WEBHOOK_ALLOW_HOSTS = 'MCP_WEBHOOK_ALLOW_HOSTS';
export const MCP_WEBHOOK_ALLOW_CIDRS = 'MCP_WEBHOOK_ALLOW_CIDRS';
export const MCP_WEBHOOK_ALLOW_HTTP = 'MCP_WEBHOOK_ALLOW_HTTP';

/** Which targets an outbound webhook may reach. `{}` is the default: https to public addresses only. */
export interface McpWebhookPolicy {
  /** Host names a target may have though they are local names or resolve to private addresses: an exact name, or `.suffix` for every name under suffix (not suffix itself). */
  readonly allowHosts?: readonly string[];
  /** Ranges such as `10.0.0.0/8` a target's address may be in though they are private, loopback, CGNAT or reserved. An IPv4 address mapped into IPv6 or translated by NAT64 is matched as the IPv4 address. */
  readonly allowCidrs?: readonly string[];
  /** Plain http to an allowlisted target (a host in allowHosts, or an address literal in allowCidrs), never to others. */
  readonly allowHttp?: boolean;
  /** http and https to localhost, 127.0.0.1 and ::1, for local tests. */
  readonly allowInsecureLocalhost?: boolean;
}

/** A webhook target the policy refuses. */
export class WebhookRefusal extends Error {
  readonly reason: WebhookRefusalReason;

  constructor(reason: WebhookRefusalReason, message: string) {
    super(message);
    this.name = 'WebhookRefusal';
    this.reason = reason;
  }
}

type Bytes = readonly number[];
type AddressClass = Exclude<WebhookRefusalReason, 'invalid_url' | 'credentials' | 'https_required' | 'local_name' | 'unresolved'>;

/** A dotted IPv4 address, four decimal parts without leading zeros. */
function parseIPv4(text: string): Bytes | undefined {
  const parts = text.split('.');
  if (parts.length !== 4) return undefined;
  const bytes: number[] = [];
  for (const part of parts) {
    if (!/^(0|[1-9][0-9]{0,2})$/u.test(part)) return undefined;
    const n = Number(part);
    if (n > 255) return undefined;
    bytes.push(n);
  }
  return bytes;
}

/** An IPv6 address's 16 bytes, its zone dropped, with a dotted IPv4 tail allowed. */
function parseIPv6(input: string): Bytes | undefined {
  let text = input.toLowerCase();
  const zone = text.indexOf('%');
  if (zone >= 0) text = text.slice(0, zone);
  const lastColon = text.lastIndexOf(':');
  if (lastColon < 0) return undefined;
  const tail = text.slice(lastColon + 1);
  if (tail.includes('.')) {
    const v4 = parseIPv4(tail);
    if (!v4) return undefined;
    text = `${text.slice(0, lastColon + 1)}${((v4[0]! << 8) | v4[1]!).toString(16)}:${((v4[2]! << 8) | v4[3]!).toString(16)}`;
  }
  const halves = text.split('::');
  if (halves.length > 2) return undefined;
  const groupsOf = (half: string) => (half === '' ? [] : half.split(':'));
  const head = groupsOf(halves[0]!);
  const rest = halves.length === 2 ? groupsOf(halves[1]!) : [];
  const missing = 8 - head.length - rest.length;
  if (halves.length === 1 ? missing !== 0 : missing < 1) return undefined;
  const groups = [...head, ...Array<string>(halves.length === 2 ? missing : 0).fill('0'), ...rest];
  const bytes: number[] = [];
  for (const group of groups) {
    if (!/^[0-9a-f]{1,4}$/u.test(group)) return undefined;
    const n = parseInt(group, 16);
    bytes.push(n >> 8, n & 0xff);
  }
  return bytes;
}

function parseAddress(text: string): Bytes | undefined {
  return parseIPv4(text) ?? (text.includes(':') ? parseIPv6(text) : undefined);
}

function formatAddress(bytes: Bytes): string {
  if (bytes.length === 4) return bytes.join('.');
  const groups: string[] = [];
  for (let i = 0; i < 16; i += 2) groups.push(((bytes[i]! << 8) | bytes[i + 1]!).toString(16));
  return groups.join(':');
}

interface Cidr {
  readonly bytes: Bytes;
  readonly bits: number;
}

/** A range such as 10.0.0.0/8 or fd00::/8, or undefined for text that is none. */
function parseCidr(text: string): Cidr | undefined {
  const slash = text.indexOf('/');
  if (slash < 0) return undefined;
  const addressText = text.slice(0, slash);
  const bitsText = text.slice(slash + 1);
  if (addressText.includes('%') || !/^(0|[1-9][0-9]{0,2})$/u.test(bitsText)) return undefined;
  const bytes = parseIPv4(addressText) ?? (addressText.includes(':') ? parseIPv6(addressText) : undefined);
  if (!bytes) return undefined;
  const bits = Number(bitsText);
  if (bits > bytes.length * 8) return undefined;
  return { bytes, bits };
}

function contains(cidr: Cidr, address: Bytes): boolean {
  if (cidr.bytes.length !== address.length) return false;
  for (let bit = 0; bit < cidr.bits; bit++) {
    const mask = 0x80 >> bit % 8;
    if ((cidr.bytes[bit >> 3]! & mask) !== (address[bit >> 3]! & mask)) return false;
  }
  return true;
}

function cidr(text: string): Cidr {
  const parsed = parseCidr(text);
  if (!parsed) throw new Error(`bad range ${text}`);
  return parsed;
}

/** The ranges in the order they are matched: the first that holds an address names its class. */
const RANGES: readonly (readonly [Cidr, AddressClass])[] = (
  [
    ['169.254.169.254/32', 'metadata'],
    ['0.0.0.0/8', 'unspecified'],
    ['127.0.0.0/8', 'loopback'],
    ['10.0.0.0/8', 'private'],
    ['172.16.0.0/12', 'private'],
    ['192.168.0.0/16', 'private'],
    ['100.64.0.0/10', 'cgnat'],
    ['169.254.0.0/16', 'link_local'],
    ['192.0.0.0/24', 'reserved'],
    ['192.0.2.0/24', 'reserved'],
    ['198.18.0.0/15', 'reserved'],
    ['198.51.100.0/24', 'reserved'],
    ['203.0.113.0/24', 'reserved'],
    ['224.0.0.0/4', 'multicast'],
    ['240.0.0.0/4', 'reserved'],
    ['fd00:ec2::254/128', 'metadata'],
    ['::/128', 'unspecified'],
    ['::1/128', 'loopback'],
    ['fe80::/10', 'link_local'],
    ['fc00::/7', 'private'],
    ['fec0::/10', 'private'],
    ['ff00::/8', 'multicast'],
    ['::/8', 'reserved'],
    ['100::/64', 'reserved'],
    ['2001:db8::/32', 'reserved'],
  ] as const
).map(([text, cls]) => [cidr(text), cls] as const);

const MAPPED = cidr('::ffff:0:0/96');
const NAT64 = cidr('64:ff9b::/96');

/** An address as it is classified: an IPv4 address mapped into IPv6 or translated by NAT64 as that IPv4 address. */
function webhookAddress(bytes: Bytes): Bytes {
  if (bytes.length === 16 && (contains(MAPPED, bytes) || contains(NAT64, bytes))) return bytes.slice(12);
  return bytes;
}

function classify(bytes: Bytes): AddressClass | undefined {
  for (const [range, cls] of RANGES) {
    if (contains(range, bytes)) return cls;
  }
  return undefined;
}

/** Whether no allowlist opens a class. */
function unconditional(cls: AddressClass): boolean {
  return cls === 'metadata' || cls === 'link_local' || cls === 'multicast' || cls === 'unspecified';
}

function normalizeHost(host: string): string {
  let h = host.toLowerCase();
  if (h.startsWith('[') && h.endsWith(']')) h = h.slice(1, -1);
  return h.endsWith('.') ? h.slice(0, -1) : h;
}

function isLocalhostName(host: string): boolean {
  return host === 'localhost' || host === '127.0.0.1' || host === '::1';
}

function hostAllowed(policy: McpWebhookPolicy, host: string): boolean {
  for (const raw of policy.allowHosts ?? []) {
    const entry = normalizeHost(raw);
    if (entry === '') continue;
    if (entry.startsWith('.') ? host.endsWith(entry) && host.length > entry.length : host === entry) return true;
  }
  return false;
}

function cidrAllowed(policy: McpWebhookPolicy, address: Bytes): boolean {
  for (const text of policy.allowCidrs ?? []) {
    const range = parseCidr(text.trim());
    if (!range) throw new TypeError(`allowCidrs: ${JSON.stringify(text)} is not a range such as 10.0.0.0/8 or fd00::/8`);
    if (contains(range, address)) return true;
  }
  return false;
}

const hyphenated = (cls: string) => cls.replace(/_/gu, '-');

function checkBytes(policy: McpWebhookPolicy, host: string, original: Bytes, literal: boolean): void {
  const address = webhookAddress(original);
  const cls = classify(address);
  if (cls === undefined) return;
  if (!unconditional(cls)) {
    if (cidrAllowed(policy, address) || hostAllowed(policy, host)) return;
    const text = formatAddress(address);
    if (policy.allowInsecureLocalhost && isLocalhostName(host) && (text === '127.0.0.1' || text === '0:0:0:0:0:0:0:1')) return;
  }
  if (literal) throw new WebhookRefusal(cls, `webhook target ${host} is a ${hyphenated(cls)} address`);
  throw new WebhookRefusal(cls, `webhook target ${host} resolves to ${formatAddress(address)}, a ${hyphenated(cls)} address`);
}

/**
 * Decides an address a target's host resolved to, when the delivery worker
 * connects: a public address passes; a private, loopback, CGNAT or reserved
 * one passes when it is in allowCidrs or host is in allowHosts; a metadata,
 * link-local, multicast or unspecified one never does. Throws a
 * WebhookRefusal.
 */
export function checkWebhookAddress(host: string, address: string, policy: McpWebhookPolicy = {}): void {
  const bytes = parseAddress(address);
  if (!bytes) throw new WebhookRefusal('unresolved', `webhook target ${host} resolved to ${JSON.stringify(address)}, which is no address`);
  checkBytes(policy, normalizeHost(host), bytes, false);
}

/** Whether a host name is one only a local resolver answers. */
function isLocalName(host: string): boolean {
  return host === 'localhost' || host.endsWith('.localhost') || host.endsWith('.local') || host.endsWith('.internal') || !host.includes('.');
}

function validHostName(host: string): boolean {
  return host !== '' && host.length <= 253 && /^[a-z0-9._-]+$/u.test(host);
}

/**
 * Decides a callback URL's text: it must parse, carry no credentials, use
 * https (or http to an allowlisted target when allowHttp is set), and name
 * no refused address or local name unless the allowlist opens it. Returns
 * the parsed URL; throws a WebhookRefusal.
 */
export function checkWebhookUrl(rawUrl: string, policy: McpWebhookPolicy = {}): URL {
  let parsed: URL;
  try {
    if (rawUrl.includes('\\')) throw new Error('backslash');
    parsed = new URL(rawUrl);
  } catch {
    throw new WebhookRefusal('invalid_url', `invalid callback URL ${JSON.stringify(rawUrl)}`);
  }
  if (parsed.username !== '' || parsed.password !== '') {
    throw new WebhookRefusal('credentials', 'callback URL must not contain credentials');
  }
  const scheme = parsed.protocol.toLowerCase();
  if (scheme !== 'https:' && scheme !== 'http:') throw new WebhookRefusal('https_required', 'callback URL must use https://');
  const host = normalizeHost(parsed.hostname);
  let allowlisted: boolean;
  const literal = parseAddress(host);
  if (literal) {
    checkBytes(policy, host, literal, true);
    allowlisted = cidrAllowed(policy, webhookAddress(literal));
  } else {
    if (!validHostName(host)) throw new WebhookRefusal('invalid_url', `invalid callback URL host ${JSON.stringify(host)}`);
    if (host === 'metadata.google.internal') throw new WebhookRefusal('metadata', `webhook target ${host} is a cloud metadata service`);
    allowlisted = hostAllowed(policy, host);
    if (isLocalName(host) && !allowlisted && !(policy.allowInsecureLocalhost && host === 'localhost')) {
      throw new WebhookRefusal('local_name', `webhook target ${host} is a local name`);
    }
  }
  if (scheme === 'http:' && !(policy.allowHttp && allowlisted) && !(policy.allowInsecureLocalhost && isLocalhostName(host))) {
    throw new WebhookRefusal('https_required', 'callback URL must use https://');
  }
  return parsed;
}

/**
 * Reads a policy from MCP_WEBHOOK_ALLOW_HOSTS, host names or `.suffix`
 * entries separated by commas; MCP_WEBHOOK_ALLOW_CIDRS, ranges such as
 * 10.0.0.0/8 separated by commas; and MCP_WEBHOOK_ALLOW_HTTP, true or
 * false. Unset or empty settings allow nothing. A value it cannot read
 * throws an Error that names its variable: a server does not start on a
 * policy it cannot enforce.
 */
export function parseWebhookPolicy(env: StackEnv): McpWebhookPolicy {
  const allowHosts: string[] = [];
  for (const raw of (env[MCP_WEBHOOK_ALLOW_HOSTS] ?? '').split(',')) {
    const entry = raw.trim().toLowerCase();
    if (entry === '') continue;
    let name = entry.startsWith('.') ? entry.slice(1) : entry;
    if (name.endsWith('.')) name = name.slice(0, -1);
    const bare = name.startsWith('[') && name.endsWith(']') ? name.slice(1, -1) : name;
    if (parseAddress(bare)) {
      throw new Error(`${MCP_WEBHOOK_ALLOW_HOSTS}: ${JSON.stringify(raw)} is an address; list it in ${MCP_WEBHOOK_ALLOW_CIDRS} as a range such as ${bare}/32`);
    }
    if (!validHostName(name) || name.includes('..') || name.startsWith('.')) {
      throw new Error(`${MCP_WEBHOOK_ALLOW_HOSTS}: ${JSON.stringify(raw.trim())} is not a host name or a .suffix such as .svc.cluster.local`);
    }
    allowHosts.push(entry.startsWith('.') ? `.${name}` : name);
  }
  const allowCidrs: string[] = [];
  for (const raw of (env[MCP_WEBHOOK_ALLOW_CIDRS] ?? '').split(',')) {
    const entry = raw.trim();
    if (entry === '') continue;
    if (!parseCidr(entry)) throw new Error(`${MCP_WEBHOOK_ALLOW_CIDRS}: ${JSON.stringify(entry)} is not a range such as 10.0.0.0/8 or fd00::/8`);
    allowCidrs.push(entry);
  }
  const httpText = env[MCP_WEBHOOK_ALLOW_HTTP] ?? '';
  const http = httpText.trim().toLowerCase();
  if (http !== '' && http !== 'true' && http !== 'false') {
    throw new Error(`${MCP_WEBHOOK_ALLOW_HTTP}: ${JSON.stringify(httpText)} is not true or false`);
  }
  return { allowHosts, allowCidrs, allowHttp: http === 'true' };
}

function processEnv(): StackEnv {
  return (globalThis as { process?: { env?: StackEnv } }).process?.env ?? {};
}

/**
 * Reads the policy from env, process.env by default, as a generated server
 * does at start: a StackConfigError that names the variable for a value no
 * server starts with.
 */
export function loadWebhookPolicy(env: StackEnv = processEnv()): McpWebhookPolicy {
  try {
    return parseWebhookPolicy(env);
  } catch (error) {
    throw new StackConfigError([error instanceof Error ? error.message : String(error)]);
  }
}

/** Resolves a host name to its addresses. */
export type WebhookResolver = (hostname: string) => Promise<readonly string[]>;

// The modules postWebhook loads, named in variables so a bundler leaves the
// imports to the runtime: a Worker's bundle has no node:dns or node:https.
const DNS_MODULE = 'node:dns/promises';
const HTTP_MODULE = 'node:http';
const HTTPS_MODULE = 'node:https';

async function systemResolver(hostname: string): Promise<readonly string[]> {
  const dns = (await import(DNS_MODULE)) as {
    lookup(host: string, options: { all: true; verbatim: true }): Promise<readonly { address: string }[]>;
  };
  return (await dns.lookup(hostname, { all: true, verbatim: true })).map(entry => entry.address);
}

type LookupCallback = (error: Error | null, address: string | readonly { address: string; family: number }[], family?: number) => void;

/**
 * A node:net `lookup` for a webhook target: resolves the name, checks every
 * address against the policy, and answers the checked addresses, so the
 * socket connects to an address the policy allows. A name with any refused
 * address, or none, fails with a WebhookRefusal.
 */
export function webhookLookup(
  policy: McpWebhookPolicy = {},
  resolve: WebhookResolver = systemResolver
): (hostname: string, options: { all?: boolean } | number | undefined, callback: LookupCallback) => void {
  return (hostname, options, callback) => {
    void (async () => {
      let addresses: readonly string[];
      try {
        addresses = await resolve(hostname);
      } catch (error) {
        throw new WebhookRefusal('unresolved', `webhook target ${hostname} does not resolve: ${error instanceof Error ? error.message : String(error)}`);
      }
      if (addresses.length === 0) throw new WebhookRefusal('unresolved', `webhook target ${hostname} does not resolve`);
      for (const address of addresses) checkWebhookAddress(hostname, address, policy);
      return addresses.map(address => ({ address, family: address.includes(':') ? 6 : 4 }));
    })().then(
      found => {
        if (typeof options === 'object' && options?.all) callback(null, found);
        else callback(null, found[0]!.address, found[0]!.family);
      },
      error => callback(error instanceof Error ? error : new Error(String(error)), '', 0)
    );
  };
}

/** What a webhook's endpoint answered. */
export interface WebhookResponse {
  readonly status: number;
  readonly headers: Readonly<Record<string, string | readonly string[] | undefined>>;
  /** The response body as text, at most 64 KiB of it. */
  readonly body: string;
}

/** A webhook POST. */
export interface WebhookPost {
  readonly headers?: Readonly<Record<string, string>>;
  readonly body: string | Uint8Array;
  /** Milliseconds before the request is abandoned; 30 seconds by default. */
  readonly timeoutMs?: number;
}

const MAX_RESPONSE_BYTES = 64 * 1024;

/**
 * POSTs a webhook to a callback URL under a policy: the URL is checked,
 * then the connection goes through webhookLookup, on a socket of its own
 * (no pooled one), through no proxy, following no redirect. Rejects with a
 * WebhookRefusal for a target the policy refuses, before anything is sent.
 */
export async function postWebhook(
  url: string,
  post: WebhookPost,
  policy: McpWebhookPolicy = {},
  options: { readonly resolve?: WebhookResolver } = {}
): Promise<WebhookResponse> {
  const target = checkWebhookUrl(url, policy);
  type Requester = { request(options: RequestOptions, callback: (response: IncomingMessage) => void): import('node:http').ClientRequest };
  const transport = (await import(target.protocol === 'https:' ? HTTPS_MODULE : HTTP_MODULE)) as Requester;
  const body = typeof post.body === 'string' ? new TextEncoder().encode(post.body) : post.body;
  const timeoutMs = post.timeoutMs ?? 30_000;
  return await new Promise<WebhookResponse>((resolve, reject) => {
    const request = transport.request(
      {
        protocol: target.protocol,
        hostname: target.hostname.replace(/^\[|\]$/gu, ''),
        port: target.port === '' ? undefined : Number(target.port),
        path: `${target.pathname}${target.search}`,
        method: 'POST',
        headers: { ...post.headers, 'content-length': String(body.byteLength) },
        agent: false,
        lookup: webhookLookup(policy, options.resolve) as unknown as RequestOptions['lookup'],
      },
      response => {
        const chunks: Uint8Array[] = [];
        let size = 0;
        response.on('data', (chunk: Uint8Array) => {
          if (size < MAX_RESPONSE_BYTES) chunks.push(chunk.subarray(0, MAX_RESPONSE_BYTES - size));
          size += chunk.byteLength;
        });
        response.on('end', () => {
          const all = new Uint8Array(chunks.reduce((n, c) => n + c.byteLength, 0));
          let at = 0;
          for (const chunk of chunks) {
            all.set(chunk, at);
            at += chunk.byteLength;
          }
          resolve({ status: response.statusCode ?? 0, headers: response.headers, body: new TextDecoder().decode(all) });
        });
        response.on('error', reject);
      }
    );
    request.setTimeout(timeoutMs, () => request.destroy(new Error(`webhook POST to ${target.host} timed out after ${timeoutMs} ms`)));
    request.on('error', reject);
    request.end(body);
  });
}
