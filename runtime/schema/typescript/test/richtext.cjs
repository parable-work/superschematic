// The RichText document's checker, and what is read out of one, over the
// cases every runtime runs: runtime/schema/testdata/richtext (#1348).
/* eslint-disable no-console */
const assert = require('node:assert');
const { readFileSync } = require('node:fs');
const { join } = require('node:path');

const { checkRichText, richTextPlainText, richTextRefs, RICH_TEXT_MAX_NODES } = require('../dist/runtime/index.js');

let failures = 0;

function test(name, fn) {
  try {
    fn();
  } catch (error) {
    failures += 1;
    process.exitCode = 1;
    console.error(`FAIL - ${name}`);
    console.error(error && error.stack ? error.stack : String(error));
  }
}

const cases = (name) => JSON.parse(readFileSync(join(__dirname, '../../testdata/richtext', name), 'utf8'));

const validate = cases('validate.json');
assert.ok(validate.length >= 60);
for (const { name, spec, value, problems } of validate) {
  test(name, () => assert.deepStrictEqual(checkRichText(value, spec), problems));
}

const derive = cases('derive.json');
assert.ok(derive.length >= 20);
for (const { name, spec, doc, text, refs } of derive) {
  test(name, () => {
    assert.strictEqual(richTextPlainText(doc), text);
    assert.deepStrictEqual(richTextRefs(doc, spec), refs);
  });
}

test('the checker stops at the node limit', () => {
  const nodes = Array.from({ length: RICH_TEXT_MAX_NODES }, () => ({ type: 'paragraph' }));
  assert.deepStrictEqual(checkRichText({ type: 'doc', content: nodes }), []);
  const more = [...nodes, { type: 'nope' }, { type: 'nope' }];
  assert.deepStrictEqual(checkRichText({ type: 'doc', content: more }), [{ path: '/content/20000', code: 'too_large' }]);
});

console.log(`${validate.length + derive.length + 1 - failures} RichText cases passed, ${failures} failed`);
