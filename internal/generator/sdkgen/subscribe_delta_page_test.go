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
	bunPath, sdkDir, typesDir := writeDeltaPageSDK(t)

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
		if err := os.Symlink(typesDir, filepath.Join(scopeDir, subscribableService+"-types")); err != nil {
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

// writeDeltaPageSDK writes fixture-sub-api's TypeScript SDK with a delta
// subscription of a page beside its delta list, orderFeed, and its types
// package, and returns bun, the SDK's directory and the types package's.
func writeDeltaPageSDK(t *testing.T) (bunPath, sdkDir, typesDir string) {
	t.Helper()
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
	typesDir = writeTypesPackage(t, bunPath, schema, schema.Name, tempRoot)
	sdkDir = filepath.Join(tempRoot, "sdk", "typescript", schema.Name)
	writePagedSDK(t, apiOutput, tsgen.ParseableTypeNames(tsOutput), sdkDir)

	return bunPath, sdkDir, typesDir
}

// TestDeltaSubscriptionsAreTypedByRow: the subscribe method of a delta
// subscription of a list or a page yields one row at a time (#927), and the
// TypeScript SDK types it by the row, as the Go, Python and Rust SDKs do
// (#696). The live client's query of a delta list is still the list.
func TestDeltaSubscriptionsAreTypedByRow(t *testing.T) {
	_, sdkDir, typesDir := writeDeltaPageSDK(t)

	ns, err := os.ReadFile(filepath.Join(sdkDir, "namespaces", "orders.ts"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"public async *subscribeOrderFeed(\n    params?: any,\n    options?: AbortSignal | SubscribeOptions\n  ): AsyncIterable<OrderView> {",
		"yield* this.client.subscribe<OrderView>(\n      `/api/order-feed`",
		"): AsyncIterable<OrderView> {\n    const decode = (result: any): OrderView => {\n      // A delta subscription of a page",
		// A snapshot subscription of a list yields the list.
		"public async *subscribeListOrders(\n    options?: AbortSignal | SubscribeOptions\n  ): AsyncIterable<OrderView[]> {",
	} {
		if !strings.Contains(string(ns), want) {
			t.Errorf("namespaces/orders.ts lacks %q", want)
		}
	}
	live, err := os.ReadFile(filepath.Join(sdkDir, "live.ts"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "public orderFeed(params?: MethodArgs<OrdersNamespace['subscribeOrderFeed']>[0]): Query<Streamed<OrdersNamespace['subscribeOrderFeed']>[]> {"; !strings.Contains(string(live), want) {
		t.Errorf("live.ts lacks %q:\n%s", want, live)
	}
	if t.Failed() || testing.Short() {
		return
	}

	// The types hold where the site's code reads them.
	check := `import type { OrderView } from '@schemas/fixture-sub-api-types';
import type { FixtureSubApiSDK } from './index';
import { FixtureSubApiLive } from './live';
import { useOrderFeed } from './react';
import type { FixtureSubApiReads } from './live';

export async function rows(sdk: FixtureSubApiSDK): Promise<string[]> {
  const out: string[] = [];
  for await (const row of sdk.orders.subscribeOrderFeed({ status: 'open' })) {
    const order: OrderView = row;
    out.push(order.status);
  }
  for await (const row of sdk.orders.subscribeDeltaPagedOrders({})) {
    const order: OrderView = row;
    out.push(order.status);
  }
  return out;
}

export function feed(sdk: FixtureSubApiSDK): OrderView[] {
  const state = new FixtureSubApiLive(sdk).orders.orderFeed({ status: 'open' }).getSnapshot();
  return state.status === 'success' ? state.data : [];
}

export function hook(): OrderView[] {
  const state = useOrderFeed({ status: 'open' });
  return state.status === 'success' ? state.data : [];
}

export const data: FixtureSubApiReads['orders.orderFeed']['data'] = [] as OrderView[];
`
	if err := os.WriteFile(filepath.Join(sdkDir, "rows_typecheck.ts"), []byte(check), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CompileSDK(sdkDir, typesDir); err != nil {
		t.Fatalf("a delta subscription's rows do not type-check: %v", err)
	}
}
