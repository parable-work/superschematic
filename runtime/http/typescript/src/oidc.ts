/*
Standard OIDC / OAuth 2.1 ES256 JWT verifier and encrypted-cookie
BFF auth routes for Hono.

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
const TX_COOKIE_TTL_SECONDS = 600;
const SESSION_COOKIE_MAX_AGE_SECONDS = 30 * 24 * 60 * 60;
const COOKIE_VERSION = 'v1';

export const DEFAULT_OIDC_SCOPES = ['openid', 'profile', 'email'] as const;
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
  /** Explicit JWKS URL override. Defaults to `<issuerUrl>/jwks`. */
  readonly jwksUrl?: string;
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
  /** Default path redirected to after `/callback` when no `returnTo` was provided. Defaults to `"/"`. */
  readonly defaultReturnTo?: string;
}

/** Verified claims decoded from an OIDC ES256 JWT. */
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
}

export interface OidcRuntimeDeps {
  /** Clock in milliseconds (for tests). Defaults to `Date.now`. */
  readonly now?: () => number;
  /** Custom JWKS fetcher (for tests or custom TLS). Defaults to `fetchKeySet`. */
  readonly fetchKeys?: (url: string, ca?: string) => Promise<unknown>;
  /** Custom `fetch` implementation for `/token` and `/revoke` calls. Defaults to global `fetch`. */
  readonly fetch?: typeof globalThis.fetch;
  /** Static ES256 public JWKs for unit tests (skips remote JWKS fetch when provided). */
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

async function importEs256PublicKey(jwk: PublicJwk): Promise<CryptoKey | null> {
  if (jwk.kty !== 'EC' || jwk.crv !== 'P-256' || typeof jwk.x !== 'string' || typeof jwk.y !== 'string') {
    return null;
  }
  if ('d' in jwk && jwk.d !== undefined) return null;
  if (jwk.use !== undefined && jwk.use !== 'sig') return null;
  if (jwk.alg !== undefined && jwk.alg !== 'ES256') return null;
  try {
    return await crypto.subtle.importKey(
      'jwk',
      { kty: 'EC', crv: 'P-256', x: unpadded(jwk.x), y: unpadded(jwk.y) },
      { name: 'ECDSA', namedCurve: 'P-256' },
      false,
      ['verify']
    );
  } catch {
    return null;
  }
}

async function importKeySet(jwks: readonly PublicJwk[]): Promise<Map<string, CryptoKey>> {
  const map = new Map<string, CryptoKey>();
  for (const jwk of jwks) {
    if (typeof jwk.kid !== 'string' || !jwk.kid) continue;
    const key = await importEs256PublicKey(jwk);
    if (key) map.set(jwk.kid, key);
  }
  return map;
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
 * Verifies ES256 access tokens (`typ: at+jwt`) and ID tokens (`typ: JWT`)
 * against the issuer's cached JWKS.
 */
export class OidcTokenVerifier {
  readonly issuerUrl: string;
  readonly jwksUrl: string;
  readonly clientId: string;
  readonly leewaySeconds: number;
  readonly allowedWorkspaces: readonly string[];
  readonly includeRolesInPermissions: boolean;
  readonly rolePermissionPrefix: string;
  private readonly caPem?: string;
  private readonly now: () => number;
  private readonly fetchKeys: (url: string, ca?: string) => Promise<unknown>;
  private readonly staticKeysPromise: Promise<Map<string, CryptoKey>> | null;
  private readonly cache: JwksCacheEntry = { keys: null, fetchedAt: 0, attemptedAt: 0 };

  constructor(options: OidcVerifierOptions) {
    const issuer = trimTrailingSlashes(options.issuerUrl?.trim() ?? '');
    if (!issuer) throw new Error('oidc: issuerUrl is required');
    const clientId = options.clientId?.trim() ?? '';
    if (!clientId) throw new Error('oidc: clientId is required');
    this.issuerUrl = issuer;
    this.jwksUrl = options.jwksUrl?.trim() || `${issuer}/jwks`;
    this.clientId = clientId;
    this.leewaySeconds = options.leewaySeconds ?? DEFAULT_LEEWAY_SECONDS;
    this.allowedWorkspaces = options.allowedWorkspaces ?? [];
    this.includeRolesInPermissions = options.includeRolesInPermissions ?? true;
    this.rolePermissionPrefix = options.rolePermissionPrefix ?? '';
    this.caPem = options.caPem;
    this.now = options.now ?? (() => Date.now());
    this.fetchKeys = options.fetchKeys ?? ((url, ca) => fetchKeySet(url, undefined, ca));
    this.staticKeysPromise = options.staticKeys ? importKeySet(options.staticKeys) : null;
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

  private async resolveKey(kid: string): Promise<CryptoKey | null> {
    if (this.staticKeysPromise) {
      const keys = await this.staticKeysPromise;
      return keys.get(kid) ?? null;
    }
    const now = this.now();
    const stale = !this.cache.keys || now - this.cache.fetchedAt >= JWKS_MAX_AGE_MS;
    const missing = !stale && !this.cache.keys!.has(kid);
    const canRefetch = !this.cache.attemptedAt || now - this.cache.attemptedAt >= JWKS_MIN_INTERVAL_MS;

    if (stale || (missing && canRefetch)) {
      this.cache.attemptedAt = now;
      try {
        const doc = await this.fetchKeys(this.jwksUrl, this.caPem);
        if (doc && typeof doc === 'object' && Array.isArray((doc as { keys?: unknown }).keys)) {
          this.cache.keys = await importKeySet((doc as { keys: PublicJwk[] }).keys);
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
    return this.cache.keys.get(kid) ?? null;
  }

  private async verifyToken(token: string, acceptedTypes: readonly string[]): Promise<OidcTokenClaims> {
    const segments = token.split('.');
    if (segments.length !== 3) throw unauthorized('Malformed JWT');
    const [headSeg, bodySeg, sigSeg] = segments as [string, string, string];
    const header = parseJsonObject(headSeg);
    const payload = parseJsonObject(bodySeg);
    const signature = base64UrlDecode(sigSeg);
    if (!header || !payload || !signature || signature.length !== 64) {
      throw unauthorized('Malformed JWT');
    }
    if (header.alg !== 'ES256') {
      throw unauthorized('Unsupported JWT algorithm');
    }
    const typ = typeof header.typ === 'string' ? header.typ : '';
    if (!acceptedTypes.includes(typ)) {
      throw unauthorized('Unexpected JWT type');
    }
    const kid = typeof header.kid === 'string' ? header.kid : '';
    if (!kid) throw unauthorized('JWT missing key ID');

    const key = await this.resolveKey(kid);
    if (!key) throw unauthorized('Unknown JWT signing key');

    const signingInput = TEXT_ENCODER.encode(`${headSeg}.${bodySeg}`);
    const sigBuf = new Uint8Array(signature);
    const valid = await crypto.subtle.verify({ name: 'ECDSA', hash: 'SHA-256' }, key, sigBuf, signingInput);
    if (!valid) throw unauthorized('Invalid JWT signature');

    const iss = stringClaim(payload, 'iss');
    if (iss !== this.issuerUrl) throw unauthorized('Invalid JWT issuer');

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
      iss,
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

/** Validates that a post-login redirect path stays on this origin. */
export function sanitizeReturnTo(raw: string | undefined, fallback = '/'): string {
  if (!raw) return fallback;
  if (!raw.startsWith('/') || raw.startsWith('//') || raw.includes('\\')) return fallback;
  return raw;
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

async function exchangeToken(
  fetchImpl: typeof globalThis.fetch,
  issuerUrl: string,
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
  const resp = await fetchImpl(`${issuerUrl}/token`, {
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
 * - `GET /callback` (verifies state, exchanges code, validates ES256 access_token & id_token nonce, sets encrypted session cookie)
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

  app.get('/login', async c => {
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
    return c.redirect(`${verifier.issuerUrl}/authorize?${params.toString()}`, 302);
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
      const tok = await exchangeToken(fetchImpl, verifier.issuerUrl, verifier.clientId, options.clientSecret, form);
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
    return c.redirect(sanitizeReturnTo(tx.returnTo, defaultReturnTo), 302);
  });

  app.post('/refresh', async c => {
    const rawCookie = getCookie(c, sessionCookieName);
    if (!rawCookie) return c.json({ error: 'unauthenticated' }, 401);
    const session = await cipher.open<OidcSession>(rawCookie);
    if (!session?.refreshToken) {
      clearSessionCookie(c);
      return c.json({ error: 'unauthenticated' }, 401);
    }
    let claims: OidcTokenClaims;
    let next: OidcSession;
    try {
      const form = new URLSearchParams({
        grant_type: 'refresh_token',
        refresh_token: session.refreshToken,
      });
      const tok = await exchangeToken(fetchImpl, verifier.issuerUrl, verifier.clientId, options.clientSecret, form);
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
      if (session?.refreshToken) {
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
        await fetchImpl(`${verifier.issuerUrl}/revoke`, {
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
      try {
        const form = new URLSearchParams({
          grant_type: 'refresh_token',
          refresh_token: session.refreshToken,
        });
        const tok = await exchangeToken(fetchImpl, verifier.issuerUrl, verifier.clientId, options.clientSecret, form);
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
