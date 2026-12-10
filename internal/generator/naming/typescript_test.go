package naming

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestTheTypeScriptTable: a file without it, and a zero Naming filled by
// OrDefault, carry the core's TypeScript output; a file sets each key; and
// a value a key does not take fails the load, naming the key and its
// values.
func TestTheTypeScriptTable(t *testing.T) {
	n, err := Parse([]byte("npm_scope = \"@x\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	off := TypeScriptConfig{LimitConstants: TypeScriptOff, UnionValidatorModules: TypeScriptOff, EnumTextConstants: TypeScriptOff, SDKOperationPermissions: TypeScriptOff, SDKDecodeInPlace: TypeScriptOff, YAMLPackage: TypeScriptYAMLPackageJSYAML, TaggedUnionDecode: TypeScriptTaggedUnionStructural, UnknownUnionMember: TypeScriptUnknownUnionMemberThrow, JSONListNullElements: TypeScriptJSONListNullRefuse}
	for name, got := range map[string]Naming{"a parsed file": n, "a zero Naming": (Naming{}).OrDefault(), "Default()": Default()} {
		if got.TypeScript != off {
			t.Errorf("%s: [typescript] = %+v, want %+v", name, got.TypeScript, off)
		}
		if ts := got.TypeScript; ts.WritesLimitConstants() || ts.WritesUnionValidatorModules() || ts.WritesEnumTextConstants() || ts.WritesSDKOperationPermissions() {
			t.Errorf("%s: WritesLimitConstants() %t, WritesUnionValidatorModules() %t, WritesEnumTextConstants() %t, WritesSDKOperationPermissions() %t; want all false",
				name, ts.WritesLimitConstants(), ts.WritesUnionValidatorModules(), ts.WritesEnumTextConstants(), ts.WritesSDKOperationPermissions())
		}
		if got.TypeScript.DecodesSDKResponsesInPlace() {
			t.Errorf("%s: DecodesSDKResponsesInPlace() is true without the key", name)
		}
		// No yaml_package is js-yaml, which writes no validators/yaml.ts.
		if got.TypeScript.WritesYAMLModule() {
			t.Errorf("%s: WritesYAMLModule() is true without the key", name)
		}
		// No hono_version is the version the generator is checked against.
		if version := got.TypeScript.HonoVersionOr("4.13.8"); version != "4.13.8" {
			t.Errorf("%s: HonoVersionOr(4.13.8) = %q, want the generator's", name, version)
		}
	}

	n, err = Parse([]byte("[typescript]\nlimit_constants = \"on\"\nunion_validator_modules = \"on\"\nenum_text_constants = \"on\"\nsdk_operation_permissions = \"on\"\nsdk_decode_in_place = \"on\"\nhono_version = \"4.13.22\"\nyaml_package = \"yaml\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	if want := (TypeScriptConfig{LimitConstants: TypeScriptOn, UnionValidatorModules: TypeScriptOn, EnumTextConstants: TypeScriptOn, SDKOperationPermissions: TypeScriptOn, SDKDecodeInPlace: TypeScriptOn, HonoVersion: "4.13.22", YAMLPackage: TypeScriptYAMLPackageYAML, TaggedUnionDecode: TypeScriptTaggedUnionStructural, UnknownUnionMember: TypeScriptUnknownUnionMemberThrow, JSONListNullElements: TypeScriptJSONListNullRefuse}); n.TypeScript != want {
		t.Errorf("[typescript] = %+v, want %+v", n.TypeScript, want)
	}
	if ts := n.TypeScript; !ts.WritesLimitConstants() || !ts.WritesUnionValidatorModules() || !ts.WritesEnumTextConstants() || !ts.WritesSDKOperationPermissions() {
		t.Errorf("WritesLimitConstants() %t, WritesUnionValidatorModules() %t, WritesEnumTextConstants() %t, WritesSDKOperationPermissions() %t; want all true",
			ts.WritesLimitConstants(), ts.WritesUnionValidatorModules(), ts.WritesEnumTextConstants(), ts.WritesSDKOperationPermissions())
	}
	if !n.TypeScript.DecodesSDKResponsesInPlace() {
		t.Error(`DecodesSDKResponsesInPlace() is false with sdk_decode_in_place = "on"`)
	}
	if version := n.TypeScript.HonoVersionOr("4.13.8"); version != "4.13.22" {
		t.Errorf("HonoVersionOr(4.13.8) = %q, want the file's 4.13.22", version)
	}
	if !n.TypeScript.WritesYAMLModule() {
		t.Error(`WritesYAMLModule() is false with yaml_package = "yaml"`)
	}
	// The default written out is the default.
	n, err = Parse([]byte("[typescript]\nyaml_package = \"js-yaml\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	if n.TypeScript != off || n.TypeScript.WritesYAMLModule() {
		t.Errorf("[typescript] = %+v with yaml_package = \"js-yaml\", want the defaults", n.TypeScript)
	}
	// One key set leaves the others at their defaults, and the [go] key of
	// the same name is its own.
	n, err = Parse([]byte("[typescript]\nlimit_constants = \"on\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	if ts := n.TypeScript; !ts.WritesLimitConstants() || ts.WritesUnionValidatorModules() || ts.WritesEnumTextConstants() || ts.WritesSDKOperationPermissions() || n.Go.WritesLimitConstants() {
		t.Errorf("[typescript] = %+v, go.limit_constants = %q; want limit_constants alone on", n.TypeScript, n.Go.LimitConstants)
	}

	for _, tc := range []struct{ file, want string }{
		{"[typescript]\nlimit_constants = \"yes\"\n", `typescript.limit_constants is "yes": use "on" or "off"`},
		{"[typescript]\nunion_validator_modules = \"true\"\n", `typescript.union_validator_modules is "true": use "on" or "off"`},
		{"[typescript]\nenum_text_constants = \"always\"\n", `typescript.enum_text_constants is "always": use "on" or "off"`},
		{"[typescript]\nsdk_operation_permissions = \"1\"\n", `typescript.sdk_operation_permissions is "1": use "on" or "off"`},
		{"[typescript]\nsdk_decode_in_place = \"copy\"\n", `typescript.sdk_decode_in_place is "copy": use "on" or "off"`},
		{"[typescript]\nunion_modules = \"on\"\n", "union_modules"},
		{"[typescript]\nyaml_package = \"on\"\n", `typescript.yaml_package is "on": use "js-yaml" or "yaml"`},
		{"[typescript]\nyaml_package = \"yaml@2\"\n", `typescript.yaml_package is "yaml@2": use "js-yaml" or "yaml"`},
		// A range, a tag, a prerelease and a partial version are no release
		// version.
		{"[typescript]\nhono_version = \"^4.13.8\"\n", `typescript.hono_version is "^4.13.8": use a release version`},
		{"[typescript]\nhono_version = \"latest\"\n", `typescript.hono_version is "latest"`},
		{"[typescript]\nhono_version = \"4.13.8-rc.1\"\n", `typescript.hono_version is "4.13.8-rc.1"`},
		{"[typescript]\nhono_version = \"4.13\"\n", `typescript.hono_version is "4.13"`},
		{"[typescript]\nhono_version = \"04.13.8\"\n", `typescript.hono_version is "04.13.8"`},
	} {
		_, err := Parse([]byte(tc.file), "superschematic.toml")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: err = %v, want it to hold %q", tc.file, err, tc.want)
		}
	}
}

// TestTheDefaultFileWritesTheTypeScriptTable: the naming file at the
// repository root, which lists every key at its default, lists the
// [typescript] table's.
func TestTheDefaultFileWritesTheTypeScriptTable(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", FileName))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "\n[typescript]\nlimit_constants = \"off\"\nunion_validator_modules = \"off\"\nenum_text_constants = \"off\"\nsdk_operation_permissions = \"off\"\nsdk_decode_in_place = \"off\"\nhono_version = \"\"\nyaml_package = \"js-yaml\"\ntagged_union_decode = \"structural\"\nunknown_union_member = \"throw\"\njson_list_null_elements = \"refuse\"\n") {
		t.Errorf("%s does not write the [typescript] table's keys at their defaults", FileName)
	}
	n, err := Parse(data, FileName)
	if err != nil {
		t.Fatal(err)
	}
	if n.TypeScript != defaultTypeScriptConfig() {
		t.Errorf("[typescript] = %+v, want %+v", n.TypeScript, defaultTypeScriptConfig())
	}
}

// TestTheTypeScriptUnionKeys: typescript.tagged_union_decode is
// "structural" and typescript.unknown_union_member "throw", the core's
// union parsers, in a file without them, a zero Naming and a file that
// writes the defaults out; a file sets "tag" and "pass_through", each
// apart from the other and from go.tagged_union_decode; and any other value
// fails the load, naming the key and its values.
func TestTheTypeScriptUnionKeys(t *testing.T) {
	for _, file := range []string{
		"npm_scope = \"@x\"\n",
		"[typescript]\ntagged_union_decode = \"structural\"\nunknown_union_member = \"throw\"\njson_list_null_elements = \"refuse\"\n",
	} {
		n, err := Parse([]byte(file), "test")
		if err != nil {
			t.Fatal(err)
		}
		if n.TypeScript != defaultTypeScriptConfig() || n.TypeScript.DecodesTaggedUnionsByTag() || n.TypeScript.PassesUnknownUnionMembersThrough() {
			t.Errorf("%q: [typescript] = %+v, want the defaults", file, n.TypeScript)
		}
	}
	if ts := (Naming{}).OrDefault().TypeScript; ts.TaggedUnionDecode != TypeScriptTaggedUnionStructural || ts.UnknownUnionMember != TypeScriptUnknownUnionMemberThrow {
		t.Errorf("a zero Naming filled by OrDefault has tagged_union_decode %q, unknown_union_member %q", ts.TaggedUnionDecode, ts.UnknownUnionMember)
	}
	n, err := Parse([]byte("[typescript]\ntagged_union_decode = \"tag\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	want := defaultTypeScriptConfig()
	want.TaggedUnionDecode = TypeScriptTaggedUnionTag
	if n.TypeScript != want || !n.TypeScript.DecodesTaggedUnionsByTag() || n.TypeScript.PassesUnknownUnionMembersThrough() || n.Go.DecodesTaggedUnionsByTag() {
		t.Errorf("[typescript] = %+v, go.tagged_union_decode = %q; want tagged_union_decode alone \"tag\"", n.TypeScript, n.Go.TaggedUnionDecode)
	}
	n, err = Parse([]byte("[typescript]\nunknown_union_member = \"pass_through\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	want = defaultTypeScriptConfig()
	want.UnknownUnionMember = TypeScriptUnknownUnionMemberPassThrough
	if n.TypeScript != want || !n.TypeScript.PassesUnknownUnionMembersThrough() || n.TypeScript.DecodesTaggedUnionsByTag() {
		t.Errorf("[typescript] = %+v, want unknown_union_member alone \"pass_through\"", n.TypeScript)
	}
	for _, tc := range []struct{ file, want string }{
		{"[typescript]\ntagged_union_decode = \"on\"\n", `typescript.tagged_union_decode is "on": use "structural" or "tag"`},
		{"[typescript]\ntagged_union_decode = \"Tag\"\n", `typescript.tagged_union_decode is "Tag": use "structural" or "tag"`},
		{"[typescript]\nunknown_union_member = \"pass-through\"\n", `typescript.unknown_union_member is "pass-through": use "throw" or "pass_through"`},
		{"[typescript]\nunknown_union_member = \"keep\"\n", `typescript.unknown_union_member is "keep": use "throw" or "pass_through"`},
	} {
		_, err := Parse([]byte(tc.file), "superschematic.toml")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: err = %v, want it to hold %q", tc.file, err, tc.want)
		}
	}
}

func TestTheTypeScriptJSONListNullElementsKey(t *testing.T) {
	for _, file := range []string{
		"npm_scope = \"@x\"\n",
		"[typescript]\njson_list_null_elements = \"refuse\"\n",
	} {
		n, err := Parse([]byte(file), "test")
		if err != nil {
			t.Fatal(err)
		}
		if n.TypeScript != defaultTypeScriptConfig() || n.TypeScript.KeepsNullJSONListElements() {
			t.Errorf("%q: [typescript] = %+v, want default refuse", file, n.TypeScript)
		}
	}
	n, err := Parse([]byte("[typescript]\njson_list_null_elements = \"keep\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	want := defaultTypeScriptConfig()
	want.JSONListNullElements = TypeScriptJSONListNullKeep
	if n.TypeScript != want || !n.TypeScript.KeepsNullJSONListElements() || n.Go.KeepsNullJSONListElements() {
		t.Errorf("[typescript] = %+v, go.json_list_null_elements = %q; want typescript alone keep", n.TypeScript, n.Go.JSONListNullElements)
	}
	for _, tc := range []struct{ file, want string }{
		{"[typescript]\njson_list_null_elements = \"on\"\n", `typescript.json_list_null_elements is "on": use "refuse" or "keep"`},
		{"[typescript]\njson_list_null_elements = \"Keep\"\n", `typescript.json_list_null_elements is "Keep": use "refuse" or "keep"`},
	} {
		_, err := Parse([]byte(tc.file), "superschematic.toml")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: err = %v, want it to hold %q", tc.file, err, tc.want)
		}
	}
}
