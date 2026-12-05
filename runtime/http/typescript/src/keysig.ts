/*
Request-bound keypair HTTP signing (KeySig v1), immutable first-owner agent
key attestation, and stateless federated identity voucher verification (#929).

Uses WebCrypto (Ed25519, RS256, ES256) and a pure-TypeScript BigInt BIP-340
Schnorr implementation with synchronous SHA-256 (./sha256.js), importing
nothing from node: or bun: so it runs identically on Node.js, Bun and
Cloudflare Workers.
*/

import { covers, type Authenticator, type Principal, type PrincipalKind } from './auth.js';
import { MemoryStoreUnavailableError, type MemoryStore } from './memorystore.js';
import type { RequestContext } from './operation.js';
import { forbidden, HttpProblem, payloadTooLarge, serviceUnavailable, unauthorized } from './problem.js';
import { sha256 } from './sha256.js';

export const KEYSIG_SCHEME = 'KeySig';
export const KEYSIG_VERSION = 'v1';
export const KEYSIG_ALG_ED25519 = 'ed25519';
export const KEYSIG_ALG_SCHNORR = 'secp256k1-schnorr';
export const EMPTY_BODY_SHA256 = 'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855';

export const KEYSIG_HEADER_AUTHORIZATION = 'Authorization';
export const KEYSIG_HEADER_VOUCHER = 'X-Identity-Voucher';
export const KEYSIG_HEADER_OWNER_ATTESTATION = 'X-Agent-Owner-Attestation';
export const KEYSIG_OWNER_MISMATCH_CODE = 'owner_mismatch';

export type KeySigAlgorithm = typeof KEYSIG_ALG_ED25519 | typeof KEYSIG_ALG_SCHNORR;
export type VoucherActorKind = 'person' | 'agent' | 'workload';

const TEXT_ENCODER = new TextEncoder();
const TEXT_DECODER = new TextDecoder();

// PKCS#8 DER prefix for a raw 32-byte Ed25519 private seed (RFC 8410).
const ED25519_PKCS8_PREFIX = new Uint8Array([
  0x30, 0x2e, 0x02, 0x01, 0x00, 0x30, 0x05, 0x06,
  0x03, 0x2b, 0x65, 0x70, 0x04, 0x22, 0x04, 0x20,
]);

// secp256k1 curve parameters for BIP-340 Schnorr.
const SECP_P = 0xfffffffffffffffffffffffffffffffffffffffffffffffffffffffefffffc2fn;
const SECP_N = 0xfffffffffffffffffffffffffffffffebaaedce6af48a03bbfd25e8cd0364141n;
const SECP_GX = 0x79be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798n;
const SECP_GY = 0x483ada7726a3c4655da4fbfc0e1108a8fd17b448a68554199c47d08ffb10d4b8n;

interface SecpPoint {
  readonly x: bigint;
  readonly y: bigint;
}

function mod(a: bigint, m: bigint): bigint {
  const r = a % m;
  return r >= 0n ? r : r + m;
}

function modPow(base: bigint, exp: bigint, m: bigint): bigint {
  let result = 1n;
  let b = mod(base, m);
  let e = exp;
  while (e > 0n) {
    if ((e & 1n) === 1n) result = mod(result * b, m);
    e >>= 1n;
    b = mod(b * b, m);
  }
  return result;
}

function modInv(a: bigint, m: bigint): bigint {
  return modPow(a, m - 2n, m);
}

function pointAdd(p1: SecpPoint | null, p2: SecpPoint | null): SecpPoint | null {
  if (p1 === null) return p2;
  if (p2 === null) return p1;
  if (p1.x === p2.x && p1.y !== p2.y) return null;
  let lam: bigint;
  if (p1.x === p2.x) {
    lam = mod(3n * p1.x * p1.x * modInv(2n * p1.y, SECP_P), SECP_P);
  } else {
    lam = mod((p2.y - p1.y) * modInv(mod(p2.x - p1.x, SECP_P), SECP_P), SECP_P);
  }
  const x3 = mod(lam * lam - p1.x - p2.x, SECP_P);
  const y3 = mod(lam * (p1.x - x3) - p1.y, SECP_P);
  return { x: x3, y: y3 };
}

function pointMul(p: SecpPoint, k: bigint): SecpPoint | null {
  let r: SecpPoint | null = null;
  let addend: SecpPoint | null = p;
  let scalar = k;
  while (scalar > 0n) {
    if ((scalar & 1n) === 1n) r = pointAdd(r, addend);
    addend = pointAdd(addend, addend);
    scalar >>= 1n;
  }
  return r;
}

function liftX(x: bigint): SecpPoint | null {
  if (x >= SECP_P) return null;
  const ySq = mod(modPow(x, 3n, SECP_P) + 7n, SECP_P);
  const y = modPow(ySq, (SECP_P + 1n) >> 2n, SECP_P);
  if (mod(y * y, SECP_P) !== ySq) return null;
  return { x, y: (y & 1n) === 1n ? SECP_P - y : y };
}

function bytesToBigInt(bytes: Uint8Array): bigint {
  let out = 0n;
  for (const b of bytes) out = (out << 8n) | BigInt(b);
  return out;
}

function bigIntToBytes32(n: bigint): Uint8Array {
  const out = new Uint8Array(32);
  let v = n;
  for (let i = 31; i >= 0; i--) {
    out[i] = Number(v & 0xffn);
    v >>= 8n;
  }
  return out;
}

function concatBytes(...parts: Uint8Array[]): Uint8Array<ArrayBuffer> {
  let total = 0;
  for (const p of parts) total += p.length;
  const out = new Uint8Array(new ArrayBuffer(total));
  let offset = 0;
  for (const p of parts) {
    out.set(p, offset);
    offset += p.length;
  }
  return out;
}

function taggedHash(tag: string, ...parts: Uint8Array[]): Uint8Array {
  const tagHash = sha256(TEXT_ENCODER.encode(tag));
  return sha256(concatBytes(tagHash, tagHash, ...parts));
}

function schnorrPublicKey(secret: Uint8Array): Uint8Array {
  if (secret.length !== 32) throw new Error('keysig: secp256k1 secret must be 32 bytes');
  const d = bytesToBigInt(secret);
  if (d <= 0n || d >= SECP_N) throw new Error('keysig: secp256k1 secret out of range');
  const p = pointMul({ x: SECP_GX, y: SECP_GY }, d);
  if (p === null) throw new Error('keysig: invalid secp256k1 public point');
  return bigIntToBytes32(p.x);
}

function schnorrSign(secret: Uint8Array, msg: Uint8Array, aux: Uint8Array): Uint8Array {
  if (secret.length !== 32 || msg.length !== 32 || aux.length !== 32) {
    throw new Error('keysig: BIP-340 requires 32-byte secret, message and aux randomness');
  }
  const d0 = bytesToBigInt(secret);
  if (d0 <= 0n || d0 >= SECP_N) throw new Error('keysig: secp256k1 secret out of range');
  const g: SecpPoint = { x: SECP_GX, y: SECP_GY };
  const p = pointMul(g, d0);
  if (p === null) throw new Error('keysig: invalid secp256k1 point');
  const d = (p.y & 1n) === 1n ? SECP_N - d0 : d0;
  const t = bytesToBigInt(taggedHash('BIP0340/aux', aux)) ^ d;
  const px = bigIntToBytes32(p.x);
  const k0 = mod(bytesToBigInt(taggedHash('BIP0340/nonce', bigIntToBytes32(t), px, msg)), SECP_N);
  if (k0 === 0n) throw new Error('keysig: BIP-340 nonce is zero');
  const r = pointMul(g, k0);
  if (r === null) throw new Error('keysig: BIP-340 R is point at infinity');
  const k = (r.y & 1n) === 1n ? SECP_N - k0 : k0;
  const rx = bigIntToBytes32(r.x);
  const e = mod(bytesToBigInt(taggedHash('BIP0340/challenge', rx, px, msg)), SECP_N);
  const s = mod(k + e * d, SECP_N);
  const sig = concatBytes(rx, bigIntToBytes32(s));
  if (!schnorrVerify(px, msg, sig)) throw new Error('keysig: BIP-340 self-check failed');
  return sig;
}

function schnorrVerify(pub: Uint8Array, msg: Uint8Array, sig: Uint8Array): boolean {
  if (pub.length !== 32 || msg.length !== 32 || sig.length !== 64) return false;
  const p = liftX(bytesToBigInt(pub));
  if (p === null) return false;
  const rBytes = sig.subarray(0, 32);
  const r = bytesToBigInt(rBytes);
  const s = bytesToBigInt(sig.subarray(32, 64));
  if (r >= SECP_P || s >= SECP_N) return false;
  const e = mod(bytesToBigInt(taggedHash('BIP0340/challenge', rBytes, pub, msg)), SECP_N);
  const g: SecpPoint = { x: SECP_GX, y: SECP_GY };
  const sg = pointMul(g, s);
  const negE = mod(SECP_N - e, SECP_N);
  const ep = pointMul(p, negE);
  const rp = pointAdd(sg, ep);
  return rp !== null && (rp.y & 1n) === 0n && rp.x === r;
}

export function bytesToHex(bytes: Uint8Array): string {
  let hex = '';
  for (const b of bytes) hex += b.toString(16).padStart(2, '0');
  return hex;
}

export function hexToBytes(hex: string): Uint8Array {
  if (hex.length % 2 !== 0 || !/^[0-9a-fA-F]*$/u.test(hex)) {
    throw new Error('keysig: invalid hex string');
  }
  const out = new Uint8Array(hex.length / 2);
  for (let i = 0; i < out.length; i++) {
    out[i] = parseInt(hex.slice(i * 2, i * 2 + 2), 16);
  }
  return out;
}

function toSecretBytes(secret: Uint8Array | string): Uint8Array {
  const bytes = typeof secret === 'string' ? hexToBytes(secret) : secret;
  if (bytes.length !== 32) {
    throw new Error(`keysig: private key must be 32 bytes, got ${bytes.length}`);
  }
  return bytes;
}

function base64urlDecode(input: string): Uint8Array {
  if (!/^[A-Za-z0-9_-]*$/u.test(input)) throw new Error('keysig: invalid base64url');
  const pad = input.length % 4 === 0 ? '' : '='.repeat(4 - (input.length % 4));
  const binary = atob(input.replace(/-/gu, '+').replace(/_/gu, '/') + pad);
  const out = new Uint8Array(binary.length);
  for (let i = 0; i < binary.length; i++) out[i] = binary.charCodeAt(i);
  return out;
}

function base64urlEncode(bytes: Uint8Array): string {
  let binary = '';
  for (const b of bytes) binary += String.fromCharCode(b);
  return btoa(binary).replace(/\+/gu, '-').replace(/\//gu, '_').replace(/=+$/u, '');
}

/** Lowercase hex SHA-256 of raw request body bytes. */
export function bodySha256(body: Uint8Array | string): string {
  const bytes = typeof body === 'string' ? TEXT_ENCODER.encode(body) : body;
  return bytesToHex(sha256(bytes));
}

/** Exact canonical signing string for KeySig v1 (#929). */
export function canonicalString(
  method: string,
  host: string,
  pathAndQuery: string,
  bodySha256Hex: string,
  ts: number,
  nonce: string,
): string {
  const pq = pathAndQuery === '' ? '/' : pathAndQuery;
  return [
    KEYSIG_VERSION,
    method.toUpperCase(),
    host.toLowerCase(),
    pq,
    bodySha256Hex,
    String(ts),
    nonce,
  ].join('\n');
}

/** Exact canonical statement an agent's owner signs (#929). */
export function ownerCanonicalString(agentPubHex: string, scopeHost: string, issuedAt: number): string {
  return ['v1-owner', agentPubHex.toLowerCase(), scopeHost.toLowerCase(), String(issuedAt)].join('\n');
}

function signingMessage(alg: KeySigAlgorithm, canonical: string): Uint8Array {
  const bytes = TEXT_ENCODER.encode(canonical);
  return alg === KEYSIG_ALG_SCHNORR ? sha256(bytes) : bytes;
}

function isKnownAlg(alg: string): alg is KeySigAlgorithm {
  return alg === KEYSIG_ALG_ED25519 || alg === KEYSIG_ALG_SCHNORR;
}

async function importEd25519PrivateKey(seed: Uint8Array): Promise<CryptoKey> {
  const pkcs8 = concatBytes(ED25519_PKCS8_PREFIX, seed);
  return crypto.subtle.importKey('pkcs8', pkcs8, { name: 'Ed25519' }, true, ['sign']);
}

/** Derives the 32-byte public key from a 32-byte Ed25519 seed or secp256k1 scalar. */
export async function derivePublicKey(alg: KeySigAlgorithm, secret: Uint8Array | string): Promise<Uint8Array> {
  const secretBytes = toSecretBytes(secret);
  if (alg === KEYSIG_ALG_SCHNORR) return schnorrPublicKey(secretBytes);
  const priv = await importEd25519PrivateKey(secretBytes);
  const jwk = await crypto.subtle.exportKey('jwk', priv);
  if (typeof jwk.x !== 'string') throw new Error('keysig: WebCrypto Ed25519 export missing x');
  return base64urlDecode(jwk.x);
}

/** Signs canonical under alg and secret (optional 32-byte BIP-340 aux randomness). */
export async function signCanonical(
  alg: KeySigAlgorithm,
  secret: Uint8Array | string,
  canonical: string,
  aux?: Uint8Array,
): Promise<Uint8Array> {
  const secretBytes = toSecretBytes(secret);
  const msg = signingMessage(alg, canonical);
  if (alg === KEYSIG_ALG_SCHNORR) {
    const auxBytes = aux ?? crypto.getRandomValues(new Uint8Array(32));
    return schnorrSign(secretBytes, msg, auxBytes);
  }
  const priv = await importEd25519PrivateKey(secretBytes);
  const sigBuf = await crypto.subtle.sign({ name: 'Ed25519' }, priv, new Uint8Array(msg));
  return new Uint8Array(sigBuf);
}

/** Verifies sig over canonical under alg and pub. */
export async function verifySignature(
  alg: KeySigAlgorithm,
  pub: Uint8Array,
  sig: Uint8Array,
  canonical: string,
): Promise<boolean> {
  if (pub.length !== 32 || sig.length !== 64) return false;
  const msg = signingMessage(alg, canonical);
  if (alg === KEYSIG_ALG_SCHNORR) return schnorrVerify(pub, msg, sig);
  try {
    const key = await crypto.subtle.importKey('raw', new Uint8Array(pub), { name: 'Ed25519' }, false, ['verify']);
    return await crypto.subtle.verify({ name: 'Ed25519' }, key, new Uint8Array(sig), new Uint8Array(msg));
  } catch {
    return false;
  }
}

export interface ParsedKeySigHeader {
  readonly version: string;
  readonly alg: KeySigAlgorithm;
  readonly pubHex: string;
  readonly pub: Uint8Array;
  readonly ts: number;
  readonly nonce: string;
  readonly bodySha256: string;
  readonly sigHex: string;
  readonly sig: Uint8Array;
}

export interface ParsedOwnerAttestation {
  readonly version: string;
  readonly alg: KeySigAlgorithm;
  readonly ownerPubHex: string;
  readonly ownerPub: Uint8Array;
  readonly scopeHost: string;
  readonly issuedAt: number;
  readonly sigHex: string;
  readonly sig: Uint8Array;
}

function hasForbiddenTokenChar(s: string): boolean {
  for (let i = 0; i < s.length; i++) {
    const c = s.charCodeAt(i);
    if (c <= 0x20 || c >= 0x7f || c === 0x22 || c === 0x2c || c === 0x5c) return true;
  }
  return false;
}

function parseQuotedParams(input: string): Record<string, string> {
  const out: Record<string, string> = {};
  let rest = input.trim();
  if (rest === '') throw new Error('keysig: empty parameter list');
  while (rest !== '') {
    const eq = rest.indexOf('=');
    if (eq <= 0) throw new Error('keysig: malformed parameter');
    const key = rest.slice(0, eq).trim();
    if (key === '' || hasForbiddenTokenChar(key)) throw new Error(`keysig: invalid parameter name ${key}`);
    if (Object.hasOwn(out, key)) throw new Error(`keysig: duplicate parameter ${key}`);
    let valPart = rest.slice(eq + 1).trim();
    if (!valPart.startsWith('"')) throw new Error(`keysig: parameter ${key} must be quoted`);
    valPart = valPart.slice(1);
    const endQuote = valPart.indexOf('"');
    if (endQuote < 0) throw new Error(`keysig: unterminated quote for ${key}`);
    const val = valPart.slice(0, endQuote);
    if (val.includes('\r') || val.includes('\n')) throw new Error(`keysig: control character in ${key}`);
    out[key] = val;
    rest = valPart.slice(endQuote + 1).trim();
    if (rest === '') break;
    if (!rest.startsWith(',')) throw new Error(`keysig: expected comma after ${key}`);
    rest = rest.slice(1).trim();
    if (rest === '') throw new Error('keysig: trailing comma in header');
  }
  return out;
}

function decodeFixedLowerHex(raw: string, wantBytes: number, field: string): Uint8Array {
  if (raw.length !== wantBytes * 2 || raw !== raw.toLowerCase() || !/^[0-9a-f]+$/u.test(raw)) {
    throw new Error(`keysig: ${field} must be ${wantBytes * 2} lowercase hex characters`);
  }
  return hexToBytes(raw);
}

export function hasKeySigHeader(headers: Headers): boolean {
  const raw = (headers.get('authorization') ?? '').trim();
  if (raw.length < KEYSIG_SCHEME.length) return false;
  if (raw.slice(0, KEYSIG_SCHEME.length).toLowerCase() !== KEYSIG_SCHEME.toLowerCase()) return false;
  return raw.length === KEYSIG_SCHEME.length || raw[KEYSIG_SCHEME.length] === ' ' || raw[KEYSIG_SCHEME.length] === '\t';
}

export function formatKeySigHeader(
  alg: KeySigAlgorithm,
  pubHex: string,
  ts: number,
  nonce: string,
  bodySha256Hex: string,
  sigHex: string,
): string {
  return `${KEYSIG_SCHEME} ${KEYSIG_VERSION}, alg="${alg}", pub="${pubHex.toLowerCase()}", ts="${ts}", nonce="${nonce}", body_sha256="${bodySha256Hex.toLowerCase()}", sig="${sigHex.toLowerCase()}"`;
}

export function parseKeySigHeader(raw: string): ParsedKeySigHeader {
  const s = raw.trim();
  if (
    s.length <= KEYSIG_SCHEME.length ||
    s.slice(0, KEYSIG_SCHEME.length).toLowerCase() !== KEYSIG_SCHEME.toLowerCase() ||
    (s[KEYSIG_SCHEME.length] !== ' ' && s[KEYSIG_SCHEME.length] !== '\t')
  ) {
    throw new Error('keysig: Authorization header does not use KeySig scheme');
  }
  const rest = s.slice(KEYSIG_SCHEME.length).trim();
  const comma = rest.indexOf(',');
  if (comma < 0) throw new Error('keysig: missing version or parameters');
  const version = rest.slice(0, comma).trim();
  if (version !== KEYSIG_VERSION) throw new Error(`keysig: unsupported version ${version}`);

  const params = parseQuotedParams(rest.slice(comma + 1));
  const required = ['alg', 'pub', 'ts', 'nonce', 'body_sha256', 'sig'] as const;
  if (Object.keys(params).length !== required.length) {
    throw new Error('keysig: unexpected parameter count');
  }
  for (const key of required) {
    if (!Object.hasOwn(params, key)) throw new Error(`keysig: missing parameter ${key}`);
  }
  const alg = params.alg!;
  if (!isKnownAlg(alg)) throw new Error(`keysig: unknown algorithm ${alg}`);
  const pubHex = params.pub!;
  const pub = decodeFixedLowerHex(pubHex, 32, 'pub');
  const tsStr = params.ts!;
  if (!/^-?\d+$/u.test(tsStr)) throw new Error('keysig: invalid ts');
  const ts = Number.parseInt(tsStr, 10);
  if (!Number.isSafeInteger(ts)) throw new Error('keysig: ts out of range');
  const nonce = params.nonce!;
  if (nonce === '' || nonce.length > 128 || hasForbiddenTokenChar(nonce)) {
    throw new Error('keysig: invalid nonce');
  }
  const bodyHex = params.body_sha256!;
  decodeFixedLowerHex(bodyHex, 32, 'body_sha256');
  const sigHex = params.sig!;
  const sig = decodeFixedLowerHex(sigHex, 64, 'sig');

  return { version, alg, pubHex, pub, ts, nonce, bodySha256: bodyHex, sigHex, sig };
}

export function formatOwnerAttestation(
  alg: KeySigAlgorithm,
  ownerPubHex: string,
  scopeHost: string,
  issuedAt: number,
  sigHex: string,
): string {
  return `${KEYSIG_VERSION}, alg="${alg}", owner_pub="${ownerPubHex.toLowerCase()}", scope_host="${scopeHost.toLowerCase()}", issued_at="${issuedAt}", sig="${sigHex.toLowerCase()}"`;
}

export function parseOwnerAttestation(raw: string): ParsedOwnerAttestation {
  const s = raw.trim();
  const comma = s.indexOf(',');
  if (comma < 0) throw new Error('keysig: malformed owner attestation');
  const version = s.slice(0, comma).trim();
  if (version !== KEYSIG_VERSION) throw new Error(`keysig: unsupported owner attestation version ${version}`);
  const params = parseQuotedParams(s.slice(comma + 1));
  const required = ['alg', 'owner_pub', 'scope_host', 'issued_at', 'sig'] as const;
  if (Object.keys(params).length !== required.length) {
    throw new Error('keysig: owner attestation unexpected parameter count');
  }
  for (const key of required) {
    if (!Object.hasOwn(params, key)) throw new Error(`keysig: owner attestation missing ${key}`);
  }
  const alg = params.alg!;
  if (!isKnownAlg(alg)) throw new Error(`keysig: unknown owner attestation algorithm ${alg}`);
  const ownerPubHex = params.owner_pub!;
  const ownerPub = decodeFixedLowerHex(ownerPubHex, 32, 'owner_pub');
  const scopeHost = params.scope_host!.trim().toLowerCase();
  if (scopeHost === '' || hasForbiddenTokenChar(scopeHost)) {
    throw new Error('keysig: owner attestation invalid scope_host');
  }
  const issuedStr = params.issued_at!;
  if (!/^-?\d+$/u.test(issuedStr)) throw new Error('keysig: owner attestation invalid issued_at');
  const issuedAt = Number.parseInt(issuedStr, 10);
  if (!Number.isSafeInteger(issuedAt)) throw new Error('keysig: owner attestation issued_at out of range');
  const sigHex = params.sig!;
  const sig = decodeFixedLowerHex(sigHex, 64, 'sig');
  return { version, alg, ownerPubHex, ownerPub, scopeHost, issuedAt, sigHex, sig };
}

export async function signOwnerAttestation(
  alg: KeySigAlgorithm,
  ownerSecret: Uint8Array | string,
  agentPubHex: string,
  scopeHost: string,
  issuedAt: number,
  aux?: Uint8Array,
): Promise<string> {
  const ownerPub = await derivePublicKey(alg, ownerSecret);
  const canon = ownerCanonicalString(agentPubHex, scopeHost, issuedAt);
  const sig = await signCanonical(alg, ownerSecret, canon, aux);
  return formatOwnerAttestation(alg, bytesToHex(ownerPub), scopeHost, issuedAt, bytesToHex(sig));
}

export function resolveRequestHost(request: Request): string {
  const urlHost = new URL(request.url).host.toLowerCase();
  const hostHeader = (request.headers.get('host') ?? '').trim().toLowerCase();
  const resolved = hostHeader !== '' ? hostHeader : urlHost;
  if (resolved === '' || hasForbiddenTokenChar(resolved)) {
    throw new Error('keysig: missing or invalid Host header');
  }
  const xfh = request.headers.get('x-forwarded-host');
  if (xfh !== null) {
    const parts = xfh.split(',');
    if (parts.length > 1) throw new Error('keysig: multi-valued X-Forwarded-Host header');
    const forwarded = parts[0]!.trim().toLowerCase();
    if (forwarded === '' || forwarded !== resolved) {
      throw new Error(`keysig: X-Forwarded-Host ${forwarded} conflicts with Host ${resolved}`);
    }
  }
  return resolved;
}

export interface FederatedIssuerOptions {
  readonly enabled: boolean;
  readonly jwksUrl?: string;
  readonly issuer?: string;
  readonly audience?: string;
  readonly maxVoucherTtlSeconds?: number;
  readonly maxClockSkewSeconds?: number;
  readonly jwksMaxAgeMs?: number;
  readonly staleWhileRevalidateMs?: number;
  readonly refreshMinIntervalMs?: number;
  readonly fetchJwks?: (url: string) => Promise<string>;
}

export interface VoucherClaims {
  readonly sub: string;
  readonly iss: string;
  readonly aud: string;
  readonly actorKind: VoucherActorKind;
  readonly pubkey: string;
  readonly iat: number;
  readonly exp: number;
  readonly raw: Readonly<Record<string, unknown>>;
}

interface CachedJwk {
  readonly kind: 'RS256' | 'ES256' | 'EdDSA';
  readonly jwk: JsonWebKey;
  imported?: Promise<CryptoKey>;
}

export class VoucherError extends Error {
  readonly unavailable: boolean;
  constructor(message: string, unavailable = false) {
    super(message);
    this.unavailable = unavailable;
  }
}

export class FederatedVoucherVerifier {
  private readonly jwksUrl: string;
  private readonly issuer: string;
  private readonly audience: string;
  private readonly maxTtlSec: number;
  private readonly skewSec: number;
  private readonly jwksMaxAgeMs: number;
  private readonly staleWindowMs: number;
  private readonly refreshMinIntervalMs: number;
  private readonly fetchJwks: (url: string) => Promise<string>;
  private readonly now: () => number;

  private keys: Map<string, CachedJwk> | null = null;
  private fetchedAt = 0;
  private attemptedAt = 0;
  private inflight: Promise<void> | null = null;

  constructor(options: FederatedIssuerOptions, now: () => number = Date.now) {
    if (!options.jwksUrl || !options.issuer || !options.audience) {
      throw new Error('keysig: federated issuer requires jwksUrl, issuer, and audience');
    }
    this.jwksUrl = options.jwksUrl;
    this.issuer = options.issuer;
    this.audience = options.audience;
    this.maxTtlSec = options.maxVoucherTtlSeconds ?? 3600;
    this.skewSec = options.maxClockSkewSeconds ?? 60;
    this.jwksMaxAgeMs = options.jwksMaxAgeMs ?? 60 * 60 * 1000;
    this.staleWindowMs = options.staleWhileRevalidateMs ?? 15 * 60 * 1000;
    this.refreshMinIntervalMs = options.refreshMinIntervalMs ?? 60 * 1000;
    this.now = now;
    this.fetchJwks =
      options.fetchJwks ??
      (async (url: string) => {
        const res = await fetch(url, { headers: { Accept: 'application/json' } });
        if (!res.ok) throw new Error(`keysig: JWKS ${url} returned HTTP ${res.status}`);
        return await res.text();
      });
  }

  async verify(token: string, requestPubHex: string): Promise<VoucherClaims> {
    const parts = token.trim().split('.');
    if (parts.length !== 3 || !parts[0] || !parts[1] || !parts[2]) {
      throw new VoucherError('keysig: malformed voucher JWS');
    }
    let header: Record<string, unknown>;
    let payload: Record<string, unknown>;
    let sig: Uint8Array;
    try {
      header = JSON.parse(TEXT_DECODER.decode(base64urlDecode(parts[0]))) as Record<string, unknown>;
      payload = JSON.parse(TEXT_DECODER.decode(base64urlDecode(parts[1]))) as Record<string, unknown>;
      sig = base64urlDecode(parts[2]);
    } catch {
      throw new VoucherError('keysig: invalid voucher JWS encoding');
    }

    const rawAlg = typeof header.alg === 'string' ? header.alg : '';
    const alg = rawAlg === 'Ed25519' ? 'EdDSA' : rawAlg;
    if (alg !== 'RS256' && alg !== 'ES256' && alg !== 'EdDSA') {
      throw new VoucherError(`keysig: unsupported voucher alg ${rawAlg}`);
    }
    const kid = typeof header.kid === 'string' ? header.kid : '';
    if (kid === '') throw new VoucherError('keysig: voucher missing kid');

    const key = await this.lookupKey(kid);
    if (key.kind !== alg) throw new VoucherError('keysig: voucher key does not match alg');

    const signingInput = TEXT_ENCODER.encode(`${parts[0]}.${parts[1]}`);
    const ok = await verifyJws(key, signingInput, sig);
    if (!ok) throw new VoucherError('keysig: voucher signature verification failed');

    if (payload.iss !== this.issuer) throw new VoucherError('keysig: voucher issuer mismatch');
    const aud = payload.aud;
    const audMatches =
      aud === this.audience || (Array.isArray(aud) && aud.some(item => item === this.audience));
    if (!audMatches) throw new VoucherError('keysig: voucher audience mismatch');

    const sub = typeof payload.sub === 'string' ? payload.sub.trim() : '';
    if (sub === '') throw new VoucherError('keysig: voucher missing sub');

    const nowSec = Math.floor(this.now() / 1000);
    const exp = typeof payload.exp === 'number' && Number.isInteger(payload.exp) ? payload.exp : NaN;
    const iat = typeof payload.iat === 'number' && Number.isInteger(payload.iat) ? payload.iat : NaN;
    if (!Number.isFinite(exp) || !Number.isFinite(iat)) {
      throw new VoucherError('keysig: voucher missing exp or iat');
    }
    if (exp <= nowSec) throw new VoucherError('keysig: voucher expired');
    if (iat > nowSec + this.skewSec) throw new VoucherError('keysig: voucher issued in future');
    if (typeof payload.nbf === 'number' && payload.nbf > nowSec + this.skewSec) {
      throw new VoucherError('keysig: voucher not yet valid');
    }
    if (exp <= iat || exp - iat > this.maxTtlSec) {
      throw new VoucherError('keysig: voucher ttl exceeds maximum');
    }

    const voucherPub = extractVoucherPubkey(payload);
    if (voucherPub !== requestPubHex.toLowerCase()) {
      throw new VoucherError('keysig: voucher pubkey mismatch');
    }

    const actorKind = payload.actor_kind;
    if (actorKind !== 'person' && actorKind !== 'agent' && actorKind !== 'workload') {
      throw new VoucherError('keysig: voucher actor_kind must be person, agent, or workload');
    }

    return {
      sub,
      iss: this.issuer,
      aud: this.audience,
      actorKind,
      pubkey: voucherPub,
      iat,
      exp,
      raw: payload,
    };
  }

  private async lookupKey(kid: string): Promise<CachedJwk> {
    const now = this.now();
    const existing = this.keys?.get(kid);
    const age = now - this.fetchedAt;
    const fresh = this.keys !== null && age < this.jwksMaxAgeMs;
    const withinStale = this.keys !== null && age < this.jwksMaxAgeMs + this.staleWindowMs;

    if (existing && fresh) return existing;

    if (this.inflight) {
      if (existing && withinStale) return existing;
      await this.inflight;
      const after = this.keys?.get(kid);
      if (after && this.now() - this.fetchedAt < this.jwksMaxAgeMs + this.staleWindowMs) return after;
      if (this.keys === null) throw new VoucherError('keysig: JWKS unavailable', true);
      throw new VoucherError(`keysig: unknown voucher kid ${kid}`);
    }

    if (this.attemptedAt > 0 && now - this.attemptedAt < this.refreshMinIntervalMs) {
      if (existing && withinStale) return existing;
      if (this.keys === null) throw new VoucherError('keysig: JWKS unavailable', true);
      throw new VoucherError(`keysig: unknown voucher kid ${kid}`);
    }

    this.attemptedAt = now;
    let fetchFailed = false;
    const run = (async () => {
      try {
        const text = await this.fetchJwks(this.jwksUrl);
        this.keys = parseJwks(text);
        this.fetchedAt = this.now();
      } catch {
        fetchFailed = true;
      } finally {
        this.inflight = null;
      }
    })();
    this.inflight = run;
    await run;

    const after = this.keys?.get(kid);
    const stillWithinStale = this.keys !== null && this.now() - this.fetchedAt < this.jwksMaxAgeMs + this.staleWindowMs;
    if (after && stillWithinStale) return after;
    if (fetchFailed && (this.keys === null || !stillWithinStale)) {
      throw new VoucherError('keysig: JWKS unavailable', true);
    }
    throw new VoucherError(`keysig: unknown voucher kid ${kid}`);
  }
}

function parseJwks(text: string): Map<string, CachedJwk> {
  const parsed = JSON.parse(text) as { keys?: unknown };
  if (!Array.isArray(parsed.keys)) throw new Error('keysig: JWKS missing keys array');
  const out = new Map<string, CachedJwk>();
  for (const item of parsed.keys) {
    if (typeof item !== 'object' || item === null) continue;
    const jwk = item as JsonWebKey & { kid?: string; use?: string };
    if (typeof jwk.kid !== 'string' || jwk.kid === '' || (jwk.use && jwk.use !== 'sig')) continue;
    if (jwk.d !== undefined) continue;
    if (out.has(jwk.kid)) continue;
    if (jwk.kty === 'OKP' && jwk.crv === 'Ed25519' && typeof jwk.x === 'string') {
      out.set(jwk.kid, { kind: 'EdDSA', jwk: { kty: 'OKP', crv: 'Ed25519', x: jwk.x } });
    } else if (jwk.kty === 'EC' && jwk.crv === 'P-256' && typeof jwk.x === 'string' && typeof jwk.y === 'string') {
      out.set(jwk.kid, { kind: 'ES256', jwk: { kty: 'EC', crv: 'P-256', x: jwk.x, y: jwk.y } });
    } else if (jwk.kty === 'RSA' && typeof jwk.n === 'string' && typeof jwk.e === 'string') {
      out.set(jwk.kid, { kind: 'RS256', jwk: { kty: 'RSA', n: jwk.n, e: jwk.e } });
    }
  }
  return out;
}

async function verifyJws(key: CachedJwk, input: Uint8Array, sig: Uint8Array): Promise<boolean> {
  try {
    if (key.kind === 'EdDSA') {
      key.imported ??= crypto.subtle.importKey('jwk', key.jwk, { name: 'Ed25519' }, false, ['verify']);
      return await crypto.subtle.verify({ name: 'Ed25519' }, await key.imported, new Uint8Array(sig), new Uint8Array(input));
    }
    if (key.kind === 'ES256') {
      if (sig.length !== 64) return false;
      key.imported ??= crypto.subtle.importKey('jwk', key.jwk, { name: 'ECDSA', namedCurve: 'P-256' }, false, ['verify']);
      return await crypto.subtle.verify({ name: 'ECDSA', hash: 'SHA-256' }, await key.imported, new Uint8Array(sig), new Uint8Array(input));
    }
    key.imported ??= crypto.subtle.importKey('jwk', key.jwk, { name: 'RSASSA-PKCS1-v1_5', hash: 'SHA-256' }, false, ['verify']);
    return await crypto.subtle.verify({ name: 'RSASSA-PKCS1-v1_5' }, await key.imported, new Uint8Array(sig), new Uint8Array(input));
  } catch {
    return false;
  }
}

function extractVoucherPubkey(payload: Record<string, unknown>): string {
  if (typeof payload.pubkey === 'string' && payload.pubkey !== '') {
    const lower = payload.pubkey.toLowerCase();
    decodeFixedLowerHex(lower, 32, 'voucher.pubkey');
    return lower;
  }
  if (typeof payload.cnf === 'object' && payload.cnf !== null) {
    const cnf = payload.cnf as Record<string, unknown>;
    if (typeof cnf.pubkey === 'string' && cnf.pubkey !== '') {
      const lower = cnf.pubkey.toLowerCase();
      decodeFixedLowerHex(lower, 32, 'voucher.cnf.pubkey');
      return lower;
    }
    if (typeof cnf.jwk === 'object' && cnf.jwk !== null) {
      const x = (cnf.jwk as Record<string, unknown>).x;
      if (typeof x === 'string') {
        const raw = base64urlDecode(x);
        if (raw.length === 32) return bytesToHex(raw);
      }
    }
  }
  throw new VoucherError('keysig: voucher missing pubkey or cnf.jwk');
}

/** Signs a compact EdDSA JWS voucher using a 32-byte Ed25519 seed. */
export async function signEd25519Voucher(
  seed: Uint8Array | string,
  kid: string,
  claims: Record<string, unknown>,
): Promise<string> {
  const priv = await importEd25519PrivateKey(toSecretBytes(seed));
  const hdr = base64urlEncode(TEXT_ENCODER.encode(JSON.stringify({ alg: 'EdDSA', typ: 'JWT', kid })));
  const pay = base64urlEncode(TEXT_ENCODER.encode(JSON.stringify(claims)));
  const input = `${hdr}.${pay}`;
  const sig = new Uint8Array(await crypto.subtle.sign({ name: 'Ed25519' }, priv, TEXT_ENCODER.encode(input)));
  return `${input}.${base64urlEncode(sig)}`;
}

/** Builds a public OKP Ed25519 JWK entry from a 32-byte public key. */
export function ed25519PublicJwk(kid: string, pub: Uint8Array): Record<string, string> {
  return { kty: 'OKP', crv: 'Ed25519', use: 'sig', kid, x: base64urlEncode(pub) };
}

export interface PublicKeyBindingRecord {
  readonly id?: string;
  readonly pubkey: string;
  readonly algorithm?: string;
  readonly principalId: string;
  readonly principalKind?: string;
  readonly pinnedOwnerPubkey?: string | null;
  readonly pinnedOwnerPrincipalId?: string | null;
  readonly revokedAt?: Date | string | null;
  readonly disabled?: boolean;
}

export class OwnerMismatchError extends Error {
  constructor(message = 'Agent key is already pinned to a different owner') {
    super(message);
  }
}

export interface PublicKeyBindingStore {
  findByPubkey(pubkey: string): Promise<PublicKeyBindingRecord | null>;
  pinOwner(pubkey: string, ownerPubkey: string): Promise<void>;
}

export class InMemoryPublicKeyBindingStore implements PublicKeyBindingStore {
  private readonly rows = new Map<string, PublicKeyBindingRecord>();

  constructor(initial: readonly PublicKeyBindingRecord[] = []) {
    for (const row of initial) this.put(row);
  }

  put(row: PublicKeyBindingRecord): void {
    const key = row.pubkey.toLowerCase();
    this.rows.set(key, {
      ...row,
      pubkey: key,
      pinnedOwnerPubkey: row.pinnedOwnerPubkey ? row.pinnedOwnerPubkey.toLowerCase() : null,
    });
  }

  async findByPubkey(pubkey: string): Promise<PublicKeyBindingRecord | null> {
    const row = this.rows.get(pubkey.toLowerCase());
    return row ? { ...row } : null;
  }

  async pinOwner(pubkey: string, ownerPubkey: string): Promise<void> {
    const key = pubkey.toLowerCase();
    const owner = ownerPubkey.toLowerCase();
    const row = this.rows.get(key);
    if (!row) throw new Error('keysig: binding not found');
    if (row.pinnedOwnerPubkey && row.pinnedOwnerPubkey !== owner) {
      throw new OwnerMismatchError();
    }
    this.rows.set(key, { ...row, pinnedOwnerPubkey: owner });
  }
}

export interface KeySigAuthenticatorOptions {
  readonly algorithms?: readonly KeySigAlgorithm[];
  readonly maxClockSkewSeconds?: number;
  readonly nonceTtlSeconds?: number;
  readonly nonceStore?: MemoryStore;
  readonly replayFailClosed?: boolean;
  readonly requireOwnerAttestationForAgents?: boolean;
  readonly maxBodyBytes?: number;
  readonly bindings?: PublicKeyBindingStore;
  readonly permissionsForPrincipal?: (principalId: string) => Promise<readonly string[]> | readonly string[];
  readonly federatedIssuer?: FederatedIssuerOptions;
  readonly voucherVerifier?: FederatedVoucherVerifier;
  readonly now?: () => number;
}

function mapPrincipalKind(kind?: string): PrincipalKind {
  switch ((kind ?? '').trim().toLowerCase()) {
    case '':
    case 'user':
    case 'person':
      return 'user';
    case 'agent':
      return 'agent';
    case 'party':
      return 'party';
    default:
      return 'extension';
  }
}

function isRevoked(revokedAt: Date | string | null | undefined, nowMs: number): boolean {
  if (!revokedAt) return false;
  const ts = revokedAt instanceof Date ? revokedAt.getTime() : Date.parse(revokedAt);
  return Number.isFinite(ts) && ts <= nowMs;
}

function intersectPermissions(agentPerms: readonly string[], ownerPerms: readonly string[]): string[] {
  const out: string[] = [];
  const seen = new Set<string>();
  const add = (p: string): void => {
    if (!seen.has(p)) {
      seen.add(p);
      out.push(p);
    }
  };
  for (const ap of agentPerms) {
    for (const op of ownerPerms) {
      if (covers(op, ap)) add(ap);
      else if (covers(ap, op)) add(op);
    }
  }
  return out;
}

/**
 * Builds an Authenticator for Hono routers (and Workers) that verifies KeySig
 * v1 signatures, optional MemoryStore nonce claims, PublicKeyBinding lookup
 * with immutable first-owner pinning, and stateless X-Identity-Voucher JWS (#929).
 */
export function createKeySigAuthenticator(options: KeySigAuthenticatorOptions): Authenticator {
  const algorithms = new Set<KeySigAlgorithm>(options.algorithms ?? [KEYSIG_ALG_ED25519, KEYSIG_ALG_SCHNORR]);
  const maxSkewSec = options.maxClockSkewSeconds ?? 60;
  const nonceTtlMs = Math.max((options.nonceTtlSeconds ?? Math.max(maxSkewSec * 2, 120)) * 1000, 1000);
  const maxBodyBytes = options.maxBodyBytes ?? 10 * 1024 * 1024;
  const now = options.now ?? Date.now;
  const voucherVerifier =
    options.voucherVerifier ??
    (options.federatedIssuer?.enabled
      ? new FederatedVoucherVerifier(
          { ...options.federatedIssuer, maxClockSkewSeconds: options.federatedIssuer.maxClockSkewSeconds ?? maxSkewSec },
          now,
        )
      : undefined);

  const auth = async (ctx: RequestContext): Promise<Principal | null> => {
    if (!hasKeySigHeader(ctx.headers)) return null;

    let parsed: ParsedKeySigHeader;
    try {
      parsed = parseKeySigHeader(ctx.headers.get('authorization') ?? '');
    } catch {
      throw unauthorized('Malformed KeySig Authorization header');
    }
    if (!algorithms.has(parsed.alg)) {
      throw unauthorized('Disallowed KeySig algorithm');
    }

    const nowMs = now();
    const nowSec = Math.floor(nowMs / 1000);
    if (Math.abs(nowSec - parsed.ts) > maxSkewSec) {
      throw unauthorized('KeySig timestamp outside allowed clock skew');
    }

    let host: string;
    try {
      host = resolveRequestHost(ctx.raw);
    } catch {
      throw unauthorized('Invalid or conflicting Host header');
    }

    const bodyLimit = ctx.operation?.bodyLimitBytes ?? maxBodyBytes;
    const rawBody = await readBoundedBody(ctx.raw, bodyLimit);
    if (bodySha256(rawBody) !== parsed.bodySha256) {
      throw unauthorized('Request body digest mismatch');
    }

    const url = new URL(ctx.raw.url);
    const pathAndQuery = `${url.pathname}${url.search}`;
    const canonical = canonicalString(ctx.method, host, pathAndQuery, parsed.bodySha256, parsed.ts, parsed.nonce);
    if (!(await verifySignature(parsed.alg, parsed.pub, parsed.sig, canonical))) {
      throw unauthorized('Invalid KeySig signature');
    }

    if (options.nonceStore) {
      try {
        const claimed = await options.nonceStore.claim(
          { declaration: 'keysig-nonce', name: `keysig-nonce:${parsed.pubHex}:${parsed.nonce}` },
          nonceTtlMs,
        );
        if (!claimed) throw unauthorized('Replayed KeySig nonce');
      } catch (err) {
        if (err instanceof HttpProblem) throw err;
        if (options.replayFailClosed || !(err instanceof MemoryStoreUnavailableError)) {
          throw serviceUnavailable('Nonce replay store unavailable');
        }
      }
    }

    let voucher: VoucherClaims | undefined;
    if (options.federatedIssuer?.enabled) {
      const rawVoucher = (ctx.headers.get(KEYSIG_HEADER_VOUCHER) ?? '').trim();
      if (rawVoucher === '') throw unauthorized('Missing X-Identity-Voucher header');
      try {
        voucher = await voucherVerifier!.verify(rawVoucher, parsed.pubHex);
      } catch (err) {
        if (err instanceof VoucherError && err.unavailable) {
          throw serviceUnavailable('Federated voucher JWKS unavailable');
        }
        throw unauthorized('Invalid X-Identity-Voucher');
      }
    }

    let binding: PublicKeyBindingRecord | null = null;
    if (options.bindings) {
      binding = await options.bindings.findByPubkey(parsed.pubHex);
      if (!binding) {
        if (!voucher) throw unauthorized('Unknown public key');
      } else {
        if (binding.disabled || isRevoked(binding.revokedAt, nowMs)) {
          throw unauthorized('Public key has been revoked');
        }
        if (binding.algorithm && binding.algorithm !== parsed.alg) {
          throw unauthorized('Public key algorithm mismatch');
        }
      }
    } else if (!voucher) {
      throw unauthorized('No public key binding store configured');
    }

    let principalId = binding?.principalId ?? '';
    let kind: PrincipalKind = binding ? mapPrincipalKind(binding.principalKind) : 'user';
    let actorKind: VoucherActorKind = kind === 'agent' ? 'agent' : kind === 'extension' ? 'workload' : 'person';

    if (voucher) {
      if (principalId === '') principalId = voucher.sub;
      actorKind = voucher.actorKind;
      if (voucher.actorKind === 'agent') kind = 'agent';
      else if (voucher.actorKind === 'workload') kind = 'extension';
      else if (!binding) kind = 'user';
    }

    let pinnedOwnerPub = binding?.pinnedOwnerPubkey?.toLowerCase() ?? '';
    let ownerPrincipalId = binding?.pinnedOwnerPrincipalId ?? '';
    let ownerDisabled = false;

    const rawAtt = (ctx.headers.get(KEYSIG_HEADER_OWNER_ATTESTATION) ?? '').trim();
    if (kind === 'agent') {
      if (rawAtt !== '') {
        let att: ParsedOwnerAttestation;
        try {
          att = parseOwnerAttestation(rawAtt);
        } catch {
          throw unauthorized('Malformed X-Agent-Owner-Attestation header');
        }
        if (!algorithms.has(att.alg)) throw unauthorized('Disallowed owner attestation algorithm');
        if (att.scopeHost !== host) throw unauthorized('Owner attestation scope_host mismatch');
        const ownerCanon = ownerCanonicalString(parsed.pubHex, att.scopeHost, att.issuedAt);
        if (!(await verifySignature(att.alg, att.ownerPub, att.sig, ownerCanon))) {
          throw unauthorized('Invalid owner attestation signature');
        }
        if (pinnedOwnerPub !== '' && pinnedOwnerPub !== att.ownerPubHex) {
          throw forbidden('Agent key is already pinned to a different owner', { code: KEYSIG_OWNER_MISMATCH_CODE });
        }
        if (pinnedOwnerPub === '') {
          if (options.bindings) {
            try {
              await options.bindings.pinOwner(parsed.pubHex, att.ownerPubHex);
            } catch (err) {
              if (err instanceof OwnerMismatchError) {
                throw forbidden('Agent key is already pinned to a different owner', { code: KEYSIG_OWNER_MISMATCH_CODE });
              }
              throw err;
            }
          }
          pinnedOwnerPub = att.ownerPubHex;
        }
      } else if (pinnedOwnerPub === '' && options.requireOwnerAttestationForAgents) {
        throw unauthorized('Agent key requires owner attestation');
      }

      if (pinnedOwnerPub !== '' && options.bindings) {
        const ownerBinding = await options.bindings.findByPubkey(pinnedOwnerPub);
        if (ownerBinding) {
          if (ownerPrincipalId === '') ownerPrincipalId = ownerBinding.principalId;
          if (ownerBinding.disabled || isRevoked(ownerBinding.revokedAt, nowMs)) {
            ownerDisabled = true;
          }
        }
      }
    }

    let permissions: readonly string[] = options.permissionsForPrincipal
      ? await options.permissionsForPrincipal(principalId)
      : [];
    if (kind === 'agent' && (ownerPrincipalId !== '' || ownerDisabled)) {
      if (ownerDisabled) {
        permissions = [];
      } else if (options.permissionsForPrincipal) {
        const ownerPerms = await options.permissionsForPrincipal(ownerPrincipalId);
        permissions = intersectPermissions(permissions, ownerPerms);
      }
    }

    const claims: Record<string, unknown> = {
      pubkey: parsed.pubHex,
      algorithm: parsed.alg,
      actorKind,
    };
    if (pinnedOwnerPub !== '') claims.pinnedOwnerPubkey = pinnedOwnerPub;
    if (voucher) claims.voucher = voucher.raw;

    return {
      subject: principalId,
      permissions,
      kind,
      claims,
      ...(kind === 'agent' && ownerPrincipalId !== ''
        ? { actingFor: { kind: 'user' as const, subject: ownerPrincipalId } }
        : {}),
    };
  };

  return Object.assign(auth, { readsAuthorization: true as const });
}

async function readBoundedBody(request: Request, maxBytes: number): Promise<Uint8Array> {
  const cloned = request.clone();
  if (!cloned.body) return new Uint8Array(0);
  const reader = cloned.body.getReader();
  const chunks: Uint8Array[] = [];
  let total = 0;
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    total += value.byteLength;
    if (total > maxBytes) {
      await reader.cancel().catch(() => {});
      throw payloadTooLarge(`Request body exceeds ${maxBytes} bytes`);
    }
    chunks.push(value);
  }
  return concatBytes(...chunks);
}

/** Provider-neutral request input passed to SDK RequestSigner callbacks. */
export interface KeySigSignedRequestInput {
  readonly method: string;
  readonly url: string;
  readonly host: string;
  readonly pathAndQuery: string;
  readonly body: Uint8Array;
  readonly headers: Readonly<Record<string, string>>;
}

export type KeySigRequestSigner = (input: KeySigSignedRequestInput) => Promise<Record<string, string>>;

export interface KeypairSignerOptions {
  readonly algorithm?: KeySigAlgorithm;
  readonly voucher?: string | (() => Promise<string> | string);
  readonly ownerAttestation?: string | ((host: string) => Promise<string> | string);
  readonly now?: () => number;
  readonly nonce?: () => string;
  readonly aux?: Uint8Array;
}

/**
 * Returns an AuthConfig-compatible object (`{ signRequest }`) for any generated
 * TypeScript SDK client (#929).
 */
export function withKeypairSigner(
  privateKey: Uint8Array | string,
  options: KeypairSignerOptions = {},
): { readonly signRequest: KeySigRequestSigner } {
  const alg: KeySigAlgorithm = options.algorithm ?? KEYSIG_ALG_ED25519;
  const secretBytes = toSecretBytes(privateKey);
  const pubPromise = derivePublicKey(alg, secretBytes).then(bytesToHex);
  const now = options.now ?? Date.now;
  const nonceFn = options.nonce ?? (() => crypto.randomUUID());

  const signRequest: KeySigRequestSigner = async input => {
    const pubHex = await pubPromise;
    const ts = Math.floor(now() / 1000);
    const nonce = nonceFn();
    const digest = bodySha256(input.body);
    const canonical = canonicalString(input.method, input.host, input.pathAndQuery, digest, ts, nonce);
    const sig = await signCanonical(alg, secretBytes, canonical, options.aux);

    const headers: Record<string, string> = {
      [KEYSIG_HEADER_AUTHORIZATION]: formatKeySigHeader(alg, pubHex, ts, nonce, digest, bytesToHex(sig)),
    };
    if (options.voucher !== undefined) {
      const tok = typeof options.voucher === 'function' ? await options.voucher() : options.voucher;
      if (tok.trim() !== '') headers[KEYSIG_HEADER_VOUCHER] = tok.trim();
    }
    if (options.ownerAttestation !== undefined) {
      const att =
        typeof options.ownerAttestation === 'function'
          ? await options.ownerAttestation(input.host)
          : options.ownerAttestation;
      if (att.trim() !== '') headers[KEYSIG_HEADER_OWNER_ATTESTATION] = att.trim();
    }
    return headers;
  };

  return { signRequest };
}
