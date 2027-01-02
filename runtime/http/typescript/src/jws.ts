import { decodeBase64url } from './encoding.js';
import { readCapped } from './read-capped.js';

const encoder = new TextEncoder();
const decoder = new TextDecoder();

function isObject(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

/** A compact JWS header or payload is an unpadded base64url JSON object. */
export function jsonSegment(segment: string): Record<string, unknown> | undefined {
  const bytes = decodeBase64url(segment);
  if (!bytes) return undefined;
  try {
    const value: unknown = JSON.parse(decoder.decode(bytes));
    return isObject(value) ? value : undefined;
  } catch {
    return undefined;
  }
}

interface CompactJws {
  header: Record<string, unknown>;
  payload: Record<string, unknown>;
  signature: Uint8Array<ArrayBuffer>;
  signingInput: string;
}

/** Preserve the exact encoded bytes signed by the issuer. Each verifier maps the two errors itself. */
export function parseCompactJws(token: string, requireNonempty = false): CompactJws | 'malformed' | 'encoding' {
  const parts = token.split('.');
  if (parts.length !== 3 || (requireNonempty && parts.includes(''))) return 'malformed';
  const header = jsonSegment(parts[0]!);
  const payload = jsonSegment(parts[1]!);
  const signature = decodeBase64url(parts[2]!);
  if (!header || !payload || !signature) return 'encoding';
  return { header, payload, signature, signingInput: `${parts[0]}.${parts[1]}` };
}

const algorithms = {
  RS256: {
    importAs: { name: 'RSASSA-PKCS1-v1_5', hash: 'SHA-256' },
    verifyAs: { name: 'RSASSA-PKCS1-v1_5' },
  },
  ES256: {
    importAs: { name: 'ECDSA', namedCurve: 'P-256' },
    verifyAs: { name: 'ECDSA', hash: 'SHA-256' },
  },
  EdDSA: {
    importAs: { name: 'Ed25519' },
    verifyAs: { name: 'Ed25519' },
  },
};

export type JwsAlgorithm = keyof typeof algorithms;

export function isAlgorithm(value: unknown): value is JwsAlgorithm {
  return typeof value === 'string' && Object.hasOwn(algorithms, value);
}

export function normalizeAlg(value: unknown): unknown {
  return value === 'Ed25519' ? 'EdDSA' : value;
}

/** Snapshot the public material, with the only algorithm its key type can verify. */
export interface UsableKey {
  readonly algorithm: JwsAlgorithm;
  readonly material: JsonWebKey;
  imported?: Promise<CryptoKey>;
}

/** Ignore leading zeros when applying RSA size limits. */
function bitLength(bytes: Uint8Array): number {
  const start = bytes.findIndex(byte => byte !== 0);
  if (start < 0) return 0;
  return (bytes.length - start - 1) * 8 + (32 - Math.clz32(bytes[start]!));
}

function member(jwk: Record<string, unknown>, name: string): { text: string; bytes: Uint8Array } {
  const value = jwk[name];
  if (typeof value !== 'string' || !value) throw new Error(`the key has no ${name}`);
  // Some issuers include padding on JWK members. It is never accepted on compact JWS segments.
  const text = value.replace(/=+$/u, '');
  const bytes = decodeBase64url(text);
  if (!bytes) throw new Error(`the key's ${name} is not base64url`);
  return { text, bytes };
}

function coordinate(jwk: Record<string, unknown>, name: 'x' | 'y'): string {
  const { text, bytes } = member(jwk, name);
  if (bytes.length !== 32) throw new Error('the P-256 coordinates are not 32 bytes each');
  return text;
}

/** Throw detailed configuration errors for static keys. An off-curve point fails WebCrypto import. */
export function publicKey(jwk: Record<string, unknown>): UsableKey {
  if (jwk.d !== undefined && jwk.d !== '') throw new Error('the key carries a private member (d)');
  switch (jwk.kty) {
    case 'RSA': {
      const n = member(jwk, 'n');
      // RFC 7518's floor and the ceiling the Rust runtime verifies with.
      const bits = bitLength(n.bytes);
      if (bits < 2048) throw new Error('the RSA modulus has fewer than 2048 bits');
      if (bits > 8192) throw new Error('the RSA modulus has more than 8192 bits');
      const e = member(jwk, 'e');
      const size = bitLength(e.bytes);
      if (size < 2 || size > 31 || e.bytes[e.bytes.length - 1]! % 2 === 0) {
        throw new Error('the RSA exponent is not an odd integer from 3 to 2^31-1');
      }
      return { algorithm: 'RS256', material: { kty: 'RSA', n: n.text, e: e.text } };
    }
    case 'EC': {
      if (jwk.crv !== 'P-256') throw new Error(`the EC curve ${JSON.stringify(jwk.crv)} is not P-256`);
      return { algorithm: 'ES256', material: { kty: 'EC', crv: 'P-256', x: coordinate(jwk, 'x'), y: coordinate(jwk, 'y') } };
    }
    case 'OKP': {
      if (jwk.crv !== 'Ed25519') throw new Error(`the OKP curve ${JSON.stringify(jwk.crv)} is not Ed25519`);
      const x = member(jwk, 'x');
      if (x.bytes.length !== 32) throw new Error('the Ed25519 key is not 32 bytes');
      return { algorithm: 'EdDSA', material: { kty: 'OKP', crv: 'Ed25519', x: x.text } };
    }
    case undefined:
    case '':
      throw new Error('the key has no kty');
    default:
      throw new Error(`the key type ${JSON.stringify(jwk.kty)} is not supported`);
  }
}

interface KeyPolicy {
  algorithms?: readonly JwsAlgorithm[];
  /** Service auth and webhooks read empty optional members as absent. */
  allowEmpty?: boolean;
  /** Service auth selects the algorithm by key type and the issuer's list, independent of the JWK's alg. */
  ignoreAlg?: boolean;
}

export function usableKey(jwk: unknown, policy: KeyPolicy = {}): UsableKey | undefined {
  if (!isObject(jwk) || (!policy.allowEmpty && jwk.d === '')) return undefined;
  if (jwk.use !== undefined && jwk.use !== 'sig' && !(policy.allowEmpty && jwk.use === '')) return undefined;
  try {
    const key = publicKey(jwk);
    if (policy.algorithms && !policy.algorithms.includes(key.algorithm)) return undefined;
    if (!policy.ignoreAlg && jwk.alg !== undefined && !(policy.allowEmpty && jwk.alg === '') && normalizeAlg(jwk.alg) !== key.algorithm) {
      return undefined;
    }
    return key;
  } catch {
    return undefined;
  }
}

export function keyList(document: unknown): unknown[] {
  if (!isObject(document) || !Array.isArray(document.keys)) throw new Error('the key set has no keys list');
  return document.keys;
}

/** Keep the first usable key for each kid. OIDC indexes by algorithm and kid instead. */
export function keySet(document: unknown, policy?: KeyPolicy): Map<string, UsableKey> {
  const keys = new Map<string, UsableKey>();
  for (const jwk of keyList(document)) {
    if (!isObject(jwk) || typeof jwk.kid !== 'string' || jwk.kid === '' || keys.has(jwk.kid)) continue;
    const key = usableKey(jwk, policy);
    if (key) keys.set(jwk.kid, key);
  }
  return keys;
}

export function importKey(key: UsableKey): Promise<CryptoKey> {
  return key.imported ??= crypto.subtle.importKey('jwk', key.material, algorithms[key.algorithm].importAs, false, ['verify']);
}

export async function verifyJws(jws: CompactJws, algorithm: JwsAlgorithm, key: UsableKey): Promise<boolean> {
  if (key.algorithm !== algorithm || (algorithm !== 'RS256' && jws.signature.length !== 64)) return false;
  try {
    return await crypto.subtle.verify(algorithms[algorithm].verifyAs, await importKey(key), jws.signature, encoder.encode(jws.signingInput));
  } catch {
    return false;
  }
}

interface ClockPolicy {
  now: number;
  leeway: number;
  /** True when the exact expiration instant is already expired. */
  expInclusive?: boolean;
  expLeeway?: number;
  maxAge?: number;
}

/** The caller selects required claims, validates their types and reports failures in protocol order. */
export function checkTimeClaims(payload: Record<string, unknown>, policy: ClockPolicy) {
  const { now, leeway, expLeeway = leeway, maxAge } = policy;
  const { exp, nbf, iat } = payload;
  return {
    expired: typeof exp === 'number' && (policy.expInclusive ? now >= exp + expLeeway : now > exp + expLeeway),
    notYetValid: typeof nbf === 'number' && nbf > now + leeway,
    issuedInFuture: typeof iat === 'number' && iat > now + leeway,
    tooOld: typeof iat === 'number' && maxAge !== undefined && now - iat > maxAge,
  };
}

interface CacheOptions {
  now: () => number;
  load: (kid: string) => Promise<ReadonlyMap<string, UsableKey>>;
  /** A provider lookup for a single kid replaces or removes just that key. */
  perKid?: boolean;
  /** OIDC waits for a stale refresh before using the old key. */
  waitForRefresh?: boolean;
  maxAgeMs?: number;
  refreshMinIntervalMs?: number;
  /** A finite stale window runs from completion of the last successful fetch. */
  staleWindowMs?: number;
}

interface KeyLookup {
  key?: UsableKey;
  /** A failed refresh kept the last successful set, if any. Each protocol maps outages to its own errors. */
  failure?: { error: unknown; cold: boolean; initiated: boolean; expired: boolean };
}

/**
 * One cache per provider. Fetch on a miss or after an hour, at most once
 * a minute across all kids, including cold and failed attempts. Pending
 * callers share the same refresh. Only a successful lookup retires keys.
 */
export class JwksCache {
  private readonly keys = new Map<string, { key: UsableKey; fetchedAt: number }>();
  private fetchedAt?: number;
  private attemptedAt = -Infinity;
  private pending?: Promise<void>;
  private failure?: { error: unknown };

  constructor(private readonly options: CacheOptions) {}

  async find(kid: string): Promise<KeyLookup> {
    const { now, maxAgeMs = 3_600_000, refreshMinIntervalMs = 60_000, staleWindowMs = Infinity } = this.options;
    const start = now();
    const held = this.keys.get(kid);
    const maxStaleAge = maxAgeMs + staleWindowMs;
    if (held && start - held.fetchedAt < maxAgeMs) return { key: held.key };

    let initiated = false;
    if (this.pending) {
      if (held && !this.options.waitForRefresh && start - held.fetchedAt < maxStaleAge) return { key: held.key };
      await this.pending;
    } else if (start - this.attemptedAt >= refreshMinIntervalMs) {
      initiated = true;
      this.attemptedAt = start;
      this.pending = this.refresh(kid, start).finally(() => {
        this.pending = undefined;
      });
      await this.pending;
    }

    const after = this.keys.get(kid);
    const end = now();
    if (after && end - after.fetchedAt < maxStaleAge) return { key: after.key };
    if (!this.failure) return {};
    const cold = this.fetchedAt === undefined;
    const expired = this.fetchedAt !== undefined && end - this.fetchedAt >= maxStaleAge;
    return { failure: { error: this.failure.error, cold, initiated, expired } };
  }

  private async refresh(kid: string, start: number): Promise<void> {
    try {
      const found = await this.options.load(kid);
      const fetchedAt = this.options.staleWindowMs === undefined ? start : this.options.now();
      if (this.options.perKid) {
        const key = found.get(kid);
        if (key) this.keys.set(kid, { key, fetchedAt });
        else this.keys.delete(kid);
      } else {
        this.keys.clear();
        for (const [id, key] of found) this.keys.set(id, { key, fetchedAt });
      }
      this.fetchedAt = fetchedAt;
      this.failure = undefined;
    } catch (error) {
      this.failure = { error };
    }
  }
}

const JWKS_FETCH_TIMEOUT_MS = 10_000;
/** The most bytes a fetched key set may hold, as Go's serviceauth.HTTPFetcher and Rust's http_client read (1 MiB). */
export const MAX_KEY_SET_BYTES = 1 << 20;
/**
 * GETs the key set at url and resolves its parsed JSON, within 10 seconds
 * and of at most MAX_KEY_SET_BYTES, as Go's serviceauth.HTTPFetcher and
 * Rust's http_client fetch one; it rejects past either, and on a status
 * other than 2xx. With ca, the PEM of a CA bundle such as a Kubernetes
 * cluster's, it trusts that bundle in place of the system's roots, through
 * Bun's `tls.ca` fetch option; a runtime whose fetch takes no CA, Node.js
 * among them, is refused rather than let fall back to the system's roots,
 * and a deployment there passes fetchKeys.
 */
export async function fetchKeySet(url: string, headers: Record<string, string> = { accept: 'application/json' }, ca?: string): Promise<unknown> {
  const init: RequestInit & { tls?: { ca: string } } = { headers, signal: AbortSignal.timeout(JWKS_FETCH_TIMEOUT_MS) };
  if (ca !== undefined) {
    if (!certificatePem.test(ca)) throw new Error(`GET ${url}: the CA file holds no PEM certificate`);
    if (Reflect.get(globalThis, 'Bun') === undefined) {
      throw new Error(`GET ${url}: this runtime's fetch takes no CA; pass fetchKeys a fetch that trusts the CA file`);
    }
    init.tls = { ca };
  }
  const response = await fetch(url, init);
  if (!response.ok) {
    await response.body?.cancel();
    throw new Error(`GET ${url}: status ${response.status}`);
  }
  const tooLarge = () => new Error(`GET ${url}: key set larger than ${MAX_KEY_SET_BYTES} bytes`);
  const declared = response.headers.get('content-length');
  if (declared !== null && /^\d+$/u.test(declared) && Number(declared) > MAX_KEY_SET_BYTES) {
    await response.body?.cancel();
    throw tooLarge();
  }
  const bytes = await readCapped(response.body, MAX_KEY_SET_BYTES);
  if (!bytes) throw tooLarge();
  return JSON.parse(new TextDecoder().decode(bytes));
}

/** A PEM certificate block, which a CA file must hold at least one of. */
const certificatePem = /-----BEGIN CERTIFICATE-----[\s\S]+?-----END CERTIFICATE-----/u;
