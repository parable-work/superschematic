import { sqlFor } from './sql-text.js';
import { decodeRow, encodeParam, vectorText, type RowField } from './pgcodec.js';
import { formatDuration, parseDuration } from './queue-core.js';
import { uuidToDb } from './uuid.js';
import type { AccessCaller } from './caller.js';
import { NoTenantError, currentTenant, isSystemBypass, type TenantContext } from './tenancy.js';
import { NotFoundError, PageKeyError, TooManyRowsError, audienceConditions, fill, type RowPage } from './orm.js';

/*
A DB service's declared queries (D86): @query<Params, Row>({ sql, ... })
in the schema, verified on Postgres by `superschematic queries verify`, and
carried by the types package's ./orm entry as data, each its statement,
written once in Go (sqlutil.QueriesOf) as the Go ORM's Queries runs it,
and the codec's descriptor of each parameter and each row field.

orm.queries.<name>(params) and tx.queries.<name>(params) run it on the pool
or in the transaction: each parameter bound through encodeParam, so a
base62 UUID binds hyphenated, and each row decoded through decodeRow, a
UUID base62, a BIGINT a number, a TIMESTAMPTZ a Date, a NUMERIC a decimal's
canonical text, a vector its numbers.

A query with an orderBy fills its statement with the fixed fragment its
parameter's value names, and refuses any other: no caller text reaches the
SQL. A paged query reads a page in the order of its key, the page after
the key of the page before's last row, and answers the next key when more
rows follow, as findPage does (D60).

A query that returns 'one' answers its one row, and throws NotFoundError
when the statement reads none, as getOne does, and TooManyRowsError when it
reads more than one; one that returns 'optional' answers its row or null,
and throws TooManyRowsError the same (D95).

A query that reads an @audience table marks where its audience goes,
:audience(d) for the alias d (#735), which the statement holds as %A{n}:
each is replaced, before the order's and the page's fill, by the
audience's conditions for whom the ORM's reads keep to (audienceConditions),
the caller of the operation being run, or no condition outside one and
for the system actor. Their parameters are numbered after every other,
the page key's among them.
*/

/** A query's :audience mark (#735): the conditions' columns through its alias, and for a projection's view the view's key in its source's rows of the WHERE %s. */
export interface QueryAudienceDefinition {
  readonly effective: string;
  readonly agents: string;
  readonly probe?: string;
  /** Whether MEMBERS_PRINCIPAL among effective's ids is everyone, the table's rows may be public, a null effective, and a share link may open one (#1360). */
  readonly members?: boolean;
  readonly public?: boolean;
  readonly links?: boolean;
  readonly contains?: string;
  readonly placeholder?: string;
}

/** A query's :tenant(alias) mark (#923): the tenant column through its alias, and for a projection's view a probe over its source table. */
export interface QueryTenantMark {
  readonly alias: string;
  readonly table: string;
  readonly column: string;
  readonly probe?: string;
}

/** A query's dynamic sort: the parameter that picks it, each value's fixed ORDER BY fragment (unpaged), and a null parameter's pick. */
export interface QueryOrderDefinition {
  readonly param: string;
  readonly options?: Readonly<Record<string, string>>;
  readonly default?: string;
}

/** One sort option of a paged query's orderBy: its first/after statements and key members. */
export interface QueryPageOrderDefinition {
  readonly first: string;
  readonly after: string;
  readonly key: readonly string[];
}

/** A paged query's statements, each the query in a subquery ordered by its key, %d the rows to read, and its key's row members. */
export interface QueryPageDefinition {
  readonly first: string;
  readonly after: string;
  readonly key: readonly string[];
  readonly options?: Readonly<Record<string, QueryPageOrderDefinition>>;
}

/** A declared query, as a types package's ./orm entry describes it. */
export interface QueryDefinition {
  /** The statement, a format string: %s is the order's fragment, %% a %. */
  readonly text: string;
  /** The parameters, in positional order: $1 (or ?1 on SQLite) is the first. */
  readonly params: readonly RowField[];
  /** The row's fields, each read from its column. */
  readonly row: readonly RowField[];
  readonly orderBy?: QueryOrderDefinition;
  readonly page?: QueryPageDefinition;
  /** What a call answers: unset, the rows; 'one', the one row; 'optional', the row or null (D95). */
  readonly returns?: 'one' | 'optional';
  /** The statement's :audience marks, by the n of their %A{n} (#735). */
  readonly audience?: readonly QueryAudienceDefinition[];
  /** The statement's :tenant(alias) marks, by the n of their %T{n} (#923). */
  readonly tenant?: readonly QueryTenantMark[];
  /** The SQL dialect of the statement and codecs ('postgres' by default). */
  readonly dialect?: 'postgres' | 'sqlite';
}

/** The options of a paged query. */
export interface QueryPageOptions<K> {
  /** The key of the last row of the page before; the first page without it. */
  readonly after?: K | null;
  /** The rows a page holds, 1 or more; 100 unless set. */
  readonly limit?: number;
}

/** What runs a query's statement: the ORM's runner, on its pool or its transaction's connection. */
export type QueryRun = (text: string, values: unknown[]) => Promise<{ rows: Record<string, unknown>[] }>;

type Values = Record<string, unknown>;

/** Whom a query's :audience marks keep to now (#735): every row, or a caller. */
export type QuerySees = () => 'all' | AccessCaller;

/** Active tenant scope for a query's :tenant marks (#923). */
export interface QueryTenantScope {
  readonly tenant: TenantContext | undefined;
  readonly bypass: boolean;
}

/** Resolves the active tenant scope for a query's :tenant marks (#923). */
export type QueryTenant = () => QueryTenantScope;

/** The functions of a database's queries, by name, each over run, its marks held to whom sees and tenantScope name. */
export function queriesOf(
  defs: Readonly<Record<string, QueryDefinition>>,
  run: QueryRun,
  defaultLimit: number,
  sees: QuerySees = () => 'all',
  tenantScope?: QueryTenant
): Record<string, (params?: Values, page?: QueryPageOptions<Values>) => Promise<unknown>> {
  const resolveTenant: QueryTenant = tenantScope ?? (() => ({ tenant: currentTenant(), bypass: isSystemBypass() }));
  const out: Record<string, (params?: Values, page?: QueryPageOptions<Values>) => Promise<unknown>> = {};
  for (const [name, def] of Object.entries(defs)) {
    out[name] = (params?: Values, page?: QueryPageOptions<Values>) => runQuery(name, def, run, defaultLimit, params ?? {}, page ?? {}, sees, resolveTenant);
  }
  return out;
}

/**
 * text, a query's format string, with each %A{n} replaced by the audience
 * conditions of its mark for whom the reads keep to, and each %T{n} replaced
 * by the tenant condition of its mark (#735, #923), each value appended to
 * args: TRUE for every row under bypass. A %% is left for fill.
 */
function marked(def: QueryDefinition, text: string, args: unknown[], sees: QuerySees, tenantScope: QueryTenant): string {
  const audienceMarks = def.audience;
  const tenantMarks = def.tenant;
  const hasAudience = Boolean(audienceMarks && audienceMarks.length > 0);
  const hasTenant = Boolean(tenantMarks && tenantMarks.length > 0);
  if (!hasAudience && !hasTenant) return text;
  const caller = hasAudience ? sees() : 'all';
  const scope = hasTenant ? tenantScope() : undefined;
  if (hasTenant && !scope?.tenant && !scope?.bypass) {
    throw new NoTenantError('query requires an active tenant context or system bypass');
  }
  const { placeholder: parameter } = sqlFor(def.dialect);
  return text.replace(/%%|%([AT])\{(\d+)\}/gu, (verb, kind: string | undefined, n: string | undefined) => {
    if (kind === undefined || n === undefined) return verb;
    if (kind === 'A') {
      const mark = audienceMarks?.[Number(n)];
      if (!mark) throw new Error(`orm: the statement names audience mark ${n}, which the query does not declare`);
      if (caller === 'all') return 'TRUE';
      return audienceConditions(mark, caller, args, args.length).join(' AND ').replaceAll('%', '%%');
    }
    const mark = tenantMarks?.[Number(n)];
    if (!mark) throw new Error(`orm: the statement names tenant mark ${n}, which the query does not declare`);
    if (scope?.tenant) {
      args.push(scope.tenant.tenantId);
      const placeholder = parameter(args.length);
      if (mark.probe) {
        return fill(mark.probe, ` WHERE ${mark.column} = ${placeholder}`).replaceAll('%', '%%');
      }
      return `(${mark.column} = ${placeholder})`;
    }
    if (scope?.bypass) return 'TRUE';
    throw new NoTenantError(`query requires an active tenant context or system bypass for ${mark.table}`);
  });
}

function encodeSQLiteScalar(value: unknown, field: RowField, inList: boolean): unknown {
  if (field.point) return inList ? value : JSON.stringify(value);
  if (field.interval) return formatDuration(parseDuration(String(value)));
  if (field.uuid) return uuidToDb(value);
  if (field.timestamp) return value instanceof Date ? value.toISOString() : String(value);
  if (field.boolean) return inList ? Boolean(value) : value ? 1 : 0;
  if (field.int64 && typeof value === 'bigint') {
    if (value > BigInt(Number.MAX_SAFE_INTEGER) || value < BigInt(Number.MIN_SAFE_INTEGER)) return value.toString();
    return Number(value);
  }
  return value;
}

function encodeSQLiteParam(value: unknown, field: RowField): unknown {
  if (value === undefined) return null;
  if (field.json || field.jsonText) {
    if (value === null) return field.required ? 'null' : null;
    return JSON.stringify(value);
  }
  if (value === null) return null;
  if (field.vector) return vectorText(value);
  if (field.list && Array.isArray(value)) {
    return JSON.stringify(value.map(el => (el === null || el === undefined ? null : encodeSQLiteScalar(el, field, true))));
  }
  return encodeSQLiteScalar(value, field, false);
}

function encode(name: string, def: QueryDefinition, field: RowField, value: unknown, what: string): unknown {
  try {
    return def.dialect === 'sqlite' ? encodeSQLiteParam(value, field) : encodeParam(value, field);
  } catch (error) {
    throw new Error(`orm: query ${name}: ${what} ${field.name}: ${error instanceof Error ? error.message : String(error)}`, { cause: error });
  }
}

function decode<T>(name: string, def: QueryDefinition, row: Values): T {
  try {
    const fields = def.dialect === 'sqlite' ? def.row.map(f => (f.json ? { ...f, json: false, jsonText: true } : f)) : def.row;
    return decodeRow<T>(row, fields);
  } catch (error) {
    throw new Error(`orm: query ${name}: ${error instanceof Error ? error.message : String(error)}`, { cause: error });
  }
}

async function runQuery(
  name: string,
  def: QueryDefinition,
  run: QueryRun,
  defaultLimit: number,
  params: Values,
  page: QueryPageOptions<Values>,
  sees: QuerySees,
  tenantScope: QueryTenant
): Promise<unknown> {
  const args = def.params.map(p => encode(name, def, p, params[p.name], 'parameter'));
  if (def.page) {
    if (page.limit !== undefined && page.limit < 0) throw new Error(`orm: a page of query ${name} holds 1 or more rows, not ${page.limit}`);
    const limit = page.limit ? page.limit : defaultLimit;
    let first = def.page.first;
    let after = def.page.after;
    let key = def.page.key;
    if (def.orderBy && def.page.options) {
      const value = params[def.orderBy.param] ?? def.orderBy.default;
      if (typeof value !== 'string' || !Object.hasOwn(def.page.options, value)) {
        throw new Error(`orm: query ${name} orders by ${Object.keys(def.page.options).join(', ')}, not ${JSON.stringify(value)}`);
      }
      const option = def.page.options[value]!;
      first = option.first;
      after = option.after;
      key = option.key;
    }
    let text = first;
    if (page.after) {
      for (const member of key) {
        const field = def.row.find(f => f.name === member);
        if (!field) throw new Error(`orm: query ${name} pages by ${member}, which is no field of its row`);
        const value = page.after[member];
        if (field.required) {
          if (value === undefined || value === null) throw new PageKeyError(`the key of query ${name} holds no ${member}`);
        }
        args.push(encode(name, def, field, value ?? null, 'page key'));
      }
      text = after;
    }
    const { rows } = await run(fill(marked(def, text, args, sees, tenantScope), limit + 1), args);
    const decoded = rows.map(row => decode<Values>(name, def, row));
    if (decoded.length <= limit) return { rows: decoded, next: null } satisfies RowPage<Values, Values>;
    const kept = decoded.slice(0, limit);
    const last = kept[limit - 1]!;
    const next: Values = {};
    for (const member of key) next[member] = last[member] ?? null;
    return { rows: kept, next } satisfies RowPage<Values, Values>;
  }
  if (def.orderBy) {
    const order = def.orderBy;
    const options = order.options ?? {};
    const value = params[order.param] ?? order.default;
    if (typeof value !== 'string' || !Object.hasOwn(options, value)) {
      throw new Error(`orm: query ${name} orders by ${Object.keys(options).join(', ')}, not ${JSON.stringify(value)}`);
    }
    const { rows } = await run(fill(marked(def, def.text, args, sees, tenantScope), options[value]), args);
    return answer(name, def, rows.map(row => decode(name, def, row)));
  }
  const { rows } = await run(fill(marked(def, def.text, args, sees, tenantScope)), args);
  return answer(name, def, rows.map(row => decode(name, def, row)));
}

/** What a call of a query that is not paged answers: its rows, or, when it returns 'one' or 'optional', its one row. */
function answer(name: string, def: QueryDefinition, rows: unknown[]): unknown {
  if (!def.returns) return rows;
  if (rows.length > 1) {
    throw new TooManyRowsError(`orm: query ${name} returns ${def.returns === 'one' ? 'one row' : 'one row or none'}, and its statement read ${rows.length}`);
  }
  if (rows.length === 1) return rows[0];
  if (def.returns === 'optional') return null;
  throw new NotFoundError(`orm: query ${name} returns one row, and its statement read none`);
}
