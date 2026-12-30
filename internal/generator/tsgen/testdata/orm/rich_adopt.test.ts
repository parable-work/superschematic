// A Markdown column that becomes a RichText field (#1348), end to end on
// fixture-adopt-doc-db: the rich text guide's "From a Markdown column".
// TestAdoptDocEndToEnd and TestAdoptDocEndToEndOnSQLite generate the
// package, type-check it and run these cases through the generated
// repositories, on Postgres and on SQLite (dialect.ts).
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { InvalidValueError } from '@superschematic/http-runtime/d1';
import { initSync } from '@superschematic/rules';
import type { FixtureAdoptDocDbOrm } from './orm';
import { MemoBodyRichText, SharedMemoBodyRichText, checkRichText } from './index';
import { available, featureDatabase, ormEntry, type FeatureDatabase } from './dialect';
import { alice } from './harness';

const PLAN = [
  '# Plan',
  '',
  'Read [the brief](https://example.com/brief) and [the notes](/notes) *first*.',
  '',
  '1. Agree the date',
  '   - with the team',
  '   - with the venue',
  '2. Send it',
  '',
  '- [x] Book the room',
  '- [ ] Order lunch',
  '',
  '<Badge label="draft" />',
  '',
].join('\n');

describe.skipIf(!available)('a Markdown column that becomes a document', () => {
  let db: FeatureDatabase;
  let orm: FixtureAdoptDocDbOrm;
  const core = initSync();

  beforeAll(async () => {
    db = await featureDatabase('ts_adopt_doc');
    orm = (await ormEntry<FixtureAdoptDocDbOrm>()).createOrm(db.source, alice);
  });
  afterAll(() => db?.drop());

  /** The rich text guide's snippet. */
  async function fillBodies(): Promise<{ id: string; reason: unknown }[]> {
    const refused: { id: string; reason: unknown }[] = [];
    const waiting = { body: { isNull: true }, notes: { isNull: false } };
    let after: string | null = null;
    do {
      const page = await orm.memo.findPage(waiting, { limit: 2, after });
      for (const memo of page.rows) {
        const body = core.documentFromMarkdown(memo.notes!, MemoBodyRichText);
        try {
          await orm.memo.updateMany({ id: { eq: memo.id }, ...waiting }, { body: body as typeof memo.body });
        } catch (reason) {
          refused.push({ id: memo.id, reason });
        }
      }
      after = page.next;
    } while (after !== null);
    return refused;
  }

  test('a Markdown column fills the document beside it, in batches', async () => {
    const texts = [PLAN, 'One line.', '', '12', '<div>kept as text</div>', 'a\n\n---\n\n```js\nlet a = 1;\n```\n'];
    const memos = [];
    for (const [i, notes] of texts.entries()) memos.push(await orm.memo.createOne({ title: `memo ${i}`, notes }));
    const bare = await orm.memo.createOne({ title: 'no notes' });
    const written = await orm.memo.createOne({ title: 'written', notes: 'old', body: { type: 'doc', content: [{ type: 'paragraph' }] } });

    expect(await fillBodies()).toEqual([]);
    for (const [i, { id }] of memos.entries()) {
      const { notes, body } = (await orm.memo.getOne(id))!;
      expect(checkRichText(body, MemoBodyRichText)).toEqual([]);
      expect(notes).toBe(texts[i]);
      expect(core.documentFromMarkdown(core.documentToMarkdown(body, MemoBodyRichText), MemoBodyRichText)).toEqual(body as object);
    }
    const { body } = (await orm.memo.getOne(memos[0]!.id))!;
    const text = (words: string, ...marks: object[]) => ({ type: 'text', text: words, ...(marks.length > 0 ? { marks } : {}) });
    const item = (words: string, ...more: object[]) => ({ type: 'listItem', content: [{ type: 'paragraph', content: [text(words)] }, ...more] });
    expect(body?.content?.slice(0, 3)).toEqual([
      { type: 'heading', attrs: { level: 1 }, content: [text('Plan')] },
      {
        type: 'paragraph',
        content: [
          text('Read '),
          text('the brief', { type: 'link', attrs: { href: 'https://example.com/brief' } }),
          text(' and '),
          text('the notes', { type: 'link', attrs: { href: '/notes' } }),
          text(' '),
          text('first', { type: 'italic' }),
          text('.'),
        ],
      },
      { type: 'orderedList', attrs: { start: 1 }, content: [item('Agree the date', { type: 'bulletList', content: [item('with the team'), item('with the venue')] }), item('Send it')] },
    ] as never);
    expect(body?.content?.slice(3).map(block => [block.type, 'attrs' in block ? block.attrs : undefined])).toEqual([
      ['taskList', undefined],
      ['Badge', { label: 'draft' }],
    ]);
    expect(core.documentToMarkdown(body, MemoBodyRichText)).toBe(PLAN);

    // No text is no document, and what somebody wrote stays.
    expect((await orm.memo.getOne(bare.id))!.body ?? null).toBeNull();
    expect((await orm.memo.getOne(written.id))!.body).toEqual({ type: 'doc', content: [{ type: 'paragraph' }] });
    // Another run finds nothing to do.
    expect((await orm.memo.findPage({ body: { isNull: true }, notes: { isNull: false } }, {})).rows).toEqual([]);
  });

  test('a row whose document the field refuses is left, and the rest are filled', async () => {
    const before = await orm.memo.createOne({ title: 'before', notes: 'before' });
    // The badge has no label, which it must have.
    const bad = await orm.memo.createOne({ title: 'bad', notes: 'x\n\n<Badge />' });
    const later = await orm.memo.createOne({ title: 'later', notes: 'later' });
    const refused = await fillBodies();
    expect(refused.map(({ id }) => id)).toEqual([bad.id]);
    expect(refused[0]!.reason).toBeInstanceOf(InvalidValueError);
    expect(String(refused[0]!.reason)).toContain('/content/1/attrs/label: bad_attr');
    expect((await orm.memo.getOne(bad.id))!.body ?? null).toBeNull();
    for (const { id } of [before, later]) expect((await orm.memo.getOne(id))!.body).not.toBeNull();
    // Mended, it is filled by the next run.
    await orm.memo.updateOne(bad.id, { notes: 'x\n\n<Badge label="mended" />' });
    expect(await fillBodies()).toEqual([]);
    expect((await orm.memo.getOne(bad.id))!.body?.content?.[1]).toEqual({ type: 'Badge', attrs: { label: 'mended' } } as never);
  });

  const as = () => orm.withBehaviorCaller({ subject: alice, permissions: [] }).sharedMemo;
  const paragraph = (text: string) => ({ type: 'doc', content: [{ type: 'paragraph', content: [{ type: 'text', text }] }] });
  const typed = (id: string, text: string) =>
    (as() as any).collaborative.editDocument(id, { field: 'body', format: 'json', edits: [{ insert: paragraph(text), at: 'end' }] });
  const read = async (id: string) => (await (as() as any).collaborative.readDocument(id, { field: 'body', format: 'markdown' })).markdown ?? '';

  /** The guide's snippet for a table whose editors hold drafts, one row of it. */
  async function fillShared(id: string) {
    const memos = as();
    await memos.collaborative.commit(id, {});
    const memo = (await memos.getOne(id))!;
    if (memo.body != null || memo.notes == null) return;
    const body = core.documentFromMarkdown(memo.notes, SharedMemoBodyRichText);
    await memos.updateOneIfVersion(id, memo._version, { body: body as typeof memo.body });
  }

  test('a Collaborative document is edited from the value it was filled with', async () => {
    const { id } = await orm.asSystem().sharedMemo.createOne({ title: 'shared', notes: PLAN });
    await fillShared(id);
    expect(await read(id)).toBe(PLAN);
    await typed(id, 'More.');
    await as().collaborative.commit(id, {});
    const { body, notes } = (await as().getOne(id))!;
    expect(core.documentToMarkdown(body, SharedMemoBodyRichText)).toBe(`${PLAN}\nMore.\n`);
    expect(notes).toBe(PLAN);
  });

  /** A row somebody has typed in, in the text and, with begun, in the document, and nobody has committed. */
  const drafted = async (begun: boolean) => {
    const create = async (notes: string) => (await orm.asSystem().sharedMemo.createOne({ title: 'drafted', notes })).id;
    const id = await create('Saved.');
    const { snapshot } = await (as() as any).collaborative.readDraft(await create('Typed.'), {});
    await (as() as any).collaborative.applyUpdate(id, { update: snapshot });
    if (begun) await typed(id, 'Begun.');
    expect((await draft(id)).pending).toBe(true);
    expect(await as().getOne(id)).toMatchObject({ notes: 'Saved.', body: null });
    return id;
  };
  const draft = async (id: string) => {
    const { pending, values } = await (as() as any).collaborative.readDraft(id, {});
    return { pending, notes: values.notes, body: values.body == null ? null : core.documentToMarkdown(values.body, SharedMemoBodyRichText) };
  };

  test('a draft that waits starts again from what is written', async () => {
    const id = await drafted(true);
    const memo = (await as().getOne(id))!;
    const body = core.documentFromMarkdown(memo.notes!, SharedMemoBodyRichText);
    await as().updateOneIfVersion(id, memo._version, { body: body as typeof memo.body });
    // What was typed in either field and not committed is gone.
    expect(await draft(id)).toEqual({ pending: false, notes: 'Saved.', body: 'Saved.\n' });
  });

  test('a draft committed first is what the document is filled from', async () => {
    // The two texts were typed at one time, so either may come first.
    const both = ['Saved.Typed.', 'Typed.Saved.'];
    const id = await drafted(false);
    await fillShared(id);
    const filled = await draft(id);
    expect(both).toContain(filled.notes);
    expect(filled).toEqual({ pending: false, notes: filled.notes, body: `${filled.notes}\n` });
    // A document somebody has begun is theirs.
    const begun = await drafted(true);
    await fillShared(begun);
    const kept = await draft(begun);
    expect(both).toContain(kept.notes);
    expect(kept).toEqual({ pending: false, notes: kept.notes, body: 'Begun.\n' });
  });
});
