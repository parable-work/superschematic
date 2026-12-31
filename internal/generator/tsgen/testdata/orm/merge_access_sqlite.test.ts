// fixture-merge-access-db's tables under per-record access on SQLite (D147,
// D156, D182, #611): TestMergeAccessOnSQLite generates the package with
// ./orm/sqlite, applies sqlite/create.sql to a file opened with openSqlite,
// and holds every per-record access and Aliased merge rule to SQLite.
import { Database } from 'bun:sqlite';
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { MergeError, NotFoundError } from '@superschematic/http-runtime/d1';
import { openSqlite, type SqliteDatabase } from '@superschematic/http-runtime/sqlite';
import { createOrm } from './orm-sqlite';
import type { FixtureMergeAccessDbOrm } from './orm';
import { alice, bob } from './harness';

const party = '3cKSm7Pv2EM8Wl4z4XvMh1';

const BASE62 = '0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz';

function uuidText(key: string): string {
  if (key.includes('-')) return key;
  let n = 0n;
  for (const c of key) n = n * 62n + BigInt(BASE62.indexOf(c));
  const hex = n.toString(16).padStart(32, '0');
  return `${hex.slice(0, 8)}-${hex.slice(8, 12)}-${hex.slice(12, 16)}-${hex.slice(16, 20)}-${hex.slice(20)}`;
}

function grant(targetType: string, targetId: string, reaches: Record<string, readonly string[]> = {}) {
  return { id: crypto.randomUUID(), targetType, targetId, reaches };
}

describe('SQLite (openSqlite)', () => {
  let dir: string;
  let db: SqliteDatabase;
  let system: FixtureMergeAccessDbOrm;
  let asAlice: FixtureMergeAccessDbOrm;
  let asBob: FixtureMergeAccessDbOrm;
  const asParty = (...grants: ReturnType<typeof grant>[]) => system.as({ subject: party, kind: 'party', grants });

  beforeAll(() => {
    dir = mkdtempSync(join(tmpdir(), 'ts-orm-merge-access-sqlite-'));
    const file = join(dir, 'merge_access.db');
    const ddl = new Database(file, { create: true });
    ddl.exec(readFileSync(new URL('./create.sqlite.sql', import.meta.url), 'utf8'));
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

  const count = async (text: string, key: string) => {
    const row = await db.prepare(text).bind(uuidText(key)).first<{ n: number }>();
    return Number(row?.n ?? 0);
  };
  const notes = (label: string) => count('SELECT count(*) AS n FROM label_note WHERE label_id = ?1', label);
  const pairs = (label: string) => count('SELECT count(*) AS n FROM board_label WHERE label_id = ?1', label);
  const held = async (label: string) => (await count('SELECT count(*) AS n FROM label WHERE id = ?1', label)) === 1;
  const label = async (name: string, owner: string, audience: string) => (await system.label.createOne({ name, owner, audience } as never)).id as string;
  const note = async (on: string, author: string, audience: string) =>
    (await system.labelNote.createOne({ labelId: on, author, text: 'a note', audience } as never)).id as string;
  const board = async (owner: string, ...labels: string[]) => {
    const key = (await system.board.createOne({ owner, audience: 'private' } as never)).id as string;
    for (const on of labels) await db.prepare('INSERT INTO board_label (board_id, label_id) VALUES (?1, ?2)').bind(uuidText(key), uuidText(on)).run();
    return key;
  };
  const beyond = async (as: FixtureMergeAccessDbOrm, from: string, into: string, table: string, hidden: string) => {
    let refused: unknown;
    try {
      await as.label.mergeInto({ from: from as never, into: into as never });
    } catch (error) {
      refused = error;
    }
    expect(refused).toBeInstanceOf(MergeError);
    expect((refused as MergeError).code).toBe('out_of_reach');
    expect((refused as MergeError).message).toContain(table);
    expect((refused as MergeError).message).not.toContain(hidden);
    expect((refused as MergeError).message).not.toContain(uuidText(hidden));
  };

  test('a user who may not write one of the two labels merges neither into the other, and writes nothing', async () => {
    const mine = await label('bug', alice, 'private');
    const theirs = await label('defect', bob, 'private');
    await note(theirs, bob, 'private');
    await expect(asAlice.label.mergeInto({ from: theirs as never, into: mine as never })).rejects.toBeInstanceOf(NotFoundError);
    await expect(asAlice.label.mergeInto({ from: mine as never, into: theirs as never })).rejects.toBeInstanceOf(NotFoundError);
    expect([await held(mine), await held(theirs), await notes(theirs), await notes(mine)]).toEqual([true, true, 1, 0]);
  });

  test('a user who may write both labels, and every row that references the one merged away, merges one into the other', async () => {
    const stays = await label('crash', alice, 'private');
    const goes = await label('fault', alice, 'private');
    await note(goes, alice, 'private');
    await note(goes, bob, 'everyone');
    await board(alice, goes);
    const merged = await asAlice.label.mergeInto({ from: goes as never, into: stays as never });
    expect(merged.repointed).toEqual({ 'Board.labels': 1, LabelNote: 2 });
    expect([await held(goes), await notes(stays), await pairs(stays)]).toEqual([false, 2, 1]);
  });

  test('a user who may not write a note on the label merged away merges neither, naming the notes, and writes nothing', async () => {
    const stays = await label('hang', alice, 'private');
    const goes = await label('freeze', alice, 'private');
    await note(goes, alice, 'private');
    const hidden = await note(goes, bob, 'private');
    await board(alice, goes);
    await beyond(asAlice, goes, stays, 'LabelNote', hidden);
    expect([await held(goes), await held(stays), await notes(goes), await notes(stays), await pairs(goes)]).toEqual([true, true, 2, 0, 1]);
  });

  test('a user who may not write a board that holds the label merged away merges neither, naming the boards, and writes nothing', async () => {
    const stays = await label('leak', alice, 'private');
    const goes = await label('drip', alice, 'private');
    await note(goes, alice, 'private');
    const hidden = await board(bob, goes);
    await beyond(asAlice, goes, stays, 'Board', hidden);
    expect([await held(goes), await notes(goes), await pairs(goes), await pairs(stays)]).toEqual([true, 1, 1, 0]);
  });

  test('a merge outside any operation repoints the rows no caller is held to', async () => {
    const stays = await label('slow', alice, 'private');
    const goes = await label('laggy', alice, 'private');
    await note(goes, bob, 'private');
    await board(bob, goes);
    const merged = await system.label.mergeInto({ from: goes as never, into: stays as never });
    expect(merged.repointed).toEqual({ 'Board.labels': 1, LabelNote: 1 });
    expect([await held(goes), await notes(stays), await pairs(stays)]).toEqual([false, 1, 1]);
  });

  const pin = async (on: string, author: string, place: string) =>
    (await system.labelPin.createOne({ labelId: on, author, place, audience: 'private' } as never)).id as string;
  /** A pin of bob's that was taken off the label. */
  const takenOff = async (on: string, place: string) => {
    const key = await pin(on, bob, place);
    await asBob.labelPin.deleteOne(key as never);
    return key;
  };
  /** The pins on a label, and those that were taken off it. */
  const pins = async (on: string) => [
    await count('SELECT count(*) AS n FROM label_pin WHERE deleted_at IS NULL AND label_id = ?1', on),
    await count('SELECT count(*) AS n FROM label_pin WHERE deleted_at IS NOT NULL AND label_id = ?1', on),
  ];

  test('a user who may not write a pin that was taken off the label that stays merges neither, naming the pins, and writes nothing', async () => {
    const stays = await label('stuck', alice, 'private');
    const goes = await label('jammed', alice, 'private');
    const hidden = await takenOff(stays, 'shelf');
    await pin(goes, alice, 'shelf');
    await beyond(asAlice, goes, stays, 'LabelPin', hidden);
    expect([await held(goes), await pins(goes), await pins(stays)]).toEqual([true, [1, 0], [0, 1]]);
    // Outside any operation the merge removes it for the pin that moves.
    const merged = await system.label.mergeInto({ from: goes as never, into: stays as never });
    expect([merged.repointed, merged.deleted, await pins(stays)]).toEqual([{ LabelPin: 1 }, { LabelPin: 1 }, [1, 0]]);
  });

  test('a pin that was taken off the label that stays asks nothing of the caller when no pin meets it', async () => {
    const stays = await label('loud', alice, 'private');
    const goes = await label('noisy', alice, 'private');
    await takenOff(stays, 'wall');
    await pin(goes, alice, 'shelf');
    const merged = await asAlice.label.mergeInto({ from: goes as never, into: stays as never });
    expect([merged.repointed, merged.deleted, await pins(stays)]).toEqual([{ LabelPin: 1 }, {}, [1, 1]]);
  });

  test('a party merges two labels only when its grants reach the notes on the one merged away', async () => {
    const stays = await label('tidy', alice, 'everyone');
    const goes = await label('neat', alice, 'everyone');
    const hidden = await note(goes, alice, 'everyone');
    await beyond(asParty(grant('Label', stays), grant('Label', goes)), goes, stays, 'LabelNote', hidden);
    expect([await held(goes), await notes(goes)]).toEqual([true, 1]);
    const notesOf = { LabelNote: ['label'] };
    const merged = await asParty(grant('Label', stays, notesOf), grant('Label', goes, notesOf)).label.mergeInto({ from: goes as never, into: stays as never });
    expect(merged.repointed).toEqual({ LabelNote: 1 });
    expect([await held(goes), await notes(stays)]).toEqual([false, 1]);
  });

  const brand = async (name: string, owner: string, audience: string) => (await system.brand.createOne({ name, owner, audience } as never)).id as string;
  const resolve = async (as: FixtureMergeAccessDbOrm, name: string) => ((await as.brand.name.resolve({ name })) as { row: { key: string; alias: boolean } | null }).row;

  test('resolve answers a caller nothing of a brand it may not read', async () => {
    const acme = await brand('Acme', alice, 'private');
    const globex = await brand('Globex', bob, 'everyone');
    expect(await resolve(asBob, 'acme')).toBeNull();
    expect(await resolve(asParty(grant('Brand', globex)), 'ACME')).toBeNull();
    expect((await resolve(asAlice, 'acme'))?.key).toBe(acme);
    expect((await resolve(system, 'acme'))?.key).toBe(acme);
    expect((await resolve(asBob, 'globex'))?.key).toBe(globex);
    expect(await resolve(asBob, 'nobody')).toBeNull();
  });

  test('a name another brand holds is refused naming nothing of that brand', async () => {
    const initech = await brand('Initech', alice, 'private');
    const hooli = await brand('Hooli', bob, 'private');
    for (const run of [asBob.brand.createOne({ name: 'INITECH', owner: bob, audience: 'private' } as never), asBob.brand.name.rename(hooli as never, { name: 'initech' })]) {
      let refused: any;
      try {
        await run;
      } catch (error) {
        refused = error;
      }
      const refusal = refused?.refusal ?? refused;
      expect(refusal?.details?.vetoCode).toBe('name_taken');
      expect(Object.keys(refusal.details.vetoDetails).sort()).toEqual(['name', 'normalized']);
      const text = `${refused.message} ${refusal.message} ${JSON.stringify(refusal.details)}`;
      expect(text).not.toContain(initech);
      expect(text).not.toContain(uuidText(initech));
    }
  });

  test('a user who may write both brands merges one into the other, its aliases and names with it', async () => {
    const stays = await brand('Pied Piper', alice, 'private');
    const goes = await brand('Piper Net', alice, 'private');
    await asAlice.brand.mergeInto({ from: goes as never, into: stays as never });
    const found = await resolve(asAlice, 'piper net');
    expect([found?.key, found?.alias]).toEqual([stays, true]);
    expect(await resolve(asBob, 'piper net')).toBeNull();
  });
});
