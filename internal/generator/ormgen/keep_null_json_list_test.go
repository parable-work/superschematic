package ormgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/loader"
)

// keepNullJSONLists is the naming file that sets go.json_list_null_elements
// = "keep".
var keepNullJSONLists = naming.Naming{Go: naming.GoConfig{JSONListNullElements: naming.GoJSONListNullKeep}}

// blobsField generates the ORM of listFiltersSchema under n and returns the
// Sample repository and its Generic.JSON list field blobs.
func blobsField(t *testing.T, n naming.Naming) (Repository, Field) {
	t.Helper()
	serviceDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(serviceDir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(serviceDir, "schema.config.json"), []byte(`{"name": "list-filters-db", "kind": "DB", "outputs": {"types": {"go": {"enabled": true}}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(serviceDir, "src", "lists.schema.json"), []byte(listFiltersSchema), 0o644); err != nil {
		t.Fatal(err)
	}
	schema, err := loader.LoadService(serviceDir)
	if err != nil {
		t.Fatalf("load schema: %v", err)
	}
	output, err := Generate(schema, Options{
		SchemaName:  "list-filters-db",
		ModulePath:  "example.com/schemas/orm/list-filters-db",
		TypesModule: "example.com/schemas/types/go/list-filters-db",
		Naming:      n,
	})
	if err != nil {
		t.Fatalf("ormgen: %v", err)
	}
	for _, repo := range output.Repositories {
		for _, field := range repo.Fields {
			if field.Name == "blobs" {
				return repo, field
			}
		}
	}
	t.Fatal("no repository has the Generic.JSON list field blobs")
	return Repository{}, Field{}
}

// TestGenericJSONListNullElementsFollowTheNamingKey checks that the ORM
// treats a null element of a Generic.JSON list as go.json_list_null_elements
// says, as the generated types do. Under "refuse" (the default) a read
// refuses it and a write checks for it. Under "keep" a read of the row or of
// its history decodes it as the JSON null token, and a write keeps it: a
// stored list that holds a null must not fail every read of its row.
func TestGenericJSONListNullElementsFollowTheNamingKey(t *testing.T) {
	repo, refuse := blobsField(t, naming.Naming{})
	if refuse.KeepsNullJSONElements {
		t.Fatal(`under "refuse" the field keeps null elements`)
	}
	if call := refuse.JSONDecodeCall("raw", "&dst"); !strings.HasPrefix(call, "unmarshalJSONListFieldValue(") {
		t.Errorf(`under "refuse" the decode is %s, want unmarshalJSONListFieldValue`, call)
	}
	if !hasField(repo.GenericJSONListFields(), "blobs") {
		t.Error(`under "refuse" a write does not check blobs for a null element`)
	}

	repo, keep := blobsField(t, keepNullJSONLists)
	if !keep.KeepsNullJSONElements {
		t.Fatal(`under "keep" the field refuses null elements`)
	}
	if call := keep.JSONDecodeCall("raw", "&dst"); call != "unmarshalJSONFieldValue(raw, &dst)" {
		t.Errorf(`under "keep" the decode is %s, want unmarshalJSONFieldValue(raw, &dst)`, call)
	}
	if keep.NativeGenericJSONList() {
		t.Error(`under "keep" a scan of the native column checks for a null element`)
	}
	if hasField(repo.GenericJSONListFields(), "blobs") {
		t.Error(`under "keep" a write refuses a null element of blobs`)
	}
}

func hasField(fields []Field, name string) bool {
	for _, field := range fields {
		if field.Name == name {
			return true
		}
	}
	return false
}
