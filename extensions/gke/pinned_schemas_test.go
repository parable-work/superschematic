package gke_test

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/extensions/gcp"
	"github.com/parable-work/superschematic/extensions/gke"
	"github.com/parable-work/superschematic/extensions/kubernetes"
	"github.com/parable-work/superschematic/extensions/kubernetes/schemas"
	"github.com/parable-work/superschematic/generator"
	"github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

func TestGKEPinnedKubernetesSchemas(t *testing.T) {
	pinned, err := schemas.ResourceTypes(kubernetes.ProviderVersion)
	if err != nil {
		t.Fatal(err)
	}
	// Omit kubernetes.Extension so only GKE can register these types.
	reg, err := generator.Assemble(registry.DefaultNaming(), gcp.Extension{}, gke.Extension{}, pulumiStub{})
	if err != nil {
		t.Fatal(err)
	}
	target := map[string]any{"kind": "Deployment", "name": "app"}
	rules := []any{map[string]any{"resources": []any{"pods"}, "verbs": []any{"get"}}}
	for _, tc := range []struct {
		token, field   string
		valid, invalid any
		want           string
	}{
		{gke.TypeNamespace, "spec",
			map[string]any{"finalizers": []any{"kubernetes"}}, map[string]any{"finalizers": true}, "finalizers"},
		{gke.TypeConfigMap, "data",
			map[string]any{"port": "443"}, map[string]any{"port": 443}, "port"},
		{gke.TypeHPA, "spec",
			map[string]any{"scaleTargetRef": target, "maxReplicas": 3},
			map[string]any{"scaleTargetRef": target, "maxReplicas": "three"}, "maxReplicas"},
		{gke.TypePDB, "spec",
			map[string]any{"minAvailable": "50%"}, map[string]any{"minAvailable": false}, "minAvailable"},
		{gke.TypeRole, "rules", rules, []any{map[string]any{"resources": []any{"pods"}}}, "verbs"},
		{gke.TypeClusterRole, "rules", rules, []any{map[string]any{"verbs": "get"}}, "verbs"},
		{gke.TypeRoleBinding, "roleRef",
			map[string]any{"kind": "Role", "name": "reader"}, map[string]any{"kind": "Role"}, "name"},
		{gke.TypeClusterRoleBinding, "roleRef",
			map[string]any{"kind": "ClusterRole", "name": "reader"}, map[string]any{"name": "reader"}, "kind"},
	} {
		t.Run(tc.token, func(t *testing.T) {
			if _, ok := pinned[tc.token]; !ok {
				t.Fatalf("%s missing from the Kubernetes pin", tc.token)
			}
			props := map[string]any{"metadata": map[string]any{"name": "example"}, tc.field: tc.valid}
			if tc.field == "roleRef" {
				props["subjects"] = []any{map[string]any{"kind": "ServiceAccount", "name": "app", "namespace": "example"}}
			}
			node := &ir.Resource{ID: "example", Type: tc.token, Properties: props}
			if ok, err := reg.ValidateResource(node); !ok || err != nil {
				t.Fatalf("valid node: registered=%v, error=%v", ok, err)
			}
			props[tc.field] = tc.invalid
			if _, err := reg.ValidateResource(node); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("malformed node: got %v, want an error naming %s", err, tc.want)
			}
		})
	}
}
