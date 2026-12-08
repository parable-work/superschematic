package sdkgen

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	ir "github.com/parable-work/superschematic/ir"
)

// TestSubscribeDeltaPageYieldsRows: the subscribe method of a delta
// subscription of a page decodes each item frame as the one row it carries
// (#927), where it read the row as a page and yielded a page with no items
// (#696). The SDK runs against a server that sends the frames.
func TestSubscribeDeltaPageYieldsRows(t *testing.T) {
	bunPath, err := exec.LookPath("bun")
	if err != nil {
		requireOrSkipTSTooling(t, fmt.Sprintf("bun not available: %v", err))
	}
	tempRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	schema := subscribableSDKSchema()
	orders := schema.OperationSets[0]
	orders.Operations = append(orders.Operations, &ir.FieldDef{
		Name:       "deltaPagedOrders",
		HTTPMethod: "GET",
		RestPath:   "orders-delta-paged",
		Auth:       true,
		Required:   true,
		TypeRef:    ir.TypeRef{Name: "OrderView", IsArray: true},
		Page:       &ir.OperationPage{DefaultLimit: 2, MaxLimit: 5},
		Subscribable: &ir.SubscribableConfig{
			Watches:         []string{"Order"},
			Mode:            ir.SubscribableModeDelta,
			CursorField:     "id",
			ResolvedWatches: []ir.SubscriptionWatch{{Table: "Order", SQLTable: "order"}},
		},
	})
	apiOutput, err := apigen.Generate(schema, subscribableAPIOptions())
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	tsOutput, err := tsgen.Generate(schema, tsgen.Options{SchemaName: schema.Name, Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("tsgen.Generate: %v", err)
	}
	typesDir := writeTypesPackage(t, bunPath, schema, schema.Name, tempRoot)
	sdkDir := filepath.Join(tempRoot, "sdk", "typescript", schema.Name)
	writePagedSDK(t, apiOutput, tsgen.ParseableTypeNames(tsOutput), sdkDir)

	ns, err := os.ReadFile(filepath.Join(sdkDir, "namespaces", "orders.ts"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(ns), "A delta subscription of a page sends each of its rows") {
		t.Fatalf("subscribeDeltaPagedOrders does not decode a row:\n%s", ns)
	}
	if !testing.Short() {
		if err := CompileSDK(sdkDir, typesDir); err != nil {
			t.Fatalf("generated SDK does not type-check: %v", err)
		}
	} else {
		scopeDir := filepath.Join(sdkDir, "node_modules", "@schemas")
		if err := os.MkdirAll(scopeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(typesDir, filepath.Join(scopeDir, schema.Name+"-types")); err != nil {
			t.Fatal(err)
		}
	}

	_, currentFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve current test file path")
	}
	run := exec.Command(bunPath, "test", filepath.Join(filepath.Dir(currentFile), "test_subscribe_delta_page.js"))
	run.Env = append(os.Environ(), "SDK_DIR="+sdkDir)
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("test_subscribe_delta_page.js failed: %v\n%s", err, out)
	}
}
