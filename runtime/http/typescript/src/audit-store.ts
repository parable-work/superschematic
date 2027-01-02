/*
Database-backed append, verifyChain, exportChain, and decision receipt
persistence for @auditChain tables over Postgres and SQLite (#925).

Uses SqlDatabase/SqlExecutor abstractions with zero node: imports so
Cloudflare Workers, Bun, and Node.js run identically.
*/

import { quoteIdentifier as quoteIdent, sqlFor } from './sql-text.js';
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
 * Build a link on the transaction that will insert it. The ORM supplies
 * its generated SQL table name (already quoted), and compares any kind
 * of scope column as text. The direct store binds the column's own type.
 */
export async function nextAuditEntry(
  tx: AuditSqlExecutor,
  spec: Pick<AuditChainTableSpec, 'table' | 'scopeColumn' | 'dialect'> & { readonly ormTable?: string },
  scopeId: string,
  payload: unknown,
  now?: Date,
) {
  const postgres = spec.dialect === 'postgres';
  if (postgres) {
    await tx.query('SELECT pg_advisory_xact_lock(hashtextextended($1, 0))', [`${spec.table}:${scopeId}`]);
  }
  const table = spec.ormTable ?? quoteIdent(spec.table);
  const cast = postgres && spec.ormTable !== undefined ? '::text' : '';
  const parameter = !postgres && spec.ormTable !== undefined ? '?1' : sqlFor(spec.dialect).positional(1);
  const where = spec.scopeColumn ? ` WHERE ${quoteIdent(spec.scopeColumn)}${cast} = ${parameter}` : '';
  const result = await tx.query(`SELECT "seq", "entry_hash" FROM ${table}${where} ORDER BY "seq" DESC LIMIT 1`, spec.scopeColumn ? [scopeId] : []);
  const head = result.rows[0];
  const seq = head ? Number(head.seq) + 1 : 1;
  const prevHash = head ? String(head.entry_hash).trim() : GENESIS_HASH;
  const createdAtMicros = toStoragePrecision(now ?? new Date());
  const canonicalPayload = canonicalJson(payload);
  const entryHash = computeEntryHash(scopeId, seq, prevHash, createdAtMicros, canonicalPayload);
  return { seq, prevHash, entryHash, createdAtMicros, canonicalPayload };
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
  const scopeId = scopeIdInput || GLOBAL_SCOPE_ID;
  const tableQ = quoteIdent(spec.table);
  const placeholder = sqlFor(spec.dialect).positional;
  const { seq, prevHash, entryHash, createdAtMicros, canonicalPayload } = await nextAuditEntry(tx, spec, scopeId, buildPayloadValue(spec, values), now);
  const id = typeof values.id === 'string' && values.id.length > 0 ? values.id : crypto.randomUUID();
  const cols: string[] = ['"id"'];
  const placeholders: string[] = [placeholder(1)];
  const args: unknown[] = [id];
  let idx = 2;

  if (spec.scopeColumn) {
    cols.push(quoteIdent(spec.scopeColumn));
    placeholders.push(placeholder(idx++));
    args.push(scopeId);
  }
  for (const col of spec.extraColumns ?? []) {
    if (col.column === 'id' || col.column === spec.scopeColumn) continue;
    cols.push(quoteIdent(col.column));
    placeholders.push(placeholder(idx++));
    const v = values[col.field] ?? null;
    args.push(col.isJson ? JSON.stringify(v) : v);
  }
  if (spec.payloadColumn) {
    cols.push(quoteIdent(spec.payloadColumn));
    placeholders.push(placeholder(idx++));
    args.push(canonicalPayload);
  }
  cols.push('"seq"', '"prev_hash"', '"entry_hash"', '"created_at"');
  placeholders.push(
    placeholder(idx++),
    placeholder(idx++),
    placeholder(idx++),
    placeholder(idx++),
  );
  args.push(seq, prevHash, entryHash, formatUtcMicros(createdAtMicros));

  await tx.query(`INSERT INTO ${tableQ} (${cols.join(', ')}) VALUES (${placeholders.join(', ')})`, args);
  return { id, scopeId, seq, prevHash, entryHash, createdAtMicros };
}

/** Normalize SQL and decoded repository values to the same audit wire format. */
export function storedAuditEntry(scopeId: string, seq: unknown, prevHash: unknown, entryHash: unknown, createdAt: unknown, payload: unknown): ChainEntry {
  return {
    scopeId,
    seq: Number(seq),
    prevHash: String(prevHash).trim(),
    entryHash: String(entryHash).trim(),
    createdAtMicros: createdAt instanceof Date ? toStoragePrecision(createdAt) : parseUtcMicros(String(createdAt)),
    payload,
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
  const placeholder = sqlFor(spec.dialect).positional;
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
        `SELECT ${cols.join(', ')} FROM ${tableQ} WHERE ${quoteIdent(spec.scopeColumn)} = ${placeholder(1)} ORDER BY "seq" ASC`,
        [scopeId],
      )
    : await exec.query(`SELECT ${cols.join(', ')} FROM ${tableQ} ORDER BY "seq" ASC`);

  return res.rows.map(row => {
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
    return storedAuditEntry(rowScope, row.seq, row.prev_hash, row.entry_hash, row.created_at, payload);
  });
}

type ReadEntries = (scopeId: string) => Promise<ChainEntry[]>;

/** Keep reads scoped by their owner: direct SQL or a caller-bound ORM repository. */
export async function verifyStoredChain(read: ReadEntries, scope: string | undefined, opts: VerifyChainOptions): Promise<ChainVerificationResult> {
  const scopeId = scope || GLOBAL_SCOPE_ID;
  return verifyChain(await read(scopeId), { ...opts, expectedScopeId: opts.expectedScopeId ?? scopeId });
}

/** Verify the stored audit chain for scopeId, throwing AuditTamperError on any mismatch. */
export async function verifyAuditChain(
  exec: AuditSqlExecutor,
  spec: AuditChainTableSpec,
  scopeId?: string,
  opts: VerifyChainOptions = {},
): Promise<ChainVerificationResult> {
  return verifyStoredChain(scope => readAuditChainEntries(exec, spec, scope), scopeId, opts);
}

/** Verify and export a scope's audit chain as a signed offline-verifiable JSON bundle. */
export async function exportAuditChain(
  exec: AuditSqlExecutor,
  spec: AuditChainTableSpec,
  scopeId?: string,
  opts: { signer?: AuditSigner; now?: Date } = {},
): Promise<ChainExportBundle> {
  return exportStoredChain(spec.table, scope => readAuditChainEntries(exec, spec, scope), scopeId, opts);
}

export async function exportStoredChain(
  table: string,
  read: ReadEntries,
  scope: string | undefined,
  opts: { signer?: AuditSigner; now?: Date },
): Promise<ChainExportBundle> {
  const scopeId = scope || GLOBAL_SCOPE_ID;
  const entries = await read(scopeId);
  const verified = verifyChain(entries, { expectedScopeId: scopeId });
  const exportedAtMicros = toStoragePrecision(opts.now ?? new Date());
  const cpBody = {
    table,
    scopeId,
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
    table,
    scopeId,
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

  const p = sqlFor(dialect).positional;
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
