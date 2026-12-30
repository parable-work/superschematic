// Random edits by two to four people (#1348). After every sync each editor
// shows what a fresh reading of its document shows, all show the same, and
// nobody wrote on receipt, and every table is a full grid. In the mixes that
// delete nothing on purpose, no typed character is lost or doubled, and in
// the others none is gone that nobody's own edit took away. A failure names
// the seed that makes it again: bun test/random.ts <mix> <online|offline> 1 <seed> <edits>.
import { expect, test } from 'bun:test';

import { run, type Mix } from './random.ts';

const names = ['a', 'b', 'c', 'd'];
for (const mix of ['text', 'blocks', 'all', 'grid', 'cuts'] as Mix[]) {
  for (const online of [true, false]) {
    test(`${mix}, ${online ? 'each edit sent at once' : 'all edits sent at the end'}`, () => {
      for (const count of [2, 3, 4]) {
        const { typed, lost, doubled, missing, repaired } = run({ seed: 300_000 + count, pages: 12, edits: 24, online, mix, names: names.slice(0, count) });
        expect(typed).toBeGreaterThan(30);
        expect({ missing, repaired }).toEqual({ missing: 0, repaired: 0 });
        if (mix !== 'all' && mix !== 'cuts') expect({ lost, doubled }).toEqual({ lost: 0, doubled: 0 });
      }
    }, 60_000);
  }
}
