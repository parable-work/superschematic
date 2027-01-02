import { base64url } from '../encoding.js';
import { createHash, randomBytes } from 'node:crypto';

/*
Session tokens, API keys, OAuth tokens (#695) and the credential a request
carries (D50, D114).
A token is 32 random bytes in base64url without padding, and an API key the
prefix key_ and as many; the database keeps the lowercase hexadecimal
SHA-256 of the whole text. A request's credential is its Authorization
header when it has one, which must then be a usable bearer token or API
key, and the session cookie only without one: an Authorization that fails
is refused, with no fallback to the cookie. The cookie carries session
tokens only.
*/

/** The size of a session token's random value. Its text is TOKEN_LENGTH characters of base64url without padding. */
export const TOKEN_BYTES = 32;
export const TOKEN_LENGTH = 43;

/**
 * What starts an API key's text (D114), and the text's length: the prefix,
 * then TOKEN_BYTES random bytes as TOKEN_LENGTH characters of base64url
 * without padding.
 */
export const API_KEY_PREFIX = 'key_';
export const API_KEY_LENGTH = API_KEY_PREFIX.length + TOKEN_LENGTH;
/** The trailing characters shown as an API key's display hint. */
export const API_KEY_HINT_LENGTH = 4;

/**
 * What starts an OAuth access token's text and a refresh token's (#695),
 * each followed by TOKEN_BYTES random bytes as TOKEN_LENGTH characters of
 * base64url without padding, as an API key is. Only the token endpoint
 * takes a refresh token; the Authorization header carries an access token.
 */
export const OAUTH_ACCESS_TOKEN_PREFIX = 'oat_';
export const OAUTH_REFRESH_TOKEN_PREFIX = 'ort_';
export const OAUTH_TOKEN_LENGTH = OAUTH_ACCESS_TOKEN_PREFIX.length + TOKEN_LENGTH;

/** How a session travels: the Authorization header or the cookie. It is also LoginInput's session member. */
export type Transport = 'bearer' | 'cookie';
/** Transport by the contract's name for it, as login's session and issueSession take it. */
export type SessionTransport = Transport;

/** Returns a new session token: TOKEN_BYTES random bytes from random (node:crypto's when absent), in base64url without padding. */
export function newToken(random: (size: number) => Uint8Array = randomBytes): string {
  const bytes = random(TOKEN_BYTES);
  if (bytes.length !== TOKEN_BYTES) throw new Error(`identity: a token needs ${TOKEN_BYTES} random bytes, not ${bytes.length}`);
  return base64url(bytes);
}

/** Returns a new API key (D114): API_KEY_PREFIX, then TOKEN_BYTES random bytes from random (node:crypto's when absent) in base64url without padding. */
export function newApiKey(random: (size: number) => Uint8Array = randomBytes): string {
  return API_KEY_PREFIX + newToken(random);
}

/** Returns the display hint for an API key token: its last API_KEY_HINT_LENGTH characters. */
export function apiKeyHint(token: string): string {
  return token.length <= API_KEY_HINT_LENGTH ? token : token.slice(-API_KEY_HINT_LENGTH);
}

/** Returns a new OAuth access token (#695): OAUTH_ACCESS_TOKEN_PREFIX and a token's random text. */
export function newOAuthAccessToken(random: (size: number) => Uint8Array = randomBytes): string {
  return OAUTH_ACCESS_TOKEN_PREFIX + newToken(random);
}

/** Returns a new OAuth refresh token (#695): OAUTH_REFRESH_TOKEN_PREFIX and a token's random text. */
export function newOAuthRefreshToken(random: (size: number) => Uint8Array = randomBytes): string {
  return OAUTH_REFRESH_TOKEN_PREFIX + newToken(random);
}

/**
 * The hash a session's row keeps of its token, and an API key's row of its
 * key: the lowercase hexadecimal SHA-256 of the whole text, an API key's
 * prefix included, a Crypto.SHA256.
 */
export function hashToken(token: string): string {
  return createHash('sha256').update(token, 'utf8').digest('hex');
}

/** Whether s has a token's shape: TOKEN_LENGTH characters of the base64url alphabet. */
export function isToken(s: string): boolean {
  return s.length === TOKEN_LENGTH && /^[A-Za-z0-9_-]*$/u.test(s);
}

/** Whether s has an API key's shape: API_KEY_PREFIX, exactly, and a token's TOKEN_LENGTH characters of the base64url alphabet. */
export function isApiKey(s: string): boolean {
  return s.length === API_KEY_LENGTH && s.startsWith(API_KEY_PREFIX) && isToken(s.slice(API_KEY_PREFIX.length));
}

/** Whether s has an OAuth access token's shape: OAUTH_ACCESS_TOKEN_PREFIX, exactly, and a token's characters. */
export function isOAuthAccessToken(s: string): boolean {
  return s.length === OAUTH_TOKEN_LENGTH && s.startsWith(OAUTH_ACCESS_TOKEN_PREFIX) && isToken(s.slice(OAUTH_ACCESS_TOKEN_PREFIX.length));
}

/** Whether s has an OAuth refresh token's shape: OAUTH_REFRESH_TOKEN_PREFIX, exactly, and a token's characters. */
export function isOAuthRefreshToken(s: string): boolean {
  return s.length === OAUTH_TOKEN_LENGTH && s.startsWith(OAUTH_REFRESH_TOKEN_PREFIX) && isToken(s.slice(OAUTH_REFRESH_TOKEN_PREFIX.length));
}

/**
 * What extractCredential found on a request. apiKey says a usable
 * credential is an API key (D114), which only the Authorization header
 * carries; it is false for every other outcome.
 */
export type CredentialOutcome =
  /** A session token in the Authorization header or the cookie, or an API key in the Authorization header. */
  | { readonly outcome: 'usable'; readonly transport: Transport; readonly token: string; readonly apiKey: boolean }
  /**
   * An Authorization header that is not a usable bearer token or API key,
   * or, without one, a session cookie whose value is not a session token:
   * 401, with no fallback to the cookie.
   */
  | { readonly outcome: 'invalid'; readonly transport: Transport; readonly token: null; readonly apiKey: false }
  /** No Authorization header and no session cookie. */
  | { readonly outcome: 'none'; readonly transport: null; readonly token: null; readonly apiKey: false };

/**
 * A request's headers, in order, a name repeated when the request repeats
 * it. A Headers object joins a repeated header into one value, as fetch
 * does, which still refuses two Authorization headers.
 */
export type HeaderSource = Headers | Iterable<readonly [string, string]>;

function headerValues(headers: HeaderSource, name: string): string[] {
  const wanted = name.toLowerCase();
  const values: string[] = [];
  for (const [key, value] of headers as Iterable<readonly [string, string]>) {
    if (key.toLowerCase() === wanted) values.push(value);
  }
  return values;
}

/**
 * Reads a request's credential. Authorization comes first: when the request
 * has one it is the credential, and the cookie is not read. It is usable
 * when it appears once and is the scheme Bearer in any case, one or more
 * spaces, and either a session token or an API key (API_KEY_PREFIX and as
 * many characters); anything else is invalid. Without Authorization the
 * first cookie named cookieName (compared exactly) across every Cookie
 * header is the credential, usable when its value is a session token: the
 * cookie carries no API key.
 */
export function extractCredential(headers: HeaderSource, cookieName: string): CredentialOutcome {
  const authorization = headerValues(headers, 'authorization');
  if (authorization.length > 0) {
    const token = bearerToken(authorization[0]!);
    if (token === undefined || authorization.length !== 1) return { outcome: 'invalid', transport: 'bearer', token: null, apiKey: false };
    return { outcome: 'usable', transport: 'bearer', token, apiKey: isApiKey(token) };
  }
  const value = readCookie(headerValues(headers, 'cookie'), cookieName);
  if (value === undefined) return { outcome: 'none', transport: null, token: null, apiKey: false };
  if (!isToken(value)) return { outcome: 'invalid', transport: 'cookie', token: null, apiKey: false };
  return { outcome: 'usable', transport: 'cookie', token: value, apiKey: false };
}

/**
 * Reads "Bearer <token>": the scheme in any case, one or more spaces, and a
 * session token, an API key or an OAuth access token (#695). A refresh
 * token is none of them, so it authenticates no request.
 */
function bearerToken(value: string): string | undefined {
  const space = value.indexOf(' ');
  if (space < 0 || value.slice(0, space).toLowerCase() !== 'bearer') return undefined;
  const token = value.slice(space + 1).replace(/^ +/u, '');
  return isToken(token) || isApiKey(token) || isOAuthAccessToken(token) ? token : undefined;
}

// What Go's net/http reads of Cookie headers: each header is split on ';',
// each part trimmed of ASCII space and split at its first '='; a part whose
// name is not a token is skipped, as is one whose value (unquoted when it
// is in double quotes) has a byte a cookie value may not, and past 3000
// cookies none is read.
const MAX_COOKIES = 3000;

function trimASCIISpace(s: string): string {
  return s.replace(/^[ \t\r\n]+|[ \t\r\n]+$/gu, '');
}

function isHeaderToken(s: string): boolean {
  return /^[!#$%&'*+\-.^_`|~0-9A-Za-z]+$/u.test(s);
}

function cookieValue(raw: string): string | undefined {
  const value = raw.length > 1 && raw.startsWith('"') && raw.endsWith('"') ? raw.slice(1, -1) : raw;
  for (let i = 0; i < value.length; i++) {
    const c = value.charCodeAt(i);
    if (c < 0x20 || c >= 0x7f || c === 0x22 || c === 0x3b || c === 0x5c) return undefined;
  }
  return value;
}

/** The value of the first cookie named name across the Cookie headers, as Go's Request.Cookie reads it; undefined for none. */
function readCookie(lines: readonly string[], name: string): string | undefined {
  let count = 0;
  for (const line of lines) count += line.split(';').length;
  if (count > MAX_COOKIES) return undefined;
  for (const line of lines) {
    for (const rawPart of trimASCIISpace(line).split(';')) {
      const part = trimASCIISpace(rawPart);
      if (part === '') continue;
      const eq = part.indexOf('=');
      const partName = trimASCIISpace(eq < 0 ? part : part.slice(0, eq));
      if (!isHeaderToken(partName) || partName !== name) continue;
      const value = cookieValue(eq < 0 ? '' : part.slice(eq + 1));
      if (value !== undefined) return value;
    }
  }
  return undefined;
}
