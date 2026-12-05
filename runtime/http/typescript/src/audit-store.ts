/*
Database-backed append, verifyChain, exportChain, and decision receipt
persistence for @auditChain tables over Postgres and SQLite (#925).

Uses SqlDatabase/SqlExecutor abstractions with zero node: imports so
Cloudflare Workers, Bun, and Node.js run identically.
*/

import {
  AUDIT_HASH_VERSION,
  AuditSigner,
  GENESIS_HASH,
  GLOBAL_SCOPE_ID,
  canonicalJson,
  computeCheckpointDigest,
  computeEntryHash,
  computeReceiptDigest,
  formatUtcMicros,
  parseUtcMicros,
  toStoragePrecision,
  verifyChain,
  type ChainEntry,
  type ChainExportBundle,
  type ChainVerificationResult,
  type DecisionReceipt,
  type DecisionReceiptBody,
  type SignedChainCheckpoint,
  type VerifyChainOptions,
} from './audit.js';

/** Minimal SQL query interface matching pg Pool/PoolClient and SqlDatabase. */
export interface AuditSqlExecutor {
  query(sql: string, params?: readonly unknown[]): Promise<{ rows: readonly Record<string, unknown>[] }>;
}

/** Dialect supported by audit store operations. */
export type AuditSqlDialect = 'postgres' | 'sqlite';

/** Column binding for tables storing domain columns directly. */
export interface AuditColumnBinding {
  readonly column: string;
  readonly field: string;
  readonly isJson?: boolean;
}

/** Descriptor for an @auditChain or chained @accessLog table. */
export interface AuditChainTableSpec {
  readonly table: string;
  readonly scopeColumn?: string;
  readonly payloadColumn?: string;
  readonly extraColumns?: readonly AuditColumnBinding[];
  readonly dialect: AuditSqlDialect;
}

/** Result of appending a row into an audit chain. */
export interface AppendAuditResult {
  readonly id: string;
  readonly scopeId: string;
  readonly seq: number;
  readonly prevHash: string;
  readonly entryHash: string;
  readonly createdAtMicros: number;
}

function quoteIdent(ident: string): string {
  return `"${ident.replaceAll('"', '""')}"`;
}

function placeholder(dialect: AuditSqlDialect, idx: number): string {
  return dialect === 'postgres' ? `$${idx}` : '?';
}

function buildPayloadValue(spec: AuditChainTableSpec, values: Record<string, unknown>): unknown {
  if (spec.payloadColumn) {
    if ('payload' in values) return values.payload;
    if (spec.payloadColumn in values) return values[spec.payloadColumn];
    return {};
  }
  const obj: Record<string, unknown> = {};
  for (const col of spec.extraColumns ?? []) {
    if (col.column === 'id' || col.column === spec.scopeColumn) continue;
    obj[col.field] = values[col.field] ?? null;
  }
  return obj;
}

/**
 * Append one hash-chained row inside an active transaction executor.
 *
 * On Postgres, acquires `pg_advisory_xact_lock(hashtextextended(<table>:<scope>, 0))`
 * so concurrent writers to the same scope serialize cleanly with zero sequence
 * collisions while writers to different scopes never block one another.
 */
export async function appendAuditChainEntry(
  tx: AuditSqlExecutor,
  spec: AuditChainTableSpec,
  scopeIdInput: string | undefined,
  values: Record<string, unknown>,
  now: Date = new Date(),
): Promise<AppendAuditResult> {
  const scopeId = scopeIdInput && scopeIdInput.length > 0 ? scopeIdInput : GLOBAL_SCOPE_ID;
  const tableQ = quoteIdent(spec.table);

  if (spec.dialect === 'postgres') {
    await tx.query('SELECT pg_advisory_xact_lock(hashtextextended($1, 0))', [`${spec.table}:${scopeId}`]);
  }

  let prevSeq = 0;
  let prevHash = GENESIS_HASH;
  if (spec.scopeColumn) {
    const res = await tx.query(
      `SELECT "seq", "entry_hash" FROM ${tableQ} WHERE ${quoteIdent(spec.scopeColumn)} = ${placeholder(spec.dialect, 1)} ORDER BY "seq" DESC LIMIT 1`,
      [scopeId],
    );
    const head = res.rows[0];
    if (head) {
      prevSeq = Number(head.seq);
      prevHash = String(head.entry_hash).trim();
    }
  } else {
    const res = await tx.query(`SELECT "seq", "entry_hash" FROM ${tableQ} ORDER BY "seq" DESC LIMIT 1`);
    const head = res.rows[0];
    if (head) {
      prevSeq = Number(head.seq);
      prevHash = String(head.entry_hash).trim();
    }
  }

  const nextSeq = prevSeq + 1;
  const micros = toStoragePrecision(now);
  const tsStr = formatUtcMicros(micros);
  const canonicalPayload = canonicalJson(buildPayloadValue(spec, values));
  const entryHash = computeEntryHash(scopeId, nextSeq, prevHash, micros, canonicalPayload);

  const id = typeof values.id === 'string' && values.id.length > 0 ? values.id : crypto.randomUUID();
  const cols: string[] = ['"id"'];
  const placeholders: string[] = [placeholder(spec.dialect, 1)];
  const args: unknown[] = [id];
  let idx = 2;

  if (spec.scopeColumn) {
    cols.push(quoteIdent(spec.scopeColumn));
    placeholders.push(placeholder(spec.dialect, idx++));
    args.push(scopeId);
  }
  for (const col of spec.extraColumns ?? []) {
    if (col.column === 'id' || col.column === spec.scopeColumn) continue;
    cols.push(quoteIdent(col.column));
    placeholders.push(placeholder(spec.dialect, idx++));
    const v = values[col.field] ?? null;
    args.push(col.isJson ? JSON.stringify(v) : v);
  }
  if (spec.payloadColumn) {
    cols.push(quoteIdent(spec.payloadColumn));
    placeholders.push(placeholder(spec.dialect, idx++));
    args.push(canonicalPayload);
  }
  cols.push('"seq"', '"prev_hash"', '"entry_hash"', '"created_at"');
  placeholders.push(
    placeholder(spec.dialect, idx++),
    placeholder(spec.dialect, idx++),
    placeholder(spec.dialect, idx++),
    placeholder(spec.dialect, idx++),
  );
  args.push(nextSeq, prevHash, entryHash, tsStr);

  await tx.query(`INSERT INTO ${tableQ} (${cols.join(', ')}) VALUES (${placeholders.join(', ')})`, args);
  return {
    id,
    scopeId,
    seq: nextSeq,
    prevHash,
    entryHash,
    createdAtMicros: micros,
  };
}

/** Read all entries for a scope in sequence order. */
export async function readAuditChainEntries(
  exec: AuditSqlExecutor,
  spec: AuditChainTableSpec,
  scopeIdInput?: string,
): Promise<ChainEntry[]> {
  const scopeId = scopeIdInput && scopeIdInput.length > 0 ? scopeIdInput : GLOBAL_SCOPE_ID;
  const tableQ = quoteIdent(spec.table);
  const cols = ['"seq"', '"prev_hash"', '"entry_hash"', '"created_at"'];
  if (spec.scopeColumn) {
    cols.push(spec.dialect === 'postgres' ? `${quoteIdent(spec.scopeColumn)}::text AS "__audit_scope"` : `${quoteIdent(spec.scopeColumn)} AS "__audit_scope"`);
  }
  for (const col of spec.extraColumns ?? []) {
    if (col.column === 'id' || col.column === spec.scopeColumn) continue;
    cols.push(quoteIdent(col.column));
  }
  if (spec.payloadColumn) {
    cols.push(spec.dialect === 'postgres' ? `${quoteIdent(spec.payloadColumn)}::text AS "__audit_payload"` : `${quoteIdent(spec.payloadColumn)} AS "__audit_payload"`);
  }

  const res = spec.scopeColumn
    ? await exec.query(
        `SELECT ${cols.join(', ')} FROM ${tableQ} WHERE ${quoteIdent(spec.scopeColumn)} = ${placeholder(spec.dialect, 1)} ORDER BY "seq" ASC`,
        [scopeId],
      )
    : await exec.query(`SELECT ${cols.join(', ')} FROM ${tableQ} ORDER BY "seq" ASC`);

  return res.rows.map(row => {
    const createdRaw = row.created_at;
    const createdAtMicros =
      createdRaw instanceof Date
        ? toStoragePrecision(createdRaw)
        : parseUtcMicros(String(createdRaw));
    const rowScope = spec.scopeColumn ? String(row.__audit_scope) : GLOBAL_SCOPE_ID;
    let payload: unknown;
    if (spec.payloadColumn) {
      const p = row.__audit_payload;
      payload = typeof p === 'string' ? JSON.parse(p) : p;
    } else {
      const obj: Record<string, unknown> = {};
      for (const col of spec.extraColumns ?? []) {
        if (col.column === 'id' || col.column === spec.scopeColumn) continue;
        const rawVal = row[col.column];
        if (col.isJson && typeof rawVal === 'string') {
          obj[col.field] = JSON.parse(rawVal);
        } else if (rawVal instanceof Date) {
          obj[col.field] = formatUtcMicros(toStoragePrecision(rawVal));
        } else {
          obj[col.field] = rawVal ?? null;
        }
      }
      payload = obj;
    }
    return {
      scopeId: rowScope,
      seq: Number(row.seq),
      prevHash: String(row.prev_hash).trim(),
      entryHash: String(row.entry_hash).trim(),
      createdAtMicros,
      payload,
    };
  });
}

/** Verify the stored audit chain for scopeId, throwing AuditTamperError on any mismatch. */
export async function verifyAuditChain(
  exec: AuditSqlExecutor,
  spec: AuditChainTableSpec,
  scopeId?: string,
  opts: VerifyChainOptions = {},
): Promise<ChainVerificationResult> {
  const effectiveScope = scopeId && scopeId.length > 0 ? scopeId : GLOBAL_SCOPE_ID;
  const entries = await readAuditChainEntries(exec, spec, effectiveScope);
  return verifyChain(entries, {
    ...opts,
    expectedScopeId: opts.expectedScopeId ?? effectiveScope,
  });
}

/** Verify and export a scope's audit chain as a signed offline-verifiable JSON bundle. */
export async function exportAuditChain(
  exec: AuditSqlExecutor,
  spec: AuditChainTableSpec,
  scopeId?: string,
  opts: { signer?: AuditSigner; now?: Date } = {},
): Promise<ChainExportBundle> {
  const effectiveScope = scopeId && scopeId.length > 0 ? scopeId : GLOBAL_SCOPE_ID;
  const entries = await readAuditChainEntries(exec, spec, effectiveScope);
  const verified = verifyChain(entries, { expectedScopeId: effectiveScope });
  const exportedAtMicros = toStoragePrecision(opts.now ?? new Date());
  const cpBody = {
    table: spec.table,
    scopeId: effectiveScope,
    headSeq: verified.headSeq,
    headHash: verified.headHash,
    entryCount: verified.entryCount,
    exportedAtMicros,
  };
  let checkpoint: SignedChainCheckpoint;
  if (opts.signer) {
    checkpoint = await opts.signer.signCheckpoint(cpBody);
  } else {
    checkpoint = {
      ...cpBody,
      checkpointDigest: computeCheckpointDigest(cpBody),
    };
  }
  return {
    kind: 'auditChainExport',
    version: AUDIT_HASH_VERSION,
    table: spec.table,
    scopeId: effectiveScope,
    entries,
    checkpoint,
  };
}

/** Persist a signed decision receipt using the provided SQL executor (tx or independent pool). */
export async function persistDecisionReceipt(
  exec: AuditSqlExecutor,
  dialect: AuditSqlDialect,
  table: string,
  bodyInput: Omit<DecisionReceiptBody, 'id' | 'createdAtMicros'> & {
    readonly id?: string;
    readonly createdAtMicros?: number;
  },
  signer?: AuditSigner,
): Promise<DecisionReceipt> {
  const body: DecisionReceiptBody = {
    ...bodyInput,
    id: bodyInput.id && bodyInput.id.length > 0 ? bodyInput.id : crypto.randomUUID(),
    scopeId: bodyInput.scopeId && bodyInput.scopeId.length > 0 ? bodyInput.scopeId : GLOBAL_SCOPE_ID,
    createdAtMicros: bodyInput.createdAtMicros ?? toStoragePrecision(new Date()),
  };
  const receipt: DecisionReceipt = signer
    ? await signer.signReceipt(body)
    : {
        kind: 'decisionReceipt',
        ...body,
        receiptDigest: computeReceiptDigest(body),
      };

  const p = (i: number) => placeholder(dialect, i);
  const sql = `INSERT INTO ${quoteIdent(table)} ("id", "scope_id", "target_type", "target_id", "operation", "outcome", "rule_snapshot", "evidence_snapshot", "actor_id", "acting_for_id", "receipt_digest", "signature", "key_id", "created_at") VALUES (${p(1)},${p(2)},${p(3)},${p(4)},${p(5)},${p(6)},${p(7)},${p(8)},${p(9)},${p(10)},${p(11)},${p(12)},${p(13)},${p(14)})`;
  await exec.query(sql, [
    receipt.id,
    receipt.scopeId,
    receipt.targetType,
    receipt.targetId,
    receipt.operation,
    receipt.outcome,
    canonicalJson(receipt.ruleSnapshot),
    canonicalJson(receipt.evidenceSnapshot),
    receipt.actorId,
    receipt.actingForId ?? null,
    receipt.receiptDigest,
    receipt.signature ?? null,
    receipt.keyId ?? null,
    formatUtcMicros(receipt.createdAtMicros),
  ]);
  return receipt;
}
