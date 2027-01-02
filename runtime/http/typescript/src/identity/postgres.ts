import type { OrmQueryable } from '../orm.js';
import { schemaPoolOf, withTenantTransaction, type SchemaPool, type TenantScope } from '../schema-binding.js';
import { postgresPlaceholders } from '../sql-text.js';
import { currentTenant, isSystemBypass } from '../tenancy.js';
import { SqlIdentityStore, driveAsync, type SqlRow, type SqlRunner, type SqlStatement, type SqlWork } from './sqlstore.js';

/*
The identity store's Postgres binding over the npm package pg. It uses only
the methods it calls, typed here, so this module imports nothing from pg
and loads without it. The tables are not qualified with a schema: the
store finds them on the connection's search_path, or, over a pool bound to
a schema (schemaPool, #1094), in that schema, each statement and each
transaction with the schema's SET LOCAL search_path first. A statement
outside a transaction runs on the pool; a transaction takes a connection of
its own and returns it when it ends.
*/

/** The query config pg takes. */
export interface PgQueryConfig {
  text: string;
  values: unknown[];
}

/** What the store needs of a pg Client or PoolClient. */
export interface PgQueryable {
  query(config: PgQueryConfig): Promise<{ rows: Record<string, unknown>[]; rowCount: number | null }>;
}

/** What the store needs of a pg Pool. */
export interface PgPool extends PgQueryable {
  connect(): Promise<PgQueryable & { release(err?: Error | boolean): void }>;
}

async function execute(queryable: OrmQueryable, statement: SqlStatement): Promise<SqlRow[] | number> {
  const result = await queryable.query({ text: postgresPlaceholders(statement.sql), values: [...statement.params] });
  return statement.kind === 'rows' ? (result.rows as SqlRow[]) : (result.rowCount ?? 0);
}

/** The SqlRunner over a pg Pool. */
export function postgresRunner(pool: PgPool | SchemaPool): SqlRunner {
  const tenant = (): TenantScope | undefined => currentTenant() ?? (isSystemBypass() ? { bypass: true } : undefined);
  const drive = <T>(client: OrmQueryable, work: () => SqlWork<T>) => driveAsync(work(), statement => execute(client, statement));
  const runner: SqlRunner = {
    dialect: 'postgres',
    withAuthentication(read) {
      const scope = tenant();
      if (!scope && !schemaPoolOf(pool)) return read(runner);
      return withTenantTransaction(pool, scope, client => read({
        dialect: 'postgres',
        run: work => drive(client, work),
      }));
    },
    async run<T>(work: () => SqlWork<T>, transaction: boolean): Promise<T> {
      const scope = tenant();
      return transaction || scope ? withTenantTransaction(pool, scope, client => drive(client, work)) : drive(pool, work);
    },
  };
  return runner;
}

/** The identity store over a pg Pool whose connections find the schema's tables on their search_path. */
export function postgresIdentityStore(pool: PgPool | SchemaPool, descriptor: string | unknown): SqlIdentityStore {
  return new SqlIdentityStore(postgresRunner(pool), descriptor);
}
