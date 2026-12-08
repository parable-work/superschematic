package generator

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/internal/generator/tsuigen"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// TestTheSDKsUIWritesTheFormAndRecordModels: an API whose
// outputs.sdk.typescript sets ui gets its form and record models beside
// its SDK (#699), at ui/typescript/<api>, the package tsuigen writes, and
// the output root's workspace lists it; the build's expected directories
// name it. Without ui the build writes none, and the workspace is the
// manifest it was.
func TestTheSDKsUIWritesTheFormAndRecordModels(t *testing.T) {
	dir := filepath.Join("tsuigen", "testdata", "services", "fixture-ui-api")
	schema, cfg, err := loader.LoadServiceWithConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	build := func(outputRoot string) {
		t.Helper()
		if _, err := Run(schema, cfg, Options{
			OutputRoot: outputRoot,
			Naming:     naming.Default(),
			Clock:      codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
			Stage:      registry.StageAll,
			SkipFormat: true,
			// Its database, beside it, whose table its @tableOperations
			// serve.
			LoadDependency: func(name string) (*ir.Schema, error) {
				return loader.LoadService(filepath.Join("tsuigen", "testdata", "services", name))
			},
		}); err != nil {
			t.Fatalf("run: %v", err)
		}
	}
	workspaces := func(outputRoot string) []string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(outputRoot, "package.json"))
		if err != nil {
			t.Fatal(err)
		}
		var manifest struct {
			Workspaces []string `json:"workspaces"`
		}
		if err := json.Unmarshal(data, &manifest); err != nil {
			t.Fatal(err)
		}
		return manifest.Workspaces
	}

	outputRoot := t.TempDir()
	build(outputRoot)
	uiDir := UIDir(outputRoot, LangTypeScript, schema.Name)
	for _, file := range []string{tsuigen.ModelsFile, tsuigen.RuntimeFile, tsuigen.ReactFile, tsuigen.IndexFile, "package.json", "tsconfig.json"} {
		if _, err := os.Stat(filepath.Join(uiDir, file)); err != nil {
			t.Errorf("the ui package lacks %s: %v", file, err)
		}
	}
	golden, err := os.ReadFile(filepath.Join("tsuigen", "testdata", "golden", "fixture-ui-api", tsuigen.ModelsFile))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(uiDir, tsuigen.ModelsFile)); err != nil || string(got) != string(golden) {
		t.Errorf("the build's models.ts is not the one tsuigen's golden pins (%v)", err)
	}
	if got := workspaces(outputRoot); !slices.Contains(got, tsgen.UIPackagePattern) {
		t.Errorf("workspaces %v lack %s", got, tsgen.UIPackagePattern)
	}
	dirs, err := ExpectedOutputDirs(outputRoot, cfg, t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(dirs, uiDir) {
		t.Errorf("expected output dirs %v lack %s", dirs, uiDir)
	}

	// Without ui: no package, and no pattern for one.
	plain := *cfg
	plain.Outputs = map[string]any{
		"types": map[string]any{"typescript": map[string]any{"enabled": true}},
		"sdk":   map[string]any{"typescript": map[string]any{"enabled": true}},
	}
	cfg = &plain
	other := t.TempDir()
	build(other)
	if _, err := os.Stat(UIDir(other, LangTypeScript, schema.Name)); !os.IsNotExist(err) {
		t.Errorf("a build without ui wrote the ui package: %v", err)
	}
	if got := workspaces(other); slices.Contains(got, tsgen.UIPackagePattern) {
		t.Errorf("workspaces %v name %s with no package under it", got, tsgen.UIPackagePattern)
	}
}
