// A publish's renames pass through to the handler as runtime mode's
// publish carries them (D117): a renamed field's values carry over, where a
// publish that names no rename takes it as a removal and an addition.
import { expect, test } from 'bun:test';
import { RefusalError, type Caller } from '../dist/index.js';
import { openDev } from '../dist/sqlite.js';

const caller: Caller = { subject: 'alice', permissions: [] };
const note = (title: string) => ({ name: 'Note', fields: [{ name: title, typeRef: { name: 'string' }, required: true }] });

test('a rename the publish names keeps its values', async () => {
  const dev = await openDev(':memory:', { clock: () => 1_000_000 });
  await dev.request(caller, { kind: 'define', document: note('title') });
  await dev.request(caller, { kind: 'publish', type: 'Note' });
  const created = await dev.request(caller, { kind: 'create', type: 'Note', data: { title: 'Kept' } });
  await dev.request(caller, { kind: 'define', document: note('summary') });
  let refused: unknown;
  try {
    await dev.request(caller, { kind: 'publish', type: 'Note' });
  } catch (error) {
    refused = error;
  }
  expect(refused).toBeInstanceOf(RefusalError);
  const published = await dev.request(caller, { kind: 'publish', type: 'Note', renames: ['Note.title=Note.summary'] });
  expect(published.rewritten).toBe(1);
  const row = await dev.request(caller, { kind: 'get', type: 'Note', id: String(created.id) });
  expect(row.summary).toBe('Kept');
});
