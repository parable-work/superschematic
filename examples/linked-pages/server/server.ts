// The wiki's server: the router superschematic generates for wiki-api, over
// a SQLite file, with the search route, the worker that keeps the search
// index and empties the trash, and the web page.
//
//   bun server/server.ts            http://127.0.0.1:4180, data in wiki.db
//   PORT=5000 WIKI_DB=other.db bun server/server.ts
import { Database } from 'bun:sqlite';
import { fileURLToPath } from 'node:url';
import { Hono } from 'hono';
import { attachSqliteSubscriptions, behaviorSignalHook, createSubscriptionHub, type Principal } from '@superschematic/http-runtime';
import { indexSearch, searchRoutes } from '@superschematic/http-runtime/d1';
import { errorHandler, notFoundHandler } from '@superschematic/http-runtime/hono';
import { claimsOver, openSqlite, workerQueueOf } from '@superschematic/http-runtime/sqlite';
import { runWorkers } from '@superschematic/http-runtime/worker';
import { buildRouter, pageTimersQueues } from '@schemas/wiki-api-api';
import { createOrm } from '@schemas/wiki-db-types/orm/sqlite';
import { searchIndexingQueue } from '@schemas/wiki-db-types/queues';
import { people } from './people.ts';

const root = fileURLToPath(new URL('..', import.meta.url));

/** Makes the tables of a new file. An app whose schema changes plans migrations instead (superschematic migrate). */
async function createTables(file: string): Promise<void> {
  const database = new Database(file, { create: true });
  const made = database.query("SELECT 1 FROM sqlite_master WHERE name = 'page'").get();
  if (!made) database.exec(await Bun.file(`${root}/schemas/dist/sql/wiki-db/sqlite/create.sql`).text());
  database.close();
}

function callerOf(headers: Headers): Principal | null {
  const token = headers.get('authorization')?.replace(/^Bearer /i, '');
  const person = people.find(one => one.token === token);
  return person ? { subject: person.id, permissions: [] } : null;
}

export interface Wiki {
  readonly url: string;
  stop(): Promise<void>;
}

export async function startWiki(options: { file: string; port: number }): Promise<Wiki> {
  await createTables(options.file);
  const db = openSqlite(options.file);

  // The streams of the drafts hear each commit and signal through the hub.
  const subscriptions = createSubscriptionHub();
  attachSqliteSubscriptions(db, subscriptions);
  const orm = createOrm(db, { onBehaviorSignals: behaviorSignalHook(subscriptions) });

  // A write that changes a page's text enqueues the page, and a delete sets
  // the time its page leaves the trash. The worker indexes the one and
  // deletes the other for good.
  const stopping = new AbortController();
  const indexing = workerQueueOf(claimsOver(db, searchIndexingQueue), async message => {
    await indexSearch(orm, message);
  });
  const worker = runWorkers([indexing, ...pageTimersQueues(db, orm)], { signal: stopping.signal, idleMs: 200 });

  const app = new Hono();
  const search = searchRoutes({ orm, authenticate: async request => callerOf(request.headers) });
  app.get('/api/search', async c => (await search(c.req.raw)) ?? c.notFound());
  // Every operation of wiki-api is generated, so there is none to implement.
  const authenticate = Object.assign(async (ctx: { headers: Headers }) => callerOf(ctx.headers), { readsAuthorization: true });
  app.route('/', buildRouter({}, { authenticate, orm, subscriptions }));
  app.get('/', () => new Response(Bun.file(`${root}/web/index.html`)));
  app.get('/style.css', () => new Response(Bun.file(`${root}/web/style.css`)));
  app.get('/main.js', () => new Response(Bun.file(`${root}/web/dist/main.js`)));
  app.get('/main.css', () => new Response(Bun.file(`${root}/web/dist/main.css`)));
  app.notFound(notFoundHandler());
  app.onError(errorHandler());

  // A draft's stream stays open, so no connection is closed for being idle.
  const server = Bun.serve({ hostname: '127.0.0.1', port: options.port, idleTimeout: 0, fetch: request => app.fetch(request) });
  return {
    url: `http://127.0.0.1:${server.port}`,
    async stop() {
      stopping.abort();
      await worker;
      await server.stop(true);
      db.close();
    },
  };
}

if (import.meta.main) {
  const wiki = await startWiki({ file: process.env['WIKI_DB'] ?? 'wiki.db', port: Number(process.env['PORT'] ?? 4180) });
  console.log(`linked-pages: ${wiki.url}/?as=ann and ${wiki.url}/?as=bob`);
}
