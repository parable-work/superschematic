package apigen_test

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/permcatalog"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// TestOpenAPIAudienceLevels: an operation that writes a row of a table
// whose @audience lists levels declares the 403 that names the level its
// caller lacks, and one that reads declares none (#1324).
func TestOpenAPIAudienceLevels(t *testing.T) {
	load := func(name string) *ir.Schema {
		schema, err := loader.LoadService(filepath.Join(fixturesDir, name))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		return schema
	}
	output, err := apigen.Generate(load("fixture-audience-levels-api"), apigen.Options{
		Provider:     sessionauth.Provider{},
		SchemaName:   "fixture-audience-levels-api",
		ModulePath:   "example.com/schemas/api/fixture-audience-levels-api",
		TypesModule:  "example.com/schemas/types/go/fixture-audience-levels-api",
		Dependencies: map[string]*ir.Schema{"fixture-audience-levels-db": load("fixture-audience-levels-db")},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	var doc struct {
		Paths map[string]map[string]struct {
			OperationID string `json:"operationId"`
			Responses   map[string]struct {
				Description string `json:"description"`
			} `json:"responses"`
		} `json:"paths"`
	}
	if err := json.Unmarshal([]byte(output.OpenAPISpecRaw), &doc); err != nil {
		t.Fatal(err)
	}
	const names = "details.needs names the level it lacks (comment, edit)"
	var writes, reads int
	for path, methods := range doc.Paths {
		for method, operation := range methods {
			got := strings.Contains(operation.Responses["403"].Description, names)
			read := method == "get" || strings.Contains(path, "/list-") || strings.Contains(path, "/get-") || strings.HasSuffix(path, "/mark-read")
			switch {
			case read:
				reads++
				if got && !strings.HasSuffix(path, "/mark-read") {
					t.Errorf("%s %s reads, and declares the 403 of a level", method, path)
				}
			default:
				writes++
				if !got {
					t.Errorf("%s %s writes, and its 403 names no level: %+v", method, path, operation.Responses["403"])
				}
			}
		}
	}
	if writes < 10 || reads < 5 {
		t.Errorf("the document holds %d writes and %d reads", writes, reads)
	}
}

// TestPermissionCatalogSharePermission: the catalog lists a table's
// sharePermission under the operations that may change whom a row is shared
// with, an update whose body says so and a proposal, and no other (#1324).
func TestPermissionCatalogSharePermission(t *testing.T) {
	load := func(name string) *ir.Schema {
		schema, err := loader.LoadService(filepath.Join(fixturesDir, name))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		return schema
	}
	output, err := apigen.Generate(load("fixture-audience-levels-api"), apigen.Options{
		Provider:     sessionauth.Provider{},
		SchemaName:   "fixture-audience-levels-api",
		ModulePath:   "example.com/schemas/api/fixture-audience-levels-api",
		TypesModule:  "example.com/schemas/types/go/fixture-audience-levels-api",
		Dependencies: map[string]*ir.Schema{"fixture-audience-levels-db": load("fixture-audience-levels-db")},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	catalog, err := permcatalog.Parse([]byte(output.PermissionCatalogJSON))
	if err != nil {
		t.Fatal(err)
	}
	for _, permission := range catalog.Permissions {
		if permission.Name != "library.share" {
			continue
		}
		// updateDocument's body names none of the fields.
		if want := []string{"DocumentRevisionsProposeHandler", "LibraryUpdateFolderHandler"}; !slices.Equal(permission.Operations, want) {
			t.Errorf("library.share is under %v, want %v", permission.Operations, want)
		}
		return
	}
	t.Errorf("the catalog lists no library.share: %s", output.PermissionCatalogJSON)
}
