package apigen_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/loader"
)

// A @subscribable read's rerun interval (#1053) reaches the Go server's
// runtimesubscribe.Config and the OpenAPI document's extension; a read that
// declares none carries neither.
func TestSubscribableGoRerunInterval(t *testing.T) {
	for name, rerun := range map[string]*int{"declared": new(20), "not declared": nil} {
		t.Run(name, func(t *testing.T) {
			apiSchema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-api"))
			if err != nil {
				t.Fatalf("load fixture-api: %v", err)
			}
			dbSchema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-db"))
			if err != nil {
				t.Fatalf("load fixture-db: %v", err)
			}
			markGetTenantSubscribable(apiSchema)
			for _, set := range apiSchema.OperationSets {
				for _, op := range set.Operations {
					if op.Subscribable != nil {
						op.Subscribable.RerunIntervalSeconds = rerun
					}
				}
			}
			output, err := apigen.Generate(apiSchema, apigen.Options{
				Provider:       sessionauth.Provider{},
				SchemaName:     "fixture-api",
				ModulePath:     "example.com/schemas/api/fixture-api",
				TypesModule:    "example.com/schemas/types/go/fixture-api",
				IsPublic:       true,
				UpstreamSchema: "fixture-db",
				UpstreamIR:     dbSchema,
			})
			if err != nil {
				t.Fatalf("apigen.Generate: %v", err)
			}
			dir := t.TempDir()
			if err := apigen.WriteAPI(output, dir); err != nil {
				t.Fatalf("WriteAPI: %v", err)
			}
			subBytes, err := os.ReadFile(filepath.Join(dir, "subscribable.go"))
			if err != nil {
				t.Fatalf("read subscribable.go: %v", err)
			}
			const want = "RerunInterval:       20 * time.Second,"
			if got := strings.Contains(string(subBytes), want); got != (rerun != nil) {
				t.Errorf("subscribable.go holds %q: %v, want %v\n%s", want, got, rerun != nil, subBytes)
			}

			var doc map[string]any
			if err := json.Unmarshal([]byte(output.OpenAPISpecRaw), &doc); err != nil {
				t.Fatalf("unmarshal OpenAPI: %v", err)
			}
			var found bool
			for _, item := range doc["paths"].(map[string]any) {
				get, _ := item.(map[string]any)["get"].(map[string]any)
				ext, ok := get["x-superschematic-subscribable"].(map[string]any)
				if !ok {
					continue
				}
				found = true
				value, has := ext["rerunIntervalSeconds"]
				if has != (rerun != nil) || (has && value != float64(20)) {
					t.Errorf("x-superschematic-subscribable = %+v, want rerunIntervalSeconds %v", ext, rerun != nil)
				}
			}
			if !found {
				t.Fatal("no operation of the OpenAPI document carries x-superschematic-subscribable")
			}
		})
	}
}
