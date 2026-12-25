/*
The levels of an @audience end to end (#1324), run by
TestGeneratedAudienceLevelsEndToEnd with API_DIR set to the materialized
package of fixture-audience-levels-api, CREATE_SQL to
fixture-audience-levels-db's Postgres create.sql and
SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to the database, and by
TestGeneratedAudienceLevelsEndToEndOnSQLite with ORM_DIALECT sqlite,
CREATE_SQL its sqlite/create.sql and SQLITE_FILE a file of its own.

A request names its caller in its Authorization header, of a scheme of the
test's own, since hono's bearer parser takes no colon:
`<subject>:<permissions>` is a user holding those permissions, and
`agent=<subject>/<for>:<permissions>` an agent run acting for the user <for>.
*/
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import pg from 'pg';
import { Hono } from 'hono';
import type { Principal, RequestContext } from '@superschematic/http-runtime';
import type { Bucket } from '@superschematic/http-runtime/bucket';
import { errorHandler, notFoundHandler } from '@superschematic/http-runtime/hono';
import { createOrm } from '@schemas/fixture-audience-levels-db-types/orm';
import { parseIdentityUUID } from 'superscalar/scalars';

const apiDir = process.env.API_DIR;
const createSQL = process.env.CREATE_SQL;
const dialect = process.env.ORM_DIALECT ?? 'postgres';
const dsn = process.env.SUPERSCHEMATIC_RULES_TEST_DATABASE_URL;
const sqliteFile = process.env.SQLITE_FILE;
if (!apiDir || !createSQL || (dialect === 'sqlite' ? !sqliteFile : !dsn)) {
  throw new Error('API_DIR, CREATE_SQL and SUPERSCHEMATIC_RULES_TEST_DATABASE_URL, or ORM_DIALECT=sqlite and SQLITE_FILE, are required');
}
const { buildRouter } = await import(`${apiDir}/router.ts`);

/** A UUID's wire form, which a row and a view hold. */
const uuid = (n: number) => parseIdentityUUID(`00000000-0000-4000-8000-${n.toString(16).padStart(12, '0')}`)!;

const OWNER = uuid(0xa1);
const READER = uuid(0xa2);
const COMMENTER = uuid(0xa3);
const EDITOR = uuid(0xa4);
const STRANGER = uuid(0xa5);
const RUN = uuid(0xb1);
/** A key no row holds. */
const NOWHERE = uuid(0xff);

/** The user or the agent run the credential names; none without one. */
const callers = async (ctx: RequestContext): Promise<Principal | null> => {
  const header = ctx.headers.get('authorization');
  if (!header?.startsWith('Test ')) return null;
  const [who, permissions = ''] = header.slice('Test '.length).split(':');
  const granted = permissions === '' ? [] : permissions.split(',');
  if (who!.startsWith('agent=')) {
    const [subject, forWhom] = who!.slice('agent='.length).split('/');
    return { subject: subject!, kind: 'agent', actingFor: { kind: 'user', subject: forWhom! }, permissions: granted };
  }
  return { subject: who!, kind: 'user', permissions: granted };
};

const schema = `levels_ts_${process.hrtime.bigint()}`;
let admin: pg.Client | undefined;
let pool: pg.Pool | undefined;
let sqlite: { close(): void } | undefined;
let orm: ReturnType<typeof createOrm>;
let app: Hono;

interface Answer {
  readonly status: number;
  readonly body: any;
}

/** A request to the app as the caller the credential names. */
async function call(method: string, path: string, as: string, body?: unknown): Promise<Answer> {
  const response = await app.request(`/api/${path}`, {
    method,
    headers: { authorization: `Test ${as}`, ...(body !== undefined ? { 'content-type': 'application/json' } : {}) },
    ...(body !== undefined ? { body: JSON.stringify(body) } : {}),
  });
  return { status: response.status, body: await response.json() };
}

/** The data of a call that succeeds. */
async function ok(method: string, path: string, as: string, body?: unknown): Promise<any> {
  const answer = await call(method, path, as, body);
  if (answer.status !== 200) throw new Error(`${method} ${path} answered ${answer.status}: ${JSON.stringify(answer.body)}`);
  return answer.body.data;
}

/** What a call is refused with: its status, its code and what the caller lacks. */
async function refused(method: string, path: string, as: string, body?: unknown): Promise<unknown> {
  const answer = await call(method, path, as, body);
  const needs = answer.body.details?.needs;
  return { status: answer.status, code: answer.body.code, ...(needs === undefined ? {} : { needs }) };
}

/** All an answer says but its request's id. */
const said = ({ status, body }: Answer) => JSON.stringify({ status, ...body, requestId: undefined });

/** The refusal of a caller who reads the row and lacks needs on it. */
const lacks = (needs: string) => ({ status: 403, code: 'forbidden', needs });
const absent = { status: 404, code: 'not_found' };

/** The SHA-256 of no bytes, which every file here holds. */
const EMPTY = 'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855';

/** A bucket that holds an empty object of every name. */
const attachmentsBucket: Bucket = {
  name: 'reference-files',
  put: async () => {
    throw new Error('no case puts an object');
  },
  head: async name => ({ name, size: 0 }),
  get: async name => ({ object: { name, size: 0 }, body: new Blob([]).stream() }) as never,
  delete: async () => {},
  list: async () => ({ objects: [] }) as never,
  signedUrl: async name => `https://files.example.com/${name}`,
};

const titles = async (as: string): Promise<string[]> => (await ok('GET', 'documents?limit=100', as)).items.map((row: any) => row.title).sort();

/** The folder every case shares, whose documents inherit what it holds: a reader, a commenter and an editor. */
let folder: any;

/** A document of the shared folder. */
const newDocument = (title: string): Promise<any> => ok('POST', 'documents', OWNER, { folderId: folder.id, title });

/** An operation of a behavior of a document. */
const act = (document: any, operation: string) => `document/${document.id}/${operation}`;

beforeAll(async () => {
  if (dialect === 'sqlite') {
    const { Database } = await import('bun:sqlite');
    const raw = new Database(sqliteFile!, { create: true });
    raw.exec(readFileSync(createSQL, 'utf8'));
    raw.close();
    const { openSqlite } = await import('@superschematic/http-runtime/sqlite');
    const db = openSqlite(sqliteFile!);
    sqlite = db;
    const onSQLite = await import('@schemas/fixture-audience-levels-db-types/orm/sqlite');
    orm = onSQLite.createOrm(db);
  } else {
    admin = new pg.Client({ connectionString: dsn });
    await admin.connect();
    await admin.query(`CREATE SCHEMA ${schema}`);
    pool = new pg.Pool({ connectionString: dsn, options: `-c search_path=${schema},public`, max: 4 });
    await pool.query(readFileSync(createSQL, 'utf8'));
    orm = createOrm(pool);
  }
  app = new Hono();
  app.route('/', buildRouter({}, { authenticate: callers, orm, attachmentsBucket }));
  app.notFound(notFoundHandler());
  app.onError(errorHandler());
  folder = await ok('POST', 'folders', OWNER, { name: 'Shared', audience: 'named', audienceNamed: [READER], audienceComment: [COMMENTER], audienceEdit: [EDITOR] });
});

afterAll(async () => {
  sqlite?.close();
  await pool?.end();
  await admin?.query(`DROP SCHEMA IF EXISTS ${schema} CASCADE`);
  await admin?.end();
});

describe('the levels of fixture-audience-levels-api', () => {
  test('a reader reads the row and its conversation, and is refused each write with the level it lacks', async () => {
    const document = await newDocument('Read');
    expect((await ok('GET', `documents/${document.id}`, READER)).title).toBe('Read');
    await ok('POST', act(document, 'comments/post'), OWNER, { body: 'Hello' });
    expect((await ok('POST', act(document, 'comments/list-messages'), READER, {})).items).toHaveLength(1);
    // Its own state on the row, which asks no more than reading it.
    await ok('POST', act(document, 'comments/mark-read'), READER, { upTo: 1 });
    expect(await refused('POST', act(document, 'comments/post'), READER, { body: 'Mine' })).toEqual(lacks('comment'));
    expect(await refused('POST', act(document, 'revisions/propose'), READER, { patch: { title: 'Mine' } })).toEqual(lacks('comment'));
    expect(await refused('PATCH', `documents/${document.id}`, READER, { title: 'Mine' })).toEqual(lacks('edit'));
    expect(await refused('DELETE', `documents/${document.id}`, READER)).toEqual(lacks('edit'));
    expect((await ok('GET', `documents/${document.id}`, READER)).title).toBe('Read');
  });

  test("a commenter comments, resolves a thread and proposes a change, and may not change the row", async () => {
    const document = await newDocument('Comment');
    await ok('POST', act(document, 'comments/post'), OWNER, { body: 'Thread' });
    await ok('POST', act(document, 'comments/post'), COMMENTER, { body: 'A thought' });
    await ok('POST', act(document, 'comments/resolve'), COMMENTER, { thread: 2 });
    // Comments' own rule stands beside the level: another's thread is
    // resolved by a holder of its resolvePermission.
    expect((await call('POST', act(document, 'comments/resolve'), COMMENTER, { thread: 1 })).status).toBe(409);
    await ok('POST', act(document, 'comments/resolve'), `${COMMENTER}:library.resolve`, { thread: 1 });
    expect(await refused('POST', act(document, 'comments/reopen'), `${READER}:library.resolve`, { thread: 1 })).toEqual(lacks('comment'));
    await ok('POST', act(document, 'revisions/propose'), COMMENTER, { patch: { title: 'Better' } });
    expect((await ok('GET', `documents/${document.id}`, COMMENTER)).title).toBe('Comment');
    expect(await refused('PATCH', `documents/${document.id}`, COMMENTER, { title: 'Mine' })).toEqual(lacks('edit'));
    expect(await refused('DELETE', `documents/${document.id}`, COMMENTER)).toEqual(lacks('edit'));
    // operationLevels raises pin, whose declaration asks for comment.
    expect(await refused('POST', act(document, 'comments/pin'), COMMENTER, { message: 1 })).toEqual(lacks('edit'));
    await ok('POST', act(document, 'comments/pin'), EDITOR, { message: 1 });
  });

  test('an editor changes and deletes the row, and may not change whom it is shared with', async () => {
    const document = await newDocument('Edit');
    expect((await ok('PATCH', `documents/${document.id}`, EDITOR, { title: 'Edited' })).title).toBe('Edited');
    await ok('DELETE', `documents/${document.id}`, EDITOR);
    expect(await refused('GET', `documents/${document.id}`, OWNER)).toEqual(absent);
    expect(await refused('PATCH', `folders/${folder.id}`, EDITOR, { audience: 'everyone' })).toEqual(lacks('share'));
    expect(await refused('PATCH', `folders/${folder.id}`, EDITOR, { audienceEdit: [EDITOR, STRANGER] })).toEqual(lacks('share'));
    expect(await refused('PATCH', `folders/${folder.id}`, EDITOR, { audienceEveryone: 'edit' })).toEqual(lacks('share'));
    // A value the row holds already is no change, so an editor may write
    // back the row it read.
    const same = await ok('PATCH', `folders/${folder.id}`, EDITOR, { name: 'Shared by name', audience: 'named', audienceEveryone: 'read', audienceEdit: [EDITOR] });
    expect(same.name).toBe('Shared by name');
  });

  test('its owner shares the row, and so does an editor who holds the permission to', async () => {
    const own = await ok('POST', 'folders', OWNER, { name: 'Own', audience: 'named', audienceEdit: [EDITOR] });
    expect(await refused('PATCH', `folders/${own.id}`, READER, { name: 'Mine' })).toEqual(absent);
    await ok('PATCH', `folders/${own.id}`, OWNER, { audienceNamed: [READER] });
    expect(await refused('PATCH', `folders/${own.id}`, READER, { name: 'Mine' })).toEqual(lacks('edit'));
    await ok('PATCH', `folders/${own.id}`, `${EDITOR}:library.share`, { audienceNamed: [READER], audienceComment: [COMMENTER] });
    expect(await refused('PATCH', `folders/${own.id}`, COMMENTER, { name: 'Mine' })).toEqual(lacks('edit'));
    // The permission changes nothing of what a caller may do with the row.
    expect(await refused('PATCH', `folders/${own.id}`, `${COMMENTER}:library.share`, { audienceEdit: [COMMENTER] })).toEqual(lacks('edit'));
  });

  test('a row its caller does not read is not there, whatever the call', async () => {
    const document = await newDocument('Hidden');
    expect(await titles(STRANGER)).not.toContain('Hidden');
    for (const [method, path, body] of [
      ['GET', `documents/${document.id}`, undefined],
      ['PATCH', `documents/${document.id}`, { title: 'Mine' }],
      ['DELETE', `documents/${document.id}`, undefined],
      ['POST', act(document, 'comments/post'), { body: 'Mine' }],
      ['POST', act(document, 'comments/list-messages'), {}],
      ['POST', act(document, 'revisions/propose'), { patch: { title: 'Mine' } }],
    ] as const) {
      const kept = await call(method, path, STRANGER, body);
      const missing = await call(method, path.replace(document.id, NOWHERE), STRANGER, body);
      expect(kept.status).toBe(404);
      expect(said(kept).replaceAll(document.id, NOWHERE)).toBe(said(missing));
    }
  });

  test('a row everyone sees gives everyone the level it names, and the later ones to those it lists', async () => {
    const open = await ok('POST', 'documents', OWNER, { title: 'Open', audience: 'everyone' });
    await ok('GET', `documents/${open.id}`, STRANGER);
    expect(await refused('POST', act(open, 'comments/post'), STRANGER, { body: 'Hi' })).toEqual(lacks('comment'));
    await orm.asSystem().document.updateOne(open.id, { audienceEveryone: 'comment' } as never);
    await ok('POST', act(open, 'comments/post'), STRANGER, { body: 'Hi' });
    expect(await refused('PATCH', `documents/${open.id}`, STRANGER, { title: 'Mine' })).toEqual(lacks('edit'));
    await orm.asSystem().document.updateOne(open.id, { audienceEdit: [EDITOR] } as never);
    await ok('PATCH', `documents/${open.id}`, EDITOR, { title: 'Open to editors' });
    await orm.asSystem().document.updateOne(open.id, { audienceEveryone: 'edit' } as never);
    await ok('PATCH', `documents/${open.id}`, STRANGER, { title: 'Open to all' });
  });

  test("a row that inherits holds its parent's levels, and follows them through every folder between", async () => {
    const outer = await ok('POST', 'folders', OWNER, { name: 'Outer', audience: 'named', audienceNamed: [READER] });
    const inner = await ok('POST', 'folders', OWNER, { name: 'Inner', parentId: outer.id, audience: 'inherit' });
    const document = await ok('POST', 'documents', OWNER, { folderId: inner.id, title: 'Deep' });
    expect(await refused('PATCH', `documents/${document.id}`, READER, { title: 'Mine' })).toEqual(lacks('edit'));
    // Only a later level changes: who reads the row stays as it was.
    await ok('PATCH', `folders/${outer.id}`, OWNER, { audienceComment: [READER] });
    await ok('POST', act(document, 'comments/post'), READER, { body: 'Now I may' });
    await ok('PATCH', `folders/${outer.id}`, OWNER, { audienceComment: [], audienceEdit: [READER] });
    await ok('PATCH', `documents/${document.id}`, READER, { title: 'Deeper' });
    await ok('PATCH', `folders/${outer.id}`, OWNER, { audienceEdit: [] });
    expect(await refused('PATCH', `documents/${document.id}`, READER, { title: 'Mine' })).toEqual(lacks('edit'));
    await ok('PATCH', `folders/${outer.id}`, OWNER, { audienceNamed: [] });
    expect(await refused('GET', `documents/${document.id}`, READER)).toEqual(absent);
  });

  test('a create under a row, and a move there, needs its caller to be able to write that row', async () => {
    expect((await ok('POST', 'documents', EDITOR, { folderId: folder.id, title: 'By an editor' })).folderId).toBe(folder.id);
    expect((await ok('POST', `folders/${folder.id}/documents`, EDITOR, { title: 'By an editor, by the path' })).folderId).toBe(folder.id);
    for (const as of [READER, COMMENTER]) {
      expect(await refused('POST', 'documents', as, { folderId: folder.id, title: 'Mine' })).toEqual(lacks('edit'));
      expect(await refused('POST', `folders/${folder.id}/documents`, as, { title: 'Mine' })).toEqual(lacks('edit'));
    }
    // A folder its caller does not see is answered as one that is not there.
    for (const [path, body] of [
      ['documents', (id: string) => ({ folderId: id, title: 'Mine' })],
      [`folders/{id}/documents`, () => ({ title: 'Mine' })],
    ] as const) {
      const kept = await call('POST', path.replace('{id}', folder.id), STRANGER, body(folder.id));
      const missing = await call('POST', path.replace('{id}', NOWHERE), STRANGER, body(NOWHERE));
      expect(said(kept).replaceAll(folder.id, NOWHERE)).toBe(said(missing));
    }
    const mine = await ok('POST', 'documents', READER, { title: "A reader's own", audience: 'private' });
    expect(await refused('PATCH', `documents/${mine.id}`, READER, { folderId: folder.id })).toEqual(lacks('edit'));
    const theirs = await ok('POST', 'documents', EDITOR, { title: "An editor's own", audience: 'private' });
    expect((await ok('PATCH', `documents/${theirs.id}`, EDITOR, { folderId: folder.id })).folderId).toBe(folder.id);
    expect((await orm.asSystem().document.findMany({}, { limit: 1000 })).rows.filter((row: any) => row.title === 'Mine')).toEqual([]);
  });

  test('a proposal asks for what its fields would ask of an update', async () => {
    const document = await newDocument('Proposed');
    expect(await refused('POST', act(document, 'revisions/propose'), COMMENTER, { patch: { audience: 'everyone' } })).toEqual(lacks('share'));
    const elsewhere = await ok('POST', 'folders', OWNER, { name: 'Elsewhere', audience: 'named', audienceNamed: [COMMENTER] });
    expect(await refused('POST', act(document, 'revisions/propose'), COMMENTER, { patch: { folderId: elsewhere.id } })).toEqual(lacks('edit'));
    // A folder that is not there, or that the proposer does not read.
    const unseen = await ok('POST', 'folders', OWNER, { name: 'Unseen', audience: 'private' });
    for (const folderId of [NOWHERE, unseen.id]) {
      expect(await refused('POST', act(document, 'revisions/propose'), COMMENTER, { patch: { folderId } })).toEqual(absent);
    }
    await ok('POST', act(document, 'revisions/propose'), OWNER, { patch: { audience: 'private' } });
  });

  test("a project's own permission matcher says who holds the permission to share", async () => {
    const matched = new Hono();
    const permissionMatcher = (held: readonly string[], required: readonly string[]) => held.includes('root') || required.some(permission => held.includes(permission));
    matched.route('/', buildRouter({}, { authenticate: callers, orm, permissionMatcher }));
    matched.notFound(notFoundHandler());
    matched.onError(errorHandler());
    const document = await newDocument('Matched');
    const shared = await ok('POST', 'folders', OWNER, { name: 'Matched', audience: 'named', audienceEdit: [EDITOR] });
    const send = async (method: string, path: string, as: string, body: unknown) =>
      (await matched.request(`/api/${path}`, { method, headers: { authorization: `Test ${as}`, 'content-type': 'application/json' }, body: JSON.stringify(body) })).status;
    for (const [as, status] of [[`${EDITOR}:other`, 403], [`${EDITOR}:root`, 200]] as const) {
      expect(await send('PATCH', `folders/${shared.id}`, as, { audienceEveryone: 'read' })).toBe(status);
      expect(await send('PATCH', `folders/${shared.id}`, as, { audienceNamed: [READER] })).toBe(status);
      expect(await send('POST', act(document, 'revisions/propose'), as, { patch: { audience: 'everyone' } })).toBe(status);
    }
  });

  test('an agent run holds the level of whom it acts for, and reads alone where the row says so', async () => {
    const document = await newDocument('For agents');
    const forCommenter = `agent=${RUN}/${COMMENTER}`;
    const forEditor = `agent=${RUN}/${EDITOR}`;
    await ok('POST', act(document, 'comments/post'), forCommenter, { body: 'On behalf' });
    expect(await refused('PATCH', `documents/${document.id}`, forCommenter, { title: 'Mine' })).toEqual(lacks('edit'));
    await ok('PATCH', `documents/${document.id}`, forEditor, { title: 'By an agent' });
    await orm.asSystem().document.updateOne(document.id, { agentAccess: 'readOnly' } as never);
    await ok('GET', `documents/${document.id}`, forEditor);
    expect(await refused('PATCH', `documents/${document.id}`, forEditor, { title: 'Again' })).toEqual(lacks('edit'));
    expect(await refused('POST', act(document, 'comments/post'), forEditor, { body: 'Again' })).toEqual(lacks('comment'));
  });

  test("a reader reads the row's references and files, and an editor changes them", async () => {
    const document = await newDocument('With files');
    const other = await newDocument('Referred to');
    const own = await ok('POST', 'documents', READER, { title: 'Its own', audience: 'private' });
    const at = `document/${document.id}`;
    const to = (row: any) => ({ table: 'Document', key: row.id });
    const begin = { name: 'notes.txt', mediaType: 'text/plain', size: 0, sha256: EMPTY };
    const upload = async (row: any, as: string) => (await ok('POST', `document/${row.id}/files`, as, begin)).attachment.id;
    const file = await upload(document, EDITOR);
    await ok('POST', `${at}/files/${file}/complete`, EDITOR);
    const pending = await upload(document, EDITOR);
    await ok('POST', `${at}/references`, EDITOR, { to: to(other) });
    const writes: [string, string, unknown?][] = [
      ['POST', `${at}/references`, { to: to(other), role: 'about' }],
      ['POST', `${at}/references/remove`, { to: to(other) }],
      ['POST', `${at}/files`, begin],
      ['POST', `${at}/files/${pending}/complete`],
      ['PATCH', `${at}/files/${file}/caption`, { caption: 'Mine' }],
      ['POST', `${at}/files/${file}/file`, { to: to(own) }],
      ['POST', `${at}/files/${file}/file`, { to: to(own), move: true }],
      ['DELETE', `${at}/files/${file}`],
    ];
    for (const as of [READER, COMMENTER]) {
      expect(await ok('GET', `${at}/references`, as)).toHaveLength(1);
      expect(await ok('GET', `${at}/files`, as)).toHaveLength(1);
      expect((await ok('GET', `${at}/files/${file}`, as)).attachment.id).toBe(file);
      for (const [method, path, body] of writes) {
        expect([method, path, await refused(method, path, as, body)]).toEqual([method, path, lacks('edit')]);
      }
    }
    for (const [method, path, body] of writes) expect([method, path, await refused(method, path, STRANGER, body)]).toEqual([method, path, absent]);
    // A row its caller may write points at one it reads, and files nothing
    // onto it.
    await ok('POST', `document/${own.id}/references`, READER, { to: to(document) });
    const mine = await upload(own, READER);
    await ok('POST', `document/${own.id}/files/${mine}/complete`, READER);
    expect(await refused('POST', `document/${own.id}/files/${mine}/file`, READER, { to: to(document) })).toEqual(lacks('edit'));
    // An agent run writes no more than the row lets one.
    await orm.asSystem().document.updateOne(document.id, { agentAccess: 'readOnly' } as never);
    expect(await refused('PATCH', `${at}/files/${file}/caption`, `agent=${RUN}/${EDITOR}`, { caption: 'Mine' })).toEqual(lacks('edit'));
    expect(await ok('GET', `${at}/references`, EDITOR)).toHaveLength(1);
    expect((await ok('GET', `${at}/files`, EDITOR)).map((held: any) => held.caption ?? null)).toEqual([null]);
    expect((await ok('PATCH', `${at}/files/${file}/caption`, EDITOR, { caption: 'Theirs' })).caption).toBe('Theirs');
    await ok('POST', `${at}/files/${pending}/complete`, EDITOR);
    await ok('POST', `${at}/files/${file}/file`, EDITOR, { to: to(other) });
    await ok('POST', `${at}/references/remove`, EDITOR, { to: to(other) });
    await ok('DELETE', `${at}/files/${file}`, EDITOR);
  });

  test('a table with read and edit alone asks edit for a comment, and keeps its owner to its owner', async () => {
    const as = (subject: string) => orm.as({ subject, kind: 'user', permissions: [] } as never) as typeof orm;
    const sheet = (await as(OWNER).sheet.createOne({ owner: OWNER, title: 'Sheet', audience: 'named', audienceNamed: [READER], audienceEdit: [EDITOR] } as never)) as any;
    const needs = async (run: Promise<unknown>) => run.then(() => 'nothing', (error: any) => [error.name, error.needs]);
    expect(await needs(as(READER).sheet.comments.post(sheet.id, { body: 'Hi' } as never))).toEqual(['AccessRefusedError', 'edit']);
    expect(await needs(as(EDITOR).sheet.comments.post(sheet.id, { body: 'Hi' } as never))).toBe('nothing');
    expect(await needs(as(EDITOR).sheet.updateOne(sheet.id, { owner: EDITOR } as never))).toEqual(['AccessRefusedError', 'share']);
    expect(await needs(as(EDITOR).sheet.updateMany({ title: { eq: 'Sheet' } } as never, { audience: 'everyone' } as never))).toEqual(['AccessRefusedError', 'share']);
    expect(await needs(as(OWNER).sheet.updateOne(sheet.id, { owner: EDITOR, audienceNamed: [READER, OWNER] } as never))).toBe('nothing');
  });
});
