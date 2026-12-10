package tsgen

import (
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
)

// TestGenericJSONListNullElementsFollowTheNamingKey verifies that
// typescript.json_list_null_elements controls whether generated TypeScript
// validators and JSON parsers accept null elements in Generic.JSON[] and
// Generic.JSON[][] lists.
func TestGenericJSONListNullElementsFollowTheNamingKey(t *testing.T) {
	schema := loadScalarService(t, "keep-null-json-list-fixture", []string{"Generic.JSON"}, "JSONListFixture", []map[string]any{
		{"name": "optionalList", "typeRef": map[string]any{"name": "Generic.JSON", "isArray": true}},
		{"name": "requiredList", "typeRef": map[string]any{"name": "Generic.JSON", "isArray": true}, "required": true},
		{"name": "grid", "typeRef": map[string]any{"name": "Generic.JSON", "isArray": true, "isArrayOfArrays": true}},
		{"name": "labels", "typeRef": map[string]any{"name": "string", "isArray": true}},
	})

	t.Run("refuse_by_default", func(t *testing.T) {
		output, err := Generate(schema, Options{SchemaName: schema.Name})
		if err != nil {
			t.Fatal(err)
		}
		const script = `
import { parseJSONListFixtureJson, validateJSONListFixture } from './validators/types/jsonlistfixture';

function assert(condition: unknown, message: string): asserts condition {
  if (!condition) throw new Error(message);
}

function expectRequired(input: unknown, path: string) {
  const result = validateJSONListFixture(input as never);
  const errors = result === true ? undefined : result[path];
  assert(Array.isArray(errors) && errors[0]?.validator === 'required', 'expected required at ' + path + ', got: ' + JSON.stringify(result));
}

expectRequired({ optionalList: [null, null], requiredList: [] }, 'optionalList[0]');
expectRequired({ requiredList: [null, 1] }, 'requiredList[0]');
expectRequired({ requiredList: [], grid: [[null]] }, 'grid[0][0]');

let threw = false;
try {
  parseJSONListFixtureJson({ optionalList: [null, null], requiredList: [] });
} catch (err) {
  threw = String(err).includes('optionalList[0]');
}
assert(threw, 'parseJSONListFixtureJson must refuse null elements by default');
`
		runGeneratedPackageScript(t, output, script)
	})

	t.Run("keep", func(t *testing.T) {
		config, err := naming.Parse([]byte("[typescript]\njson_list_null_elements = \"keep\"\n"), "test")
		if err != nil {
			t.Fatal(err)
		}
		output, err := Generate(schema, Options{
			SchemaName: schema.Name,
			Naming:     config,
		})
		if err != nil {
			t.Fatal(err)
		}
		const script = `
import type { GenericJSON } from './types';
import { parseJSONListFixtureFromJSON, parseJSONListFixtureJson, validateJSONListFixture } from './validators/types/jsonlistfixture';

function assert(condition: unknown, message: string): asserts condition {
  if (!condition) throw new Error(message);
}

function expectRequired(input: unknown, path: string) {
  const result = validateJSONListFixture(input as never);
  const errors = result === true ? undefined : result[path];
  assert(Array.isArray(errors) && errors[0]?.validator === 'required', 'expected required at ' + path + ', got: ' + JSON.stringify(result));
}

// Optional and required Generic.JSON[] and Generic.JSON[][] accept null elements.
const values = [null, null, { name: 'x' }, 7];
const okInput = {
  optionalList: values,
  requiredList: [null, 'ok'],
  grid: [[null, 1], ['a', null]],
  labels: ['a', 'b'],
};
const ok = validateJSONListFixture(okInput);
assert(ok === true, 'keep must accept null elements in Generic.JSON lists, got: ' + JSON.stringify(ok));

const parsedFromObj = parseJSONListFixtureFromJSON({
  optionalList: [null, null, 7],
  requiredList: [null],
  grid: [[null]],
});
assert(
  parsedFromObj.optionalList?.[0] === null &&
    parsedFromObj.optionalList?.[1] === null &&
    parsedFromObj.optionalList?.[2] === 7,
  'parseJSONListFixtureFromJSON must preserve null positions'
);

assert(
  JSON.stringify(parseJSONListFixtureJson(okInput)) === JSON.stringify(okInput),
  'parseJSONListFixtureJson(object) must preserve null elements'
);

const parsedJson = parseJSONListFixtureJson(JSON.stringify({
  optionalList: [null, { k: 1 }],
  requiredList: [null],
}));
assert(parsedJson.optionalList?.[0] === null, 'parseJSONListFixtureJson(string) must preserve null elements');

// undefined is still refused as missing in 1D and 2D lists.
expectRequired({ optionalList: [undefined as unknown as GenericJSON], requiredList: [] }, 'optionalList[0]');
expectRequired({ requiredList: [undefined as unknown as GenericJSON] }, 'requiredList[0]');
expectRequired({ requiredList: [], grid: [[undefined as unknown as GenericJSON]] }, 'grid[0][0]');

// Outer null on a required Generic.JSON[] field is still refused.
expectRequired({ requiredList: null as unknown as GenericJSON[] }, 'requiredList');

// A null inner row of a Generic.JSON[][] field is still refused.
expectRequired({ requiredList: [], grid: [null as unknown as GenericJSON[]] }, 'grid[0]');

// Non-Generic.JSON lists still refuse null elements.
expectRequired({ requiredList: [], labels: [null as unknown as string] }, 'labels[0]');

// Non-JSON values inside Generic.JSON[] are still rejected.
const nanErr = validateJSONListFixture({
  optionalList: [Number.NaN as unknown as GenericJSON],
  requiredList: [],
});
assert(nanErr !== true && JSON.stringify(nanErr).includes('"optionalList[0]"'), 'keep must still reject NaN in Generic.JSON[]');
`
		runGeneratedPackageScript(t, output, script)
	})
}
