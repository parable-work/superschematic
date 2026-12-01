package rustrestgen

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/registry"
	ir "github.com/parable-work/superschematic/ir"
)

// TestTableOperationKindsCompleteness walks every kind in
// ir.TableOperationKinds and verifies rustrestgen handles every one: either
// serving it in src/tables.rs or explicitly leaving it to the implementation
// by name in UnservedTables (merge is left to the implementation on purpose,
// D147). Adding a new TableOperationKind without wiring it into rustrestgen
// fails this test.
func TestTableOperationKindsCompleteness(t *testing.T) {
	reg := registry.New(naming.Default())
	db, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-tracker-db"), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load fixture-tracker-db: %v", err)
	}
	api, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-tracker-api"), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load fixture-tracker-api: %v", err)
	}
	opts := Options{
		SchemaName:   "fixture-tracker-api",
		Dependencies: map[string]*ir.Schema{"fixture-tracker-db": db},
		Naming:       naming.Default(),
		Clock:        codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
	}
	apiOut, err := apiOutputOf(api, apiSource{}, opts)
	if err != nil {
		t.Fatalf("apiOutputOf: %v", err)
	}
	output, err := Generate(api, apiOut, opts)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	served := map[string]bool{}
	rustByOp := map[string]EndpointInfo{}
	for _, ep := range output.Endpoints {
		rustByOp[ep.Namespace+"."+ep.Name] = ep
		if ep.Table != nil {
			served[ep.Table.Kind] = true
		}
	}
	unservedReasons := map[string]string{}
	for _, u := range output.UnservedTables {
		unservedReasons[u.Operation] = u.Reason
	}
	unservedKinds := map[string]string{}
	for _, ep := range apiOut.Endpoints {
		to := ep.TableOperation()
		if to == nil {
			continue
		}
		key := ep.Namespace + "." + ep.Name
		rustEp, ok := rustByOp[key]
		if !ok || rustEp.Table != nil {
			continue
		}
		if reason, ok := unservedReasons[key]; ok {
			unservedKinds[to.Kind] = reason
		}
	}

	// Kinds rustrestgen intentionally leaves to the implementation by name,
	// with a substring its unserved reason names.
	expectedUnserved := map[string]string{
		ir.TableOperationMerge: "merge_into",
	}

	for _, kind := range ir.TableOperationKinds {
		isServed := served[kind]
		wantReason, isExpectedUnserved := expectedUnserved[kind]
		switch {
		case isServed && isExpectedUnserved:
			t.Errorf("rustrestgen: kind %q is served in tables.rs and also listed in expectedUnserved", kind)
		case isServed:
			// Served by tables.rs.
		case isExpectedUnserved:
			reason, ok := unservedKinds[kind]
			if !ok {
				t.Errorf("rustrestgen: kind %q is expected unserved, but UnservedTables did not report an operation of that kind: %+v", kind, output.UnservedTables)
			} else if !strings.Contains(reason, wantReason) {
				t.Errorf("rustrestgen: kind %q unserved reason = %q, want substring %q", kind, reason, wantReason)
			}
		default:
			t.Errorf("rustrestgen: table operation kind %q (from ir.TableOperationKinds) is neither served nor explicitly left to the implementation", kind)
		}
	}
}
