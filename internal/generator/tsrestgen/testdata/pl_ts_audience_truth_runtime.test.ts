/*
Who may do what with a row of a table with public rows, share links, both
or neither (#1360), run by TestPlTsAudienceTruthTable with API_DIR set to
the materialized package of fixture-audience-levels-api over
fixture-audience-levels-db with the options PUBLIC and LINKS turn on,
CREATE_SQL its create.sql, and the database as
audience_levels_runtime.test.ts takes it.

may is the reference: what the rows' audiences say in the words of the
contract, worked out with no resolved column, as
internal/sqlmigrate/pl_build_audience_test.go works it out for the
triggers. Here the repositories' own reads and writes are held to it.
*/
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import pg from 'pg';
import { audienceConditions, uuidToDb, type AudienceDefinition } from '@superschematic/http-runtime/postgres';
import { accessCallerOf, withCaller, type Principal } from '@superschematic/http-runtime/hono';
import { createOrm } from '@schemas/fixture-audience-levels-db-types/orm';

const { API_DIR, CREATE_SQL: createSQL, SQLITE_FILE: sqliteFile, SUPERSCHEMATIC_RULES_TEST_DATABASE_URL: dsn } = process.env;
const dialect = process.env.ORM_DIALECT ?? 'postgres';
const isPublic = process.env.PUBLIC === '1';
const links = process.env.LINKS === '1';
const members = isPublic || links;
if (!API_DIR || !createSQL || (dialect === 'sqlite' ? !sqliteFile : !dsn)) throw new Error('API_DIR, CREATE_SQL and a database are required');

const LEVELS = ['read', 'comment', 'edit'] as const;
const id = (kind: string, n: number) => `${kind}0000000-0000-4000-8000-${String(n).padStart(12, '0')}`;

interface Row {
  readonly table: 'folder' | 'document';
  readonly id: string;
  readonly parent?: string;
  readonly audience: string;
  readonly everyone: string;
  readonly owner: string;
  readonly lists: readonly (readonly string[])[];
}

const rows = new Map<string, Row>();
function add(table: Row['table'], parent: string | undefined, audience: string, everyone: string): string {
  const n = rows.size + 1;
  const row: Row = { table, id: id('1', n), ...(parent ? { parent } : {}), audience, everyone, owner: id('2', n), lists: LEVELS.map((_, i) => [id(String(3 + i), n)]) };
  rows.set(row.id, row);
  return row.id;
}
{
  const values = ['everyone', 'private', 'named', 'inherit', ...(isPublic ? ['public'] : [])];
  const tops = values.flatMap(audience => LEVELS.map(everyone => add('folder', undefined, audience, everyone)));
  for (const top of tops) {
    for (const audience of values) {
      add('document', top, audience, 'comment');
      const below = add('folder', top, audience, 'edit');
      if (audience === 'inherit') add('document', add('folder', below, 'inherit', 'read'), 'inherit', 'read');
    }
  }
}

/** A caller, the ids an audience may admit it by, and what it is: one of the members everyone means, nobody, or somebody of outside. */
interface Who {
  readonly kind: string;
  readonly principal: Principal | null;
  readonly ids: readonly string[];
  readonly is: 'member' | 'nobody' | 'guest' | 'link';
}
const STRANGER = id('a', 1);
const GUEST = id('a', 2);
const LINK = id('a', 3);
const RUN = id('a', 4);
const user = (subject: string, more: Partial<Principal> = {}): Principal => ({ subject, kind: 'user', permissions: [], ...more });

const everybody: Who[] = [
  { kind: 'a signed-in stranger', principal: user(STRANGER), ids: [STRANGER], is: 'member' },
  { kind: 'a signed-in caller whose id is no UUID', principal: user('auth0|7'), ids: [], is: 'member' },
  { kind: 'a guest', principal: user(GUEST, { guest: true }), ids: [GUEST], is: 'guest' },
  { kind: 'a guest whose id is no UUID', principal: user('auth0|8', { guest: true }), ids: [], is: 'guest' },
  { kind: 'a link alone', principal: { subject: LINK, kind: 'link', links: [LINK], permissions: [] }, ids: [LINK], is: 'link' },
  { kind: "a member's agent run", principal: { subject: RUN, kind: 'agent', actingFor: { kind: 'user', subject: STRANGER }, permissions: [] }, ids: [RUN, STRANGER], is: 'member' },
  { kind: "a guest's agent run", principal: { subject: RUN, kind: 'agent', actingFor: { kind: 'user', subject: GUEST }, guest: true, permissions: [] }, ids: [RUN, GUEST], is: 'guest' },
  { kind: 'nobody', principal: null, ids: [], is: 'nobody' },
];

/** The callers row names: its owner, and each it lists, as a member, a guest, a guest's team, a guest's agent run and a link beside a caller and alone. */
function named(row: Row): Who[] {
  const out: Who[] = [
    { kind: 'its owner', principal: user(row.owner), ids: [row.owner], is: 'member' },
    { kind: 'its owner, a guest', principal: user(row.owner, { guest: true }), ids: [row.owner], is: 'guest' },
  ];
  for (const [i, list] of row.lists.entries()) {
    const listed = list[0]!;
    const at = LEVELS[i];
    out.push(
      { kind: `whom it lists at ${at}`, principal: user(listed), ids: [listed], is: 'member' },
      { kind: `a guest it lists at ${at}`, principal: user(listed, { guest: true }), ids: [listed], is: 'guest' },
      { kind: `a guest whose team it lists at ${at}`, principal: user(GUEST, { guest: true, teams: [listed] }), ids: [GUEST, listed], is: 'guest' },
      { kind: `the agent run of a guest it lists at ${at}`, principal: { subject: RUN, kind: 'agent', actingFor: { kind: 'user', subject: listed }, guest: true, permissions: [] }, ids: [RUN, listed], is: 'guest' },
      { kind: `a stranger with a link it lists at ${at}`, principal: user(STRANGER, { links: [listed] }), ids: [STRANGER, listed], is: 'member' },
      { kind: `a guest with a link it lists at ${at}`, principal: user(GUEST, { guest: true, links: [listed] }), ids: [GUEST, listed], is: 'guest' },
      { kind: `a link alone it lists at ${at}`, principal: { subject: listed, kind: 'link', links: [listed], permissions: [] }, ids: [listed], is: 'link' }
    );
  }
  return out;
}

/** Whether a row of a table with neither public rows nor links is everyone's at a level: it keeps no list then. */
function everyones(row: Row | undefined, level: number): boolean {
  if (!row) return false;
  if (row.audience === 'everyone') return level <= LEVELS.indexOf(row.everyone as never);
  return row.audience === 'inherit' && everyones(rows.get(row.parent ?? ''), level);
}

/** What the contract says who may do with row. */
function may(who: Who, row: Row, level: number): boolean {
  // No link opens a row of a table that takes none, whomever it lists.
  if (who.is === 'link' && !links) return false;
  // A later level asks read too, and there a null is for no guest.
  if (!members && level > 0 && !may(who, row, 0)) return false;
  if (!members && everyones(row, level)) return who.is === 'member' || who.is === 'nobody';
  const owns = who.ids.includes(row.owner);
  const listed = row.lists.slice(level).some(list => list.some(each => who.ids.includes(each)));
  const open = level <= LEVELS.indexOf(row.everyone as never) && who.is === 'member';
  switch (row.audience) {
    case 'public':
      return level === 0 || open || owns || listed;
    case 'everyone':
      return open || owns || listed;
    case 'private':
      return owns;
    case 'named':
      return owns || listed;
  }
  const parent = rows.get(row.parent ?? '');
  if (!parent) return owns || (links && listed);
  return may(who, parent, level) || (links && listed);
}

const schema = `pl_ts_truth_${process.hrtime.bigint()}`;
let admin: pg.Client | undefined;
let pool: pg.Pool | undefined;
let sqlite: { close(): void } | undefined;
let orm: any;

const literal = (value: string | undefined) => (value === undefined ? 'NULL' : `'${value}'`);
const list = (ids: readonly string[]) => (dialect === 'sqlite' ? `'${JSON.stringify(ids)}'` : `'{${ids.join(',')}}'`);

beforeAll(async () => {
  const insert = [...rows.values()]
    .map(
      row =>
        `INSERT INTO ${row.table} (id, ${row.table === 'folder' ? 'name, parent_id' : 'title, folder_id'}, audience, audience_everyone, audience_named, audience_comment, audience_edit, created_by) VALUES ('${row.id}', 'a', ${literal(row.parent)}, '${row.audience}', '${row.everyone}', ${row.lists.map(list).join(', ')}, '${row.owner}');`
    )
    .join('\n');
  if (dialect === 'sqlite') {
    const { Database } = await import('bun:sqlite');
    const raw = new Database(sqliteFile!, { create: true });
    raw.exec(readFileSync(createSQL!, 'utf8'));
    raw.exec(insert);
    raw.close();
    const { openSqlite } = await import('@superschematic/http-runtime/sqlite');
    const db = openSqlite(sqliteFile!);
    sqlite = db;
    orm = (await import('@schemas/fixture-audience-levels-db-types/orm/sqlite')).createOrm(db);
  } else {
    admin = new pg.Client({ connectionString: dsn });
    await admin.connect();
    await admin.query(`CREATE SCHEMA ${schema}`);
    pool = new pg.Pool({ connectionString: dsn, options: `-c search_path=${schema},public`, max: 4 });
    await pool.query(readFileSync(createSQL!, 'utf8'));
    await pool.query(insert);
    orm = createOrm(pool);
  }
});

afterAll(async () => {
  sqlite?.close();
  await pool?.end();
  await admin?.query(`DROP SCHEMA IF EXISTS ${schema} CASCADE`);
  await admin?.end();
});

/** The callers of every row, each once. */
const callers = [...everybody, ...[...rows.values()].flatMap(named)];
/** run as the caller who is, as a route runs its handler: an id that is no UUID acts so and no other way. */
const as = <T>(who: Who, run: () => Promise<T>): Promise<T> => withCaller(who.principal, run);
const describeRow = (row: Row) => `${row.table} ${row.id} (${row.audience}, everyone ${row.everyone}, in ${row.parent ?? 'none'})`;

describe(`public=${isPublic} links=${links} on ${dialect}`, () => {
  test('a list and its count hold the rows a caller may read, and no other', async () => {
    const wrong: string[] = [];
    for (const who of callers) {
      for (const table of ['folder', 'document'] as const) {
        const { rows: found, total } = await as(who, () => orm[table].findMany({}, { limit: 10_000, count: true }));
        const got = new Set<string>(found.map((row: any) => uuidToDb(row.id)));
        const want = [...rows.values()].filter(row => row.table === table && may(who, row, 0));
        if (Number(total) !== want.length) wrong.push(`${who.kind}: ${total} ${table}s counted, want ${want.length}`);
        for (const row of want) if (!got.has(row.id)) wrong.push(`${who.kind} does not see the ${describeRow(row)}`);
        for (const key of got) if (!want.some(row => row.id === key)) wrong.push(`${who.kind} sees the ${describeRow(rows.get(key)!)}`);
      }
    }
    expect(wrong.slice(0, 10)).toEqual([]);
    expect(callers.length).toBeGreaterThan(1000);
  });

  test('the condition of each level admits whom the level is for', async () => {
    const wrong: string[] = [];
    for (const who of callers) {
      for (const table of ['folder', 'document'] as const) {
        const audience = orm[table].def.audience as AudienceDefinition;
        for (const [level, name] of LEVELS.entries()) {
          const args: unknown[] = [];
          const conditions = audienceConditions(audience, accessCallerOf(who.principal), args, 0, name);
          expect(conditions).toHaveLength(1);
          const found = (await orm.asSystem().query(`SELECT id FROM ${table} WHERE ${conditions[0]}`, args)).rows.map((row: any) => row.id);
          const want = [...rows.values()].filter(row => row.table === table && may(who, row, level)).map(row => row.id);
          if (JSON.stringify([...found].sort()) !== JSON.stringify(want.sort())) wrong.push(`${who.kind} at ${name} of ${table}: ${found.length} rows, want ${want.length}`);
        }
      }
    }
    expect(wrong.slice(0, 10)).toEqual([]);
  });

  test('one row read by its key, and a write of it, keep to the same', async () => {
    const wrong: string[] = [];
    const outcome = async (who: Who, run: () => Promise<unknown>): Promise<string> => as(who, run).then(() => 'done', (error: Error) => error.name);
    for (const row of [...rows.values()].filter((_, i) => i % 7 === 0 || i < 15)) {
      for (const who of [...everybody, ...named(row), ...(row.parent ? named(rows.get(row.parent)!) : [])]) {
        const repository = orm[row.table];
        const reads = may(who, row, 0);
        if (((await as(who, () => repository.findOne({ id: { eq: row.id } }))) !== null) !== reads) wrong.push(`${who.kind}: findOne of the ${describeRow(row)}`);
        if ((await outcome(who, () => repository.getOne(row.id))) !== (reads ? 'done' : 'NotFoundError')) wrong.push(`${who.kind}: getOne of the ${describeRow(row)}`);
        if ((await as(who, () => repository.getManyByIds([row.id]))).size !== (reads ? 1 : 0)) wrong.push(`${who.kind}: getManyByIds of the ${describeRow(row)}`);
        const wrote = await outcome(who, () => repository.updateOne(row.id, row.table === 'folder' ? { name: 'b' } : { title: 'b' }));
        const want = who.is === 'link' ? 'AccessRefusedError' : may(who, row, 2) ? 'done' : reads ? 'AccessRefusedError' : 'NotFoundError';
        if (wrote !== want) wrong.push(`${who.kind}: a write of the ${describeRow(row)} is ${wrote}, want ${want}`);
        if (row.table === 'document') {
          const posts = await outcome(who, () => repository.comments.post(row.id, { body: 'Hi' }));
          const allowed = may(who, row, 1) ? 'done' : reads ? 'AccessRefusedError' : 'NotFoundError';
          // Nobody posts: the conversation needs an author.
          if (who.is !== 'nobody' && posts !== allowed) wrong.push(`${who.kind}: a comment on the ${describeRow(row)} is ${posts}, want ${allowed}`);
        }
      }
    }
    expect(wrong.slice(0, 10)).toEqual([]);
  });

  test('a filter and an include through a relation hold the row on its other side to the caller', async () => {
    const wrong: string[] = [];
    for (const who of [...everybody, ...[...rows.values()].slice(0, 15).flatMap(named)]) {
      const documents = [...rows.values()].filter(row => row.table === 'document' && may(who, row, 0));
      const { rows: through } = await as(who, () => orm.document.findMany({ folder: { name: { ilike: '' } } }, { limit: 10_000 }));
      const { rows: included } = await as(who, () => orm.document.findMany({}, { limit: 10_000, include: { folder: true } }));
      const want = documents.filter(row => may(who, rows.get(row.parent!)!, 0)).length;
      if (through.length !== want) wrong.push(`${who.kind}: ${through.length} documents by their folder, want ${want}`);
      const with_ = included.filter((row: any) => row.folder !== null && row.folder !== undefined).length;
      if (included.length !== documents.length || with_ !== want) wrong.push(`${who.kind}: ${with_} folders beside ${included.length} documents, want ${want} beside ${documents.length}`);
    }
    expect(wrong.slice(0, 10)).toEqual([]);
  });

  test('a list that names the members, or an owner that is them, is refused before the database', async () => {
    if (!members) return;
    const MEMBERS = '00000000-0000-8000-8000-000000000e01';
    const db = orm.as(user(STRANGER, { permissions: ['library.share'] }));
    const mine = await db.folder.createOne({ name: 'mine', audience: 'named' });
    for (const field of ['audienceNamed', 'audienceComment', 'audienceEdit']) {
      for (const write of [
        () => db.folder.createOne({ name: 'x', [field]: [MEMBERS] }),
        () => db.folder.createMany([{ name: 'x', [field]: [STRANGER, MEMBERS] }]),
        () => db.folder.updateOne(mine.id, { [field]: [MEMBERS] }),
        () => db.folder.updateOne(mine.id, { [field]: { add: [MEMBERS] } }),
        () => db.folder.updateMany({ id: { eq: mine.id } }, { [field]: [MEMBERS] }),
        () => orm.asSystem().folder.upsertOne({ id: mine.id, name: 'x', [field]: [MEMBERS] }, ['id'], { name: 'x' }),
      ]) {
        await expect(write()).rejects.toMatchObject({ name: 'InvalidValueError', field });
      }
    }
    for (const principal of [user(MEMBERS), user('E'.padStart(22, '0'), { teams: [MEMBERS] }), user(STRANGER, { links: [MEMBERS] }), user(STRANGER, { kind: 'agent', actingFor: { kind: 'user', subject: MEMBERS } })]) {
      expect(() => orm.as(principal)).toThrow(/stands for the members/u);
    }
  });

  test("an ORM opened with a user's id alone holds them as a guest where there may be one", async () => {
    if (!members) return;
    const { rows: seen } = await orm.withUser(STRANGER).folder.findMany({ audience: { eq: 'everyone' } }, { limit: 10_000 });
    expect(seen).toEqual([]);
  });

  test('an ORM opened as a subject that is no UUID is refused, a guest or not', () => {
    for (const principal of [{ subject: 'user:guest' }, { subject: 'user:guest', kind: 'user', guest: true }, { subject: 'service:importer', kind: 'service' }]) {
      expect(() => orm.as(principal)).toThrow(/is no UUID/u);
    }
  });

  test('a route\'s caller whose subject is no UUID reads as the member or the guest it is', async () => {
    const everyones = async (principal: Principal) =>
      (await orm[Symbol.for('superschematic.orm.called')](principal).folder.findMany({ audience: { eq: 'everyone' } }, { limit: 10_000 })).rows.length;
    expect(await everyones({ subject: 'service:importer', kind: 'service' })).toBeGreaterThan(0);
    const guest = await everyones({ subject: 'issuer|guest', kind: 'user', guest: true });
    if (members) expect(guest).toBe(0);
  });
});
