// The RichText document's checker, and what is read out of one, over the
// cases every runtime runs: runtime/schema/testdata/richtext (#1348).
/* eslint-disable no-console */
const assert = require('node:assert');
const { readFileSync } = require('node:fs');
const { join } = require('node:path');

const {
  checkRichText,
  parseSchema,
  parseSchemaIR,
  richTextPlainText,
  richTextRefs,
  RICH_TEXT_MAX_NODES,
  validateSchemaType,
  writeSchemaJson,
} = require('../dist/runtime/index.js');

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

// No JSON that every language reads holds these, so no shared case does.
test('half a surrogate pair and an infinity are refused', () => {
  const doc = (text, n) => ({ type: 'doc', content: [{ type: 'paragraph', content: [{ type: 'text', text }] }, { type: 'Own', attrs: { n } }] });
  const spec = { 'x-rich-text': { blocks: [{ name: 'Own', content: 'none', attrs: { properties: { n: { type: 'number' } } } }] } };
  const bad = [{ path: '/content/0/content/0/text', code: 'not_a_document' }, { path: '/content/1/attrs/n', code: 'bad_attr' }];
  for (const half of ['a\ud800', '\udc00a', '\udc00\ud800']) assert.deepStrictEqual(checkRichText(doc(half, JSON.parse('1e400')), spec), bad);
  assert.deepStrictEqual(checkRichText(doc('\ud83d\ude00', 1e300), spec), []);
});

test('the checker stops at the node limit', () => {
  const nodes = Array.from({ length: RICH_TEXT_MAX_NODES }, () => ({ type: 'paragraph' }));
  assert.deepStrictEqual(checkRichText({ type: 'doc', content: nodes }), []);
  const more = [...nodes, { type: 'nope' }, { type: 'nope' }];
  assert.deepStrictEqual(checkRichText({ type: 'doc', content: more }), [{ path: '/content/20000', code: 'too_large' }]);
  // A table, its column, each row and each cell are a node each.
  const table = (rows) => ({
    type: 'doc',
    content: [{ type: 'table', content: [{ type: 'tableColumn' }, ...Array.from({ length: rows }, () => ({ type: 'tableRow', content: [{ type: 'tableCell' }] }))] }],
  });
  assert.deepStrictEqual(checkRichText(table(RICH_TEXT_MAX_NODES / 2 - 1)), []);
  assert.deepStrictEqual(checkRichText(table(RICH_TEXT_MAX_NODES / 2)), [{ path: '/content/0/content/10000', code: 'too_large' }]);
});

const card = { name: 'Card', content: 'none', attrs: { type: 'object', properties: { code: { type: 'string', pattern: '\\A[a-z]+\\z' } } } };
const fromIR = parseSchemaIR({
  name: 'docs',
  kind: 'General',
  types: { Page: { name: 'Page', fields: [{ name: 'body', typeRef: { name: 'Generic.JSON' }, richText: { blocks: ['Card'], specs: [card] } }] } },
  scalars: { 'Generic.JSON': { name: 'Generic.JSON', languagePrimitive: 'string', typeMappings: { json_schema: 'any' } } },
});
for (const [form, schema] of [
  ['the IR', fromIR],
  ['a JSON document', parseSchema(JSON.parse(writeSchemaJson(fromIR)))],
]) {
  test(`validateType checks a RichText field of ${form}`, () => {
    const body = (code) => ({ body: { type: 'doc', content: [{ type: 'Card', attrs: { code } }] } });
    assert.strictEqual(validateSchemaType(schema, 'Page', body('abc')), true);
    assert.strictEqual(validateSchemaType(schema, 'Page', { body: null }), true);
    assert.deepStrictEqual(validateSchemaType(schema, 'Page', body('A1')).body, [
      { validator: 'richText', message: '/content/0/attrs/code: bad_attr' },
    ]);
  });
}

console.log(`${validate.length + derive.length + 1 - failures} RichText cases passed, ${failures} failed`);
