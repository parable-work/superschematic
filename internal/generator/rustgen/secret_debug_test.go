package rustgen_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/rustgen"
	ir "github.com/parable-work/superschematic/ir"
)

// TestRustTypesRedactSecretFieldsInDebug: a struct with any Secret<T> field
// omits Debug from #[derive(...)] and generates a manual std::fmt::Debug impl
// that writes `[secret]` for secret fields while formatting non-secret fields
// normally (including raw-identifier fields like `r#final`). Structs without
// Secret<T> keep #[derive(Debug, Clone, PartialEq)].
func TestRustTypesRedactSecretFieldsInDebug(t *testing.T) {
	schema := &ir.Schema{
		Name: "secret-demo",
		Kind: ir.SchemaKindGeneral,
		Types: map[string]*ir.TypeDef{
			"LeaseRequest": {
				Name: "LeaseRequest",
				Role: ir.RoleAPIInput,
				Fields: []*ir.FieldDef{
					{Name: "leaseToken", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Secret: true},
					{Name: "optionalSecret", TypeRef: ir.TypeRef{Name: "string"}, Required: false, Secret: true},
					{Name: "final", TypeRef: ir.TypeRef{Name: "boolean"}, Required: false},
				},
			},
			"PlainView": {
				Name: "PlainView",
				Role: ir.RoleEmbeddedStruct,
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
				},
			},
		},
	}

	output, err := rustgen.Generate(schema, rustgen.Options{SchemaName: "secret-demo"})
	if err != nil {
		t.Fatalf("rustgen.Generate: %v", err)
	}
	dir := t.TempDir()
	if err := rustgen.WriteTypes(output, dir); err != nil {
		t.Fatalf("rustgen.WriteTypes: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "src", "types.rs"))
	if err != nil {
		t.Fatalf("read types.rs: %v", err)
	}
	got := string(data)

	if strings.Contains(got, "#[derive(Debug, Clone, PartialEq)]\npub struct LeaseRequest {") {
		t.Errorf("LeaseRequest holds a Secret<T> field and still derives Debug:\n%s", got)
	}
	for _, want := range []string{
		"#[derive(Clone, PartialEq)]\npub struct LeaseRequest {",
		"impl std::fmt::Debug for LeaseRequest {",
		`.field("lease_token", &format_args!("[secret]"))`,
		`.field("optional_secret", &format_args!("[secret]"))`,
		`.field("final", &self.r#final)`,
		"#[derive(Debug, Clone, PartialEq)]\npub struct PlainView {",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("types.rs lacks %q:\n%s", want, got)
		}
	}
	implStart := strings.Index(got, "impl std::fmt::Debug for LeaseRequest {")
	if implStart < 0 {
		t.Fatalf("types.rs missing impl std::fmt::Debug for LeaseRequest:\n%s", got)
	}
	debugBody := got[implStart:]
	debugBody = debugBody[:strings.Index(debugBody, ".finish()")]
	for _, forbidden := range []string{"&self.lease_token", "&self.optional_secret"} {
		if strings.Contains(debugBody, forbidden) {
			t.Errorf("Debug impl for LeaseRequest prints %q:\n%s", forbidden, debugBody)
		}
	}
	if strings.Contains(got, "impl std::fmt::Debug for PlainView") {
		t.Errorf("types.rs unexpectedly contains manual Debug for PlainView:\n%s", got)
	}
}
