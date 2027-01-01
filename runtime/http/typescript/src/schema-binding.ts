import type { OrmPool, OrmQueryable } from './orm.js';
import { quoteIdentifier } from './sql-text.js';

/*
A transaction of the repositories on Postgres, and the schema one is bound
to (#1094).

runTransaction is the one place a transaction of the repositories on
Postgres begins, commits and rolls back: an ORM's transaction, a write of
more than one statement, a @tenantScoped table's statement, and every
statement of an ORM bound to a schema. It imports nothing from pg, so the
repositories' runtime (./orm) stays free of it.

A host that serves many schemas of one database from one pool, behind a
pooler in transaction mode, cannot keep a session's search_path: the pooler
hands a transaction any server connection, and a session's setting would
stay on a connection another schema's request then takes. So an ORM opened
with a schema (OrmOptions.schema) runs every statement in a transaction
whose first statement is SET LOCAL search_path TO "<schema>", the one
schema alone: the setting ends with the transaction, and the connection
returns to the pool as it left it. A statement outside a transaction is
wrapped in one of its own. There is no session-level SET, and no fallback
to public.

A schema's name is held to one rule (checkSchemaName) before any statement
is written, and a name that fails it throws SchemaBindingError: so does a
dialect with no schemas, SQLite, and a connection of its own asked of a
bound pool, since a session's features (LISTEN, a session's advisory lock)
are not a transaction's and cannot be bound.

Extension schemas (extensionSchemas) are further schemas, after the target
one, that hold the extensions its tables use: SET LOCAL search_path TO
"app", "extensions". A CITEXT column's = and an unqualified pg_trgm or
pgcrypto function are found only where the extension is installed, and with
the target schema alone on the path an extension in public is not: a CITEXT
comparison then compares as text, with case, and a function is not found.
They are named, in order, and never added: an empty list is the target
schema alone. Each is held to the same rule, and one that is named twice,
that is the target schema, or that comes with no target schema is refused
before any statement.

A name the target schema lacks resolves in an extension schema, so an
extension schema holds extensions' objects alone, such as one created for
them (CREATE SCHEMA extensions; CREATE EXTENSION citext SCHEMA extensions).
The repositories ask the catalog nothing: the migrate runner, given the same
list (--extension-schema), refuses one that holds any other relation.
*/

/** Why a schema binding was refused. */
export type SchemaBindingReason =
  /** No schema where one is required. */
  | 'missing'
  /** The empty string. */
  | 'empty'
  /** A name that is no schema's (checkSchemaName). */
  | 'invalid'
  /** What cannot be bound to a schema: SQLite, a connection of its own, a pool bound to another schema. */
  | 'unsupported';

/**
 * The error of a schema binding that was refused (#1094): thrown before any
 * statement is written, so nothing runs unbound in its place.
 */
export class SchemaBindingError extends Error {
  readonly reason: SchemaBindingReason;

  constructor(reason: SchemaBindingReason, message: string) {
    super(message);
    this.name = 'SchemaBindingError';
    this.reason = reason;
  }
}

/** The most bytes a Postgres identifier holds (NAMEDATALEN - 1). */
export const MAX_SCHEMA_NAME_BYTES = 63;

const SCHEMA_NAME = /^[a-z_][a-z0-9_]*$/u;

/** A value as an error names it: its JSON, cut short. */
function shown(value: unknown): string {
  let text: string;
  try {
    text = JSON.stringify(value) ?? String(value);
  } catch {
    text = String(value);
  }
  return text.length > 80 ? `${text.slice(0, 77)}...` : text;
}

/**
 * schema when it is a schema's name, else throws SchemaBindingError: a
 * name is lowercase ASCII letters, digits and underscores, begins with a
 * letter or an underscore, is at most 63 bytes, does not begin with pg_,
 * and is not information_schema. undefined and null are missing, the empty
 * string is empty, and anything else that fails is invalid. public is a
 * name like any other: valid when given, and never assumed.
 */
export function checkSchemaName(schema: unknown): string {
  if (schema === undefined || schema === null) {
    throw new SchemaBindingError('missing', "orm: a schema is required, and none was given; nothing runs on the connection's own search_path in its place");
  }
  if (typeof schema !== 'string') {
    throw new SchemaBindingError('invalid', `orm: a schema is its name, a string, not ${shown(schema)}`);
  }
  if (schema === '') {
    throw new SchemaBindingError('empty', "orm: a schema's name is not empty; nothing runs on the connection's own search_path in its place");
  }
  if (!SCHEMA_NAME.test(schema) || schema.length > MAX_SCHEMA_NAME_BYTES || schema.startsWith('pg_') || schema === 'information_schema') {
    throw new SchemaBindingError(
      'invalid',
      `orm: ${shown(schema)} is no schema's name: lowercase letters, digits and underscores, beginning with a letter or an underscore, at most ${MAX_SCHEMA_NAME_BYTES} bytes, not beginning with pg_, and not information_schema`
    );
  }
  return schema;
}

/** Whether schema is a schema's name (checkSchemaName). */
export function isSchemaName(schema: unknown): schema is string {
  try {
    checkSchemaName(schema);
    return true;
  } catch {
    return false;
  }
}

/**
 * The extension schemas of a binding to schema, each checked: the names
 * as given, in their order. Throws SchemaBindingError for what is no list
 * of names, for a name that is no schema's (checkSchemaName), for one named
 * twice, and for one that is the target schema itself. No list is none.
 */
export function checkExtensionSchemas(schema: string, extensionSchemas: unknown): string[] {
  if (extensionSchemas === undefined || extensionSchemas === null) return [];
  if (!Array.isArray(extensionSchemas)) {
    throw new SchemaBindingError('invalid', `orm: extensionSchemas is a list of schemas' names, not ${shown(extensionSchemas)}`);
  }
  const out: string[] = [];
  for (const extension of extensionSchemas) {
    const name = checkSchemaName(extension);
    if (name === schema) {
      throw new SchemaBindingError('invalid', `orm: the extension schema ${shown(name)} is the schema the binding is to; list the schemas that hold its extensions beside it`);
    }
    if (out.includes(name)) {
      throw new SchemaBindingError('invalid', `orm: the extension schema ${shown(name)} is named twice`);
    }
    out.push(name);
  }
  return out;
}

/**
 * The statement that sets a transaction's search_path to schema, then each
 * of extensionSchemas in their order, and nothing else; throws
 * SchemaBindingError for a name that is no schema's, and for extension
 * schemas checkExtensionSchemas refuses.
 */
export function searchPathStatement(schema: string, extensionSchemas: readonly string[] = []): string {
  const name = checkSchemaName(schema);
  return `SET LOCAL search_path TO ${[name, ...checkExtensionSchemas(name, extensionSchemas)].map(quoteIdentifier).join(', ')}`;
}

/** A statement a transaction runs before its work, and its values. */
export interface TransactionStatement {
  readonly sql: string;
  readonly values: unknown[];
}

/** The rows a transaction may use: one tenant's, or all of them for a system job. */
export type TenantScope = { readonly tenantId: string } | { readonly bypass: true };

const TENANT_SET_LOCAL = "SELECT set_config('app.tenant_id', $1, true)";
export const TENANT_BYPASS_LOCAL = "SELECT set_config('app.tenant_bypass', 'on', true)";

/** The transaction-local setting for scope, with the table's own SQL when supplied. */
export function tenantStatement(scope: TenantScope, sql?: string): { sql: string; values: string[] } {
  return 'tenantId' in scope ? { sql: sql ?? TENANT_SET_LOCAL, values: [scope.tenantId] } : { sql: sql ?? TENANT_BYPASS_LOCAL, values: [] };
}

/** What a Postgres store needs of a pool to run a transaction. */
export interface TransactionPool {
  connect(): Promise<OrmQueryable & { release(err?: Error | boolean): void }>;
}

// A host's pg adapter may have a transaction method unrelated to the
// ORM's transaction(begin, fn). Use only its connection in that case.
function plainPool(pool: TransactionPool): TransactionPool {
  return { connect: () => pool.connect() };
}

/** Runs fn in one transaction, setting any tenant after the bound schema's search_path. */
export function withTenantTransaction<T>(pool: TransactionPool, scope: TenantScope | undefined, fn: (client: OrmQueryable) => Promise<T>): Promise<T> {
  const owner = schemaPoolOf(pool) ?? plainPool(pool);
  return runTransaction(owner, 'BEGIN', scope ? [tenantStatement(scope)] : [], fn);
}

/**
 * Runs fn on a connection of pool, in a transaction begin opens, and
 * commits; rolls back when fn throws. first runs after begin and before
 * fn, in order: a bound schema's SET LOCAL search_path, then a tenant's
 * set_config. A connection whose transaction could not be ended is not
 * returned to the pool.
 *
 * Every transaction of the repositories on Postgres runs here, so what a
 * transaction does when it begins, commits or rolls back is written once.
 */
export async function runTransaction<T>(
  pool: TransactionPool & Pick<OrmPool, 'transaction'>,
  begin: string,
  first: readonly TransactionStatement[],
  fn: (client: OrmQueryable) => Promise<T>
): Promise<T> {
  const work = async (client: OrmQueryable): Promise<T> => {
    for (const statement of first) {
      await client.query({ text: statement.sql, values: statement.values });
    }
    return fn(client);
  };
  // A schema-bound pool rejects connect. Its transaction sets the
  // search_path before work applies any tenant setting.
  if (pool.transaction) return pool.transaction(begin, work);

  const client = await pool.connect();
  let broken: Error | undefined;
  try {
    await client.query({ text: begin, values: [] });
    let out: T;
    try {
      out = await work(client);
    } catch (error) {
      try {
        await client.query({ text: 'ROLLBACK', values: [] });
      } catch (rollbackError) {
        broken = rollbackError instanceof Error ? rollbackError : new Error(String(rollbackError));
      }
      throw error;
    }
    try {
      await client.query({ text: 'COMMIT', values: [] });
    } catch (error) {
      broken = error instanceof Error ? error : new Error(String(error));
      throw error;
    }
    return out;
  } finally {
    client.release(broken ?? false);
  }
}

/** The key a pool bound to a schema holds the schema's name under, which no pg Pool and no ORM holds. */
const BOUND_SCHEMA = Symbol.for('superschematic.pool.schema');

/** The key a pool bound to a schema holds its extension schemas under. */
const BOUND_EXTENSIONS = Symbol.for('superschematic.pool.extensionSchemas');

/** What schemaPool binds a pool with beside its schema. */
export interface SchemaPoolOptions {
  /** The schemas, after the target one, that hold the extensions its tables use, in the order the search_path names them (checkExtensionSchemas). */
  readonly extensionSchemas?: readonly string[];
}

/**
 * A pool bound to one schema (schemaPool): its query runs a statement in a
 * transaction of its own, and its transaction runs fn in one, each with the
 * schema's SET LOCAL search_path first. Its connect rejects with
 * SchemaBindingError.
 */
export interface SchemaPool extends OrmPool {
  /** The schema every statement of the pool runs in. */
  readonly schema: string;
  /** The schemas after it on the search_path, which hold its extensions; none for most. */
  readonly extensionSchemas: readonly string[];
  transaction<T>(begin: string, fn: (client: OrmQueryable) => Promise<T>): Promise<T>;
}

/** The schema a pool is bound to (schemaPool), or undefined for a pool that is bound to none. */
export function boundSchemaOf(pool: unknown): string | undefined {
  if (pool === null || typeof pool !== 'object') return undefined;
  const schema = (pool as { [BOUND_SCHEMA]?: unknown })[BOUND_SCHEMA];
  return typeof schema === 'string' ? schema : undefined;
}

/** The extension schemas a pool schemaPool bound names after its schema, or none. */
export function boundExtensionSchemasOf(pool: unknown): readonly string[] {
  if (boundSchemaOf(pool) === undefined) return [];
  const extensions = (pool as { [BOUND_EXTENSIONS]?: unknown })[BOUND_EXTENSIONS];
  return Array.isArray(extensions) ? (extensions as readonly string[]) : [];
}

/** pool when it is one schemaPool bound, else undefined. */
export function schemaPoolOf(pool: unknown): SchemaPool | undefined {
  return boundSchemaOf(pool) === undefined ? undefined : (pool as SchemaPool);
}

/**
 * pool bound to schema (#1094): every statement it runs is in a
 * transaction whose first statement sets the transaction's search_path to
 * the schema alone, so the connection returns to the pool as it left it.
 * It is what an ORM opened with OrmOptions.schema runs on, and what a host
 * hands whatever else reads the schema's tables through a pool's query: a
 * queue's enqueue and claims, the identity store, the idempotency store.
 *
 * options.extensionSchemas names the schemas that hold its extensions,
 * after it on the search_path: SET LOCAL search_path TO "app",
 * "extensions". Each holds extensions' objects alone, which the migrate
 * runner, given the same list, holds it to.
 *
 * Throws SchemaBindingError for a name that is no schema's, for extension
 * schemas checkExtensionSchemas refuses, for a pool over SQLite, and for a
 * pool bound to another schema or other extension schemas. A pool bound to
 * the same schema and extension schemas is returned as it is.
 */
export function schemaPool(pool: OrmPool, schema: string, options: SchemaPoolOptions = {}): SchemaPool {
  const name = checkSchemaName(schema);
  const extensions = checkExtensionSchemas(name, options.extensionSchemas);
  if (pool.sqlite !== undefined) {
    throw new SchemaBindingError('unsupported', `orm: SQLite has no schemas, so its repositories are bound to none: ${shown(name)} was given`);
  }
  const bound = boundSchemaOf(pool);
  if (bound !== undefined) {
    const held = boundExtensionSchemasOf(pool);
    if (bound === name && held.length === extensions.length && held.every((extension, i) => extension === extensions[i])) return pool as SchemaPool;
    throw new SchemaBindingError(
      'unsupported',
      `orm: the pool is bound to the schema ${shown(bound)}${held.length > 0 ? ` with the extension schemas ${shown(held)}` : ''}, and cannot be bound to ${shown(name)}${extensions.length > 0 ? ` with ${shown(extensions)}` : ''} too; bind the pool it was made over`
    );
  }
  const searchPath: TransactionStatement = { sql: searchPathStatement(name, extensions), values: [] };
  const raw = plainPool(pool);
  const transaction = <T>(begin: string, fn: (client: OrmQueryable) => Promise<T>): Promise<T> => runTransaction(raw, begin, [searchPath], fn);
  const out: SchemaPool & { readonly [BOUND_SCHEMA]: string; readonly [BOUND_EXTENSIONS]: readonly string[] } = {
    [BOUND_SCHEMA]: name,
    [BOUND_EXTENSIONS]: extensions,
    schema: name,
    extensionSchemas: extensions,
    // As pg's query takes its arguments: a config, or a text and its values.
    query: ((...args: unknown[]) => transaction('BEGIN', client => (client.query as (...given: unknown[]) => ReturnType<OrmQueryable['query']>)(...args))) as OrmQueryable['query'],
    transaction,
    connect: () =>
      Promise.reject(
        new SchemaBindingError(
          'unsupported',
          `orm: a connection of its own cannot be bound to the schema ${shown(name)}: its search_path would be the session's, which a pooler in transaction mode does not keep. Run the statements in a transaction, or give what needs a session (LISTEN, a session's advisory lock) a pool that is bound to no schema and connects to Postgres itself`
        )
      ),
  };
  return out;
}
