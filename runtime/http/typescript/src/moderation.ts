import { covers, unwrapPrincipal, type Authenticator, type Principal } from './auth.js';
import type { MemoryStore, Ref, Subscription } from './memorystore.js';
import type { RequestContext } from './operation.js';
import { decodeCursor, encodeCursor, refusedCursor, type Page, type PageRequest } from './page.js';
import { NotFoundError, heldQuery, ormDialect, ormTenantScope } from './orm.js';
import { HttpProblem, badRequest, conflict, forbidden, internal, notFound, unauthorized } from './problem.js';
import { NoTenantError } from './tenancy.js';
import { base62UUID, hyphenateUUID, isHyphenatedUUID, uuidFromDb, uuidToDb, uuidValue } from './uuid.js';

/*
Composable moderation runtime (#931):
1. Identity-seam enforcement (`moderationAuthenticator`): checks active
   unexpired, unrevoked restrictions in `@moderation("restrictions")` for both
   `principal.subject` and `principal.actingFor.subject` (so an agent acting for
   a restricted user inherits the restriction).
   - `ban` -> 403 `account_banned` `{ reason, expiresAt: null }` on every route
     (REST, behavior ops, MCP, subscriptions), allowing only explicit
     status/logout paths.
   - `timeout` -> allows `GET`/`HEAD`/`OPTIONS`, rejects mutating HTTP methods,
     mutating behavior ops, and mutating MCP tools with 403 `account_timed_out`
     `{ reason, expiresAt }`.
2. Hierarchy guardrails: a moderator cannot ban/timeout an owner or peer
   moderator unless holding an explicit `ownerPermission` (403
   `cannot_restrict_peer_or_owner`).
3. Atomic moderation operations (`createModeration` + `moderationOperation`):
   - `POST /api/<table>/{id}/report` (authenticated reader only, 404 if row is
     not visible, 409 `duplicate_report` on duplicate open report, never leaks
     existing reports).
   - `GET /api/moderation/queue` (moderator-only grouped open reports + author
     restriction history).
   - `POST /api/moderation/act` (atomic `dismiss | remove | timeout | ban |
     escalate` + immutable `@moderation("audit")` entry + durable
     `@moderation("escalations")` queue record with frozen target snapshot +
     best-effort post-commit `MemoryStore` ban revocation & `@notifier` notices
     that never block or roll back enforcement).
*/

export const ModerationErrorCode = {
  ACCOUNT_BANNED: 'account_banned',
  ACCOUNT_TIMED_OUT: 'account_timed_out',
  CANNOT_RESTRICT_PEER_OR_OWNER: 'cannot_restrict_peer_or_owner',
  DUPLICATE_REPORT: 'duplicate_report',
} as const;

export type RestrictionKind = 'timeout' | 'ban';
export type ModerationAction = 'dismiss' | 'remove' | 'timeout' | 'ban' | 'escalate';
export type ModerationOperationKind = 'report' | 'moderationQueue' | 'moderationAct';

/** Active restriction resolved at the identity seam. */
export interface ActiveRestriction {
  readonly id: string;
  readonly scopeId: string;
  readonly principalId: string;
  readonly kind: RestrictionKind;
  readonly sanitizedReason: string;
  readonly expiresAt: string | null;
}

/** Revocation payload published on MemoryStore when a ban lands. */
export interface BanRevocationEvent {
  readonly kind: 'ban';
  readonly principalId: string;
  readonly scopeId: string;
  readonly reason: string;
  readonly revokedAt: string;
}

/** MemoryStore channel Ref used for moderation ban revocations. */
export const MODERATION_REVOCATION_REF: Ref = {
  declaration: 'moderation.revocations',
  name: 'moderation:revocations',
};

const READ_ONLY_METHODS = new Set(['GET', 'HEAD', 'OPTIONS']);

const DEFAULT_ALLOW_WHEN_BANNED: readonly string[] = [
  '/auth/logout',
  '/auth/me',
  '/auth/status',
  '/moderation/status',
];

const DEFAULT_MCP_PATHS: readonly string[] = ['/api/mcp'];

/** WeakMap carrying an active timeout from moderationAuthenticator to bridged in-process routes (such as MCP tools/call). */
const activeRestrictions = new WeakMap<Principal, ActiveRestriction>();

export function attachModerationRestriction(principal: Principal, restriction: ActiveRestriction): void {
  activeRestrictions.set(unwrapPrincipal(principal), restriction);
}

export function activeModerationRestrictionOf(principal: Principal | null | undefined): ActiveRestriction | undefined {
  if (!principal) return undefined;
  return activeRestrictions.get(unwrapPrincipal(principal));
}

export function accountBannedProblem(reason: string): HttpProblem {
  return new HttpProblem(403, reason || 'Account is banned', {
    code: ModerationErrorCode.ACCOUNT_BANNED,
    details: { reason, expiresAt: null },
  });
}

export function accountTimedOutProblem(reason: string, expiresAt: string): HttpProblem {
  return new HttpProblem(403, reason || 'Account is timed out', {
    code: ModerationErrorCode.ACCOUNT_TIMED_OUT,
    details: { reason, expiresAt },
  });
}

export function cannotRestrictPeerOrOwnerProblem(detail = 'Cannot restrict a peer moderator or owner'): HttpProblem {
  return new HttpProblem(403, detail, {
    code: ModerationErrorCode.CANNOT_RESTRICT_PEER_OR_OWNER,
  });
}

function matchesSuffix(path: string, suffixes: readonly string[]): boolean {
  const clean = path.split('?')[0] ?? path;
  return suffixes.some(suffix => clean === suffix || clean.endsWith(suffix));
}

function isReadOnlyMethod(method: string): boolean {
  return READ_ONLY_METHODS.has(method.toUpperCase());
}

/**
 * Enforces an attached moderation restriction on a request context (used by
 * hono.ts so bridged in-process calls such as MCP `tools/call` reject mutating
 * tools for timed-out callers and all tools for banned callers).
 */
export function enforceAttachedModeration(
  principal: Principal | null,
  method: string,
  path: string,
  allowWhenBanned: readonly string[] = DEFAULT_ALLOW_WHEN_BANNED,
  mcpPaths: readonly string[] = DEFAULT_MCP_PATHS
): void {
  const active = activeModerationRestrictionOf(principal);
  if (!active) return;
  if (active.kind === 'ban') {
    if (!matchesSuffix(path, allowWhenBanned)) {
      throw accountBannedProblem(active.sanitizedReason);
    }
    return;
  }
  if (active.kind === 'timeout') {
    if (isReadOnlyMethod(method) || matchesSuffix(path, allowWhenBanned) || matchesSuffix(path, mcpPaths)) {
      return;
    }
    throw accountTimedOutProblem(active.sanitizedReason, active.expiresAt ?? '');
  }
}

/** Function that returns the highest-priority active restriction for any of `subjects`. */
export type RestrictionReader = (
  subjects: readonly string[],
  scopeId: string,
  now: Date
) => Promise<ActiveRestriction | null>;

/** Extracts the subjects to check for a principal: itself and whom it acts for (if any). */
export function restrictionSubjects(principal: Principal): string[] {
  const out: string[] = [];
  if (principal.subject) out.push(principal.subject);
  if (principal.actingFor?.subject && !out.includes(principal.actingFor.subject)) {
    out.push(principal.actingFor.subject);
  }
  return out;
}

/**
 * The texts a restriction may name subject by. A row holds a UUID author
 * hyphenated, which `act` writes as it reads it, and a subject holds the same
 * UUID in base62. So a subject is looked for as it is, and a UUID in its
 * other form too. A text that is only shaped as base62 keeps its spelling:
 * `007` and `7` are two subjects.
 */
function storedForms(subject: string): string[] {
  const id = uuidValue(subject);
  if (id === undefined) return [subject];
  return [...new Set([subject, hyphenateUUID(id), ...(isHyphenatedUUID(subject) ? [base62UUID(id)] : [])])];
}

/** Options for `moderationAuthenticator`. */
export interface ModerationAuthenticatorOptions {
  /** Inner authenticator establishing the request's principal. */
  readonly inner: Authenticator;
  /** Generated ORM of a database with `@moderation("restrictions")`, used when `reader` is omitted. */
  readonly orm?: object;
  /** Custom restriction reader (overrides `orm`). */
  readonly reader?: RestrictionReader;
  /** Clock for expiry comparisons; `() => new Date()` by default. */
  readonly now?: () => Date;
  /** Extracts scope scope for a request; defaults to `principal.claims?.scopeId ?? ''`. */
  readonly scopeOf?: (ctx: RequestContext, principal: Principal) => string;
  /** Optional SQL dialect override; detected from `ormDialect(orm)` by default. */
  readonly dialect?: 'postgres' | 'sqlite';
  /** Path suffixes still allowed while banned (status/logout). */
  readonly allowWhenBanned?: readonly string[];
  /** MCP endpoint path suffixes allowed through the outer POST seam for timeouts (inner tool calls are still enforced). */
  readonly mcpPaths?: readonly string[];
}

interface ModerationTableDef {
  readonly table: string;
  readonly moderation?: 'reports' | 'restrictions' | 'audit' | 'escalations';
  readonly key?: string;
  readonly tenantScoped?: boolean;
  readonly tenantColumn?: string;
  readonly columns?: readonly { readonly name?: string; readonly field: string; readonly column: string; readonly key?: boolean; readonly uuid?: boolean }[];
  readonly moderationConfig?: {
    readonly reasons: readonly string[];
    readonly moderatorPermission: string;
    readonly escalatePermission: string;
    readonly ownerPermission?: string;
    readonly tombstoneField: string;
    readonly authorField: string;
  };
}

interface OrmShape {
  asSystem(): OrmShape;
  as?(principal: Principal): OrmShape;
  query(text: string, values: readonly unknown[]): Promise<{ rows: Record<string, unknown>[] }>;
  transaction?<T>(fn: (tx: OrmShape) => Promise<T>): Promise<T>;
  [key: string]: unknown;
}

function findModerationTable(orm: object, part: 'reports' | 'restrictions' | 'audit' | 'escalations'): { table: string; repo?: Record<string, unknown> } | undefined {
  for (const value of Object.values(orm)) {
    if (typeof value !== 'object' || value === null) continue;
    const def = (value as { def?: ModerationTableDef }).def;
    if (def?.moderation === part && def.table) {
      return { table: def.table, repo: value as Record<string, unknown> };
    }
  }
  return undefined;
}

/** Whether orm has a @moderation("restrictions") table, which ormRestrictionReader reads. */
export function hasRestrictions(orm: object): boolean {
  return findModerationTable(orm, 'restrictions') !== undefined;
}

function findTableByType(orm: object, typeName: string): { table: string; def: ModerationTableDef; repo: Record<string, unknown> } | undefined {
  for (const [prop, value] of Object.entries(orm)) {
    if (typeof value !== 'object' || value === null) continue;
    const def = (value as { def?: ModerationTableDef & { type?: string; name?: string } }).def;
    if (!def?.table) continue;
    if (def.type === typeName || def.name === typeName || prop.toLowerCase() === typeName.toLowerCase()) {
      return { table: def.table, def, repo: value as Record<string, unknown> };
    }
  }
  return undefined;
}

function quoteIdent(name: string): string {
  return `"${name.replace(/"/g, '""')}"`;
}

/** The tenant's column of a table of orm's, quoted, and the tenant orm is in, bound or ambient. */
interface TableTenant {
  readonly column: string;
  readonly id: string | undefined;
}

/**
 * The tenant a statement over a table, by its SQL name, keeps to (#923);
 * undefined for a table that is no tenant's. A caller is authenticated
 * here, so with no tenant resolved a statement never bypasses row-level
 * security, which then shows it no row: a bypass would hold a caller to
 * another tenant's restriction.
 */
function tenantOf(orm: object, table: string): TableTenant | undefined {
  for (const value of Object.values(orm)) {
    const def = (value as { def?: ModerationTableDef } | null | undefined)?.def;
    if (def?.table !== table) continue;
    if (!def.tenantScoped) return undefined;
    return { column: quoteIdent(def.tenantColumn ?? 'tenant_id'), id: ormTenantScope(orm).tenant?.tenantId };
  }
  return undefined;
}

/** The condition that keeps a statement to its table's tenant, whose id it adds to params; none for a table that is no tenant's or with no tenant resolved. */
function andTenant(orm: object, table: string, dialect: 'postgres' | 'sqlite', params: unknown[]): string {
  const tenant = tenantOf(orm, table);
  if (tenant?.id === undefined) return '';
  params.push(tenant.id);
  return ` AND ${tenant.column} = ${dialect === 'sqlite' ? '?' : `$${params.length}`}`;
}

function toIsoString(value: unknown): string | null {
  if (value === null || value === undefined) return null;
  if (value instanceof Date) return value.toISOString();
  return String(value);
}

function parseTimestampMs(value: unknown): number | null {
  if (value === null || value === undefined) return null;
  if (value instanceof Date) return value.getTime();
  if (typeof value === 'number') return value;
  const parsed = Date.parse(String(value));
  return Number.isNaN(parsed) ? null : parsed;
}

/**
 * Builds a `RestrictionReader` over a generated ORM (Postgres or SQLite)
 * containing a `@moderation("restrictions")` table.
 */
export function ormRestrictionReader(
  orm: object,
  explicitTable?: string,
  explicitDialect?: 'postgres' | 'sqlite'
): RestrictionReader {
  const tableName = explicitTable ?? findModerationTable(orm, 'restrictions')?.table;
  if (!tableName) {
    throw new TypeError('moderationAuthenticator: the ORM has no @moderation("restrictions") table');
  }
  const dialect = explicitDialect ?? ormDialect(orm);
  return async (subjects, scopeId, now) => {
    if (subjects.length === 0) return null;
    const principals = [...new Set(subjects.flatMap(storedForms))];
    const nowIso = now.toISOString();
    const nowMs = now.getTime();
    const table = quoteIdent(tableName);

    let rows: Record<string, unknown>[];
    if (dialect === 'sqlite') {
      const placeholders = principals.map(() => '?').join(', ');
      const sql = `SELECT id, scope_id, principal_id, kind, sanitized_reason, starts_at, expires_at, revoked_at FROM ${table} WHERE principal_id IN (${placeholders}) AND revoked_at IS NULL AND (scope_id = '' OR scope_id = ?)`;
      const params: unknown[] = [...principals, scopeId];
      const result = await heldQuery(orm, sql + andTenant(orm, tableName, dialect, params), params);
      rows = result.rows;
    } else {
      const sql = `SELECT id, scope_id, principal_id, kind, sanitized_reason, starts_at, expires_at, revoked_at FROM ${table} WHERE principal_id = ANY($1::text[]) AND revoked_at IS NULL AND starts_at <= $2::timestamptz AND (expires_at IS NULL OR expires_at > $2::timestamptz) AND (scope_id = '' OR scope_id = $3)`;
      const params: unknown[] = [principals, nowIso, scopeId];
      const result = await heldQuery(orm, sql + andTenant(orm, tableName, dialect, params), params);
      rows = result.rows;
    }

    let best: ActiveRestriction | null = null;
    for (const row of rows) {
      if (row.revoked_at !== null && row.revoked_at !== undefined) continue;
      const startsMs = parseTimestampMs(row.starts_at);
      if (startsMs !== null && startsMs > nowMs) continue;
      const expiresMs = parseTimestampMs(row.expires_at);
      if (expiresMs !== null && expiresMs <= nowMs) continue;
      const kind = row.kind === 'ban' ? 'ban' : 'timeout';
      const candidate: ActiveRestriction = {
        id: String(row.id ?? ''),
        scopeId: String(row.scope_id ?? ''),
        principalId: String(row.principal_id ?? ''),
        kind,
        sanitizedReason: String(row.sanitized_reason ?? ''),
        expiresAt: kind === 'ban' ? null : toIsoString(row.expires_at),
      };
      if (!best || (candidate.kind === 'ban' && best.kind !== 'ban')) {
        best = candidate;
      } else if (
        candidate.kind === 'timeout' &&
        best.kind === 'timeout' &&
        (parseTimestampMs(candidate.expiresAt) ?? 0) > (parseTimestampMs(best.expiresAt) ?? 0)
      ) {
        best = candidate;
      }
    }
    return best;
  };
}

/**
 * Identity-seam authenticator wrapper (#931): establishes the principal via
 * `inner`, then checks active moderation restrictions for both
 * `principal.subject` and `principal.actingFor.subject`.
 */
export function moderationAuthenticator(options: ModerationAuthenticatorOptions): Authenticator {
  const { inner } = options;
  const reader = options.reader ?? (options.orm ? ormRestrictionReader(options.orm, undefined, options.dialect) : undefined);
  if (!reader) {
    throw new TypeError('moderationAuthenticator requires either `orm` or `reader`');
  }
  const now = options.now ?? (() => new Date());
  const allowWhenBanned = options.allowWhenBanned ?? DEFAULT_ALLOW_WHEN_BANNED;
  const mcpPaths = options.mcpPaths ?? DEFAULT_MCP_PATHS;
  const scopeOf =
    options.scopeOf ??
    ((_ctx, principal) => {
      const claim = principal.claims?.scopeId;
      return typeof claim === 'string' ? claim : '';
    });

  const authenticate = async (ctx: RequestContext): Promise<Principal | null> => {
    const principal = await inner(ctx);
    if (principal === null) return null;
    const subjects = restrictionSubjects(principal);
    if (subjects.length === 0) return principal;

    const scopeId = scopeOf(ctx, principal);
    const active = await reader(subjects, scopeId, now());
    if (!active) {
      activeRestrictions.delete(unwrapPrincipal(principal));
      return principal;
    }

    attachModerationRestriction(principal, active);

    if (active.kind === 'ban') {
      if (!matchesSuffix(ctx.path, allowWhenBanned)) {
        throw accountBannedProblem(active.sanitizedReason);
      }
      return principal;
    }

    // Timeout: allow reads, allow status/logout, allow outer /api/mcp (inner
    // mutating tools are rejected by enforceAttachedModeration).
    if (isReadOnlyMethod(ctx.method) || matchesSuffix(ctx.path, allowWhenBanned) || matchesSuffix(ctx.path, mcpPaths)) {
      return principal;
    }
    throw accountTimedOutProblem(active.sanitizedReason, active.expiresAt ?? '');
  };

  return inner.readsAuthorization ? Object.assign(authenticate, { readsAuthorization: true }) : authenticate;
}

/** Publishes a ban revocation signal on MemoryStore (best-effort, never throws). */
export async function publishBanRevocation(
  store: MemoryStore | undefined,
  event: BanRevocationEvent,
  onError?: (err: unknown) => void
): Promise<void> {
  if (!store || !store.available()) return;
  try {
    const data = new TextEncoder().encode(JSON.stringify(event));
    await store.publish(MODERATION_REVOCATION_REF, data);
  } catch (err) {
    onError?.(err);
  }
}

/** Subscribes to ban revocation signals on MemoryStore. */
export async function subscribeBanRevocations(
  store: MemoryStore,
  handler: (event: BanRevocationEvent) => void | Promise<void>
): Promise<Subscription> {
  return store.subscribe(MODERATION_REVOCATION_REF, async data => {
    const text = new TextDecoder().decode(data);
    const parsed = JSON.parse(text) as BanRevocationEvent;
    await handler(parsed);
  });
}

/** Input to `checkRestrictionHierarchy`. */
export interface HierarchyCheckInput {
  readonly actor: Principal;
  readonly targetPrincipalId: string;
  readonly targetPermissions: readonly string[];
  readonly moderatorPermission: string;
  readonly ownerPermission?: string;
}

/**
 * Enforces moderation hierarchy guardrails (#931):
 * - A moderator cannot restrict themselves.
 * - A moderator cannot restrict a peer moderator (holding `moderatorPermission`)
 *   or an owner (holding `ownerPermission` or `"owner"` / `"*"` authority)
 *   unless the actor holds `ownerPermission` and the target is not an owner.
 */
export function checkRestrictionHierarchy(input: HierarchyCheckInput): void {
  const { actor, targetPrincipalId, targetPermissions, moderatorPermission, ownerPermission } = input;
  if (storedForms(actor.subject).includes(targetPrincipalId)) {
    throw cannotRestrictPeerOrOwnerProblem('A moderator cannot restrict themselves');
  }
  const targetIsOwner =
    (ownerPermission !== undefined && targetPermissions.some(p => covers(p, ownerPermission))) ||
    targetPermissions.includes('owner');
  const targetIsModerator = targetPermissions.some(p => covers(p, moderatorPermission));

  if (targetIsOwner) {
    throw cannotRestrictPeerOrOwnerProblem('Cannot restrict an owner');
  }
  if (targetIsModerator) {
    const actorIsOwner =
      ownerPermission !== undefined && actor.permissions.some(p => covers(p, ownerPermission));
    if (!actorIsOwner) {
      throw cannotRestrictPeerOrOwnerProblem('Cannot restrict a peer moderator without owner permission');
    }
  }
}

/** Minimal notifier interface for best-effort closed-loop moderation notices. */
export interface ModerationNotifier {
  raise?(
    event: {
      readonly kind: 'moderation.restricted' | 'moderation.reportResolved';
      readonly recipient: string;
      readonly payload: Readonly<Record<string, unknown>>;
    }
  ): Promise<void>;
  notify?(
    kind: 'moderation.restricted' | 'moderation.reportResolved',
    recipient: string,
    payload: Readonly<Record<string, unknown>>
  ): Promise<void>;
}

/** Metadata describing one reportable table registered with the moderation service. */
export interface ModerationTargetConfig {
  readonly table: string;
  readonly sqlTable: string;
  readonly keyColumn?: string;
  readonly reasons: readonly string[];
  readonly moderatorPermission: string;
  readonly escalatePermission?: string;
  readonly ownerPermission?: string;
  readonly tombstoneField: string;
  readonly tombstoneColumn?: string;
  readonly authorField: string;
  readonly authorColumn?: string;
}

/** Options for `createModeration`. */
export interface CreateModerationOptions {
  readonly orm: object;
  /** Reportable table configurations, keyed by table type name (e.g. `Post`). */
  readonly targets?: Readonly<Record<string, ModerationTargetConfig>>;
  /** Optional explicit SQL table names overriding ORM metadata discovery. */
  readonly tables?: {
    readonly reports?: string;
    readonly restrictions?: string;
    readonly audit?: string;
    readonly escalations?: string;
  };
  /** Optional permission lookup for target principals (required for peer/owner hierarchy guardrail). */
  readonly permissionsOf?: (principalId: string, scopeId: string) => Promise<readonly string[]>;
  /** Optional visibility check confirming caller can read the target row (returns row object or null). */
  readonly readTarget?: (
    as: Principal,
    targetType: string,
    targetId: string
  ) => Promise<Record<string, unknown> | null>;
  /** Optional notifier for best-effort post-commit closed-loop notices. */
  readonly notifier?: ModerationNotifier;
  /** Optional MemoryStore for publishing ban revocation signals. */
  readonly memoryStore?: MemoryStore;
  /** Optional SQL dialect override; detected from `ormDialect(orm)` by default. */
  readonly dialect?: 'postgres' | 'sqlite';
  /** Optional clock; `() => new Date()` by default. */
  readonly now?: () => Date;
  /** Optional logger for swallowed best-effort notice/revocation errors. */
  readonly onBestEffortError?: (phase: 'notifier' | 'revocation', err: unknown) => void;
}

export interface ReportReceipt {
  readonly reportId: string;
  readonly status: 'open';
}

export interface QueueReportEntry {
  readonly id: string;
  readonly reporterId: string;
  readonly reason: string;
  readonly note?: string;
  readonly createdAt: string;
}

export interface ModerationQueueItem {
  readonly targetType: string;
  readonly targetId: string;
  readonly targetAuthorId?: string;
  readonly reportCount: number;
  readonly latestReportedAt: string;
  readonly reasons: readonly string[];
  readonly reports: readonly QueueReportEntry[];
  readonly authorHistory: {
    readonly priorRestrictionsCount: number;
    readonly activeRestrictionKind?: string;
    readonly activeRestrictionExpiresAt?: string;
  };
}

export interface ModerationActInput {
  readonly targetType: string;
  readonly targetId: string;
  readonly reportIds?: readonly string[];
  readonly action: ModerationAction;
  readonly durationSeconds?: number;
  readonly sanitizedReason: string;
  readonly internalNote?: string;
}

export interface ModerationActResult {
  readonly decisionId: string;
  readonly action: ModerationAction;
  readonly targetType: string;
  readonly targetId: string;
  readonly resolvedReportIds: readonly string[];
  readonly restrictionId?: string;
  readonly expiresAt?: string;
  readonly escalationId?: string;
}

export interface ModerationService {
  readonly restrictionReader: RestrictionReader;
  report(
    as: Principal,
    input: { readonly targetType: string; readonly targetId: string; readonly reason: string; readonly note?: string; readonly scopeId?: string }
  ): Promise<ReportReceipt>;
  queue(
    as: Principal,
    options?: { readonly targetType?: string; readonly scopeId?: string; readonly limit?: number; readonly offset?: number }
  ): Promise<readonly ModerationQueueItem[]>;
  act(
    as: Principal,
    input: ModerationActInput & { readonly scopeId?: string }
  ): Promise<ModerationActResult>;
}

function camelToSnake(name: string): string {
  return name.replace(/([a-z0-9])([A-Z])/g, '$1_$2').toLowerCase();
}

function randomUuid(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return crypto.randomUUID();
  }
  const bytes = new Uint8Array(16);
  for (let i = 0; i < 16; i++) bytes[i] = Math.floor(Math.random() * 256);
  bytes[6] = (bytes[6]! & 0x0f) | 0x40;
  bytes[8] = (bytes[8]! & 0x3f) | 0x80;
  const hex = [...bytes].map(b => b.toString(16).padStart(2, '0')).join('');
  return `${hex.slice(0, 8)}-${hex.slice(8, 12)}-${hex.slice(12, 16)}-${hex.slice(16, 20)}-${hex.slice(20)}`;
}

function isUniqueConstraintError(err: unknown): boolean {
  if (!err || typeof err !== 'object') return false;
  const rec = err as { code?: unknown; message?: unknown };
  if (rec.code === '23505' || rec.code === 'SQLITE_CONSTRAINT_UNIQUE' || rec.code === 'SQLITE_CONSTRAINT') {
    return true;
  }
  if (typeof rec.message === 'string' && /unique constraint/i.test(rec.message)) {
    return true;
  }
  return false;
}

function scopeOfPrincipal(principal: Principal, explicit?: string): string {
  if (explicit !== undefined) return explicit;
  const claim = principal.claims?.scopeId;
  return typeof claim === 'string' ? claim : '';
}

function hasPermission(principal: Principal, permission: string): boolean {
  return principal.permissions.some(granted => covers(granted, permission));
}

/**
 * Creates a moderation service wired over an ORM with `@moderation(...)` tables.
 */
export function createModeration(options: CreateModerationOptions): ModerationService {
  const { orm } = options;
  const dialect = options.dialect ?? ormDialect(orm);
  const now = options.now ?? (() => new Date());

  const reportsTable = options.tables?.reports ?? findModerationTable(orm, 'reports')?.table;
  const restrictionsTable = options.tables?.restrictions ?? findModerationTable(orm, 'restrictions')?.table;
  const auditTable = options.tables?.audit ?? findModerationTable(orm, 'audit')?.table;
  const escalationsTable = options.tables?.escalations ?? findModerationTable(orm, 'escalations')?.table;

  if (!reportsTable || !restrictionsTable || !auditTable) {
    throw new TypeError('createModeration requires @moderation("reports"), @moderation("restrictions"), and @moderation("audit") tables');
  }

  const targets = new Map<string, ModerationTargetConfig>();
  if (options.targets) {
    for (const [k, v] of Object.entries(options.targets)) targets.set(k, v);
  }
  for (const value of Object.values(orm)) {
    if (typeof value !== 'object' || value === null) continue;
    const def = (value as { def?: ModerationTableDef & { type?: string } }).def;
    if (def?.type && def.moderationConfig && !targets.has(def.type)) {
      targets.set(def.type, {
        table: def.type,
        sqlTable: def.table,
        keyColumn: def.key ?? 'id',
        reasons: def.moderationConfig.reasons,
        moderatorPermission: def.moderationConfig.moderatorPermission,
        escalatePermission: def.moderationConfig.escalatePermission,
        ownerPermission: def.moderationConfig.ownerPermission,
        tombstoneField: def.moderationConfig.tombstoneField,
        authorField: def.moderationConfig.authorField,
      });
    }
  }

  const reader = ormRestrictionReader(orm, restrictionsTable, dialect);

  const ph = (index: number): string => (dialect === 'sqlite' ? '?' : `$${index}`);

  /** Inserts a row by its columns into a table, in the tenant orm is in where the table is a tenant's. */
  const insertRow = async (db: object, table: string, row: Readonly<Record<string, unknown>>): Promise<void> => {
    const columns = Object.keys(row);
    const values = Object.values(row);
    const tenant = tenantOf(orm, table);
    if (tenant) {
      if (tenant.id === undefined) throw new NoTenantError(`moderation: inserting into the tenant-scoped table ${table} requires an active TenantContext`);
      columns.push(tenant.column);
      values.push(tenant.id);
    }
    await heldQuery(db, `INSERT INTO ${quoteIdent(table)} (${columns.join(', ')}) VALUES (${values.map((_, i) => ph(i + 1)).join(', ')})`, values);
  };

  /** Whether a target's key is a UUID, as its table's definition says; a table keyed by a text may hold a key only shaped as one. */
  const keyedByUUID = (targetType: string): boolean =>
    findTableByType(orm, targetType)?.def.columns?.some(column => column.key && column.uuid) ?? false;

  /** The key targetId names, as the target's column holds it: a UUID hyphenated. Undefined for a text no row of the target may have as its key. */
  const targetKey = (targetType: string, targetId: string): string | undefined => {
    if (!keyedByUUID(targetType)) return targetId;
    return uuidValue(targetId) === undefined ? undefined : uuidToDb(targetId);
  };

  /** The author a target's row names, as its column holds it: a repository's row holds a UUID in base62. */
  const authorOf = (targetCfg: ModerationTargetConfig, row: Record<string, unknown>): string | null => {
    const authorCol = targetCfg.authorColumn ?? camelToSnake(targetCfg.authorField);
    const raw = row[targetCfg.authorField] ?? row[authorCol] ?? null;
    if (raw === null) return null;
    const author = String(raw);
    const held = findTableByType(orm, targetCfg.table)?.def.columns?.some(column => column.uuid && (column.name === targetCfg.authorField || column.column === authorCol));
    return held && uuidValue(author) !== undefined ? uuidToDb(author) : author;
  };

  const readTargetRow = async (
    as: Principal,
    targetType: string,
    targetId: string,
    enforceVisibility: boolean
  ): Promise<Record<string, unknown> | null> => {
    if (enforceVisibility && options.readTarget) {
      return options.readTarget(as, targetType, targetId);
    }
    const key = targetKey(targetType, targetId);
    if (key === undefined) return null;
    const targetCfg = targets.get(targetType);
    const found = findTableByType(orm, targetType);
    if (enforceVisibility && found?.repo) {
      const scopedOrm = (orm as OrmShape).as ? (orm as OrmShape).as!(as) : (orm as OrmShape);
      const scopedFound = findTableByType(scopedOrm, targetType);
      const repo = scopedFound?.repo as
        | { findById?(id: unknown): Promise<Record<string, unknown> | null>; getOne?(id: unknown): Promise<Record<string, unknown>> }
        | undefined;
      if (typeof repo?.findById === 'function') return await repo.findById(key);
      // A generated repository refuses a row its caller may not see as one that is not there.
      if (typeof repo?.getOne === 'function') {
        try {
          return await repo.getOne(key);
        } catch (err) {
          if (err instanceof NotFoundError) return null;
          throw err;
        }
      }
    }
    const sqlTable = targetCfg?.sqlTable ?? found?.table;
    if (!sqlTable) return null;
    const keyCol = targetCfg?.keyColumn ?? found?.def.key ?? 'id';
    const params: unknown[] = [key];
    const { rows } = await heldQuery(
      orm,
      `SELECT * FROM ${quoteIdent(sqlTable)} WHERE ${quoteIdent(keyCol)} = ${ph(1)}${andTenant(orm, sqlTable, dialect, params)} LIMIT 1`,
      params
    );
    return rows[0] ?? null;
  };

  const resolvePermissions = async (principalId: string, scopeId: string): Promise<readonly string[]> => {
    if (options.permissionsOf) {
      return options.permissionsOf(principalId, scopeId);
    }
    return [];
  };

  const dispatchNotice = async (
    kind: 'moderation.restricted' | 'moderation.reportResolved',
    recipient: string,
    payload: Readonly<Record<string, unknown>>
  ): Promise<void> => {
    if (!options.notifier) return;
    try {
      if (typeof options.notifier.notify === 'function') {
        await options.notifier.notify(kind, recipient, payload);
      } else if (typeof options.notifier.raise === 'function') {
        await options.notifier.raise({ kind, recipient, payload });
      }
    } catch (err) {
      options.onBestEffortError?.('notifier', err);
    }
  };

  const report: ModerationService['report'] = async (as, input) => {
    if (!as.subject) throw unauthorized('Authentication required');
    const targetCfg = targets.get(input.targetType);
    if (!targetCfg) throw notFound(`Unknown reportable target ${input.targetType}`);
    if (!targetCfg.reasons.includes(input.reason)) {
      throw badRequest(`Invalid moderation reason "${input.reason}"`);
    }

    // Confirm caller can read the target row; if not, 404 (never confirm existence).
    const row = await readTargetRow(as, input.targetType, input.targetId, true);
    if (!row) {
      throw notFound(`${input.targetType} ${input.targetId} not found`);
    }

    const targetAuthorId = authorOf(targetCfg, row);
    const scopeId = scopeOfPrincipal(as, input.scopeId);
    const reportId = randomUuid();
    const nowIso = now().toISOString();

    try {
      await insertRow(orm, reportsTable, {
        id: reportId,
        scope_id: scopeId,
        target_type: input.targetType,
        target_id: input.targetId,
        target_author_id: targetAuthorId,
        reporter_id: as.subject,
        reason: input.reason,
        note: input.note ?? null,
        status: 'open',
        created_at: nowIso,
      });
    } catch (err) {
      if (isUniqueConstraintError(err)) {
        throw conflict('You already have an open report on this item', {
          code: ModerationErrorCode.DUPLICATE_REPORT,
        });
      }
      throw err;
    }

    return { reportId, status: 'open' };
  };

  const queue: ModerationService['queue'] = async (as, opts = {}) => {
    const reqPerm = opts.targetType
      ? targets.get(opts.targetType)?.moderatorPermission
      : [...targets.values()][0]?.moderatorPermission;
    if (reqPerm && !hasPermission(as, reqPerm)) {
      throw forbidden(`Insufficient permissions: requires ${reqPerm}`);
    }
    const scopeId = scopeOfPrincipal(as, opts.scopeId);
    const params: unknown[] = [scopeId, 'open'];
    let where = `scope_id = ${ph(1)} AND status = ${ph(2)}`;
    if (opts.targetType) {
      params.push(opts.targetType);
      where += ` AND target_type = ${ph(params.length)}`;
    }
    where += andTenant(orm, reportsTable, dialect, params);
    const { rows } = await heldQuery(
      orm,
      `SELECT id, target_type, target_id, target_author_id, reporter_id, reason, note, created_at FROM ${quoteIdent(reportsTable)} WHERE ${where} ORDER BY created_at DESC, id DESC`,
      params
    );

    const groups = new Map<
      string,
      {
        targetType: string;
        targetId: string;
        targetAuthorId?: string;
        latestReportedAt: string;
        reasons: Set<string>;
        reports: QueueReportEntry[];
      }
    >();

    for (const row of rows) {
      const targetType = String(row.target_type ?? '');
      const targetId = String(row.target_id ?? '');
      const key = `${targetType}\0${targetId}`;
      const createdAt = toIsoString(row.created_at) ?? '';
      let group = groups.get(key);
      if (!group) {
        group = {
          targetType,
          targetId,
          targetAuthorId: row.target_author_id ? String(row.target_author_id) : undefined,
          latestReportedAt: createdAt,
          reasons: new Set(),
          reports: [],
        };
        groups.set(key, group);
      }
      if (!group.targetAuthorId && row.target_author_id) {
        group.targetAuthorId = String(row.target_author_id);
      }
      const reason = String(row.reason ?? '');
      group.reasons.add(reason);
      group.reports.push({
        id: String(row.id ?? ''),
        reporterId: String(row.reporter_id ?? ''),
        reason,
        ...(row.note !== null && row.note !== undefined ? { note: String(row.note) } : {}),
        createdAt,
      });
    }

    const sorted = [...groups.values()].sort((a, b) =>
      b.latestReportedAt.localeCompare(a.latestReportedAt)
    );
    const offset = opts.offset ?? 0;
    const limit = opts.limit ?? sorted.length;
    const sliced = sorted.slice(offset, offset + limit);

    const nowDate = now();
    const result: ModerationQueueItem[] = [];
    for (const g of sliced) {
      let priorRestrictionsCount = 0;
      let activeRestrictionKind: string | undefined;
      let activeRestrictionExpiresAt: string | undefined;
      if (g.targetAuthorId) {
        const authors = storedForms(g.targetAuthorId);
        const histParams: unknown[] = [...authors, scopeId];
        const hist = await heldQuery(
          orm,
          `SELECT id, kind, expires_at, revoked_at, starts_at FROM ${quoteIdent(restrictionsTable)} WHERE principal_id IN (${authors.map((_, i) => ph(i + 1)).join(', ')}) AND (scope_id = '' OR scope_id = ${ph(authors.length + 1)})${andTenant(orm, restrictionsTable, dialect, histParams)}`,
          histParams
        );
        priorRestrictionsCount = hist.rows.length;
        const active = await reader([g.targetAuthorId], scopeId, nowDate);
        if (active) {
          activeRestrictionKind = active.kind;
          if (active.expiresAt) activeRestrictionExpiresAt = active.expiresAt;
        }
      }
      result.push({
        targetType: g.targetType,
        targetId: g.targetId,
        ...(g.targetAuthorId ? { targetAuthorId: g.targetAuthorId } : {}),
        reportCount: g.reports.length,
        latestReportedAt: g.latestReportedAt,
        reasons: [...g.reasons],
        reports: g.reports,
        authorHistory: {
          priorRestrictionsCount,
          ...(activeRestrictionKind ? { activeRestrictionKind } : {}),
          ...(activeRestrictionExpiresAt ? { activeRestrictionExpiresAt } : {}),
        },
      });
    }
    return result;
  };

  const act: ModerationService['act'] = async (as, input) => {
    const targetCfg = targets.get(input.targetType);
    if (!targetCfg) throw notFound(`Unknown moderation target ${input.targetType}`);

    if (!hasPermission(as, targetCfg.moderatorPermission)) {
      throw forbidden(`Insufficient permissions: requires ${targetCfg.moderatorPermission}`);
    }
    if (input.action === 'escalate') {
      const escPerm = targetCfg.escalatePermission ?? targetCfg.moderatorPermission;
      if (!hasPermission(as, escPerm)) {
        throw forbidden(`Insufficient permissions: requires ${escPerm}`);
      }
      if (!escalationsTable) {
        throw internal('Platform escalation queue (@moderation("escalations")) is not configured');
      }
    }
    if (!input.sanitizedReason || input.sanitizedReason.trim() === '') {
      throw badRequest('sanitizedReason is required');
    }
    if (input.action === 'timeout') {
      if (typeof input.durationSeconds !== 'number' || !Number.isFinite(input.durationSeconds) || input.durationSeconds <= 0) {
        throw badRequest('timeout requires a positive durationSeconds');
      }
    }

    const scopeId = scopeOfPrincipal(as, input.scopeId);
    const nowDate = now();
    const nowIso = nowDate.toISOString();
    const decisionId = randomUuid();

    // Load target row (system view, moderator has authority).
    const targetRow = await readTargetRow(as, input.targetType, input.targetId, false);
    let targetAuthorId = targetRow ? authorOf(targetCfg, targetRow) : null;

    // Pre-check hierarchy guardrail before mutating anything.
    const dbSys = (orm as OrmShape).asSystem();
    // A report holds the target's id as its reporter gave it, in either form of a UUID.
    const targetIds = keyedByUUID(input.targetType) ? storedForms(input.targetId) : [input.targetId];
    const reportParams: unknown[] = [scopeId, input.targetType, 'open', ...targetIds];
    const openReportsRes = await heldQuery(
      orm,
      `SELECT id, reporter_id, target_author_id FROM ${quoteIdent(reportsTable)} WHERE scope_id = ${ph(1)} AND target_type = ${ph(2)} AND status = ${ph(3)} AND target_id IN (${targetIds.map((_, i) => ph(i + 4)).join(', ')})${andTenant(orm, reportsTable, dialect, reportParams)}`,
      reportParams
    );
    const reportIds = new Set(input.reportIds?.flatMap(storedForms));
    const selectedReports = reportIds.size > 0 ? openReportsRes.rows.filter(r => reportIds.has(String(r.id))) : openReportsRes.rows;

    if (!targetAuthorId) {
      for (const r of selectedReports) {
        if (r.target_author_id) {
          targetAuthorId = String(r.target_author_id);
          break;
        }
      }
    }

    if (input.action === 'timeout' || input.action === 'ban') {
      if (!targetAuthorId) {
        throw badRequest(`Cannot apply ${input.action}: target has no resolvable author principal`);
      }
      const targetPerms = await resolvePermissions(targetAuthorId, scopeId);
      checkRestrictionHierarchy({
        actor: as,
        targetPrincipalId: targetAuthorId,
        targetPermissions: targetPerms,
        moderatorPermission: targetCfg.moderatorPermission,
        ownerPermission: targetCfg.ownerPermission,
      });
    }

    const resolvedReportIds = selectedReports.map(r => String(r.id));
    const reporterIds = [...new Set(selectedReports.map(r => String(r.reporter_id)).filter(Boolean))];

    let restrictionId: string | undefined;
    let expiresAtIso: string | undefined;
    let escalationId: string | undefined;

    const runAtomic = async (tx: OrmShape): Promise<void> => {
      if (input.action === 'remove') {
        const key = targetKey(input.targetType, input.targetId);
        if (key !== undefined) {
          const keyCol = targetCfg.keyColumn ?? 'id';
          const params: unknown[] = [nowIso, input.sanitizedReason, as.subject, key];
          await tx.query(
            `UPDATE ${quoteIdent(targetCfg.sqlTable)} SET moderation_removed_at = ${ph(1)}, moderation_tombstone_reason = ${ph(2)}, moderation_removed_by = ${ph(3)} WHERE ${quoteIdent(keyCol)} = ${ph(4)}${andTenant(orm, targetCfg.sqlTable, dialect, params)}`,
            params
          );
        }
      } else if (input.action === 'timeout' || input.action === 'ban') {
        restrictionId = randomUuid();
        if (input.action === 'timeout') {
          expiresAtIso = new Date(nowDate.getTime() + input.durationSeconds! * 1000).toISOString();
        }
        await insertRow(tx, restrictionsTable, {
          id: restrictionId,
          scope_id: scopeId,
          principal_id: targetAuthorId,
          kind: input.action,
          sanitized_reason: input.sanitizedReason,
          internal_note: input.internalNote ?? null,
          issued_by: as.subject,
          starts_at: nowIso,
          expires_at: expiresAtIso ?? null,
          revoked_at: null,
        });
      } else if (input.action === 'escalate') {
        escalationId = randomUuid();
        // A message of the queue, a column per field: the queue's own columns take their defaults, so it is due at once.
        await insertRow(tx, escalationsTable!, {
          id: escalationId,
          report_ids: JSON.stringify(resolvedReportIds),
          scope_id: scopeId,
          target_type: input.targetType,
          target_id: input.targetId,
          target_snapshot: JSON.stringify(targetRow ?? {}),
          escalated_by: as.subject,
          reason: input.sanitizedReason,
          internal_note: input.internalNote ?? null,
        });
      }

      // Mark open reports resolved/dismissed/escalated.
      const nextStatus =
        input.action === 'dismiss'
          ? 'dismissed'
          : input.action === 'escalate'
            ? 'escalated'
            : 'resolved';
      for (const reportId of resolvedReportIds) {
        const params: unknown[] = [nextStatus, nowIso, as.subject, reportId, 'open'];
        await tx.query(
          `UPDATE ${quoteIdent(reportsTable)} SET status = ${ph(1)}, resolved_at = ${ph(2)}, resolved_by = ${ph(3)} WHERE id = ${ph(4)} AND status = ${ph(5)}${andTenant(orm, reportsTable, dialect, params)}`,
          params
        );
      }

      // Immutable audit log entry.
      await insertRow(tx, auditTable, {
        id: decisionId,
        scope_id: scopeId,
        decision_kind: input.action,
        actor_id: as.subject,
        target_type: input.targetType,
        target_id: input.targetId,
        restricted_principal_id: input.action === 'timeout' || input.action === 'ban' ? targetAuthorId : null,
        sanitized_reason: input.sanitizedReason,
        internal_reason: input.internalNote ?? null,
        report_ids: JSON.stringify(resolvedReportIds),
        enforced_at: nowIso,
      });
    };

    if (typeof dbSys.transaction === 'function') {
      await dbSys.transaction(runAtomic);
    } else {
      await runAtomic(dbSys);
    }

    // Post-commit best-effort side effects: NEVER fail or roll back enforcement.
    if (input.action === 'ban' && targetAuthorId) {
      await publishBanRevocation(
        options.memoryStore,
        {
          kind: 'ban',
          principalId: targetAuthorId,
          scopeId,
          reason: input.sanitizedReason,
          revokedAt: nowIso,
        },
        err => options.onBestEffortError?.('revocation', err)
      );
    }

    if ((input.action === 'timeout' || input.action === 'ban') && targetAuthorId) {
      await dispatchNotice('moderation.restricted', targetAuthorId, {
        kind: input.action,
        sanitizedReason: input.sanitizedReason,
        expiresAt: expiresAtIso ?? null,
        targetType: input.targetType,
        targetId: input.targetId,
      });
    }

    const reporterOutcome =
      input.action === 'dismiss'
        ? 'dismissed'
        : input.action === 'escalate'
          ? 'escalated'
          : 'resolved';
    for (const reporterId of reporterIds) {
      await dispatchNotice('moderation.reportResolved', reporterId, {
        outcome: reporterOutcome,
        targetType: input.targetType,
        targetId: input.targetId,
      });
    }

    return {
      decisionId,
      action: input.action,
      targetType: input.targetType,
      targetId: input.targetId,
      resolvedReportIds,
      ...(restrictionId ? { restrictionId } : {}),
      ...(expiresAtIso ? { expiresAt: expiresAtIso } : {}),
      ...(escalationId ? { escalationId } : {}),
    };
  };

  return {
    restrictionReader: reader,
    report,
    queue,
    act,
  };
}

/** Route descriptor carried by a generated router for `@moderationOperations`. */
export interface ModerationRouteOp {
  readonly table: string;
  readonly keyField: string;
  readonly operation: ModerationOperationKind;
}

export interface ModerationRouteRequest {
  readonly path: Readonly<Record<string, unknown>>;
  readonly query: Readonly<Record<string, unknown>>;
  readonly input?: unknown;
}

interface ModerationCursor {
  readonly offset: number;
}

/** The id of a row the service made, in base62, as the API's types declare it. */
const wireId = (id: string): string => (isHyphenatedUUID(id) ? uuidFromDb(id) : id);

/**
 * Executes a generated `@moderationOperations` route through
 * `ModerationService`. The ids of reports, decisions, restrictions and
 * escalations are Identity.UUIDs, so the route answers them in base62.
 */
export async function moderationOperation(
  service: ModerationService,
  op: ModerationRouteOp,
  ctx: RequestContext,
  request: ModerationRouteRequest,
  page?: PageRequest
): Promise<unknown> {
  const as = ctx.principal;
  if (!as) throw unauthorized('Authentication required');

  switch (op.operation) {
    case 'report': {
      const targetId = String(request.path[op.keyField] ?? request.path.id ?? '');
      const body = (request.input ?? {}) as { reason?: string; note?: string };
      const receipt = await service.report(as, {
        targetType: op.table,
        targetId,
        reason: String(body.reason ?? ''),
        ...(body.note !== undefined ? { note: body.note } : {}),
      });
      return { ...receipt, reportId: wireId(receipt.reportId) } satisfies ReportReceipt;
    }
    case 'moderationQueue': {
      if (!page) throw internal('moderationQueue requires pagination');
      const offset = page.cursor ? decodeCursor<ModerationCursor | null>(page.cursor)?.offset : 0;
      if (typeof offset !== 'number' || !Number.isSafeInteger(offset) || offset < 0) {
        throw refusedCursor();
      }
      const targetType =
        typeof request.query.targetType === 'string' && request.query.targetType !== ''
          ? request.query.targetType
          : undefined;
      const rows = await service.queue(as, {
        ...(targetType ? { targetType } : {}),
        limit: page.limit + 1,
        offset,
      });
      const items = rows.slice(0, page.limit).map(item => ({ ...item, reports: item.reports.map(held => ({ ...held, id: wireId(held.id) })) }));
      return {
        items,
        next: rows.length > page.limit ? encodeCursor({ offset: offset + page.limit } satisfies ModerationCursor) : null,
      } satisfies Page<ModerationQueueItem>;
    }
    case 'moderationAct': {
      const body = (request.input ?? {}) as ModerationActInput;
      const decision = await service.act(as, body);
      return {
        ...decision,
        decisionId: wireId(decision.decisionId),
        resolvedReportIds: decision.resolvedReportIds.map(wireId),
        ...(decision.restrictionId !== undefined ? { restrictionId: wireId(decision.restrictionId) } : {}),
        ...(decision.escalationId !== undefined ? { escalationId: wireId(decision.escalationId) } : {}),
      } satisfies ModerationActResult;
    }
  }
  throw internal(`Unknown moderation operation ${String(op.operation)}`);
}
