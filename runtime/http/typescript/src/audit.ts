/*
Tamper-evident hash-chained audit logs (@auditChain) and signed,
offline-verifiable decision receipts (#925).

Produces byte-identical canonical JSON, TLV SHA-256 entry hashes, receipt
digests, checkpoint digests, RFC 7638 keyIds, and Ed25519 signatures matching
the Rust (superschematic-audit, superschematic-http-runtime::audit) and Go
(runtime/schema/go/audit) implementations. Zero node: imports so Cloudflare
Workers stays clean.
*/

import { Sha256 } from './sha256.js';

/** Current TLV hash format version. */
export const AUDIT_HASH_VERSION = 2;

/** Genesis prev_hash for sequence 1 (64 ASCII '0' hex chars). */
export const GENESIS_HASH = '0000000000000000000000000000000000000000000000000000000000000000';

/** Domain separator for decision receipt digests. */
export const RECEIPT_DOMAIN_PREFIX = 'superschematic-decision-receipt-v1\n';

/** Domain separator for audit chain export checkpoint digests. */
export const CHECKPOINT_DOMAIN_PREFIX = 'superschematic-audit-checkpoint-v1\n';

/** Default scope identifier used for unscoped audit chains. */
export const GLOBAL_SCOPE_ID = 'global';

const textEncoder = new TextEncoder();

const ED25519_SPKI_PREFIX = Uint8Array.of(
  0x30, 0x2a, 0x30, 0x05, 0x06, 0x03, 0x2b, 0x65, 0x70, 0x03, 0x21, 0x00,
);
const ED25519_PKCS8_PREFIX = Uint8Array.of(
  0x30, 0x2e, 0x02, 0x01, 0x00, 0x30, 0x05, 0x06, 0x03, 0x2b, 0x65, 0x70, 0x04, 0x22, 0x04, 0x20,
);

/** One entry in a hash-chained audit log. */
export interface ChainEntry {
  readonly scopeId: string;
  readonly seq: number;
  readonly prevHash: string;
  readonly entryHash: string;
  readonly createdAtMicros: number;
  readonly payload: unknown;
}

/** Unsigned body of an audit chain export head checkpoint. */
export interface ChainCheckpointBody {
  readonly table: string;
  readonly scopeId: string;
  readonly headSeq: number;
  readonly headHash: string;
  readonly entryCount: number;
  readonly exportedAtMicros: number;
}

/** Signed head checkpoint embedded in an audit chain export bundle. */
export interface SignedChainCheckpoint extends ChainCheckpointBody {
  readonly checkpointDigest: string;
  readonly signature?: string;
  readonly keyId?: string;
}

/** Offline-verifiable JSON export of an audit chain scope. */
export interface ChainExportBundle {
  readonly kind: string;
  readonly version: number;
  readonly table: string;
  readonly scopeId: string;
  readonly anchorPrevHash?: string;
  readonly entries: readonly ChainEntry[];
  readonly checkpoint: SignedChainCheckpoint;
}

/** Unsigned canonical body of a decision receipt. */
export interface DecisionReceiptBody {
  readonly id: string;
  readonly scopeId: string;
  readonly targetType: string;
  readonly targetId: string;
  readonly operation: string;
  readonly outcome: string;
  readonly ruleSnapshot: unknown;
  readonly evidenceSnapshot: unknown;
  readonly actorId: string;
  readonly actingForId: string | null;
  readonly createdAtMicros: number;
}

/** Signed, offline-verifiable decision receipt. */
export interface DecisionReceipt extends DecisionReceiptBody {
  readonly kind: string;
  readonly receiptDigest: string;
  readonly signature?: string;
  readonly keyId?: string;
}

/** Options for verifyChain. */
export interface VerifyChainOptions {
  readonly expectedScopeId?: string;
  readonly startSeq?: number;
  readonly anchorPrevHash?: string;
}

/** Result of a successful verifyChain check. */
export interface ChainVerificationResult {
  readonly scopeId: string;
  readonly entryCount: number;
  readonly headSeq: number;
  readonly headHash: string;
}

/** Error pinpointing the exact (scopeId, seq) of detected chain tampering. */
export class AuditTamperError extends Error {
  readonly kind: 'scope_mismatch' | 'sequence_mismatch' | 'prev_hash_mismatch' | 'entry_hash_mismatch';
  readonly scopeId: string;
  readonly seq: number;
  readonly expected: string;
  readonly actual: string;

  constructor(
    kind: 'scope_mismatch' | 'sequence_mismatch' | 'prev_hash_mismatch' | 'entry_hash_mismatch',
    scopeId: string,
    seq: number,
    expected: string,
    actual: string,
  ) {
    super(`tamper detected at (scope_id=${scopeId}, seq=${seq}): ${kind} (expected ${expected}, got ${actual})`);
    this.name = 'AuditTamperError';
    this.kind = kind;
    this.scopeId = scopeId;
    this.seq = seq;
    this.expected = expected;
    this.actual = actual;
  }
}

/** Truncate a Date or millisecond epoch timestamp to UTC microseconds (Postgres TIMESTAMPTZ precision). */
export function toStoragePrecision(input: Date | number): number {
  const ms = typeof input === 'number' ? input : input.getTime();
  return Math.trunc(ms) * 1000;
}

/** Format UTC microseconds since Unix epoch as RFC 3339 UTC with 6 fractional digits. */
export function formatUtcMicros(utcMicros: number): string {
  const secs = Math.floor(utcMicros / 1_000_000);
  const micros = utcMicros - secs * 1_000_000;
  const d = new Date(secs * 1000);
  const yyyy = String(d.getUTCFullYear()).padStart(4, '0');
  const mm = String(d.getUTCMonth() + 1).padStart(2, '0');
  const dd = String(d.getUTCDate()).padStart(2, '0');
  const hh = String(d.getUTCHours()).padStart(2, '0');
  const mi = String(d.getUTCMinutes()).padStart(2, '0');
  const ss = String(d.getUTCSeconds()).padStart(2, '0');
  const frac = String(micros).padStart(6, '0');
  return `${yyyy}-${mm}-${dd}T${hh}:${mi}:${ss}.${frac}Z`;
}

/** Parse an RFC 3339 timestamp string into UTC microseconds, truncating sub-microsecond nanoseconds. */
export function parseUtcMicros(input: string): number {
  const s = input.trim();
  const match = /^(\d{4})-(\d{2})-(\d{2})[Tt ](\d{2}):(\d{2}):(\d{2})(?:\.(\d+))?([Zz]|[+-]\d{2}(?::?\d{2})?)$/.exec(s);
  if (!match) {
    throw new Error(`invalid RFC 3339 timestamp: ${input}`);
  }
  const year = Number(match[1]);
  const month = Number(match[2]);
  const day = Number(match[3]);
  const hour = Number(match[4]);
  const minute = Number(match[5]);
  const second = Number(match[6]);
  const fracRaw = match[7] ?? '';
  const tz = match[8]!;
  const fracMicros = fracRaw ? Number(fracRaw.slice(0, 6).padEnd(6, '0')) : 0;
  let offsetSecs = 0;
  if (tz !== 'Z' && tz !== 'z') {
    const sign = tz[0] === '+' ? 1 : -1;
    const oh = Number(tz.slice(1, 3));
    const om = tz.length >= 5 ? Number(tz.slice(tz.length - 2)) : 0;
    offsetSecs = sign * (oh * 3600 + om * 60);
  }
  const utcMs = Date.UTC(year, month - 1, day, hour, minute, second) - offsetSecs * 1000;
  return Math.trunc(utcMs / 1000) * 1_000_000 + fracMicros;
}

function compareUtf8Bytes(a: string, b: string): number {
  const ab = textEncoder.encode(a);
  const bb = textEncoder.encode(b);
  const len = Math.min(ab.length, bb.length);
  for (let i = 0; i < len; i++) {
    if (ab[i]! !== bb[i]!) return ab[i]! - bb[i]!;
  }
  return ab.length - bb.length;
}

function escapeCanonicalString(s: string): string {
  let out = '"';
  for (let i = 0; i < s.length; i++) {
    const code = s.charCodeAt(i);
    if (code === 0x22) out += '\\"';
    else if (code === 0x5c) out += '\\\\';
    else if (code === 0x08) out += '\\b';
    else if (code === 0x0c) out += '\\f';
    else if (code === 0x0a) out += '\\n';
    else if (code === 0x0d) out += '\\r';
    else if (code === 0x09) out += '\\t';
    else if (code < 0x20) out += `\\u${code.toString(16).padStart(4, '0')}`;
    else out += s[i]!;
  }
  return out + '"';
}

/** Deterministic canonical JSON matching Rust and Go implementations byte-for-byte. */
export function canonicalJson(value: unknown): string {
  if (value === null || value === undefined) return 'null';
  if (typeof value === 'boolean') return value ? 'true' : 'false';
  if (typeof value === 'number') {
    if (!Number.isFinite(value)) {
      throw new Error('canonical JSON does not allow NaN or Infinity');
    }
    if (Object.is(value, -0) || value === 0) return '0';
    return String(value);
  }
  if (typeof value === 'bigint') return value.toString();
  if (typeof value === 'string') return escapeCanonicalString(value);
  if (value instanceof Date) return escapeCanonicalString(formatUtcMicros(toStoragePrecision(value)));
  if (Array.isArray(value)) {
    return '[' + value.map(item => canonicalJson(item)).join(',') + ']';
  }
  if (typeof value === 'object') {
    const obj = value as Record<string, unknown>;
    const keys = Object.keys(obj)
      .filter(k => obj[k] !== undefined)
      .sort(compareUtf8Bytes);
    return '{' + keys.map(k => `${escapeCanonicalString(k)}:${canonicalJson(obj[k])}`).join(',') + '}';
  }
  throw new Error(`unsupported canonical JSON value type: ${typeof value}`);
}

function bytesToHex(bytes: Uint8Array): string {
  let out = '';
  for (let i = 0; i < bytes.length; i++) {
    out += bytes[i]!.toString(16).padStart(2, '0');
  }
  return out;
}

function hexToBytes(hex: string): Uint8Array | null {
  if (hex.length % 2 !== 0 || !/^[0-9a-fA-F]+$/.test(hex)) return null;
  const out = new Uint8Array(hex.length / 2);
  for (let i = 0; i < out.length; i++) {
    out[i] = parseInt(hex.slice(i * 2, i * 2 + 2), 16);
  }
  return out;
}

function base64UrlEncode(bytes: Uint8Array): string {
  let bin = '';
  for (let i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i]!);
  return btoa(bin).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
}

function base64DecodeAny(input: string): Uint8Array {
  const normalized = input.replace(/-/g, '+').replace(/_/g, '/');
  const padded = normalized + '='.repeat((4 - (normalized.length % 4)) % 4);
  const bin = atob(padded);
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

function decodePem(pem: string): Uint8Array {
  const body = pem
    .split(/\r?\n/)
    .map(l => l.trim())
    .filter(l => l.length > 0 && !l.startsWith('-----'))
    .join('');
  return base64DecodeAny(body);
}

function startsWithBytes(buf: Uint8Array, prefix: Uint8Array): boolean {
  if (buf.length < prefix.length) return false;
  for (let i = 0; i < prefix.length; i++) {
    if (buf[i] !== prefix[i]) return false;
  }
  return true;
}

function encodeI64Be(value: number | bigint): Uint8Array {
  const buf = new Uint8Array(8);
  const view = new DataView(buf.buffer);
  view.setBigInt64(0, typeof value === 'bigint' ? value : BigInt(Math.trunc(value)), false);
  return buf;
}

function updateTlv(sha: Sha256, tag: number, data: Uint8Array): void {
  const hdr = new Uint8Array(5);
  hdr[0] = tag;
  const view = new DataView(hdr.buffer);
  view.setUint32(1, data.length, false);
  sha.update(hdr);
  sha.update(data);
}

/** Compute the deterministic TLV SHA-256 entry hash (64 lowercase hex chars). */
export function computeEntryHash(
  scopeId: string,
  seq: number | bigint,
  prevHash: string,
  createdAtUtcMicros: number | bigint,
  canonicalPayload: string,
): string {
  const sha = new Sha256();
  sha.update(Uint8Array.of(AUDIT_HASH_VERSION));
  updateTlv(sha, 0x01, textEncoder.encode(scopeId));
  updateTlv(sha, 0x02, encodeI64Be(seq));
  updateTlv(sha, 0x03, textEncoder.encode(prevHash));
  updateTlv(sha, 0x04, encodeI64Be(createdAtUtcMicros));
  updateTlv(sha, 0x05, textEncoder.encode(canonicalPayload));
  return bytesToHex(sha.digest());
}

/** Canonicalize payload and compute the TLV SHA-256 entry hash. */
export function computeEntryHashValue(
  scopeId: string,
  seq: number | bigint,
  prevHash: string,
  createdAtUtcMicros: number | bigint,
  payload: unknown,
): string {
  return computeEntryHash(scopeId, seq, prevHash, createdAtUtcMicros, canonicalJson(payload));
}

/** Compute the domain-separated SHA-256 digest of a DecisionReceiptBody. */
export function computeReceiptDigest(body: DecisionReceiptBody): string {
  const canonical = canonicalJson({
    id: body.id,
    scopeId: body.scopeId,
    targetType: body.targetType,
    targetId: body.targetId,
    operation: body.operation,
    outcome: body.outcome,
    ruleSnapshot: body.ruleSnapshot,
    evidenceSnapshot: body.evidenceSnapshot,
    actorId: body.actorId,
    actingForId: body.actingForId ?? null,
    createdAtMicros: body.createdAtMicros,
  });
  const sha = new Sha256();
  sha.update(textEncoder.encode(RECEIPT_DOMAIN_PREFIX));
  sha.update(textEncoder.encode(canonical));
  return bytesToHex(sha.digest());
}

/** Input for minting a signed @versionGraph release decision receipt (D138, #925). */
export interface VersionGraphReleaseReceiptInput {
  readonly id: string;
  readonly scopeId?: string;
  readonly targetType: string;
  readonly rootId: string;
  readonly releaseTag?: string;
  readonly commitHash: string;
  readonly parentCommitHash?: string;
  readonly outcome?: 'accepted' | 'refused';
  readonly actorId: string;
  readonly actingForId?: string | null;
  readonly ruleSnapshot?: unknown;
  readonly evidenceSnapshot?: unknown;
  readonly createdAt?: Date;
}

/** Build a canonical DecisionReceiptBody for a @versionGraph release operation (#925). */
export function buildVersionGraphReleaseReceipt(input: VersionGraphReleaseReceiptInput): DecisionReceiptBody {
  return {
    id: input.id,
    scopeId: input.scopeId || GLOBAL_SCOPE_ID,
    targetType: input.targetType,
    targetId: input.rootId,
    operation: input.releaseTag ? `versionGraph.release:${input.releaseTag}` : 'versionGraph.release',
    outcome: input.outcome ?? 'accepted',
    ruleSnapshot: input.ruleSnapshot ?? {
      kind: 'versionGraph.release',
      releaseTag: input.releaseTag ?? '',
      commitHash: input.commitHash,
      parentCommitHash: input.parentCommitHash ?? '',
    },
    evidenceSnapshot: input.evidenceSnapshot ?? {
      rootId: input.rootId,
      commitHash: input.commitHash,
    },
    actorId: input.actorId,
    actingForId: input.actingForId ?? null,
    createdAtMicros: toStoragePrecision(input.createdAt ?? new Date()),
  };
}

/** Compute the domain-separated SHA-256 digest of a ChainCheckpointBody. */
export function computeCheckpointDigest(body: ChainCheckpointBody): string {
  const canonical = canonicalJson({
    table: body.table,
    scopeId: body.scopeId,
    headSeq: body.headSeq,
    headHash: body.headHash,
    entryCount: body.entryCount,
    exportedAtMicros: body.exportedAtMicros,
  });
  const sha = new Sha256();
  sha.update(textEncoder.encode(CHECKPOINT_DOMAIN_PREFIX));
  sha.update(textEncoder.encode(canonical));
  return bytesToHex(sha.digest());
}

/** Compute the RFC 7638 JWK thumbprint keyId for a 32-byte raw Ed25519 public key. */
export function ed25519KeyId(publicKeyBytes: Uint8Array): string {
  if (publicKeyBytes.length !== 32) {
    throw new Error(`expected 32-byte Ed25519 public key, got ${publicKeyBytes.length}`);
  }
  const x = base64UrlEncode(publicKeyBytes);
  const jwk = `{"crv":"Ed25519","kty":"OKP","x":"${x}"}`;
  const digest = new Sha256().update(textEncoder.encode(jwk)).digest();
  return base64UrlEncode(digest);
}

/** Verify a sequence of ChainEntry rows, throwing AuditTamperError pinpointing exact (scopeId, seq). */
export function verifyChain(
  entries: readonly ChainEntry[],
  opts: VerifyChainOptions = {},
): ChainVerificationResult {
  const startSeq = opts.startSeq ?? 1;
  const anchorPrev = opts.anchorPrevHash ?? GENESIS_HASH;
  if (entries.length === 0) {
    return {
      scopeId: opts.expectedScopeId ?? GLOBAL_SCOPE_ID,
      entryCount: 0,
      headSeq: 0,
      headHash: anchorPrev,
    };
  }
  const scopeId = opts.expectedScopeId ?? entries[0]!.scopeId;
  let expectedSeq = startSeq;
  let expectedPrev = anchorPrev;
  let headSeq = 0;
  let headHash = anchorPrev;

  for (const entry of entries) {
    if (entry.scopeId !== scopeId) {
      throw new AuditTamperError('scope_mismatch', entry.scopeId, entry.seq, scopeId, entry.scopeId);
    }
    if (entry.seq !== expectedSeq) {
      throw new AuditTamperError(
        'sequence_mismatch',
        scopeId,
        entry.seq,
        String(expectedSeq),
        String(entry.seq),
      );
    }
    if (entry.prevHash !== expectedPrev) {
      throw new AuditTamperError('prev_hash_mismatch', scopeId, entry.seq, expectedPrev, entry.prevHash);
    }
    const recomputed = computeEntryHashValue(
      entry.scopeId,
      entry.seq,
      entry.prevHash,
      entry.createdAtMicros,
      entry.payload,
    );
    if (entry.entryHash !== recomputed) {
      throw new AuditTamperError('entry_hash_mismatch', scopeId, entry.seq, recomputed, entry.entryHash);
    }
    headSeq = entry.seq;
    headHash = entry.entryHash;
    expectedPrev = entry.entryHash;
    expectedSeq += 1;
  }

  return {
    scopeId,
    entryCount: entries.length,
    headSeq,
    headHash,
  };
}

function pkcs8FromSeed(seed: Uint8Array): Uint8Array<ArrayBuffer> {
  const buf = new ArrayBuffer(ED25519_PKCS8_PREFIX.length + 32);
  const out = new Uint8Array(buf);
  out.set(ED25519_PKCS8_PREFIX, 0);
  out.set(seed, ED25519_PKCS8_PREFIX.length);
  return out;
}

function spkiFromPublicBytes(pub: Uint8Array): Uint8Array<ArrayBuffer> {
  const buf = new ArrayBuffer(ED25519_SPKI_PREFIX.length + 32);
  const out = new Uint8Array(buf);
  out.set(ED25519_SPKI_PREFIX, 0);
  out.set(pub, ED25519_SPKI_PREFIX.length);
  return out;
}

/** Parse an Ed25519 public key from SPKI PEM, 64-char hex, or 32-byte base64/base64url. */
export function parseEd25519PublicKey(input: string): Uint8Array {
  const trimmed = input.trim();
  if (trimmed.includes('-----BEGIN')) {
    const der = decodePem(trimmed);
    if (der.length === ED25519_SPKI_PREFIX.length + 32 && startsWithBytes(der, ED25519_SPKI_PREFIX)) {
      return der.slice(ED25519_SPKI_PREFIX.length);
    }
    throw new Error('not an Ed25519 SubjectPublicKeyInfo PEM');
  }
  const hex = hexToBytes(trimmed);
  if (hex && hex.length === 32) return hex;
  const b64 = base64DecodeAny(trimmed);
  if (b64.length === 32) return b64;
  if (b64.length === ED25519_SPKI_PREFIX.length + 32 && startsWithBytes(b64, ED25519_SPKI_PREFIX)) {
    return b64.slice(ED25519_SPKI_PREFIX.length);
  }
  throw new Error('expected Ed25519 SPKI PEM, 64-char hex, or 32-byte base64 public key');
}

function parsePrivateKeyPkcs8(input: string): Uint8Array<ArrayBuffer> {
  const trimmed = input.trim();
  if (trimmed.includes('-----BEGIN')) {
    const der = decodePem(trimmed);
    if (der.length === ED25519_PKCS8_PREFIX.length + 32 && startsWithBytes(der, ED25519_PKCS8_PREFIX)) {
      return pkcs8FromSeed(der.slice(ED25519_PKCS8_PREFIX.length));
    }
    const copy = new Uint8Array(new ArrayBuffer(der.length));
    copy.set(der);
    return copy;
  }
  const hex = hexToBytes(trimmed);
  if (hex && hex.length === 32) return pkcs8FromSeed(hex);
  const b64 = base64DecodeAny(trimmed);
  if (b64.length === 32) return pkcs8FromSeed(b64);
  if (b64.length === ED25519_PKCS8_PREFIX.length + 32 && startsWithBytes(b64, ED25519_PKCS8_PREFIX)) {
    return pkcs8FromSeed(b64.slice(ED25519_PKCS8_PREFIX.length));
  }
  throw new Error('expected Ed25519 PKCS#8 PEM, 64-char hex seed, or 32-byte base64 seed');
}

/** Ed25519 signer using WebCrypto (works in Bun, Node 24, and Cloudflare Workers). */
export class AuditSigner {
  private readonly privateKey: CryptoKey;
  readonly publicKeyBytes: Uint8Array;
  readonly keyId: string;

  private constructor(privateKey: CryptoKey, publicKeyBytes: Uint8Array, keyId: string) {
    this.privateKey = privateKey;
    this.publicKeyBytes = publicKeyBytes;
    this.keyId = keyId;
  }

  static async parse(input: string, keyIdOverride?: string): Promise<AuditSigner> {
    const pkcs8 = parsePrivateKeyPkcs8(input);
    const privateKey = await crypto.subtle.importKey('pkcs8', pkcs8, { name: 'Ed25519' }, true, ['sign']);
    const jwk = (await crypto.subtle.exportKey('jwk', privateKey)) as { x?: string };
    if (!jwk.x) throw new Error('failed to derive Ed25519 public key from private key');
    const pubBytes = base64DecodeAny(jwk.x);
    const keyId = keyIdOverride ?? ed25519KeyId(pubBytes);
    return new AuditSigner(privateKey, pubBytes, keyId);
  }

  async signDigest(hexDigest: string): Promise<string> {
    const data = textEncoder.encode(hexDigest);
    const sig = await crypto.subtle.sign({ name: 'Ed25519' }, this.privateKey, data);
    return base64UrlEncode(new Uint8Array(sig));
  }

  async signReceipt(body: DecisionReceiptBody): Promise<DecisionReceipt> {
    const receiptDigest = computeReceiptDigest(body);
    const signature = await this.signDigest(receiptDigest);
    return {
      kind: 'decisionReceipt',
      ...body,
      receiptDigest,
      signature,
      keyId: this.keyId,
    };
  }

  async signCheckpoint(body: ChainCheckpointBody): Promise<SignedChainCheckpoint> {
    const checkpointDigest = computeCheckpointDigest(body);
    const signature = await this.signDigest(checkpointDigest);
    return {
      ...body,
      checkpointDigest,
      signature,
      keyId: this.keyId,
    };
  }
}

/** Verify an unpadded base64url Ed25519 signature over a hex digest. */
export async function verifyDigestSignature(
  publicKeyBytes: Uint8Array,
  hexDigest: string,
  signatureB64: string,
): Promise<boolean> {
  const spki = spkiFromPublicBytes(publicKeyBytes);
  const key = await crypto.subtle.importKey('spki', spki, { name: 'Ed25519' }, false, ['verify']);
  const sigRaw = base64DecodeAny(signatureB64.trim());
  const sig = new Uint8Array(new ArrayBuffer(sigRaw.length));
  sig.set(sigRaw);
  const data = textEncoder.encode(hexDigest);
  return crypto.subtle.verify({ name: 'Ed25519' }, key, sig, data);
}

/** Verify a DecisionReceipt's canonical digest and optional Ed25519 signature. */
export async function verifyReceipt(
  receipt: DecisionReceipt,
  publicKeys: readonly Uint8Array[] = [],
): Promise<void> {
  const expected = computeReceiptDigest(receipt);
  if (receipt.receiptDigest !== expected) {
    throw new Error(`receipt digest mismatch (expected ${expected}, got ${receipt.receiptDigest})`);
  }
  if (publicKeys.length > 0) {
    if (!receipt.signature) {
      throw new Error('missing Ed25519 signature on decision receipt');
    }
    const ok = await verifyWithKeySet(publicKeys, receipt.keyId, receipt.receiptDigest, receipt.signature);
    if (!ok) {
      throw new Error(`invalid Ed25519 signature on decision receipt (keyId=${receipt.keyId ?? ''})`);
    }
  }
}

/** Verify a ChainExportBundle's hash chain, checkpoint digest, and optional Ed25519 signature. */
export async function verifyExport(
  bundle: ChainExportBundle,
  publicKeys: readonly Uint8Array[] = [],
): Promise<ChainVerificationResult> {
  const startSeq = bundle.entries.length > 0 ? bundle.entries[0]!.seq : 1;
  const verified = verifyChain(bundle.entries, {
    expectedScopeId: bundle.scopeId,
    startSeq,
    anchorPrevHash: bundle.anchorPrevHash,
  });
  const cp = bundle.checkpoint;
  if (cp.table !== bundle.table) {
    throw new Error(`checkpoint table mismatch (${cp.table} != ${bundle.table})`);
  }
  if (cp.scopeId !== bundle.scopeId) {
    throw new Error(`checkpoint scopeId mismatch (${cp.scopeId} != ${bundle.scopeId})`);
  }
  if (cp.entryCount !== verified.entryCount) {
    throw new Error(`checkpoint entryCount mismatch (${cp.entryCount} != ${verified.entryCount})`);
  }
  if (cp.headSeq !== verified.headSeq || cp.headHash !== verified.headHash) {
    throw new Error(
      `checkpoint head mismatch (checkpoint seq=${cp.headSeq} hash=${cp.headHash}, chain seq=${verified.headSeq} hash=${verified.headHash})`,
    );
  }
  const expectedDigest = computeCheckpointDigest(cp);
  if (cp.checkpointDigest !== expectedDigest) {
    throw new Error(`checkpoint digest mismatch (expected ${expectedDigest}, got ${cp.checkpointDigest})`);
  }
  if (publicKeys.length > 0) {
    if (!cp.signature) {
      throw new Error('missing Ed25519 signature on chain export checkpoint');
    }
    const ok = await verifyWithKeySet(publicKeys, cp.keyId, cp.checkpointDigest, cp.signature);
    if (!ok) {
      throw new Error(`invalid Ed25519 signature on chain export checkpoint (keyId=${cp.keyId ?? ''})`);
    }
  }
  return verified;
}

async function verifyWithKeySet(
  publicKeys: readonly Uint8Array[],
  keyId: string | undefined,
  digest: string,
  sig: string,
): Promise<boolean> {
  if (keyId) {
    const matched = publicKeys.find(pk => ed25519KeyId(pk) === keyId);
    if (matched) {
      return verifyDigestSignature(matched, digest, sig);
    }
  }
  for (const pk of publicKeys) {
    if (await verifyDigestSignature(pk, digest, sig)) return true;
  }
  return false;
}
