// fixture-audience-queue-db's pages, which inherit their folder's audience
// through a queue (D156, #734), end to end on SQLite: the cases of
// audience_queue.test.ts, through the repositories of the ./orm/sqlite
// entry on openSqlite's connection to a file the package's
// sqlite/create.sql made. TestAudienceQueueEndToEndOnSQLite writes the
// file's create.sql beside this test and runs it; it needs no database
// server. A folder's change of audience commits without touching its
// pages: the folder's cascade trigger enqueues it on AudienceResolving,
// once however many changes it takes, and a page keeps the audience it had
// until the queue's worker runs resolveAudience (the ./d1 entry's, as a
// Worker's drain runs it over D1) for the message, a batch a statement.
// Right after, a page shows the folder's new audience.
import { Database } from 'bun:sqlite';
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { resolveAudience, type AudienceResolving } from '@superschematic/http-runtime/d1';
import { openSqlite, type SqliteDatabase } from '@superschematic/http-runtime/sqlite';
import { createOrm } from './orm-sqlite';
import type { FixtureAudienceQueueDbOrm } from './orm';
import { alice, aliceHyphenated, bob } from './harness';

/** How many pages the folder holds: more than one batch of resolveAudience's. */
const PAGES = 1234;

const BASE62 = '0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz';

/** A key in the base62 wire form as the file holds it: its hyphenated text. */
function uuidText(key: string): string {
  if (key.includes('-')) return key;
  let n = 0n;
  for (const c of key) n = n * 62n + BigInt(BASE62.indexOf(c));
  const hex = n.toString(16).padStart(32, '0');
  return `${hex.slice(0, 8)}-${hex.slice(8, 12)}-${hex.slice(12, 16)}-${hex.slice(16, 20)}-${hex.slice(20)}`;
}

describe('SQLite (openSqlite)', () => {
  let dir: string;
  let db: SqliteDatabase;
  /** Outside any operation: it reads and writes every row, as a job's writes do. */
  let system: FixtureAudienceQueueDbOrm;
  let asAlice: FixtureAudienceQueueDbOrm;
  let asBob: FixtureAudienceQueueDbOrm;

  /** A statement on the file, as a script would run it. */
  const sql = async (text: string, values: unknown[] = []) => (await db.prepare(text).bind(...(values as never[])).all<Record<string, any>>()).results;

  beforeAll(() => {
    dir = mkdtempSync(join(tmpdir(), 'ts-orm-audience-queue-sqlite-'));
    const file = join(dir, 'audience_queue.db');
    const ddl = new Database(file, { create: true });
    ddl.exec(readFileSync(new URL('./sqlite/create.sql', import.meta.url), 'utf8'));
    ddl.close();
    db = openSqlite(file);
    system = createOrm(db);
    asAlice = createOrm(db, alice);
    asBob = createOrm(db, bob);
  });

  afterAll(() => {
    db?.close();
    if (dir) rmSync(dir, { recursive: true, force: true });
  });

  /** A folder of alice's, everyone's, holding PAGES pages that inherit its audience, written in one statement. */
  const folderOfPages = async (): Promise<{ folder: string; folderText: string }> => {
    const folder = (await asAlice.folder.createOne({ name: 'a large folder', owner: alice, audience: 'everyone' } as never)).id as string;
    const folderText = uuidText(folder);
    await sql(
      `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ${PAGES})
       INSERT INTO page (folder_id, title, audience, created_by) SELECT ?1, 'page ' || i, 'inherit', ?2 FROM n`,
      [folderText, aliceHyphenated],
    );
    return { folder, folderText };
  };
  const visible = async (as: FixtureAudienceQueueDbOrm, folder: string) => (await as.page.findMany({ folderId: { eq: folder } } as never, { limit: 1 })).total;
  const messages = async (folderText: string) => (await sql('SELECT child_table, parent_key FROM audience_resolving_queue WHERE parent_key = ?1', [folderText])) as { child_table: string; parent_key: string }[];
  /** What a worker of the queue does: claims each ready message, resolves it and deletes it. */
  const drain = async (): Promise<number> => {
    const claimed = await sql("SELECT id, child_table, parent_key FROM audience_resolving_queue WHERE state = 'ready'");
    let resolved = 0;
    for (const row of claimed) {
      const message: AudienceResolving = { childTable: row.child_table, parentKey: row.parent_key };
      resolved += await resolveAudience(system, message, { batch: 100 });
      await sql('DELETE FROM audience_resolving_queue WHERE id = ?1', [row.id]);
    }
    return resolved;
  };

  test("a folder's change of audience commits without its pages, enqueued once on the folder's queue", async () => {
    const { folder, folderText } = await folderOfPages();
    expect(await visible(asBob, folder)).toBe(PAGES);
    await asAlice.folder.updateOne(folder as never, { audience: 'private' } as never);
    await asAlice.folder.updateOne(folder as never, { audience: 'named', audienceNamed: [] } as never);
    await asAlice.folder.updateOne(folder as never, { audience: 'private' } as never);
    // The pages keep the audience they had until the worker runs.
    expect(await visible(asBob, folder)).toBe(PAGES);
    expect(await messages(folderText)).toEqual([{ child_table: 'Page', parent_key: folderText }]);
    await drain();
  });

  test("a page read right after the worker drains the queue shows the folder's new audience", async () => {
    const { folder, folderText } = await folderOfPages();
    await asAlice.folder.updateOne(folder as never, { audience: 'private' } as never);
    expect(await visible(asBob, folder)).toBe(PAGES);
    expect(await drain()).toBe(PAGES);
    expect(await messages(folderText)).toEqual([]);
    expect(await visible(asBob, folder)).toBe(0);
    expect(await visible(asAlice, folder)).toBe(PAGES);
    // And back: the folder made everyone's again shows its pages to bob once the worker has run.
    await asAlice.folder.updateOne(folder as never, { audience: 'everyone' } as never);
    expect(await visible(asBob, folder)).toBe(0);
    expect(await drain()).toBe(PAGES);
    expect(await visible(asBob, folder)).toBe(PAGES);
  });
});
