/*
Run by TestPlTsErasesInvitations: the erasure executor over the tables and
the plan of fixture-share-db, whose Person is an @erasureRoot there.
*/
import { expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import { createRequire } from 'node:module';

const { FIXTURES, RUNTIME, ERASURE_DATABASE_URL: dsn } = process.env;
const pg = createRequire(`${RUNTIME}/package.json`)('pg');
const { ErasureExecutor } = await import(`${RUNTIME}/src/erasure.ts`);
const { PostgresErasureStore } = await import(`${RUNTIME}/src/erasure-postgres.ts`);
const { plan, tables } = await import(`${FIXTURES}/plan.ts`);

const id = (kind: number, n: number) => `${kind}0000000-0000-4000-8000-${String(n).padStart(12, '0')}`;
const [ADA, BOB, CYD] = [1, 2, 3].map(n => id(2, n)) as [string, string, string];
const TENANT = id(1, 1);
const doc = (...people: string[]) => JSON.stringify({ type: 'doc', content: [{ type: 'paragraph', content: people.map(key => ({ type: 'mention', attrs: { table: 'Person', key } })) }] });

test('erasing a person deletes the invitations to them and the mentions of them, and nobody else\'s', async () => {
  const schema = `pl_ts_erasure_${process.pid}_${Date.now()}`;
  const admin = new pg.Client({ connectionString: dsn });
  await admin.connect();
  await admin.query(`CREATE SCHEMA ${schema}`);
  const pool = new pg.Pool({ connectionString: dsn, options: `-c search_path=${schema},public`, max: 3 });
  try {
    await pool.query(readFileSync(`${FIXTURES}/postgres.sql`, 'utf8'));
    const invitation = (n: number, email: string, by: string, accepted?: string) =>
      `INSERT INTO invitation (tenant_id, id, email, target_type, target_id, level, invited_by, accepted_by) VALUES ('${TENANT}', '${id(7, n)}', '${email}', 'Page', '${id(6, n)}', 'read', '${by}', ${accepted ? `'${accepted}'` : 'NULL'});`;
    await pool.query(
      [
        `INSERT INTO workspace (id, host) VALUES ('${TENANT}', 'a.example');`,
        ...[ADA, BOB, CYD].map((person, i) => `INSERT INTO person (id, email, name) VALUES ('${person}', 'p${i}@example.com', 'P');`),
        `INSERT INTO page (tenant_id, id, title, rank, created_by, audience, body) VALUES ('${TENANT}', '${id(5, 1)}', 'T', 'a', '${ADA}', 'private', '${doc(BOB, CYD)}');`,
        invitation(1, 'p1@example.com', ADA),
        invitation(2, 'P1@Example.com', ADA),
        invitation(3, 'old@example.com', ADA, BOB),
        invitation(4, 'p2@example.com', ADA, CYD),
        invitation(5, 'p9@example.com', BOB),
      ].join('\n')
    );
    const transaction = async (run: (tx: unknown) => Promise<unknown>) => {
      const client = await pool.connect();
      try {
        await client.query('BEGIN');
        await client.query("SELECT set_config('app.tenant_bypass', 'on', true)");
        const value = await run(client);
        await client.query('COMMIT');
        return value;
      } catch (error) {
        await client.query('ROLLBACK');
        throw error;
      } finally {
        client.release();
      }
    };
    const store = new PostgresErasureStore({ asSystem: () => ({ transaction }) }, tables);
    const executor = new ErasureExecutor(store, [{ rootType: 'Person', approval: 'required', settleDelaySeconds: 0, tables: plan }]);
    const request = crypto.randomUUID();
    await executor.submit(request, { rootType: 'Person', rootId: BOB });
    const { request: inventoried } = await executor.advanceAll(request);
    await executor.approve(request, inventoried.inventoryDigest);
    const { request: deleted } = await executor.advanceAll(request);
    expect(deleted.stage).toBe('deleted');
    const left = async (sql: string) => (await pool.query(sql)).rows.map((row: { v: string }) => row.v);
    expect(await left('SELECT id::text AS v FROM invitation ORDER BY 1')).toEqual([id(7, 4), id(7, 5)]);
    expect(await left('SELECT person::text AS v FROM page_mentioned_people')).toEqual([CYD]);
    expect(await left('SELECT id::text AS v FROM person ORDER BY 1')).toEqual([ADA, CYD]);
  } finally {
    await pool.end();
    await admin.query(`DROP SCHEMA ${schema} CASCADE`);
    await admin.end();
  }
});
