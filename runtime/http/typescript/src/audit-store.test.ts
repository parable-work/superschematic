import { describe, expect, test } from 'bun:test';
import { Database } from 'bun:sqlite';
import { Pool } from 'pg';
import {
  AuditSigner,
  AuditTamperError,
  appendAuditChainEntry,
  buildVersionGraphReleaseReceipt,
  exportAuditChain,
  persistDecisionReceipt,
  verifyAuditChain,
  verifyExport,
  verifyReceipt,
  type AuditChainTableSpec,
  type AuditSqlExecutor,
} from './index';

function sqliteExecutor(db: Database): AuditSqlExecutor {
  return {
    async query(sql: string, params: readonly unknown[] = []) {
      const stmt = db.query(sql);
      const trimmed = sql.trimStart().toUpperCase();
      if (trimmed.startsWith('SELECT') || trimmed.includes('RETURNING')) {
        const rows = stmt.all(...(params as [])) as Record<string, unknown>[];
        return { rows };
      }
      stmt.run(...(params as []));
      return { rows: [] };
    },
  };
}

describe('audit store (SQLite & Postgres, #925)', () => {
  test('SQLite immutability triggers, chained appends, signed export, tamper detection, and receipts', async () => {
    const db = new Database(':memory:');
    db.exec(`
      CREATE TABLE "audit_event" (
        "id" TEXT PRIMARY KEY,
        "tenant_id" TEXT NOT NULL,
        "payload" TEXT NOT NULL,
        "seq" INTEGER NOT NULL,
        "prev_hash" TEXT NOT NULL,
        "entry_hash" TEXT NOT NULL,
        "created_at" TEXT NOT NULL
      );
      CREATE UNIQUE INDEX "idx_audit_event_scope_seq" ON "audit_event" ("tenant_id", "seq");
      CREATE TRIGGER "audit_event_audit_chain_immutable_update"
      BEFORE UPDATE ON "audit_event"
      BEGIN
        SELECT RAISE(ABORT, 'audit_chain_immutable: audit_event is append-only');
      END;
      CREATE TRIGGER "audit_event_audit_chain_immutable_delete"
      BEFORE DELETE ON "audit_event"
      BEGIN
        SELECT RAISE(ABORT, 'audit_chain_immutable: audit_event is append-only');
      END;

      CREATE TABLE "decision_receipt" (
        "id" TEXT PRIMARY KEY,
        "scope_id" TEXT NOT NULL,
        "target_type" TEXT NOT NULL,
        "target_id" TEXT NOT NULL,
        "operation" TEXT NOT NULL,
        "outcome" TEXT NOT NULL,
        "rule_snapshot" TEXT NOT NULL,
        "evidence_snapshot" TEXT NOT NULL,
        "actor_id" TEXT NOT NULL,
        "acting_for_id" TEXT,
        "receipt_digest" TEXT NOT NULL,
        "signature" TEXT,
        "key_id" TEXT,
        "created_at" TEXT NOT NULL
      );
      CREATE TRIGGER "decision_receipt_audit_chain_immutable_update"
      BEFORE UPDATE ON "decision_receipt"
      BEGIN
        SELECT RAISE(ABORT, 'audit_chain_immutable: decision_receipt is append-only');
      END;
      CREATE TRIGGER "decision_receipt_audit_chain_immutable_delete"
      BEFORE DELETE ON "decision_receipt"
      BEGIN
        SELECT RAISE(ABORT, 'audit_chain_immutable: decision_receipt is append-only');
      END;
    `);

    const exec = sqliteExecutor(db);
    const spec: AuditChainTableSpec = {
      table: 'audit_event',
      scopeColumn: 'tenant_id',
      payloadColumn: 'payload',
      dialect: 'sqlite',
    };

    const signer = await AuditSigner.parse('51'.repeat(32));

    for (let i = 1; i <= 3; i++) {
      const r = await appendAuditChainEntry(exec, spec, 'tenant-a', { payload: { action: `a-${i}`, n: i } });
      expect(r.seq).toBe(i);
    }
    for (let i = 1; i <= 2; i++) {
      const r = await appendAuditChainEntry(exec, spec, 'tenant-b', { payload: { action: `b-${i}`, n: i } });
      expect(r.seq).toBe(i);
    }

    const vA = await verifyAuditChain(exec, spec, 'tenant-a');
    expect(vA.entryCount).toBe(3);
    expect(vA.headSeq).toBe(3);

    const bundle = await exportAuditChain(exec, spec, 'tenant-a', { signer });
    const verified = await verifyExport(bundle, [signer.publicKeyBytes]);
    expect(verified.entryCount).toBe(3);
    expect(verified.headHash).toBe(vA.headHash);

    // Direct UPDATE and DELETE must be rejected by SQLite immutability triggers.
    expect(() => db.exec(`UPDATE "audit_event" SET "payload" = '{"hacked":true}' WHERE "seq" = 2`)).toThrow(
      /audit_chain_immutable/,
    );
    expect(() => db.exec(`DELETE FROM "audit_event" WHERE "seq" = 2`)).toThrow(/audit_chain_immutable/);

    // Out-of-band tamper (bypassing trigger as DBA) must be pinpointed to (tenant-a, seq=2).
    db.exec(`DROP TRIGGER "audit_event_audit_chain_immutable_update"`);
    db.exec(`UPDATE "audit_event" SET "payload" = '{"action":"tampered"}' WHERE "tenant_id" = 'tenant-a' AND "seq" = 2`);
    let caught: unknown;
    try {
      await verifyAuditChain(exec, spec, 'tenant-a');
    } catch (err) {
      caught = err;
    }
    expect(caught).toBeInstanceOf(AuditTamperError);
    expect((caught as AuditTamperError).scopeId).toBe('tenant-a');
    expect((caught as AuditTamperError).seq).toBe(2);

    // Persist and verify a signed @versionGraph release decision receipt.
    const body = buildVersionGraphReleaseReceipt({
      id: 'rcpt-vg-1',
      scopeId: 'tenant-a',
      targetType: 'PolicyGraph',
      rootId: 'root-1',
      releaseTag: 'v2.0.0',
      commitHash: 'abc123def456',
      parentCommitHash: '000111222333',
      actorId: 'user-release-mgr',
    });
    const saved = await persistDecisionReceipt(exec, 'sqlite', 'decision_receipt', body, signer);
    await verifyReceipt(saved, [signer.publicKeyBytes]);
    expect(() => db.exec(`UPDATE "decision_receipt" SET "outcome" = 'refused'`)).toThrow(/audit_chain_immutable/);
    db.close();
  });

  const pgUrl = process.env.SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL;
  test.skipIf(!pgUrl)('Postgres concurrent appends across two scopes produce linear collision-free chains', async () => {
    const pool = new Pool({ connectionString: pgUrl });
    const table = `audit_ts_${Date.now()}`;
    try {
      await pool.query(`
        CREATE TABLE "${table}" (
          "id" UUID PRIMARY KEY,
          "tenant_id" UUID NOT NULL,
          "payload" JSONB NOT NULL,
          "seq" BIGINT NOT NULL,
          "prev_hash" CHAR(64) NOT NULL,
          "entry_hash" CHAR(64) NOT NULL,
          "created_at" TIMESTAMPTZ NOT NULL DEFAULT statement_timestamp()
        );
        CREATE UNIQUE INDEX "idx_${table}_scope_seq" ON "${table}" ("tenant_id", "seq");
      `);
      const spec: AuditChainTableSpec = {
        table,
        scopeColumn: 'tenant_id',
        payloadColumn: 'payload',
        dialect: 'postgres',
      };
      const scopeA = '11111111-1111-4111-8111-111111111111';
      const scopeB = '22222222-2222-4222-8222-222222222222';
      const writersPerScope = 8;

      const jobs: Promise<void>[] = [];
      for (const scope of [scopeA, scopeB]) {
        for (let i = 0; i < writersPerScope; i++) {
          jobs.push(
            (async () => {
              const client = await pool.connect();
              try {
                await client.query('BEGIN');
                await appendAuditChainEntry(client, spec, scope, { payload: { worker: i, scope } });
                await client.query('COMMIT');
              } catch (err) {
                await client.query('ROLLBACK');
                throw err;
              } finally {
                client.release();
              }
            })(),
          );
        }
      }
      await Promise.all(jobs);

      const signer = await AuditSigner.parse('52'.repeat(32));
      for (const scope of [scopeA, scopeB]) {
        const res = await verifyAuditChain(pool, spec, scope);
        expect(res.entryCount).toBe(writersPerScope);
        expect(res.headSeq).toBe(writersPerScope);
        const exp = await exportAuditChain(pool, spec, scope, { signer });
        const verified = await verifyExport(exp, [signer.publicKeyBytes]);
        expect(verified.headHash).toBe(res.headHash);
      }
    } finally {
      await pool.query(`DROP TABLE IF EXISTS "${table}"`);
      await pool.end();
    }
  });
});
