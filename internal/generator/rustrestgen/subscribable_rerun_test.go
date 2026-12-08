package rustrestgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// A @subscribable read's rerun interval (#1053) reaches the Rust router's
// OperationSubscribable; a read that declares none carries 0, no run on the
// clock.
func TestSubscribableRustRerunInterval(t *testing.T) {
	dbSchema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-db"))
	if err != nil {
		t.Fatalf("load fixture-db: %v", err)
	}
	for want, rerun := range map[string]*int{
		"rerun_interval_seconds: 20 }": new(20),
		"rerun_interval_seconds: 0 }":  nil,
	} {
		withRerun := func(schema *ir.Schema) {
			withSubscribableGetTenant(schema)
			for _, set := range schema.OperationSets {
				for _, op := range set.Operations {
					if op.Subscribable != nil {
						op.Subscribable.RerunIntervalSeconds = rerun
					}
				}
			}
		}
		output := generateRustAPI(t, "fixture-api", true, "fixture-db", dbSchema, withoutEncryption, withRerun)
		outDir := t.TempDir()
		output.RuntimeDepPath = "../runtime"
		if err := WriteAPI(output, outDir); err != nil {
			t.Fatalf("WriteAPI: %v", err)
		}
		routerBytes, err := os.ReadFile(filepath.Join(outDir, "src", "router.rs"))
		if err != nil {
			t.Fatalf("read router.rs: %v", err)
		}
		if !strings.Contains(string(routerBytes), "max_lifetime_seconds: 30, "+want) {
			t.Errorf("router.rs missing %q", want)
		}
	}
}
