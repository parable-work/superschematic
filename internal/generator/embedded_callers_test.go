package generator

import (
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// TestEmbeddedRefusesExternalCallers: an embedded binary makes the keys of
// its callers as it starts, so a server that admits a caller from outside
// the stack (#1409) is refused rather than built without it.
func TestEmbeddedRefusesExternalCallers(t *testing.T) {
	d := &ir.ResolvedDeployable{Name: "shop-api", Kind: ir.DeployableServer, Bindings: []*ir.Binding{{
		Field: "SHOP_API_CALLERS", Source: ir.BindingDerived, CallersOf: "shop-api",
	}}}
	if _, err := embeddedBound(d, nil); err != nil {
		t.Fatalf("a callers field with no outside caller: %v", err)
	}
	d.Bindings[0].ExternalCallers = []*ir.ResolvedExternalCaller{{Name: "chronicle"}}
	if _, err := embeddedBound(d, nil); err == nil || !strings.Contains(err.Error(), "server shop-api admits external caller chronicle, but an embedded binary") {
		t.Errorf("err = %v, want a refusal of chronicle", err)
	}
}
