package generator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/testpaths"
)

func TestDispatchWritesTypeScriptPerRouteScaffolds(t *testing.T) {
	schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, "fixture-mcp"))
	if err != nil {
		t.Fatalf("load fixture-mcp: %v", err)
	}
	delete(cfg.Outputs, "sdk")
	cfg.Outputs["types"] = map[string]any{"typescript": map[string]any{"enabled": true}}
	cfg.Outputs["api"] = map[string]any{
		"enabled":            true,
		"language":           APILanguageTypeScript,
		"scaffoldsOutputDir": "route-impl",
	}

	serviceDir := t.TempDir()
	outputRoot := testpaths.TempDir(t)
	opts := Options{
		ServicePath: serviceDir,
		OutputRoot:  outputRoot,
		Paths:       testpaths.Local(t),
		Naming:      naming.Default(),
		Clock:       codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
	}
	if _, err := Run(schema, cfg, opts); err != nil {
		t.Fatalf("Run (first): %v", err)
	}

	scaffoldsDir := filepath.Join(serviceDir, "route-impl")
	for _, rel := range []string{
		"README.md",
		"order/implementation.ts",
		"order/get-order.ts",
		"order/list-orders.ts",
		"order/update-order.ts",
		"order/open-return.ts",
	} {
		if _, err := os.Stat(filepath.Join(scaffoldsDir, rel)); err != nil {
			t.Errorf("expected scaffold file %s: %v", rel, err)
		}
	}

	// Re-run preserves user edits.
	custom := "// edited by user\n"
	target := filepath.Join(scaffoldsDir, "order", "get-order.ts")
	if err := os.WriteFile(target, []byte(custom), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(schema, cfg, opts); err != nil {
		t.Fatalf("Run (second): %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(string(got), custom) {
		t.Errorf("scaffold overwritten on re-run: got %q, want %q", got, custom)
	}
}
