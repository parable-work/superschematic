import { describe, expect, it } from 'bun:test';
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import {
  AuditSigner,
  AuditTamperError,
  GENESIS_HASH,
  canonicalJson,
  computeEntryHash,
  computeEntryHashValue,
  formatUtcMicros,
  parseEd25519PublicKey,
  parseUtcMicros,
  verifyChain,
  verifyExport,
  verifyReceipt,
  type ChainEntry,
  type ChainExportBundle,
  type DecisionReceipt,
} from './audit.js';

describe('audit canonical hashing, chain verification, and signing (#925)', () => {
  it('truncates timestamps to microsecond storage precision', () => {
    const micros = parseUtcMicros('2025-01-01T00:00:00.123456789Z');
    expect(micros).toBe(1_735_689_600_123_456);
    expect(formatUtcMicros(micros)).toBe('2025-01-01T00:00:00.123456Z');
  });

  it('detects payload modification, reordering, middle deletion, and cross-scope lift', () => {
    const scope = 'ws-alpha';
    const t1 = 1_735_689_600_000_000;
    const t2 = 1_735_689_601_000_000;
    const t3 = 1_735_689_602_000_000;
    const p1 = { action: 'create', target: 'doc-1' };
    const p2 = { action: 'approve', target: 'doc-1' };
    const p3 = { action: 'release', target: 'doc-1' };

    const h1 = computeEntryHashValue(scope, 1, GENESIS_HASH, t1, p1);
    const h2 = computeEntryHashValue(scope, 2, h1, t2, p2);
    const h3 = computeEntryHashValue(scope, 3, h2, t3, p3);

    const chain: ChainEntry[] = [
      { scopeId: scope, seq: 1, prevHash: GENESIS_HASH, entryHash: h1, createdAtMicros: t1, payload: p1 },
      { scopeId: scope, seq: 2, prevHash: h1, entryHash: h2, createdAtMicros: t2, payload: p2 },
      { scopeId: scope, seq: 3, prevHash: h2, entryHash: h3, createdAtMicros: t3, payload: p3 },
    ];

    const ok = verifyChain(chain);
    expect(ok).toEqual({ scopeId: scope, entryCount: 3, headSeq: 3, headHash: h3 });

    // 1. Modify payload of seq 2.
    const modified = chain.map((e, i) => (i === 1 ? { ...e, payload: { action: 'tampered', target: 'doc-1' } } : e));
    try {
      verifyChain(modified);
      throw new Error('expected tamper error');
    } catch (err) {
      expect(err).toBeInstanceOf(AuditTamperError);
      const te = err as AuditTamperError;
      expect(te.kind).toBe('entry_hash_mismatch');
      expect(te.scopeId).toBe(scope);
      expect(te.seq).toBe(2);
    }

    // 2. Reorder seq 2 and seq 3.
    const reordered = [chain[0]!, chain[2]!, chain[1]!];
    try {
      verifyChain(reordered);
      throw new Error('expected tamper error');
    } catch (err) {
      const te = err as AuditTamperError;
      expect(te.kind).toBe('sequence_mismatch');
      expect(te.scopeId).toBe(scope);
      expect(te.seq).toBe(3);
    }

    // 3. Delete middle row.
    const deleted = [chain[0]!, chain[2]!];
    try {
      verifyChain(deleted);
      throw new Error('expected tamper error');
    } catch (err) {
      const te = err as AuditTamperError;
      expect(te.kind).toBe('sequence_mismatch');
      expect(te.scopeId).toBe(scope);
      expect(te.seq).toBe(3);
    }

    // 4. Cross-scope lift.
    const lifted = [{ ...chain[0]!, scopeId: 'ws-beta' }];
    try {
      verifyChain(lifted, { expectedScopeId: 'ws-beta' });
      throw new Error('expected tamper error');
    } catch (err) {
      const te = err as AuditTamperError;
      expect(te.kind).toBe('entry_hash_mismatch');
      expect(te.scopeId).toBe('ws-beta');
      expect(te.seq).toBe(1);
    }
  });

  it('matches shared cross-language test vectors byte-for-byte', async () => {
    const vectorsPath = resolve(import.meta.dir, '../../../../testdata/audit_vectors.json');
    const doc = JSON.parse(readFileSync(vectorsPath, 'utf8')) as {
      canonicalJson: { input: unknown; expected: string }[];
      entryHashes: {
        scopeId: string;
        seq: number;
        prevHash: string;
        createdAtMicros: number;
        payload: unknown;
        canonicalPayload: string;
        entryHash: string;
      }[];
      signing: { seedHex: string; keyId: string; publicKeyPem: string };
      receipt: DecisionReceipt;
      exportBundle: ChainExportBundle;
    };

    for (const tc of doc.canonicalJson) {
      expect(canonicalJson(tc.input)).toBe(tc.expected);
    }
    for (const tc of doc.entryHashes) {
      const canon = canonicalJson(tc.payload);
      expect(canon).toBe(tc.canonicalPayload);
      expect(computeEntryHash(tc.scopeId, tc.seq, tc.prevHash, tc.createdAtMicros, canon)).toBe(tc.entryHash);
    }

    const signer = await AuditSigner.parse(doc.signing.seedHex);
    expect(signer.keyId).toBe(doc.signing.keyId);
    const pub = parseEd25519PublicKey(doc.signing.publicKeyPem);
    expect(pub).toEqual(signer.publicKeyBytes);

    await verifyReceipt(doc.receipt, [pub]);
    const verified = await verifyExport(doc.exportBundle, [pub]);
    expect(verified.entryCount).toBe(doc.exportBundle.entries.length);
  });
});
