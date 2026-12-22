package ormgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/typegen"
	"github.com/parable-work/superschematic/internal/testpaths"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// queryPackageOn is go.orm_query_package = "on" with FindPage off, as a
// database that splits its filters out sets them.
var queryPackageOn = naming.Naming{Go: naming.GoConfig{ORMQueryPackage: naming.GoOn, ORMFindPage: naming.GoORMFindPageOff}}

// TestQueryPackageCompiles writes fixture-db's ORM with its filters in the
// package query/ and builds and vets it, with a caller outside the ORM that
// uses the filters by the names it always had. Its Tenant has a field named
// conditions, as the filters' clause builder is. A second write with the
// option off puts query.go back in the ORM's package and removes query/.
func TestQueryPackageCompiles(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	const name = "fixture-db"
	schema, err := loader.LoadService(filepath.Join(fixturesDir, name))
	if err != nil {
		t.Fatalf("load %s: %v", name, err)
	}
	renamed := false
	for _, typ := range schema.Types {
		for _, field := range typ.Fields {
			if typ.Name == "Tenant" && field.Name == "name" {
				field.Name, renamed = "conditions", true
			}
		}
	}
	if !renamed {
		t.Fatalf("%s has no Tenant.name", name)
	}
	paths := testpaths.Local(t)
	clock := codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	typesModule := "example.com/schemas/types/go/" + name
	ormModule := "example.com/schemas/orm/" + name
	root := t.TempDir()
	typesDir := filepath.Join(root, "types", "go", name)
	ormDir := filepath.Join(root, "orm", name)
	typesOutput, err := typegen.Generate(schema, typegen.Options{SchemaName: name, ModulePath: typesModule, Clock: clock})
	if err != nil {
		t.Fatalf("generate types: %v", err)
	}
	if err := typegen.SetReplacePaths(typesOutput, paths, typesDir); err != nil {
		t.Fatal(err)
	}
	if err := typegen.WriteTypes(typesOutput, typesDir); err != nil {
		t.Fatal(err)
	}
	write := func(n naming.Naming) *ORMOutput {
		t.Helper()
		output, err := Generate(schema, Options{SchemaName: name, ModulePath: ormModule, TypesModule: typesModule, Clock: clock, Naming: n})
		if err != nil {
			t.Fatalf("generate orm: %v", err)
		}
		if err := SetReplacePaths(output, paths, ormDir); err != nil {
			t.Fatal(err)
		}
		if err := WriteORM(output, ormDir); err != nil {
			t.Fatalf("write orm: %v", err)
		}
		return output
	}

	output := write(queryPackageOn)
	if !output.QueryPackage {
		t.Fatal("QueryPackage = false under go.orm_query_package = \"on\"")
	}
	if _, err := os.Stat(filepath.Join(ormDir, "query.go")); !os.IsNotExist(err) {
		t.Errorf("the ORM's package still has query.go (%v)", err)
	}
	if got := generatedFile(t, ormDir, filepath.Join("query", "query.go")); !strings.Contains(got, "\npackage query\n") {
		t.Error("query/query.go is not package query")
	}
	repo := output.Repositories[0].TypeName
	aliases := generatedFile(t, ormDir, "query_aliases.go")
	for _, want := range []string{
		"type " + repo + "Filter = query." + repo + "Filter",
		"func appendFilterValue[T any](",
	} {
		if !strings.Contains(aliases, want) {
			t.Errorf("query_aliases.go has no %q", want)
		}
	}

	// A caller outside the ORM keeps the names it used.
	caller := filepath.Join(ormDir, "internal", "caller")
	if err := os.MkdirAll(caller, 0o755); err != nil {
		t.Fatal(err)
	}
	src := "package caller\n\nimport orm \"" + ormModule + "\"\n\nvar Filter = &orm." + repo + "Filter{}\n"
	if err := os.WriteFile(filepath.Join(caller, "caller.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	tidyGeneratedModule(t, ormDir)
	for _, args := range [][]string{{"build", "./..."}, {"vet", "./..."}} {
		cmd := exec.Command("go", args...)
		cmd.Dir = ormDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go %s with the query package: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	if err := os.RemoveAll(filepath.Join(ormDir, "internal")); err != nil {
		t.Fatal(err)
	}

	write(naming.Naming{Go: naming.GoConfig{ORMFindPage: naming.GoORMFindPageOff}})
	for _, gone := range []string{"query", "query_aliases.go"} {
		if _, err := os.Stat(filepath.Join(ormDir, gone)); !os.IsNotExist(err) {
			t.Errorf("%s is still there with the option off (%v)", gone, err)
		}
	}
	if got := generatedFile(t, ormDir, "query.go"); !strings.Contains(got, "\npackage orm\n") {
		t.Error("query.go is not back in package orm")
	}
	tidyGeneratedModule(t, ormDir)
	cmd := exec.Command("go", "build", "./...")
	cmd.Dir = ormDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build with the option off again: %v\n%s", err, out)
	}
}

// TestQueryPackageRefusals keeps one package under the option for a
// database whose filters the ORM must reach inside, and with FindPage on.
func TestQueryPackageRefusals(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-db"))
	if err != nil {
		t.Fatal(err)
	}
	output, err := Generate(schema, Options{SchemaName: "fixture-db", ModulePath: "example.com/orm", TypesModule: "example.com/types",
		Naming: naming.Naming{Go: naming.GoConfig{ORMQueryPackage: naming.GoOn}}})
	if err != nil {
		t.Fatal(err)
	}
	if output.QueryPackage || !slices.Contains(queryPackageRefusals(output), `its go.orm_find_page is "on"`) {
		t.Fatalf("with FindPage on: QueryPackage = %v, refusals %q", output.QueryPackage, queryPackageRefusals(output))
	}
	output, err = Generate(schema, Options{SchemaName: "fixture-db", ModulePath: "example.com/orm", TypesModule: "example.com/types", Naming: queryPackageOn})
	if err != nil {
		t.Fatal(err)
	}
	output.Access = &AccessModel{Held: true}
	if got := queryPackageRefusals(output); !slices.Contains(got, "its reads keep to an access scope") {
		t.Fatalf("refusals of a held database: %q", got)
	}
}

// TestQueryPackageRefusesSeats keeps one package for a database with a Seats
// table, whose filters call the ORM's package's ParseUserID.
func TestQueryPackageRefusesSeats(t *testing.T) {
	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-seats-db"), loader.WithRegistry(reg))
	if err != nil {
		t.Fatal(err)
	}
	output, err := Generate(schema, Options{SchemaName: "fixture-seats-db", ModulePath: "example.com/orm", TypesModule: "example.com/types", Naming: queryPackageOn, Registry: reg})
	if err != nil {
		t.Fatal(err)
	}
	if got := queryPackageRefusals(output); output.QueryPackage || !slices.Equal(got, []string{"a table implements Seats"}) {
		t.Fatalf("QueryPackage = %v, refusals %q", output.QueryPackage, got)
	}
}

// TestWriteORMRelativeDir writes the ORM to a relative directory: query.go
// goes where the option puts it, under that directory once.
func TestWriteORMRelativeDir(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		naming naming.Naming
		want   string
	}{
		{"off", naming.Naming{}, "query.go"},
		{"on", queryPackageOn, filepath.Join("query", "query.go")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output, err := Generate(schema, Options{SchemaName: "fixture-db", ModulePath: "example.com/orm", TypesModule: "example.com/types", Naming: tc.naming})
			if err != nil {
				t.Fatal(err)
			}
			t.Chdir(t.TempDir())
			dir := filepath.Join("out", "orm")
			if err := WriteORM(output, dir); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(dir, tc.want)); err != nil {
				t.Error(err)
			}
			if _, err := os.Stat(filepath.Join(dir, "out")); !os.IsNotExist(err) {
				t.Errorf("the output directory is joined twice (%v)", err)
			}
		})
	}
}
