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
  for (const prefix of ['UPDATE ', 'DELETE FROM ']) {
    if (!upper.startsWith(prefix)) continue;
    const ident = readTableIdent(text, text.length - trimmed.length + prefix.length);
    if (!ident) return { text, values: outValues };
    if (tables.has(ident.name)) {
      const { tenantId, scoped } = needTenant(false);
      if (scoped) {
        const param = placeholder(outValues.push(tenantId));
        text = scopeWhere(text, ident.end, `"tenant_id" = ${param}`).text;
      }
    }
    // SET and WHERE may themselves contain SELECTs.
    return rewriteTenantSelect(text, outValues, tables, needTenant, placeholder, ident.end);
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

const CLAUSE_TAILS = [' ORDER BY ', ' GROUP BY ', ' HAVING ', ' LIMIT ', ' FOR UPDATE', ' RETURNING ', ' UNION '] as const;

/** Visit unquoted SQL, honoring doubled quotes. A clause stops at its
 * closing parenthesis and ignores any nested expressions. */
function scanSql(text: string, start: number, clause: boolean, match: (at: number) => boolean): number {
  let quote = '';
  let depth = 0;
  for (let i = start; i < text.length; i++) {
    const c = text[i]!;
    if (quote) {
      if (c === quote) {
        if (text[i + 1] === quote) i++;
        else quote = '';
      }
    } else if (c === "'" || c === '"') {
      quote = c;
    } else if (clause && c === '(') {
      depth++;
    } else if (clause && c === ')') {
      if (depth === 0) return i;
      depth--;
    } else if (!depth && match(i)) {
      return i;
    }
  }
  return clause ? text.length : -1;
}

function findOutsideQuotes(text: string, needle: string, start: number): number {
  return scanSql(text, start, false, at =>
    text[at] === needle[0] && text.slice(at, at + needle.length).toUpperCase() === needle);
}

/** Add one predicate, enclosing any existing disjunction. Resume scanning
 * just after the new text so subqueries in the condition are scoped too. */
function scopeWhere(text: string, start: number, predicate: string): { text: string; next: number } {
  let body = -1;
  const end = scanSql(text, start, true, at => {
    if (text[at] !== ' ') return false;
    const token = text.slice(at, at + 12).toUpperCase();
    if (body < 0 && token.startsWith(' WHERE ')) body = at + ' WHERE '.length;
    return CLAUSE_TAILS.some(tail => token.startsWith(tail));
  });
  const insertAt = body < 0 ? end : body;
  const prefix = body < 0 ? ` WHERE ${predicate}` : `${predicate} AND (`;
  const condition = body < 0 ? '' : text.slice(body, end) + ')';
  return { text: text.slice(0, insertAt) + prefix + condition + text.slice(end), next: insertAt + prefix.length };
}

function rewriteTenantInsert(
  text: string,
  values: unknown[],
  tables: ReadonlySet<string>,
  needTenant: NeedTenant,
  placeholder: (n: number) => string
): RewrittenSql {
  const prefixIdx = text.length - text.trimStart().length;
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

function rewriteTenantSelect(
  text: string,
  values: unknown[],
  tables: ReadonlySet<string>,
  needTenant: NeedTenant,
  placeholder: (n: number) => string,
  startAt: number
): RewrittenSql {
  let out = text;

  // Match joins before FROM to retain the order of bound parameters.
  for (const keyword of [' JOIN ', ' FROM ']) {
    let from = startAt;
    for (;;) {
      const idx = findOutsideQuotes(out, keyword, from);
      if (idx < 0) break;
      from = idx + keyword.length;
      const ident = readTableIdent(out, from);
      if (!ident || !tables.has(ident.name)) continue;
      from = ident.end;
      let qualifier = quote(ident.name);
      if (out.slice(from, from + 4).toUpperCase() === ' AS ') {
        const alias = readPlainIdent(out, from + 4);
        if (alias) {
          qualifier = alias.name;
          from = alias.end;
        }
      }
      if (keyword === ' JOIN ') {
        const on = findOutsideQuotes(out, ' ON ', from);
        if (on < 0) continue;
        from = on + ' ON '.length;
      }
      const { tenantId, scoped } = needTenant(false);
      if (!scoped) continue;
      const predicate = `${qualifier}."tenant_id" = ${placeholder(values.push(tenantId))}`;
      if (keyword === ' JOIN ') {
        const addition = predicate + ' AND ';
        out = out.slice(0, from) + addition + out.slice(from);
        from += addition.length;
      } else {
        const scopedWhere = scopeWhere(out, from, predicate);
        out = scopedWhere.text;
        from = scopedWhere.next;
      }
    }
  }
  return { text: out, values };
}
