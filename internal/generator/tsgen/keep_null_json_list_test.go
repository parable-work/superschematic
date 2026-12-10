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
	schema := loadScalarService(t, "keep-null-json-list-fixture", []string{"Generic.JSON"}, "PieceImplementation", []map[string]any{
		{"name": "parameters", "typeRef": map[string]any{"name": "Generic.JSON", "isArray": true}},
		{"name": "requiredParameters", "typeRef": map[string]any{"name": "Generic.JSON", "isArray": true}, "required": true},
		{"name": "grid", "typeRef": map[string]any{"name": "Generic.JSON", "isArray": true, "isArrayOfArrays": true}},
		{"name": "tags", "typeRef": map[string]any{"name": "string", "isArray": true}},
	})

	t.Run("refuse_by_default", func(t *testing.T) {
		output, err := Generate(schema, Options{SchemaName: schema.Name})
		if err != nil {
			t.Fatal(err)
		}
		const script = `
import { parsePieceImplementationJson, validatePieceImplementation } from './validators/types/pieceimplementation';

function assert(condition: unknown, message: string): asserts condition {
  if (!condition) throw new Error(message);
}

const optErr = validatePieceImplementation({ parameters: [null, null], requiredParameters: [] });
assert(optErr !== true && JSON.stringify(optErr).includes('"parameters[0]"'), 'default must refuse null in optional Generic.JSON[]');

const reqErr = validatePieceImplementation({ requiredParameters: [null, 1] });
assert(reqErr !== true && JSON.stringify(reqErr).includes('"requiredParameters[0]"'), 'default must refuse null in required Generic.JSON[]');

let threw = false;
try {
  parsePieceImplementationJson({ parameters: [null, null], requiredParameters: [] });
} catch (err) {
  threw = String(err).includes('parameters[0]');
}
assert(threw, 'parsePieceImplementationFromJSON must refuse null elements by default');
`
		runGeneratedPackageScript(t, output, script)
	})

	t.Run("keep", func(t *testing.T) {
		keepNaming := naming.Naming{
			TypeScript: naming.TypeScriptConfig{
				JSONListNullElements: naming.TypeScriptJSONListNullKeep,
			},
		}
		output, err := Generate(schema, Options{
			SchemaName: schema.Name,
			Naming:     keepNaming,
		})
		if err != nil {
			t.Fatal(err)
		}
		const script = `
import type { GenericJSON } from './types';
import { parsePieceImplementationFromJSON, parsePieceImplementationJson, validatePieceImplementation } from './validators/types/pieceimplementation';

function assert(condition: unknown, message: string): asserts condition {
  if (!condition) throw new Error(message);
}

// Optional and required Generic.JSON[] and Generic.JSON[][] accept null elements.
const ok = validatePieceImplementation({
  parameters: [null, null, { name: 'x' }, 7],
  requiredParameters: [null, 'ok'],
  grid: [[null, 1], ['a', null]],
  tags: ['a', 'b'],
});
assert(ok === true, 'keep must accept null elements in Generic.JSON lists, got: ' + JSON.stringify(ok));

const parsed = parsePieceImplementationFromJSON({
  parameters: [null, null, 7],
  requiredParameters: [null],
  grid: [[null]],
});
assert(parsed.parameters?.[0] === null && parsed.parameters?.[1] === null && parsed.parameters?.[2] === 7, 'parsed parameters must preserve null positions');

const parsedJson = parsePieceImplementationJson(JSON.stringify({
  parameters: [null, { k: 1 }],
  requiredParameters: [null],
}));
assert(parsedJson.parameters?.[0] === null, 'parseJson must preserve null elements');

// undefined is still refused as missing.
const undefErr = validatePieceImplementation({
  parameters: [undefined as unknown as GenericJSON],
  requiredParameters: [],
});
assert(undefErr !== true && JSON.stringify(undefErr).includes('"parameters[0]"'), 'keep must still refuse undefined elements');

// Outer null on a required Generic.JSON[] field is still refused.
const outerNullErr = validatePieceImplementation({
  requiredParameters: null as unknown as GenericJSON[],
});
assert(outerNullErr !== true && JSON.stringify(outerNullErr).includes('"requiredParameters"'), 'keep must still refuse null for the required list field itself');

// Non-Generic.JSON lists still refuse null elements.
const stringNullErr = validatePieceImplementation({
  requiredParameters: [],
  tags: [null as unknown as string],
});
assert(stringNullErr !== true && JSON.stringify(stringNullErr).includes('"tags[0]"'), 'keep must still refuse null in string[]');

// Non-JSON values inside Generic.JSON[] are still rejected.
const nanErr = validatePieceImplementation({
  parameters: [Number.NaN as unknown as GenericJSON],
  requiredParameters: [],
});
assert(nanErr !== true && JSON.stringify(nanErr).includes('"parameters[0]"'), 'keep must still reject NaN in Generic.JSON[]');
`
		runGeneratedPackageScript(t, output, script)
	})
}
