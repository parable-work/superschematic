package rustgen

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// TestPtServersKeptNullsValidate: validate() looks through both Options of a
// parameter null is a value of, in one pattern, as clippy asks (#1360). A
// parameter that takes no null stays one Option.
func TestPtServersKeptNullsValidate(t *testing.T) {
	reg := registry.New(naming.Default())
	schemas := map[string]*ir.Schema{}
	for _, service := range []string{"fixture-pt-servers-db", "fixture-pt-servers-api"} {
		schema, err := loader.LoadService(filepath.Join(fixturesDir, service), loader.WithRegistry(reg))
		if err != nil {
			t.Fatalf("load %s: %v", service, err)
		}
		schemas[service] = schema
	}
	output, err := Generate(schemas["fixture-pt-servers-api"], Options{
		SchemaName:   "fixture-pt-servers-api",
		Naming:       rustTable(naming.RustOff, naming.RustOn),
		Dependencies: map[string]*ir.Schema{"fixture-pt-servers-db": schemas["fixture-pt-servers-db"]},
		Clock:        codegen.FixedClock(time.Unix(0, 0).UTC()),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, typ := range output.Types {
		if typ.Name != "PageTreeMoveToInput" {
			continue
		}
		types := map[string]string{}
		for _, field := range typ.Fields {
			types[field.Name] = field.RustType
		}
		if types["parent"] != "Option<Option<String>>" || types["before"] != "Option<String>" {
			t.Errorf("the fields are %v", types)
		}
		if n := strings.Count(typ.ValidateBody, "if let Some(Some("); n != 1 {
			t.Errorf("validate() looks through two Options %d times, want once:\n%s", n, typ.ValidateBody)
		}
		return
	}
	t.Fatal("no PageTreeMoveToInput")
}
