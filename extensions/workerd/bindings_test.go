package workerd

import (
	"reflect"
	"slices"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func TestWorkerBindingTextAndSecrets(t *testing.T) {
	d := ir.ResolvedDeployable{Name: "api", Bindings: []*ir.Binding{
		{Field: "FLAG", Source: ir.BindingLiteral, Value: false},
		{Field: "SIZE", Source: ir.BindingLiteral, Value: 5},
		{Field: "TOKEN", Source: ir.BindingSecret, Secret: "Auth.Token"},
		{Field: "DB", Source: ir.BindingDerived, Value: ir.DatabaseConnection{URL: ir.Output{Resource: "database", Name: "url"}}},
	}}
	urls := map[string]string{"database": "Secrets.URL"}
	got, secrets, err := workerBindings(d, envValues{}, urls)
	if err != nil {
		t.Fatal(err)
	}
	want := []any{
		map[string]any{"name": "FLAG", "type": "plain_text", "value": "false"},
		map[string]any{"name": "SIZE", "type": "plain_text", "value": "5"},
		map[string]any{"name": "TOKEN", "type": "secrets_store_secret", "secret": "Auth.Token"},
		map[string]any{"name": "DB_URL", "type": "secrets_store_secret", "secret": "Secrets.URL"},
	}
	if !reflect.DeepEqual(got, want) || !slices.Equal(secrets, []string{"Auth.Token", "Secrets.URL"}) {
		t.Fatalf("bindings = %#v, secrets = %v", got, secrets)
	}
	bound, err := boundSecrets([]ir.ResolvedDeployable{d, d}, envValues{}, urls)
	if err != nil || !slices.Equal(bound, secrets) {
		t.Errorf("Kubernetes secrets = %v, %v, want %v", bound, err, secrets)
	}
	d.Bindings = append(d.Bindings, &ir.Binding{Field: "BAD", Source: "unknown"})
	const wantError = `workerd: api: binding BAD has source "unknown"`
	if _, _, err := workerBindings(d, envValues{}, urls); err == nil || err.Error() != wantError {
		t.Errorf("worker error = %v, want %s", err, wantError)
	}
	if _, err := boundSecrets([]ir.ResolvedDeployable{d}, envValues{}, urls); err == nil || err.Error() != wantError {
		t.Errorf("Kubernetes error = %v, want %s", err, wantError)
	}
}
