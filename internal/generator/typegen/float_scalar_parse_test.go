package typegen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/loader"
)

// TestFloatScalarsHaveParse holds typegen to emitting Parse<Symbol> for a
// float number scalar, as it does for an int64 one: the Go env loader's
// default go.env_number_scalars = "parse" calls types.Parse<Symbol> for
// every number scalar, and fixture-env-python's Generic.Probability field
// failed to build without it.
func TestFloatScalarsHaveParse(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join("..", "..", "loader", "tsreader", "testdata", "services", "fixture-env-python"))
	if err != nil {
		t.Fatalf("load fixture-env-python: %v", err)
	}
	output, err := Generate(schema, Options{
		SchemaName: "fixture-env-python",
		ModulePath: "example.com/schemas/types/go/fixture-env-python",
		Naming:     naming.Default(),
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	var found bool
	for _, scalar := range output.Scalars {
		if scalar.Name != "Generic.Probability" {
			continue
		}
		found = true
		if scalar.ParseTarget != "ParseGenericProbability" || !scalar.ParseAsFloat64 {
			t.Errorf("Generic.Probability: ParseTarget %q, ParseAsFloat64 %v; want ParseGenericProbability, true", scalar.ParseTarget, scalar.ParseAsFloat64)
		}
	}
	if !found {
		t.Fatal("fixture-env-python's types hold no Generic.Probability scalar")
	}
	if !output.HasFloat64ScalarParsers {
		t.Error("HasFloat64ScalarParsers is false, so the scalars file imports no strconv")
	}

	dir := t.TempDir()
	if err := WriteTypes(output, dir); err != nil {
		t.Fatalf("write types: %v", err)
	}
	var text strings.Builder
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".go") {
			b, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			text.Write(b)
		}
	}
	for _, want := range []string{
		"func ParseGenericProbability(s string) (GenericProbability, error) {",
		"canonical, err := scalars.ParseGenericProbability(s)",
		"parsed, err := strconv.ParseFloat(canonical, 64)",
	} {
		if !strings.Contains(text.String(), want) {
			t.Errorf("generated types missing %q", want)
		}
	}
}
