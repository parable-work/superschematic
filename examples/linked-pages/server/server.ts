// The wiki's server: the router superschematic generates for wiki-api, over
// a SQLite file, with the search route, the worker that keeps the search
// index, empties the trash and tells the people a page mentions, and the web
// page.
//
//   bun server/server.ts            http://127.0.0.1:4180, data in wiki.db
//   PORT=5000 WIKI_DB=other.db bun server/server.ts
import { Database } from 'bun:sqlite';
import { fileURLToPath } from 'node:url';
import { Hono } from 'hono';
import { attachSqliteSubscriptions, behaviorSignalHook, createSubscriptionHub, notFound, type Principal, type RequestContext } from '@superschematic/http-runtime';
import { createNotifier, indexSearch, notifierRoutes, searchRoutes, shareLinkAuthenticator } from '@superschematic/http-runtime/d1';
import { errorHandler, notFoundHandler } from '@superschematic/http-runtime/hono';
import { claimsOver, openSqlite, workerQueueOf } from '@superschematic/http-runtime/sqlite';
import { runWorkers, type WorkerQueue } from '@superschematic/http-runtime/worker';
import { buildRouter, pageTimersQueues } from '@schemas/wiki-api-api';
import type { ContactEmail, IdentityUUID } from '@schemas/wiki-db-types';
import { createOrm } from '@schemas/wiki-db-types/orm/sqlite';
import { noticeWorkQueue, pageMentionsQueue, searchIndexingQueue } from '@schemas/wiki-db-types/queues';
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
  return person ? { subject: person.id, permissions: [], ...(person.guest ? { guest: true } : {}) } : null;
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

  // A document mentions people by their rows, which also say who is a guest.
  const persons = orm.asSystem().person;
  for (const { id, name, guest = false } of people) {
    const row = { id: id as IdentityUUID, name, email: `${name.toLowerCase()}@wiki.example` as ContactEmail, guest };
    if (!(await persons.findOne({ id: { eq: row.id } }))) await persons.createOne(row);
  }

  // A write that changes a page's text enqueues the page, and one that
  // mentions someone new enqueues them. A delete sets the time its page
  // leaves the trash. The worker indexes the first, tells the second, and
  // deletes the third for good.
  const stopping = new AbortController();
  const indexing = workerQueueOf(claimsOver(db, searchIndexingQueue), async message => {
    await indexSearch(orm, message);
  });
  const notifier = createNotifier({ orm, dispatch: noticeWorkQueue });
  const mentioned = claimsOver(db, pageMentionsQueue);
  const mentions: WorkerQueue = {
    ...workerQueueOf(mentioned, async () => {}),
    // The notifier takes the message's id too, so that one handled twice tells once.
    claim: async (n, lease) => (await mentioned.claim(n, lease)).map(({ message, ...claim }) => ({ ...claim, handle: () => notifier.mentioned(message, claim.id) })),
  };
  const worker = runWorkers([indexing, mentions, notifier.workerQueue(db), ...pageTimersQueues(db, orm)], { signal: stopping.signal, idleMs: 200 });

  const app = new Hono();
  const caller = async (request: Request) => callerOf(request.headers);
  const search = searchRoutes({ orm, authenticate: caller });
  app.get('/api/search', async c => (await search(c.req.raw)) ?? c.notFound());
  const inbox = notifierRoutes({ notifier, slots: [], authenticate: caller });
  app.get('/api/inbox', async c => (await inbox(c.req.raw)) ?? c.notFound());

  // Whoever signs in is who they are, and a request with a link and no
  // sign-in is the link, which reaches what the build opened to links.
  const signedIn = Object.assign(async (ctx: RequestContext) => callerOf(ctx.headers), { readsAuthorization: true });
  const authenticate = shareLinkAuthenticator({ orm, inner: signedIn });
  // The one operation of wiki-api that the build does not serve by itself.
  const pages = {
    async openedLink(_args: unknown, { principal }: RequestContext) {
      const id = principal?.links?.[0] as IdentityUUID | undefined;
      const link = id ? await orm.asSystem().shareLink.findOne({ id: { eq: id } }) : null;
      if (!link) throw notFound('The request carries no link');
      return { page: link.targetId, level: link.level };
    },
  };
  app.route('/', buildRouter({ pages }, { authenticate, orm, subscriptions }));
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
  console.log(`linked-pages: ${people.map(({ name }) => `${wiki.url}/?as=${name.toLowerCase()}`).join(', ')}`);
}
