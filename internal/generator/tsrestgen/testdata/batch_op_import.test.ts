/*
The API routes guide's import (batch_op_import.ts, #820) end to end, run by
TestGeneratedBatchOpImport with API_DIR set to the materialized package of
fixture-batch-op-import-api, CREATE_SQL to its database's create.sql and
SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to the database.
*/
import { afterAll, beforeAll, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import pg from 'pg';
import { Hono } from 'hono';
import { errorHandler, notFoundHandler } from '@superschematic/http-runtime/hono';
import { postgresQueue } from '@superschematic/http-runtime/postgres';
import { runWorker } from '@superschematic/http-runtime/worker';
import { createOrm } from '@schemas/fixture-batch-op-import-db-types/orm';
import { contactsUploadedQueue } from '@schemas/fixture-batch-op-import-db-types/queues';
import { parseIdentityUUID } from 'superscalar/scalars';
import { buildRouter } from './index';
import { implementations, workers } from './batch_op_import';

const dsn = process.env.SUPERSCHEMATIC_RULES_TEST_DATABASE_URL!;
const schema = `batch_op_import_${process.hrtime.bigint()}`;
const options = `-c search_path=${schema},public`;
const IMPORTER = parseIdentityUUID('00000000-0000-4000-8000-0000000000a1')!;
const admin = new pg.Client({ connectionString: dsn, options });
const pool = new pg.Pool({ connectionString: dsn, options, max: 6 });
const orm = createOrm(pool);
const deps = { db: pool, orm, logger: console } as never;
const app = new Hono();

beforeAll(async () => {
  await admin.connect();
  await admin.query(`CREATE SCHEMA ${schema}`);
  await admin.query(readFileSync(process.env.CREATE_SQL!, 'utf8'));
  app.route('/', buildRouter(implementations(deps), { authenticate: async () => ({ subject: IMPORTER, permissions: ['contacts.write'] }), orm } as never));
  app.notFound(notFoundHandler());
  app.onError(errorHandler());
});

afterAll(async () => {
  await pool.end();
  await admin.query(`DROP SCHEMA ${schema} CASCADE`);
  await admin.end();
});

async function upload(lines: readonly string[]): Promise<{ status: number; body: any }> {
  const form = new FormData();
  form.append('contacts', new File([lines.join('\n') + '\n'], 'contacts.ndjson'));
  const response = await app.request('/api/contact-imports', { method: 'POST', body: form });
  return { status: response.status, body: await response.json() };
}

const get = async (path: string): Promise<any> => ((await (await app.request(`/api/${path}`)).json()) as any).data;

/** Runs the worker, as a generated worker's entrypoint does, until the import id is settled. */
async function work(id: string): Promise<void> {
  const stop = new AbortController();
  const queue = postgresQueue(pool as never, contactsUploadedQueue);
  const { importContacts } = workers(deps);
  const running = runWorker(
    {
      name: queue.name,
      leaseSeconds: queue.leaseSeconds,
      claim: async (n, leaseSeconds) =>
        (await queue.claim(n, leaseSeconds)).map(claim => ({
          id: claim.id,
          token: claim.token,
          attempt: claim.attempt,
          handle: (signal: AbortSignal) => importContacts(claim.message, signal),
        })),
      extend: (messageId, token, leaseSeconds) => queue.extend(messageId, token, leaseSeconds),
      complete: (messageId, token) => queue.complete(messageId, token),
      fail: (messageId, token, cause) => queue.fail(messageId, token, cause),
      release: (messageId, token) => queue.release(messageId, token),
    },
    { signal: stop.signal, concurrency: 2, idleMs: 20 }
  );
  for (let tries = 0; tries < 500; tries++) {
    const { settled, lineCount } = await get(`contact-imports/${id}`);
    if (settled === lineCount) break;
    await Bun.sleep(20);
  }
  stop.abort();
  await running;
}

const contact = (n: number): string => JSON.stringify({ handle: `person-${n}`, name: `Person ${n}` });

test('an upload makes a contact of each line, as its uploader, and says which lines it refused', async () => {
  // 450 lines are three messages; line 150 repeats line 1's handle, and
  // line 3's name is empty.
  const lines = Array.from({ length: 450 }, (_, index) => contact(index + 1));
  lines[149] = contact(1);
  lines[2] = JSON.stringify({ handle: 'person-3', name: '' });
  const accepted = await upload(lines);
  expect(accepted).toMatchObject({ status: 200, body: { data: { lineCount: 450, settled: 0 } } });
  const id = accepted.body.data.id;
  await work(id);

  expect(await get(`contact-imports/${id}`)).toMatchObject({ lineCount: 450, settled: 450 });
  const { rows } = await admin.query('SELECT count(*)::int AS made, count(DISTINCT created_by)::int AS makers FROM contact');
  expect(rows).toEqual([{ made: 448, makers: 1 }]);
  const refused = await admin.query('SELECT line, problem FROM contact_import_line WHERE problem IS NOT NULL ORDER BY line');
  expect(refused.rows).toEqual([
    { line: 3, problem: 'the contact is not valid' },
    { line: 150, problem: 'a contact with that handle exists' },
  ]);
  expect((await get(`contact-imports/${id}/lines?limit=3`)).items.map((line: any) => line.line)).toEqual([1, 2, 3]);
});

test('a message handled again makes no contact twice', async () => {
  const before = (await admin.query('SELECT count(*)::int AS made FROM contact')).rows[0].made;
  const { body } = await upload([contact(1001), contact(1002), contact(1003)]);
  const id = body.data.id;
  const message = { contactImportId: id, uploadedBy: IMPORTER, firstLine: 1, lines: [contact(1001), contact(1002), contact(1003)] };
  const { importContacts } = workers(deps);
  // The first two lines settle before the worker goes away.
  await importContacts({ ...message, lines: message.lines.slice(0, 2) } as never, new AbortController().signal);
  await work(id);
  await importContacts(message as never, new AbortController().signal);
  expect((await admin.query('SELECT count(*)::int AS made FROM contact')).rows[0].made).toBe(before + 3);
  expect((await get(`contact-imports/${id}/lines`)).items.map((line: any) => line.problem ?? null)).toEqual([null, null, null]);
});

test('a file with a line that is no contact imports nothing', async () => {
  const before = (await admin.query('SELECT count(*)::int AS imports FROM contact_import')).rows[0].imports;
  const answer = await upload([contact(2001), '{"name":"No handle"}']);
  expect(answer).toMatchObject({ status: 400, body: { detail: 'Line 2 of contacts.ndjson is not a contact' } });
  expect((await admin.query('SELECT count(*)::int AS imports FROM contact_import')).rows[0].imports).toBe(before);
});
