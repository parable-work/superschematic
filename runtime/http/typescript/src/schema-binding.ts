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

/** The statement that sets a transaction's search_path to schema alone; throws SchemaBindingError for a name that is no schema's. */
export function searchPathStatement(schema: string): string {
  return `SET LOCAL search_path TO ${quoteIdentifier(checkSchemaName(schema))}`;
}

/** A statement a transaction runs before its work, and its values. */
export interface TransactionStatement {
  readonly sql: string;
  readonly values: unknown[];
}

/** What runTransaction needs of a pg Pool: a connection of its own. */
export interface TransactionPool {
  connect(): Promise<OrmQueryable & { release(err?: Error | boolean): void }>;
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
  pool: TransactionPool,
  begin: string,
  first: readonly TransactionStatement[],
  fn: (client: OrmQueryable) => Promise<T>
): Promise<T> {
  const client = await pool.connect();
  let broken: Error | undefined;
  try {
    await client.query({ text: begin, values: [] });
    let out: T;
    try {
      for (const statement of first) {
        await client.query({ text: statement.sql, values: statement.values });
      }
      out = await fn(client);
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

/**
 * A pool bound to one schema (schemaPool): its query runs a statement in a
 * transaction of its own, and its transaction runs fn in one, each with the
 * schema's SET LOCAL search_path first. Its connect rejects with
 * SchemaBindingError.
 */
export interface SchemaPool extends OrmPool {
  /** The schema every statement of the pool runs in. */
  readonly schema: string;
  transaction<T>(begin: string, fn: (client: OrmQueryable) => Promise<T>): Promise<T>;
}

/** The schema a pool is bound to (schemaPool), or undefined for a pool that is bound to none. */
export function boundSchemaOf(pool: unknown): string | undefined {
  if (pool === null || typeof pool !== 'object') return undefined;
  const schema = (pool as { [BOUND_SCHEMA]?: unknown })[BOUND_SCHEMA];
  return typeof schema === 'string' ? schema : undefined;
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
 * Throws SchemaBindingError for a name that is no schema's, for a pool
 * over SQLite, and for a pool bound to another schema. A pool bound to the
 * same schema is returned as it is.
 */
export function schemaPool(pool: OrmPool, schema: string): SchemaPool {
  const name = checkSchemaName(schema);
  if (pool.sqlite !== undefined) {
    throw new SchemaBindingError('unsupported', `orm: SQLite has no schemas, so its repositories are bound to none: ${shown(name)} was given`);
  }
  const bound = boundSchemaOf(pool);
  if (bound !== undefined) {
    if (bound === name) return pool as SchemaPool;
    throw new SchemaBindingError('unsupported', `orm: the pool is bound to the schema ${shown(bound)}, and cannot be bound to ${shown(name)} too; bind the pool it was made over`);
  }
  const searchPath: TransactionStatement = { sql: searchPathStatement(name), values: [] };
  const transaction = <T>(begin: string, fn: (client: OrmQueryable) => Promise<T>): Promise<T> => runTransaction(pool, begin, [searchPath], fn);
  const out: SchemaPool & { readonly [BOUND_SCHEMA]: string } = {
    [BOUND_SCHEMA]: name,
    schema: name,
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
