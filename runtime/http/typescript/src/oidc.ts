/*
Standard OIDC / OAuth 2.1 JWT verifier (ES256 and RS256), encrypted-cookie
BFF auth routes for Hono, and the routes that sign a person in at an issuer
and start a session of the project's own identity service.

Pure WebCrypto (zero node: or bun: imports) so the same module runs on
Bun, Node.js 22+, and Cloudflare Workers.
*/

import { Hono, type Context } from 'hono';
import { deleteCookie, getCookie, setCookie } from 'hono/cookie';
import type { Authenticator, Principal } from './auth.js';
import type { RequestContext } from './operation.js';
import type { ExternalCaller, ExternalSignIn, ExternalUser } from './identity/external.js';
import { forbidden, HttpProblem, serviceUnavailable, unauthorized } from './problem.js';
import { fetchKeySet, type PublicJwk } from './serviceauth.js';

const TEXT_ENCODER = new TextEncoder();
const TEXT_DECODER = new TextDecoder();

const DEFAULT_LEEWAY_SECONDS = 60;
const JWKS_MIN_INTERVAL_MS = 60_000;
const JWKS_MAX_AGE_MS = 60 * 60_000;
/** A discovery document older than this is fetched again, at most once a minute while the fetch fails. */
const DISCOVERY_MAX_AGE_MS = 60 * 60_000;
/** A discovery document older than this is used no longer, whatever the fetch answers. */
const DISCOVERY_STALE_LIMIT_MS = 24 * 60 * 60_000;
const DISCOVERY_MIN_INTERVAL_MS = 60_000;
const TOKEN_TIMEOUT_MS = 10_000;
/** The RSA moduli accepted, in bits: RFC 7518's floor, and the ceiling the Rust runtime's library verifies with. */
const MIN_RSA_BITS = 2048;
const MAX_RSA_BITS = 8192;
const TX_COOKIE_TTL_SECONDS = 600;
const SESSION_COOKIE_MAX_AGE_SECONDS = 30 * 24 * 60 * 60;
const COOKIE_VERSION = 'v1';

export const DEFAULT_OIDC_SCOPES = ['openid', 'profile', 'email'] as const;
/** The algorithms a token may be signed with: there is no `none` and no HMAC. */
export type OidcAlgorithm = 'ES256' | 'RS256';
export const DEFAULT_OIDC_ALGORITHMS: readonly OidcAlgorithm[] = ['ES256'];
export const DEFAULT_SESSION_COOKIE_NAME = 'oidc_session';
export const DEFAULT_AUTH_ROUTE_PREFIX = '/auth';

/** Static or runtime configuration for an OIDC / OAuth 2.1 provider. */
export interface OidcConfig {
  /** Expected `iss` claim and base URL (e.g. `https://auth.example.com/oauth`). */
  readonly issuerUrl: string;
  /** OAuth 2.1 `client_id` (also verified against the `aud` claim). */
  readonly clientId: string;
  /** Optional confidential client secret for `/token` and `/revoke`. */
  readonly clientSecret?: string;
  /** Registered callback URL for BFF `/login` and `/callback`. */
  readonly redirectUri?: string;
  /** Explicit JWKS URL override. Defaults to the discovery document's with `discovery`, else to `<issuerUrl>/jwks`. */
  readonly jwksUrl?: string;
  /**
   * The algorithms accepted on access and ID tokens, `ES256` and `RS256`.
   * Defaults to `['ES256']`. A token verifies only with a key of its
   * algorithm's type.
   */
  readonly algorithms?: readonly string[];
  /**
   * Reads the issuer's endpoints from
   * `<issuerUrl>/.well-known/openid-configuration` in place of the fixed
   * paths under `issuerUrl`. Defaults to false.
   */
  readonly discovery?: boolean;
  /**
   * Other values of `iss` the issuer documents for its own tokens, taken as
   * `issuerUrl`. `googleOidc` sets it; no other issuer is known to need it.
   */
  readonly issuerAliases?: readonly string[];
  /** Optional PEM CA bundle trusted when fetching JWKS or calling token endpoints. */
  readonly caPem?: string;
  /** OAuth scopes requested during login. Defaults to `['openid', 'profile', 'email']`. */
  readonly scopes?: readonly string[];
  /** Allowed clock skew in seconds for `exp`, `nbf`, and `iat`. Defaults to 60. */
  readonly leewaySeconds?: number;
  /** Optional allowlist of Workspace slugs or IDs accepted in `workspace_slug` / `workspace_id`. */
  readonly allowedWorkspaces?: readonly string[];
  /** Whether to merge verified `roles` claims into `Principal.permissions`. Defaults to true. */
  readonly includeRolesInPermissions?: boolean;
  /** Optional prefix applied to role names added to `Principal.permissions` (e.g. `"role:"`). */
  readonly rolePermissionPrefix?: string;
  /** Secret used to derive the AES-256-GCM key for encrypted HTTP-only BFF cookies. */
  readonly sessionSecret?: string;
  /** Name of the encrypted session cookie. Defaults to `"oidc_session"`. */
  readonly sessionCookieName?: string;
  /** Whether session cookies set the `Secure` attribute. Defaults to `true` unless `redirectUri` is `http://localhost` / `http://127.0.0.1`. */
  readonly cookieSecure?: boolean;
  /**
   * Default path redirected to after `/callback` when no `returnTo` was
   * provided. Defaults to `"/"`. Like `returnTo`, a path is one on the origin
   * of `redirectUri`.
   */
  readonly defaultReturnTo?: string;
}

/** The issuer's endpoints: the discovery document's, or the fixed paths under the issuer URL. */
export interface OidcEndpoints {
  readonly authorizationEndpoint: string;
  readonly tokenEndpoint: string;
  /** Absent when the discovery document names none; logout then revokes nothing. */
  readonly revocationEndpoint?: string;
  readonly jwksUri: string;
}

/** Verified claims decoded from an OIDC JWT. */
export interface OidcTokenClaims {
  readonly sub: string;
  readonly iss: string;
  readonly aud: readonly string[];
  readonly exp: number;
  readonly iat?: number;
  readonly jti?: string;
  readonly grant?: string;
  readonly clientId?: string;
  readonly workspaceId?: string;
  readonly workspaceSlug?: string;
  readonly email?: string;
  readonly name?: string;
  readonly nonce?: string;
  readonly roles: readonly string[];
  readonly permissions: readonly string[];
  readonly scopes: readonly string[];
  readonly raw: Readonly<Record<string, unknown>>;
}

/** Encrypted session payload stored in the HTTP-only BFF session cookie. */
export interface OidcSession {
  readonly accessToken: string;
  readonly refreshToken?: string;
  readonly idToken?: string;
  /** Access token expiry in Unix epoch seconds. */
  readonly expiresAt: number;
}

interface LoginTransaction {
  readonly state: string;
  readonly verifier: string;
  readonly nonce: string;
  readonly returnTo: string;
  readonly expiresAt: number;
  /** The issuer a createOidcSignInRoutes login was sent to. */
  readonly issuer?: string;
}

export interface OidcRuntimeDeps {
  /** Clock in milliseconds (for tests). Defaults to `Date.now`. */
  readonly now?: () => number;
  /** Custom fetcher of the JWKS and of the discovery document (for tests or custom TLS). Defaults to `fetchKeySet`. */
  readonly fetchKeys?: (url: string, ca?: string) => Promise<unknown>;
  /** Custom `fetch` implementation for `/token` and `/revoke` calls. Defaults to global `fetch`. */
  readonly fetch?: typeof globalThis.fetch;
  /** Static public JWKs for unit tests (skips remote JWKS fetch when provided). */
  readonly staticKeys?: readonly PublicJwk[];
}

export interface OidcVerifierOptions extends OidcConfig, OidcRuntimeDeps {}

interface JwksCacheEntry {
  keys: Map<string, CryptoKey> | null;
  fetchedAt: number;
  attemptedAt: number;
}

function trimTrailingSlashes(url: string): string {
  return url.replace(/\/+$/u, '');
}

export function base64UrlEncode(bytes: Uint8Array): string {
  let binary = '';
  for (let i = 0; i < bytes.length; i++) {
    binary += String.fromCharCode(bytes[i]!);
  }
  return btoa(binary).replace(/\+/gu, '-').replace(/\//gu, '_').replace(/=+$/u, '');
}

export function base64UrlDecode(segment: string): Uint8Array | null {
  if (!segment || !/^[A-Za-z0-9_-]+$/u.test(segment)) return null;
  const padded = segment.replace(/-/gu, '+').replace(/_/gu, '/') + '='.repeat((4 - (segment.length % 4)) % 4);
  try {
    const binary = atob(padded);
    const out = new Uint8Array(binary.length);
    for (let i = 0; i < binary.length; i++) {
      out[i] = binary.charCodeAt(i);
    }
    return out;
  } catch {
    return null;
  }
}

export function randomBase64Url(byteLength = 32): string {
  const bytes = new Uint8Array(byteLength);
  crypto.getRandomValues(bytes);
  return base64UrlEncode(bytes);
}

/** Computes an RFC 7636 PKCE `S256` code challenge for `verifier`. */
export async function pkceChallengeS256(verifier: string): Promise<string> {
  const digest = await crypto.subtle.digest('SHA-256', TEXT_ENCODER.encode(verifier));
  return base64UrlEncode(new Uint8Array(digest));
}

function parseJsonObject(segment: string): Record<string, unknown> | null {
  const raw = base64UrlDecode(segment);
  if (!raw) return null;
  try {
    const parsed: unknown = JSON.parse(TEXT_DECODER.decode(raw));
    if (typeof parsed !== 'object' || parsed === null || Array.isArray(parsed)) return null;
    return parsed as Record<string, unknown>;
  } catch {
    return null;
  }
}

function unpadded(value: string | undefined): string | undefined {
  return value ? value.replace(/=+$/u, '') : undefined;
}

/** Each algorithm's WebCrypto parameters, and the members of the one type of key it verifies with. */
const ALGORITHMS: Record<
  OidcAlgorithm,
  {
    readonly material: (jwk: PublicJwk) => JsonWebKey | null;
    readonly importAs: RsaHashedImportParams | EcKeyImportParams;
    readonly verifyAs: Algorithm | EcdsaParams;
  }
> = {
  ES256: {
    material: jwk =>
      jwk.kty === 'EC' && jwk.crv === 'P-256' && typeof jwk.x === 'string' && typeof jwk.y === 'string'
        ? { kty: 'EC', crv: 'P-256', x: unpadded(jwk.x), y: unpadded(jwk.y) }
        : null,
    importAs: { name: 'ECDSA', namedCurve: 'P-256' },
    verifyAs: { name: 'ECDSA', hash: 'SHA-256' },
  },
  RS256: {
    material: jwk => {
      if (jwk.kty !== 'RSA' || typeof jwk.n !== 'string' || typeof jwk.e !== 'string') return null;
      const bits = modulusBits(unpadded(jwk.n) ?? '');
      return bits >= MIN_RSA_BITS && bits <= MAX_RSA_BITS ? { kty: 'RSA', n: unpadded(jwk.n), e: unpadded(jwk.e) } : null;
    },
    importAs: { name: 'RSASSA-PKCS1-v1_5', hash: 'SHA-256' },
    verifyAs: { name: 'RSASSA-PKCS1-v1_5' },
  },
};

function isAlgorithm(value: unknown): value is OidcAlgorithm {
  return typeof value === 'string' && Object.hasOwn(ALGORITHMS, value);
}

/** An RSA modulus's size in bits, its leading zeros not counted; 0 for one that is not base64url. */
function modulusBits(n: string): number {
  const bytes = base64UrlDecode(n);
  const first = bytes?.findIndex(byte => byte !== 0) ?? -1;
  if (!bytes || first < 0) return 0;
  return (bytes.length - first) * 8 - (Math.clz32(bytes[first]!) - 24);
}

function checkAlgorithms(names: readonly string[]): readonly OidcAlgorithm[] {
  if (names.length === 0) throw new Error('oidc: algorithms must name at least one algorithm');
  return names.map(name => {
    if (!isAlgorithm(name)) throw new Error(`oidc: algorithm ${JSON.stringify(name)} is not supported (ES256, RS256)`);
    return name;
  });
}

/** Where a key set holds the key a token names: a kid under the one algorithm the key verifies. */
function keyId(algorithm: OidcAlgorithm, kid: string): string {
  return `${algorithm} ${kid}`;
}

/**
 * The key set's usable keys, by keyId. A key is the algorithm's its type
 * verifies, so a token's alg reaches no key of another type. A key of an
 * algorithm that is not accepted, one whose own `alg` or `use` says
 * otherwise, and one with a private member are left out.
 */
async function importKeySet(jwks: readonly PublicJwk[], algorithms: readonly OidcAlgorithm[]): Promise<Map<string, CryptoKey>> {
  const map = new Map<string, CryptoKey>();
  for (const jwk of jwks) {
    if (typeof jwk !== 'object' || jwk === null || typeof jwk.kid !== 'string' || !jwk.kid) continue;
    if ('d' in jwk && jwk.d !== undefined) continue;
    if (jwk.use !== undefined && jwk.use !== 'sig') continue;
    for (const algorithm of algorithms) {
      if (jwk.alg !== undefined && jwk.alg !== algorithm) continue;
      const { material, importAs } = ALGORITHMS[algorithm];
      const members = material(jwk);
      if (!members) continue;
      try {
        map.set(keyId(algorithm, jwk.kid), await crypto.subtle.importKey('jwk', members, importAs, false, ['verify']));
      } catch {
        // Not a key WebCrypto can use.
      }
    }
  }
  return map;
}

/** Whether url is http to this machine, the one plain http an issuer or a redirect URI may use where https is asked for. */
function isLoopbackHttp(url: URL): boolean {
  return url.protocol === 'http:' && ['localhost', '127.0.0.1', '[::1]'].includes(url.hostname);
}

function parseUrl(value: unknown): URL | null {
  if (typeof value !== 'string') return null;
  try {
    return new URL(value);
  } catch {
    return null;
  }
}

/** Throws unless value, the option called name, is an https URL, or http on a loopback host. */
function requireSecureUrl(value: string, name: string): URL {
  const url = parseUrl(value);
  if (!url || (url.protocol !== 'https:' && !isLoopbackHttp(url))) {
    throw new Error(`oidc: ${name} must be an https URL, or http on localhost, 127.0.0.1 or [::1]`);
  }
  return url;
}

/** Reads a discovery document fetched for issuer, throwing on one that is not that issuer's or names an endpoint it may not. */
function endpointsOf(issuer: string, document: unknown): OidcEndpoints {
  if (typeof document !== 'object' || document === null) throw new Error('the discovery document is not an object');
  const doc = document as Record<string, unknown>;
  if (doc.issuer !== issuer) throw new Error('the discovery document is of another issuer');
  const httpAllowed = isLoopbackHttp(new URL(issuer));
  const endpoint = (name: string): string => {
    const url = parseUrl(doc[name]);
    if (!url || (url.protocol !== 'https:' && !(httpAllowed && url.protocol === 'http:')) || url.username || url.password || url.hash) {
      throw new Error(`the discovery document's ${name} is not an https URL`);
    }
    return url.href;
  };
  return {
    authorizationEndpoint: endpoint('authorization_endpoint'),
    tokenEndpoint: endpoint('token_endpoint'),
    jwksUri: endpoint('jwks_uri'),
    ...(doc.revocation_endpoint === undefined ? {} : { revocationEndpoint: endpoint('revocation_endpoint') }),
  };
}

/**
 * The issuer's discovery document, fetched when first asked for and again
 * an hour later. Callers at once share one fetch. While a fetch fails, the
 * document already read serves for a day; with none, the caller gets a 503.
 */
class OidcDiscovery {
  private cached: { readonly endpoints: OidcEndpoints; readonly fetchedAt: number } | null = null;
  private attemptedAt = 0;
  private pending: Promise<void> | null = null;

  constructor(
    private readonly issuer: string,
    private readonly fetchDocument: (url: string) => Promise<unknown>,
    private readonly now: () => number
  ) {}

  async endpoints(): Promise<OidcEndpoints> {
    const now = this.now();
    const age = this.cached ? now - this.cached.fetchedAt : Infinity;
    if (age >= DISCOVERY_MAX_AGE_MS && (age >= DISCOVERY_STALE_LIMIT_MS || now - this.attemptedAt >= DISCOVERY_MIN_INTERVAL_MS)) {
      this.pending ??= this.refresh(now).finally(() => {
        this.pending = null;
      });
      await this.pending;
    }
    if (!this.cached || now - this.cached.fetchedAt >= DISCOVERY_STALE_LIMIT_MS) {
      throw serviceUnavailable('OIDC discovery document unavailable');
    }
    return this.cached.endpoints;
  }

  private async refresh(now: number): Promise<void> {
    this.attemptedAt = now;
    try {
      const document = await this.fetchDocument(`${this.issuer}/.well-known/openid-configuration`);
      this.cached = { endpoints: endpointsOf(this.issuer, document), fetchedAt: now };
    } catch {
      // The document already read, if any, still serves.
    }
  }
}

function stringClaim(claims: Record<string, unknown>, key: string): string | undefined {
  const v = claims[key];
  return typeof v === 'string' && v.length > 0 ? v : undefined;
}

function numberClaim(claims: Record<string, unknown>, key: string): number | undefined {
  const v = claims[key];
  return typeof v === 'number' && Number.isFinite(v) ? v : undefined;
}

function stringListClaim(claims: Record<string, unknown>, key: string): string[] {
  const v = claims[key];
  if (!Array.isArray(v)) return [];
  const out: string[] = [];
  for (const item of v) {
    if (typeof item === 'string' && item.length > 0) out.push(item);
  }
  return out;
}

function audienceList(claims: Record<string, unknown>): string[] {
  const aud = claims.aud;
  if (typeof aud === 'string' && aud.length > 0) return [aud];
  if (Array.isArray(aud)) {
    return aud.filter((item): item is string => typeof item === 'string' && item.length > 0);
  }
  return [];
}

/**
 * AES-256-GCM authenticated cookie cipher using a 256-bit key derived via
 * SHA-256 from `secret`. Encodes values as `v1.<iv>.<ciphertext+tag>`.
 */
export class OidcSessionCipher {
  private readonly keyPromise: Promise<CryptoKey>;

  constructor(secret: string) {
    if (!secret || secret.length < 16) {
      throw new Error('oidc: sessionSecret must be at least 16 characters');
    }
    this.keyPromise = crypto.subtle
      .digest('SHA-256', TEXT_ENCODER.encode(secret))
      .then(hash => crypto.subtle.importKey('raw', hash, { name: 'AES-GCM' }, false, ['encrypt', 'decrypt']));
  }

  async seal(payload: unknown): Promise<string> {
    const key = await this.keyPromise;
    const iv = new Uint8Array(12);
    crypto.getRandomValues(iv);
    const plaintext = TEXT_ENCODER.encode(JSON.stringify(payload));
    const ciphertext = new Uint8Array(await crypto.subtle.encrypt({ name: 'AES-GCM', iv }, key, plaintext));
    return `${COOKIE_VERSION}.${base64UrlEncode(iv)}.${base64UrlEncode(ciphertext)}`;
  }

  async open<T>(sealed: string): Promise<T | null> {
    const parts = sealed.split('.');
    if (parts.length !== 3 || parts[0] !== COOKIE_VERSION) return null;
    const iv = base64UrlDecode(parts[1]!);
    const ciphertext = base64UrlDecode(parts[2]!);
    if (!iv || iv.length !== 12 || !ciphertext || ciphertext.length < 16) return null;
    try {
      const key = await this.keyPromise;
      const ivBuf = new Uint8Array(iv);
      const ctBuf = new Uint8Array(ciphertext);
      const plaintext = await crypto.subtle.decrypt({ name: 'AES-GCM', iv: ivBuf }, key, ctBuf);
      return JSON.parse(TEXT_DECODER.decode(plaintext)) as T;
    } catch {
      return null;
    }
  }
}

/**
 * Verifies access tokens (`typ: at+jwt`) and ID tokens (`typ: JWT`), signed
 * with one of the configured algorithms, against the issuer's cached JWKS.
 */
export class OidcTokenVerifier {
  readonly issuerUrl: string;
  /** The JWKS URL configured, or the fixed one; empty when the discovery document gives it. */
  readonly jwksUrl: string;
  readonly clientId: string;
  readonly algorithms: readonly OidcAlgorithm[];
  readonly leewaySeconds: number;
  readonly allowedWorkspaces: readonly string[];
  readonly includeRolesInPermissions: boolean;
  readonly rolePermissionPrefix: string;
  private readonly caPem?: string;
  private readonly now: () => number;
  private readonly fetchKeys: (url: string, ca?: string) => Promise<unknown>;
  private readonly staticKeysPromise: Promise<Map<string, CryptoKey>> | null;
  private readonly cache: JwksCacheEntry = { keys: null, fetchedAt: 0, attemptedAt: 0 };
  private readonly issuers: ReadonlySet<string>;
  private readonly discovery: OidcDiscovery | null;

  constructor(options: OidcVerifierOptions) {
    const issuer = trimTrailingSlashes(options.issuerUrl?.trim() ?? '');
    if (!issuer) throw new Error('oidc: issuerUrl is required');
    const clientId = options.clientId?.trim() ?? '';
    if (!clientId) throw new Error('oidc: clientId is required');
    this.issuerUrl = issuer;
    this.issuers = new Set([issuer, ...(options.issuerAliases ?? [])]);
    this.jwksUrl = options.jwksUrl?.trim() || (options.discovery ? '' : `${issuer}/jwks`);
    this.clientId = clientId;
    this.algorithms = checkAlgorithms(options.algorithms ?? DEFAULT_OIDC_ALGORITHMS);
    this.leewaySeconds = options.leewaySeconds ?? DEFAULT_LEEWAY_SECONDS;
    this.allowedWorkspaces = options.allowedWorkspaces ?? [];
    this.includeRolesInPermissions = options.includeRolesInPermissions ?? true;
    this.rolePermissionPrefix = options.rolePermissionPrefix ?? '';
    this.caPem = options.caPem;
    this.now = options.now ?? (() => Date.now());
    this.fetchKeys = options.fetchKeys ?? ((url, ca) => fetchKeySet(url, undefined, ca));
    this.staticKeysPromise = options.staticKeys ? importKeySet(options.staticKeys, this.algorithms) : null;
    if (options.discovery) requireSecureUrl(issuer, 'the issuerUrl of a discovery document');
    this.discovery = options.discovery ? new OidcDiscovery(issuer, url => this.fetchKeys(url, this.caPem), this.now) : null;
  }

  /** The issuer's endpoints. With `discovery` it throws a 503 while the document cannot be read. */
  async endpoints(): Promise<OidcEndpoints> {
    if (this.discovery) {
      const found = await this.discovery.endpoints();
      return this.jwksUrl ? { ...found, jwksUri: this.jwksUrl } : found;
    }
    return {
      authorizationEndpoint: `${this.issuerUrl}/authorize`,
      tokenEndpoint: `${this.issuerUrl}/token`,
      revocationEndpoint: `${this.issuerUrl}/revoke`,
      jwksUri: this.jwksUrl,
    };
  }

  async verifyAccessToken(token: string): Promise<OidcTokenClaims> {
    return this.verifyToken(token, ['at+jwt', 'application/at+jwt']);
  }

  async verifyIdToken(token: string, expectedNonce?: string): Promise<OidcTokenClaims> {
    const claims = await this.verifyToken(token, ['JWT', 'jwt', '']);
    if (expectedNonce && claims.nonce !== expectedNonce) {
      throw unauthorized('ID token nonce mismatch');
    }
    return claims;
  }

  /**
   * Verifies the ID token a person signs in with, when it is the only token
   * read: what verifyIdToken checks, with the nonce and `iat` required, and
   * `azp` this client when the token has one or has several audiences
   * (OpenID Connect Core, section 3.1.3.7).
   */
  async verifySignInToken(token: string, expectedNonce: string): Promise<OidcTokenClaims> {
    const claims = await this.verifyToken(token, ['JWT', 'jwt', '']);
    if (!expectedNonce || claims.nonce !== expectedNonce) throw unauthorized('ID token nonce mismatch');
    if (claims.iat === undefined) throw unauthorized('JWT missing iat');
    const azp = claims.raw.azp;
    if (azp === undefined ? claims.aud.length > 1 : azp !== this.clientId) {
      throw unauthorized('Invalid JWT authorized party');
    }
    return claims;
  }

  /** Converts verified access-token claims into a SuperSchematic Principal. */
  toPrincipal(claims: OidcTokenClaims): Principal {
    const perms = new Set<string>(claims.permissions);
    if (this.includeRolesInPermissions) {
      for (const role of claims.roles) {
        perms.add(this.rolePermissionPrefix ? `${this.rolePermissionPrefix}${role}` : role);
      }
    }
    return {
      subject: claims.sub,
      kind: 'user',
      permissions: [...perms],
      claims: claims.raw,
      ...(claims.grant ? { credential: { kind: 'oauth' as const, id: claims.grant } } : {}),
    };
  }

  private async resolveKey(id: string): Promise<CryptoKey | null> {
    if (this.staticKeysPromise) {
      const keys = await this.staticKeysPromise;
      return keys.get(id) ?? null;
    }
    const now = this.now();
    const stale = !this.cache.keys || now - this.cache.fetchedAt >= JWKS_MAX_AGE_MS;
    const missing = !stale && !this.cache.keys!.has(id);
    const canRefetch = !this.cache.attemptedAt || now - this.cache.attemptedAt >= JWKS_MIN_INTERVAL_MS;

    if (stale || (missing && canRefetch)) {
      this.cache.attemptedAt = now;
      try {
        const doc = await this.fetchKeys(this.jwksUrl || (await this.endpoints()).jwksUri, this.caPem);
        if (doc && typeof doc === 'object' && Array.isArray((doc as { keys?: unknown }).keys)) {
          this.cache.keys = await importKeySet((doc as { keys: PublicJwk[] }).keys, this.algorithms);
          this.cache.fetchedAt = now;
        }
      } catch {
        if (!this.cache.keys) {
          throw serviceUnavailable('OIDC key set unavailable');
        }
      }
    }
    if (!this.cache.keys) {
      throw serviceUnavailable('OIDC key set unavailable');
    }
    return this.cache.keys.get(id) ?? null;
  }

  private async verifyToken(token: string, acceptedTypes: readonly string[]): Promise<OidcTokenClaims> {
    const segments = token.split('.');
    if (segments.length !== 3) throw unauthorized('Malformed JWT');
    const [headSeg, bodySeg, sigSeg] = segments as [string, string, string];
    const header = parseJsonObject(headSeg);
    const payload = parseJsonObject(bodySeg);
    const signature = base64UrlDecode(sigSeg);
    if (!header || !payload || !signature) {
      throw unauthorized('Malformed JWT');
    }
    const alg = header.alg;
    if (!isAlgorithm(alg) || !this.algorithms.includes(alg)) {
      throw unauthorized('Unsupported JWT algorithm');
    }
    if (alg === 'ES256' && signature.length !== 64) {
      throw unauthorized('Malformed JWT');
    }
    const typ = typeof header.typ === 'string' ? header.typ : '';
    if (!acceptedTypes.includes(typ)) {
      throw unauthorized('Unexpected JWT type');
    }
    const kid = typeof header.kid === 'string' ? header.kid : '';
    if (!kid) throw unauthorized('JWT missing key ID');

    const key = await this.resolveKey(keyId(alg, kid));
    if (!key) throw unauthorized('Unknown JWT signing key');

    const signingInput = TEXT_ENCODER.encode(`${headSeg}.${bodySeg}`);
    const sigBuf = new Uint8Array(signature);
    const valid = await crypto.subtle.verify(ALGORITHMS[alg].verifyAs, key, sigBuf, signingInput);
    if (!valid) throw unauthorized('Invalid JWT signature');

    const iss = stringClaim(payload, 'iss');
    if (iss === undefined || !this.issuers.has(iss)) throw unauthorized('Invalid JWT issuer');

    const aud = audienceList(payload);
    if (!aud.includes(this.clientId)) throw unauthorized('Invalid JWT audience');

    const exp = numberClaim(payload, 'exp');
    if (exp === undefined) throw unauthorized('JWT missing exp');
    const nowSec = Math.floor(this.now() / 1000);
    if (nowSec > exp + this.leewaySeconds) throw unauthorized('JWT expired');

    const nbf = numberClaim(payload, 'nbf');
    if (nbf !== undefined && nowSec + this.leewaySeconds < nbf) {
      throw unauthorized('JWT not yet valid');
    }
    const iat = numberClaim(payload, 'iat');
    if (iat !== undefined && nowSec + this.leewaySeconds < iat) {
      throw unauthorized('JWT issued in the future');
    }

    const sub = stringClaim(payload, 'sub');
    if (!sub) throw unauthorized('JWT missing subject');

    const workspaceId = stringClaim(payload, 'workspace_id');
    const workspaceSlug = stringClaim(payload, 'workspace_slug') ?? stringClaim(payload, 'tenant');

    if (this.allowedWorkspaces.length > 0) {
      const allowed =
        (workspaceSlug !== undefined && this.allowedWorkspaces.includes(workspaceSlug)) ||
        (workspaceId !== undefined && this.allowedWorkspaces.includes(workspaceId));
      if (!allowed) {
        throw forbidden('Workspace is not allowed for this application');
      }
    }

    const scopeStr = stringClaim(payload, 'scope') ?? '';
    return {
      sub,
      iss: this.issuerUrl,
      aud,
      exp,
      iat,
      jti: stringClaim(payload, 'jti'),
      grant: stringClaim(payload, 'grant'),
      clientId: stringClaim(payload, 'client_id'),
      workspaceId,
      workspaceSlug,
      email: stringClaim(payload, 'email'),
      name: stringClaim(payload, 'name'),
      nonce: stringClaim(payload, 'nonce'),
      roles: stringListClaim(payload, 'roles'),
      permissions: stringListClaim(payload, 'permissions'),
      scopes: scopeStr ? scopeStr.split(/\s+/u).filter(Boolean) : [],
      raw: payload,
    };
  }
}

function parseCookieHeader(cookieHeader: string | null, name: string): string | null {
  if (!cookieHeader) return null;
  for (const part of cookieHeader.split(';')) {
    const idx = part.indexOf('=');
    if (idx === -1) continue;
    const k = part.slice(0, idx).trim();
    if (k === name) {
      const val = part.slice(idx + 1).trim();
      try {
        return decodeURIComponent(val);
      } catch {
        return val;
      }
    }
  }
  return null;
}

/**
 * Extracts the raw verified OIDC access token from either the request's
 * Bearer header or its encrypted BFF session cookie. Useful for downstream
 * delegated API calls (such as reading Perceptions).
 */
export async function extractOidcAccessToken(
  ctx: Pick<RequestContext, 'bearerToken' | 'headers'>,
  options: { readonly sessionSecret?: string; readonly sessionCookieName?: string } = {}
): Promise<string | null> {
  if (ctx.bearerToken) return ctx.bearerToken;
  if (!options.sessionSecret) return null;
  const cookieName = options.sessionCookieName ?? DEFAULT_SESSION_COOKIE_NAME;
  const rawCookie = parseCookieHeader(ctx.headers.get('cookie'), cookieName);
  if (!rawCookie) return null;
  const cipher = new OidcSessionCipher(options.sessionSecret);
  const session = await cipher.open<OidcSession>(rawCookie);
  return session?.accessToken ?? null;
}

/**
 * Creates a SuperSchematic `Authenticator` backed by `OidcTokenVerifier`.
 * Accepts `Authorization: Bearer <token>` and, when `sessionSecret` is set,
 * falls back to the encrypted HTTP-only BFF session cookie.
 */
export function createOidcAuthenticator(options: OidcVerifierOptions): Authenticator {
  const verifier = new OidcTokenVerifier(options);
  const cookieName = options.sessionCookieName ?? DEFAULT_SESSION_COOKIE_NAME;
  const cipher = options.sessionSecret ? new OidcSessionCipher(options.sessionSecret) : null;

  return async (ctx: RequestContext): Promise<Principal | null> => {
    let token = ctx.bearerToken ?? null;
    if (!token && cipher) {
      const rawCookie = parseCookieHeader(ctx.headers.get('cookie'), cookieName);
      if (rawCookie) {
        const session = await cipher.open<OidcSession>(rawCookie);
        if (session?.accessToken) token = session.accessToken;
      }
    }
    if (!token) return null;
    const claims = await verifier.verifyAccessToken(token);
    return verifier.toPrincipal(claims);
  };
}

/** What a token calls the person: its name, or the given and family names it has. */
function personName(claims: OidcTokenClaims): string | undefined {
  const name = claims.name ?? [stringClaim(claims.raw, 'given_name'), stringClaim(claims.raw, 'family_name')].filter(Boolean).join(' ');
  return name.trim() === '' ? undefined : name;
}

/**
 * The caller verified access token claims are about, as the identity
 * service takes one. An access token without an email claim takes the
 * address, and whether it is verified, from the ID token of the same
 * sign-in; only one about the same subject counts. A token whose subject
 * is the client it was issued to is the client's own (RFC 9068, section
 * 2.2), not a person's.
 */
function externalCallerOf(
  verifier: OidcTokenVerifier,
  claims: OidcTokenClaims,
  transport: ExternalCaller['transport'],
  idClaims?: OidcTokenClaims | null
): ExternalCaller {
  const profile = idClaims && idClaims.sub === claims.sub ? idClaims : undefined;
  const addressed = claims.email !== undefined ? claims : profile;
  const principal = verifier.toPrincipal(claims);
  return {
    issuer: claims.iss,
    subject: claims.sub,
    email: addressed?.email,
    // The boolean alone: some issuers write the string "true" for an
    // address they were only told.
    emailVerified: addressed?.raw.email_verified === true,
    name: personName(claims) ?? (profile && personName(profile)),
    issuedAt: claims.iat,
    permissions: principal.permissions,
    claims: claims.raw,
    ...(claims.grant ? { credential: { kind: 'oauth' as const, id: claims.grant } } : {}),
    client: claims.sub === claims.clientId || claims.sub === stringClaim(claims.raw, 'azp'),
    transport,
  };
}

/** The ID token's claims, or null for one that does not verify now: past its expiry it says nothing about the caller. */
async function idTokenClaims(verifier: OidcTokenVerifier, idToken: string | undefined): Promise<OidcTokenClaims | null> {
  if (!idToken) return null;
  try {
    return await verifier.verifyIdToken(idToken);
  } catch {
    return null;
  }
}

export interface OidcSignInOptions extends OidcVerifierOptions {
  /**
   * Whether a first sign-in whose email address is the login of a user of
   * the project's already signs in as that user, when the token's
   * email_verified is true. Without it, such a sign-in is refused.
   */
  readonly linkByEmail?: boolean;
  /**
   * Set when the issuer's directory creates the users (#1323): a sign-in
   * then finds a user or is refused, and it is the directory that
   * linkByEmail lets link one. secret opens the SCIM routes, which are not
   * served without it.
   */
  readonly directory?: { readonly secret?: string };
}

/** createOidcSignIn's result: what an identity service takes as signIn. */
export type OidcSignIn = ExternalSignIn;

/**
 * What an identity service signs its users in with when they are the
 * issuer's (#1323): IdentityServiceOptions.signIn. It reads what
 * createOidcAuthenticator reads, `Authorization: Bearer <token>` and, when
 * sessionSecret is set, the encrypted HTTP-only BFF session cookie, and
 * the service finds or creates the user the token is about.
 */
export function createOidcSignIn(options: OidcSignInOptions): OidcSignIn {
  const verifier = new OidcTokenVerifier(options);
  const cookieName = options.sessionCookieName ?? DEFAULT_SESSION_COOKIE_NAME;
  const cipher = options.sessionSecret ? new OidcSessionCipher(options.sessionSecret) : null;

  return {
    linkByEmail: options.linkByEmail === true,
    ...(options.directory ? { directory: { issuer: verifier.issuerUrl, ...(options.directory.secret === undefined ? {} : { secret: options.directory.secret }) } } : {}),
    async authenticate({ authorization, cookie }) {
      if (authorization !== null) {
        const token = /^bearer +(\S+)$/iu.exec(authorization.trim())?.[1];
        if (!token) throw unauthorized('Malformed Authorization header');
        return externalCallerOf(verifier, await verifier.verifyAccessToken(token), 'bearer');
      }
      const sealed = cipher && parseCookieHeader(cookie, cookieName);
      const session = sealed ? await cipher.open<OidcSession>(sealed) : null;
      if (!session?.accessToken) return null;
      const claims = await verifier.verifyAccessToken(session.accessToken);
      const idClaims = claims.email === undefined ? await idTokenClaims(verifier, session.idToken) : null;
      return externalCallerOf(verifier, claims, 'cookie', idClaims);
    },
  };
}

export interface OidcAuthRoutesOptions extends OidcVerifierOptions {
  /**
   * The identity service's externalUsers (#1323), for a project whose
   * users sign in as rows of its User table. The callback then finds or
   * creates the user before it sets the cookie, /me and /refresh answer
   * their id, and each answers 403 for one the service refuses. Without
   * it, the user's first request to the API does what the callback would.
   */
  readonly users?: { resolve(caller: ExternalCaller): Promise<ExternalUser> };
}

function isLocalhostHttp(uri: string | undefined): boolean {
  if (!uri) return false;
  return uri.startsWith('http://localhost') || uri.startsWith('http://127.0.0.1');
}

/** A post-login redirect path on the origin of redirectUri: one leading slash, and no backslash or control character. */
export function sanitizeReturnTo(raw: string | undefined, fallback = '/'): string {
  if (!raw) return fallback;
  if (!raw.startsWith('/') || raw.startsWith('//') || /[\\\u0000-\u001f\u007f]/u.test(raw)) return fallback;
  return raw;
}

/** The origin of redirectUri, where the issuer sends the browser back to. */
function redirectOrigin(redirectUri: string): string {
  const url = parseUrl(redirectUri);
  if (!url || (url.protocol !== 'https:' && url.protocol !== 'http:')) throw new Error('oidc: redirectUri must be an https or http URL');
  return url.origin;
}

/**
 * The Location that takes a browser at the callback to target. A path becomes
 * a full URL on origin, redirectOrigin's: the proxy in front of an API on a
 * site's origin takes a bare path for a route of the API's, and puts the
 * API's own path (/api/<service>) before it. Characters that a header cannot
 * hold are percent-encoded.
 */
function locationOn(origin: string, target: string): string {
  const url = sanitizeReturnTo(target, '') === '' ? target : origin + target;
  return url.replace(/[^\u0021-\u007e]+/gu, encodeURIComponent);
}

interface TokenEndpointResponse {
  access_token?: string;
  refresh_token?: string;
  id_token?: string;
  expires_in?: number;
  error?: string;
  error_description?: string;
}

function buildBasicAuth(clientId: string, clientSecret: string): string {
  const raw = `${encodeURIComponent(clientId)}:${encodeURIComponent(clientSecret)}`;
  return `Basic ${btoa(raw)}`;
}

/** Appends query to an endpoint, which may have a query of its own (RFC 6749, section 3.1). */
function withQuery(endpoint: string, params: URLSearchParams): string {
  return `${endpoint}${endpoint.includes('?') ? '&' : '?'}${params.toString()}`;
}

async function exchangeToken(
  fetchImpl: typeof globalThis.fetch,
  tokenEndpoint: string,
  clientId: string,
  clientSecret: string | undefined,
  form: URLSearchParams
): Promise<TokenEndpointResponse> {
  const headers: Record<string, string> = {
    'content-type': 'application/x-www-form-urlencoded',
    accept: 'application/json',
  };
  if (clientSecret) {
    headers.authorization = buildBasicAuth(clientId, clientSecret);
  } else {
    form.set('client_id', clientId);
  }
  const resp = await fetchImpl(tokenEndpoint, {
    method: 'POST',
    headers,
    body: form.toString(),
  });
  const body = (await resp.json().catch(() => ({}))) as TokenEndpointResponse;
  if (!resp.ok || !body.access_token) {
    const desc = body.error_description || body.error || `token endpoint returned ${resp.status}`;
    throw unauthorized(desc);
  }
  return body;
}

function userProfileFromClaims(claims: OidcTokenClaims) {
  return {
    sub: claims.sub,
    email: claims.email ?? null,
    name: claims.name ?? null,
    workspaceId: claims.workspaceId ?? null,
    workspaceSlug: claims.workspaceSlug ?? null,
    roles: claims.roles,
    permissions: claims.permissions,
    scopes: claims.scopes,
  };
}

/**
 * Mounts Hono BFF OIDC authentication routes:
 * - `GET /login` (PKCE S256 + state + nonce in encrypted tx cookie -> 302 to `/authorize`)
 * - `GET /callback` (verifies state, exchanges code, validates access_token & id_token nonce, sets encrypted session cookie)
 * - `POST /refresh` (rotates refresh_token and updates encrypted session cookie)
 * - `POST /logout` (revokes refresh_token best-effort and clears session cookie)
 * - `GET /me` (returns current user profile from verified session or Bearer token; auto-refreshes expired cookie)
 *
 * With `users`, the routes also sign the user in as a row of the project's User table.
 */
export function createOidcAuthRoutes(options: OidcAuthRoutesOptions): Hono {
  if (!options.sessionSecret) {
    throw new Error('oidc: sessionSecret is required for BFF auth routes');
  }
  if (!options.redirectUri) {
    throw new Error('oidc: redirectUri is required for BFF auth routes');
  }
  const verifier = new OidcTokenVerifier(options);
  const cipher = new OidcSessionCipher(options.sessionSecret);
  const fetchImpl = options.fetch ?? globalThis.fetch;
  const now = options.now ?? (() => Date.now());
  const scopes = options.scopes?.length ? options.scopes : DEFAULT_OIDC_SCOPES;
  const sessionCookieName = options.sessionCookieName ?? DEFAULT_SESSION_COOKIE_NAME;
  const txCookieName = `${sessionCookieName}_tx`;
  const cookieSecure = options.cookieSecure ?? !isLocalhostHttp(options.redirectUri);
  const defaultReturnTo = options.defaultReturnTo ?? '/';
  const redirectUri = options.redirectUri;
  const origin = redirectOrigin(redirectUri);

  const app = new Hono();

  function writeSessionCookie(c: Context, sealed: string) {
    setCookie(c, sessionCookieName, sealed, {
      httpOnly: true,
      secure: cookieSecure,
      sameSite: 'Lax',
      path: '/',
      maxAge: SESSION_COOKIE_MAX_AGE_SECONDS,
    });
  }

  function clearSessionCookie(c: Context) {
    deleteCookie(c, sessionCookieName, { path: '/' });
  }

  /** The project's user the claims are about, null without users, or why the service refuses them (its 403's detail). */
  async function localUser(
    claims: OidcTokenClaims,
    transport: ExternalCaller['transport'],
    idClaims?: OidcTokenClaims | null
  ): Promise<ExternalUser | null | { readonly refused: string }> {
    if (!options.users) return null;
    try {
      return await options.users.resolve(externalCallerOf(verifier, claims, transport, idClaims));
    } catch (err) {
      if (err instanceof HttpProblem && err.status === 403) return { refused: err.message };
      throw err;
    }
  }

  /** The answer of /me and /refresh for verified claims. */
  async function profile(c: Context, claims: OidcTokenClaims, transport: ExternalCaller['transport'], idToken?: string) {
    const idClaims = options.users && claims.email === undefined ? await idTokenClaims(verifier, idToken) : null;
    const user = await localUser(claims, transport, idClaims);
    if (user && 'refused' in user) {
      return c.json({ authenticated: false, error: 'access_denied', error_description: user.refused }, 403);
    }
    return c.json({ authenticated: true, user: { ...(user ? { id: user.id } : {}), ...userProfileFromClaims(claims) } });
  }

  /** The issuer's endpoints, or null while its discovery document cannot be read, which the route answers 503. */
  async function endpoints(): Promise<OidcEndpoints | null> {
    try {
      return await verifier.endpoints();
    } catch {
      return null;
    }
  }

  const unavailable = (c: Context) =>
    c.json({ error: 'service_unavailable', error_description: 'The identity provider is unavailable' }, 503);

  app.get('/login', async c => {
    const issuer = await endpoints();
    if (!issuer) return unavailable(c);
    const state = randomBase64Url(24);
    const verifierCode = randomBase64Url(32);
    const nonce = randomBase64Url(24);
    const challenge = await pkceChallengeS256(verifierCode);
    const returnTo = sanitizeReturnTo(c.req.query('return_to') ?? c.req.query('returnTo'), defaultReturnTo);

    const tx: LoginTransaction = {
      state,
      verifier: verifierCode,
      nonce,
      returnTo,
      expiresAt: Math.floor(now() / 1000) + TX_COOKIE_TTL_SECONDS,
    };
    const sealedTx = await cipher.seal(tx);
    setCookie(c, txCookieName, sealedTx, {
      httpOnly: true,
      secure: cookieSecure,
      sameSite: 'Lax',
      path: '/',
      maxAge: TX_COOKIE_TTL_SECONDS,
    });

    const params = new URLSearchParams({
      response_type: 'code',
      client_id: verifier.clientId,
      redirect_uri: redirectUri,
      scope: scopes.join(' '),
      code_challenge: challenge,
      code_challenge_method: 'S256',
      state,
      nonce,
    });
    return c.redirect(withQuery(issuer.authorizationEndpoint, params), 302);
  });

  app.get('/callback', async c => {
    const errParam = c.req.query('error');
    if (errParam) {
      deleteCookie(c, txCookieName, { path: '/' });
      const desc = c.req.query('error_description') ?? errParam;
      return c.json({ error: errParam, error_description: desc }, 400);
    }
    const code = c.req.query('code');
    const state = c.req.query('state');
    const rawTx = getCookie(c, txCookieName);
    deleteCookie(c, txCookieName, { path: '/' });

    if (!code || !state || !rawTx) {
      return c.json({ error: 'invalid_request', error_description: 'Missing authorization callback state or code' }, 400);
    }
    const tx = await cipher.open<LoginTransaction>(rawTx);
    if (!tx || tx.state !== state || Math.floor(now() / 1000) > tx.expiresAt) {
      return c.json({ error: 'invalid_state', error_description: 'Invalid or expired authorization state' }, 400);
    }
    const issuer = await endpoints();
    if (!issuer) return unavailable(c);

    let session: OidcSession;
    let accessClaims: OidcTokenClaims;
    let idClaims: OidcTokenClaims | null = null;
    try {
      const form = new URLSearchParams({
        grant_type: 'authorization_code',
        code,
        redirect_uri: redirectUri,
        code_verifier: tx.verifier,
      });
      const tok = await exchangeToken(fetchImpl, issuer.tokenEndpoint, verifier.clientId, options.clientSecret, form);
      accessClaims = await verifier.verifyAccessToken(tok.access_token!);
      if (tok.id_token) {
        idClaims = await verifier.verifyIdToken(tok.id_token, tx.nonce);
      }

      session = {
        accessToken: tok.access_token!,
        refreshToken: tok.refresh_token,
        idToken: tok.id_token,
        expiresAt: accessClaims.exp,
      };
    } catch (err) {
      const message = err instanceof Error ? err.message : 'Token exchange failed';
      return c.json({ error: 'authentication_failed', error_description: message }, 401);
    }
    const user = await localUser(accessClaims, 'cookie', idClaims);
    if (user && 'refused' in user) {
      return c.json({ error: 'access_denied', error_description: user.refused }, 403);
    }
    writeSessionCookie(c, await cipher.seal(session));
    return c.redirect(locationOn(origin, sanitizeReturnTo(tx.returnTo, defaultReturnTo)), 302);
  });

  app.post('/refresh', async c => {
    const rawCookie = getCookie(c, sessionCookieName);
    if (!rawCookie) return c.json({ error: 'unauthenticated' }, 401);
    const session = await cipher.open<OidcSession>(rawCookie);
    if (!session?.refreshToken) {
      clearSessionCookie(c);
      return c.json({ error: 'unauthenticated' }, 401);
    }
    const issuer = await endpoints();
    if (!issuer) return unavailable(c);
    let claims: OidcTokenClaims;
    let next: OidcSession;
    try {
      const form = new URLSearchParams({
        grant_type: 'refresh_token',
        refresh_token: session.refreshToken,
      });
      const tok = await exchangeToken(fetchImpl, issuer.tokenEndpoint, verifier.clientId, options.clientSecret, form);
      claims = await verifier.verifyAccessToken(tok.access_token!);
      next = {
        accessToken: tok.access_token!,
        refreshToken: tok.refresh_token ?? session.refreshToken,
        idToken: tok.id_token ?? session.idToken,
        expiresAt: claims.exp,
      };
      writeSessionCookie(c, await cipher.seal(next));
    } catch {
      clearSessionCookie(c);
      return c.json({ error: 'refresh_failed' }, 401);
    }
    return profile(c, claims, 'cookie', next.idToken);
  });

  app.post('/logout', async c => {
    const rawCookie = getCookie(c, sessionCookieName);
    clearSessionCookie(c);
    if (rawCookie) {
      const session = await cipher.open<OidcSession>(rawCookie);
      const revocationEndpoint = session?.refreshToken ? (await endpoints())?.revocationEndpoint : undefined;
      if (session?.refreshToken && revocationEndpoint) {
        const form = new URLSearchParams({
          token: session.refreshToken,
          token_type_hint: 'refresh_token',
        });
        const headers: Record<string, string> = { 'content-type': 'application/x-www-form-urlencoded' };
        if (options.clientSecret) {
          headers.authorization = buildBasicAuth(verifier.clientId, options.clientSecret);
        } else {
          form.set('client_id', verifier.clientId);
        }
        await fetchImpl(revocationEndpoint, {
          method: 'POST',
          headers,
          body: form.toString(),
        }).catch(() => undefined);
      }
    }
    return c.json({ ok: true });
  });

  app.get('/me', async c => {
    const authHeader = c.req.header('authorization');
    if (authHeader?.toLowerCase().startsWith('bearer ')) {
      let claims: OidcTokenClaims;
      try {
        claims = await verifier.verifyAccessToken(authHeader.slice(7).trim());
      } catch {
        return c.json({ authenticated: false }, 401);
      }
      return profile(c, claims, 'bearer');
    }

    const rawCookie = getCookie(c, sessionCookieName);
    if (!rawCookie) return c.json({ authenticated: false }, 401);
    const session = await cipher.open<OidcSession>(rawCookie);
    if (!session) {
      clearSessionCookie(c);
      return c.json({ authenticated: false }, 401);
    }
    let claims: OidcTokenClaims;
    let idToken = session.idToken;
    try {
      claims = await verifier.verifyAccessToken(session.accessToken);
    } catch {
      if (!session.refreshToken) {
        clearSessionCookie(c);
        return c.json({ authenticated: false }, 401);
      }
      const issuer = await endpoints();
      if (!issuer) return unavailable(c);
      try {
        const form = new URLSearchParams({
          grant_type: 'refresh_token',
          refresh_token: session.refreshToken,
        });
        const tok = await exchangeToken(fetchImpl, issuer.tokenEndpoint, verifier.clientId, options.clientSecret, form);
        claims = await verifier.verifyAccessToken(tok.access_token!);
        const next: OidcSession = {
          accessToken: tok.access_token!,
          refreshToken: tok.refresh_token ?? session.refreshToken,
          idToken: tok.id_token ?? session.idToken,
          expiresAt: claims.exp,
        };
        idToken = next.idToken;
        writeSessionCookie(c, await cipher.seal(next));
      } catch {
        clearSessionCookie(c);
        return c.json({ authenticated: false }, 401);
      }
    }
    return profile(c, claims, 'cookie', idToken);
  });

  return app;
}

/** The claims of a verified ID token whose address the issuer verified. */
export interface OidcSignInClaims extends OidcTokenClaims {
  readonly email: string;
}

/**
 * What the sign-in routes need of the project's identity service. An
 * IdentityService over the built-in user model is one.
 */
export interface OidcSessionService {
  /** Starts a session for the user, and refuses one who is unknown, disabled or waiting for approval with a 401, 403 or 404 HttpProblem. */
  issueSession(userId: string, transport?: 'bearer' | 'cookie'): Promise<{ readonly token: string }>;
  /** The Set-Cookie value of the service's session cookie. */
  sessionCookie(token: string): string;
  /** The id of the user whose login it is, which the default resolveUser asks for. */
  userOfLogin?(login: string): Promise<string | undefined>;
}

export interface OidcSignInRoutesOptions extends OidcVerifierOptions {
  /** The identity service the sessions are of. */
  readonly identity: OidcSessionService;
  /**
   * The domains whose people may sign in. For Google the token's `hd` claim
   * must be one, since the domain of an address does not say that its
   * organization manages the account; for another issuer, the domain of the
   * address must be. Left out, any account the issuer signs in goes on to
   * resolveUser.
   */
  readonly allowedDomains?: readonly string[];
  /**
   * The id of the user the claims are about, or null to refuse them. It may
   * create the user. By default it is the user whose login is the token's
   * address, and nobody is created. Google needs it or allowedDomains.
   */
  readonly resolveUser?: (claims: OidcSignInClaims) => Promise<string | null | undefined> | string | null | undefined;
  /**
   * The path, on the origin of redirectUri, that a browser goes to when the
   * callback refuses the sign-in, such as `/sign-in` or `/#/sign-in`, with
   * `signin_error` set to the refusal's `error` and, for `access_denied`,
   * `signin_reason` to an OidcRefusalReason. The parameters join the query of
   * the path, or of the route a hash router reads when the fragment begins
   * with a slash. Left out, a refusal is answered as JSON. `/login` always
   * answers one so.
   */
  readonly refusalReturnTo?: string;
}

/**
 * Why the callback refused a person whom the issuer signed in, as
 * `signin_reason` says it: the account has no address, the issuer did not
 * verify it, its domain is not in allowedDomains, no user is theirs, or the
 * identity service refuses that user a session, because they wait for
 * approval or, for any other reason, as disabled.
 */
export type OidcRefusalReason = 'no_email' | 'email_not_verified' | 'domain_not_allowed' | 'no_user' | 'pending_approval' | 'disabled';

export const GOOGLE_ISSUER_URL = 'https://accounts.google.com';

export interface GoogleOidcOptions {
  readonly clientId: string;
  readonly clientSecret: string;
  readonly redirectUri: string;
  /** The Google Workspace domains whose people may sign in. */
  readonly allowedDomains?: readonly string[];
}

/** Google as createOidcSignInRoutes' issuer. Google writes its `iss` with the scheme or without. */
export function googleOidc(options: GoogleOidcOptions): OidcConfig & Pick<OidcSignInRoutesOptions, 'allowedDomains'> {
  return {
    issuerUrl: GOOGLE_ISSUER_URL,
    issuerAliases: ['accounts.google.com'],
    discovery: true,
    algorithms: ['RS256'],
    scopes: ['openid', 'email', 'profile'],
    clientId: options.clientId,
    clientSecret: options.clientSecret,
    redirectUri: options.redirectUri,
    ...(options.allowedDomains === undefined ? {} : { allowedDomains: options.allowedDomains }),
  };
}

function checkDomains(domains: readonly string[] | undefined): ReadonlySet<string> | null {
  if (domains === undefined) return null;
  if (domains.length === 0) throw new Error('oidc: allowedDomains must name a domain, or be left out');
  return new Set(
    domains.map(domain => {
      const name = domain.trim().toLowerCase();
      if (!/^[^\s@.]+(?:\.[^\s@.]+)+$/u.test(name)) throw new Error(`oidc: allowedDomains has ${JSON.stringify(domain)}, which is no domain`);
      return name;
    })
  );
}

/** refusalReturnTo with what was refused, where the page it names reads its query. */
function refusalLocation(target: string, error: string, reason: OidcRefusalReason | undefined): string {
  const params = new URLSearchParams({ signin_error: error, ...(reason === undefined ? {} : { signin_reason: reason }) });
  const hash = target.indexOf('#');
  if (hash < 0) return withQuery(target, params);
  const [page, fragment] = [target.slice(0, hash), target.slice(hash + 1)];
  return /^!?\//u.test(fragment) ? `${page}#${withQuery(fragment, params)}` : `${withQuery(page, params)}#${fragment}`;
}

/**
 * Mounts the Hono routes that sign a person in at an issuer and start a
 * session of the project's own identity service, for a project that keeps
 * the default auth provider:
 * - `GET /login` (PKCE S256, state and nonce in the encrypted transaction
 *   cookie, then a 302 to the issuer)
 * - `GET /callback` (checks the state, exchanges the code, verifies the ID
 *   token, finds the user, sets the service's session cookie, then a 302 to
 *   the login's `return_to`, or to refusalReturnTo when it refuses)
 *
 * The issuer's access token is neither read nor kept.
 */
export function createOidcSignInRoutes(options: OidcSignInRoutesOptions): Hono {
  if (!options.sessionSecret) throw new Error('oidc: sessionSecret is required for the sign-in routes');
  if (!options.redirectUri) throw new Error('oidc: redirectUri is required for the sign-in routes');
  const verifier = new OidcTokenVerifier(options);
  requireSecureUrl(verifier.issuerUrl, 'the issuerUrl of the sign-in routes');
  const { protocol, origin } = requireSecureUrl(options.redirectUri, 'the redirectUri of the sign-in routes');
  const domains = checkDomains(options.allowedDomains);
  const google = new URL(verifier.issuerUrl).hostname === new URL(GOOGLE_ISSUER_URL).hostname;
  if (google && !domains && !options.resolveUser) {
    throw new Error('oidc: anyone can have a Google account, so the sign-in routes need allowedDomains or resolveUser');
  }
  const { identity, redirectUri } = options;
  const resolveUser = options.resolveUser ?? (({ email }: OidcSignInClaims) => identity.userOfLogin!(email));
  if (!options.resolveUser && !identity.userOfLogin) throw new Error('oidc: the sign-in routes need resolveUser, or an identity service with userOfLogin');

  const cipher = new OidcSessionCipher(options.sessionSecret);
  const fetchImpl = options.fetch ?? globalThis.fetch;
  const now = options.now ?? (() => Date.now());
  const scopes = options.scopes?.length ? options.scopes : DEFAULT_OIDC_SCOPES;
  const txCookieName = `${options.sessionCookieName ?? DEFAULT_SESSION_COOKIE_NAME}_tx`;
  const cookieSecure = options.cookieSecure ?? protocol === 'https:';
  const defaultReturnTo = options.defaultReturnTo ?? '/';
  const { refusalReturnTo } = options;
  if (refusalReturnTo !== undefined && sanitizeReturnTo(refusalReturnTo, '') === '') {
    throw new Error(`oidc: refusalReturnTo is ${JSON.stringify(refusalReturnTo)}, which is no path on this origin, such as "/sign-in"`);
  }

  const answer = (c: Context, status: 400 | 401 | 403 | 503, error: string, description: string) =>
    c.json({ error, error_description: description }, status);
  /** Refuses the callback, which a browser is at because the issuer sent it there. */
  const refuse = (c: Context, status: 400 | 401 | 403 | 503, error: string, description: string, reason?: OidcRefusalReason) =>
    refusalReturnTo === undefined ? answer(c, status, error, description) : c.redirect(locationOn(origin, refusalLocation(refusalReturnTo, error, reason)), 302);
  const denied = (c: Context, description: string, reason?: OidcRefusalReason) => refuse(c, 403, 'access_denied', description, reason);
  const notHere = (c: Context, reason: OidcRefusalReason) => denied(c, 'The account may not sign in here', reason);
  const UNAVAILABLE = [503, 'service_unavailable', 'The identity provider is unavailable'] as const;
  const refusesUser = (error: unknown): error is HttpProblem => error instanceof HttpProblem && [401, 403, 404].includes(error.status);

  /** Why the claims' account may not sign in, whoever its user is, or null. */
  function refusal(claims: OidcTokenClaims): readonly [string, OidcRefusalReason] | null {
    if (claims.email === undefined || !/^[^\s@]+@[^\s@]+$/u.test(claims.email)) return ['The account has no email address', 'no_email'];
    // The boolean alone, as externalCallerOf reads it.
    if (claims.raw.email_verified !== true) return ['The email address of the account is not verified', 'email_not_verified'];
    if (!domains) return null;
    const domain = google ? stringClaim(claims.raw, 'hd') : claims.email.slice(claims.email.lastIndexOf('@') + 1);
    return domain !== undefined && domains.has(domain.toLowerCase()) ? null : ['The domain of the account is not allowed', 'domain_not_allowed'];
  }

  const app = new Hono();

  app.get('/login', async c => {
    c.header('cache-control', 'no-store');
    let issuer: OidcEndpoints;
    try {
      issuer = await verifier.endpoints();
    } catch {
      return answer(c, ...UNAVAILABLE);
    }
    const tx: LoginTransaction = {
      state: randomBase64Url(24),
      verifier: randomBase64Url(32),
      nonce: randomBase64Url(24),
      returnTo: sanitizeReturnTo(c.req.query('return_to') ?? c.req.query('returnTo'), defaultReturnTo),
      expiresAt: Math.floor(now() / 1000) + TX_COOKIE_TTL_SECONDS,
      issuer: verifier.issuerUrl,
    };
    setCookie(c, txCookieName, await cipher.seal(tx), {
      httpOnly: true,
      secure: cookieSecure,
      sameSite: 'Lax',
      path: '/',
      maxAge: TX_COOKIE_TTL_SECONDS,
    });
    const params = new URLSearchParams({
      response_type: 'code',
      client_id: verifier.clientId,
      redirect_uri: redirectUri,
      scope: scopes.join(' '),
      code_challenge: await pkceChallengeS256(tx.verifier),
      code_challenge_method: 'S256',
      state: tx.state,
      nonce: tx.nonce,
    });
    return c.redirect(withQuery(issuer.authorizationEndpoint, params), 302);
  });

  app.get('/callback', async c => {
    c.header('cache-control', 'no-store');
    const rawTx = getCookie(c, txCookieName);
    deleteCookie(c, txCookieName, { path: '/', secure: cookieSecure });
    const state = c.req.query('state');
    if (!state || !rawTx) return refuse(c, 400, 'invalid_request', 'Missing authorization state');
    const tx = await cipher.open<LoginTransaction>(rawTx);
    if (!tx || tx.state !== state || tx.issuer !== verifier.issuerUrl || Math.floor(now() / 1000) > tx.expiresAt) {
      return refuse(c, 400, 'invalid_state', 'Invalid or expired authorization state');
    }
    if (c.req.query('error') !== undefined) return refuse(c, 400, 'authorization_failed', 'The identity provider did not sign the account in');
    const code = c.req.query('code');
    if (!code) return refuse(c, 400, 'invalid_request', 'Missing authorization code');

    let claims: OidcTokenClaims;
    try {
      const { tokenEndpoint } = await verifier.endpoints();
      const form = new URLSearchParams({ grant_type: 'authorization_code', code, redirect_uri: redirectUri, code_verifier: tx.verifier });
      const send = ((url: string, init?: RequestInit) =>
        fetchImpl(url, { ...init, redirect: 'manual', signal: AbortSignal.timeout(TOKEN_TIMEOUT_MS) })) as typeof globalThis.fetch;
      const { id_token: idToken } = await exchangeToken(send, tokenEndpoint, verifier.clientId, options.clientSecret, form);
      if (typeof idToken !== 'string') throw unauthorized('The token endpoint answered no ID token');
      claims = await verifier.verifySignInToken(idToken, tx.nonce);
    } catch (error) {
      if (error instanceof HttpProblem && error.status === 503) return refuse(c, ...UNAVAILABLE);
      if (error instanceof HttpProblem && error.status === 403) return denied(c, error.message);
      return refuse(c, 401, 'authentication_failed', "The identity provider's answer did not verify");
    }

    const reason = refusal(claims);
    if (reason !== null) return denied(c, ...reason);
    let userId: string | null | undefined;
    try {
      userId = await resolveUser(claims as OidcSignInClaims);
    } catch (error) {
      if (!refusesUser(error)) throw error;
    }
    if (!userId) return notHere(c, 'no_user');
    let session: { readonly token: string };
    try {
      session = await identity.issueSession(userId, 'cookie');
    } catch (error) {
      if (!refusesUser(error)) throw error;
      if (error.status === 404) return notHere(c, 'no_user');
      return notHere(c, error.code === 'pending_approval' ? 'pending_approval' : 'disabled');
    }
    c.header('set-cookie', identity.sessionCookie(session.token), { append: true });
    return c.redirect(locationOn(origin, sanitizeReturnTo(tx.returnTo, defaultReturnTo)), 302);
  });

  return app;
}
