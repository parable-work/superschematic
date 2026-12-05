package naming

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestTheGoTableDefaultsToTheCore: a file without it, and a zero Naming
// filled by OrDefault, carry the core's Go output.
func TestTheGoTableDefaultsToTheCore(t *testing.T) {
	n, err := Parse([]byte("npm_scope = \"@x\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]Naming{"a parsed file": n, "a zero Naming": (Naming{}).OrDefault()} {
		if got.Go != defaultGoConfig() {
			t.Errorf("%s: [go] = %+v, want %+v", name, got.Go, defaultGoConfig())
		}
	}
}

// TestParseReadsTheGoTable reads every key.
func TestParseReadsTheGoTable(t *testing.T) {
	n, err := Parse([]byte(`[go]
limit_constants = "on"
optional_zero = "keep"
env_number_scalars = "strconv"
orm_relation_filter_suffix = "Where"
orm_default_selection = "own"
orm_find_total = "with_total"
enum_text_methods = "on"
enums_package = "on"
enum_json = "lenient"
required_enum_omitzero = "off"
`), "test")
	if err != nil {
		t.Fatal(err)
	}
	want := defaultGoConfig()
	want.EnumsPackage = GoOn
	want.EnumJSON = GoEnumJSONLenient
	want.RequiredEnumOmitZero = GoOff
	want.LimitConstants = GoOn
	want.OptionalZero = GoOptionalKeep
	want.EnvNumberScalars = GoEnvStrconv
	want.ORMRelationFilterSuffix = "Where"
	want.ORMDefaultSelection = GoSelectOwn
	want.ORMFindTotal = GoFindTotalWithTotal
	want.EnumTextMethods = GoOn
	if n.Go != want {
		t.Errorf("[go] = %+v, want %+v", n.Go, want)
	}
	if !n.Go.WritesLimitConstants() || !n.Go.KeepsOptionalZero() || !n.Go.ParsesEnvNumbersWithStrconv() {
		t.Errorf("WritesLimitConstants() %t, KeepsOptionalZero() %t, ParsesEnvNumbersWithStrconv() %t; want all true",
			n.Go.WritesLimitConstants(), n.Go.KeepsOptionalZero(), n.Go.ParsesEnvNumbersWithStrconv())
	}
}

// TestTheEnumsPackageKey: go.enums_package is off unless the file turns it
// on, and the validation package the enums package imports is the scalar
// library's, under the module the file names.
func TestTheEnumsPackageKey(t *testing.T) {
	for file, want := range map[string]bool{
		"npm_scope = \"@x\"\n":               false,
		"[go]\nenum_text_methods = \"on\"\n": false,
		"[go]\nenums_package = \"off\"\n":    false,
		"[go]\nenums_package = \"on\"\n":     true,
	} {
		n, err := Parse([]byte(file), "test")
		if err != nil {
			t.Fatalf("%q: %v", file, err)
		}
		if got := n.Go.WritesEnumsPackage(); got != want {
			t.Errorf("%q: WritesEnumsPackage() = %t, want %t", file, got, want)
		}
	}
	if got, want := Default().ScalarGoValidationPackage(), Default().ScalarGoModule+"/validation"; got != want {
		t.Errorf("the default validation package is %q, want %q", got, want)
	}
	n, err := Parse([]byte("scalar_go_module = \"example.com/scalars\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	if got := n.ScalarGoValidationPackage(); got != "example.com/scalars/validation" {
		t.Errorf("the validation package is %q, want example.com/scalars/validation", got)
	}
}

// TestTheORMFindTotalKey: go.orm_find_total is "unless_skipped", the
// core's count and limit, unless the file sets "with_total", and a file
// that writes the default out reads as one that leaves the key out.
func TestTheORMFindTotalKey(t *testing.T) {
	for file, want := range map[string]string{
		"npm_scope = \"@x\"\n":                        GoFindTotalUnlessSkipped,
		"[go]\norm_default_selection = \"own\"\n":     GoFindTotalUnlessSkipped,
		"[go]\norm_find_total = \"unless_skipped\"\n": GoFindTotalUnlessSkipped,
		"[go]\norm_find_total = \"with_total\"\n":     GoFindTotalWithTotal,
	} {
		n, err := Parse([]byte(file), "test")
		if err != nil {
			t.Fatalf("%q: %v", file, err)
		}
		if n.Go.ORMFindTotal != want {
			t.Errorf("%q: orm_find_total = %q, want %q", file, n.Go.ORMFindTotal, want)
		}
		if got := n.Go.CountsOnlyWithTotal(); got != (want == GoFindTotalWithTotal) {
			t.Errorf("%q: CountsOnlyWithTotal() = %t, want %t", file, got, want == GoFindTotalWithTotal)
		}
	}
	n, err := Parse([]byte("[go]\norm_find_total = \"unless_skipped\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	if n.Go != defaultGoConfig() {
		t.Errorf("[go] with orm_find_total written at its default = %+v, want %+v", n.Go, defaultGoConfig())
	}
	if got := (Naming{}).OrDefault().Go.ORMFindTotal; got != GoFindTotalUnlessSkipped {
		t.Errorf("a zero Naming filled by OrDefault has orm_find_total %q, want %q", got, GoFindTotalUnlessSkipped)
	}
}

// TestTheEnumJSONKey: go.enum_json is "strict", the core's enum decoder,
// unless the file sets "lenient", and a file that writes the default out
// reads as one that leaves the key out.
func TestTheEnumJSONKey(t *testing.T) {
	for file, want := range map[string]string{
		"npm_scope = \"@x\"\n":                      GoEnumJSONStrict,
		"[go]\nrequired_enum_omitzero = \"off\"\n":  GoEnumJSONStrict,
		"[go]\nenum_json = \"strict\"\n":            GoEnumJSONStrict,
		"[go]\nenum_json = \"lenient\"\n":           GoEnumJSONLenient,
		"[go]\nenum_json = \"lenient\"\n\n[rust]\n": GoEnumJSONLenient,
	} {
		n, err := Parse([]byte(file), "test")
		if err != nil {
			t.Fatalf("%q: %v", file, err)
		}
		if n.Go.EnumJSON != want {
			t.Errorf("%q: enum_json = %q, want %q", file, n.Go.EnumJSON, want)
		}
		if got := n.Go.DecodesEnumsLeniently(); got != (want == GoEnumJSONLenient) {
			t.Errorf("%q: DecodesEnumsLeniently() = %t, want %t", file, got, want == GoEnumJSONLenient)
		}
	}
	n, err := Parse([]byte("[go]\nenum_json = \"strict\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	if n.Go != defaultGoConfig() {
		t.Errorf("[go] with enum_json written at its default = %+v, want %+v", n.Go, defaultGoConfig())
	}
	if got := (Naming{}).OrDefault().Go.EnumJSON; got != GoEnumJSONStrict {
		t.Errorf("a zero Naming filled by OrDefault has enum_json %q, want %q", got, GoEnumJSONStrict)
	}
	if (GoConfig{}).DecodesEnumsLeniently() {
		t.Error("an unfilled [go] table decodes enums leniently")
	}
}

// TestTheRequiredEnumOmitZeroKey: go.required_enum_omitzero is "on", the
// core's omitzero on a required enum, unless the file sets "off", and a
// file that writes the default out reads as one that leaves the key out. An
// unfilled table omits too, as its default does.
func TestTheRequiredEnumOmitZeroKey(t *testing.T) {
	for file, want := range map[string]string{
		"npm_scope = \"@x\"\n":                     GoOn,
		"[go]\nenum_json = \"lenient\"\n":          GoOn,
		"[go]\nrequired_enum_omitzero = \"on\"\n":  GoOn,
		"[go]\nrequired_enum_omitzero = \"off\"\n": GoOff,
	} {
		n, err := Parse([]byte(file), "test")
		if err != nil {
			t.Fatalf("%q: %v", file, err)
		}
		if n.Go.RequiredEnumOmitZero != want {
			t.Errorf("%q: required_enum_omitzero = %q, want %q", file, n.Go.RequiredEnumOmitZero, want)
		}
		if got := n.Go.OmitsUnsetRequiredEnums(); got != (want == GoOn) {
			t.Errorf("%q: OmitsUnsetRequiredEnums() = %t, want %t", file, got, want == GoOn)
		}
	}
	n, err := Parse([]byte("[go]\nrequired_enum_omitzero = \"on\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	if n.Go != defaultGoConfig() {
		t.Errorf("[go] with required_enum_omitzero written at its default = %+v, want %+v", n.Go, defaultGoConfig())
	}
	if got := (Naming{}).OrDefault().Go.RequiredEnumOmitZero; got != GoOn {
		t.Errorf("a zero Naming filled by OrDefault has required_enum_omitzero %q, want %q", got, GoOn)
	}
	if !(GoConfig{}).OmitsUnsetRequiredEnums() {
		t.Error("an unfilled [go] table does not omit an unset required enum")
	}
}

// TestTheDefaultFileListsEveryGoKey: the repository's own
// superschematic.toml, the commented default file, sets each key of [go]
// to its default, so the table it parses to is the core's output.
func TestTheDefaultFileListsEveryGoKey(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", FileName))
	if err != nil {
		t.Fatal(err)
	}
	_, table, found := strings.Cut(string(data), "\n[go]\n")
	if !found {
		t.Fatalf("%s has no [go] table", FileName)
	}
	if next := strings.Index(table, "\n["); next >= 0 {
		table = table[:next]
	}
	fields := reflect.TypeOf(GoConfig{})
	for i := 0; i < fields.NumField(); i++ {
		if fields.Field(i).Type.Kind() != reflect.String {
			// [go.projection_capture] is unset by default; the file
			// shows it commented out.
			continue
		}
		key := fields.Field(i).Tag.Get("toml")
		if !strings.Contains("\n"+table, "\n"+key+" = ") {
			t.Errorf("%s does not list go.%s", FileName, key)
		}
	}
	if !strings.Contains("\n"+table, "\norm_find_total = \"unless_skipped\"\n") {
		t.Errorf("%s does not write go.orm_find_total at its default, \"unless_skipped\"", FileName)
	}
	for _, line := range []string{"enum_json = \"strict\"", "required_enum_omitzero = \"on\"", "scalar_errors = \"rule\""} {
		if !strings.Contains("\n"+table, "\n"+line+"\n") {
			t.Errorf("%s does not write %s, the key's default", FileName, line)
		}
	}
	if !strings.Contains("\n"+table, "\nrequired_keys_method = \"\"\n") {
		t.Errorf("%s does not write go.required_keys_method at its default, \"\"", FileName)
	}
	n, err := Parse(data, FileName)
	if err != nil {
		t.Fatal(err)
	}
	if n.Go != defaultGoConfig() {
		t.Errorf("%s: [go] = %+v, want %+v", FileName, n.Go, defaultGoConfig())
	}
}

// TestTheScalarErrorsKey: go.scalar_errors is "rule" by default; "core"
// and "both" turn on ReportsCoreScalarErrors; any other value fails.
func TestTheScalarErrorsKey(t *testing.T) {
	for _, file := range []string{"npm_scope = \"@x\"\n", "[go]\nscalar_errors = \"rule\"\n"} {
		n, err := Parse([]byte(file), "test")
		if err != nil {
			t.Fatal(err)
		}
		if n.Go.ScalarErrors != GoScalarErrorsRule || n.Go.ReportsCoreScalarErrors() {
			t.Errorf("%q: scalar_errors = %q, ReportsCoreScalarErrors() %t; want \"rule\" and false", file, n.Go.ScalarErrors, n.Go.ReportsCoreScalarErrors())
		}
	}
	for _, value := range []string{GoScalarErrorsCore, GoScalarErrorsBoth} {
		n, err := Parse([]byte("[go]\nscalar_errors = \""+value+"\"\n"), "test")
		if err != nil {
			t.Fatal(err)
		}
		if n.Go.ScalarErrors != value || !n.Go.ReportsCoreScalarErrors() {
			t.Errorf("scalar_errors = %q: got %q, ReportsCoreScalarErrors() %t", value, n.Go.ScalarErrors, n.Go.ReportsCoreScalarErrors())
		}
	}
	if _, err := Parse([]byte("[go]\nscalar_errors = \"all\"\n"), "test"); err == nil {
		t.Error(`scalar_errors = "all" loads`)
	}
}

// TestTheRequiredKeysMethodKey: go.required_keys_method is empty, and
// writes no method, unless the file names one; "" written out is the
// default; a name sets it apart from the table's other keys; and each
// method the types already write on a struct is refused.
func TestTheRequiredKeysMethodKey(t *testing.T) {
	for name, got := range map[string]Naming{"a zero Naming": (Naming{}).OrDefault(), "Default()": Default()} {
		if got.Go.RequiredKeysMethod != "" || got.Go.WritesRequiredKeysMethod() {
			t.Errorf("%s: required_keys_method = %q, WritesRequiredKeysMethod() %t; want \"\" and false", name, got.Go.RequiredKeysMethod, got.Go.WritesRequiredKeysMethod())
		}
	}
	for _, file := range []string{"npm_scope = \"@x\"\n", "[go]\nrequired_keys_method = \"\"\n", "[go]\nenums_package = \"on\"\n"} {
		n, err := Parse([]byte(file), "test")
		if err != nil {
			t.Fatalf("%q: %v", file, err)
		}
		if n.Go.RequiredKeysMethod != "" || n.Go.WritesRequiredKeysMethod() {
			t.Errorf("%q: required_keys_method = %q, want \"\"", file, n.Go.RequiredKeysMethod)
		}
	}
	for _, name := range []string{"RequiredKeys", "MustHave", "Keys_V2"} {
		n, err := Parse([]byte("[go]\nrequired_keys_method = \""+name+"\"\n"), "test")
		if err != nil {
			t.Fatalf("%q: %v", name, err)
		}
		want := defaultGoConfig()
		want.RequiredKeysMethod = name
		if n.Go != want || !n.Go.WritesRequiredKeysMethod() {
			t.Errorf("%q: [go] = %+v, want %+v", name, n.Go, want)
		}
	}
	for _, name := range RequiredKeysReserved {
		_, err := Parse([]byte("[go]\nrequired_keys_method = \""+name+"\"\n"), "superschematic.toml")
		if want := `go.required_keys_method is "` + name + `": the Go types already write a method of that name`; err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want it to hold %q", name, err, want)
		}
	}
}

// TestParseRefusesAValueTheGoTableDoesNotTake names the key and the values
// it takes.
func TestParseRefusesAValueTheGoTableDoesNotTake(t *testing.T) {
	for _, tc := range []struct{ file, want string }{
		{"[go]\nlimit_constants = \"yes\"\n", `go.limit_constants is "yes": use "on" or "off"`},
		{"[go]\nenum_text_methods = \"yes\"\n", `go.enum_text_methods is "yes": use "on" or "off"`},
		{"[go]\nenums_package = \"enums\"\n", `go.enums_package is "enums": use "on" or "off"`},
		{"[go]\noptional_zero = \"pointers\"\n", `go.optional_zero is "pointers": use "omit" or "keep"`},
		{"[go]\nenv_number_scalars = \"atoi\"\n", `go.env_number_scalars is "atoi": use "parse" or "strconv"`},
		{"[go]\norm_default_selection = \"none\"\n", `go.orm_default_selection is "none": use "all" or "own"`},
		{"[go]\norm_find_total = \"always\"\n", `go.orm_find_total is "always": use "unless_skipped" or "with_total"`},
		{"[go]\norm_find_total = \"With_Total\"\n", `go.orm_find_total is "With_Total": use "unless_skipped" or "with_total"`},
		{"[go]\norm_find_total = \"on\"\n", `go.orm_find_total is "on": use "unless_skipped" or "with_total"`},
		{"[go]\nenum_json = \"loose\"\n", `go.enum_json is "loose": use "strict" or "lenient"`},
		{"[go]\nenum_json = \"Lenient\"\n", `go.enum_json is "Lenient": use "strict" or "lenient"`},
		{"[go]\nenum_json = \"off\"\n", `go.enum_json is "off": use "strict" or "lenient"`},
		{"[go]\nrequired_enum_omitzero = \"omitempty\"\n", `go.required_enum_omitzero is "omitempty": use "on" or "off"`},
		{"[go]\nrequired_enum_omitzero = \"Off\"\n", `go.required_enum_omitzero is "Off": use "on" or "off"`},
		{"[go]\nrequired_enum_omitzero = false\n", "required_enum_omitzero"},
		{"[go]\norm_relation_filter_suffix = \"where\"\n", `go.orm_relation_filter_suffix is "where": use ASCII letters and digits`},
		{"[go]\norm_relation_filter_suffix = \"_Where\"\n", `go.orm_relation_filter_suffix is "_Where"`},
		{"[go]\ntagged_union_decode = \"discriminator\"\n", `go.tagged_union_decode is "discriminator": use "structural" or "tag"`},
		{"[go]\ntagged_union_decode = \"Tag\"\n", `go.tagged_union_decode is "Tag": use "structural" or "tag"`},
		{"[go]\nscalar_errors = \"library\"\n", `go.scalar_errors is "library": use "rule", "core" or "both"`},
		{"[go]\nscalar_errors = \"Core\"\n", `go.scalar_errors is "Core": use "rule", "core" or "both"`},
		{"[go]\nrequired_keys_method = \"requiredKeys\"\n", `go.required_keys_method is "requiredKeys": use an exported Go identifier`},
		{"[go]\nrequired_keys_method = \"Required-Keys\"\n", `go.required_keys_method is "Required-Keys": use an exported Go identifier`},
		{"[go]\nrequired_keys_method = \"Required Keys\"\n", `go.required_keys_method is "Required Keys": use an exported Go identifier`},
		{"[go]\nrequired_keys_method = \"1Keys\"\n", `go.required_keys_method is "1Keys": use an exported Go identifier`},
		{"[go]\nrequired_keys_method = \"JSONFieldNames\"\n", `go.required_keys_method is "JSONFieldNames": the Go types already write a method of that name`},
		{"[go]\nrequired_keys_method = \"Validate\"\n", `go.required_keys_method is "Validate": the Go types already write a method of that name`},
		{"[go]\nrequired_keys_method = \"UnmarshalJSON\"\n", `go.required_keys_method is "UnmarshalJSON": the Go types already write a method of that name`},
	} {
		_, err := Parse([]byte(tc.file), "superschematic.toml")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: err = %v, want it to hold %q", tc.file, err, tc.want)
		}
	}
}

// TestParseReadsTheProjectionCaptureTable reads every key of
// [go.projection_capture], with and without pool. A file without the table
// leaves it off.
func TestParseReadsTheProjectionCaptureTable(t *testing.T) {
	n, err := Parse([]byte("npm_scope = \"@x\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	if n.Go.ProjectionCapture.Enabled() {
		t.Errorf("a file without the table enables it: %+v", n.Go.ProjectionCapture)
	}
	for _, tc := range []struct {
		file string
		want GoProjectionCapture
	}{
		{
			"[go.projection_capture]\nqueries = \"ScopeCaptureQueries\"\nuuid_columns = \"ScopeUUIDColumns\"\nsetting = \"app.account_id\"\npool = \"scope\"\n",
			GoProjectionCapture{Queries: "ScopeCaptureQueries", UUIDColumns: "ScopeUUIDColumns", Setting: "app.account_id", Pool: "scope"},
		},
		{
			"[go]\nlimit_constants = \"on\"\n\n[go.projection_capture]\nqueries = \"CaptureQueries\"\nuuid_columns = \"Capture_UUIDs\"\nsetting = \"app.account_id\"\n",
			GoProjectionCapture{Queries: "CaptureQueries", UUIDColumns: "Capture_UUIDs", Setting: "app.account_id"},
		},
	} {
		n, err := Parse([]byte(tc.file), "test")
		if err != nil {
			t.Fatalf("%q: %v", tc.file, err)
		}
		if n.Go.ProjectionCapture != tc.want || !n.Go.ProjectionCapture.Enabled() {
			t.Errorf("%q: [go.projection_capture] = %+v, want %+v, enabled", tc.file, n.Go.ProjectionCapture, tc.want)
		}
	}
}

// TestParseRefusesAProjectionCaptureTableItCannotUse names the key and
// what it takes: a half-set table, a name that is not an exported Go
// identifier, one name for both functions, a setting or a pool no
// projection reads, and a key the table does not have.
func TestParseRefusesAProjectionCaptureTableItCannotUse(t *testing.T) {
	const full = "queries = \"CaptureQueries\"\nuuid_columns = \"CaptureUUIDColumns\"\nsetting = \"app.account_id\"\n"
	table := func(lines string) string { return "[go.projection_capture]\n" + lines }
	without := func(key string) string {
		var kept []string
		for _, line := range strings.Split(strings.TrimSuffix(full, "\n"), "\n") {
			if !strings.HasPrefix(line, key+" ") {
				kept = append(kept, line)
			}
		}
		return strings.Join(kept, "\n") + "\n"
	}
	for _, tc := range []struct{ file, want string }{
		{table(without("queries")), "go.projection_capture.queries is empty: set queries, uuid_columns and setting together"},
		{table(without("uuid_columns")), "go.projection_capture.uuid_columns is empty"},
		{table(without("setting")), "go.projection_capture.setting is empty"},
		{table("pool = \"scope\"\n"), "go.projection_capture.queries is empty"},
		{table(strings.Replace(full, "\"CaptureQueries\"", "\"captureQueries\"", 1)), `go.projection_capture.queries "captureQueries" is not an exported Go identifier`},
		{table(strings.Replace(full, "\"CaptureUUIDColumns\"", "\"Capture-UUIDs\"", 1)), `go.projection_capture.uuid_columns "Capture-UUIDs" is not an exported Go identifier`},
		{table(strings.Replace(full, "\"CaptureQueries\"", "\"Capture Queries\"", 1)), `go.projection_capture.queries "Capture Queries" is not an exported Go identifier`},
		{table(strings.Replace(full, "\"CaptureUUIDColumns\"", "\"CaptureQueries\"", 1)), `go.projection_capture.queries and uuid_columns are both "CaptureQueries"`},
		{table(strings.Replace(full, "\"app.account_id\"", "\"account_id\"", 1)), `go.projection_capture.setting "account_id" is not a setting a projection reads`},
		{table(strings.Replace(full, "\"app.account_id\"", "\"App.Account\"", 1)), `go.projection_capture.setting "App.Account" is not a setting a projection reads`},
		{table(full + "pool = \"Scope\"\n"), `go.projection_capture.pool "Scope" is not a projection pool`},
		{table(full + "pool = \"scope.notes\"\n"), `go.projection_capture.pool "scope.notes" is not a projection pool`},
		{table(full + "query = \"X\"\n"), "unknown keys: go.projection_capture.query"},
	} {
		_, err := Parse([]byte(tc.file), "superschematic.toml")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: err = %v, want it to hold %q", tc.file, err, tc.want)
		}
	}
}

// TestTheGoTaggedUnionDecodeKey: go.tagged_union_decode is "structural",
// the core's wrapper decode, unless the file sets "tag"; a file that writes
// the default out reads as one that leaves the key out; and the key is apart
// from typescript.tagged_union_decode.
func TestTheGoTaggedUnionDecodeKey(t *testing.T) {
	for file, want := range map[string]string{
		"npm_scope = \"@x\"\n":                          GoTaggedUnionStructural,
		"[go]\nenums_package = \"on\"\n":                GoTaggedUnionStructural,
		"[go]\ntagged_union_decode = \"structural\"\n":  GoTaggedUnionStructural,
		"[go]\ntagged_union_decode = \"tag\"\n":         GoTaggedUnionTag,
		"[typescript]\ntagged_union_decode = \"tag\"\n": GoTaggedUnionStructural,
	} {
		n, err := Parse([]byte(file), "test")
		if err != nil {
			t.Fatalf("%q: %v", file, err)
		}
		if n.Go.TaggedUnionDecode != want {
			t.Errorf("%q: tagged_union_decode = %q, want %q", file, n.Go.TaggedUnionDecode, want)
		}
		if got := n.Go.DecodesTaggedUnionsByTag(); got != (want == GoTaggedUnionTag) {
			t.Errorf("%q: DecodesTaggedUnionsByTag() = %t, want %t", file, got, want == GoTaggedUnionTag)
		}
	}
	n, err := Parse([]byte("[go]\ntagged_union_decode = \"structural\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	if n.Go != defaultGoConfig() {
		t.Errorf("[go] with tagged_union_decode written at its default = %+v, want %+v", n.Go, defaultGoConfig())
	}
	if (Naming{}).OrDefault().Go.DecodesTaggedUnionsByTag() {
		t.Error("a zero Naming filled by OrDefault decodes discriminated unions by their tag")
	}
	n, err = Parse([]byte("[go]\ntagged_union_decode = \"tag\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	want := defaultGoConfig()
	want.TaggedUnionDecode = GoTaggedUnionTag
	if n.Go != want || n.TypeScript.DecodesTaggedUnionsByTag() {
		t.Errorf("[go] = %+v, typescript.tagged_union_decode = %q; want go.tagged_union_decode alone \"tag\"", n.Go, n.TypeScript.TaggedUnionDecode)
	}
}

// TestTheGoORMFindPageKey: go.orm_find_page is "on" unless the file sets
// "off", and refuses any other value.
func TestTheGoORMFindPageKey(t *testing.T) {
	for file, want := range map[string]string{
		"npm_scope = \"@x\"\n":            GoORMFindPageOn,
		"[go]\norm_find_page = \"on\"\n":  GoORMFindPageOn,
		"[go]\norm_find_page = \"off\"\n": GoORMFindPageOff,
	} {
		n, err := Parse([]byte(file), "test")
		if err != nil {
			t.Fatalf("%q: %v", file, err)
		}
		if n.Go.ORMFindPage != want || n.Go.OmitsFindPage() != (want == GoORMFindPageOff) {
			t.Errorf("%q: orm_find_page = %q, OmitsFindPage() %t; want %q", file, n.Go.ORMFindPage, n.Go.OmitsFindPage(), want)
		}
	}
	if _, err := Parse([]byte("[go]\norm_find_page = \"no\"\n"), "test"); err == nil || !strings.Contains(err.Error(), `go.orm_find_page is "no": use "on" or "off"`) {
		t.Errorf("orm_find_page = \"no\": err = %v", err)
	}
}

// TestTheGoORMUpsertsKey: go.orm_upserts is "on" unless the file sets
// "off", and refuses any other value.
func TestTheGoORMUpsertsKey(t *testing.T) {
	for file, want := range map[string]string{
		"npm_scope = \"@x\"\n":          GoORMUpsertsOn,
		"[go]\norm_upserts = \"on\"\n":  GoORMUpsertsOn,
		"[go]\norm_upserts = \"off\"\n": GoORMUpsertsOff,
	} {
		n, err := Parse([]byte(file), "test")
		if err != nil {
			t.Fatalf("%q: %v", file, err)
		}
		if n.Go.ORMUpserts != want || n.Go.OmitsUpserts() != (want == GoORMUpsertsOff) {
			t.Errorf("%q: orm_upserts = %q, OmitsUpserts() %t; want %q", file, n.Go.ORMUpserts, n.Go.OmitsUpserts(), want)
		}
	}
	if _, err := Parse([]byte("[go]\norm_upserts = \"no\"\n"), "test"); err == nil || !strings.Contains(err.Error(), `go.orm_upserts is "no": use "on" or "off"`) {
		t.Errorf("orm_upserts = \"no\": err = %v", err)
	}
}

// TestTheGoListNullAndUUIDInKeys: go.list_null_elements is "refuse" and
// go.orm_uuid_in "placeholders" unless the file sets "zero" or "array", and
// each refuses any other value.
func TestTheGoListNullAndUUIDInKeys(t *testing.T) {
	for file, want := range map[string][2]string{
		"npm_scope = \"@x\"\n":                    {GoListNullRefuse, GoORMUUIDInPlaceholders},
		"[go]\nlist_null_elements = \"refuse\"\n": {GoListNullRefuse, GoORMUUIDInPlaceholders},
		"[go]\nlist_null_elements = \"zero\"\n":   {GoListNullZero, GoORMUUIDInPlaceholders},
		"[go]\norm_uuid_in = \"placeholders\"\n":  {GoListNullRefuse, GoORMUUIDInPlaceholders},
		"[go]\norm_uuid_in = \"array\"\n":         {GoListNullRefuse, GoORMUUIDInArray},
	} {
		n, err := Parse([]byte(file), "test")
		if err != nil {
			t.Fatalf("%q: %v", file, err)
		}
		if n.Go.ListNullElements != want[0] || n.Go.ZeroesNullListElements() != (want[0] == GoListNullZero) {
			t.Errorf("%q: list_null_elements = %q, ZeroesNullListElements() %t; want %q", file, n.Go.ListNullElements, n.Go.ZeroesNullListElements(), want[0])
		}
		if n.Go.ORMUUIDIn != want[1] || n.Go.BindsUUIDSetsAsArray() != (want[1] == GoORMUUIDInArray) {
			t.Errorf("%q: orm_uuid_in = %q, BindsUUIDSetsAsArray() %t; want %q", file, n.Go.ORMUUIDIn, n.Go.BindsUUIDSetsAsArray(), want[1])
		}
	}
	for file, want := range map[string]string{
		"[go]\nlist_null_elements = \"keep\"\n": `go.list_null_elements is "keep": use "refuse" or "zero"`,
		"[go]\norm_uuid_in = \"any\"\n":         `go.orm_uuid_in is "any": use "placeholders" or "array"`,
	} {
		if _, err := Parse([]byte(file), "test"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want %q", file, err, want)
		}
	}
}

// TestTheGoUnionMemberPickKey: go.union_member_pick is "read" unless the
// file sets "decode", and refuses any other value.
func TestTheGoUnionMemberPickKey(t *testing.T) {
	for file, want := range map[string]string{
		"npm_scope = \"@x\"\n":                   GoUnionMemberPickRead,
		"[go]\nunion_member_pick = \"read\"\n":   GoUnionMemberPickRead,
		"[go]\nunion_member_pick = \"decode\"\n": GoUnionMemberPickDecode,
	} {
		n, err := Parse([]byte(file), "test")
		if err != nil {
			t.Fatalf("%q: %v", file, err)
		}
		if n.Go.UnionMemberPick != want || n.Go.PicksUnionMembersByDecode() != (want == GoUnionMemberPickDecode) {
			t.Errorf("%q: union_member_pick = %q, PicksUnionMembersByDecode() %t; want %q", file, n.Go.UnionMemberPick, n.Go.PicksUnionMembersByDecode(), want)
		}
	}
	if _, err := Parse([]byte("[go]\nunion_member_pick = \"tag\"\n"), "test"); err == nil || !strings.Contains(err.Error(), `go.union_member_pick is "tag": use "read" or "decode"`) {
		t.Errorf("union_member_pick = \"tag\": err = %v", err)
	}
}
