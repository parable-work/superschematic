import { CardStage } from '@schemas/fixture-nulls-api-types';
import type { TemporalDate, UpdateCardInput } from '@schemas/fixture-nulls-api-types';
import { FixtureNullsApiSDK } from './index';

// Bun runs this file: the calls of TestNullsEndToEnd.
declare const Bun: { env: { NULLS_URL: string } };

const sdk = new FixtureNullsApiSDK({ baseUrl: Bun.env.NULLS_URL });

const top = await sdk.cards.createCard({ title: 'top' });
const card = await sdk.cards.createCard({ title: 'card', note: null });
const change = (input: UpdateCardInput) => sdk.cards.updateCard(card.id, input);

await change({
  title: 'written',
  priority: 3,
  parentId: top.id,
  note: 'n',
  passcode: 'p',
  body: { type: 'doc', content: [{ type: 'paragraph', content: [{ type: 'text', text: 'b' }] }] },
  stage: CardStage.Final,
  estimate: 1.5,
  points: 2,
  pinned: true,
  dueOn: '2026-01-02' as unknown as TemporalDate,
  remindAt: new Date('2026-01-02T03:04:05Z'),
  tags: ['t'],
  data: { k: 1 },
});
await change({ title: 'kept', note: undefined });
await change({ note: '', passcode: '', estimate: 0, points: 0, pinned: false, tags: [] });
await change({
  parentId: null,
  note: null,
  passcode: null,
  body: null,
  stage: null,
  estimate: null,
  points: null,
  pinned: null,
  dueOn: null,
  remindAt: null,
  tags: null,
  data: null,
});

await sdk.cards.moveCard(card.id, { parentId: top.id, note: 'moved' });
await sdk.cards.moveCard(card.id, { note: 'n' });
await sdk.cards.deleteCard(card.id);
await sdk.cards.restoreCard(card.id, {});
await sdk.cards.deleteCard(card.id);
await sdk.cards.restoreCard(card.id, { parentId: null });
await sdk.cards.deleteCard(card.id);
await sdk.cards.restoreCard(card.id, { parentId: top.id, note: null });

await sdk.cards.batchUpdateCard({ ids: [top.id, card.id], input: { note: 'both' } });
await sdk.cards.batchUpdateCard({ ids: [top.id, card.id], input: { note: null } });

const sticker = await sdk.stickers.createSticker({ label: null, color: 'red' });
await sdk.stickers.updateSticker(sticker.id, { label: 'l' });
await sdk.stickers.updateSticker(sticker.id, { color: null });

const memo = await sdk.memos.createMemo({
  title: 'memo',
  code: 'c',
  body: { type: 'doc', content: [{ type: 'paragraph', content: [{ type: 'text', text: 'b' }] }] },
  link: 'l',
  data: { k: 1 },
});
await sdk.memos.updateMemo(memo.id, { code: null, body: null });
await sdk.memos.updateMemo(memo.id, { link: null, data: null });
