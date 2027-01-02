package generator

import (
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func TestWorkerdBindingScopes(t *testing.T) {
	env := &ir.ResolvedEnvironment{Environment: "Example"}
	for _, name := range []string{"first", "second"} {
		env.Deployables = append(env.Deployables, &ir.ResolvedDeployable{
			Kind: ir.DeployableServer, Name: name, Language: APILanguageTypeScript,
			Bindings: []*ir.Binding{
				{Field: "FLAG", Source: ir.BindingLiteral, Value: true},
				{Field: "LIMIT", Source: ir.BindingLiteral, Value: 7},
				{Field: "TOKEN", Source: ir.BindingSecret, Secret: "Auth.Token"},
				{Field: "PR", Source: ir.BindingParameter, Parameter: "pr"},
				{Field: "STORE", Source: ir.BindingDerived, Edge: name},
			},
		})
		env.Edges = append(env.Edges, &ir.Edge{ID: name, Kind: ir.EdgeBucket, Service: ir.ServiceRef{Name: "Shared"}})
	}
	r := run{}
	in, err := r.workerdInput("sample", env, nil)
	if err != nil {
		t.Fatal(err)
	}
	check := func(name string, vars map[string]string, secrets, buckets int) {
		t.Helper()
		if len(vars) != 4 || vars["FLAG"] != "true" || vars["LIMIT"] != "7" || vars["STORE_NAME"] != "shared" || vars["STORE_BINDING"] != "STORE" || secrets != 1 || buckets != 1 {
			t.Errorf("%s variables = %v, secrets = %d, buckets = %d", name, vars, secrets, buckets)
		}
	}
	check("bundle", in.Vars, len(in.Secrets), len(in.R2Buckets))
	if len(in.Servers) != 2 {
		t.Fatalf("servers = %d, want 2", len(in.Servers))
	}
	for _, srv := range in.Servers {
		check(srv.Deployable, srv.Vars, len(srv.Secrets), len(srv.R2Buckets))
	}
	env.Deployables[0].Bindings[0].Source = "unknown"
	if _, err := r.workerdInput("sample", env, nil); err == nil || !strings.Contains(err.Error(), `first: binding FLAG has source "unknown"`) {
		t.Errorf("unknown binding: %v", err)
	}
}

func TestEmbeddedBindingVariables(t *testing.T) {
	d := &ir.ResolvedDeployable{Name: "api", Bindings: []*ir.Binding{
		{Field: "LIMIT", Source: ir.BindingLiteral, Value: 7},
		{Field: "EMPTY", Source: ir.BindingLiteral},
		{Field: "PARAM", Source: ir.BindingParameter, Parameter: "pr"},
		{Field: "TOKEN", Source: ir.BindingSecret, Secret: "Auth.Token"},
		{Field: "SERVICE", Source: ir.BindingDerived, Value: map[string]any{
			"url": "https://example.invalid", "credential": map[string]any{"key": ir.Output{Resource: "secret", Name: "value"}},
		}},
	}}
	vars, err := embeddedBound(d, nil)
	if err != nil || len(vars) != 3 || vars[0].Name != "LIMIT" || vars[0].Value != "7" || vars[1].Name != "EMPTY" || vars[1].Value != "" || vars[2].Name != "SERVICE_URL" {
		t.Errorf("embedded variables = %+v, %v", vars, err)
	}
}
