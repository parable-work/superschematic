package registry

import (
	"math"
	"reflect"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func TestBindingVariables(t *testing.T) {
	key := ir.Output{Resource: "api-key", Name: "privateJwk"}
	peer := ir.Concat{"box-", ir.Parameter("id")}
	bindings := []*ir.Binding{
		{Field: "LIMIT", Source: ir.BindingLiteral, Value: 3},
		{Field: "KEY", Source: ir.BindingSecret, Secret: "Auth.Key"},
		{Field: "CALL", Source: ir.BindingDerived, Value: map[string]any{
			"url": "https://api", "credential": map[string]any{"key": key},
		}},
		{Field: "PEER", Source: ir.BindingPeer, Value: peer},
		{Field: "ID", Source: ir.BindingParameter, Parameter: "id"},
	}
	got, err := BindingVariables(ir.ResolvedDeployable{Bindings: bindings})
	if err != nil {
		t.Fatal(err)
	}
	want := []BindingVariable{
		{Name: "LIMIT", Value: "3", Binding: bindings[0], Last: true},
		{Name: "KEY", Kind: VariableSecret, SecretID: "Auth.Key", Binding: bindings[1], Last: true},
		{Name: "CALL_CREDENTIAL_KEY", Kind: VariableSecretMember, Value: key, Binding: bindings[2]},
		{Name: "CALL_URL", Value: "https://api", Binding: bindings[2], Last: true},
		{Name: "PEER", Value: peer, Binding: bindings[3], Last: true},
		{Name: "ID", Value: ir.Parameter("id"), Binding: bindings[4], Last: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("variables = %#v, want %#v", got, want)
	}
	if member := got[2].DerivedVariable(); !member.Secret || member.Value != key {
		t.Fatalf("lost secret reference: %+v", member)
	}
	one, err := VariablesForBinding(bindings[2])
	if err != nil || !reflect.DeepEqual(one, want[2:4]) {
		t.Errorf("single binding = %#v, %v", one, err)
	}
}

func TestBindingVariableErrors(t *testing.T) {
	for _, tc := range []struct {
		source ir.BindingSource
		value  any
		want   string
	}{
		{"unknown", nil, `binding BAD has source "unknown"`},
		{ir.BindingLiteral, math.NaN(), "binding BAD: json:"},
		{ir.BindingDerived, map[string]any{}, "binding BAD: BAD: an empty object has no variable"},
	} {
		d := ir.ResolvedDeployable{Bindings: []*ir.Binding{
			{Field: "GOOD", Source: ir.BindingLiteral, Value: "ok"},
			{Field: "BAD", Source: tc.source, Value: tc.value},
		}}
		if got, err := BindingVariables(d); got != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("source %q: got %+v, %v, want no partial result and %q", tc.source, got, err, tc.want)
		}
	}
}
