// fixture-checks-db's repositories when the database refuses a row that
// breaks a @check of its table: the error names the check as the validators
// of the same values do, with its sentence and its fields.
// TestCheckViolationEndToEnd runs the cases on Postgres, and
// TestCheckViolationEndToEndOnSQLite on a file. The Go ORM's
// TestCheckViolationOnPostgres and TestCheckViolationOnSQLite hold
// CheckViolation to the same.
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import type { FixtureChecksDbOrm } from './orm';
import { available, featureDatabase, onSQLite, ormEntry, sqliteText, type FeatureDatabase } from './dialect';

/** What call threw, by the members a route reads. */
async function thrown(call: Promise<unknown>): Promise<Record<string, unknown>> {
  try {
    await call;
  } catch (error) {
    const { name, message, code, table, check, fields, cause } = error as Error & Record<string, unknown>;
    return { name, message, code, table, check, fields, cause };
  }
  throw new Error('nothing was refused');
}

describe.skipIf(!available)('a row that breaks a @check', () => {
  let db: FeatureDatabase;
  let orm: FixtureChecksDbOrm;
  let ada: string;
  let ben: string;
  // Before 2026, so the check proof says nothing of a grant.
  const createdFor = '2025-06-01T09:00:00.000Z';
  const second = {
    name: 'CheckViolationError',
    message: 'Nobody approves their own access.',
    code: '23514',
    table: 'Grant',
    check: 'second_person',
    fields: ['approverId'],
  };

  beforeAll(async () => {
    db = await featureDatabase('ts_orm_checks');
    orm = (await ormEntry<FixtureChecksDbOrm>()).createOrm(db.source);
    ada = String((await orm.member.createOne({ email: 'ada@example.com' } as never)).id);
    ben = String((await orm.member.createOne({ email: 'ben@example.com' } as never)).id);
  });

  afterAll(async () => {
    await db?.drop();
  });

  const grant = (approverId: string) => ({ scope: 'workspace', requesterId: ada, approverId, createdFor }) as never;

  test('a create that breaks a check names it', async () => {
    const refused = await thrown(orm.grant.createOne(grant(ada)));
    expect(refused).toMatchObject(second);
    expect(refused.cause).toBeInstanceOf(Error);
  });

  test('an update of one field of three is judged by the database', async () => {
    const held = await orm.grant.createOne(grant(ben));
    const refused = await thrown(orm.grant.updateOne(held.id, { closeReason: 'Done.' } as never));
    expect(refused).toMatchObject({ check: 'closing', fields: ['closeReason', 'closedAt', 'closedByEmail'], message: 'Say why, when and who when you close it.' });
  });

  test('a raw statement and a transaction name it too', async () => {
    const held = await orm.grant.createOne(grant(ben));
    const text = 'UPDATE "grant" SET approver_id = requester_id WHERE scope = $1';
    expect(await thrown(orm.query(onSQLite ? sqliteText(text) : text, ['workspace']))).toMatchObject(second);
    expect(await thrown(orm.transaction(tx => tx.grant.updateOne(held.id, { approverId: ada } as never)))).toMatchObject(second);
    expect((await orm.grant.getOne(held.id))?.approverId as unknown).toBe(ben);
  });

  test('a delete that empties the link of another row names the check of that row', async () => {
    const eve = String((await orm.member.createOne({ email: 'eve@example.com' } as never)).id);
    await orm.grant.createOne({ scope: 'personal', requesterId: ada, memberId: eve, createdFor } as never);
    expect(await thrown(orm.member.deleteOne(eve as never))).toMatchObject({ table: 'Grant', check: 'personal', message: 'Choose whose access it is.' });
  });

  test('any other refusal stays the error it is', async () => {
    const refused = await thrown(orm.member.createOne({ id: ada, email: 'ada@example.com' } as never));
    expect(refused.name).not.toBe('CheckViolationError');
  });
});
