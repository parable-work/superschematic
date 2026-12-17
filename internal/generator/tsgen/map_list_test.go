package tsgen

import (
	"testing"

	"github.com/parable-work/superschematic/ir"
)

// A list-valued map can be optional and its lists can contain nullable
// elements. Each key that is present must still hold a list.
func TestMapListValues(t *testing.T) {
	schema := loadScalarService(t, "map-lists", []string{"Generic.JSON"}, "Bucket", []map[string]any{
		{"name": "attrs", "typeRef": map[string]any{"name": "Generic.JSON", "isMap": true}},
	})
	schema.Enums["Color"] = &ir.EnumDef{Name: "Color", Values: []ir.EnumValueDef{{Name: "RED", SerializedAs: "red"}}}
	for _, name := range []string{"Point", "Label"} {
		schema.Types[name] = &ir.TypeDef{Name: name, Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
			{Name: "value" + name, TypeRef: ir.TypeRef{Name: "string"}, Required: true, Secret: true},
		}}
	}
	schema.Unions["Mark"] = &ir.UnionDef{Name: "Mark", Types: []string{"Point", "Label"}}
	bucket := schema.Types["Bucket"]
	for _, f := range []struct{ name, elem string }{
		{"names", "string"}, {"values", "Generic.JSON"}, {"colors", "Color"}, {"points", "Point"}, {"marks", "Mark"},
	} {
		bucket.Fields = append(bucket.Fields, &ir.FieldDef{Name: f.name, TypeRef: ir.TypeRef{Name: f.elem, IsMap: true, IsArray: true}})
	}
	output, err := Generate(schema, Options{SchemaName: schema.Name})
	if err != nil {
		t.Fatal(err)
	}
	runGeneratedPackageScript(t, output, `
import { maskSecretsBucket } from './mask/types/bucket';
import { parseBucketJson, validateBucket } from './validators/types/bucket';

function assert(ok: unknown, message: string): asserts ok {
  if (!ok) throw new Error(message);
}

for (const input of [
  {},
  { names: { a: ['one', 'two'], empty: [] }, values: { data: [null, 3] }, attrs: { key: null } },
  { colors: { a: ['red'] }, points: { a: [{ valuePoint: 'x' }] }, marks: { a: [{ valueLabel: 'y' }] } },
]) {
  const json = JSON.stringify(input);
  assert(validateBucket(input as never) === true, 'invalid: ' + json);
  assert(JSON.stringify(parseBucketJson(json)) === json, 'failed to round trip: ' + json);
}

const bucket = parseBucketJson({ points: { a: [null, { valuePoint: 'private' }] } });
const masked = maskSecretsBucket(bucket);
assert(masked.points?.a?.[0] === null && masked.points.a[1]?.valuePoint === '', 'mask each object and keep nulls');
assert(bucket.points?.a?.[1]?.valuePoint === 'private', 'mask must not mutate input');

function reject(input: unknown, path: string) {
  const errors = validateBucket(input as never);
  const field = errors === true ? undefined : errors[path];
  assert(Array.isArray(field) && field.length === 1 && field[0].validator === 'type', path + ': ' + JSON.stringify(errors));
  try {
    parseBucketJson(JSON.stringify(input));
  } catch (err) {
    assert(String(err).includes(path), 'wrong error: ' + String(err));
    return;
  }
  throw new Error('accepted ' + path);
}
for (const name of ['names', 'values', 'colors', 'points', 'marks']) {
  for (const wrong of ['word', null, {}, 3]) {
    reject({ [name]: { good: [], bad: wrong } }, name + '.bad');
  }
}
reject({ names: { bad: ['ok', false] } }, 'names.bad[1]');
`)
}
