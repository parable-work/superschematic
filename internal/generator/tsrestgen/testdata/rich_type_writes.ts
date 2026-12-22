/*
What rich_type_server.ts does with the repositories before it serves
(#1348), type-checked with the generated packages.
*/
import type { FixtureRichTypeDbOrm } from '@schemas/fixture-rich-type-db-types/orm';
import type { Memo } from '@schemas/fixture-rich-type-db-types';
import { MemoBodyRichText, richTextPlainText, richTextRefs, validateMemo } from '@schemas/fixture-rich-type-db-types';

/** The error of a call that must be refused with reason. */
async function refused(call: Promise<unknown>, reason: string): Promise<void> {
  const error = await call.then(
    () => new Error('it wrote'),
    (error: Error) => error
  );
  if (!error.message.includes(reason)) throw new Error(`refused with ${error.message}, want ${reason}`);
}

/** A write through the repository is held to the document's rules too, and its typed blocks read back. */
export async function repositoryRefuses(orm: FixtureRichTypeDbOrm): Promise<void> {
  const bad = { type: 'doc', content: [{ type: 'nope' }] } as unknown as Memo['body'];
  await refused(orm.memo.createOne({ title: 'Bad', body: bad }), 'Memo.body: /content/0: unknown_type');
  await refused(orm.memo.createOne({ title: 'None', body: null as unknown as Memo['body'] }), 'body is required');

  const body: Memo['body'] = {
    type: 'doc',
    content: [
      { type: 'InvoiceCard', attrs: { invoice: 'i7' } },
      { type: 'Panel', attrs: { tone: 'info' }, content: [{ type: 'paragraph', content: [{ type: 'text', text: 'in it' }] }] },
    ],
  };
  // @ts-expect-error the field takes no block it does not name
  const unknown: Memo['summary'] = { type: 'doc', content: [{ type: 'InvoiceCard', attrs: { invoice: 'i7' } }] };
  if (validateMemo({ title: 'Bad', body, summary: unknown }) === true) throw new Error('the validator takes an unknown block');

  const memo = await orm.memo.createOne({ title: 'Typed', body });
  await refused(orm.memo.updateOne(memo.id, { summary: bad as unknown as Memo['summary'] }), 'Memo.summary: /content/0: unknown_type');
  await refused(orm.memo.updateOne(memo.id, { body: null as unknown as Memo['body'] }), 'cannot be null');
  const card = memo.body.content?.[0];
  if (card?.type !== 'InvoiceCard' || card.attrs.invoice !== 'i7' || memo.summary !== null) throw new Error(`the memo reads back as ${JSON.stringify(memo)}`);
  const refs = JSON.stringify(richTextRefs(memo.body, MemoBodyRichText));
  if (refs !== '[{"table":"Invoice","key":"i7"}]') throw new Error(`the document's references are ${refs}`);
  if (richTextPlainText(memo.body) !== 'in it') throw new Error(`the document's text is ${richTextPlainText(memo.body)}`);
  await orm.memo.deleteOne(memo.id);
}
