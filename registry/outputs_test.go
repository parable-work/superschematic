package registry

import (
	"reflect"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
)

func coreOutputRegistry(t *testing.T) *Registry {
	t.Helper()
	reg := New(naming.Default())
	for _, spec := range []GeneratorSpec{
		{Name: "types", OutputKey: "types"},
		{Name: "sql"},
		{Name: "orm"},
		{Name: "api", OutputKey: "api"},
		{Name: "sdks", OutputKey: "sdk"},
		{Name: "envConfig"},
		{Name: "stack", Kinds: []string{"Stack"}},
		{Name: "site", Kinds: []string{"Site"}},
		{Name: "memorystore", Kinds: []string{"MemoryStore"}},
		{Name: "tasks", Kinds: []string{"Tasks"}},
	} {
		spec.Generate = noopGenerate
		if err := reg.RegisterGenerator(spec); err != nil {
			t.Fatal(err)
		}
	}
	return reg
}

func TestParseOutputsRejectsUnknownKeyWithTodaysMessage(t *testing.T) {
	_, err := ParseOutputs(map[string]any{"graphql": map[string]any{"enabled": true}}, coreOutputRegistry(t))
	if err == nil {
		t.Fatal("expected error for unknown outputs key")
	}
	want := `outputs block has unknown key "graphql" (expected types, api, sdk)`
	if err.Error() != want {
		t.Fatalf("error = %q, want %q", err.Error(), want)
	}
}

func TestParseOutputsAcceptsExtensionKeysAndKeepsRaw(t *testing.T) {
	reg := coreOutputRegistry(t)
	if err := reg.RegisterGenerator(GeneratorSpec{Name: "catalog", Extension: "acme", OutputKey: "catalog", Generate: noopGenerate}); err != nil {
		t.Fatal(err)
	}
	outputs, err := ParseOutputs(map[string]any{
		"types":   map[string]any{"go": map[string]any{"enabled": true}},
		"catalog": map[string]any{"enabled": true, "region": "eu"},
	}, reg)
	if err != nil {
		t.Fatalf("ParseOutputs: %v", err)
	}
	if got := outputs.EnabledTypeLanguages(); !reflect.DeepEqual(got, []string{"go"}) {
		t.Errorf("EnabledTypeLanguages = %v", got)
	}

	var catalog struct {
		Enabled bool   `json:"enabled"`
		Region  string `json:"region"`
	}
	if err := DecodeOutput(outputs, "catalog", &catalog); err != nil {
		t.Fatalf("DecodeOutput: %v", err)
	}
	if !catalog.Enabled || catalog.Region != "eu" {
		t.Errorf("decoded catalog section = %+v", catalog)
	}
	var missing struct{ Enabled bool }
	if err := DecodeOutput(outputs, "absent", &missing); err != nil || missing.Enabled {
		t.Errorf("DecodeOutput on a missing key: err=%v, v=%+v", err, missing)
	}
	var wrongShape string
	if err := DecodeOutput(outputs, "types", &wrongShape); err == nil || !strings.Contains(err.Error(), "decoding outputs.types") {
		t.Errorf("DecodeOutput into the wrong shape: err=%v", err)
	}
}

func TestParseOutputsEmptyBlock(t *testing.T) {
	outputs, err := ParseOutputs(nil, coreOutputRegistry(t))
	if err != nil {
		t.Fatalf("ParseOutputs(nil): %v", err)
	}
	if outputs.APIEnabled() || len(outputs.EnabledTypeLanguages()) != 0 || len(outputs.Raw) != 0 {
		t.Errorf("empty outputs should enable nothing: %+v", outputs)
	}
}

// An OutputSchema is compiled when the generator registers, so a malformed
// one fails assembly, and ParseOutputs checks the claimed section against it.
func TestParseOutputsValidatesSectionsAgainstOutputSchema(t *testing.T) {
	generate := func(GenerateContext) error { return nil }
	reg := New(naming.Default())
	if err := reg.RegisterGenerator(GeneratorSpec{Name: "broken", OutputKey: "broken", OutputSchema: []byte(`{"type": 3}`), Generate: generate}); err == nil {
		t.Error("a malformed OutputSchema registered")
	}
	if err := reg.RegisterGenerator(GeneratorSpec{Name: "keyless", OutputSchema: []byte(`{}`), Generate: generate}); err == nil {
		t.Error("an OutputSchema without an OutputKey registered")
	}
	if err := reg.RegisterGenerator(GeneratorSpec{
		Name: "catalog", OutputKey: "catalog", Generate: generate,
		OutputSchema: []byte(`{"type": "object", "properties": {"enabled": {"type": "boolean"}}, "additionalProperties": false}`),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseOutputs(map[string]any{"catalog": map[string]any{"enabled": true}}, reg); err != nil {
		t.Errorf("a valid section: %v", err)
	}
	for _, section := range []any{
		map[string]any{"enabled": "yes"},
		map[string]any{"enabled": true, "shelves": 3},
		true,
	} {
		_, err := ParseOutputs(map[string]any{"catalog": section}, reg)
		if err == nil || !strings.HasPrefix(err.Error(), "outputs.catalog: ") {
			t.Errorf("section %v: %v", section, err)
		}
	}
}

func TestParseOutputsReadsTheSQLSectionStrictly(t *testing.T) {
	reg := New(naming.Default())
	if err := reg.RegisterGenerator(GeneratorSpec{Name: "sql", OutputKey: "sql", Generate: func(GenerateContext) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	outputs, err := ParseOutputs(map[string]any{"sql": map[string]any{"migrationsDir": "db/migrations", "viewOwner": "app_view_owner", "viewOwners": map[string]any{"admin": "admin_view_owner"}, "sourceSchema": "ledger"}}, reg)
	if err != nil {
		t.Fatal(err)
	}
	if outputs.SQLMigrationsDir() != "db/migrations" || outputs.SQLViewOwner() != "app_view_owner" || outputs.SQLSourceSchema() != "ledger" {
		t.Errorf("sql section = %+v", outputs.SQL)
	}
	gotOwners := outputs.SQLViewOwners()
	if len(gotOwners) != 1 || gotOwners["admin"] != "admin_view_owner" {
		t.Errorf("SQLViewOwners = %+v, want map[admin:admin_view_owner]", gotOwners)
	}
	gotOwners["admin"] = "mutated"
	if outputs.SQLViewOwners()["admin"] != "admin_view_owner" {
		t.Error("SQLViewOwners must return a defensive copy")
	}
	if (&Outputs{}).SQLMigrationsDir() != "" || (*Outputs)(nil).SQLViewOwner() != "" || (&Outputs{}).SQLViewOwners() != nil || (*Outputs)(nil).SQLViewOwners() != nil || (&Outputs{}).SQLSourceSchema() != "" || (*Outputs)(nil).SQLSourceSchema() != "" {
		t.Error("an absent sql section must leave all fields unset")
	}
	_, err = ParseOutputs(map[string]any{"sql": map[string]any{"migrationDir": "db"}}, reg)
	if err == nil || !strings.Contains(err.Error(), `outputs.sql: json: unknown field "migrationDir"`) {
		t.Fatalf("a misspelt outputs.sql key: %v", err)
	}
}

// outputs.sql.dialects lists the databases a DB service is built for:
// postgres by default, and always postgres, since the Go ORM runs on it.
func TestParseOutputsReadsTheSQLDialects(t *testing.T) {
	reg := New(naming.Default())
	if err := reg.RegisterGenerator(GeneratorSpec{Name: "sql", OutputKey: "sql", Generate: func(GenerateContext) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	dialects := func(list ...any) map[string]any {
		return map[string]any{"sql": map[string]any{"dialects": list}}
	}
	for _, outputs := range []*Outputs{nil, {}, {SQL: &SQLOutputConfig{ViewOwner: "x"}}} {
		if got := outputs.SQLDialects(); len(got) != 1 || got[0] != "postgres" || !outputs.SQLDialect("postgres") || outputs.SQLDialect("sqlite") {
			t.Errorf("%+v: dialects %v, want the default [postgres]", outputs, got)
		}
	}
	outputs, err := ParseOutputs(dialects("sqlite", "postgres"), reg)
	if err != nil {
		t.Fatal(err)
	}
	if got := outputs.SQLDialects(); len(got) != 2 || !outputs.SQLDialect("sqlite") || !outputs.SQLDialect("postgres") {
		t.Errorf("dialects = %v", got)
	}

	for _, tc := range []struct {
		raw  map[string]any
		want string
	}{
		{dialects("sqlite"), "outputs.sql.dialects must list postgres: the DB kind always generates the Go ORM, which runs on Postgres"},
		{map[string]any{"sql": map[string]any{"dialects": []any{}}}, "outputs.sql.dialects must list postgres"},
		{dialects("postgres", "mysql"), `outputs.sql.dialects: unknown dialect "mysql" (want postgres or sqlite)`},
		{dialects("postgres", "sqlite", "sqlite"), "outputs.sql.dialects lists sqlite twice"},
		{dialects("postgres", 1), "sql.dialects"},
		{map[string]any{"sql": map[string]any{"dialects": "postgres"}}, "sql.dialects"},
	} {
		if _, err := ParseOutputs(tc.raw, reg); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: %v, want an error containing %q", tc.raw, err, tc.want)
		}
	}
}

// Every SDK imports the types package of its language, so an SDK whose
// language has no types output would name a package the build never writes.
// The error names each such language and what the SDK uses the types for.
func TestParseOutputsRefusesAnSDKWithoutItsTypes(t *testing.T) {
	enabled := map[string]any{"enabled": true}
	_, err := ParseOutputs(map[string]any{
		"types": map[string]any{"go": enabled},
		"sdk":   map[string]any{"go": enabled, "typescript": enabled, "python": enabled, "rust": enabled},
	}, coreOutputRegistry(t))
	want := "outputs.sdk.python needs outputs.types.python: the Python SDK validates with the Python types and skips validation without them\n" +
		"outputs.sdk.rust needs outputs.types.rust: the Rust SDK depends on the Rust types crate and its methods take and return its types\n" +
		"outputs.sdk.typescript needs outputs.types.typescript: the TypeScript SDK decodes responses and validates inputs with the TypeScript types"
	if err == nil || err.Error() != want {
		t.Fatalf("error = %v, want %q", err, want)
	}

	_, err = ParseOutputs(map[string]any{
		"types": map[string]any{"typescript": map[string]any{"enabled": false}},
		"sdk":   map[string]any{"go": enabled, "typescript": enabled},
	}, coreOutputRegistry(t))
	if err == nil || !strings.Contains(err.Error(), "outputs.sdk.go needs outputs.types.go: the Go SDK's methods take and return the Go types") ||
		!strings.Contains(err.Error(), "outputs.sdk.typescript needs outputs.types.typescript") {
		t.Fatalf("an SDK whose types are listed but disabled: %v", err)
	}

	outputs, err := ParseOutputs(map[string]any{
		"types": map[string]any{"go": enabled, "typescript": enabled, "python": enabled, "rust": enabled},
		"sdk":   map[string]any{"go": enabled, "typescript": enabled, "python": enabled, "rust": map[string]any{"enabled": false}},
	}, coreOutputRegistry(t))
	if err != nil {
		t.Fatalf("every SDK with its types: %v", err)
	}
	if got := outputs.EnabledSDKLanguages(); !reflect.DeepEqual(got, []string{"go", "python", "typescript"}) {
		t.Errorf("EnabledSDKLanguages = %v", got)
	}
}

// The API server imports the types package of its language, so an API
// whose language has no types output would name a package the build never
// writes. The language is read after its default (GO), and the error says
// what the server uses the types for.
func TestParseOutputsRefusesAnAPIWithoutItsTypes(t *testing.T) {
	enabled := map[string]any{"enabled": true}
	for _, tc := range []struct {
		api   map[string]any
		types map[string]any
		want  string
	}{
		{
			api:  map[string]any{"enabled": true},
			want: "outputs.api with language GO needs outputs.types.go: the Go API server decodes requests into the Go types and its handler interfaces take and return them",
		},
		{
			api:   map[string]any{"enabled": true, "language": "RUST"},
			types: map[string]any{"go": enabled},
			want:  "outputs.api with language RUST needs outputs.types.rust: the Rust API server's crate depends on the Rust types crate",
		},
		{
			api:   map[string]any{"enabled": true, "language": "TYPESCRIPT"},
			types: map[string]any{"go": enabled, "typescript": map[string]any{"enabled": false}},
			want:  "outputs.api with language TYPESCRIPT needs outputs.types.typescript: the TypeScript API server validates requests with the TypeScript types and its handler interfaces take and return them",
		},
	} {
		raw := map[string]any{"api": tc.api}
		if tc.types != nil {
			raw["types"] = tc.types
		}
		_, err := ParseOutputs(raw, coreOutputRegistry(t))
		if err == nil || err.Error() != tc.want {
			t.Errorf("api %v, types %v: error = %v, want %q", tc.api, tc.types, err, tc.want)
		}
	}

	// The API and SDK refusals are reported together, the API first.
	_, err := ParseOutputs(map[string]any{
		"api": map[string]any{"enabled": true, "language": "RUST"},
		"sdk": map[string]any{"rust": enabled},
	}, coreOutputRegistry(t))
	if err == nil || !strings.HasPrefix(err.Error(), "outputs.api with language RUST needs outputs.types.rust") ||
		!strings.Contains(err.Error(), "\noutputs.sdk.rust needs outputs.types.rust") {
		t.Fatalf("an API and an SDK without their types: %v", err)
	}

	for _, raw := range []map[string]any{
		// Each language with its types.
		{"api": map[string]any{"enabled": true}, "types": map[string]any{"go": enabled}},
		{"api": map[string]any{"enabled": true, "language": "RUST"}, "types": map[string]any{"rust": enabled}},
		{"api": map[string]any{"enabled": true, "language": "TYPESCRIPT"}, "types": map[string]any{"typescript": enabled}},
		// A disabled API imports nothing.
		{"api": map[string]any{"enabled": false, "language": "RUST"}},
		// An unsupported language is the API generator's error to report.
		{"api": map[string]any{"enabled": true, "language": "PYTHON"}},
	} {
		if _, err := ParseOutputs(raw, coreOutputRegistry(t)); err != nil {
			t.Errorf("%v: %v", raw, err)
		}
	}
}

// TestParseOutputsReadsTheRustSDKsMCPDispatch: outputs.sdk.rust's
// mcpDispatch reaches RustSDKMCPDispatch, off unless it is set, and
// another language's SDK, or a value that is not a boolean, is refused.
func TestParseOutputsReadsTheRustSDKsMCPDispatch(t *testing.T) {
	reg := coreOutputRegistry(t)
	block := func(sdk map[string]any) map[string]any {
		return map[string]any{
			"types": map[string]any{"go": map[string]any{"enabled": true}, "rust": map[string]any{"enabled": true}},
			"sdk":   sdk,
		}
	}
	for _, tc := range []struct {
		sdk      map[string]any
		dispatch bool
		err      string
	}{
		{map[string]any{"rust": map[string]any{"enabled": true, "mcpDispatch": true}}, true, ""},
		{map[string]any{"rust": map[string]any{"enabled": true, "mcpDispatch": false}}, false, ""},
		{map[string]any{"rust": map[string]any{"enabled": true}}, false, ""},
		{map[string]any{"go": map[string]any{"enabled": true, "mcpDispatch": true}}, false, "outputs.sdk.go sets mcpDispatch, which only the Rust SDK takes"},
		{map[string]any{"rust": map[string]any{"enabled": true, "mcpDispatch": "yes"}}, false, "outputs.sdk.rust.mcpDispatch must be true or false"},
	} {
		outputs, err := ParseOutputs(block(tc.sdk), reg)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("ParseOutputs(%v) = %v, want %q", tc.sdk, err, tc.err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("ParseOutputs(%v): %v", tc.sdk, err)
		}
		if got := outputs.RustSDKMCPDispatch(); got != tc.dispatch {
			t.Errorf("RustSDKMCPDispatch(%v) = %v, want %v", tc.sdk, got, tc.dispatch)
		}
	}
}

// TestParseOutputsReadsTheSDKsUI: outputs.sdk.typescript's ui reaches
// SDKUI (#699), only with the SDK enabled, and another language's SDK, or a
// value that is not a boolean, is refused.
func TestParseOutputsReadsTheSDKsUI(t *testing.T) {
	reg := coreOutputRegistry(t)
	block := func(sdk map[string]any) map[string]any {
		return map[string]any{
			"types": map[string]any{"go": map[string]any{"enabled": true}, "typescript": map[string]any{"enabled": true}},
			"sdk":   sdk,
		}
	}
	for _, tc := range []struct {
		sdk map[string]any
		ui  bool
		err string
	}{
		{map[string]any{"typescript": map[string]any{"enabled": true, "ui": true}}, true, ""},
		{map[string]any{"typescript": map[string]any{"enabled": true, "ui": false}}, false, ""},
		{map[string]any{"typescript": map[string]any{"enabled": false, "ui": true}}, false, ""},
		{map[string]any{"typescript": map[string]any{"enabled": true}}, false, ""},
		{map[string]any{"go": map[string]any{"enabled": true, "ui": true}}, false, "outputs.sdk.go sets ui, which only the TypeScript SDK takes"},
		{map[string]any{"typescript": map[string]any{"enabled": true, "ui": "yes"}}, false, "outputs.sdk.typescript.ui must be true or false"},
	} {
		outputs, err := ParseOutputs(block(tc.sdk), reg)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("ParseOutputs(%v) = %v, want %q", tc.sdk, err, tc.err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("ParseOutputs(%v): %v", tc.sdk, err)
		}
		if got := outputs.SDKUI(); got != tc.ui {
			t.Errorf("SDKUI(%v) = %v, want %v", tc.sdk, got, tc.ui)
		}
	}
}

// TestParseOutputsReadsTheSDKsLazyValidation: outputs.sdk.typescript's
// lazyValidation reaches SDKLazyValidation (D82), and another language's
// SDK, or a value that is not a boolean, is refused.
func TestParseOutputsReadsTheSDKsLazyValidation(t *testing.T) {
	reg := coreOutputRegistry(t)
	block := func(sdk map[string]any) map[string]any {
		return map[string]any{
			"types": map[string]any{"go": map[string]any{"enabled": true}, "typescript": map[string]any{"enabled": true}},
			"sdk":   sdk,
		}
	}
	for _, tc := range []struct {
		sdk  map[string]any
		lazy bool
		err  string
	}{
		{map[string]any{"typescript": map[string]any{"enabled": true, "lazyValidation": true}}, true, ""},
		{map[string]any{"typescript": map[string]any{"enabled": true, "lazyValidation": false}}, false, ""},
		{map[string]any{"typescript": map[string]any{"enabled": true}}, false, ""},
		{map[string]any{"go": map[string]any{"enabled": true, "lazyValidation": true}}, false, "outputs.sdk.go sets lazyValidation, which only the TypeScript SDK takes"},
		{map[string]any{"typescript": map[string]any{"enabled": true, "lazyValidation": "yes"}}, false, "outputs.sdk.typescript.lazyValidation must be true or false"},
	} {
		outputs, err := ParseOutputs(block(tc.sdk), reg)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("ParseOutputs(%v) = %v, want %q", tc.sdk, err, tc.err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("ParseOutputs(%v): %v", tc.sdk, err)
		}
		if got := outputs.SDKLazyValidation(); got != tc.lazy {
			t.Errorf("SDKLazyValidation(%v) = %v, want %v", tc.sdk, got, tc.lazy)
		}
	}
}
