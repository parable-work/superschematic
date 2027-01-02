import type { MiddlewareHandler } from 'hono';
import { HttpProblem, badRequest, payloadTooLarge, serviceUnavailable } from './problem.js';
import { parseDuration } from './queue-core.js';
import { readCapped } from './read-capped.js';
import { timingSafeEqual } from './encoding.js';
import {
  checkTimeClaims, fetchKeySet, isAlgorithm, JwksCache, keySet, normalizeAlg, parseCompactJws, usableKey, verifyJws,
} from './jws.js';
import { subtleSha256Hex } from './sha256.js';

/*
jwtBodyHashVerifier (D81): the webhook verifier of a provider that signs each
request with a JWT carrying the SHA-256 of its raw body, as Plaid does (the
Plaid-Verification header, ES256, iat and request_body_sha256). A generated
router takes it as an @hmacVerified provider's verifier. It runs the checks
of the Go (webhook.JWTBodyHashVerifier) and Rust (JwtBodyHashVerifier)
verifiers, in their order, so a request gets the same answer from each:

  1. The header holds a compact JWS: three base64url segments, the first two
     JSON objects. Its alg is the configured one (never none; Ed25519 reads
     as EdDSA) and its kid a non-empty string, checked before any key is
     looked up.
  2. The key with that kid, held or looked up (below). One that cannot be
     looked up, with none held: 503 service_unavailable.
  3. The signature verifies with the key, matching the configured alg's key
     type (P-256 for ES256, RSA >= 2048 bits for RS256, OKP Ed25519 for
     EdDSA), with no private member, whose use, when set, is sig and whose
     alg, when set, is the configured one.
  4. iat is a number, at most maxAge in the past and clockSkew in the
     future.
  5. The body, read up to maxBodyBytes (413 payload_too_large past it), has
     the SHA-256 whose lowercase hex the bodyHashClaim holds, compared in
     constant time.

Any other refusal is 401 invalid_signature; its detail names no reason, which
is the problem's cause. The route reads the body after it, from the copy the
router takes.

Keys are held by kid. A held key serves for an hour; then the next request
that needs it looks it up again, and a lookup that fails keeps it. A kid not
held is looked up at once, but the provider is asked at most once a minute,
whatever prompts it, so a flood of random kids costs one lookup a minute.
One lookup runs at a time: a request whose key is held does not wait for it,
and one whose kid is not held waits, then looks again. A lookup has 10
seconds, and a JWKS URL's answer at most 1 MiB; past either it has failed,
as in Go and Rust. A function answers for one kid; a JWKS URL's set
replaces every key held.

It verifies with WebCrypto and imports nothing from node:, so it runs on
Node.js, Bun and Cloudflare Workers.
*/

/** The algorithms jwtBodyHashVerifier accepts. A token header's `alg` of `Ed25519` (RFC 9864) is read as `EdDSA`. */
export type JwtWebhookAlgorithm = 'ES256' | 'RS256' | 'EdDSA';

/** A provider's public key, as its key endpoint answers it (Plaid's JWKPublicKey fits). */
export interface WebhookJwk {
  readonly kty: string;
  readonly crv?: string;
  readonly x?: string;
  readonly y?: string;
  readonly n?: string;
  readonly e?: string;
  readonly kid?: string;
  readonly use?: string;
  readonly alg?: string;
  readonly d?: string;
}

/**
 * Looks a provider's public key up by kid, as Plaid's
 * /webhook_verification_key/get does: resolves the key, null or undefined
 * when the provider has none (or has expired it, Plaid's expired_at), and
 * rejects when it cannot be asked.
 */
export type WebhookKeyLookup = (kid: string) => Promise<WebhookJwk | null | undefined>;

export interface JwtBodyHashVerifierOptions {
  /** The header that carries the compact JWS, such as Plaid's `plaid-verification`. */
  readonly header: string;
  /** The provider's keys: a lookup by kid, or the URL of its JWKS, fetched whole. */
  readonly jwks: WebhookKeyLookup | string | URL;
  /** The algorithm the token header must name. */
  readonly alg: JwtWebhookAlgorithm;
  /** The oldest iat accepted: a duration's text (`5m`, `300s`) or seconds. */
  readonly maxAge: string | number;
  /** The claim that holds the lowercase hex SHA-256 of the raw body, such as `request_body_sha256`. */
  readonly bodyHashClaim: string;
  /** How far in the future an iat may be: a duration's text or seconds; 60 seconds by default. */
  readonly clockSkew?: string | number;
  /** The largest body read; 1 MiB (the router's default body cap) by default. */
  readonly maxBodyBytes?: number;
  /** Clock in milliseconds, for tests; Date.now by default. */
  readonly now?: () => number;
  /** Fetches a JWKS URL and resolves its parsed JSON; fetchKeySet by default, within 10 seconds and at most 1 MiB. */
  readonly fetchKeys?: (url: string) => Promise<unknown>;
}

/** The problem code of a token that is missing or does not verify. */
export const INVALID_SIGNATURE_CODE = 'invalid_signature';
const INVALID_SIGNATURE_DETAIL = 'The webhook signature does not match';
const KEY_UNAVAILABLE_DETAIL = "The webhook's signing key could not be fetched";
const DEFAULT_CLOCK_SKEW_SECONDS = 60;
const DEFAULT_MAX_BODY_BYTES = 1024 * 1024;
/** One lookup may take this long, as in Go and Rust; past it, it has failed. */
const LOOKUP_TIMEOUT_MS = 10_000;
function refused(reason: string): never {
  throw new HttpProblem(401, INVALID_SIGNATURE_DETAIL, { code: INVALID_SIGNATURE_CODE, cause: new Error(reason) });
}

function configError(message: string): never {
  throw new Error(`jwtBodyHashVerifier: ${message}`);
}

/** A duration option as seconds: a duration's text, or a number of seconds. */
function secondsOf(value: string | number, name: string): number {
  if (typeof value === 'number') {
    if (!Number.isFinite(value) || value < 0) configError(`${name} must be a duration or a number of seconds, not ${value}`);
    return value;
  }
  let nanos: bigint;
  try {
    nanos = parseDuration(value);
  } catch {
    configError(`${name} ${JSON.stringify(value)} is no duration, such as "5m" or "300s"`);
  }
  if (nanos < 0n) configError(`${name} must not be negative`);
  return Number(nanos) / 1e9;
}

/**
 * The verifier of a provider that signs each webhook with a JWT carrying the
 * SHA-256 of the raw body (D81), for Implementations.webhookVerifiers. It
 * throws on a config it cannot run, at startup.
 *
 * ```ts
 * webhookVerifiers: {
 *   plaid: jwtBodyHashVerifier({
 *     header: 'plaid-verification',
 *     jwks: async kid => {
 *       const { key } = (await plaid.webhookVerificationKeyGet({ key_id: kid })).data;
 *       return key.expired_at === null ? key : null;
 *     },
 *     alg: 'ES256',
 *     maxAge: '5m',
 *     bodyHashClaim: 'request_body_sha256',
 *   }),
 * }
 * ```
 */
export function jwtBodyHashVerifier(options: JwtBodyHashVerifierOptions): MiddlewareHandler {
  if (typeof options.header !== 'string' || options.header.trim() === '') {
    configError('header is required (the header that carries the token, such as plaid-verification)');
  }
  if (!isAlgorithm(options.alg)) configError(`alg ${JSON.stringify(options.alg)} is not supported; use ES256, RS256 or EdDSA`);
  if (typeof options.bodyHashClaim !== 'string' || options.bodyHashClaim === '') {
    configError('bodyHashClaim is required (the claim that holds the body\'s SHA-256, such as request_body_sha256)');
  }
  const maxAge = secondsOf(options.maxAge, 'maxAge');
  if (maxAge <= 0) configError('maxAge must be positive');
  const clockSkew = options.clockSkew === undefined ? DEFAULT_CLOCK_SKEW_SECONDS : secondsOf(options.clockSkew, 'clockSkew');
  const maxBodyBytes = options.maxBodyBytes ?? DEFAULT_MAX_BODY_BYTES;
  if (!Number.isSafeInteger(maxBodyBytes) || maxBodyBytes <= 0) configError('maxBodyBytes must be a positive integer');
  const now = options.now ?? Date.now;
  const alg = options.alg;
  const claim = options.bodyHashClaim;
  const header = options.header;
  const keys = keyCacheOf(options, now);

  return async (c, next) => {
    const request = c.req.raw;
    const token = request.headers.get(header);
    if (!token) refused(`no ${header} header`);
    const jws = parseCompactJws(token);
    if (jws === 'malformed') refused('the token is not a compact JWS');
    if (jws === 'encoding') refused('a segment of the token is not base64url JSON');
    const { header: jose, payload: claims } = jws;
    if (normalizeAlg(jose.alg) !== alg) refused(`the token's alg ${JSON.stringify(jose.alg)} is not ${alg}`);
    const kid = jose.kid;
    if (typeof kid !== 'string' || kid === '') refused('the token has no kid');

    const { key, failure } = await keys.find(kid);
    if (failure?.initiated) throw serviceUnavailable(KEY_UNAVAILABLE_DETAIL, { cause: failure.error });
    if (!key) refused(`no key ${JSON.stringify(kid)}, and the provider was asked less than a minute ago`);
    if (!(await verifyJws(jws, alg, key))) {
      refused(`the signature does not verify with key ${JSON.stringify(kid)}`);
    }

    const iat = claims.iat;
    if (typeof iat !== 'number' || !Number.isFinite(iat)) refused('the token has no numeric iat');
    const time = checkTimeClaims({ iat }, { now: now() / 1000, leeway: clockSkew, maxAge });
    if (time.issuedInFuture) refused("the token's iat is in the future");
    if (time.tooOld) refused("the token's iat is older than the maximum age");
    const claimed = claims[claim];
    if (typeof claimed !== 'string') refused(`the token has no ${claim} claim`);

    const body = await readBody(request, maxBodyBytes);
    const digest = await subtleSha256Hex(body);
    if (!timingSafeEqual(claimed, digest)) refused(`the body's SHA-256 is not the token's ${claim}`);
    await next();
  };
}

/** The key cache over options.jwks: a lookup by kid, or a JWKS URL fetched whole. */
function keyCacheOf(options: JwtBodyHashVerifierOptions, now: () => number): JwksCache {
  const { jwks, alg } = options;
  const policy = { algorithms: [alg], allowEmpty: true };
  if (typeof jwks === 'function') {
    return new JwksCache({
      now,
      perKid: true,
      load: async kid => {
        const key = usableKey(await withTimeout(jwks(kid), LOOKUP_TIMEOUT_MS), policy);
        return new Map(key ? [[kid, key]] : []);
      },
    });
  }
  if (typeof jwks === 'string' || jwks instanceof URL) {
    const url = String(jwks);
    const fetchKeys = options.fetchKeys ?? fetchKeySet;
    return new JwksCache({
      now,
      load: async () => keySet(await withTimeout(fetchKeys(url), LOOKUP_TIMEOUT_MS), policy),
    });
  }
  configError('jwks must be a key lookup by kid or the URL of a JWKS');
}

/** What promise settles to, or a rejection once ms pass before it settles. */
function withTimeout<T>(promise: Promise<T>, ms: number): Promise<T> {
  let timer: ReturnType<typeof setTimeout> | undefined;
  const timeout = new Promise<never>((_, reject) => {
    timer = setTimeout(() => reject(new Error(`the key lookup took longer than ${ms / 1000} seconds`)), ms);
  });
  return Promise.race([promise, timeout]).finally(() => clearTimeout(timer));
}

/** The body, read up to limit bytes; a 413 past it. */
async function readBody(request: Request, limit: number): Promise<Uint8Array<ArrayBuffer>> {
  const declared = request.headers.get('content-length');
  if (declared !== null && /^\d+$/u.test(declared) && Number(declared) > limit) throw payloadTooLarge();
  let body: Uint8Array<ArrayBuffer> | undefined;
  try {
    body = await readCapped(request.body, limit);
  } catch (error) {
    throw badRequest('The request body could not be read', { cause: error });
  }
  if (!body) throw payloadTooLarge();
  return body;
}
