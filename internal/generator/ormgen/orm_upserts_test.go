package ormgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/registry"
	ir "github.com/parable-work/superschematic/ir"
)

// upsertsOff is the naming file that sets go.orm_upserts = "off".
var upsertsOff = naming.Naming{Go: naming.GoConfig{ORMUpserts: naming.GoORMUpsertsOff}}

// loadWithRegistry loads fixture with the core's registry, which declares
// the behaviors a fixture's tables compose.
func loadWithRegistry(t *testing.T, fixture string) (*ir.Schema, *registry.Registry) {
	t.Helper()
	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(filepath.Join(fixturesDir, fixture), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", fixture, err)
	}
	return schema, reg
}

// ormFilesOf generates fixture's ORM with the options configure sets and
// returns its files by name.
func ormFilesOf(t *testing.T, fixture string, configure func(*Options)) map[string]string {
	t.Helper()
	schema, reg := loadWithRegistry(t, fixture)
	opts := Options{SchemaName: fixture, ModulePath: "example.com/schemas/orm/" + fixture, TypesModule: "example.com/schemas/types/go/" + fixture, Registry: reg}
	configure(&opts)
	output, err := Generate(schema, opts)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := WriteORM(output, dir); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		files[entry.Name()] = string(data)
	}
	return files
}

// TestORMUpsertsOff: with go.orm_upserts left out, or "on" written out,
// the ORM is the core's; under "off" no repository, interface or no-op
// repository has UpsertOne, UpsertOneResult or UpsertMany, nor the code
// only they run, on Postgres or SQLite, a table with behaviors among them,
// and the rest of each file is there. sqlite.go's table helpers, which
// every SQLite repository shares, stay. Outside -short, the module of each
// fixture builds and vets under "off".
func TestORMUpsertsOff(t *testing.T) {
	upserts := []string{") UpsertOne(", ") UpsertOneResult(", ") UpsertMany(", ") upsertRow(", ") upsertBatches(", ") upsertReturned(", ") rowsOfKeys(", ") heldOfKey("}
	for _, fixture := range []string{"fixture-db", "fixture-workflow-db"} {
		t.Run(fixture, func(t *testing.T) {
			sqlite := func(o *Options) { o.SQLite = true }
			core := ormFilesOf(t, fixture, sqlite)
			on := ormFilesOf(t, fixture, func(o *Options) {
				sqlite(o)
				o.Naming = naming.Naming{Go: naming.GoConfig{ORMUpserts: naming.GoORMUpsertsOn}}
			})
			for name, text := range core {
				if on[name] != text {
					t.Errorf(`go.orm_upserts = "on" written out changes %s`, name)
				}
			}
			had := false
			for _, text := range core {
				had = had || strings.Contains(text, ") UpsertOne(")
			}
			if !had {
				t.Fatalf("%s's core ORM has no UpsertOne to leave out", fixture)
			}
			off := ormFilesOf(t, fixture, func(o *Options) {
				sqlite(o)
				o.Naming = upsertsOff
			})
			for name, text := range off {
				if name == "sqlite.go" {
					continue
				}
				for _, method := range upserts {
					if strings.Contains(text, method) {
						t.Errorf(`go.orm_upserts = "off": %s declares %q`, name, strings.Trim(method, ") ("))
					}
				}
				if strings.HasPrefix(name, "repository_") && (!strings.Contains(text, ") CreateOne(") || !strings.Contains(text, ") UpdateOne(")) {
					t.Errorf(`go.orm_upserts = "off" drops more than the upserts from %s`, name)
				}
			}
			if !strings.Contains(off["interfaces.go"], "UpdateOne(ctx context.Context") {
				t.Error(`go.orm_upserts = "off" drops the interfaces' other methods`)
			}
			if testing.Short() {
				return
			}
			schema, reg := loadWithRegistry(t, fixture)
			ormDir := generateORMModuleOf(t, schema, fixture, func(o *Options) {
				sqlite(o)
				o.Registry = reg
				o.Naming = upsertsOff
			})
			tidyGeneratedModule(t, ormDir)
			for _, args := range [][]string{{"build", "./..."}, {"vet", "./..."}} {
				cmd := exec.Command("go", args...)
				cmd.Dir = ormDir
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("go %s in the generated ORM module: %v\n%s", strings.Join(args, " "), err, out)
				}
			}
		})
	}
}
