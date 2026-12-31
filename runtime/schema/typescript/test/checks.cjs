// Standalone CLI test runner for @check in the validate phase: each answer
// of testdata/check_vectors.json, and a check of a type read from the IR,
// whose fields have their own keys in the JSON.
/* eslint-disable no-console */
const assert = require('node:assert');
const { readFileSync } = require('node:fs');
const { join } = require('node:path');

const { parseSchemaIR, validateSchemaType } = require('../dist/runtime/index.js');
const { checkHolds } = require('../dist/runtime/validation/checks.js');

let failures = 0;

function test(name, fn) {
  try {
    fn();
    console.log(`ok - ${name}`);
  } catch (error) {
    failures += 1;
    process.exitCode = 1;
    console.error(`FAIL - ${name}`);
    console.error(error && error.stack ? error.stack : String(error));
  }
}

const vectors = JSON.parse(readFileSync(join(__dirname, '../../../../testdata/check_vectors.json'), 'utf8'));
assert.ok(vectors.cases.length > 50);
for (const { say, check, value, holds } of vectors.cases) {
  test(`vector: ${say}`, () => {
    assert.strictEqual(checkHolds({ name: 'it', message: 'No.', ...check, kinds: vectors.kinds }, value), holds);
  });
}

test('times that are Date objects, and a number written with an exponent', () => {
  const kinds = { starts: 'time', ends: 'time', gross: 'decimal', net: 'decimal' };
  const after = { name: 'it', message: 'No.', require: { ends: { gt: { field: 'starts' } } }, kinds };
  assert.strictEqual(checkHolds(after, { starts: new Date(1000), ends: new Date(1001) }), true);
  assert.strictEqual(checkHolds(after, { starts: new Date(1000), ends: '1970-01-01T00:00:01Z' }), false);
  const more = { name: 'it', message: 'No.', require: { gross: { gt: { field: 'net' } } }, kinds };
  assert.strictEqual(checkHolds(more, { gross: 1e21, net: '999999999999999999999' }), true);
  assert.strictEqual(checkHolds(more, { gross: 1e-7, net: '0.0000001' }), false);
  assert.strictEqual(checkHolds(more, { gross: -1e-7, net: -1.5e-7 }), true);
});

test('a check of a type names its fields, and its errors their keys', () => {
  const schema = parseSchemaIR({
    name: 'checks',
    kind: 'General',
    types: {
      Grant: {
        name: 'Grant',
        role: 'EmbeddedStruct',
        fields: [
          { name: 'startsAt', typeRef: { name: 'string' }, jsonTag: 'starts_at' },
          { name: 'endsAt', typeRef: { name: 'string' }, jsonTag: 'ends_at', validateMaxLength: 20 },
        ],
        checks: [
          {
            name: 'window',
            require: { endsAt: { gt: { field: 'startsAt' } } },
            message: 'It has to end after it starts.',
            kinds: { startsAt: 'time', endsAt: 'time' },
          },
        ],
      },
    },
  });
  const verdict = (starts_at, ends_at) => validateSchemaType(schema, 'Grant', { starts_at, ends_at });
  assert.strictEqual(verdict('2026-01-01T09:00:00Z', '2026-01-01T09:30:00Z'), true);
  assert.deepStrictEqual(verdict('2026-01-01T09:00:00Z', '2026-01-01T09:00:00Z'), {
    ends_at: [{ validator: 'window', message: 'It has to end after it starts.' }],
  });
  // ends_at breaks its own rule, so the check waits.
  assert.deepStrictEqual(Object.values(verdict('2026-01-01T09:00:00Z', '2026-01-01T08:00:00.000Z')).flat().map((error) => error.validator), ['maxLength']);
});

if (failures > 0) {
  console.error(`${failures} test(s) failed`);
}
