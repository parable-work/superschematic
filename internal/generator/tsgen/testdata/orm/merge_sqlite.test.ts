// fixture-merge-sqlite-db's merges end to end on SQLite (D147, D182, #611):
// TestMergeIntoOnSQLite generates the package with ./orm/sqlite, type-checks
// it, applies sqlite/create.sql to a file opened with openSqlite, and runs
// every merge case plus D1 refusal without needing a Postgres server.
import { Database } from 'bun:sqlite';
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { MergeError, NoUserError, NotFoundError, type SqlDatabase } from '@superschematic/http-runtime/d1';
import { openSqlite, type SqliteDatabase } from '@superschematic/http-runtime/sqlite';
import { createOrm } from './orm-sqlite';
import type { FixtureMergeSqliteDbOrm } from './orm';
import { alice, aliceHyphenated } from './harness';

describe('SQLite (openSqlite)', () => {
  let dir: string;
  let db: SqliteDatabase;
  let orm: FixtureMergeSqliteDbOrm;

  beforeAll(() => {
    dir = mkdtempSync(join(tmpdir(), 'ts-orm-merge-sqlite-'));
    const file = join(dir, 'merge.db');
    const ddl = new Database(file, { create: true });
    ddl.exec(readFileSync(new URL('./create.sqlite.sql', import.meta.url), 'utf8'));
    ddl.close();
    db = openSqlite(file);
    orm = createOrm(db, alice);
  });

  afterAll(() => {
    db?.close();
    if (dir) rmSync(dir, { recursive: true, force: true });
  });

  const count = async (text: string, values: unknown[] = []): Promise<number> => {
    const row = await db.prepare(text).bind(...(values as never[])).first<{ n: number }>();
    return Number(row?.n ?? 0);
  };
  const label = async (name: string): Promise<string> => (await orm.label.createOne({ name } as never)).id;
  const document = async (title: string): Promise<string> => (await orm.document.createOne({ title } as never)).id;
  const customer = async (name: string): Promise<string> => (await orm.customer.createOne({ name } as never)).id;
  const tag = async (documentId: string, labelId: string): Promise<void> => {
    await orm.documentLabel.createOne({ documentId, labelId } as never);
  };

  test('a merge repoints every relation that references the row and deletes it softly, on SQLite', async () => {
    const bug = await label('bug');
    const defect = await label('defect');
    const crash = await label('crash');
    await orm.label.updateOne(crash, { parentId: defect } as never);
    const one = await document('one');
    const two = await document('two');
    await tag(one, defect);
    await tag(two, defect);
    const first = await orm.labelNote.createOne({ labelId: defect, text: 'first' } as never);
    await orm.labelNote.createOne({ labelId: defect, text: 'second' } as never);
    await db.prepare(`UPDATE label_note SET updated_at = '2000-01-01T00:00:00.000Z', updated_by = NULL`).run();

    const result = await orm.label.mergeInto({ from: defect, into: bug });
    expect(result).toEqual({ repointed: { DocumentLabel: 2, Label: 1, LabelNote: 2 }, deleted: {} });
    expect((await orm.documentLabel.findMany({ labelId: { eq: bug } } as never)).rows.length).toBe(2);
    expect((await orm.label.getOne(crash)) as { parentId: string }).toMatchObject({ parentId: bug });
    const note = (await orm.labelNote.getOne(first.id)) as { labelId: string; updatedBy: string; updatedAt: Date };
    expect(note.labelId).toBe(bug);
    expect(note.updatedBy).toBe(alice);
    expect(Date.now() - note.updatedAt.getTime()).toBeLessThan(10 * 60 * 1000);
    // The notes' fence covers the label, so the repoint advanced it.
    expect(await count(`SELECT count(*) AS n FROM label_note n JOIN label l ON l.id = n.label_id WHERE l.name = 'bug' AND n.revision = 1`)).toBe(2);
    // defect is deleted softly, by alice, and no live row.
    await expect(orm.label.getOne(defect)).rejects.toThrow(NotFoundError);
    expect(await count(`SELECT count(*) AS n FROM label WHERE name = 'defect' AND deleted_at IS NOT NULL AND deleted_by = ?1`, [aliceHyphenated])).toBe(1);
    expect((await orm.label.getOne(bug)) as { name: string }).toMatchObject({ name: 'bug' });
  });

  test('a row a unique index would refuse is deleted, and the rest repointed, on SQLite', async () => {
    const ui = await label('ui');
    const frontend = await label('frontend');
    const both = await document('both');
    const only = await document('only');
    await tag(both, ui);
    await tag(both, frontend);
    await tag(only, frontend);
    expect(await orm.label.mergeInto({ from: frontend, into: ui })).toEqual({ repointed: { DocumentLabel: 1 }, deleted: { DocumentLabel: 1 } });
    expect((await orm.documentLabel.findMany({ documentId: { eq: both } } as never)).rows.length).toBe(1);
    expect((await orm.documentLabel.findMany({ labelId: { eq: ui } } as never)).rows.length).toBe(2);
  });

  test('on a soft-deletable table the refused row is stamped deleted where the index holds live rows alone, on SQLite', async () => {
    const api = await label('api');
    const rest = await label('rest');
    const follow = (subscriber: string, labelId: string) => orm.subscription.createOne({ subscriber, labelId } as never);
    await follow('grace', api);
    const gracesOld = await follow('grace', rest);
    await follow('linus', rest);
    const alansOld = await follow('alan', rest);
    await orm.subscription.deleteOne(alansOld.id);
    await follow('alan', api);
    expect(await orm.label.mergeInto({ from: rest, into: api })).toEqual({ repointed: { Subscription: 2 }, deleted: { Subscription: 1 } });
    const live = (await orm.subscription.findMany({ labelId: { eq: api } } as never)).rows as { subscriber: string }[];
    expect(live.map(row => row.subscriber).sort()).toEqual(['alan', 'grace', 'linus']);
    await expect(orm.subscription.getOne(gracesOld.id)).rejects.toThrow(NotFoundError);
    expect(await count(`SELECT count(*) AS n FROM subscription WHERE subscriber = 'grace' AND deleted_at IS NOT NULL AND deleted_by = ?1`, [aliceHyphenated])).toBe(1);
  });

  test("a unique index over an expression that reads the relation's column finds its collisions, on SQLite", async () => {
    const kept = await label('kept');
    const gone = await label('gone');
    await orm.labelCode.createOne({ labelId: kept, code: 'x1' } as never);
    await orm.labelCode.createOne({ labelId: gone, code: 'X1' } as never);
    await orm.labelCode.createOne({ labelId: gone, code: 'y2' } as never);
    expect(await orm.label.mergeInto({ from: gone, into: kept })).toEqual({ repointed: { LabelCode: 1 }, deleted: { LabelCode: 1 } });
    const codes = (await orm.labelCode.findMany({ labelId: { eq: kept } } as never)).rows as { code: string }[];
    expect(codes.map(row => row.code).sort()).toEqual(['x1', 'y2']);
  });

  test('a table that deletes for good loses the row merged away, through the core, on SQLite', async () => {
    const acme = await customer('Acme');
    const acmeInc = await customer('Acme Inc');
    await orm.customerProfile.createOne({ customerId: acme, bio: 'kept' } as never);
    await orm.customerProfile.createOne({ customerId: acmeInc, bio: 'dropped' } as never);
    await orm.purchase.createOne({ customerId: acmeInc, total: 10 } as never);
    await orm.purchase.createOne({ customerId: acmeInc, total: 20 } as never);
    await db.prepare(`INSERT INTO address (id, line, customer_id) SELECT ?1, '1 Main St', id FROM customer WHERE name = 'Acme Inc'`).bind(crypto.randomUUID()).run();
    expect(await orm.customer.mergeInto({ from: acmeInc, into: acme })).toEqual({ repointed: { Address: 1, Purchase: 2 }, deleted: { CustomerProfile: 1 } });
    expect(await count(`SELECT count(*) AS n FROM address a JOIN customer c ON c.id = a.customer_id WHERE c.name = 'Acme'`)).toBe(1);
    await expect(orm.customer.getOne(acmeInc)).rejects.toThrow(NotFoundError);
    expect(await count(`SELECT count(*) AS n FROM customer WHERE name = 'Acme Inc'`)).toBe(0);
    const profiles = (await orm.customerProfile.findMany({ customerId: { eq: acme } } as never)).rows as { bio: string }[];
    expect(profiles.map(row => row.bio)).toEqual(['kept']);
    expect((await orm.purchase.findMany({ customerId: { eq: acme } } as never)).rows.length).toBe(2);
  });

  test('a merge of a row into itself, of a row that is gone, and into a row that references it is refused and writes nothing, on SQLite', async () => {
    const parent = await label('parent');
    const child = await label('child');
    await orm.label.updateOne(child, { parentId: parent } as never);
    const doc = await document('tagged');
    await tag(doc, parent);
    const refusal = async (merge: Promise<unknown>): Promise<unknown> => merge.then(() => undefined, (error: unknown) => error);
    expect(await refusal(orm.label.mergeInto({ from: parent, into: parent }))).toMatchObject({ name: 'MergeError', code: 'self' });
    const selfReference = await refusal(orm.label.mergeInto({ from: parent, into: child }));
    expect(selfReference).toBeInstanceOf(MergeError);
    expect(selfReference).toMatchObject({ code: 'self_reference' });
    // grandchild sits two steps under parent: merged into it, child and grandchild would sit under one another.
    const grandchild = await label('grandchild');
    await orm.label.updateOne(grandchild, { parentId: child } as never);
    expect(await refusal(orm.label.mergeInto({ from: parent, into: grandchild }))).toMatchObject({ name: 'MergeError', code: 'self_reference' });
    const missing = await label('missing');
    await orm.label.hardDeleteOne(missing);
    await expect(orm.label.mergeInto({ from: missing, into: parent })).rejects.toThrow(NotFoundError);
    await expect(orm.label.mergeInto({ from: parent, into: missing })).rejects.toThrow(NotFoundError);
    const deleted = await label('deleted');
    await orm.label.deleteOne(deleted);
    await expect(orm.label.mergeInto({ from: deleted, into: parent })).rejects.toThrow(NotFoundError);
    expect((await orm.documentLabel.findMany({ labelId: { eq: parent } } as never)).rows.length).toBe(1);
    expect((await orm.label.getOne(parent)) as { name: string }).toMatchObject({ name: 'parent' });
  });

  test('a merge in a transaction rolls back with it, on SQLite', async () => {
    const stays = await label('stays');
    const goes = await label('goes');
    const doc = await document('undone');
    await tag(doc, goes);
    const abort = new Error('abort');
    await expect(
      orm.transaction(async tx => {
        expect(await tx.label.mergeInto({ from: goes, into: stays })).toEqual({ repointed: { DocumentLabel: 1 }, deleted: {} });
        throw abort;
      })
    ).rejects.toBe(abort);
    expect((await orm.documentLabel.findMany({ labelId: { eq: goes } } as never)).rows.length).toBe(1);
    expect((await orm.label.getOne(goes)) as { name: string }).toMatchObject({ name: 'goes' });

    // A merge refused in a transaction rolls back its savepoint and leaves the transaction usable.
    const other = await document('kept');
    await tag(other, stays);
    await orm.label.updateOne(goes, { parentId: stays } as never);
    await orm.transaction(async tx => {
      await expect(tx.label.mergeInto({ from: stays, into: goes })).rejects.toThrow(MergeError);
      await tx.document.updateOne(other, { title: 'still kept' } as never);
    });
    expect((await orm.documentLabel.findMany({ documentId: { eq: other }, labelId: { eq: stays } } as never)).rows.length).toBe(1);
    expect((await orm.document.getOne(other)) as { title: string }).toMatchObject({ title: 'still kept' });
  });

  test("a @manyToMany's join table has its pairs repointed, and one that would repeat deleted, on SQLite", async () => {
    const red = await label('red');
    const crimson = await label('crimson');
    const board = async (title: string, ...labels: string[]): Promise<void> => {
      await orm.board.createOne({ title } as never);
      for (const name of labels) {
        await db.prepare(`INSERT INTO board_label (board_id, label_id) SELECT b.id, l.id FROM board b, label l WHERE b.title = ?1 AND l.name = ?2`).bind(title, name).run();
      }
    };
    await board('both', 'red', 'crimson');
    await board('only', 'crimson');
    expect(await orm.label.mergeInto({ from: crimson, into: red })).toEqual({ repointed: { 'Board.labels': 1 }, deleted: { 'Board.labels': 1 } });
    const carried = `SELECT count(*) AS n FROM board_label p JOIN board b ON b.id = p.board_id JOIN label l ON l.id = p.label_id WHERE b.title = ?1 AND l.name = ?2`;
    expect(await count(carried, ['both', 'red'])).toBe(1);
    expect(await count(carried, ['only', 'red'])).toBe(1);
    expect(await count(`SELECT count(*) AS n FROM board_label p JOIN label l ON l.id = p.label_id WHERE l.name = 'crimson'`)).toBe(0);
  });

  test('two relations of one table each find their collisions, on SQLite', async () => {
    const from = await label('pair-from');
    const into = await label('pair-into');
    const other = await label('pair-other');
    const more = await label('pair-more');
    const pair = (firstId: string, secondId: string) => orm.labelPair.createOne({ firstId, secondId } as never);
    await pair(from, other);
    await pair(into, other);
    await pair(other, from);
    await pair(more, from);
    expect(await orm.label.mergeInto({ from, into })).toEqual({ repointed: { LabelPair: 2 }, deleted: { LabelPair: 1 } });
    expect((await orm.labelPair.findMany({ firstId: { eq: into }, secondId: { eq: other } } as never)).rows.length).toBe(1);
    expect((await orm.labelPair.findMany({ secondId: { eq: into } } as never)).rows.length).toBe(2);
  });

  test('a merge that stamps a row deleted needs an acting user before it writes, and one that stamps none does not, on SQLite', async () => {
    const keep = await label('keep');
    const drop = await label('drop');
    const doc = await document('unsigned');
    await tag(doc, drop);
    const nobody = createOrm(db);
    await expect(nobody.label.mergeInto({ from: drop, into: keep })).rejects.toThrow(NoUserError);
    expect((await orm.documentLabel.findMany({ documentId: { eq: doc }, labelId: { eq: drop } } as never)).rows.length).toBe(1);
    const one = await customer('One');
    const two = await customer('Two');
    await orm.purchase.createOne({ customerId: two, total: 5 } as never);
    expect(await nobody.customer.mergeInto({ from: two, into: one })).toEqual({ repointed: { Purchase: 1 }, deleted: {} });
  });

  test('two merges of one pair at once: one folds, and the other finds its row gone, on SQLite', async () => {
    for (let round = 0; round < 5; round++) {
      const left = await label(`left-${round}`);
      const right = await label(`right-${round}`);
      const doc = await document(`raced-${round}`);
      await tag(doc, left);
      const outcomes = await Promise.allSettled([orm.label.mergeInto({ from: left, into: right }), orm.label.mergeInto({ from: right, into: left })]);
      expect(outcomes.filter(outcome => outcome.status === 'fulfilled').length).toBe(1);
      const lost = outcomes.find(outcome => outcome.status === 'rejected') as PromiseRejectedResult;
      expect(lost.reason).toBeInstanceOf(NotFoundError);
      const live = (await orm.label.findMany({ id: { in: [left, right] } } as never)).rows as { id: string }[];
      expect(live.length).toBe(1);
      expect((await orm.documentLabel.findMany({ documentId: { eq: doc }, labelId: { eq: live[0]!.id } } as never)).rows.length).toBe(1);
    }
  });

  test('on D1 (no interactive transactions) mergeInto is refused before writing anything', async () => {
    const a = await label('d1-a');
    const b = await label('d1-b');
    const d1: SqlDatabase = {
      prepare: sql => db.prepare(sql),
      batch: stmts => db.batch(stmts),
      exec: sql => db.exec(sql),
    };
    const d1Orm = createOrm(d1, alice);
    await expect(d1Orm.label.mergeInto({ from: a, into: b })).rejects.toThrow(/D1 runs no interactive transaction/);
    expect((await orm.label.getOne(a)) as { name: string }).toMatchObject({ name: 'd1-a' });
  });
});
