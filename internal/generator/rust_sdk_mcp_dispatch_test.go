package generator

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/loader"
)

// TestRunWritesTheRustSDKsToolDispatchWhenTheConfigAsks: a build of
// fixture-mcp whose config sets outputs.sdk.rust.mcpDispatch writes
// src/tool_dispatch.rs into the Rust SDK crate and names the module in
// src/lib.rs; the same build without the member writes neither.
func TestRunWritesTheRustSDKsToolDispatchWhenTheConfigAsks(t *testing.T) {
	for _, dispatch := range []bool{false, true} {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, "fixture-mcp"))
		if err != nil {
			t.Fatalf("load fixture-mcp: %v", err)
		}
		cfg.Outputs["types"] = map[string]any{"go": map[string]any{"enabled": true}, "rust": map[string]any{"enabled": true}}
		rust := map[string]any{"enabled": true}
		if dispatch {
			rust["mcpDispatch"] = true
		}
		cfg.Outputs["sdk"] = map[string]any{"rust": rust}
		outputRoot := t.TempDir()
		clock := codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
		if _, err := Run(schema, cfg, Options{OutputRoot: outputRoot, Clock: clock}); err != nil {
			t.Fatalf("run fixture-mcp (mcpDispatch %t): %v", dispatch, err)
		}
		crate := SDKDir(outputRoot, "rust", "fixture-mcp")
		lib, err := os.ReadFile(filepath.Join(crate, "src", "lib.rs"))
		if err != nil {
			t.Fatal(err)
		}
		source, err := os.ReadFile(filepath.Join(crate, "src", "tool_dispatch.rs"))
		if !dispatch {
			if !errors.Is(err, fs.ErrNotExist) || strings.Contains(string(lib), "tool_dispatch") {
				t.Errorf("without mcpDispatch the crate has a tool dispatch (%v)", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(lib), "pub mod tool_dispatch;") || !strings.Contains(string(source), `"order.getOrder" => Box::pin(async move {`) {
			t.Errorf("with mcpDispatch src/lib.rs or src/tool_dispatch.rs lacks the dispatch")
		}
	}
}
