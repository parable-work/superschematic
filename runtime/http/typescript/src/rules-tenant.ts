import type { RulesStatement, RulesStore } from './rules.js';
import { quoteIdentifier as quote, sqlFor } from './sql-text.js';
import { NoTenantError } from './tenancy.js';

/** Active tenant scope returned by a {@link RulesTenantResolver}. */
export interface RulesTenantResolution {
  /** Active tenant identifier, when scoped to a tenant. */
  readonly tenantId?: string;
  /** True when system bypass is active without an active tenant. */
  readonly bypass?: boolean;
}

/** Resolves the active tenant scope for a behaviors store statement. */
export type RulesTenantResolver = () => RulesTenantResolution;

/**
 * Wraps a {@link RulesStore} so every statement touching a table in
 * `tenantTables` stamps or filters by `"tenant_id"` using the active tenant
 * returned by `resolve`, and fails closed with {@link NoTenantError} when no
 * tenant context is active (#923). Non-tenant tables pass through unchanged.
 *
 * Inserts into tenant-scoped tables always require an active tenant (even
 * under system bypass), matching the repositories' own rule. Advisory lock
 * keys are prefixed with the active tenant id so tenants never contend on
 * each other's locks.
 */
export function tenantRulesStore(store: RulesStore, tenantTables: ReadonlySet<string>, resolve: RulesTenantResolver): RulesStore {
  if (tenantTables.size === 0) return store;
  const { placeholder: parameter } = sqlFor(store.dialect);
  const placeholder = store.dialect === 'postgres' ? (n: number) => `${parameter(n)}::uuid` : parameter;
  return {
    dialect: store.dialect,
    locks: store.locks,
    async query(text, values) {
      const rewritten = rewriteTenantSql(text, values, tenantTables, resolve, placeholder);
      return store.query(rewritten.text, rewritten.values);
    },
    async apply(statements) {
      if (statements.length === 0) return true;
      const rewritten: RulesStatement[] = statements.map(st => {
        const next = rewriteTenantSql(st.text, st.values, tenantTables, resolve, placeholder);
        return { ...st, text: next.text, values: next.values };
      });
      return store.apply(rewritten);
    },
    async lock(key) {
      const scope = resolve();
      const scopedKey = scope.tenantId ? `${scope.tenantId}:${key}` : key;
      return store.lock(scopedKey);
    },
  };
}

interface RewrittenSql {
  readonly text: string;
  readonly values: unknown[];
}

type NeedTenant = (forInsert: boolean) => { readonly tenantId: string; readonly scoped: boolean };

/** @internal Exported for unit testing. */
export function rewriteTenantSql(
  text: string,
  values: readonly unknown[],
  tables: ReadonlySet<string>,
  resolve: RulesTenantResolver,
  placeholder: (n: number) => string
): RewrittenSql {
  const trimmed = text.trimStart();
  const upper = trimmed.toUpperCase();
  const outValues = [...values];
  let cached: RulesTenantResolution | undefined;
  const needTenant: NeedTenant = forInsert => {
    cached ??= resolve();
    if (cached.tenantId && cached.tenantId !== '') {
      return { tenantId: cached.tenantId, scoped: true };
    }
    if (!forInsert && cached.bypass) {
      return { tenantId: '', scoped: false };
    }
    throw new NoTenantError('rules: tenant context is required for tenant-scoped table');
  };

  if (upper.startsWith('INSERT INTO ')) {
    return rewriteTenantInsert(text, outValues, tables, needTenant, placeholder);
  }
  if (upper.startsWith('UPDATE ')) {
    return rewriteTenantUpdate(text, outValues, tables, needTenant, placeholder);
  }
  if (upper.startsWith('DELETE FROM ')) {
    return rewriteTenantDelete(text, outValues, tables, needTenant, placeholder);
  }
  return rewriteTenantSelect(text, outValues, tables, needTenant, placeholder, 0);
}

function readTableIdent(s: string, pos: number): { readonly name: string; readonly end: number } | undefined {
  let i = pos;
  while (i < s.length && (s[i] === ' ' || s[i] === '\t' || s[i] === '\n' || s[i] === '\r')) i++;
  if (i >= s.length) return undefined;
  if (s[i] === '"') {
    let name = '';
    i++;
    while (i < s.length) {
      if (s[i] === '"') {
        if (i + 1 < s.length && s[i + 1] === '"') {
          name += '"';
          i += 2;
          continue;
        }
        return { name, end: i + 1 };
      }
      name += s[i]!;
      i++;
    }
    return undefined;
  }
  const start = i;
  while (i < s.length && /[A-Za-z0-9_]/u.test(s[i]!)) i++;
  if (i === start) return undefined;
  return { name: s.slice(start, i), end: i };
}

function readPlainIdent(s: string, pos: number): { readonly name: string; readonly end: number } | undefined {
  let i = pos;
  while (i < s.length && (s[i] === ' ' || s[i] === '\t')) i++;
  const start = i;
  while (i < s.length && /[A-Za-z0-9_]/u.test(s[i]!)) i++;
  if (i === start) return undefined;
  return { name: s.slice(start, i), end: i };
}

function findOutsideQuotes(s: string, needle: string, start: number): number {
  const upperS = s.toUpperCase();
  const upperN = needle.toUpperCase();
  let inSingle = false;
  let inDouble = false;
  for (let i = start; i <= s.length - needle.length; i++) {
    const c = s[i]!;
    if (c === "'" && !inDouble) {
      if (inSingle && i + 1 < s.length && s[i + 1] === "'") {
        i++;
        continue;
      }
      inSingle = !inSingle;
      continue;
    }
    if (c === '"' && !inSingle) {
      if (inDouble && i + 1 < s.length && s[i + 1] === '"') {
        i++;
        continue;
      }
      inDouble = !inDouble;
      continue;
    }
    if (inSingle || inDouble) continue;
    if (upperS.startsWith(upperN, i)) return i;
  }
  return -1;
}

/** Finds `needle` outside quotes at parenthesis depth 0 within `[start, end)`. */
function findTopLevelOutsideQuotes(s: string, needle: string, start: number, end: number): number {
  const upperS = s.toUpperCase();
  const upperN = needle.toUpperCase();
  let depth = 0;
  let inSingle = false;
  let inDouble = false;
  for (let i = start; i <= end - needle.length; i++) {
    const c = s[i]!;
    if (c === "'" && !inDouble) {
      if (inSingle && i + 1 < end && s[i + 1] === "'") {
        i++;
        continue;
      }
      inSingle = !inSingle;
      continue;
    }
    if (c === '"' && !inSingle) {
      if (inDouble && i + 1 < end && s[i + 1] === '"') {
        i++;
        continue;
      }
      inDouble = !inDouble;
      continue;
    }
    if (inSingle || inDouble) continue;
    if (c === '(') {
      depth++;
      continue;
    }
    if (c === ')') {
      if (depth === 0) break;
      depth--;
      continue;
    }
    if (depth === 0 && upperS.startsWith(upperN, i)) return i;
  }
  return -1;
}

function findClauseEnd(s: string, start: number): number {
  let depth = 0;
  let inSingle = false;
  let inDouble = false;
  for (let i = start; i < s.length; i++) {
    const c = s[i]!;
    if (c === "'" && !inDouble) {
      if (inSingle && i + 1 < s.length && s[i + 1] === "'") {
        i++;
        continue;
      }
      inSingle = !inSingle;
      continue;
    }
    if (c === '"' && !inSingle) {
      if (inDouble && i + 1 < s.length && s[i + 1] === '"') {
        i++;
        continue;
      }
      inDouble = !inDouble;
      continue;
    }
    if (inSingle || inDouble) continue;
    if (c === '(') depth++;
    else if (c === ')') {
      if (depth === 0) return i;
      depth--;
    }
  }
  return s.length;
}

const CLAUSE_TAILS = [' ORDER BY ', ' GROUP BY ', ' HAVING ', ' LIMIT ', ' FOR UPDATE', ' RETURNING ', ' UNION '] as const;

function findWhereEnd(s: string, start: number, clauseEnd: number): number {
  let pos = clauseEnd;
  for (const kw of CLAUSE_TAILS) {
    const idx = findTopLevelOutsideQuotes(s, kw, start, clauseEnd);
    if (idx >= 0 && idx < pos) pos = idx;
  }
  return pos;
}

function rewriteTenantInsert(
  text: string,
  values: unknown[],
  tables: ReadonlySet<string>,
  needTenant: NeedTenant,
  placeholder: (n: number) => string
): RewrittenSql {
  const prefixIdx = findOutsideQuotes(text, 'INSERT INTO ', 0);
  if (prefixIdx < 0) return { text, values };
  const ident = readTableIdent(text, prefixIdx + 'INSERT INTO '.length);
  if (!ident || !tables.has(ident.name)) return { text, values };

  const colOpen = text.indexOf('(', ident.end);
  if (colOpen < 0) return { text, values };
  const colClose = text.indexOf(')', colOpen);
  if (colClose < 0) return { text, values };

  const colList = text.slice(colOpen + 1, colClose);
  const hasCol = colList.includes('"tenant_id"');
  let out = text;

  if (!hasCol) {
    const { tenantId } = needTenant(true);
    values.push(tenantId);
    const p = placeholder(values.length);
    const valIdx = findOutsideQuotes(out, ' VALUES (', colClose);
    if (valIdx < 0) {
      throw new Error(`rules: unexpected INSERT form for tenant table "${ident.name}"`);
    }
    const valStart = valIdx + ' VALUES ('.length;
    out = `${out.slice(0, colOpen + 1)}"tenant_id", ${out.slice(colOpen + 1, valStart)}${p}, ${out.slice(valStart)}`;
  }

  const conflictIdx = findOutsideQuotes(out, ' ON CONFLICT (', 0);
  if (conflictIdx >= 0) {
    const ckStart = conflictIdx + ' ON CONFLICT ('.length;
    const ckClose = out.indexOf(')', ckStart);
    if (ckClose >= 0) {
      const ckBody = out.slice(ckStart, ckClose);
      if (!ckBody.includes('"tenant_id"')) {
        out = `${out.slice(0, ckStart)}"tenant_id", ${out.slice(ckStart)}`;
      }
    }
  }
  return { text: out, values };
}

function rewriteTenantUpdate(
  text: string,
  values: unknown[],
  tables: ReadonlySet<string>,
  needTenant: NeedTenant,
  placeholder: (n: number) => string
): RewrittenSql {
  const prefixIdx = findOutsideQuotes(text, 'UPDATE ', 0);
  if (prefixIdx < 0) return { text, values };
  const ident = readTableIdent(text, prefixIdx + 'UPDATE '.length);
  if (!ident) return { text, values };

  let out = text;
  if (tables.has(ident.name)) {
    const { tenantId, scoped } = needTenant(false);
    if (scoped) {
      values.push(tenantId);
      const p = placeholder(values.length);
      const clauseEnd = findClauseEnd(out, ident.end);
      const whereIdx = findTopLevelOutsideQuotes(out, ' WHERE ', ident.end, clauseEnd);
      if (whereIdx < 0) {
        const insertAt = findWhereEnd(out, ident.end, clauseEnd);
        out = `${out.slice(0, insertAt)} WHERE "tenant_id" = ${p}${out.slice(insertAt)}`;
      } else {
        const condStart = whereIdx + ' WHERE '.length;
        const condEnd = findWhereEnd(out, condStart, clauseEnd);
        const body = out.slice(condStart, condEnd);
        out = `${out.slice(0, condStart)}"tenant_id" = ${p} AND (${body})${out.slice(condEnd)}`;
      }
    }
  }
  return rewriteTenantSelect(out, values, tables, needTenant, placeholder, ident.end);
}

function rewriteTenantDelete(
  text: string,
  values: unknown[],
  tables: ReadonlySet<string>,
  needTenant: NeedTenant,
  placeholder: (n: number) => string
): RewrittenSql {
  const prefixIdx = findOutsideQuotes(text, 'DELETE FROM ', 0);
  if (prefixIdx < 0) return { text, values };
  const ident = readTableIdent(text, prefixIdx + 'DELETE FROM '.length);
  if (!ident) return { text, values };

  let out = text;
  if (tables.has(ident.name)) {
    const { tenantId, scoped } = needTenant(false);
    if (scoped) {
      values.push(tenantId);
      const p = placeholder(values.length);
      const clauseEnd = findClauseEnd(out, ident.end);
      const whereIdx = findTopLevelOutsideQuotes(out, ' WHERE ', ident.end, clauseEnd);
      if (whereIdx < 0) {
        const insertAt = findWhereEnd(out, ident.end, clauseEnd);
        out = `${out.slice(0, insertAt)} WHERE "tenant_id" = ${p}${out.slice(insertAt)}`;
      } else {
        const condStart = whereIdx + ' WHERE '.length;
        const condEnd = findWhereEnd(out, condStart, clauseEnd);
        const body = out.slice(condStart, condEnd);
        out = `${out.slice(0, condStart)}"tenant_id" = ${p} AND (${body})${out.slice(condEnd)}`;
      }
    }
  }
  return rewriteTenantSelect(out, values, tables, needTenant, placeholder, ident.end);
}

function rewriteTenantSelect(
  text: string,
  values: unknown[],
  tables: ReadonlySet<string>,
  needTenant: NeedTenant,
  placeholder: (n: number) => string,
  startAt: number
): RewrittenSql {
  let out = text;

  // Scope JOIN "<table>" [AS <alias>] ON ...
  let searchFrom = startAt;
  for (;;) {
    const idx = findOutsideQuotes(out, ' JOIN ', searchFrom);
    if (idx < 0) break;
    const ident = readTableIdent(out, idx + ' JOIN '.length);
    if (!ident || !tables.has(ident.name)) {
      searchFrom = idx + ' JOIN '.length;
      continue;
    }
    let alias = '';
    let pos = ident.end;
    if (out.slice(pos).toUpperCase().startsWith(' AS ')) {
      const a = readPlainIdent(out, pos + 4);
      if (a) {
        alias = a.name;
        pos = a.end;
      }
    }
    const onIdx = findOutsideQuotes(out, ' ON ', pos);
    if (onIdx < 0) {
      searchFrom = pos;
      continue;
    }
    const { tenantId, scoped } = needTenant(false);
    if (!scoped) {
      searchFrom = onIdx + ' ON '.length;
      continue;
    }
    values.push(tenantId);
    const p = placeholder(values.length);
    const qual = alias ? `${alias}."tenant_id"` : `${quote(ident.name)}."tenant_id"`;
    const insertAt = onIdx + ' ON '.length;
    const addition = `${qual} = ${p} AND `;
    out = `${out.slice(0, insertAt)}${addition}${out.slice(insertAt)}`;
    searchFrom = insertAt + addition.length;
  }

  // Scope FROM "<table>" [AS <alias>] ...
  searchFrom = startAt;
  for (;;) {
    const idx = findOutsideQuotes(out, ' FROM ', searchFrom);
    if (idx < 0) break;
    const ident = readTableIdent(out, idx + ' FROM '.length);
    if (!ident || !tables.has(ident.name)) {
      searchFrom = idx + ' FROM '.length;
      continue;
    }
    let alias = '';
    let pos = ident.end;
    if (out.slice(pos).toUpperCase().startsWith(' AS ')) {
      const a = readPlainIdent(out, pos + 4);
      if (a) {
        alias = a.name;
        pos = a.end;
      }
    }
    const { tenantId, scoped } = needTenant(false);
    if (!scoped) {
      searchFrom = pos;
      continue;
    }
    values.push(tenantId);
    const p = placeholder(values.length);
    const qual = alias ? `${alias}."tenant_id"` : `${quote(ident.name)}."tenant_id"`;
    const clauseEnd = findClauseEnd(out, pos);
    const whereIdx = findTopLevelOutsideQuotes(out, ' WHERE ', pos, clauseEnd);
    if (whereIdx >= 0) {
      const condStart = whereIdx + ' WHERE '.length;
      const condEnd = findWhereEnd(out, condStart, clauseEnd);
      const body = out.slice(condStart, condEnd);
      const addition = `${qual} = ${p} AND (`;
      out = `${out.slice(0, condStart)}${addition}${body})${out.slice(condEnd)}`;
      searchFrom = condStart + addition.length;
    } else {
      const insertAt = findWhereEnd(out, pos, clauseEnd);
      const addition = ` WHERE ${qual} = ${p}`;
      out = `${out.slice(0, insertAt)}${addition}${out.slice(insertAt)}`;
      searchFrom = insertAt + addition.length;
    }
  }
  return { text: out, values };
}
