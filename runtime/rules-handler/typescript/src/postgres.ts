// @superschematic/rules-handler/postgres: development mode in a schema of a
// Postgres database (D117, #590), with the tables superschematic-rules-dev's
// PgStore creates, so a schema one host wrote the other reads and writes
// on. It connects with pg, which the package names as an optional peer:
// this entry runs where pg does (Bun and Node), and the package's entry
// imports nothing. PostgresStore takes any connection of pg's shape, a
// PoolClient among them, and AsyncDev drives it.

import pg from 'pg';
import { AsyncDev, type DevOptions } from './dev.js';
import { JSON_CODEC, type Codec } from './json.js';
import { PostgresStore, type PostgresConnection } from './postgres-store.js';
import type { HandlerModule } from './wasm.js';

export { PostgresStore, type PostgresConnection, type PostgresResult } from './postgres-store.js';

/** The schema superschematic-dev keeps its tables in unless told another (--schema). */
export const DEFAULT_SCHEMA = 'superschematic_dev';

/**
 * A connection to the database a URL names, its sslmode read by pg. The
 * store holds one connection for its life, since a request's transaction
 * spans its reads and its unit; close it with the store's close.
 */
export async function connectPostgres(url: string): Promise<PostgresConnection> {
  const client = new pg.Client({ connectionString: url });
  // A connection lost while idle fails the store's next statement, which
  // refuses its request as internal, rather than the process.
  client.on('error', () => {});
  await client.connect();
  return client;
}

/** The development layout in a schema of the database a URL names, its tables created when they are not there. */
export async function postgresStore(url: string, handler: HandlerModule, schema: string = DEFAULT_SCHEMA, codec: Codec = JSON_CODEC): Promise<PostgresStore> {
  const connection = await connectPostgres(url);
  try {
    return await PostgresStore.open(connection, schema, handler.layout(), codec);
  } catch (error) {
    await connection.end?.();
    throw error;
  }
}

/** How openDev opens the store beside the host's own options. */
export interface PostgresDevOptions extends DevOptions {
  /** The schema the tables are in: DEFAULT_SCHEMA unless given. */
  readonly schema?: string;
}

/**
 * The development host over a schema of the Postgres database a URL names,
 * running the behaviors ported onto the core. Close it with
 * (dev.store as PostgresStore).close().
 */
export async function openDev(url: string, options: PostgresDevOptions = {}): Promise<AsyncDev> {
  const { schema = DEFAULT_SCHEMA, ...rest } = options;
  return AsyncDev.open(async (layout, codec) => {
    const connection = await connectPostgres(url);
    try {
      return await PostgresStore.open(connection, schema, layout, codec);
    } catch (error) {
      await connection.end?.();
      throw error;
    }
  }, rest);
}
