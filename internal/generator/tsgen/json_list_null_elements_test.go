package tsgen

import (
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
)

func TestGeneratedJSONListNullElements(t *testing.T) {
	schema := loadScalarService(t, "json-list-fixture", []string{"Generic.JSON"}, "JSONListFixture", []map[string]any{
		{"name": "requiredList", "typeRef": map[string]any{"name": "Generic.JSON", "isArray": true}, "required": true},
		{"name": "optionalList", "typeRef": map[string]any{"name": "Generic.JSON", "isArray": true}},
		{"name": "labels", "typeRef": map[string]any{"name": "string", "isArray": true}, "required": true},
	})
	const script = `
import { strict as assert } from 'node:assert';
import { parseJSONListFixtureJson, validateJSONListFixture } from './validators/types/jsonlistfixture';

const values = [null, { name: 'x' }, null];
const input = { requiredList: values, optionalList: values, labels: ['ok'] };
assert.deepEqual(parseJSONListFixtureJson(input), input);

function errors(input: unknown) {
  const result = validateJSONListFixture(input as never);
  assert.notEqual(result, true);
  return result as Exclude<typeof result, true>;
}

assert.equal(errors({ ...input, requiredList: null }).requiredList?.[0]?.validator, 'required');
assert.equal(errors({ ...input, requiredList: [undefined] })['requiredList[0]']?.[0]?.validator, 'required');
assert.equal(errors({ ...input, labels: [null] })['labels[0]']?.[0]?.validator, 'required');
`
	config, err := naming.Parse([]byte("[typescript]\njson_list_null_elements = \"keep\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	output, err := Generate(schema, Options{SchemaName: schema.Name, Naming: config})
	if err != nil {
		t.Fatal(err)
	}
	runGeneratedPackageScript(t, output, script)
}
