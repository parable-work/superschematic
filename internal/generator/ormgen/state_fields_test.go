package ormgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/typegen"
	"github.com/parable-work/superschematic/internal/testpaths"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// seatsStateCheck is the file the Go compiler checks fixture-seats-db's
// ORM against, as TypeScript's seatsCheck checks its orm.ts (D104): the
// row's observed, a Reconcile's, is one of the states of the Workflow its
// config names, or nil before the first observation; <Type>Filter filters
// it by those states; and the status beside it is its own Workflow's.
const seatsStateCheck = `package orm

import types "example.com/schemas/types/go/fixture-seats-db"

var unreachable = SandboxObservedStateUnreachable

var observedRow = types.Sandbox{Name: "box", Status: types.SandboxStatusStateRunning, Observed: &unreachable}

var unobservedRow = types.Sandbox{Name: "box", Observed: nil}

var observedFilter = SandboxFilter{Observed: &StateFilter[SandboxObservedState]{In: []SandboxObservedState{SandboxObservedStateRunning, SandboxObservedStateUnreachable}}}

func observedState(row *types.Sandbox) (types.SandboxObservedState, bool) {
	if row.Observed == nil {
		return "", false
	}
	return *row.Observed, true
}
`

// seatsStateMisuse are statements each of which the compiler refuses on
// fixture-seats-db's ORM, as seatsCheck's @ts-expect-error lines are
// refused: a string is no state, and a filter of observed takes its
// states, not strings.
var seatsStateMisuse = map[string]string{
	"a string as the row's observed": `var lost = "lost"
var _ = types.Sandbox{Observed: &lost}`,
	"a string filter of observed": `var _ = SandboxFilter{Observed: &StringFilter{}}`,
	"a status state as observed": `var status = types.SandboxStatusStateRunning
var _ = types.Sandbox{Observed: &status}`,
}

// poolStateCheck checks fixture-pool-db's ORM: a Pool member's
// availability is one of its availabilities, or nil, on the row and its
// filter.
const poolStateCheck = `package orm

import types "example.com/schemas/types/go/fixture-pool-db"

var out = AccountPoolAvailabilityOut

var outRow = types.Account{PoolAvailability: &out}

var outFilter = AccountFilter{PoolAvailability: &StateFilter[AccountPoolAvailability]{Eq: &out}}
`

// paymentsStateCheck checks fixture-payments-db's ORM: Payments' state,
// an enum its narrowing writes in place, is named for the use's base and
// the field, OrderPaymentsState and RefundPaymentsState, one of Payments'
// states or nil, on the row and its filter.
const paymentsStateCheck = `package orm

import types "example.com/schemas/types/go/fixture-payments-db"

var paid = OrderPaymentsStatePaid

var paidRow = types.Order{Title: "tea", PaymentsState: &paid}

var paidFilter = OrderFilter{PaymentsState: &StateFilter[OrderPaymentsState]{Eq: &paid}}

var refundedFilter = RefundFilter{PaymentsState: &StateFilter[RefundPaymentsState]{In: []RefundPaymentsState{RefundPaymentsStateRefunded, RefundPaymentsStatePartiallyRefunded}}}

func paymentsState(row *types.Order) string {
	if row.PaymentsState == nil {
		return ""
	}
	return string(*row.PaymentsState)
}
`

// paymentsStateMisuse are refused on fixture-payments-db's ORM: a string
// is no state, a filter of paymentsState takes its states, and one
// table's Payments state is not another's.
var paymentsStateMisuse = map[string]string{
	"a string as the row's paymentsState": `var paidText = "paid"
var _ = types.Order{PaymentsState: &paidText}`,
	"a string filter of paymentsState": `var _ = OrderFilter{PaymentsState: &StringFilter{}}`,
	"a refund's state as an order's": `var refunded = types.RefundPaymentsStateRefunded
var _ = types.Order{PaymentsState: &refunded}`,
}

// commerceStateCheck checks fixture-commerce-db's ORM: Holds' state, an
// enum its narrowing writes in place, is CheckoutHoldsState, one of Holds'
// states or nil, on the row and its filter.
const commerceStateCheck = `package orm

import types "example.com/schemas/types/go/fixture-commerce-db"

var committed = CheckoutHoldsStateCommitted

var committedRow = types.Checkout{Title: "basket", HoldsState: &committed}

var committedFilter = CheckoutFilter{HoldsState: &StateFilter[CheckoutHoldsState]{Ne: &committed}}
`

// TestAnOwnedFieldABehaviorNarrowsToStatesIsItsEnum generates the Go
// types and ORM of fixture-seats-db and fixture-pool-db and builds them
// with checks of their own: an owned field whose behavior narrows it to a
// named enum of states (D104), a Reconcile's observed and a Pool member's
// availability as a Workflow's status before them, and Payments' and
// Holds' state, is that enum on the types package's struct, a pointer
// while it is optional, and on <Type>Filter, which query.go aliases with
// its values; TypeScript's repositories type it as the states' literals
// (tsgen's seatsCheck). A string in its place is refused.
func TestAnOwnedFieldABehaviorNarrowsToStatesIsItsEnum(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	for _, tc := range []struct {
		fixture string
		typ     string
		check   string
		want    map[string][]string
		misuse  map[string]string
	}{
		{seatsFixture, "Sandbox", seatsStateCheck, map[string][]string{
			"types/behaviors.go": {"type SandboxObservedState string", `SandboxObservedStateUnreachable SandboxObservedState = "unreachable"`, "type SandboxStatusState string"},
			"types/types.go":     {"Observed *SandboxObservedState", "Status SandboxStatusState"},
			"orm/query.go":       {"type SandboxObservedState = types.SandboxObservedState", "Observed             *StateFilter[SandboxObservedState]"},
		}, seatsStateMisuse},
		{poolFixture, "Account", poolStateCheck, map[string][]string{
			"types/behaviors.go": {"type AccountPoolAvailability string"},
			"types/types.go":     {"PoolAvailability *AccountPoolAvailability"},
			"orm/query.go":       {"type AccountPoolAvailability = types.AccountPoolAvailability", "PoolAvailability *StateFilter[AccountPoolAvailability]"},
		}, nil},
		{paymentsFixture, "Order", paymentsStateCheck, map[string][]string{
			"types/behaviors.go": {"type OrderPaymentsState string", `OrderPaymentsStatePartiallyRefunded OrderPaymentsState = "partiallyRefunded"`, "type RefundPaymentsState string"},
			"types/types.go":     {"PaymentsState *OrderPaymentsState", "PaymentsState *RefundPaymentsState", "PaymentsCurrency string"},
			"orm/query.go":       {"type OrderPaymentsState = types.OrderPaymentsState", "PaymentsState *StateFilter[OrderPaymentsState]", "PaymentsState *StateFilter[RefundPaymentsState]"},
		}, paymentsStateMisuse},
		{commerceFixture, "Checkout", commerceStateCheck, map[string][]string{
			"types/behaviors.go": {"type CheckoutHoldsState string", `CheckoutHoldsStateNone CheckoutHoldsState = "none"`},
			"types/types.go":     {"HoldsState *CheckoutHoldsState"},
			"orm/query.go":       {"type CheckoutHoldsState = types.CheckoutHoldsState", "HoldsState *StateFilter[CheckoutHoldsState]"},
		}, nil},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			paths := testpaths.Local(t)
			reg := registry.New(naming.Default())
			schema, err := loader.LoadService(filepath.Join(fixturesDir, tc.fixture), loader.WithRegistry(reg))
			if err != nil {
				t.Fatalf("load %s: %v", tc.fixture, err)
			}
			clock := codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
			typesModule := "example.com/schemas/types/go/" + tc.fixture
			root := t.TempDir()
			typesDir := filepath.Join(root, "types", "go", tc.fixture)
			ormDir := filepath.Join(root, "orm", tc.fixture)
			typesOutput, err := typegen.Generate(schema, typegen.Options{SchemaName: tc.fixture, ModulePath: typesModule, Registry: reg, Clock: clock})
			if err != nil {
				t.Fatalf("generate types: %v", err)
			}
			if err := typegen.SetReplacePaths(typesOutput, paths, typesDir); err != nil {
				t.Fatal(err)
			}
			if err := typegen.WriteTypes(typesOutput, typesDir); err != nil {
				t.Fatal(err)
			}
			output, err := Generate(schema, Options{SchemaName: tc.fixture, ModulePath: "example.com/schemas/orm/" + tc.fixture, TypesModule: typesModule, Registry: reg, Clock: clock})
			if err != nil {
				t.Fatalf("generate orm: %v", err)
			}
			if err := SetReplacePaths(output, paths, ormDir); err != nil {
				t.Fatal(err)
			}
			if err := WriteORM(output, ormDir); err != nil {
				t.Fatal(err)
			}
			for file, wants := range tc.want {
				dir, name, _ := strings.Cut(file, "/")
				base := typesDir
				if dir == "orm" {
					base = ormDir
				}
				source, err := os.ReadFile(filepath.Join(base, name))
				if err != nil {
					t.Fatal(err)
				}
				for _, want := range wants {
					if !strings.Contains(strings.Join(strings.Fields(string(source)), " "), strings.Join(strings.Fields(want), " ")) {
						t.Errorf("%s has no %q", file, want)
					}
				}
			}
			checkFile := filepath.Join(ormDir, "state_check.go")
			if err := os.WriteFile(checkFile, []byte(tc.check), 0o644); err != nil {
				t.Fatal(err)
			}
			tidyGeneratedModule(t, ormDir)
			for _, args := range [][]string{{"build", "./..."}, {"vet", "./..."}} {
				cmd := exec.Command("go", args...)
				cmd.Dir = ormDir
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("go %s in the generated ORM module: %v\n%s", strings.Join(args, " "), err, out)
				}
			}
			for what, statement := range tc.misuse {
				misuse := filepath.Join(ormDir, "state_misuse.go")
				source := "package orm\n\nimport types \"" + typesModule + "\"\n\nvar _ types." + tc.typ + "\n\n" + statement + "\n"
				if err := os.WriteFile(misuse, []byte(source), 0o644); err != nil {
					t.Fatal(err)
				}
				cmd := exec.Command("go", "build", "./...")
				cmd.Dir = ormDir
				out, err := cmd.CombinedOutput()
				if err == nil {
					t.Errorf("%s compiles, want it refused", what)
				} else if !strings.Contains(string(out), "state_misuse.go") || !strings.Contains(string(out), "cannot use") {
					t.Errorf("%s is refused for another reason than its type:\n%s", what, out)
				}
				if err := os.Remove(misuse); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
