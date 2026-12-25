// Run by TestPlTsAudienceReadsAgree over fixture-audience-queries-db with
// the options PUBLIC and LINKS turn on (#1360): what each kind of caller
// reads through the documents' projection and through each declared query is
// what they read of the documents themselves.
import { afterAll, beforeAll, expect, test } from 'bun:test';
import { createOrm } from './orm';
import { database, type TestDatabase } from './harness';

const isPublic = process.env.PUBLIC === '1';
const links = process.env.LINKS === '1';
const members = isPublic || links;
const id = (n: number) => `a0000000-0000-4000-8000-${String(n).padStart(12, '0')}`;
const [OWNER, NAMED, STRANGER, RUN] = [1, 2, 3, 4].map(id) as [string, string, string, string];

const principals: Record<string, any> = {
  owner: { subject: OWNER, kind: 'user' },
  member: { subject: STRANGER, kind: 'user' },
  'named member': { subject: NAMED, kind: 'user' },
  guest: { subject: STRANGER, kind: 'user', guest: true },
  'named guest': { subject: NAMED, kind: 'user', guest: true },
  'guest with a link': { subject: STRANGER, kind: 'user', guest: true, links: [NAMED] },
  link: { subject: STRANGER, kind: 'link', links: [STRANGER] },
  'named link': { subject: NAMED, kind: 'link', links: [NAMED] },
  "member's run": { subject: RUN, kind: 'agent', actingFor: { kind: 'user', subject: STRANGER } },
  "guest's run": { subject: RUN, kind: 'agent', actingFor: { kind: 'user', subject: STRANGER }, guest: true },
  nobody: null,
};

let db: TestDatabase;
const folders = ['everyone', 'private', 'named', ...(isPublic ? ['public'] : [])];

beforeAll(async () => {
  db = await database('pl_ts_reads');
  const owner = createOrm(db.pool).as(principals.owner);
  for (const audience of folders) {
    const folder = await owner.folder.createOne({ name: `in ${audience}`, owner: OWNER, audience, ...(audience === 'named' ? { audienceNamed: [NAMED] } : {}) } as never);
    for (const own of ['inherit', ...folders]) {
      await owner.document.createOne({ title: `${own} in ${audience}`, folderId: folder.id, audience: own, ...(own === 'named' ? { audienceNamed: [NAMED] } : {}) } as never);
    }
  }
});

afterAll(async () => {
  await db?.drop();
});

const titles = (rows: readonly { title: string }[]) => rows.map(row => row.title).sort();

test('a projection and each query read what the table does, as every caller', async () => {
  const seen: Record<string, number> = {};
  for (const [who, principal] of Object.entries(principals)) {
    const orm = createOrm(db.pool).as(principal);
    const { rows } = await orm.document.findMany({}, { limit: 1000 });
    const want = titles(rows as never);
    seen[who] = want.length;
    const { rows: listed, total } = await orm.documentListEntry.findMany({}, { limit: 1000 });
    expect({ who, projection: titles(listed) }).toEqual({ who, projection: want });
    expect({ who, count: Number(total) }).toEqual({ who, count: want.length });
    const search = { search: null };
    expect({ who, query: titles(await orm.queries.visibleDocuments(search)) }).toEqual({ who, query: want });
    expect({ who, paged: titles((await orm.queries.documentPage(search, { limit: 1000 })).rows) }).toEqual({ who, paged: want });
    expect({ who, view: titles(await orm.queries.listedDocuments(search)) }).toEqual({ who, view: want });
    const visible = new Map(((await orm.folder.findMany({}, { limit: 1000 })).rows as any[]).map(row => [row.id, row]));
    for (const folder of (await createOrm(db.pool).asSystem().folder.findMany({}, { limit: 1000 })).rows as any[]) {
      const joined = titles(await orm.queries.folderDocuments({ folder: folder.id } as never));
      expect({ who, folder: folder.name, joined }).toEqual({ who, folder: folder.name, joined: visible.has(folder.id) ? titles((rows as any[]).filter(row => row.folderId === folder.id)) : [] });
    }
  }
  // The comparison says nothing of a caller who reads nothing everywhere.
  const all = folders.length * (folders.length + 1);
  // Everyone's document in each folder, and what the everyone folder's own inherits.
  const everyones = folders.length + 1;
  const publics = isPublic ? folders.length + 1 : 0;
  // Named documents in each folder, and what the named folder's own inherits.
  const named = folders.length + 1;
  expect(seen).toEqual({
    owner: all,
    member: everyones + publics,
    'named member': everyones + publics + named,
    guest: publics,
    'named guest': publics + named,
    'guest with a link': publics + named,
    link: links ? publics : 0,
    'named link': links ? publics + named : 0,
    "member's run": everyones + publics,
    "guest's run": publics,
    nobody: members ? publics : everyones,
  });
});
