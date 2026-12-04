package typegen

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// enumJSONOutput generates a module of one enum, Stage, and a type Task
// that holds it: required, optional, required with a @default, and in a
// list. Board holds a Task.
func enumJSONOutput(t *testing.T, n naming.Naming) *ModuleOutput {
	t.Helper()
	draft := "draft"
	schema := ir.NewSchema("enum-json", ir.SchemaKindGeneral)
	schema.Enums["Stage"] = &ir.EnumDef{Name: "Stage", Values: []ir.EnumValueDef{
		{Name: "Draft", SerializedAs: "draft"},
		{Name: "Done", SerializedAs: "done"},
	}}
	schema.Types["Task"] = &ir.TypeDef{Name: "Task", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		{Name: "stage", TypeRef: ir.TypeRef{Name: "Stage"}, Required: true},
		{Name: "next", TypeRef: ir.TypeRef{Name: "Stage"}},
		{Name: "start", TypeRef: ir.TypeRef{Name: "Stage"}, Required: true, Default: &draft},
		{Name: "history", TypeRef: ir.TypeRef{Name: "Stage", IsArray: true}, Required: true},
	}}
	schema.Types["Board"] = &ir.TypeDef{Name: "Board", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "task", TypeRef: ir.TypeRef{Name: "Task"}, Required: true},
	}}
	output, err := Generate(schema, Options{
		SchemaName: schema.Name,
		ModulePath: "example.com/schemas/types/go/enum-json",
		Naming:     n,
	})
	if err != nil {
		t.Fatal(err)
	}
	return output
}

// writeEnumJSONModule writes the module and returns its directory.
func writeEnumJSONModule(t *testing.T, n naming.Naming) string {
	t.Helper()
	dir := t.TempDir()
	if err := WriteTypes(enumJSONOutput(t, n), dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

func readModuleFile(t *testing.T, dir, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestEnumKeysWrittenAtTheirDefaultsChangeNothing: a [go] table that sets
// go.enum_json = "strict" and go.required_enum_omitzero = "on" writes the
// files a table without them writes, byte for byte.
func TestEnumKeysWrittenAtTheirDefaultsChangeNothing(t *testing.T) {
	core := writeEnumJSONModule(t, naming.Naming{})
	stated := writeEnumJSONModule(t, naming.Naming{Go: naming.GoConfig{EnumJSON: naming.GoEnumJSONStrict, RequiredEnumOmitZero: naming.GoOn}})
	for _, name := range []string{"enums.go", "types.go", "scalars.go"} {
		if got, want := readModuleFile(t, stated, name), readModuleFile(t, core, name); got != want {
			t.Errorf("%s differs with the enum keys written at their defaults", name)
		}
	}
	enums := readModuleFile(t, core, "enums.go")
	for _, want := range []string{
		"func (e *Stage) UnmarshalJSON(data []byte) error {",
		"func(s string) bool { return Stage(s).IsValid() }",
		"func unmarshalEnumJSON(",
	} {
		if !strings.Contains(enums, want) {
			t.Errorf("enums.go does not hold %q by default", want)
		}
	}
	if !strings.Contains(readModuleFile(t, core, "types.go"), "Stage Stage `json:\"stage,omitzero\"`") {
		t.Error("a required enum is not tagged omitzero by default")
	}
}

// TestLenientEnumJSONWritesNoDecoder: go.enum_json = "lenient" writes no
// UnmarshalJSON and no unmarshalEnumJSON, and the imports only they use,
// and keeps every other method of the enum.
func TestLenientEnumJSONWritesNoDecoder(t *testing.T) {
	core := parseGoFile(t, filepath.Join(writeEnumJSONModule(t, naming.Naming{}), "enums.go"))
	lenient := parseGoFile(t, filepath.Join(writeEnumJSONModule(t, naming.Naming{Go: naming.GoConfig{EnumJSON: naming.GoEnumJSONLenient}}), "enums.go"))
	wantMethods := slices.DeleteFunc(slices.Clone(core.methods["Stage"]), func(m string) bool { return m == "UnmarshalJSON" })
	if len(wantMethods) != len(core.methods["Stage"])-1 {
		t.Fatalf("the core's Stage has no UnmarshalJSON: %v", core.methods["Stage"])
	}
	if !slices.Equal(lenient.methods["Stage"], wantMethods) {
		t.Errorf("lenient Stage methods = %v, want %v", lenient.methods["Stage"], wantMethods)
	}
	if slices.Contains(lenient.funcs, "unmarshalEnumJSON") {
		t.Error("lenient enums.go declares unmarshalEnumJSON")
	}
	for _, path := range []string{"bytes", "encoding/json", "errors", "reflect", "strconv"} {
		if slices.Contains(lenient.imports, path) {
			t.Errorf("lenient enums.go imports %s", path)
		}
	}
	if !strings.Contains(lenient.source, "Stage_Done Stage = \"done\"") {
		t.Error("lenient enums.go does not declare the members")
	}
}

// TestLenientEnumJSONReachesTheEnumsPackage: with go.enums_package = "on"
// the enums package declares the enums, and under "lenient" it writes no
// decoder either; enums.go of the types package holds aliases alone.
func TestLenientEnumJSONReachesTheEnumsPackage(t *testing.T) {
	dir := t.TempDir()
	n := naming.Naming{Go: naming.GoConfig{EnumsPackage: naming.GoOn, EnumJSON: naming.GoEnumJSONLenient}}
	if err := WriteTypes(enumJSONOutput(t, n), dir); err != nil {
		t.Fatal(err)
	}
	pkg := parseGoFile(t, filepath.Join(dir, EnumsPackageDir, "enums.go"))
	if len(pkg.methods["Stage"]) == 0 {
		t.Fatal("the enums package declares no method of Stage")
	}
	if slices.Contains(pkg.methods["Stage"], "UnmarshalJSON") || slices.Contains(pkg.funcs, "unmarshalEnumJSON") {
		t.Errorf("the enums package writes a decoder under lenient: %v %v", pkg.methods["Stage"], pkg.funcs)
	}
	if slices.Contains(pkg.imports, "reflect") {
		t.Error("the enums package imports reflect under lenient")
	}
	types := parseGoFile(t, filepath.Join(dir, "enums.go"))
	if alias := types.types["Stage"]; !alias || len(types.methods) != 0 || len(types.funcs) != 0 {
		t.Errorf("enums.go of the types package is not aliases alone: alias %t, methods %v, funcs %v", alias, types.methods, types.funcs)
	}

	strict := t.TempDir()
	if err := WriteTypes(enumJSONOutput(t, naming.Naming{Go: naming.GoConfig{EnumsPackage: naming.GoOn}}), strict); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(parseGoFile(t, filepath.Join(strict, EnumsPackageDir, "enums.go")).methods["Stage"], "UnmarshalJSON") {
		t.Error("the enums package writes no UnmarshalJSON under strict")
	}
}

// TestRequiredEnumOmitZeroOffTagsNoOption: go.required_enum_omitzero =
// "off" tags a required enum with neither omitzero nor omitempty, leaves
// the optional enum, the list and the defaulted enum's tags as the type
// gives them, and makes the enum's decoder take "" as unset.
func TestRequiredEnumOmitZeroOffTagsNoOption(t *testing.T) {
	dir := writeEnumJSONModule(t, naming.Naming{Go: naming.GoConfig{RequiredEnumOmitZero: naming.GoOff}})
	types := readModuleFile(t, dir, "types.go")
	for _, want := range []string{
		"Stage Stage `json:\"stage\"`",
		"Start Stage `json:\"start\"`",
		"Next *Stage `json:\"next,omitempty\"`",
		"History []Stage `json:\"history\"`",
	} {
		if !strings.Contains(types, want) {
			t.Errorf("types.go does not hold %s", want)
		}
	}
	if strings.Contains(types, "`json:\"stage,omit") {
		t.Error("a required enum keeps an omit option under off")
	}
	enums := readModuleFile(t, dir, "enums.go")
	if !strings.Contains(enums, "func(s string) bool { return s == \"\" || Stage(s).IsValid() }") {
		t.Error("the enum's decoder does not take \"\" as unset under off")
	}
}

// enumJSONRunHead is the head of each generated test: a Task with an
// off-list stage and the other fields set.
const enumJSONRunHead = `package types

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

var _ = errors.As
var _ = reflect.TypeFor[Stage]
var _ = strings.Contains

const offList = ` + "`" + `{"id":"t1","stage":"full_sync_only","start":"draft","history":["publish_proposal"]}` + "`" + `
const empty = ` + "`" + `{"id":"t2","stage":"","start":"draft","history":[]}` + "`" + `
`

// TestStrictEnumJSONRunRefuses runs the default: the enum's decoder and the
// strict decoders refuse an off-list string and "", and an unset required
// enum is left out of the JSON.
func TestStrictEnumJSONRunRefuses(t *testing.T) {
	code := enumJSONRunHead + `
func TestStrict(t *testing.T) {
	for _, payload := range []string{offList, empty} {
		if err := json.Unmarshal([]byte(payload), new(Task)); err == nil {
			t.Errorf("json.Unmarshal takes %s", payload)
		}
		if _, err := TaskFromJSON([]byte(payload)); err == nil {
			t.Errorf("TaskFromJSON takes %s", payload)
		}
	}
	var stage Stage
	if err := json.Unmarshal([]byte(` + "`" + `"api_key"` + "`" + `), &stage); err == nil {
		t.Error("a bare Stage takes an off-list string")
	}
	unset, err := json.Marshal(&Task{Id: "t3"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(unset), ` + "`" + `"stage"` + "`" + `) {
		t.Errorf("an unset required enum is written: %s", unset)
	}
}
`
	runGeneratedModuleTest(t, enumJSONOutput(t, naming.Naming{}), "enum_json_strict", code)
}

// TestLenientEnumJSONRunTakesAnyString runs go.enum_json = "lenient":
// json.Unmarshal and the strict decoders take an off-list string and "",
// the value round-trips, Validate still reports it, null leaves the value
// as it was, and a value that is not a string is the
// *json.UnmarshalTypeError encoding/json gives a string type, with and
// without go.enums_package.
func TestLenientEnumJSONRunTakesAnyString(t *testing.T) {
	code := enumJSONRunHead + `
func TestLenient(t *testing.T) {
	var task Task
	if err := json.Unmarshal([]byte(offList), &task); err != nil {
		t.Fatalf("json.Unmarshal refuses an off-list string: %v", err)
	}
	if task.Stage != "full_sync_only" || len(task.History) != 1 || task.History[0] != "publish_proposal" {
		t.Fatalf("decoded %+v, want the off-list strings", task)
	}
	again, err := json.Marshal(&task)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(again), ` + "`" + `"stage":"full_sync_only"` + "`" + `) || !strings.Contains(string(again), ` + "`" + `"history":["publish_proposal"]` + "`" + `) {
		t.Fatalf("the off-list strings do not round-trip: %s", again)
	}
	errs := task.Validate()
	if errs["stage"] == nil || errs["history[0]"] == nil && errs["history"] == nil {
		t.Fatalf("Validate does not report the off-list strings: %v", errs)
	}
	if ok, _ := task.Stage.Validate(); ok || task.Stage.IsValid() {
		t.Error("Stage.Validate or IsValid takes an off-list string")
	}

	strict, err := TaskFromJSON([]byte(offList))
	if err != nil {
		t.Fatalf("TaskFromJSON refuses an off-list string: %v", err)
	}
	if strict.Stage != "full_sync_only" {
		t.Fatalf("TaskFromJSON decoded stage %q", strict.Stage)
	}
	if _, err := TaskFromYAML([]byte("id: t1\nstage: api_key\nstart: draft\nhistory: []\n")); err != nil {
		t.Fatalf("TaskFromYAML refuses an off-list string: %v", err)
	}

	var blank Task
	if err := json.Unmarshal([]byte(empty), &blank); err != nil {
		t.Fatalf("json.Unmarshal refuses \"\": %v", err)
	}
	if blank.Stage != "" {
		t.Fatalf("\"\" decoded as %q", blank.Stage)
	}
	if blank.Validate()["stage"] == nil {
		t.Fatal("Validate does not report an empty required enum")
	}
	if _, err := TaskFromJSON([]byte(empty)); err != nil {
		t.Fatalf("TaskFromJSON refuses \"\": %v", err)
	}

	stage := Stage_Done
	if err := json.Unmarshal([]byte("null"), &stage); err != nil || stage != Stage_Done {
		t.Fatalf("null gave %q, %v; want the value left as it was", stage, err)
	}
	err = json.Unmarshal([]byte(` + "`" + `{"id":"t4","stage":5}` + "`" + `), new(Task))
	var typeErr *json.UnmarshalTypeError
	if !errors.As(err, &typeErr) || typeErr.Type != reflect.TypeFor[Stage]() || typeErr.Value != "number" || typeErr.Field != "stage" {
		t.Fatalf("a number gave %#v, want the *json.UnmarshalTypeError of a string type", err)
	}
	type plain string
	var want *json.UnmarshalTypeError
	errors.As(json.Unmarshal([]byte("5"), new(plain)), &want)
	var got *json.UnmarshalTypeError
	errors.As(json.Unmarshal([]byte("5"), new(Stage)), &got)
	if got == nil || want == nil || got.Value != want.Value || got.Type.Kind() != want.Type.Kind() {
		t.Fatalf("a number into Stage gave %#v, a plain string type %#v", got, want)
	}
}
`
	runGeneratedModuleTest(t, enumJSONOutput(t, naming.Naming{Go: naming.GoConfig{EnumJSON: naming.GoEnumJSONLenient}}), "enum_json_lenient", code)
	// The enums package declares the enums the types package aliases; the
	// same code runs against them.
	runGeneratedModuleTestWith(t, splitScalarLibrary(t, testpaths.Local(t)), enumJSONOutput(t, naming.Naming{Go: naming.GoConfig{EnumJSON: naming.GoEnumJSONLenient, EnumsPackage: naming.GoOn}}), "enum_json_lenient_package", code)
}

// TestRequiredEnumOmitZeroOffRunWritesEmpty runs go.required_enum_omitzero
// = "off": an unset required enum is written as "" and decodes back, a
// nested object with one survives the trip, Validate names it as required,
// and the decoder still refuses an off-list string.
func TestRequiredEnumOmitZeroOffRunWritesEmpty(t *testing.T) {
	code := enumJSONRunHead + `
func TestOff(t *testing.T) {
	unset, err := json.Marshal(&Task{Id: "t1"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(unset), ` + "`" + `"stage":""` + "`" + `) || !strings.Contains(string(unset), ` + "`" + `"start":""` + "`" + `) {
		t.Fatalf("an unset required enum is not written as \"\": %s", unset)
	}
	if strings.Contains(string(unset), ` + "`" + `"next"` + "`" + `) {
		t.Fatalf("an unset optional enum is written: %s", unset)
	}
	var back Task
	if err := json.Unmarshal(unset, &back); err != nil {
		t.Fatalf("Go does not decode what it encodes: %s: %v", unset, err)
	}
	if back.Stage != "" || back.Start != "" {
		t.Fatalf("decoded stage %q, start %q; want unset", back.Stage, back.Start)
	}
	if errs := back.Validate(); errs["stage"] == nil {
		t.Fatalf("Validate does not name the unset required enum: %v", errs)
	}
	if _, err := TaskFromJSON(unset); err != nil {
		t.Fatalf("TaskFromJSON does not decode what Go encodes: %s: %v", unset, err)
	}
	board, err := json.Marshal(&Board{Task: Task{Id: "t2"}})
	if err != nil {
		t.Fatal(err)
	}
	var boardBack Board
	if err := json.Unmarshal(board, &boardBack); err != nil || boardBack.Task.Id != "t2" {
		t.Fatalf("a nested object with an unset enum does not survive: %s: %v", board, err)
	}
	if err := json.Unmarshal([]byte(offList), new(Task)); err == nil {
		t.Fatal("the decoder takes an off-list string")
	}
}
`
	runGeneratedModuleTest(t, enumJSONOutput(t, naming.Naming{Go: naming.GoConfig{RequiredEnumOmitZero: naming.GoOff}}), "enum_omitzero_off", code)
}
