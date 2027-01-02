package stackdeploy

import (
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func TestServiceExportRequiresCompleteAddress(t *testing.T) {
	address := ir.Concat{"https://", ir.Parameter("pr"), ".", ir.Output{Resource: "web", Name: "domain"}}
	params := map[string]string{"pr": "preview"}
	resources := map[string]map[string]any{"web": {"domain": "example.invalid"}}
	if got := evalExportValue(address, params, resources); got != "https://preview.example.invalid" {
		t.Errorf("complete address = %q", got)
	}
	for _, domain := range []any{nil, "", 42, false} {
		resources["web"]["domain"] = domain
		if got := evalExportValue(address, params, resources); got != "" {
			t.Errorf("domain %#v exported incomplete address %q", domain, got)
		}
	}
	resources["web"]["domain"] = "example.invalid"
	if got := evalExportValue(address, nil, resources); got != "" {
		t.Errorf("missing parameter exported incomplete address %q", got)
	}
}
