package pygen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

// taggedUnionSchemas are a schema whose Outer holds the discriminated union
// Shape (Circle | Square, by kind) as a field, a list, a map and an
// optional field, the union Pet with no discriminator, and Place, a
// discriminated union its dependency geo declares; and that dependency.
func taggedUnionSchemas() (*ir.Schema, *ir.Schema) {
	internal := func(name, value string) *ir.FieldDef {
		return &ir.FieldDef{Name: name, TypeRef: ir.TypeRef{Name: "string"}, Required: true, InternalMetadata: true, Default: &value}
	}
	count := func(name string) *ir.FieldDef {
		return &ir.FieldDef{Name: name, TypeRef: ir.TypeRef{Name: "Generic.Int64"}, Required: true}
	}
	text := func(name string) *ir.FieldDef {
		return &ir.FieldDef{Name: name, TypeRef: ir.TypeRef{Name: "string"}, Required: true}
	}
	int64Scalar := &ir.ScalarDef{Name: "Generic.Int64", LanguagePrimitive: ir.LanguageNumber, Primitive: "Int64"}

	geo := ir.NewSchema("geo", ir.SchemaKindGeneral)
	geo.Scalars["Generic.Int64"] = int64Scalar
	geo.Types["Point"] = &ir.TypeDef{Name: "Point", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{internal("kind", "point"), count("x")}}
	geo.Types["Area"] = &ir.TypeDef{Name: "Area", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{internal("kind", "area"), text("name")}}
	geo.Unions["Place"] = &ir.UnionDef{Name: "Place", Types: []string{"Point", "Area"}}

	schema := ir.NewSchema("drawing", ir.SchemaKindGeneral)
	schema.Imports = []ir.Import{{Package: "@schemas/geo", Types: []string{"Place"}}}
	schema.Scalars["Generic.Int64"] = int64Scalar
	schema.Types["Circle"] = &ir.TypeDef{Name: "Circle", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{internal("kind", "circle"), count("radius")}}
	schema.Types["Square"] = &ir.TypeDef{Name: "Square", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{internal("kind", "square"), count("side")}}
	schema.Types["Cat"] = &ir.TypeDef{Name: "Cat", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{text("meow")}}
	schema.Types["Dog"] = &ir.TypeDef{Name: "Dog", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{text("bark")}}
	schema.Unions["Shape"] = &ir.UnionDef{Name: "Shape", Types: []string{"Circle", "Square"}}
	schema.Unions["Pet"] = &ir.UnionDef{Name: "Pet", Types: []string{"Cat", "Dog"}}
	schema.Types["Outer"] = &ir.TypeDef{Name: "Outer", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "shape", TypeRef: ir.TypeRef{Name: "Shape"}, Required: true},
		{Name: "shapes", TypeRef: ir.TypeRef{Name: "Shape", IsArray: true}},
		{Name: "byName", TypeRef: ir.TypeRef{Name: "Shape", IsMap: true}},
		{Name: "maybe", TypeRef: ir.TypeRef{Name: "Shape"}},
		{Name: "pet", TypeRef: ir.TypeRef{Name: "Pet"}},
		{Name: "place", TypeRef: ir.TypeRef{Name: "Place"}},
	}}
	return schema, geo
}

// writeTaggedUnionPackages generates both packages under names into one
// directory and returns it with the drawing package's module.
func writeTaggedUnionPackages(t *testing.T, names naming.Naming) (string, *ModuleOutput) {
	t.Helper()
	schema, geo := taggedUnionSchemas()
	dir := t.TempDir()
	geoOutput, err := Generate(geo, Options{SchemaName: "geo", Naming: names})
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteTypes(geoOutput, filepath.Join(dir, "geo")); err != nil {
		t.Fatal(err)
	}
	output, err := Generate(schema, Options{SchemaName: "drawing", Naming: names, Dependencies: map[string]*ir.Schema{"geo": geo}})
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteTypes(output, filepath.Join(dir, "drawing")); err != nil {
		t.Fatal(err)
	}
	return dir, output
}

func taggedUnionNaming(value string) naming.Naming {
	names := naming.Default()
	names.Python.TaggedUnionDecode = value
	return names
}

func readGenerated(t *testing.T, dir string, output *ModuleOutput, file string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "drawing", output.PythonModuleName, file))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestTaggedUnionDecodeText: under python.tagged_union_decode = "tag" a
// field of the discriminated union Shape, single, in a list, in a map and
// optional, has no read_union_field before-validator, and read_union_value
// takes the caller's strict, extra and context; the union Pet, which has no
// discriminator, keeps its before-validator. Under the default every field
// of a union the predicate reads keeps it.
func TestTaggedUnionDecodeText(t *testing.T) {
	dir, output := writeTaggedUnionPackages(t, taggedUnionNaming(naming.PythonTaggedUnionStructural))
	types := readGenerated(t, dir, output, "types.py")
	unions := readGenerated(t, dir, output, "unions.py")
	for _, want := range []string{
		`def _read_shape_union(`, `read_union_field("Shape", value, 0, False)`,
		`def _read_shapes_union(`, `read_union_field("Shape", value, 1, False)`,
		`def _read_by_name_union(`, `read_union_field("Shape", value, 0, True)`,
		`def _read_maybe_union(`, `def _read_pet_union(`,
	} {
		if !strings.Contains(types, want) {
			t.Errorf("structural: types.py lacks %s", want)
		}
	}
	if !strings.Contains(unions, "def read_union_value(name: str, value: Any) -> Any:") || strings.Contains(unions, "extra=extra") {
		t.Errorf("structural: read_union_value is not the predicate's:\n%s", unions)
	}

	dir, output = writeTaggedUnionPackages(t, taggedUnionNaming(naming.PythonTaggedUnionTag))
	types = readGenerated(t, dir, output, "types.py")
	unions = readGenerated(t, dir, output, "unions.py")
	for _, not := range []string{`read_union_field("Shape"`, `_read_shape_union`, `_read_shapes_union`, `_read_by_name_union`, `_read_maybe_union`} {
		if strings.Contains(types, not) {
			t.Errorf("tag: types.py still reads Shape before pydantic: %s", not)
		}
	}
	for _, want := range []string{`def _read_pet_union(`, `read_union_field("Pet", value, 0, False)`, `kind: Literal["circle"]`, `kind: Literal["square"]`} {
		if !strings.Contains(types, want) {
			t.Errorf("tag: types.py lacks %s", want)
		}
	}
	for _, want := range []string{
		"def read_union_value(name: str, value: Any, *, strict: bool = False, extra: Any = None, context: Any = None) -> Any:",
		"model_validate(value, strict=strict, extra=extra, context=context)",
		`Field(discriminator="kind")`,
	} {
		if !strings.Contains(unions, want) {
			t.Errorf("tag: unions.py lacks %s", want)
		}
	}
}

// taggedUnionScript runs against the drawing package under "tag": the tag
// picks Shape's member, pydantic validates it under the caller's settings
// (extra="forbid" refuses an unknown key in it, in a list item and in a map
// value), a NaN in its integer field is the member's finite_number error,
// an unknown or absent tag is refused, and read_union_value picks by the
// tag. Pet, which has no discriminator, is read by the predicate as before.
const taggedUnionScript = `
import importlib
import math
import sys

from pydantic import ValidationError

module = importlib.import_module(sys.argv[1])
unions = importlib.import_module(sys.argv[1] + ".unions")
Outer = module.Outer
base = {"shape": {"kind": "circle", "radius": 2}, "pet": {"meow": "hi"}}


def refused(data, **kwargs):
    try:
        Outer.model_validate(data, **kwargs)
    except ValidationError as err:
        return err
    raise AssertionError(f"accepted {data!r}")


outer = Outer.model_validate(base, strict=False)
assert type(outer.shape).__name__ == "Circle" and outer.shape.radius == 2, outer
outer = Outer.model_validate({**base, "shape": {"kind": "square", "side": 3}}, strict=False)
assert type(outer.shape).__name__ == "Square", outer
outer = Outer.from_dict({**base, "shape": {"kind": "square", "side": 3}})
assert type(outer.shape).__name__ == "Square", outer

# The caller's extra reaches the member, in a field, a list item and a map value.
for data, loc in (
    ({**base, "shape": {"kind": "circle", "radius": 2, "color": "red"}}, ("shape", "circle", "color")),
    ({**base, "shapes": [{"kind": "square", "side": 1, "color": "red"}]}, ("shapes", 0, "square", "color")),
    ({**base, "byName": {"a": {"kind": "square", "side": 1, "color": "red"}}}, ("byName", "a", "square", "color")),
    ({**base, "maybe": {"kind": "square", "side": 1, "color": "red"}}, ("maybe", "square", "color")),
):
    err = refused(data, strict=False, extra="forbid")
    assert [(e["type"], e["loc"]) for e in err.errors()] == [("extra_forbidden", loc)], err.errors()
# Without extra, the member's config ignores the key.
outer = Outer.model_validate({**base, "shape": {"kind": "circle", "radius": 2, "color": "red"}}, strict=False)
assert type(outer.shape).__name__ == "Circle", outer

# A NaN or an infinity is the member's own error, not "no member reads the
# payload"; a bool is the member's to read, which strict refuses.
for bad in (math.nan, math.inf):
    err = refused({**base, "shape": {"kind": "circle", "radius": bad}}, strict=False)
    assert "no member" not in str(err), err
    assert [(e["type"], e["loc"]) for e in err.errors()] == [("finite_number", ("shape", "circle", "radius"))], err.errors()
err = refused({**base, "shape": {"kind": "circle", "radius": True}}, strict=True)
assert [(e["type"], e["loc"]) for e in err.errors()] == [("int_type", ("shape", "circle", "radius"))], err.errors()

# An unknown or absent tag is refused.
err = refused({**base, "shape": {"kind": "triangle", "radius": 2}}, strict=False)
assert err.errors()[0]["type"] == "union_tag_invalid", err.errors()
err = refused({**base, "shape": {"radius": 2}}, strict=False)
assert err.errors()[0]["type"] == "union_tag_not_found", err.errors()

# Lists, maps and an optional field pick by the tag too.
outer = Outer.model_validate({
    **base,
    "shapes": [{"kind": "square", "side": 1}, {"kind": "circle", "radius": 1}],
    "byName": {"a": {"kind": "square", "side": 1}},
    "maybe": None,
}, strict=False)
assert [type(s).__name__ for s in outer.shapes] == ["Square", "Circle"], outer.shapes
assert type(outer.by_name["a"]).__name__ == "Square" and outer.maybe is None, outer
assert Outer.model_validate(outer.to_json_dict()) == outer

# A union another package declares picks by its tag, under the caller's extra.
outer = Outer.model_validate({**base, "place": {"kind": "area", "name": "park"}}, strict=False)
assert type(outer.place).__name__ == "Area", outer
err = refused({**base, "place": {"kind": "point", "x": 1, "y": 2}}, strict=False, extra="forbid")
assert [(e["type"], e["loc"]) for e in err.errors()] == [("extra_forbidden", ("place", "point", "y"))], err.errors()

# A union with no discriminator is read by the predicate, as under the default.
outer = Outer.model_validate({**base, "pet": {"bark": "woof"}}, strict=False)
assert type(outer.pet).__name__ == "Dog", outer
err = refused({**base, "pet": {"meow": 1}}, strict=False)
assert "no member of Pet reads the payload" in str(err), err

# read_union_value picks by the tag and validates under the caller's settings.
assert type(unions.read_union_value("Shape", {"kind": "square", "side": 1})).__name__ == "Square"
try:
    unions.read_union_value("Shape", {"kind": "square", "side": 1, "color": "red"}, extra="forbid")
    raise AssertionError("read_union_value ignored extra")
except ValidationError as err:
    assert err.errors()[0]["type"] == "extra_forbidden", err.errors()
try:
    unions.read_union_value("Shape", {"kind": "circle", "radius": math.nan})
    raise AssertionError("read_union_value read a NaN")
except ValidationError as err:
    assert err.errors()[0]["type"] == "finite_number", err.errors()
for payload in ({"kind": "triangle"}, {"side": 1}):
    try:
        unions.read_union_value("Shape", payload)
        raise AssertionError(f"read_union_value read {payload!r}")
    except ValidationError:
        raise
    except ValueError as err:
        assert "no member of Shape reads the payload" in str(err), err
assert type(unions.read_union_value("Pet", {"bark": "woof"})).__name__ == "Dog"
`

// structuralUnionScript runs the same payloads against the drawing package
// under the default: the predicate reads Shape before pydantic, so the
// caller's extra does not reach the member and a NaN reads as no member.
const structuralUnionScript = `
import importlib
import math
import sys

from pydantic import ValidationError

module = importlib.import_module(sys.argv[1])
Outer = module.Outer
base = {"shape": {"kind": "circle", "radius": 2}, "pet": {"meow": "hi"}}

outer = Outer.model_validate({**base, "shape": {"kind": "circle", "radius": 2, "color": "red"}}, strict=False, extra="forbid")
assert type(outer.shape).__name__ == "Circle", outer
try:
    Outer.model_validate({**base, "shape": {"kind": "circle", "radius": math.nan}}, strict=False)
    raise AssertionError("read a NaN")
except ValidationError as err:
    assert "no member of Shape reads the payload" in str(err), err
outer = Outer.model_validate({**base, "shape": {"kind": "square", "side": 3}}, strict=False)
assert type(outer.shape).__name__ == "Square", outer
`

// TestTaggedUnionDecodeRuns runs the generated packages under both values
// of python.tagged_union_decode.
func TestTaggedUnionDecodeRuns(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping generated-package run in -short mode")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 unavailable")
	}
	if err := exec.Command(python, "-c", "import pydantic").Run(); err != nil {
		t.Skip("pydantic unavailable")
	}
	for _, tc := range []struct{ value, script string }{
		{naming.PythonTaggedUnionTag, taggedUnionScript},
		{naming.PythonTaggedUnionStructural, structuralUnionScript},
	} {
		t.Run(tc.value, func(t *testing.T) {
			dir, output := writeTaggedUnionPackages(t, taggedUnionNaming(tc.value))
			command := exec.Command(python, "-B", "-c", tc.script, output.PythonModuleName)
			command.Env = append(os.Environ(), "PYTHONPATH="+strings.Join([]string{filepath.Join(dir, "drawing"), filepath.Join(dir, "geo")}, string(os.PathListSeparator)))
			if out, err := command.CombinedOutput(); err != nil {
				t.Fatalf("generated package under %s: %v\n%s", tc.value, err, out)
			}
		})
	}
}
