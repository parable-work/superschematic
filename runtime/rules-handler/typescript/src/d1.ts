// @superschematic/rules-handler/d1: development mode on Cloudflare D1
// (D117, #590), with the tables SqliteStore and superschematic-rules-dev's
// SqliteStore create. Like the package's entry it imports nothing, so a
// Worker bundles it: give it the D1 binding and the handler's module, which
// a Worker imports as a WebAssembly.Module.

import { AsyncDev, type DevOptions } from './dev.js';
import { D1Store, type D1Database } from './d1-store.js';

export { D1Store, type D1Database, type D1PreparedStatement, type D1Value } from './d1-store.js';

/**
 * The development host over a D1 database, running the behaviors ported
 * onto the core. On Workers, pass the module as options.wasm (or a loaded
 * options.handler): a Worker reads no file beside its bundle.
 */
export async function openDev(db: D1Database, options: DevOptions = {}): Promise<AsyncDev> {
  return AsyncDev.open((layout, codec) => D1Store.open(db, layout, codec), options);
}
