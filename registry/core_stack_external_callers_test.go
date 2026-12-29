package registry

import (
	"reflect"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// TestEnvironmentDecoratorReadsExternalCallers: a server's settings element
// takes its callers from outside the stack (#1409), handles and all, and one
// of another shape is refused.
func TestEnvironmentDecoratorReadsExternalCallers(t *testing.T) {
	api := ir.ServiceRef{Name: "shop-api", Kind: ir.SchemaKindAPI}
	orders := ir.ServiceRef{Name: "shop-orders", Kind: ir.SchemaKindAPI}
	element := func(callers ...any) map[string]any {
		return map[string]any{"settings": []any{map[string]any{"of": handle("shop-api", "API"), "externalCallers": callers}}}
	}
	staging := &ir.TypeDef{Name: "Staging"}
	if err := applyStackDecorator(t, "environment", staging, element(
		map[string]any{"name": "crm-sync", "issuer": ir.GoogleIssuer, "subject": "crm@crm-prod.iam.gserviceaccount.com", "serves": []any{handle("shop-orders", "API")}},
		map[string]any{"name": "audit", "to": handle("shop-api", "API"), "issuer": "https://login.example", "subject": "audit", "audience": "shop", "jwksUrl": "https://login.example/keys", "algorithms": []any{"ES256"}, "subjectClaim": "azp"},
	)); err != nil {
		t.Fatal(err)
	}
	want := []*ir.ExternalCaller{
		{Name: "crm-sync", Issuer: ir.GoogleIssuer, Subject: "crm@crm-prod.iam.gserviceaccount.com", Serves: []ir.ServiceRef{orders}},
		{Name: "audit", To: &api, Issuer: "https://login.example", Subject: "audit", Audience: "shop", JWKSURL: "https://login.example/keys", Algorithms: []string{"ES256"}, SubjectClaim: "azp"},
	}
	settings := staging.Environment.Settings[0]
	if !reflect.DeepEqual(settings.ExternalCallers, want) || len(settings.Values) > 0 {
		t.Errorf("@environment wrote %+v with values %v, want the two callers and no platform setting", settings.ExternalCallers, settings.Values)
	}
	for name, c := range map[string]map[string]any{
		"no subject":      {"name": "audit", "issuer": ir.GoogleIssuer},
		"an unknown key":  {"name": "audit", "issuer": ir.GoogleIssuer, "subject": "a@b.example", "scope": "all"},
		"serves by names": {"name": "audit", "issuer": ir.GoogleIssuer, "subject": "a@b.example", "serves": []any{"shop-orders"}},
	} {
		if err := applyStackDecorator(t, "environment", &ir.TypeDef{Name: "E"}, element(c)); err == nil || !strings.Contains(err.Error(), "externalCallers") {
			t.Errorf("%s: %v, want a refusal that names externalCallers", name, err)
		}
	}
}
