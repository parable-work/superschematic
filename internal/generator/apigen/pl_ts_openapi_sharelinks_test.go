package apigen_test

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// TestPlTsShareLinkHeaderDocumented holds the OpenAPI document of
// fixture-share-api to name the Share-Link header on the operations a share
// link alone reaches, and on no other (#1360).
func TestPlTsShareLinkHeaderDocumented(t *testing.T) {
	reg := registry.New(naming.Default())
	load := func(name string) *ir.Schema {
		schema, err := loader.LoadService(filepath.Join("..", "..", "loader", "tsreader", "testdata", "services", name), loader.WithRegistry(reg))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		return schema
	}
	output, err := apigen.Generate(load("fixture-share-api"), apigen.Options{
		Provider:     sessionauth.Provider{},
		SchemaName:   "fixture-share-api",
		Dependencies: map[string]*ir.Schema{"fixture-share-db": load("fixture-share-db")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !output.OpensToLinks() {
		t.Fatal("the API opens to no link")
	}
	var doc struct {
		Paths map[string]map[string]struct {
			Parameters []struct {
				Name string `json:"name"`
				In   string `json:"in"`
			} `json:"parameters"`
		} `json:"paths"`
	}
	if err := json.Unmarshal([]byte(output.OpenAPISpecRaw), &doc); err != nil {
		t.Fatal(err)
	}
	documented := 0
	for _, endpoint := range output.Endpoints {
		if endpoint.Operation == nil {
			continue
		}
		var names []string
		for _, each := range doc.Paths[endpoint.Path][strings.ToLower(endpoint.Method)].Parameters {
			names = append(names, each.In+" "+each.Name)
		}
		want := endpoint.Operation.AdmitsLink()
		if got := slices.Contains(names, "header "+ir.ShareLinkHeader); got != want {
			t.Errorf("%s: the document names the header: %t, want %t (%v)", endpoint.Name, got, want, names)
		}
		if want {
			documented++
		}
	}
	if documented < 10 {
		t.Errorf("%d operations document the header, want ten and more", documented)
	}
}
