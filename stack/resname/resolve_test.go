package resname_test

import (
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/stack/resname"
)

func TestResolve(t *testing.T) {
	params := map[string]string{"pr": "42"}
	port := ir.Output{Resource: "api", Name: "port"}
	outputs := map[string]map[string]any{"api": {"port": float64(8080), "bad": false}}
	value := ir.Concat{"https://", ir.Concat{"pr-", ir.Parameter("pr")}, ":", port}
	if got, err := resname.Resolve(value, params, outputs); err != nil || got != "https://pr-42:8080" {
		t.Errorf("Resolve = %q, %v", got, err)
	}
	for _, tc := range []struct {
		value any
		want  string
	}{
		{ir.Concat{"prefix-", ir.Parameter("missing")}, "the run gives no value for parameter missing"},
		{ir.Output{Resource: "api", Name: "host"}, "resource api has no output host yet"},
		{ir.Output{Resource: "api", Name: "bad"}, "output bad of resource api is false, not a string"},
		{nil, "it has no value"},
		{true, "true is not a string or a reference"},
	} {
		if got, err := resname.Resolve(tc.value, params, outputs); err == nil || err.Error() != tc.want || got != "" {
			t.Errorf("Resolve(%v) = %q, %v, want %q", tc.value, got, err, tc.want)
		}
	}
	// A migration name has no resource outputs available.
	if _, err := (resname.Resolver{Parameters: params}).Resolve(value); err == nil || !strings.Contains(err.Error(), "is not a string") {
		t.Errorf("accepted an output before provisioning: %v", err)
	}
}
