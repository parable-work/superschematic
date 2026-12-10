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
import { parseJSONListFixtureJson, validateJSONListFixture } from './validators/types/jsonlistfixture';

function assert(condition: unknown, message: string): asserts condition {
  if (!condition) throw new Error(message);
}

const values = [null, { name: 'x' }, null];
const input = { requiredList: values, optionalList: values, labels: ['ok'] };
assert(JSON.stringify(parseJSONListFixtureJson(input)) === JSON.stringify(input), 'null bindings changed');

function errors(input: unknown) {
  const result = validateJSONListFixture(input as never);
  assert(result !== true, 'invalid list was accepted');
  return result;
}

assert(errors({ ...input, requiredList: null }).requiredList?.[0]?.validator === 'required', 'missing required list');
assert(errors({ ...input, requiredList: [undefined] })['requiredList[0]']?.[0]?.validator === 'required', 'undefined element accepted');
assert(errors({ ...input, labels: [null] })['labels[0]']?.[0]?.validator === 'required', 'null string accepted');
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
