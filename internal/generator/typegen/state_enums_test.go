package typegen

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/behaviortypes"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// An owned field a behavior narrows to a named enum of states (D104) is
// that enum on its table's struct, as TypeScript's row types it as the
// states' literals (tsgen's seatsCheck): fixture-seats-db's Sandbox.observed,
// a Reconcile of its status Workflow, is a *SandboxObservedState of the
// Workflow's states, nil before the first observation, beside status, a
// SandboxStatusState; fixture-pool-db's Account.poolAvailability is a
// *AccountPoolAvailability. Payments' and Holds' state, an enum their
// narrowing writes in place, is named for the use's base and the field:
// fixture-payments-db's Order.paymentsState is a *OrderPaymentsState and
// fixture-commerce-db's Checkout.holdsState a *CheckoutHoldsState. A
// Workflow's states are read from its config without the registry, and no
// other field is narrowed then.
func TestAnOwnedFieldABehaviorNarrowsIsItsEnum(t *testing.T) {
	for _, tc := range []struct {
		fixture string
		typ     string
		fields  map[string]string
		enums   map[string][]string
	}{
		{"fixture-seats-db", "Sandbox", map[string]string{"status": "SandboxStatusState", "observed": "*SandboxObservedState", "name": "string"}, map[string][]string{
			"SandboxStatusState":   {"pending", "starting", "running", "stopping", "stopped", "failed", "unreachable"},
			"SandboxObservedState": {"pending", "starting", "running", "stopping", "stopped", "failed", "unreachable"},
		}},
		{"fixture-pool-db", "Account", map[string]string{"poolAvailability": "*AccountPoolAvailability"}, map[string][]string{
			"AccountPoolAvailability": {"open", "near", "out"},
		}},
		{"fixture-payments-db", "Order", map[string]string{"paymentsState": "*OrderPaymentsState", "paymentsCurrency": "string", "status": "OrderStatusState"}, map[string][]string{
			"OrderPaymentsState":  {"unpaid", "pending", "authorized", "paid", "partiallyRefunded", "refunded"},
			"RefundPaymentsState": {"unpaid", "pending", "authorized", "paid", "partiallyRefunded", "refunded"},
		}},
		{"fixture-commerce-db", "Checkout", map[string]string{"holdsState": "*CheckoutHoldsState"}, map[string][]string{
			"CheckoutHoldsState": {"none", "pending", "held", "committed", "released", "returned"},
		}},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			reg := registry.New(naming.Default())
			schema, err := loader.LoadService(filepath.Join(fixturesDir, tc.fixture), loader.WithRegistry(reg))
			if err != nil {
				t.Fatalf("load %s: %v", tc.fixture, err)
			}
			output, err := Generate(schema, Options{SchemaName: tc.fixture, ModulePath: "example.com/schemas/types/go/" + tc.fixture, Registry: reg})
			if err != nil {
				t.Fatalf("generate %s: %v", tc.fixture, err)
			}
			if !output.HasBehaviors() {
				t.Fatal("the module writes no behaviors.go, which declares the state enums")
			}
			for name, values := range tc.enums {
				i := slices.IndexFunc(output.StateEnums, func(e behaviortypes.Enum) bool { return e.Name == name })
				if i < 0 {
					t.Fatalf("no state enum %s among %v", name, stateEnumNames(output))
				}
				var got []string
				for _, member := range output.StateEnums[i].Members {
					got = append(got, member.Value)
				}
				if !slices.Equal(got, values) {
					t.Errorf("%s's values = %v, want %v", name, got, values)
				}
			}
			for field, want := range tc.fields {
				if got := goFieldType(t, output, tc.typ, field); got != want {
					t.Errorf("%s.%s is a %s, want %s", tc.typ, field, got, want)
				}
			}

			// Without the registry, only a Workflow's own states narrow.
			bare, err := Generate(schema, Options{SchemaName: tc.fixture, ModulePath: "example.com/schemas/types/go/" + tc.fixture})
			if err != nil {
				t.Fatalf("generate %s without the registry: %v", tc.fixture, err)
			}
			for _, e := range bare.StateEnums {
				if !strings.HasSuffix(e.Name, "StatusState") {
					t.Errorf("without the registry the module declares %s", e.Name)
				}
			}
		})
	}
}

func stateEnumNames(output *ModuleOutput) []string {
	var names []string
	for _, e := range output.StateEnums {
		names = append(names, e.Name)
	}
	return names
}

func goFieldType(t *testing.T, output *ModuleOutput, typeName, field string) string {
	t.Helper()
	for _, typ := range output.Types {
		if typ.Name != typeName {
			continue
		}
		for _, f := range typ.Fields {
			if f.Name == field {
				return f.GoType
			}
		}
		t.Fatalf("%s has no field %s", typeName, field)
	}
	t.Fatalf("no type %s", typeName)
	return ""
}
