// fixture-links-db end to end: plain IDs that a foreign key holds
// (ForeignKey), one of them by a value, and pairs of fields that hold the same
// value on both rows (within). TestLinksEndToEnd generates the package,
// type-checks it, applies the generated create.sql in a schema of its own on
// Postgres and runs these cases; TestLinksEndToEndOnSQLite runs the same on a
// file the package's sqlite/create.sql made.
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import type { FixtureLinksDbOrm } from './orm';
import { alice, bob } from './harness';
import { available, featureDatabase, onSQLite, ormEntry, type FeatureDatabase } from './dialect';

let db: FeatureDatabase;
let orm: FixtureLinksDbOrm;

beforeAll(async () => {
  if (!available) return;
  db = await featureDatabase('ts_links');
  orm = (await ormEntry<FixtureLinksDbOrm>()).createOrm(db.source, alice);
  await orm.member.createOne({ id: alice, name: 'Ada', email: 'ada@example.com' });
  await orm.member.createOne({ id: bob, name: 'Bob', email: 'bob@example.com' });
});

afterAll(async () => {
  await db?.drop();
});

const nobody = '4rrrrrrrrrrrrrrrrrrrrr';
let slots = 0;

/** An album of alice's with a photo in it. */
async function album(): Promise<{ album: string; photo: string }> {
  const { id } = await orm.album.createOne({ title: 'Trip' });
  return { album: id, photo: await photo(id) };
}

async function photo(albumId: string, originalId?: string): Promise<string> {
  return (await orm.photo.createOne({ albumId, slot: `slot ${(slots += 1)}`, ...(originalId ? { originalId } : {}) })).id;
}

async function comment(albumId: string, photoId: string, more: Record<string, unknown> = {}): Promise<string> {
  return (await orm.comment.createOne({ albumId, photoId, text: 'fine', author: alice, ...more })).id;
}

/** Whether a call fails because a foreign key refuses it. */
async function refused(call: Promise<unknown>): Promise<boolean> {
  try {
    await call;
  } catch (error) {
    return /foreign key/iu.test((error as Error).message);
  }
  return false;
}

/** The code of the merge's refusal, or what else came of it. */
async function refusal(call: Promise<unknown>): Promise<unknown> {
  try {
    return await call;
  } catch (error) {
    return (error as { code?: string }).code;
  }
}

describe.skipIf(!available)('links by a plain ID, by a value and with pairs', () => {
  test('a write that names nothing is refused, whether it names a key or a value', async () => {
    const at = await album();
    expect(await refused(comment(at.album, at.photo, { author: nobody }))).toBe(true);
    expect(await refused(comment(at.album, at.photo, { reviewer: 'nobody@example.com' }))).toBe(true);
    expect(await refused(comment(at.album, at.photo, { replyTo: nobody }))).toBe(true);
    expect(await refused(orm.frame.createOne({ wall: 'north', place: '1', photo: nobody }))).toBe(true);
  });

  test('a pair holds the same value on both rows, whichever side a write changes', async () => {
    const [trip, party] = [await album(), await album()];
    const first = await comment(trip.album, trip.photo);
    const answer = await comment(trip.album, trip.photo, { replyTo: first });
    expect(await refused(comment(party.album, trip.photo))).toBe(true);
    expect(await refused(comment(party.album, party.photo, { replyTo: first }))).toBe(true);
    expect(await refused(orm.comment.updateOne(answer, { albumId: party.album }))).toBe(true);
    expect(await refused(orm.comment.updateOne(answer, { photoId: party.photo }))).toBe(true);
    expect(await refused(orm.photo.updateOne(trip.photo, { albumId: party.album }))).toBe(true);
    const loose = await photo(trip.album);
    expect((await orm.photo.updateOne(loose, { albumId: party.album })).albumId).toBe(party.album);
    await orm.frame.createOne({ wall: 'west', place: '1', photo: trip.photo });
    expect(await refused(orm.label.createOne({ wall: 'east', place: '1', text: 'Pier' }))).toBe(true);
    expect((await orm.label.createOne({ wall: 'west', place: '1', text: 'Pier' })).place).toBe('1');
  });

  test('a plain ID is filtered and sorted as any other field is', async () => {
    const at = await album();
    const mine = await comment(at.album, at.photo);
    const theirs = await comment(at.album, at.photo, { author: bob });
    const { rows } = await orm.comment.findMany({ albumId: { eq: at.album }, author: { eq: bob } });
    expect(rows.map(row => row.id)).toEqual([theirs]);
    const page = await orm.comment.findPage({ albumId: { eq: at.album } }, { orderBy: 'author', limit: 5 } as never);
    expect(page.rows.map(row => row.id).sort()).toEqual([mine, theirs].sort());
  });

  test('a merge that would part a pair is refused before it writes', async () => {
    const [trip, party] = [await album(), await album()];
    const id = await comment(trip.album, trip.photo);
    expect(await refusal(orm.photo.mergeInto({ from: trip.photo, into: party.photo }))).toBe('parted');
    expect((await orm.comment.getOne(id)).photoId).toBe(trip.photo);
    const crop = await photo(trip.album, trip.photo);
    const stays = await photo(trip.album);
    expect(await orm.photo.mergeInto({ from: trip.photo, into: stays })).toEqual({ repointed: { Comment: 1, Photo: 1 }, deleted: {} });
    expect((await orm.comment.getOne(id)).photoId).toBe(stays);
    expect((await orm.photo.getOne(crop)).originalId).toBe(stays);
  });

  test('both sides of a pair move with a merge, and the constraints hold what comes after it', async () => {
    const [trip, party] = [await album(), await album()];
    const first = await comment(trip.album, trip.photo);
    const answer = await comment(trip.album, trip.photo, { replyTo: first });
    // Postgres refuses the statement that names nothing, and SQLite the commit.
    let passed = false;
    const whole = orm.transaction(async tx => {
      await tx.album.mergeInto({ from: trip.album, into: party.album });
      await tx.comment.updateOne(answer, { photoId: nobody });
      passed = true;
    });
    expect(await refused(whole)).toBe(true);
    expect(passed).toBe(onSQLite);
    expect((await orm.comment.getOne(answer)).albumId).toBe(trip.album);
    await orm.album.mergeInto({ from: trip.album, into: party.album });
    const row = await orm.comment.getOne(answer);
    expect([row.albumId, row.photoId, row.replyTo]).toEqual([party.album, trip.photo, first]);
  });

  test('a link by a value moves to the value of the row that stays, and is refused when it has none', async () => {
    const at = await album();
    const [cyd, dee] = [await orm.member.createOne({ name: 'Cyd', email: 'cyd@example.com' }), await orm.member.createOne({ name: 'Dee' })];
    const id = await comment(at.album, at.photo, { author: cyd.id, reviewer: 'cyd@example.com' });
    expect(await refusal(orm.member.mergeInto({ from: cyd.id, into: dee.id }))).toBe('parted');
    await orm.member.mergeInto({ from: cyd.id, into: bob });
    const row = await orm.comment.getOne(id);
    expect([row.author, row.reviewer]).toEqual([bob, 'bob@example.com']);
  });

  test('a delete does what onDelete says, and SET NULL leaves the pair', async () => {
    const at = await album();
    const eve = await orm.member.createOne({ name: 'Eve', email: 'eve@example.com' });
    const fay = await orm.member.createOne({ name: 'Fay', invitedBy: eve.id });
    const first = await comment(at.album, at.photo);
    const answer = await comment(at.album, at.photo, { replyTo: first, reviewer: 'eve@example.com' });
    const theirs = await comment(at.album, at.photo, { author: eve.id });
    await orm.comment.deleteOne(first);
    await orm.member.deleteOne(eve.id);
    const row = await orm.comment.getOne(answer);
    expect([row.albumId, row.photoId, row.replyTo, row.reviewer]).toEqual([at.album, at.photo, null, null]);
    expect((await orm.member.getOne(fay.id)).invitedBy).toBeNull();
    await expect(orm.comment.getOne(theirs)).rejects.toThrow('not found');
    await orm.frame.createOne({ wall: 'south', place: '1', photo: at.photo });
    expect(await refused(orm.member.deleteOne(alice))).toBe(true);
    expect(await refused(orm.photo.deleteOne(at.photo))).toBe(true);
  });
});
