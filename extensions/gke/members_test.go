package gke_test

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/extensions/gke"
	"github.com/parable-work/superschematic/extensions/kubernetes"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
)

// family is a stack whose Preview, with the parameter pr, extends its
// Staging. Its API orders calls its API stock, so a connector lowers nodes
// beside the two workloads.
type family struct {
	// staging and preview are values of each, over the ones every
	// environment here has.
	staging, preview map[string]any

	// orders and stock are the settings of each API in Staging, which
	// Preview has too.
	orders, stock map[string]any
}

func (f family) resolve(t *testing.T, environment string) (*ir.ResolvedEnvironment, error) {
	t.Helper()
	orders := ir.ServiceRef{Name: "orders", Kind: ir.SchemaKindAPI}
	stock := ir.ServiceRef{Name: "stock", Kind: ir.SchemaKindAPI}
	values := map[string]any{"project": "acme-shop", "region": "us-east1", "cluster": "acme-shop-gke", "namespace": "shop"}
	maps.Copy(values, f.staging)
	service := func(name string, calls ...ir.ServiceRef) stack.Service {
		return stack.Service{
			Name: name, Kind: ir.SchemaKindAPI, Language: registry.APILanguageGo, Calls: calls,
			Operations: []stack.Operation{{Name: "Items.get"}},
		}
	}
	return stack.Resolve(assembleGKE(t), stack.Input{
		Stack: &ir.Stack{Name: "shop-stack", Deploy: []ir.ServiceRef{orders, stock}, Environments: []*ir.Environment{
			{
				Name: "Staging", Target: gke.Target, Values: values,
				Settings: []*ir.DeployableSettings{
					{Of: ir.DeployableRef{Service: &orders}, Values: f.orders},
					{Of: ir.DeployableRef{Service: &stock}, Values: f.stock},
				},
			},
			{Name: "Preview", Extends: "Staging", Parameters: []string{"pr"}, Values: f.preview},
		}},
		Services:    []stack.Service{service("orders", stock), service("stock")},
		Environment: environment,
	})
}

func (f family) mustResolve(t *testing.T, environment string) *ir.ResolvedEnvironment {
	t.Helper()
	env, err := f.resolve(t, environment)
	if err != nil {
		t.Fatalf("Resolve(%s): %v", environment, err)
	}
	return env
}

// applied reports whether a step of env's deploy order makes the node id.
func applied(env *ir.ResolvedEnvironment, id string) bool {
	return slices.ContainsFunc(env.DeployOrder, func(s *ir.DeployStep) bool { return slices.Contains(s.Resources, id) })
}

// TestMembersInheritTheirParentsNamespace: a member in its parent's
// namespace has the parent's Namespace, which its deploy neither makes nor
// deletes, and one whose own values name another place makes its own.
func TestMembersInheritTheirParentsNamespace(t *testing.T) {
	creates := map[string]any{"createNamespace": true, "namespaceLabels": map[string]any{"team": "shop"}}
	for _, c := range []struct {
		name      string
		preview   map[string]any
		inherited bool
		metadata  string
	}{
		{"the parent's", nil, true, `{"labels":{"app.kubernetes.io/managed-by":"superschematic","team":"shop"},"name":"shop"}`},
		{
			"the parent's, with labels of the member's", map[string]any{"namespaceLabels": map[string]any{"team": "previews"}}, true,
			`{"labels":{"app.kubernetes.io/managed-by":"superschematic","team":"shop"},"name":"shop"}`,
		},
		{
			"one of its own", map[string]any{"namespace": "shop-previews"}, false,
			`{"labels":{"app.kubernetes.io/managed-by":"superschematic","team":"shop"},"name":"shop-previews"}`,
		},
		{
			"the parent's name in another cluster", map[string]any{"cluster": "acme-previews-gke"}, false,
			`{"labels":{"app.kubernetes.io/managed-by":"superschematic","team":"shop"},"name":"shop"}`,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := family{staging: creates, preview: c.preview}
			staging := f.mustResolve(t, "Staging")
			if ns := staging.Resources.Resource("gke.namespace"); ns == nil || ns.Inherited || !applied(staging, ns.ID) {
				t.Errorf("Staging does not make its namespace: %+v", ns)
			}
			preview := f.mustResolve(t, "Preview")
			ns := preview.Resources.Resource("gke.namespace")
			if ns == nil {
				t.Fatal("Preview has no gke.namespace")
			}
			if ns.Inherited != c.inherited || applied(preview, ns.ID) == c.inherited {
				t.Errorf("Preview inherits the namespace: %v, and a step makes it: %v; want inherited %v", ns.Inherited, applied(preview, ns.ID), c.inherited)
			}
			if got := mustJSON(t, ns.Properties["metadata"]); got != c.metadata {
				t.Errorf("Preview's namespace is %s, want %s", got, c.metadata)
			}
			// What the member makes in the namespace is its own, and still
			// waits for the namespace.
			for _, id := range []string{"orders.deployment", "stock.deployment"} {
				res := preview.Resources.Resource(id)
				if res == nil || res.Inherited || !applied(preview, id) || !slices.Contains(res.DependsOn, ns.ID) {
					t.Errorf("Preview does not make %s after the namespace: %+v", id, res)
				}
			}
		})
	}
}

// TestMembersMakeNoNamespaceOfTheirParents: createNamespace in a member
// alone, in its parent's namespace, is refused with the way out.
func TestMembersMakeNoNamespaceOfTheirParents(t *testing.T) {
	_, err := family{preview: map[string]any{"createNamespace": true}}.resolve(t, "Preview")
	if err == nil {
		t.Fatal("Resolve took a member that makes its parent's namespace")
	}
	for _, want := range []string{string(stack.CodeUnrealizable), "environment Preview sets createNamespace", "namespace shop of environment Staging", "set createNamespace in Staging"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal is\n%v\nwant it to say %q", err, want)
		}
	}
	family{preview: map[string]any{"createNamespace": true, "namespace": "shop-previews"}}.mustResolve(t, "Preview")
}

// configured are the settings of a workload that makes the ConfigMap
// orders-config, and reads it and base-config, which it does not make, from
// a volume, its environment and a sidecar's.
func configured() map[string]any {
	reads := func() []any {
		return []any{
			map[string]any{"env": "OWN", "name": "orders-config", "key": "own"},
			map[string]any{"env": "BASE", "name": "base-config", "key": "base", "optional": true},
		}
	}
	return map[string]any{
		"configMaps":         []any{map[string]any{"name": "orders-config", "data": map[string]any{"own": "1"}}},
		"existingConfigMaps": reads(),
		"configMapVolumes": []any{
			map[string]any{"name": "own", "configMapName": "orders-config", "mountPath": "/etc/own"},
			map[string]any{"name": "base", "configMapName": "base-config", "mountPath": "/etc/base"},
		},
		"extraContainers": []any{map[string]any{"name": "proxy", "image": "proxy:1", "existingConfigMaps": reads()}},
	}
}

// TestMembersHaveConfigMapsOfTheirOwn: the parameters follow the name of a
// ConfigMap a workload's configMaps setting makes, in the object and in
// each of the workload's references. A ConfigMap it does not make, and
// every name in an environment without parameters, is as the settings say.
func TestMembersHaveConfigMapsOfTheirOwn(t *testing.T) {
	f := family{orders: configured()}
	for _, c := range []struct{ environment, own string }{
		{"Staging", `"orders-config"`},
		{"Preview", `{"$concat":["orders-config-pr",{"$parameter":"pr"}]}`},
	} {
		t.Run(c.environment, func(t *testing.T) {
			env := f.mustResolve(t, c.environment)
			object := env.Resources.Resource("orders.configmap.orders-config")
			if object == nil || object.Type != gke.TypeConfigMap || object.Inherited {
				t.Fatalf("%s does not make orders-config: %+v", c.environment, object)
			}
			if got := mustJSON(t, object.Properties["metadata"].(map[string]any)["name"]); got != c.own {
				t.Errorf("the ConfigMap is named %s, want %s", got, c.own)
			}

			deployment := env.Resources.Resource("orders.deployment")
			if !slices.Contains(deployment.DependsOn, object.ID) {
				t.Errorf("orders.deployment depends on %v, want %s among them", deployment.DependsOn, object.ID)
			}
			pod := deployment.Properties["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
			names := map[string]string{}
			for _, raw := range pod["volumes"].([]any) {
				volume := raw.(map[string]any)
				if source, ok := volume["configMap"].(map[string]any); ok {
					names["volume "+volume["name"].(string)] = mustJSON(t, source["name"])
				}
			}
			for _, raw := range pod["containers"].([]any) {
				container := raw.(map[string]any)
				variables, _ := container["env"].([]any)
				for _, raw := range variables {
					variable := raw.(map[string]any)
					from, _ := variable["valueFrom"].(map[string]any)
					if ref, ok := from["configMapKeyRef"].(map[string]any); ok {
						names[container["name"].(string)+" "+variable["name"].(string)] = mustJSON(t, ref["name"])
					}
				}
			}
			want := map[string]string{
				"volume own": c.own, "orders OWN": c.own, "proxy OWN": c.own,
				"volume base": `"base-config"`, "orders BASE": `"base-config"`, "proxy BASE": `"base-config"`,
			}
			if !maps.Equal(names, want) {
				t.Errorf("the workload reads the ConfigMaps %v, want %v", names, want)
			}
		})
	}
}

// TestMembersReadNoConfigMapOfAnotherWorkload: a workload that names a
// ConfigMap another one makes reads it in an environment without
// parameters, and is refused in a member, where the name is another.
func TestMembersReadNoConfigMapOfAnotherWorkload(t *testing.T) {
	ref := map[string]any{"env": "OWN", "name": "orders-config", "key": "own"}
	for name, stock := range map[string]map[string]any{
		"a volume":              {"configMapVolumes": []any{map[string]any{"name": "own", "configMapName": "orders-config"}}},
		"a variable":            {"existingConfigMaps": []any{ref}},
		"a sidecar's variable":  {"extraContainers": []any{map[string]any{"name": "proxy", "image": "proxy:1", "existingConfigMaps": []any{ref}}}},
		"a workload turned off": {"existingConfigMaps": []any{ref}, "disabled": true},
	} {
		t.Run(name, func(t *testing.T) {
			f := family{orders: configured(), stock: stock}
			f.mustResolve(t, "Staging")
			_, err := f.resolve(t, "Preview")
			if stock["disabled"] == true {
				if err != nil {
					t.Errorf("Resolve refused a workload that is off: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("Resolve took a member's reference to another workload's ConfigMap")
			}
			for _, want := range []string{gke.PolicyConfigMapOwners, "stock: reads ConfigMap orders-config, which the configMaps setting of orders makes"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal is\n%v\nwant it to say %q", err, want)
				}
			}
		})
	}
}

// TestMembersShareNoObjectWithTheirParent: in one namespace, no Kubernetes
// object a member makes has the name of one its parent makes.
func TestMembersShareNoObjectWithTheirParent(t *testing.T) {
	orders := configured()
	orders["rbac"] = []any{map[string]any{"apiGroups": []any{""}, "resources": []any{"pods"}, "verbs": []any{"get"}}}
	orders["clusterRbac"] = orders["rbac"]
	orders["minAvailable"] = 1
	f := family{staging: map[string]any{"createNamespace": true}, orders: orders}
	objects := func(environment string) map[string]string {
		out := map[string]string{}
		for _, res := range f.mustResolve(t, environment).Resources.Resources {
			metadata, ok := res.Properties["metadata"].(map[string]any)
			if ok && !res.Inherited {
				out[res.Type+" "+mustJSON(t, metadata["name"])] = res.ID
			}
		}
		return out
	}
	parents := objects("Staging")
	if parents[kubernetes.TypeServiceAccount+` "orders"`] == "" || parents[gke.TypeNamespace+` "shop"`] == "" {
		t.Fatalf("Staging's objects are %v", parents)
	}
	for object, id := range objects("Preview") {
		if parents[object] != "" {
			t.Errorf("Preview and Staging both make %s, as %s", object, id)
		}
	}
}
