package tsuigen

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sdkgen"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

var update = flag.Bool("update", false, "rewrite the golden files")

const fixtureService = "fixture-ui-api"

var fixtureClock = codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))

// fixture is the fixture's schema, its routes, its SDK and the notes its
// models' build wrote, with the package Generate built.
type fixture struct {
	schema *ir.Schema
	api    *apigen.APIOutput
	sdk    *sdkgen.SDKOutput
	pkg    *Package
	notes  []string
}

// loadFixture builds fixture-ui-api's SDK and its form and record models,
// after edits to its schema.
func loadFixture(t *testing.T, edits ...func(*ir.Schema)) fixture {
	t.Helper()
	schema, err := loader.LoadService(filepath.Join("testdata", "services", fixtureService))
	if err != nil {
		t.Fatalf("load %s: %v", fixtureService, err)
	}
	for _, edit := range edits {
		edit(schema)
	}
	api, err := apigen.Generate(schema, apigen.Options{Provider: sessionauth.Provider{}, SchemaName: fixtureService, Clock: fixtureClock})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	tsOutput, err := tsgen.Generate(schema, tsgen.Options{SchemaName: fixtureService, Clock: fixtureClock})
	if err != nil {
		t.Fatalf("tsgen.Generate: %v", err)
	}
	sdk, err := sdkgen.Generate(api, tsgen.ParseableTypeNames(tsOutput), fixtureClock)
	if err != nil {
		t.Fatalf("sdkgen.Generate: %v", err)
	}
	f := fixture{schema: schema, api: api, sdk: sdk}
	f.pkg, err = Generate(Options{Schema: schema, API: api, SDK: sdk, Naming: naming.Default(), Note: func(note string) { f.notes = append(f.notes, note) }})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	return f
}

// TestGolden pins every file the package writes for fixture-ui-api.
// Regenerate with: go test ./internal/generator/tsuigen -run TestGolden -update
func TestGolden(t *testing.T) {
	f := loadFixture(t)
	dir := t.TempDir()
	if err := f.pkg.Write(dir); err != nil {
		t.Fatal(err)
	}
	golden := filepath.Join("testdata", "golden", fixtureService)
	got := treeOf(t, dir)
	if *update {
		if err := os.RemoveAll(golden); err != nil {
			t.Fatal(err)
		}
		for name, data := range got {
			path := filepath.Join(golden, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, data, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return
	}
	want := treeOf(t, golden)
	for name, data := range got {
		if !bytes.Equal(data, want[name]) {
			t.Errorf("%s differs from its golden (run with -update to accept)", name)
		}
	}
	for name := range want {
		if _, ok := got[name]; !ok {
			t.Errorf("%s is in the golden but was not written", name)
		}
	}
}

// treeOf reads every file under dir by its path relative to dir.
func treeOf(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if strings.Contains(path, "node_modules") {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		out[filepath.ToSlash(rel)] = data
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func sortedNotes(notes []string) []string {
	out := append([]string(nil), notes...)
	sort.Strings(out)
	return out
}

// TestTheNotesSayWhatHasNoModel: an operation whose argument is named as
// one of its input's fields has no form, an amount whose currency field
// its record does not hold shows as a number, and a reference that does
// not resolve offers no choices; the notes say each, and the fixture as it
// is draws none.
func TestTheNotesSayWhatHasNoModel(t *testing.T) {
	if notes := loadFixture(t).notes; len(notes) != 0 {
		t.Errorf("the fixture draws notes: %q", notes)
	}
	f := loadFixture(t, func(schema *ir.Schema) {
		for _, set := range schema.OperationSets {
			for _, op := range set.Operations {
				if op.Name == "placeOrder" {
					op.RestPath = "orders/{email}"
					op.Arguments = append([]*ir.ArgumentDef{{Name: "email", TypeRef: ir.TypeRef{Name: "string"}, Required: true}}, op.Arguments...)
				}
			}
		}
		for _, field := range schema.Types["Order"].Fields {
			if field.Name == "currency" {
				field.UIHidden = true
			}
		}
		for _, field := range schema.Types["OrderLineInput"].Fields {
			if field.Name == "productId" {
				field.References = &ir.ReferenceDef{Type: "Product", Options: "listNothing"}
			}
		}
	})
	want := []string{
		"Order.total shows as a number: its currency field currency is not in its record",
		"OrderLineInput.productId refers to an item the models ignore: options listNothing",
		"no form for order.placeOrder: argument email and its input's field email share a form field's name",
	}
	got := sortedNotes(f.notes)
	if len(got) != len(want) {
		t.Fatalf("notes %q, want %d", got, len(want))
	}
	for i := range want {
		if !strings.HasPrefix(got[i], want[i]) {
			t.Errorf("note %q, want it to begin %q", got[i], want[i])
		}
	}
	for _, op := range f.pkg.Operations {
		if op.Tool == "order.placeOrder" {
			t.Error("an operation whose argument shares its input's field's name has a form")
		}
	}
}

// TestACallTakesTheMethodsArguments writes each kind of SDK call: a path
// argument, a body argument, the input and its files, and a query of the
// list's own and the page's.
func TestACallTakesTheMethodsArguments(t *testing.T) {
	f := loadFixture(t)
	calls := map[string]string{}
	for _, op := range f.pkg.Operations {
		calls[op.Tool] = op.Submit
	}
	for tool, want := range map[string]string{
		"order.cancelOrder":    "sdk.order.cancelOrder(v.args.orderId as never, v.args.reason as never, signal)",
		"order.placeOrder":     "sdk.order.placeOrder(v.input as never, signal)",
		"profile.uploadAvatar": "sdk.profile.uploadAvatar(v.input as never, v.files as never, signal)",
		"product.listProducts": "sdk.product.listProducts({ ...v.query, q: v.args.q, ids: v.args.ids } as never, signal)",
		"product.getProduct":   "sdk.product.getProduct(v.args.productId as never, signal)",
	} {
		if !strings.HasSuffix(calls[tool], "=> "+want) {
			t.Errorf("%s: %s, want it to call %s", tool, calls[tool], want)
		}
	}
}
