// Documents follow a merge (D147, #1348), end to end on
// fixture-merge-doc-db: after mergeInto, a document that named the row
// merged away names the row that stays, on a table a repository writes and
// on one whose editors write it together, and an editor who has it open
// comes to the same document. TestMergeDocEndToEnd and
// TestMergeDocEndToEndOnSQLite generate the package, type-check it and run
// these cases through the generated repositories, on Postgres and on SQLite
// (dialect.ts). LORO_CRDT is the browser's copy of a draft, the module
// loro-crdt as the browser package installs it.
import { afterAll, beforeAll, beforeEach, describe, expect, test } from 'bun:test';
import { MergeError, NotFoundError, uuidToDb, type BehaviorSignal } from '@superschematic/http-runtime/d1';
import type { FixtureMergeDocDbOrm } from './orm';
import { available, featureDatabase, ormEntry, type FeatureDatabase } from './dialect';
import { alice, bob } from './harness';

const { LoroDoc } = await import(process.env.LORO_CRDT!);

type Node = { type: string; text?: string; attrs?: any; marks?: { type: string; attrs?: any }[]; content?: Node[] };

const doc = (...content: object[]) => ({ type: 'doc', content });
const paragraph = (...content: (string | object)[]) => ({ type: 'paragraph', content: content.map(node => (typeof node === 'string' ? { type: 'text', text: node } : node)) });
const link = (table: string, key: string) => ({ type: 'text', text: 'a link', marks: [{ type: 'rowLink', attrs: { table, key } }] });
const mention = (table: string, key: string) => ({ type: 'mention', attrs: { table, key } });
const card = (topic: string, beside: string) => ({ type: 'TopicCard', attrs: { topic, beside } });

/** Each row a document names, in document order, and the words it has without a link. */
const named = (node: Node | null): string[] => {
  if (node === null) return [];
  const links = (node.marks ?? []).filter(mark => mark.type === 'rowLink').map(mark => `${mark.attrs.table} ${mark.attrs.key}`);
  const own =
    node.type === 'mention' ? [`${node.attrs.table} ${node.attrs.key}`]
    : node.type === 'TopicCard' ? [`card ${node.attrs.topic} ${node.attrs.beside}`]
    : node.type === 'text' && links.length === 0 ? [node.text!]
    : [];
  return [...links, ...own, ...(node.content ?? []).flatMap(named)];
};

describe.skipIf(!available)('documents follow a merge', () => {
  let db: FeatureDatabase;
  let orm: any;
  let signals: BehaviorSignal[] = [];
  const as = (subject: string) => orm.as({ subject, permissions: [] });

  beforeAll(async () => {
    db = await featureDatabase('ts_merge_doc');
    orm = (await ormEntry<FixtureMergeDocDbOrm>()).createOrm(db.source, { user: alice, onBehaviorSignals: heard => void signals.push(...heard) } as never);
  });
  afterAll(() => db?.drop());
  beforeEach(() => {
    signals = [];
  });

  const long = (id: string): string => uuidToDb(id);
  const topic = async (title: string, more: object = {}): Promise<string> => (await orm.asSystem().topic.createOne({ title, ...more })).id;
  const page = async (more: object): Promise<string> => (await as(alice).page.createOne({ title: 'Page', owner: alice, ...more })).id;
  const board = async (more: object): Promise<string> => (await as(alice).board.createOne({ title: 'Board', owner: alice, ...more })).id;
  const row = (table: 'page' | 'board', id: string) => as(alice)[table].getOne(id);
  const drafts = () => as(alice).board.collaborative;
  const draft = (id: string, field = 'body') => drafts().readDocument(id, { field });
  const edit = (id: string, block: object, field = 'body') => drafts().editDocument(id, { field, edits: [{ insert: block, at: 'end' }] });
  const move = (id: string, to: string) => as(alice).board.status.transition(id, { to });
  const merge = (table: string, from: string, into: string, repositories: any = as(alice)) => repositories[table].mergeInto({ from, into });
  const references = async (table: 'page' | 'board', id: string): Promise<string[]> =>
    (await db.raw(`SELECT target_table, target_key FROM ${table}_references WHERE ${table}_id = $1 AND role = '@document'`, [long(id)])).rows
      .map(found => `${found.target_table} ${found.target_key}`)
      .sort();
  /** The updates of a board's draft its open editors got. */
  const updates = (id: string): any[] => signals.filter(signal => signal.name === 'draftUpdate' && signal.key === long(id)).map(signal => signal.data);

  /** A person with a board open: their copy of its draft. */
  const open = async (id: string) => {
    const copy = new LoroDoc();
    copy.import(Buffer.from((await drafts().readDraft(id, {})).snapshot, 'base64'));
    let sent = copy.oplogVersion();
    let heard = updates(id).length;
    return {
      /** Types words at the end of the block that has a text. */
      type(field: string, after: string, words: string): void {
        const text = copy.getTree(field).getNodes({ withDeleted: false }).map((node: any) => node.data.get('text')).find((held: any) => held?.toString().includes(after));
        text.insert(text.length, words);
        copy.commit();
      },
      async send(commit?: boolean): Promise<any> {
        const update = Buffer.from(copy.export({ mode: 'update', from: sent })).toString('base64');
        sent = copy.oplogVersion();
        return drafts().applyUpdate(id, { update, clientId: 'tab', ...(commit === undefined ? {} : { commit }) });
      },
      hear(): void {
        const all = updates(id);
        for (const { update } of all.slice(heard)) expect(copy.import(Buffer.from(update, 'base64')).pending).toBeNull();
        heard = all.length;
      },
      /** What the copy holds, node by node, which two copies of one document agree on. */
      holds: (field = 'body'): unknown =>
        copy.getTree(field).getNodes({ withDeleted: false }).map((node: any) => {
          const { text, ...data } = node.data.toJSON();
          return { id: node.id, parent: node.parent()?.id, data, text: node.data.get('text')?.toDelta() };
        }),
    };
  };

  test("a table's documents name the row that stays", async () => {
    const [from, into, other] = [await topic('from'), await topic('into'), await topic('other')];
    const id = await page({
      body: doc(paragraph(link('Topic', from), long(from), mention('Topic', long(from))), card(from, long(from)), paragraph(link('Topic', other))),
      aside: doc(paragraph(link('Topic', from))),
    });
    const plain = await page({ body: doc(paragraph(link('Topic', other))) });
    const before = await row('page', plain);
    expect(await merge('topic', from, into)).toEqual({ repointed: { Page: 1 }, deleted: {} });
    const written = await row('page', id);
    expect(named(written.body)).toEqual([`Topic ${into}`, long(from), `Topic ${long(into)}`, `card ${into} ${long(into)}`, `Topic ${other}`]);
    expect(named(written.aside)).toEqual([`Topic ${into}`]);
    expect(written.updatedBy).toBe(alice);
    const both = [`Topic ${long(into)}`, `Topic ${long(other)}`].sort();
    expect(await references('page', id)).toEqual(both);
    expect(await row('page', plain)).toEqual(before);
    // Its next write keeps them.
    await as(alice).page.updateOne(id, { aside: doc(paragraph('nothing')) });
    expect(await references('page', id)).toEqual(both);
  });

  test('a key that is a text, and a page that names itself', async () => {
    for (const slug of ['alpha', 'beta']) await orm.asSystem().term.createOne({ slug, title: slug });
    const id = await page({ body: doc(paragraph(link('Term', 'alpha'), link('Term', 'alphabet'))) });
    const held = await board({ body: doc(paragraph(mention('Term', 'alpha'))) });
    expect((await merge('term', 'alpha', 'beta')).repointed).toEqual({ Page: 1, Board: 1 });
    expect(named((await row('page', id)).body)).toEqual(['Term beta', 'Term alphabet']);
    expect(named((await row('board', held)).body)).toEqual(['Term beta']);

    const into = await page({});
    await as(alice).page.updateOne(id, { body: doc(paragraph(link('Page', id))) });
    const reader = await page({ body: doc(paragraph(link('Page', long(id)))) });
    expect((await merge('page', id, into)).repointed).toEqual({ Page: 1 });
    expect(named((await row('page', reader)).body)).toEqual([`Page ${long(into)}`]);
  });

  test('documents people edit together name it, in the row and in the draft', async () => {
    const [from, into] = [await topic('from'), await topic('into')];
    const id = await board({
      body: doc(paragraph(link('Topic', from), 'words'), card(long(from), from)),
      plan: doc(paragraph(mention('Topic', long(from)))),
      notes: doc(paragraph(link('Topic', from))),
    });
    signals = [];
    // Its drafted documents are one write of the row, and its notes, which
    // no draft has, another.
    expect((await merge('topic', from, into)).repointed).toEqual({ Board: 2 });
    const written = await row('board', id);
    const body = [`Topic ${into}`, 'words', `card ${long(into)} ${into}`];
    expect([written.body, written.plan, written.notes].map(named)).toEqual([body, [`Topic ${long(into)}`], [`Topic ${into}`]]);
    const read = await draft(id);
    expect(named(read.document)).toEqual(body);
    expect(read).toMatchObject({ pending: false, draftSeq: 1 });
    expect(named((await draft(id, 'plan')).document)).toEqual([`Topic ${long(into)}`]);
    expect(updates(id)).toEqual([expect.objectContaining({ seq: 1, author: alice, committed: true })]);
    expect(await references('board', id)).toEqual([`Topic ${long(into)}`]);
    expect(await edit(id, paragraph('more'))).toMatchObject({ committed: true });
    expect(await references('board', id)).toEqual([`Topic ${long(into)}`]);
    expect(named((await row('board', id)).body)).toEqual([...body, 'more']);
  });

  test('an editor who has a board open comes to the same document', async () => {
    const [from, into] = [await topic('from'), await topic('into')];
    const id = await board({ body: doc(paragraph(link('Topic', from), ' and words'), card(from, long(from))) });
    const [ann, ben] = [await open(id), await open(id)];
    // Ann types before the merge and sends it after; Ben has not heard yet.
    ann.type('body', 'words', ' of mine');
    await merge('topic', from, into);
    expect(await ann.send()).toMatchObject({ committed: true });
    ann.hear();
    ben.hear();
    const now = await open(id);
    expect(ann.holds()).toEqual(now.holds());
    expect(ben.holds()).toEqual(now.holds());
    expect(named((await row('board', id)).body)).toEqual([`Topic ${into}`, ' and words of mine', `card ${into} ${long(into)}`]);
  });

  test('words that wait to commit go on waiting', async () => {
    const [from, into] = [await topic('from'), await topic('into')];
    const id = await board({ body: doc(paragraph(link('Topic', from), ' and words')), plan: doc(paragraph(link('Topic', from))) });
    const ann = await open(id);
    ann.type('body', 'words', ' not done');
    expect(await ann.send(false)).toMatchObject({ committed: false, pending: true });
    expect((await merge('topic', from, into)).repointed).toEqual({ Board: 1 });
    const written = await row('board', id);
    expect([written.body, written.plan].map(named)).toEqual([[`Topic ${into}`, ' and words'], [`Topic ${into}`]]);
    const read = await draft(id);
    expect(read.pending).toBe(true);
    expect(named(read.document)).toEqual([`Topic ${into}`, ' and words not done']);
    expect(updates(id).at(-1)).toMatchObject({ committed: false });
    ann.hear();
    expect(ann.holds()).toEqual((await open(id)).holds());
    expect(await drafts().commit(id, {})).toMatchObject({ committed: true });
    expect(named((await row('board', id)).body)).toEqual([`Topic ${into}`, ' and words not done']);
    expect(await references('board', id)).toEqual([`Topic ${long(into)}`]);
  });

  test('a board whose documents are frozen refuses no merge, and its draft waits', async () => {
    const [from, into] = [await topic('from'), await topic('into')];
    const id = await board({ body: doc(paragraph(link('Topic', from))) });
    await move(id, 'archived');
    await merge('topic', from, into);
    expect(named((await row('board', id)).body)).toEqual([`Topic ${from}`]);
    const read = await draft(id);
    expect(named(read.document)).toEqual([`Topic ${into}`]);
    expect(read.pending).toBe(true);
    expect(await references('board', id)).toEqual([`Topic ${long(into)}`]);
    await move(id, 'open');
    await drafts().commit(id, {});
    expect(named((await row('board', id)).body)).toEqual([`Topic ${into}`]);
  });

  test('a person whose accounts merge is not told again', async () => {
    const person = async (email: string): Promise<string> => (await orm.asSystem().person.createOne({ email, name: email })).id;
    const [from, into] = [await person('one@example.test'), await person('two@example.test')];
    const both = await page({ body: doc(paragraph(mention('Person', from), mention('Person', into))) });
    const id = await board({ body: doc(paragraph(mention('Person', long(from)))) });
    const told = async () => {
      const queues = ['page_mentions_queue', 'board_mentions_queue'];
      return (await Promise.all(queues.map(queue => db.raw(`DELETE FROM ${queue} RETURNING 1 AS told`)))).map(({ rows }) => rows.length);
    };
    expect(await told()).toEqual([1, 1]);
    await merge('person', from, into, orm.asSystem());
    expect(named((await row('page', both)).body)).toEqual([`Person ${into}`, `Person ${into}`]);
    expect(named((await row('board', id)).body)).toEqual([`Person ${long(into)}`]);
    expect(named((await draft(id)).document)).toEqual([`Person ${long(into)}`]);
    for (const [table, key] of [['page', both], ['board', id]] as const) {
      const { rows } = await db.raw(`SELECT CAST(person AS TEXT) AS person FROM ${table}_mentioned_people WHERE ${table}_id = $1 AND removed_at IS NULL`, [long(key)]);
      expect(rows).toEqual([{ person: long(into) }]);
    }
    expect(await told()).toEqual([0, 0]);
  });

  test("a caller who may not write a document's row is refused, and nothing is written", async () => {
    const [from, into] = [await topic('from'), await topic('into')];
    const id = await board({ body: doc(paragraph(link('Topic', from))) });
    const plain = await page({ body: doc(paragraph(link('Topic', from))) });
    signals = [];
    const refused = await merge('topic', from, into, as(bob)).catch((error: unknown) => error);
    expect(refused).toBeInstanceOf(MergeError);
    expect((refused as MergeError).code).toBe('out_of_reach');
    expect(named((await row('page', plain)).body)).toEqual([`Topic ${from}`]);
    expect(named((await row('board', id)).body)).toEqual([`Topic ${from}`]);
    expect(signals).toEqual([]);
    await merge('topic', from, into);
    await expect(orm.asSystem().topic.getOne(from)).rejects.toBeInstanceOf(NotFoundError);
  });

  test('a merge that fails leaves documents, drafts and editors as they were', async () => {
    const from = await topic('from');
    // Refused at Topic's own step, after the documents'.
    const under = await topic('under', { parentId: from });
    const id = await board({ body: doc(paragraph(link('Topic', from))) });
    const plain = await page({ body: doc(paragraph(link('Topic', from))) });
    const same = async () => {
      expect(named((await row('page', plain)).body)).toEqual([`Topic ${from}`]);
      expect(named((await row('board', id)).body)).toEqual([`Topic ${from}`]);
      const read = await draft(id);
      expect(named(read.document)).toEqual([`Topic ${from}`]);
      expect(read).toMatchObject({ pending: false, draftSeq: 0 });
      expect(updates(id)).toEqual([]);
      expect(await references('board', id)).toEqual([`Topic ${long(from)}`]);
    };
    await as(alice).transaction(async (tx: any) => {
      const refused = await merge('topic', from, under, tx).catch((error: unknown) => error);
      expect((refused as MergeError).code).toBe('self_reference');
    });
    await same();
    // A merge whose transaction rolls back.
    const into = await topic('into');
    const gone = new Error('no');
    await expect(
      as(alice).transaction(async (tx: any) => {
        await merge('topic', from, into, tx);
        throw gone;
      })
    ).rejects.toBe(gone);
    await same();
  });

  test('a deleted page has its documents written, and a deleted board keeps its own', async () => {
    const [from, into] = [await topic('from'), await topic('into')];
    const id = await page({ body: doc(paragraph(link('Topic', from))) });
    const held = await board({ body: doc(paragraph(link('Topic', from))) });
    await as(alice).page.deleteOne(id);
    await as(alice).board.deleteOne(held);
    expect((await merge('topic', from, into, orm.asSystem())).repointed).toEqual({ Page: 1, BoardReferences: 1 });
    await orm.asSystem().page.restore(id);
    await orm.asSystem().board.restore(held);
    expect(named((await row('page', id)).body)).toEqual([`Topic ${into}`]);
    expect(named((await row('board', held)).body)).toEqual([`Topic ${from}`]);
  });
});
