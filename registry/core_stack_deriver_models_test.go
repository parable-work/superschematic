package registry

import (
	"reflect"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// TestEnvironmentDecoratorReadsADeriversModels: a deriver's settings
// element takes models and dailyCostCapMicros as the deriver's own (#651),
// and any other element's key of those names is its platform's setting. A
// models of no strings, and a cap that is no whole number of one or more,
// are refused.
func TestEnvironmentDecoratorReadsADeriversModels(t *testing.T) {
	orders := ir.ServiceRef{Name: "shop-orders", Kind: ir.SchemaKindAPI}
	api := ir.ServiceRef{Name: "shop-api", Kind: ir.SchemaKindAPI}
	staging := &ir.TypeDef{Name: "Staging"}
	if err := applyStackDecorator(t, "environment", staging, map[string]any{"settings": []any{
		map[string]any{"of": handle("shop-orders", "API"), "deriver": "TriageTickets", "models": map[string]any{"standard": "claude-haiku-4-5", "strong": "claude-sonnet-4-5"}, "dailyCostCapMicros": float64(5_000_000)},
		map[string]any{"of": handle("shop-api", "API"), "models": "fast", "dailyCostCapMicros": float64(1)},
	}}); err != nil {
		t.Fatal(err)
	}
	capMicros := int64(5_000_000)
	want := []*ir.DeployableSettings{
		{Of: ir.DeployableRef{Service: &orders, Deriver: "TriageTickets"}, Models: map[string]string{"standard": "claude-haiku-4-5", "strong": "claude-sonnet-4-5"}, DailyCostCapMicros: &capMicros},
		{Of: ir.DeployableRef{Service: &api}, Values: map[string]any{"models": "fast", "dailyCostCapMicros": float64(1)}},
	}
	if got := staging.Environment.Settings; !reflect.DeepEqual(got, want) {
		t.Errorf("@environment wrote %+v and %+v, want %+v and %+v", got[0], got[1], want[0], want[1])
	}
	for _, c := range []struct {
		element map[string]any
		want    string
	}{
		{map[string]any{"models": "standard"}, "models is standard; it maps each model label to a provider's model"},
		{map[string]any{"models": map[string]any{"standard": float64(4)}}, "models.standard is 4; it is a provider's model, a string of 1 to 200 characters"},
		{map[string]any{"models": map[string]any{"standard": ""}}, `models.standard is ""; it is a provider's model`},
		{map[string]any{"dailyCostCapMicros": 1.5}, "dailyCostCapMicros is 1.5; it is a whole number of micros, one or more"},
		{map[string]any{"dailyCostCapMicros": float64(0)}, "dailyCostCapMicros is 0; it is a whole number of micros, one or more"},
	} {
		element := map[string]any{"of": handle("shop-orders", "API"), "deriver": "TriageTickets"}
		for key, value := range c.element {
			element[key] = value
		}
		err := applyStackDecorator(t, "environment", &ir.TypeDef{Name: "E"}, map[string]any{"settings": []any{element}})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("@environment settings %v = %v, want a refusal saying %q", c.element, err, c.want)
		}
	}
}
