// Plane 2 — Platform Evolution / Builder Control Plane & MCP Server.
//
// Strictly separated from Plane 1 (Product Instance / Data Plane):
// - Every operation requires an explicit Plane 2 caller (`platform.develop`,
//   `platform.deploy`, or `platform.rollback`). Plane 1 principals, external
//   parties, and bare wildcard `*` roles are refused with 403.
// - Production promotion (`platform.deploy`) and 1-tap rollback
//   (`platform.rollback`) require a human admin (`kind === 'user'`) and execute
//   out-of-sandbox callbacks so Production deploy secrets never enter a Builder
//   sandbox container.
// - Deploy approvals emit strictly schema-validated declarative AgentAction
//   specs (`diff_preview` + `approval`) cryptographically pinned to
//   `(branch, commitSha, migrationHash, targetEnvironment)`.
//
// Zero node:* imports — safe for Cloudflare Workers (workerd), Bun, and Node.
import {
  DEFAULT_ACTION_TTL_SECONDS,
  validateActionSpec,
  type ActionStore,
  type AgentAction,
  type AgentActionSpec,
  type DiffPreviewCheck,
} from './agent-actions.js';
import type { Principal } from './auth.js';
import { serveMcp, type McpCallOutcome, type McpTool, type McpToolSet } from './mcp.js';
import { canonicalJson } from './mcpconfirm.js';
import {
  AGENT_PLANES,
  BUILDER_BLOCKED_PROD_SECRET_PATTERNS,
  PLATFORM_PERMISSIONS,
  PLATFORM_TOOL_PREFIXES,
  PlaneEscalationError,
  hasExplicitPlatformPermission,
  isBlockedBuilderSecretName,
  isPlatformPermission,
  isPlatformToolName,
  requirePlane2Caller,
  stripBuilderProdSecrets,
  stripPlatformPermissions,
  type AgentPlane,
  type PlatformPermission,
} from './planes.js';

export {
  AGENT_PLANES,
  BUILDER_BLOCKED_PROD_SECRET_PATTERNS,
  PLATFORM_PERMISSIONS,
  PLATFORM_TOOL_PREFIXES,
  PlaneEscalationError,
  hasExplicitPlatformPermission,
  isBlockedBuilderSecretName,
  isPlatformPermission,
  isPlatformToolName,
  requirePlane2Caller,
  stripBuilderProdSecrets,
  stripPlatformPermissions,
  type AgentPlane,
  type PlatformPermission,
};

/** Error thrown by Plane 2 Builder Control Plane operations. */
export class BuilderError extends Error {
  readonly status: number;
  readonly code: string;
  constructor(status: number, code: string, message: string) {
    super(message);
    this.name = 'BuilderError';
    this.status = status;
    this.code = code;
  }
}

// ---- SQL Migration Safety Analyzer (mirrors Go internal/sqlmigrate/safety.go) ----

export type MigrationSafetyVerdict = 'safe' | 'warn' | 'blocked';
export type MigrationSafetySeverity = 'safe' | 'warn' | 'destructive';

export interface MigrationSafetyFinding {
  readonly id: string;
  readonly severity: MigrationSafetySeverity;
  readonly class: string;
  readonly rule?: string;
  readonly subject: string;
  readonly reason: string;
  readonly statement?: string;
  readonly allowed?: boolean;
}

export interface MigrationSafetyOptions {
  /** Specific finding IDs explicitly reviewed and permitted to bypass blocking. */
  readonly allow?: readonly string[];
  /** Explicit operator override downgrading destructive findings from blocked to warn. */
  readonly allowDestructive?: boolean;
}

export interface MigrationSafetyReport {
  readonly verdict: MigrationSafetyVerdict;
  readonly additiveOnly: boolean;
  readonly hasDestructive: boolean;
  readonly migrationHash: string;
  readonly statementCount: number;
  readonly summary: string;
  readonly markdown: string;
  readonly findings: readonly MigrationSafetyFinding[];
  readonly blocked: readonly string[];
}

const textEncoder = new TextEncoder();

async function sha256Hex(text: string): Promise<string> {
  const bytes = textEncoder.encode(text);
  const digest = await globalThis.crypto.subtle.digest('SHA-256', bytes);
  const view = new Uint8Array(digest);
  let out = '';
  for (let i = 0; i < view.length; i++) {
    out += view[i]!.toString(16).padStart(2, '0');
  }
  return out;
}

function readDollarTag(sql: string, start: number): string | null {
  if (sql.length - start < 2 || sql[start] !== '$') return null;
  for (let i = start + 1; i < sql.length; i++) {
    const ch = sql[i]!;
    if (ch === '$') return sql.slice(start, i + 1);
    const ok = (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch === '_';
    if (!ok) return null;
  }
  return null;
}

/**
 * Splits raw SQL into individual trimmed statements while stripping line (`--`)
 * and nested block comments outside single/double quotes and dollar-quoted bodies.
 * Matches Go `internal/sqlmigrate/safety.go` `splitSQLStatements`.
 */
export function splitSqlStatements(sqlText: string): string[] {
  const out: string[] = [];
  let cur = '';
  let inSingle = false;
  let inDouble = false;
  let dollarTag: string | null = null;
  const n = sqlText.length;

  for (let i = 0; i < n; ) {
    const ch = sqlText[i]!;

    if (dollarTag !== null) {
      if (sqlText.startsWith(dollarTag, i)) {
        cur += dollarTag;
        i += dollarTag.length;
        dollarTag = null;
        continue;
      }
      cur += ch;
      i++;
      continue;
    }

    if (inSingle) {
      cur += ch;
      if (ch === "'") {
        if (i + 1 < n && sqlText[i + 1] === "'") {
          cur += sqlText[i + 1]!;
          i += 2;
          continue;
        }
        inSingle = false;
      }
      i++;
      continue;
    }

    if (inDouble) {
      cur += ch;
      if (ch === '"') {
        if (i + 1 < n && sqlText[i + 1] === '"') {
          cur += sqlText[i + 1]!;
          i += 2;
          continue;
        }
        inDouble = false;
      }
      i++;
      continue;
    }

    if (ch === '-' && i + 1 < n && sqlText[i + 1] === '-') {
      i += 2;
      while (i < n && sqlText[i] !== '\n') i++;
      cur += ' ';
      continue;
    }

    if (ch === '/' && i + 1 < n && sqlText[i + 1] === '*') {
      let depth = 1;
      i += 2;
      while (i < n && depth > 0) {
        if (sqlText[i] === '/' && i + 1 < n && sqlText[i + 1] === '*') {
          depth++;
          i += 2;
        } else if (sqlText[i] === '*' && i + 1 < n && sqlText[i + 1] === '/') {
          depth--;
          i += 2;
        } else {
          i++;
        }
      }
      cur += ' ';
      continue;
    }

    if (ch === "'") {
      inSingle = true;
      cur += ch;
      i++;
      continue;
    }
    if (ch === '"') {
      inDouble = true;
      cur += ch;
      i++;
      continue;
    }
    if (ch === '$') {
      const tag = readDollarTag(sqlText, i);
      if (tag !== null) {
        dollarTag = tag;
        cur += tag;
        i += tag.length;
        continue;
      }
    }
    if (ch === ';') {
      const trimmed = cur.trim();
      if (trimmed) out.push(trimmed);
      cur = '';
      i++;
      continue;
    }
    cur += ch;
    i++;
  }

  const tail = cur.trim();
  if (tail) out.push(tail);
  return out;
}

function splitTopLevelCommas(s: string): string[] {
  const parts: string[] = [];
  let cur = '';
  let depth = 0;
  let inSingle = false;
  let inDouble = false;
  for (let i = 0; i < s.length; i++) {
    const ch = s[i]!;
    if (inSingle) {
      cur += ch;
      if (ch === "'") {
        if (i + 1 < s.length && s[i + 1] === "'") {
          cur += s[i + 1]!;
          i++;
        } else {
          inSingle = false;
        }
      }
      continue;
    }
    if (inDouble) {
      cur += ch;
      if (ch === '"') {
        if (i + 1 < s.length && s[i + 1] === '"') {
          cur += s[i + 1]!;
          i++;
        } else {
          inDouble = false;
        }
      }
      continue;
    }
    if (ch === "'") {
      inSingle = true;
      cur += ch;
    } else if (ch === '"') {
      inDouble = true;
      cur += ch;
    } else if (ch === '(') {
      depth++;
      cur += ch;
    } else if (ch === ')') {
      if (depth > 0) depth--;
      cur += ch;
    } else if (ch === ',' && depth === 0) {
      parts.push(cur);
      cur = '';
    } else {
      cur += ch;
    }
  }
  const tail = cur.trim();
  if (tail) parts.push(tail);
  return parts;
}

const RE_DROP_TABLE = /^DROP\s+TABLE\s+(?:IF\s+EXISTS\s+)?([A-Za-z0-9_".]+)/is;
const RE_DROP_SCHEMA = /^DROP\s+SCHEMA\s+(?:IF\s+EXISTS\s+)?([A-Za-z0-9_".]+)/is;
const RE_DROP_DATABASE = /^DROP\s+DATABASE\s+(?:IF\s+EXISTS\s+)?([A-Za-z0-9_".]+)/is;
const RE_TRUNCATE = /^TRUNCATE\s+(?:TABLE\s+)?(?:ONLY\s+)?([A-Za-z0-9_".]+)/is;
const RE_ALTER_TABLE = /^ALTER\s+TABLE\s+(?:IF\s+EXISTS\s+)?(?:ONLY\s+)?([A-Za-z0-9_".]+)\s+(.+)$/is;
const RE_DROP_CONSTRAINT = /\bDROP\s+CONSTRAINT\s+(?:IF\s+EXISTS\s+)?([A-Za-z0-9_"]+)/i;
const RE_DROP_COLUMN = /\bDROP\s+(?:COLUMN\s+)?(?:IF\s+EXISTS\s+)?([A-Za-z0-9_"]+)/i;
const RE_ALTER_COL_TYPE = /\bALTER\s+(?:COLUMN\s+)?([A-Za-z0-9_"]+)\s+(?:SET\s+DATA\s+)?TYPE\s+([^\s,;]+)/i;
const RE_SET_NOT_NULL = /\bALTER\s+(?:COLUMN\s+)?([A-Za-z0-9_"]+)\s+SET\s+NOT\s+NULL\b/i;
const RE_ADD_COLUMN = /\bADD\s+(?:COLUMN\s+)?(?:IF\s+NOT\s+EXISTS\s+)?([A-Za-z0-9_"]+)\s+(.+)$/is;
const RE_RENAME_COLUMN = /\bRENAME\s+(?:COLUMN\s+)?([A-Za-z0-9_"]+)\s+TO\s+([A-Za-z0-9_"]+)/i;
const RE_RENAME_TABLE = /\bRENAME\s+TO\s+([A-Za-z0-9_"]+)/i;
const RE_DELETE_FROM = /^DELETE\s+FROM\s+(?:ONLY\s+)?([A-Za-z0-9_".]+)(?:\s+.*)?$/is;
const RE_UPDATE_TABLE = /^UPDATE\s+(?:ONLY\s+)?([A-Za-z0-9_".]+)\s+SET\s+.+$/is;
const RE_WHERE_KEYWORD = /\bWHERE\b/i;
const RE_CREATE_INDEX = /^CREATE\s+(?:UNIQUE\s+)?INDEX\s+(?:(CONCURRENTLY)\s+)?(?:IF\s+NOT\s+EXISTS\s+)?([A-Za-z0-9_".]+)?/is;
const RE_DROP_OTHER_OBJ = /^DROP\s+(INDEX|VIEW|MATERIALIZED\s+VIEW|TRIGGER|FUNCTION)\s+(?:CONCURRENTLY\s+)?(?:IF\s+EXISTS\s+)?([A-Za-z0-9_".]+)/is;
const RE_NOT_NULL_CLAUSE = /\bNOT\s+NULL\b/i;
const RE_DEFAULT_CLAUSE = /\bDEFAULT\b/i;

function unquoteSqlIdent(raw: string): string {
  return raw.trim().replace(/^"+|"+$/g, '');
}

function escapeMdCell(s: string): string {
  return s.replace(/\|/g, '\\|').replace(/\n/g, ' ').trim();
}

function classifySqlStatement(stmt: string): MigrationSafetyFinding[] {
  const trimmed = stmt.trim();
  if (!trimmed) return [];

  let m = RE_DROP_TABLE.exec(trimmed);
  if (m) {
    const name = unquoteSqlIdent(m[1]!);
    const subject = `table/${name}`;
    return [{
      id: `destructive:drop_table:${subject}`,
      severity: 'destructive',
      class: 'destructive',
      rule: 'drop_table',
      subject,
      reason: `DROP TABLE permanently removes ${name} and all its rows`,
      statement: trimmed,
    }];
  }
  m = RE_DROP_SCHEMA.exec(trimmed);
  if (m) {
    const name = unquoteSqlIdent(m[1]!);
    const subject = `schema/${name}`;
    return [{
      id: `destructive:drop_schema:${subject}`,
      severity: 'destructive',
      class: 'destructive',
      rule: 'drop_schema',
      subject,
      reason: `DROP SCHEMA permanently removes schema ${name} and its objects`,
      statement: trimmed,
    }];
  }
  m = RE_DROP_DATABASE.exec(trimmed);
  if (m) {
    const name = unquoteSqlIdent(m[1]!);
    const subject = `database/${name}`;
    return [{
      id: `destructive:drop_database:${subject}`,
      severity: 'destructive',
      class: 'destructive',
      rule: 'drop_database',
      subject,
      reason: `DROP DATABASE permanently removes database ${name}`,
      statement: trimmed,
    }];
  }
  m = RE_TRUNCATE.exec(trimmed);
  if (m) {
    const name = unquoteSqlIdent(m[1]!);
    const subject = `table/${name}`;
    return [{
      id: `destructive:truncate_table:${subject}`,
      severity: 'destructive',
      class: 'destructive',
      rule: 'truncate_table',
      subject,
      reason: `TRUNCATE permanently deletes all rows from ${name}`,
      statement: trimmed,
    }];
  }

  m = RE_ALTER_TABLE.exec(trimmed);
  if (m) {
    const table = unquoteSqlIdent(m[1]!);
    const clauses = splitTopLevelCommas(m[2]!);
    const findings: MigrationSafetyFinding[] = [];
    for (const rawClause of clauses) {
      const c = rawClause.trim();
      if (!c) continue;
      const dc = RE_DROP_CONSTRAINT.exec(c);
      if (dc) {
        const con = unquoteSqlIdent(dc[1]!);
        const subject = `table/${table}/constraint/${con}`;
        findings.push({
          id: `compat:drop_constraint:${subject}`,
          severity: 'warn',
          class: 'compat',
          rule: 'drop_constraint',
          subject,
          reason: `Dropping constraint ${con} on ${table} may relax data integrity invariants`,
          statement: trimmed,
        });
        continue;
      }
      const dm = RE_DROP_COLUMN.exec(c);
      if (dm) {
        const col = unquoteSqlIdent(dm[1]!);
        const subject = `table/${table}/column/${col}`;
        findings.push({
          id: `destructive:drop_column:${subject}`,
          severity: 'destructive',
          class: 'destructive',
          rule: 'drop_column',
          subject,
          reason: `DROP COLUMN permanently removes ${table}.${col} and breaks older readers`,
          statement: trimmed,
        });
        continue;
      }
      const tm = RE_ALTER_COL_TYPE.exec(c);
      if (tm) {
        const col = unquoteSqlIdent(tm[1]!);
        const subject = `table/${table}/column/${col}`;
        findings.push({
          id: `blocking:alter_column_type:${subject}`,
          severity: 'warn',
          class: 'blocking',
          rule: 'alter_column_type',
          subject,
          reason: `Changing type of ${table}.${col} to ${tm[2]!} can rewrite the table and fail on incompatible values`,
          statement: trimmed,
        });
        continue;
      }
      const nn = RE_SET_NOT_NULL.exec(c);
      if (nn) {
        const col = unquoteSqlIdent(nn[1]!);
        const subject = `table/${table}/column/${col}`;
        findings.push({
          id: `data-dependent:set_not_null:${subject}`,
          severity: 'warn',
          class: 'data-dependent',
          rule: 'set_not_null',
          subject,
          reason: `SET NOT NULL on ${table}.${col} locks the table and fails if existing rows contain NULL`,
          statement: trimmed,
        });
        continue;
      }
      const ac = RE_ADD_COLUMN.exec(c);
      if (ac) {
        const col = unquoteSqlIdent(ac[1]!);
        const upperCol = col.toUpperCase();
        if (upperCol === 'CONSTRAINT' || upperCol === 'PRIMARY' || upperCol === 'FOREIGN' || upperCol === 'UNIQUE' || upperCol === 'CHECK') {
          continue;
        }
        const rest = ac[2]!;
        if (RE_NOT_NULL_CLAUSE.test(rest) && !RE_DEFAULT_CLAUSE.test(rest)) {
          const subject = `table/${table}/column/${col}`;
          findings.push({
            id: `data-dependent:add_not_null_without_default:${subject}`,
            severity: 'warn',
            class: 'data-dependent',
            rule: 'add_not_null_without_default',
            subject,
            reason: `ADD COLUMN ${table}.${col} NOT NULL without DEFAULT fails on non-empty tables`,
            statement: trimmed,
          });
        }
        continue;
      }
      const rc = RE_RENAME_COLUMN.exec(c);
      if (rc) {
        const oldCol = unquoteSqlIdent(rc[1]!);
        const subject = `table/${table}/column/${oldCol}`;
        findings.push({
          id: `compat:rename_object:${subject}`,
          severity: 'warn',
          class: 'compat',
          rule: 'rename_object',
          subject,
          reason: `Renaming column ${table}.${oldCol} to ${unquoteSqlIdent(rc[2]!)} breaks running code expecting the old name`,
          statement: trimmed,
        });
        continue;
      }
      const rt = RE_RENAME_TABLE.exec(c);
      if (rt) {
        const subject = `table/${table}`;
        findings.push({
          id: `compat:rename_object:${subject}`,
          severity: 'warn',
          class: 'compat',
          rule: 'rename_object',
          subject,
          reason: `Renaming table ${table} to ${unquoteSqlIdent(rt[1]!)} breaks running code expecting the old name`,
          statement: trimmed,
        });
      }
    }
    return findings;
  }

  m = RE_DELETE_FROM.exec(trimmed);
  if (m && !RE_WHERE_KEYWORD.test(trimmed)) {
    const name = unquoteSqlIdent(m[1]!);
    const subject = `table/${name}`;
    return [{
      id: `destructive:unguarded_delete:${subject}`,
      severity: 'destructive',
      class: 'destructive',
      rule: 'unguarded_delete',
      subject,
      reason: `DELETE FROM ${name} without a WHERE clause deletes every row`,
      statement: trimmed,
    }];
  }

  m = RE_UPDATE_TABLE.exec(trimmed);
  if (m && !RE_WHERE_KEYWORD.test(trimmed)) {
    const name = unquoteSqlIdent(m[1]!);
    const subject = `table/${name}`;
    return [{
      id: `destructive:unguarded_update:${subject}`,
      severity: 'destructive',
      class: 'destructive',
      rule: 'unguarded_update',
      subject,
      reason: `UPDATE ${name} without a WHERE clause overwrites every row`,
      statement: trimmed,
    }];
  }

  m = RE_CREATE_INDEX.exec(trimmed);
  if (m && !m[1]) {
    const idx = m[2] ? unquoteSqlIdent(m[2]) : 'unnamed';
    const subject = `index/${idx}`;
    return [{
      id: `blocking:non_concurrent_index:${subject}`,
      severity: 'warn',
      class: 'blocking',
      rule: 'non_concurrent_index',
      subject,
      reason: `CREATE INDEX ${idx} without CONCURRENTLY takes a write lock on the table`,
      statement: trimmed,
    }];
  }

  m = RE_DROP_OTHER_OBJ.exec(trimmed);
  if (m) {
    const kind = m[1]!.trim().toLowerCase().replace(/\s+/g, '_');
    const name = unquoteSqlIdent(m[2]!);
    const subject = `${kind}/${name}`;
    return [{
      id: `compat:drop_object:${subject}`,
      severity: 'warn',
      class: 'compat',
      rule: 'drop_object',
      subject,
      reason: `Dropping ${kind} ${name} may break running queries or code relying on it`,
      statement: trimmed,
    }];
  }

  return [];
}

/**
 * Classifies SQL migration statements as additive (`safe`), reviewable (`warn`),
 * or unallowed destructive (`blocked`), and computes the canonical `sha256:<hex>`
 * `migrationHash` matching Go `sqlmigrate.AnalyzeSQL`.
 */
export async function analyzeMigrationSql(sqlText: string, opts: MigrationSafetyOptions = {}): Promise<MigrationSafetyReport> {
  const stmts = splitSqlStatements(sqlText);
  const normalized = stmts.join(';\n');
  const migrationHash = `sha256:${await sha256Hex(normalized)}`;
  const allowSet = new Set(opts.allow ?? []);

  const findings: MigrationSafetyFinding[] = [];
  const blocked: string[] = [];
  let hasDestructive = false;
  let warnCount = 0;
  let destructiveCount = 0;

  for (const stmt of stmts) {
    for (const rawFinding of classifySqlStatement(stmt)) {
      if (rawFinding.severity === 'destructive') {
        hasDestructive = true;
        destructiveCount++;
        const allowed = Boolean(opts.allowDestructive) || allowSet.has(rawFinding.id);
        if (!allowed) blocked.push(rawFinding.id);
        findings.push(allowed ? { ...rawFinding, allowed: true } : rawFinding);
      } else {
        if (rawFinding.severity === 'warn') warnCount++;
        findings.push(rawFinding);
      }
    }
  }

  const additiveOnly = warnCount === 0 && destructiveCount === 0;
  const verdict: MigrationSafetyVerdict = blocked.length > 0 ? 'blocked' : !additiveOnly ? 'warn' : 'safe';
  const summary =
    verdict === 'safe'
      ? `Safe additive migration (${stmts.length} statement(s), no hazards)`
      : verdict === 'warn'
        ? `Migration requires review (${warnCount} warning(s), ${destructiveCount} destructive finding(s) overridden)`
        : `Migration blocked (${blocked.length} unallowed destructive finding(s), ${warnCount} warning(s))`;

  const lines: string[] = [
    `### Migration Safety Analysis: ${verdict.toUpperCase()}`,
    '',
    `- **Migration Hash:** \`${migrationHash}\``,
    `- **Statements:** ${stmts.length}`,
    `- **Additive Only:** ${additiveOnly}`,
    `- **Summary:** ${summary}`,
  ];
  if (findings.length > 0) {
    lines.push('', '| Severity | ID | Subject | Reason |', '| --- | --- | --- | --- |');
    for (const f of findings) {
      const sev = f.allowed ? `${f.severity} (allowed)` : f.severity;
      lines.push(`| ${sev} | \`${escapeMdCell(f.id)}\` | \`${escapeMdCell(f.subject)}\` | ${escapeMdCell(f.reason)} |`);
    }
  }

  return {
    verdict,
    additiveOnly,
    hasDestructive,
    migrationHash,
    statementCount: stmts.length,
    summary,
    markdown: `${lines.join('\n')}\n`,
    findings,
    blocked,
  };
}

// ---- Deploy Pinning & Store ----

export interface DeployPinInput {
  readonly branch: string;
  readonly commitSha: string;
  readonly migrationHash: string;
  readonly targetEnvironment: string;
}

/**
 * Computes the deterministic SHA-256 deploy approval pin hash matching Go
 * `cli.ComputeDeployPinHash` byte for byte.
 */
export async function computeDeployPinHash(input: DeployPinInput): Promise<string> {
  const payload = canonicalJson({
    branch: input.branch,
    commitSha: input.commitSha,
    migrationHash: input.migrationHash,
    targetEnvironment: input.targetEnvironment,
  });
  return `sha256:${await sha256Hex(payload)}`;
}

export type DeploymentState =
  | 'draft'
  | 'verified'
  | 'preview'
  | 'awaiting_approval'
  | 'approved'
  | 'promoted'
  | 'rolled_back'
  | 'rejected';

export interface RollbackSnapshot {
  readonly previousCommitSha: string;
  readonly previousWorkerVersions?: Readonly<Record<string, string>>;
  readonly dbSnapshotId?: string;
  readonly capturedAt: string;
}

export interface DeploymentRecord {
  readonly id: string;
  readonly branch: string;
  readonly commitSha: string;
  readonly migrationHash: string;
  readonly pinHash: string;
  readonly targetEnvironment: string;
  readonly state: DeploymentState;
  readonly previewUrl?: string;
  readonly actionId?: string;
  readonly actionUrl?: string;
  readonly approvalId?: string;
  readonly checks: readonly DiffPreviewCheck[];
  readonly safetyReport?: MigrationSafetyReport;
  readonly diff?: string;
  readonly summary?: string;
  readonly requestedBy: string;
  readonly approvedBy?: string;
  readonly promotedBy?: string;
  readonly rolledBackBy?: string;
  readonly rollbackSnapshot?: RollbackSnapshot;
  readonly releaseUrl?: string;
  readonly createdAt: string;
  readonly updatedAt: string;
  readonly promotedAt?: string;
  readonly rolledBackAt?: string;
}

export interface DeployStore {
  create(record: DeploymentRecord): Promise<void> | void;
  get(id: string): Promise<DeploymentRecord | null> | DeploymentRecord | null;
  update(id: string, patch: Partial<DeploymentRecord>): Promise<DeploymentRecord | null> | DeploymentRecord | null;
  list(): Promise<readonly DeploymentRecord[]> | readonly DeploymentRecord[];
}

export class MemoryDeployStore implements DeployStore {
  private readonly records = new Map<string, DeploymentRecord>();

  create(record: DeploymentRecord): void {
    this.records.set(record.id, { ...record });
  }

  get(id: string): DeploymentRecord | null {
    const found = this.records.get(id);
    return found ? { ...found } : null;
  }

  update(id: string, patch: Partial<DeploymentRecord>): DeploymentRecord | null {
    const existing = this.records.get(id);
    if (!existing) return null;
    const updated: DeploymentRecord = { ...existing, ...patch };
    this.records.set(id, updated);
    return { ...updated };
  }

  list(): readonly DeploymentRecord[] {
    return [...this.records.values()].map(r => ({ ...r }));
  }
}

// ---- Plane 2 Builder Control Plane ----

export interface BuilderCheckResult {
  readonly ok: boolean;
  readonly summary: string;
  readonly diagnostics?: readonly { readonly severity: string; readonly message: string; readonly file?: string }[];
}

export interface BuilderControlPlaneOptions {
  /** Storage for deployment records and rollback snapshots. Defaults to `MemoryDeployStore`. */
  readonly store?: DeployStore;
  /** Optional ephemeral `ActionStore` to persist SHA-pinned `/a/<id>` deploy approval links. */
  readonly actionStore?: ActionStore;
  /** Base origin for generated `/a/<id>` links (e.g. `https://app.example.com`). */
  readonly actionBaseUrl?: string;
  /** TTL in seconds for deploy approval links (default 1800 = 30 minutes). */
  readonly actionTtlSeconds?: number;
  /** Branch names forbidden for Builder authoring and preview/deploy requests (default `['main', 'master', 'HEAD']`). */
  readonly protectedBranches?: readonly string[];
  /** Out-of-sandbox hook running `superschematic check`. */
  readonly onCheck?: (input: { readonly branch: string; readonly path?: string }) => Promise<BuilderCheckResult> | BuilderCheckResult;
  /** Out-of-sandbox hook running `superschematic build-all`. */
  readonly onBuildAll?: (input: { readonly branch: string; readonly servicesRoot?: string }) => Promise<BuilderCheckResult> | BuilderCheckResult;
  /** Out-of-sandbox hook running automated tests / smoke / security checks. */
  readonly onTest?: (input: { readonly branch: string; readonly suite?: string }) => Promise<BuilderCheckResult> | BuilderCheckResult;
  /** Out-of-sandbox hook deploying an ephemeral preview Worker / Neon branch. */
  readonly onPreviewDeploy?: (input: {
    readonly branch: string;
    readonly commitSha: string;
    readonly migrationHash: string;
  }) => Promise<{ readonly previewUrl: string; readonly smokeChecks?: readonly DiffPreviewCheck[] }>;
  /**
   * Out-of-sandbox Production promotion executor. Runs ONLY after human
   * `platform.deploy` authorization and exact `(commitSha, migrationHash)` pin
   * verification. Production secrets live here and NEVER inside the Builder sandbox.
   */
  readonly onPromote?: (input: {
    readonly deployment: DeploymentRecord;
    readonly principal: Principal;
  }) => Promise<{
    readonly previousCommitSha: string;
    readonly previousWorkerVersions?: Readonly<Record<string, string>>;
    readonly dbSnapshotId?: string;
    readonly releaseUrl?: string;
  }>;
  /** Out-of-sandbox 1-tap rollback executor restoring the recorded snapshot. */
  readonly onRollback?: (input: {
    readonly deployment: DeploymentRecord;
    readonly snapshot: RollbackSnapshot;
    readonly principal: Principal;
    readonly reason?: string;
  }) => Promise<{
    readonly restoredCommitSha: string;
    readonly restoredWorkerVersions?: Readonly<Record<string, string>>;
    readonly detail?: string;
  }>;
  /** Clock override for deterministic tests. */
  readonly now?: () => Date;
}

export interface RequestDeployApprovalInput {
  readonly branch: string;
  readonly commitSha: string;
  readonly targetEnvironment?: string;
  readonly title?: string;
  readonly summary?: string;
  readonly diff?: string;
  readonly previewUrl?: string;
  readonly migrationSql?: string;
  readonly migrationHash?: string;
  readonly safetyReport?: MigrationSafetyReport;
  readonly allowMigrationIds?: readonly string[];
  readonly allowDestructive?: boolean;
  readonly checks: readonly DiffPreviewCheck[];
  readonly runId?: string;
}

export interface RequestDeployApprovalResult {
  readonly deployment: DeploymentRecord;
  readonly pinHash: string;
  readonly approvalId: string;
  readonly actionSpec: AgentActionSpec;
  readonly actionId?: string;
  readonly actionUrl?: string;
}

export interface PromoteDeploymentInput {
  readonly deploymentId: string;
  /** Expected commit SHA — verified against the deployment's pinned SHA. */
  readonly commitSha?: string;
  /** Expected migration hash — verified against the deployment's pinned migrationHash. */
  readonly migrationHash?: string;
  /** Expected combined pin hash — verified byte-for-byte. */
  readonly pinHash?: string;
  /** When true and `actionStore` is configured, requires the linked `/a/<id>` action to be in `submitted` state. */
  readonly requireSubmittedAction?: boolean;
}

export interface RollbackDeploymentInput {
  readonly deploymentId: string;
  readonly reason?: string;
}

export interface BuilderControlPlane {
  check(principal: Principal | null | undefined, input: { readonly branch: string; readonly path?: string }): Promise<BuilderCheckResult>;
  buildAll(principal: Principal | null | undefined, input: { readonly branch: string; readonly servicesRoot?: string }): Promise<BuilderCheckResult>;
  runTests(principal: Principal | null | undefined, input: { readonly branch: string; readonly suite?: string }): Promise<BuilderCheckResult>;
  analyzeMigrations(principal: Principal | null | undefined, input: { readonly sql: string; readonly allow?: readonly string[]; readonly allowDestructive?: boolean }): Promise<MigrationSafetyReport>;
  previewDeploy(
    principal: Principal | null | undefined,
    input: { readonly branch: string; readonly commitSha: string; readonly migrationHash?: string },
  ): Promise<{ readonly branch: string; readonly commitSha: string; readonly previewUrl: string; readonly smokeChecks: readonly DiffPreviewCheck[] }>;
  requestDeployApproval(principal: Principal | null | undefined, input: RequestDeployApprovalInput): Promise<RequestDeployApprovalResult>;
  promoteDeployment(
    principal: Principal | null | undefined,
    input: PromoteDeploymentInput,
  ): Promise<{ readonly deployment: DeploymentRecord; readonly releaseUrl?: string }>;
  rollbackDeployment(
    principal: Principal | null | undefined,
    input: RollbackDeploymentInput,
  ): Promise<{ readonly deployment: DeploymentRecord; readonly restoredCommitSha: string; readonly restoredWorkerVersions?: Readonly<Record<string, string>>; readonly detail?: string }>;
  getDeployment(principal: Principal | null | undefined, deploymentId: string): Promise<DeploymentRecord | null>;
  listDeployments(principal: Principal | null | undefined): Promise<readonly DeploymentRecord[]>;
}

function randomShortId(prefix: string): string {
  const bytes = globalThis.crypto.getRandomValues(new Uint8Array(12));
  let bin = '';
  for (let i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i]!);
  const slug = btoa(bin).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/g, '');
  return `${prefix}${slug}`;
}

/** Creates the Plane 2 Builder Control Plane enforcing strict two-plane isolation, migration gating, SHA-pinned approvals, and 1-tap rollback. */
export function createBuilderControlPlane(options: BuilderControlPlaneOptions = {}): BuilderControlPlane {
  const store: DeployStore = options.store ?? new MemoryDeployStore();
  const now = options.now ?? (() => new Date());
  const actionBaseUrl = (options.actionBaseUrl ?? '').replace(/\/+$/u, '');
  const actionTtlSeconds = options.actionTtlSeconds ?? Math.min(DEFAULT_ACTION_TTL_SECONDS, 1800);
  const protectedSet = new Set((options.protectedBranches ?? ['main', 'master', 'HEAD']).map(b => b.trim().toLowerCase()));

  const assertFeatureBranch = (branch: string): string => {
    const trimmed = branch.trim();
    if (!trimmed || protectedSet.has(trimmed.toLowerCase())) {
      throw new BuilderError(400, 'protected_branch_forbidden', `branch ${JSON.stringify(branch)} is protected; Builder changes must run on an isolated feature branch`);
    }
    return trimmed;
  };

  const requireReadOrDevelop = (principal: Principal | null | undefined): Principal => {
    if (!principal) throw new PlaneEscalationError(401, 'unauthenticated', 'Plane 2 operation requires an authenticated principal');
    if (hasExplicitPlatformPermission(principal.permissions, PLATFORM_PERMISSIONS.deploy)) {
      return requirePlane2Caller(principal, PLATFORM_PERMISSIONS.deploy);
    }
    if (hasExplicitPlatformPermission(principal.permissions, PLATFORM_PERMISSIONS.rollback)) {
      return requirePlane2Caller(principal, PLATFORM_PERMISSIONS.rollback);
    }
    return requirePlane2Caller(principal, PLATFORM_PERMISSIONS.develop);
  };

  return {
    async check(principal, input) {
      requirePlane2Caller(principal, PLATFORM_PERMISSIONS.develop);
      const branch = assertFeatureBranch(input.branch);
      if (!options.onCheck) {
        return { ok: true, summary: `check skipped (no onCheck runner configured for branch ${branch})` };
      }
      return options.onCheck({ branch, ...(input.path ? { path: input.path } : {}) });
    },

    async buildAll(principal, input) {
      requirePlane2Caller(principal, PLATFORM_PERMISSIONS.develop);
      const branch = assertFeatureBranch(input.branch);
      if (!options.onBuildAll) {
        return { ok: true, summary: `build-all skipped (no onBuildAll runner configured for branch ${branch})` };
      }
      return options.onBuildAll({ branch, ...(input.servicesRoot ? { servicesRoot: input.servicesRoot } : {}) });
    },

    async runTests(principal, input) {
      requirePlane2Caller(principal, PLATFORM_PERMISSIONS.develop);
      const branch = assertFeatureBranch(input.branch);
      if (!options.onTest) {
        return { ok: true, summary: `tests skipped (no onTest runner configured for branch ${branch})` };
      }
      return options.onTest({ branch, ...(input.suite ? { suite: input.suite } : {}) });
    },

    async analyzeMigrations(principal, input) {
      requirePlane2Caller(principal, PLATFORM_PERMISSIONS.develop);
      return analyzeMigrationSql(input.sql, {
        ...(input.allow ? { allow: input.allow } : {}),
        ...(input.allowDestructive ? { allowDestructive: input.allowDestructive } : {}),
      });
    },

    async previewDeploy(principal, input) {
      requirePlane2Caller(principal, PLATFORM_PERMISSIONS.develop);
      const branch = assertFeatureBranch(input.branch);
      const commitSha = input.commitSha.trim();
      if (!commitSha) throw new BuilderError(400, 'invalid_commit_sha', 'commitSha is required for preview deploy');
      const migrationHash = input.migrationHash?.trim() || 'sha256:none';
      if (!options.onPreviewDeploy) {
        throw new BuilderError(501, 'preview_not_configured', 'onPreviewDeploy hook is not configured on this Builder Control Plane');
      }
      const preview = await options.onPreviewDeploy({ branch, commitSha, migrationHash });
      return {
        branch,
        commitSha,
        previewUrl: preview.previewUrl,
        smokeChecks: preview.smokeChecks ?? [],
      };
    },

    async requestDeployApproval(principal, input) {
      const caller = requirePlane2Caller(principal, PLATFORM_PERMISSIONS.develop);
      const branch = assertFeatureBranch(input.branch);
      const commitSha = input.commitSha.trim();
      if (!commitSha) throw new BuilderError(400, 'invalid_commit_sha', 'commitSha is required to request deploy approval');

      if (!Array.isArray(input.checks) || input.checks.length === 0) {
        throw new BuilderError(400, 'verification_required', 'at least one passing verification check is required before requesting deploy approval');
      }
      const failedCheck = input.checks.find(c => c.status === 'failed');
      if (failedCheck) {
        throw new BuilderError(400, 'verification_failed', `cannot request deploy approval while check ${JSON.stringify(failedCheck.name)} failed`);
      }

      let safetyReport = input.safetyReport;
      if (!safetyReport && input.migrationSql !== undefined) {
        safetyReport = await analyzeMigrationSql(input.migrationSql, {
          ...(input.allowMigrationIds ? { allow: input.allowMigrationIds } : {}),
          ...(input.allowDestructive ? { allowDestructive: input.allowDestructive } : {}),
        });
      }
      if (safetyReport && safetyReport.verdict === 'blocked') {
        throw new BuilderError(
          400,
          'destructive_migration_blocked',
          `migration safety analyzer blocked deploy (${safetyReport.blocked.join(', ')}); review and explicitly allow destructive DDL before requesting approval`,
        );
      }

      const targetEnvironment = input.targetEnvironment?.trim() || 'production';
      const migrationHash = safetyReport?.migrationHash ?? input.migrationHash?.trim() ?? 'sha256:none';
      const pinHash = await computeDeployPinHash({ branch, commitSha, migrationHash, targetEnvironment });
      const deploymentId = randomShortId('dep_');
      const approvalId = `deploy-${pinHash.replace(/^sha256:/, '').slice(0, 24)}`;
      const shortSha = commitSha.slice(0, 12);
      const title = input.title?.trim() || `Approve ${targetEnvironment} deploy (${shortSha})`;
      const summary =
        input.summary?.trim() || `Promote branch ${branch} at commit ${shortSha} to ${targetEnvironment} (migration ${migrationHash})`;
      const reason = `Human platform.deploy approval required to promote ${branch} (${shortSha}) to ${targetEnvironment}. Pin: ${pinHash}.`;

      const rawSpec = {
        context: {
          title,
          reason,
          summary,
          ...(input.runId ? { runId: input.runId } : {}),
        },
        blocks: [
          {
            id: 'deploy_diff',
            type: 'diff_preview',
            summary,
            commitSha,
            migrationHash,
            checks: input.checks.map(c => ({ name: c.name, status: c.status, ...(c.detail ? { detail: c.detail } : {}) })),
            ...(input.diff ? { diff: input.diff.slice(0, 65_536) } : {}),
            ...(safetyReport ? { migrationPlan: safetyReport.markdown.slice(0, 65_536) } : {}),
            ...(input.previewUrl ? { previewUrl: input.previewUrl } : {}),
          },
          {
            id: 'deploy_approval',
            type: 'approval',
            label: `Approve deploy of ${shortSha} to ${targetEnvironment}`,
            description: `Pinned to commitSha=${commitSha} and migrationHash=${migrationHash} (pin=${pinHash})`,
            approvalId,
            permission: PLATFORM_PERMISSIONS.deploy,
            required: true,
          },
          {
            id: 'operator_notes',
            type: 'text',
            label: 'Operator Notes (optional)',
            placeholder: 'Optional release or rollback note',
            multiline: true,
            required: false,
          },
        ],
      };

      const actionSpec = validateActionSpec(rawSpec);
      const createdAt = now();
      let actionId: string | undefined;
      let actionUrl: string | undefined;

      if (options.actionStore) {
        actionId = randomShortId('act_');
        const expiresAt = new Date(createdAt.getTime() + actionTtlSeconds * 1000);
        const action: AgentAction = {
          id: actionId,
          runId: input.runId ?? deploymentId,
          agentId: 'builder',
          agentName: 'builder',
          state: 'open',
          spec: actionSpec,
          createdAt: createdAt.toISOString(),
          expiresAt: expiresAt.toISOString(),
        };
        await options.actionStore.create(action);
        actionUrl = `${actionBaseUrl}/a/${actionId}`;
      }

      const deployment: DeploymentRecord = {
        id: deploymentId,
        branch,
        commitSha,
        migrationHash,
        pinHash,
        targetEnvironment,
        state: 'awaiting_approval',
        ...(input.previewUrl ? { previewUrl: input.previewUrl } : {}),
        ...(actionId ? { actionId } : {}),
        ...(actionUrl ? { actionUrl } : {}),
        approvalId,
        checks: [...input.checks],
        ...(safetyReport ? { safetyReport } : {}),
        ...(input.diff ? { diff: input.diff } : {}),
        summary,
        requestedBy: caller.subject,
        createdAt: createdAt.toISOString(),
        updatedAt: createdAt.toISOString(),
      };
      await store.create(deployment);

      return {
        deployment,
        pinHash,
        approvalId,
        actionSpec,
        ...(actionId ? { actionId } : {}),
        ...(actionUrl ? { actionUrl } : {}),
      };
    },

    async promoteDeployment(principal, input) {
      // Strictly human-admin-only with explicit platform.deploy.
      const admin = requirePlane2Caller(principal, PLATFORM_PERMISSIONS.deploy, { allowPlatformAgent: false });
      const deployment = await store.get(input.deploymentId);
      if (!deployment) {
        throw new BuilderError(404, 'deployment_not_found', `deployment ${input.deploymentId} not found`);
      }
      if (deployment.state === 'promoted') {
        throw new BuilderError(409, 'already_promoted', `deployment ${deployment.id} has already been promoted`);
      }
      if (deployment.state === 'rejected' || deployment.state === 'rolled_back') {
        throw new BuilderError(409, 'invalid_state', `deployment ${deployment.id} in state ${deployment.state} cannot be promoted`);
      }

      // Cryptographic SHA + migrationHash pin check prevents TOCTOU tampering.
      if (input.commitSha !== undefined && input.commitSha !== deployment.commitSha) {
        throw new BuilderError(
          409,
          'deploy_pin_mismatch',
          `commitSha mismatch: expected ${deployment.commitSha}, got ${input.commitSha}`,
        );
      }
      if (input.migrationHash !== undefined && input.migrationHash !== deployment.migrationHash) {
        throw new BuilderError(
          409,
          'deploy_pin_mismatch',
          `migrationHash mismatch: expected ${deployment.migrationHash}, got ${input.migrationHash}`,
        );
      }
      const recomputedPin = await computeDeployPinHash({
        branch: deployment.branch,
        commitSha: input.commitSha ?? deployment.commitSha,
        migrationHash: input.migrationHash ?? deployment.migrationHash,
        targetEnvironment: deployment.targetEnvironment,
      });
      if (recomputedPin !== deployment.pinHash || (input.pinHash !== undefined && input.pinHash !== deployment.pinHash)) {
        throw new BuilderError(
          409,
          'deploy_pin_mismatch',
          `deploy pin mismatch: expected ${deployment.pinHash}, got ${input.pinHash ?? recomputedPin}`,
        );
      }

      if (options.actionStore && deployment.actionId) {
        const action = await options.actionStore.get(deployment.actionId);
        if (action) {
          if (action.state === 'cancelled' || action.state === 'expired') {
            throw new BuilderError(409, 'approval_action_closed', `deploy approval link ${action.id} is ${action.state}`);
          }
          if (
            action.state === 'submitted' &&
            (action.values?.deploy_approval === 'denied' ||
              (deployment.approvalId && action.approvalDecisions?.[deployment.approvalId] === 'denied'))
          ) {
            await store.update(deployment.id, { state: 'rejected', updatedAt: now().toISOString() });
            throw new BuilderError(409, 'deploy_rejected', `deploy approval link ${action.id} was denied`);
          }
          if (input.requireSubmittedAction && action.state !== 'submitted') {
            throw new BuilderError(409, 'approval_pending', `deploy approval link ${action.id} has not been submitted yet`);
          }
        }
      }

      const promotedAt = now().toISOString();
      let rollbackSnapshot: RollbackSnapshot | undefined;
      let releaseUrl: string | undefined;

      if (options.onPromote) {
        const outcome = await options.onPromote({ deployment, principal: admin });
        rollbackSnapshot = {
          previousCommitSha: outcome.previousCommitSha,
          ...(outcome.previousWorkerVersions ? { previousWorkerVersions: outcome.previousWorkerVersions } : {}),
          ...(outcome.dbSnapshotId ? { dbSnapshotId: outcome.dbSnapshotId } : {}),
          capturedAt: promotedAt,
        };
        releaseUrl = outcome.releaseUrl;
      }

      const updated = (await store.update(deployment.id, {
        state: 'promoted',
        approvedBy: admin.subject,
        promotedBy: admin.subject,
        promotedAt,
        updatedAt: promotedAt,
        ...(rollbackSnapshot ? { rollbackSnapshot } : {}),
        ...(releaseUrl ? { releaseUrl } : {}),
      }))!;

      return { deployment: updated, ...(releaseUrl ? { releaseUrl } : {}) };
    },

    async rollbackDeployment(principal, input) {
      // Strictly human-admin-only with explicit platform.rollback or platform.deploy.
      const requiredPerm: PlatformPermission =
        principal && hasExplicitPlatformPermission(principal.permissions, PLATFORM_PERMISSIONS.rollback)
          ? PLATFORM_PERMISSIONS.rollback
          : PLATFORM_PERMISSIONS.deploy;
      const admin = requirePlane2Caller(principal, requiredPerm, { allowPlatformAgent: false });

      const deployment = await store.get(input.deploymentId);
      if (!deployment) {
        throw new BuilderError(404, 'deployment_not_found', `deployment ${input.deploymentId} not found`);
      }
      if (deployment.state !== 'promoted') {
        throw new BuilderError(409, 'invalid_state', `deployment ${deployment.id} in state ${deployment.state} cannot be rolled back`);
      }
      if (!deployment.rollbackSnapshot) {
        throw new BuilderError(409, 'no_rollback_snapshot', `deployment ${deployment.id} has no recorded rollback snapshot`);
      }
      if (!options.onRollback) {
        throw new BuilderError(501, 'rollback_not_configured', 'onRollback hook is not configured on this Builder Control Plane');
      }

      const result = await options.onRollback({
        deployment,
        snapshot: deployment.rollbackSnapshot,
        principal: admin,
        ...(input.reason ? { reason: input.reason } : {}),
      });
      const rolledBackAt = now().toISOString();
      const updated = (await store.update(deployment.id, {
        state: 'rolled_back',
        rolledBackBy: admin.subject,
        rolledBackAt,
        updatedAt: rolledBackAt,
      }))!;

      return {
        deployment: updated,
        restoredCommitSha: result.restoredCommitSha,
        ...(result.restoredWorkerVersions ? { restoredWorkerVersions: result.restoredWorkerVersions } : {}),
        ...(result.detail ? { detail: result.detail } : {}),
      };
    },

    async getDeployment(principal, deploymentId) {
      requireReadOrDevelop(principal);
      return store.get(deploymentId);
    },

    async listDeployments(principal) {
      requireReadOrDevelop(principal);
      return store.list();
    },
  };
}

// ---- Builder MCP Tool Set & Separate Plane 2 HTTP Routes ----

function problemOutcome(err: unknown): McpCallOutcome {
  if (err instanceof PlaneEscalationError || err instanceof BuilderError) {
    return {
      problem: {
        type: 'about:blank',
        title: err.code,
        status: err.status,
        code: err.code,
        detail: err.message,
      },
    };
  }
  const detail = err instanceof Error ? err.message : String(err);
  return {
    problem: {
      type: 'about:blank',
      title: 'builder_error',
      status: 500,
      code: 'builder_error',
      detail,
    },
  };
}

/**
 * Exposes the Plane 2 Builder MCP tool set for an authorized Builder caller.
 * Deliberately excludes Production promotion and rollback (human-admin-only HTTP routes).
 */
export function createBuilderMcpToolSet(controlPlane: BuilderControlPlane, principal: Principal): McpToolSet {
  // Enforce Plane 2 boundary eagerly when constructing the tool set.
  requirePlane2Caller(principal, PLATFORM_PERMISSIONS.develop);

  const tools: { readonly tool: McpTool; readonly call: (args: Readonly<Record<string, unknown>>) => Promise<McpCallOutcome> }[] = [
    {
      tool: {
        name: 'builder.check',
        description: 'Run schema verification on an isolated feature branch.',
        inputSchema: {
          type: 'object',
          required: ['branch'],
          properties: {
            branch: { type: 'string' },
            path: { type: 'string' },
          },
        },
      },
      call: async args => {
        try {
          const result = await controlPlane.check(principal, {
            branch: String(args.branch ?? ''),
            ...(typeof args.path === 'string' ? { path: args.path } : {}),
          });
          return { result };
        } catch (err) {
          return problemOutcome(err);
        }
      },
    },
    {
      tool: {
        name: 'builder.build_all',
        description: 'Run schema code generation across all services on an isolated feature branch.',
        inputSchema: {
          type: 'object',
          required: ['branch'],
          properties: {
            branch: { type: 'string' },
            servicesRoot: { type: 'string' },
          },
        },
      },
      call: async args => {
        try {
          const result = await controlPlane.buildAll(principal, {
            branch: String(args.branch ?? ''),
            ...(typeof args.servicesRoot === 'string' ? { servicesRoot: args.servicesRoot } : {}),
          });
          return { result };
        } catch (err) {
          return problemOutcome(err);
        }
      },
    },
    {
      tool: {
        name: 'builder.run_tests',
        description: 'Run automated unit, smoke, and security verification suites on an isolated feature branch.',
        inputSchema: {
          type: 'object',
          required: ['branch'],
          properties: {
            branch: { type: 'string' },
            suite: { type: 'string' },
          },
        },
      },
      call: async args => {
        try {
          const result = await controlPlane.runTests(principal, {
            branch: String(args.branch ?? ''),
            ...(typeof args.suite === 'string' ? { suite: args.suite } : {}),
          });
          return { result };
        } catch (err) {
          return problemOutcome(err);
        }
      },
    },
    {
      tool: {
        name: 'builder.analyze_migrations',
        description: 'Classify SQL migration statements (safe / warn / blocked) and compute the pinned sha256 migrationHash.',
        inputSchema: {
          type: 'object',
          required: ['sql'],
          properties: {
            sql: { type: 'string' },
            allow: { type: 'array', items: { type: 'string' } },
            allowDestructive: { type: 'boolean' },
          },
        },
      },
      call: async args => {
        try {
          const result = await controlPlane.analyzeMigrations(principal, {
            sql: String(args.sql ?? ''),
            ...(Array.isArray(args.allow) ? { allow: args.allow.map(String) } : {}),
            ...(typeof args.allowDestructive === 'boolean' ? { allowDestructive: args.allowDestructive } : {}),
          });
          return { result };
        } catch (err) {
          return problemOutcome(err);
        }
      },
    },
    {
      tool: {
        name: 'builder.preview_deploy',
        description: 'Deploy an isolated preview environment for a verified feature branch commit.',
        inputSchema: {
          type: 'object',
          required: ['branch', 'commitSha'],
          properties: {
            branch: { type: 'string' },
            commitSha: { type: 'string' },
            migrationHash: { type: 'string' },
          },
        },
      },
      call: async args => {
        try {
          const result = await controlPlane.previewDeploy(principal, {
            branch: String(args.branch ?? ''),
            commitSha: String(args.commitSha ?? ''),
            ...(typeof args.migrationHash === 'string' ? { migrationHash: args.migrationHash } : {}),
          });
          return { result };
        } catch (err) {
          return problemOutcome(err);
        }
      },
    },
    {
      tool: {
        name: 'builder.request_deploy_approval',
        description: 'Create a SHA- and migrationHash-pinned ephemeral /a/<id> deploy approval link for a human platform.deploy admin.',
        inputSchema: {
          type: 'object',
          required: ['branch', 'commitSha', 'checks'],
          properties: {
            branch: { type: 'string' },
            commitSha: { type: 'string' },
            targetEnvironment: { type: 'string' },
            title: { type: 'string' },
            summary: { type: 'string' },
            diff: { type: 'string' },
            previewUrl: { type: 'string' },
            migrationSql: { type: 'string' },
            migrationHash: { type: 'string' },
            allowMigrationIds: { type: 'array', items: { type: 'string' } },
            allowDestructive: { type: 'boolean' },
            checks: { type: 'array' },
          },
        },
      },
      call: async args => {
        try {
          const result = await controlPlane.requestDeployApproval(principal, {
            branch: String(args.branch ?? ''),
            commitSha: String(args.commitSha ?? ''),
            ...(typeof args.targetEnvironment === 'string' ? { targetEnvironment: args.targetEnvironment } : {}),
            ...(typeof args.title === 'string' ? { title: args.title } : {}),
            ...(typeof args.summary === 'string' ? { summary: args.summary } : {}),
            ...(typeof args.diff === 'string' ? { diff: args.diff } : {}),
            ...(typeof args.previewUrl === 'string' ? { previewUrl: args.previewUrl } : {}),
            ...(typeof args.migrationSql === 'string' ? { migrationSql: args.migrationSql } : {}),
            ...(typeof args.migrationHash === 'string' ? { migrationHash: args.migrationHash } : {}),
            ...(Array.isArray(args.allowMigrationIds) ? { allowMigrationIds: args.allowMigrationIds.map(String) } : {}),
            ...(typeof args.allowDestructive === 'boolean' ? { allowDestructive: args.allowDestructive } : {}),
            checks: Array.isArray(args.checks) ? (args.checks as DiffPreviewCheck[]) : [],
          });
          return { result };
        } catch (err) {
          return problemOutcome(err);
        }
      },
    },
    {
      tool: {
        name: 'builder.list_deployments',
        description: 'List tracked Plane 2 deployments and their current verification/approval/promotion state.',
        inputSchema: { type: 'object', properties: {} },
      },
      call: async () => {
        try {
          const deployments = await controlPlane.listDeployments(principal);
          return { result: { deployments } };
        } catch (err) {
          return problemOutcome(err);
        }
      },
    },
    {
      tool: {
        name: 'builder.get_deployment',
        description: 'Fetch one Plane 2 deployment record by ID.',
        inputSchema: {
          type: 'object',
          required: ['deploymentId'],
          properties: { deploymentId: { type: 'string' } },
        },
      },
      call: async args => {
        try {
          const deployment = await controlPlane.getDeployment(principal, String(args.deploymentId ?? ''));
          if (!deployment) {
            return problemOutcome(new BuilderError(404, 'deployment_not_found', `deployment ${String(args.deploymentId ?? '')} not found`));
          }
          return { result: { deployment } };
        } catch (err) {
          return problemOutcome(err);
        }
      },
    },
  ];

  return {
    list: () => tools.map(t => t.tool),
    call: async (name, args) => {
      const entry = tools.find(t => t.tool.name === name);
      if (!entry) {
        return {
          problem: {
            type: 'about:blank',
            title: 'not_found',
            status: 404,
            code: 'not_found',
            detail: `unknown Plane 2 builder tool ${name}`,
          },
        };
      }
      return entry.call(args);
    },
  };
}

export interface BuilderRoutesOptions {
  /** Authenticates the incoming HTTP request into a Principal (human session or Plane 2 Builder token). */
  readonly authenticate: (request: Request) => Promise<Principal | null> | Principal | null;
  /** Route prefix — kept strictly separate from Plane 1 (`/api/agent-endpoint/*`). Defaults to `'/api/builder'`. */
  readonly prefix?: string;
}

function jsonResponse(status: number, body: unknown): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'content-type': 'application/json' },
  });
}

function errorResponse(err: unknown): Response {
  if (err instanceof PlaneEscalationError || err instanceof BuilderError) {
    return jsonResponse(err.status, {
      type: 'about:blank',
      title: err.code,
      status: err.status,
      code: err.code,
      detail: err.message,
    });
  }
  const detail = err instanceof Error ? err.message : String(err);
  return jsonResponse(500, {
    type: 'about:blank',
    title: 'internal_error',
    status: 500,
    code: 'internal_error',
    detail,
  });
}

/**
 * HTTP route handler mounting the Plane 2 Builder Control Plane separately from Plane 1:
 * - `POST <prefix>/mcp` — Plane 2 Builder MCP endpoint (`platform.develop`)
 * - `GET  <prefix>/deployments` — list deployments
 * - `GET  <prefix>/deployments/:id` — get deployment
 * - `POST <prefix>/deployments/:id/promote` — human-admin-only SHA-pinned Production promotion (`platform.deploy`)
 * - `POST <prefix>/deployments/:id/rollback` — human-admin-only 1-tap rollback (`platform.rollback` or `platform.deploy`)
 */
export function builderRoutes(
  controlPlane: BuilderControlPlane,
  options: BuilderRoutesOptions,
): (request: Request) => Promise<Response | null> {
  const prefix = (options.prefix ?? '/api/builder').replace(/\/+$/u, '');

  return async (req: Request): Promise<Response | null> => {
    const pathname = new URL(req.url).pathname;
    if (pathname !== prefix && !pathname.startsWith(`${prefix}/`)) return null;
    const rest = pathname.slice(prefix.length).replace(/^\/+/u, '');

    try {
      const principal = await options.authenticate(req);

      if (rest === 'mcp' && req.method === 'POST') {
        const caller = requirePlane2Caller(principal, PLATFORM_PERMISSIONS.develop);
        const toolSet = createBuilderMcpToolSet(controlPlane, caller);
        return serveMcp(req, toolSet, {
          serverInfo: { name: 'superschematic-builder', version: '1' },
          caller: caller.subject,
        });
      }

      if (rest === 'deployments' && req.method === 'GET') {
        const deployments = await controlPlane.listDeployments(principal);
        return jsonResponse(200, { deployments });
      }

      const deployMatch = /^deployments\/([^/]+)(?:\/(promote|rollback))?$/u.exec(rest);
      if (deployMatch) {
        const deploymentId = decodeURIComponent(deployMatch[1]!);
        const verb = deployMatch[2];
        if (!verb && req.method === 'GET') {
          const deployment = await controlPlane.getDeployment(principal, deploymentId);
          if (!deployment) {
            return jsonResponse(404, {
              type: 'about:blank',
              title: 'deployment_not_found',
              status: 404,
              code: 'deployment_not_found',
              detail: `deployment ${deploymentId} not found`,
            });
          }
          return jsonResponse(200, { deployment });
        }
        if (verb === 'promote' && req.method === 'POST') {
          const body = (await req.json().catch(() => ({}))) as Record<string, unknown>;
          const result = await controlPlane.promoteDeployment(principal, {
            deploymentId,
            ...(typeof body.commitSha === 'string' ? { commitSha: body.commitSha } : {}),
            ...(typeof body.migrationHash === 'string' ? { migrationHash: body.migrationHash } : {}),
            ...(typeof body.pinHash === 'string' ? { pinHash: body.pinHash } : {}),
            ...(typeof body.requireSubmittedAction === 'boolean' ? { requireSubmittedAction: body.requireSubmittedAction } : {}),
          });
          return jsonResponse(200, result);
        }
        if (verb === 'rollback' && req.method === 'POST') {
          const body = (await req.json().catch(() => ({}))) as Record<string, unknown>;
          const result = await controlPlane.rollbackDeployment(principal, {
            deploymentId,
            ...(typeof body.reason === 'string' ? { reason: body.reason } : {}),
          });
          return jsonResponse(200, result);
        }
      }

      return jsonResponse(404, {
        type: 'about:blank',
        title: 'not_found',
        status: 404,
        code: 'not_found',
        detail: `no Plane 2 Builder route ${req.method} ${pathname}`,
      });
    } catch (err) {
      return errorResponse(err);
    }
  };
}
