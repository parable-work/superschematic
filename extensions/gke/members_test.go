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
	// Preview has too, and previewOrders are Preview's of orders over them.
	orders, stock, previewOrders map[string]any

	// domain is Staging's domain, which Preview has too.
	domain string

	// exposed has the stack expose orders.
	exposed bool

	// admits has stock's operation require orders as its caller, so stock
	// is given the caller to verify.
	admits bool
}

func (f family) resolve(t *testing.T, environment string) (*ir.ResolvedEnvironment, error) {
	t.Helper()
	orders := ir.ServiceRef{Name: "orders", Kind: ir.SchemaKindAPI}
	stock := ir.ServiceRef{Name: "stock", Kind: ir.SchemaKindAPI}
	values := map[string]any{"project": "acme-shop", "region": "us-east1", "cluster": "acme-shop-gke", "namespace": "shop"}
	maps.Copy(values, f.staging)
	var callers *ir.ServiceCallers
	if f.admits {
		callers = &ir.ServiceCallers{Mode: ir.ServiceCallersRequire, From: []string{orders.Name}}
	}
	service := func(name string, admits *ir.ServiceCallers, calls ...ir.ServiceRef) stack.Service {
		return stack.Service{
			Name: name, Kind: ir.SchemaKindAPI, Language: registry.APILanguageGo, Calls: calls,
			Operations: []stack.Operation{{Name: "Items.get", ServiceCallers: admits}},
		}
	}
	var expose []ir.DeployableRef
	if f.exposed {
		expose = append(expose, ir.DeployableRef{Service: &orders})
	}
	return stack.Resolve(assembleGKE(t), stack.Input{
		Stack: &ir.Stack{Name: "shop-stack", Deploy: []ir.ServiceRef{orders, stock}, Expose: expose, Environments: []*ir.Environment{
			{
				Name: "Staging", Target: gke.Target, Values: values, Domain: f.domain,
				Settings: []*ir.DeployableSettings{
					{Of: ir.DeployableRef{Service: &orders}, Values: f.orders},
					{Of: ir.DeployableRef{Service: &stock}, Values: f.stock},
				},
			},
			{
				Name: "Preview", Extends: "Staging", Parameters: []string{"pr"}, Values: f.preview,
				Settings: []*ir.DeployableSettings{{Of: ir.DeployableRef{Service: &orders}, Values: f.previewOrders}},
			},
		}},
		Services:    []stack.Service{service("orders", nil, stock), service("stock", callers)},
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
// object a member makes has the name of one its parent makes, whichever
// settings name it.
func TestMembersShareNoObjectWithTheirParent(t *testing.T) {
	orders := configured()
	orders["rbac"] = []any{map[string]any{"apiGroups": []any{""}, "resources": []any{"pods"}, "verbs": []any{"get"}}}
	orders["clusterRbac"] = orders["rbac"]
	orders["minAvailable"] = 1
	orders["maxReplicas"] = 3
	orders["securityPolicy"] = "edge"
	named := maps.Clone(orders)
	named["resourceName"], named["serviceAccountName"], named["appName"] = "shop-orders", "orders-runner", "orders-app"
	for _, c := range []struct {
		name, account string
		orders        map[string]any
	}{
		{"names of the workload's", "orders", orders},
		{"names of its settings'", "orders-runner", named},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := family{
				staging: map[string]any{"createNamespace": true, "gateway": map[string]any{"name": "edge"}},
				orders:  c.orders, domain: "shop.example", exposed: true,
			}
			objects := func(environment string) map[string]string {
				out := map[string]string{}
				for _, res := range f.mustResolve(t, environment).Resources.Resources {
					if res.Inherited {
						continue
					}
					if metadata, ok := res.Properties["metadata"].(map[string]any); ok {
						out[res.Type+" "+mustJSON(t, metadata["name"])] = res.ID
					}
					manifests, _ := res.Properties["objs"].([]any)
					for _, raw := range manifests {
						manifest := raw.(map[string]any)
						out[manifest["kind"].(string)+" "+mustJSON(t, manifest["metadata"].(map[string]any)["name"])] = res.ID
					}
				}
				return out
			}
			parents := objects("Staging")
			resource := "orders"
			if name, ok := c.orders["resourceName"].(string); ok {
				resource = name
			}
			for _, object := range []string{
				kubernetes.TypeServiceAccount + ` "` + c.account + `"`, gke.TypeNamespace + ` "shop"`,
				`HTTPRoute "` + resource + `-route"`, `GCPBackendPolicy "` + resource + `-bp"`,
			} {
				if parents[object] == "" {
					t.Fatalf("Staging does not make %s: %v", object, parents)
				}
			}
			for object, id := range objects("Preview") {
				if parents[object] != "" {
					t.Errorf("Preview and Staging both make %s, as %s", object, id)
				}
			}
		})
	}
}

// TestMembersHaveServiceAccountsOfTheirOwn: the parameters follow the name
// serviceAccountName gives an account the stack makes, in the object, in
// the identity it is bound to and in what a callee knows the caller by. The
// name of an account made elsewhere is as the setting says.
func TestMembersHaveServiceAccountsOfTheirOwn(t *testing.T) {
	for _, c := range []struct {
		name, environment     string
		orders, previewOrders map[string]any
		makes                 bool
		account, member       string
		subject               string
	}{
		{
			"the stack's", "Staging", map[string]any{"serviceAccountName": "runner"}, nil, true,
			`"runner"`, `"serviceAccount:acme-shop.svc.id.goog[shop/runner]"`, `"system:serviceaccount:shop:runner"`,
		},
		{
			"the stack's", "Preview", map[string]any{"serviceAccountName": "runner"}, nil, true,
			`{"$concat":["runner-pr",{"$parameter":"pr"}]}`,
			`{"$concat":["serviceAccount:acme-shop.svc.id.goog[shop/runner-pr",{"$parameter":"pr"},"]"]}`,
			`{"$concat":["system:serviceaccount:shop:runner-pr",{"$parameter":"pr"}]}`,
		},
		{
			"one made elsewhere", "Staging", map[string]any{"serviceAccountName": "runner", "existingServiceAccount": true}, nil, false,
			`"runner"`, `"serviceAccount:acme-shop.svc.id.goog[shop/runner]"`, `"system:serviceaccount:shop:runner"`,
		},
		{
			"one made elsewhere", "Preview", map[string]any{"serviceAccountName": "runner", "existingServiceAccount": true}, nil, false,
			`"runner"`, `"serviceAccount:acme-shop.svc.id.goog[shop/runner]"`, `"system:serviceaccount:shop:runner"`,
		},
		{
			"the parent's", "Preview", map[string]any{"serviceAccountName": "runner"}, map[string]any{"existingServiceAccount": true}, false,
			`"runner"`, `"serviceAccount:acme-shop.svc.id.goog[shop/runner]"`, `"system:serviceaccount:shop:runner"`,
		},
	} {
		t.Run(c.name+" in "+c.environment, func(t *testing.T) {
			env := family{orders: c.orders, previewOrders: c.previewOrders, admits: true}.mustResolve(t, c.environment)
			account := env.Resources.Resource("orders.account")
			if (account != nil) != c.makes {
				t.Fatalf("%s makes the account: %v, want %v", c.environment, account != nil, c.makes)
			}
			pod := env.Resources.Resource("orders.deployment").Properties["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
			runsAs := pod["serviceAccountName"]
			if c.makes {
				if want := (ir.Output{Resource: account.ID, Name: "metadata.name"}); runsAs != want {
					t.Errorf("the pod runs as %v, want %v", runsAs, want)
				}
				runsAs = account.Properties["metadata"].(map[string]any)["name"]
			}
			if got := mustJSON(t, runsAs); got != c.account {
				t.Errorf("the workload runs as %s, want %s", got, c.account)
			}
			if got := mustJSON(t, env.Resources.Resource("orders.workload-identity").Properties["member"]); got != c.member {
				t.Errorf("the identity is bound to %s, want %s", got, c.member)
			}
			// The callers field of what stock is given.
			if got := mustJSON(t, env.Deployable("stock").Bindings); !strings.Contains(got, `"subject":`+c.subject) {
				t.Errorf("stock does not know its caller as %s: %s", c.subject, got)
			}
		})
	}
}

// selection is a selector and the object it is of.
type selection struct {
	of     string
	labels map[string]any
}

// selections are what env's objects select pods by, and pods the labels of
// the pods its Deployments run, by the Deployment's node.
func selections(env *ir.ResolvedEnvironment) (selectors []selection, pods map[string]map[string]any) {
	pods = map[string]map[string]any{}
	matchLabels := func(v any) map[string]any {
		selector, _ := v.(map[string]any)
		labels, _ := selector["matchLabels"].(map[string]any)
		return labels
	}
	for _, res := range env.Resources.Resources {
		spec, ok := res.Properties["spec"].(map[string]any)
		if !ok {
			continue
		}
		var labels map[string]any
		switch res.Type {
		case kubernetes.TypeService:
			labels, _ = spec["selector"].(map[string]any)
		case kubernetes.TypeNetworkPolicy:
			labels = matchLabels(spec["podSelector"])
		case kubernetes.TypeDeployment:
			labels = matchLabels(spec["selector"])
			template := spec["template"].(map[string]any)
			pods[res.ID] = template["metadata"].(map[string]any)["labels"].(map[string]any)
			affinity, _ := template["spec"].(map[string]any)["affinity"].(map[string]any)
			if anti, ok := affinity["podAntiAffinity"].(map[string]any); ok {
				term := anti["requiredDuringSchedulingIgnoredDuringExecution"].([]any)[0].(map[string]any)
				selectors = append(selectors, selection{res.ID + " anti-affinity", matchLabels(term["labelSelector"])})
			}
		case gke.TypePDB:
			labels = matchLabels(spec["selector"])
		default:
			continue
		}
		selectors = append(selectors, selection{res.ID, labels})
	}
	return selectors, pods
}

// TestMembersSelectNoPodOfTheirParents: in one namespace, what a member's
// objects select is among its own pods, and what its parent's select is
// among the parent's, whether appName names the pods or the workload does.
func TestMembersSelectNoPodOfTheirParents(t *testing.T) {
	for name, orders := range map[string]map[string]any{
		"the workload's name": {},
		"appName":             {"appName": "orders-app"},
		"appName and labels":  {"appName": "orders-app", "selectorLabels": map[string]any{"tier": "api"}},
	} {
		t.Run(name, func(t *testing.T) {
			orders["minAvailable"], orders["podAntiAffinity"] = 1, "required"
			f := family{
				staging: map[string]any{"gateway": map[string]any{"name": "edge"}}, domain: "shop.example", exposed: true,
				orders: orders,
			}
			orders["extraRoutes"] = []any{map[string]any{"name": "models", "serviceName": "orders-models"}}
			staging, stagingPods := selections(f.mustResolve(t, "Staging"))
			preview, previewPods := selections(f.mustResolve(t, "Preview"))
			// orders' Deployment, its anti-affinity, two Services, a
			// NetworkPolicy and a PDB, stock's Deployment, Service and
			// NetworkPolicy, and the edge's NetworkPolicy.
			if len(staging) != 10 || len(preview) != 10 {
				t.Fatalf("Staging has %d selectors and Preview %d, want 10: %v", len(staging), len(preview), staging)
			}
			selects := func(s selection, pods map[string]map[string]any) bool {
				for _, labels := range pods {
					if len(s.labels) > 0 && !slices.ContainsFunc(slices.Collect(maps.Keys(s.labels)), func(key string) bool {
						return mustJSON(t, labels[key]) != mustJSON(t, s.labels[key])
					}) {
						return true
					}
				}
				return false
			}
			for _, s := range staging {
				if !selects(s, stagingPods) || selects(s, previewPods) {
					t.Errorf("Staging's %s selects %v: its own pods %v, Preview's %v", s.of, s.labels, selects(s, stagingPods), selects(s, previewPods))
				}
			}
			for _, s := range preview {
				if !selects(s, previewPods) || selects(s, stagingPods) {
					t.Errorf("Preview's %s selects %v: its own pods %v, Staging's %v", s.of, s.labels, selects(s, previewPods), selects(s, stagingPods))
				}
			}
		})
	}
}

// TestMembersPodNamesReachTheirOwnPods: a name podNames gives a peer in the
// member's namespace selects the member's own pods of that name beside the
// ones it is written for. A peer in another namespace, and every peer in an
// environment without parameters, has the names as written.
func TestMembersPodNamesReachTheirOwnPods(t *testing.T) {
	const written = `["orders-app","collector"]`
	const both = `["orders-app","collector",{"$concat":["orders-app-pr",{"$parameter":"pr"}]},{"$concat":["collector-pr",{"$parameter":"pr"}]}]`
	peers := func() []any {
		names := []any{"orders-app", "collector"}
		return []any{
			map[string]any{"podNames": names},
			map[string]any{"podNames": names, "namespace": "shop"},
			map[string]any{"podNames": names, "namespace": "telemetry"},
		}
	}
	f := family{
		orders: map[string]any{"appName": "orders-app"},
		stock: map[string]any{
			"ingressRules": []any{map[string]any{"from": peers()}},
			"egressRules":  []any{map[string]any{"to": peers()}},
		},
	}
	for environment, want := range map[string][]string{
		"Staging": {written, written, written},
		"Preview": {both, both, written},
	} {
		spec := f.mustResolve(t, environment).Resources.Resource("stock.ingress").Properties["spec"].(map[string]any)
		for rules, key := range map[string]string{"ingress": "from", "egress": "to"} {
			var got []string
			for _, raw := range spec[rules].([]any)[0].(map[string]any)[key].([]any) {
				expression := raw.(map[string]any)["podSelector"].(map[string]any)["matchExpressions"].([]any)[0].(map[string]any)
				got = append(got, mustJSON(t, expression["values"]))
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s's %s rule selects the names\n%v\nwant\n%v", environment, rules, got, want)
			}
		}
	}
}

// TestMembersServeNoHostOfTheirParents: a member that takes a host its
// parent's settings write is refused with the way out for the setting, and
// one with a host of its own, or under the domain, is not.
func TestMembersServeNoHostOfTheirParents(t *testing.T) {
	const domain = "shop.example"
	gateway := map[string]any{"gateway": map[string]any{"name": "edge"}}
	route := func(host string) []any {
		return []any{map[string]any{"name": "models", "hostnames": []any{host}}}
	}
	for _, c := range []struct {
		name string
		f    family
		// refusal is what the refusal says, nil for none, and address
		// orders' public address in Preview where there is none.
		refusal []string
		address string
	}{
		{
			name: "hostname",
			f:    family{staging: gateway, domain: domain, exposed: true, orders: map[string]any{"hostname": "orders.example"}},
			refusal: []string{
				"environment Preview would serve it at a host of environment Staging", "orders.example (hostname)",
				"set hostname in Preview to a host of its own", "leave it out of Staging and Preview", "under the domain shop.example",
			},
		},
		{
			name:    "hostname with no domain",
			f:       family{staging: gateway, exposed: true, orders: map[string]any{"hostname": "orders.example"}},
			refusal: []string{"orders.example (hostname)", "under a domain you set in Staging"},
		},
		{
			name:    "hostname with no gateway",
			f:       family{domain: domain, exposed: true, orders: map[string]any{"hostname": "orders.example"}},
			refusal: []string{"orders.example (hostname)"},
		},
		{
			name: "one of hostnames",
			f: family{
				staging: gateway, domain: domain, exposed: true,
				orders:        map[string]any{"hostnames": []any{"orders.example", "*.orders.example"}},
				previewOrders: map[string]any{"hostnames": []any{"previews.example", "*.orders.example"}},
			},
			refusal: []string{": *.orders.example (hostnames);", "set hostnames in Preview"},
		},
		{
			name: "hostname beside hostnames of the member's",
			f: family{
				staging: gateway, domain: domain, exposed: true, orders: map[string]any{"hostname": "orders.example"},
				previewOrders: map[string]any{"hostnames": []any{"previews.example"}},
			},
			refusal: []string{"orders.example (hostname)"},
		},
		{
			name: "an extra route's",
			f: family{
				staging: gateway, domain: domain, exposed: true,
				orders: map[string]any{"extraRoutes": route("models.example")},
			},
			refusal: []string{"models.example (extraRoutes)", "set extraRoutes in Preview to routes on hosts of its own"},
		},
		{
			name: "hosts of the member's own",
			f: family{
				staging: gateway, domain: domain, exposed: true,
				orders:        map[string]any{"hostname": "orders.example", "extraRoutes": route("models.example")},
				previewOrders: map[string]any{"hostname": "previews.example", "extraRoutes": route("models.previews.example")},
			},
			address: `"https://previews.example"`,
		},
		{
			name:    "hosts under the domain",
			f:       family{staging: gateway, domain: domain, exposed: true},
			address: `{"$concat":["https://orders-pr",{"$parameter":"pr"},".shop.example"]}`,
		},
		{
			name:    "a workload that is not exposed",
			f:       family{staging: gateway, domain: domain, orders: map[string]any{"hostname": "orders.example"}},
			address: `null`,
		},
		{
			name: "a workload the parent turns off",
			f: family{
				staging: gateway, domain: domain, exposed: true,
				orders:        map[string]any{"hostname": "orders.example", "disabled": true},
				previewOrders: map[string]any{"disabled": false},
			},
			address: `"https://orders.example"`,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.f.mustResolve(t, "Staging")
			env, err := c.f.resolve(t, "Preview")
			if c.refusal == nil {
				if err != nil {
					t.Fatalf("Resolve(Preview): %v", err)
				}
				if got := mustJSON(t, env.Deployable("orders").PublicAddress); got != c.address {
					t.Errorf("Preview's orders is at %s, want %s", got, c.address)
				}
				return
			}
			if err == nil {
				t.Fatal("Resolve took a member at its parent's host")
			}
			for _, want := range append([]string{string(stack.CodeUnrealizable)}, c.refusal...) {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal is\n%v\nwant it to say %q", err, want)
				}
			}
		})
	}
}

// holder is a stack whose Preview, with the parameter pr, extends its
// Staging. Its API orders reads and writes orders-db, orders-files and
// orders-cache, and has the app Desk, so each connector that grants a
// workload access does.
type holder struct {
	// preview are values of Preview's over Staging's.
	preview map[string]any

	// orders and db are the settings of the API and its database in
	// Staging, and previewOrders and previewDB Preview's over them.
	orders, db, previewOrders, previewDB map[string]any

	// desk are the settings of Desk in both, in place of the API's.
	desk map[string]any

	// deskOff has Staging turn Desk off, and Preview turn it on.
	deskOff bool
}

func (h holder) mustResolve(t *testing.T, environment string) *ir.ResolvedEnvironment {
	t.Helper()
	orders := ir.ServiceRef{Name: "orders", Kind: ir.SchemaKindAPI}
	db := ir.ServiceRef{Name: "orders-db", Kind: ir.SchemaKindDB}
	files := ir.ServiceRef{Name: "orders-files", Kind: ir.SchemaKindBucket}
	cache := ir.ServiceRef{Name: "orders-cache", Kind: ir.SchemaKindMemoryStore}
	settings := func(orderValues, dbValues map[string]any, desk bool) []*ir.DeployableSettings {
		deskValues := orderValues
		if h.desk != nil {
			deskValues = h.desk
		}
		return []*ir.DeployableSettings{
			{Of: ir.DeployableRef{Service: &orders}, Values: orderValues},
			{Of: ir.DeployableRef{Service: &orders, App: "Desk"}, Values: deskValues, Enabled: &desk},
			{Of: ir.DeployableRef{Service: &db}, Values: dbValues},
		}
	}
	env, err := stack.Resolve(assembleGKE(t), stack.Input{
		Stack: &ir.Stack{Name: "shop-stack", Deploy: []ir.ServiceRef{orders}, Environments: []*ir.Environment{
			{
				Name: "Staging", Target: gke.Target, Settings: settings(h.orders, h.db, !h.deskOff),
				Values: map[string]any{"project": "acme-shop", "region": "us-east1", "cluster": "acme-shop-gke", "namespace": "shop"},
			},
			{
				Name: "Preview", Extends: "Staging", Parameters: []string{"pr"}, Values: h.preview,
				Settings: settings(h.previewOrders, h.previewDB, true),
			},
		}},
		Services: []stack.Service{
			{Name: db.Name, Kind: db.Kind, Dialects: []string{registry.SQLDialectPostgres}},
			{Name: files.Name, Kind: files.Kind},
			{Name: cache.Name, Kind: cache.Kind},
			{
				Name: orders.Name, Kind: orders.Kind, Language: registry.APILanguageGo,
				Dependencies: []ir.ServiceRef{db}, Buckets: []ir.ServiceRef{files}, MemoryStores: []ir.ServiceRef{cache},
				Operations: []stack.Operation{{Name: "Orders.get"}},
				Apps:       []ir.App{{Name: "Desk"}},
			},
		},
		Environment: environment,
	})
	if err != nil {
		t.Fatalf("Resolve(%s): %v", environment, err)
	}
	return env
}

// The nodes that give orders access, as they are named for an account the
// stack makes: the binding of its Kubernetes account to its Google one, and
// what each connector grants the Google one.
const (
	identityGrant = "orders.workload-identity"
	clientGrant   = "orders.cloudsql-client.orders-db"
	loginGrant    = "orders.cloudsql-login.orders-db"
	databaseUser  = "orders.database-user.orders-db"
	cacheGrant    = "orders.memorystore.orders-cache"
	filesGrant    = "orders.storage.orders-files"
)

// accessIDs are the IDs in an environment of the nodes that give orders
// access, by the constants above. An account the workload adopts has nodes
// of its own, named by its email, the instance a grant is on and the
// Kubernetes account it is bound to, unless that one has a parameter in its
// name.
func (h holder) accessIDs(environment string) map[string]string {
	settings, db := map[string]any{}, map[string]any{}
	maps.Copy(settings, h.orders)
	maps.Copy(db, h.db)
	if environment == "Preview" {
		maps.Copy(settings, h.previewOrders)
		maps.Copy(db, h.previewDB)
	}
	ids := map[string]string{}
	for _, id := range []string{identityGrant, clientGrant, loginGrant, databaseUser, cacheGrant, filesGrant} {
		ids[id] = id
	}
	email, ok := settings["existingGsaEmail"].(string)
	if !ok {
		return ids
	}
	for id := range ids {
		ids[id] = email + strings.TrimPrefix(id, "orders")
	}
	if adopted, ok := db["existingInstance"].(string); ok {
		instance := adopted[strings.LastIndex(adopted, ":")+1:]
		ids[clientGrant] = email + ".cloudsql-client." + instance
		ids[loginGrant] = email + ".cloudsql-login." + instance
	}
	account, named := settings["serviceAccountName"].(string)
	if !named {
		account = "orders"
	}
	if existing, _ := settings["existingServiceAccount"].(bool); existing || environment != "Preview" {
		ids[identityGrant] += "." + account
	} else {
		ids[identityGrant] = identityGrant
	}
	return ids
}

// TestMembersInheritTheGrantsTheirParentMakes: a grant to an account made
// elsewhere has one owner. The member inherits each one its parent makes, so
// its destroy leaves the parent's access as it is, and makes each other one
// itself.
func TestMembersInheritTheGrantsTheirParentMakes(t *testing.T) {
	over := func(base map[string]any, values ...any) map[string]any {
		out := maps.Clone(base)
		for i := 0; i < len(values); i += 2 {
			out[values[i].(string)] = values[i+1]
		}
		return out
	}
	google := map[string]any{"existingGsaEmail": "orders@acme-shop.iam.gserviceaccount.com"}
	both := over(google, "serviceAccountName", "runner", "existingServiceAccount", true)
	adopted := map[string]any{"existingInstance": "acme-shop:us-east1:shared"}
	sql := []string{clientGrant, loginGrant, databaseUser}
	all := append([]string{identityGrant, cacheGrant, filesGrant}, sql...)

	for _, c := range []struct {
		name string
		holder
		// absent are the grants Staging does not make, and inherited those
		// Preview has from it.
		absent, inherited []string
	}{
		{
			name:      "both accounts made elsewhere",
			holder:    holder{orders: both},
			inherited: append([]string{identityGrant, cacheGrant}, sql...),
		},
		{
			name:      "a Kubernetes account of the member's own",
			holder:    holder{orders: google},
			inherited: append([]string{cacheGrant}, sql...),
		},
		{
			name:      "the Kubernetes account the parent makes",
			holder:    holder{orders: over(google, "serviceAccountName", "runner"), previewOrders: map[string]any{"existingServiceAccount": true}},
			inherited: append([]string{identityGrant, cacheGrant}, sql...),
		},
		{name: "accounts the stack makes"},
		{
			name:   "another Google account in the member",
			holder: holder{orders: both, previewOrders: map[string]any{"existingGsaEmail": "previews@acme-shop.iam.gserviceaccount.com"}},
		},
		{
			name:   "a Google account the parent does not take",
			holder: holder{previewOrders: both},
		},
		{
			name:      "a member in a namespace of its own",
			holder:    holder{orders: both, preview: map[string]any{"namespace": "shop-previews"}},
			inherited: append([]string{cacheGrant}, sql...),
		},
		{
			name:      "a binding the parent leaves to be made elsewhere",
			holder:    holder{orders: over(both, "existingWorkloadIdentity", true), previewOrders: map[string]any{"existingWorkloadIdentity": false}},
			absent:    []string{identityGrant},
			inherited: append([]string{cacheGrant}, sql...),
		},
		{
			name: "grants the parent leaves to be made elsewhere",
			holder: holder{
				orders: over(both, "existingWorkloadIdentity", true), db: adopted,
				previewOrders: map[string]any{"existingWorkloadIdentity": false},
			},
			absent:    append([]string{identityGrant}, sql...),
			inherited: []string{cacheGrant},
		},
		{
			name:   "a workload the parent turns off",
			holder: holder{orders: over(both, "disabled", true), previewOrders: map[string]any{"disabled": false}},
			absent: all,
		},
		{
			name:      "an instance made elsewhere",
			holder:    holder{orders: both, db: adopted},
			inherited: append([]string{identityGrant, cacheGrant}, sql...),
		},
		{
			name:      "another instance in the member",
			holder:    holder{orders: both, db: adopted, previewDB: map[string]any{"existingInstance": "acme-shop:us-east1:previews"}},
			inherited: []string{identityGrant, cacheGrant},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			staging, preview := c.holder.mustResolve(t, "Staging"), c.holder.mustResolve(t, "Preview")
			inStaging, inPreview := c.holder.accessIDs("Staging"), c.holder.accessIDs("Preview")
			for _, id := range all {
				theirs, ours := staging.Resources.Resource(inStaging[id]), preview.Resources.Resource(inPreview[id])
				if made := theirs != nil && !theirs.Inherited && applied(staging, theirs.ID); made == slices.Contains(c.absent, id) {
					t.Errorf("Staging makes %s: %v", inStaging[id], made)
				}
				if ours == nil {
					t.Errorf("Preview has no %s", inPreview[id])
					continue
				}
				inherits := slices.Contains(c.inherited, id)
				if ours.Inherited != inherits || applied(preview, ours.ID) == inherits {
					t.Errorf("Preview inherits %s: %v, and a step makes it: %v; want inherited %v", ours.ID, ours.Inherited, applied(preview, ours.ID), inherits)
				}
				if inherits && theirs != nil && mustJSON(t, ours.Properties) != mustJSON(t, theirs.Properties) {
					t.Errorf("Preview inherits %s as\n%s\nand Staging makes\n%s", id, mustJSON(t, ours.Properties), mustJSON(t, theirs.Properties))
				}
			}
			// The grant on the files names a bucket of the member's own.
			if bucket := preview.Resources.Resource("orders-files.bucket"); bucket == nil || bucket.Inherited {
				t.Errorf("Preview does not make its bucket: %+v", bucket)
			}
		})
	}
}

// TestMembersMakeTheGrantsOfAnAppTheirParentTurnsOff: the parent's graph
// says what the parent makes, so a member's app has its own binding when
// the parent runs no such app, and what the parent makes all the same is the
// parent's: what the app's account is granted, and the binding of a
// Kubernetes account another workload runs as too.
func TestMembersMakeTheGrantsOfAnAppTheirParentTurnsOff(t *testing.T) {
	const email = "orders@acme-shop.iam.gserviceaccount.com"
	for _, c := range []struct {
		name   string
		orders map[string]any
		want   map[string]bool
	}{
		{
			"a Kubernetes account of each workload's own", map[string]any{"existingGsaEmail": email},
			map[string]bool{"orders-desk.workload-identity": false, email + ".cloudsql-client.orders-db": true},
		},
		{
			"one Kubernetes account", map[string]any{"existingGsaEmail": email, "serviceAccountName": "runner", "existingServiceAccount": true},
			map[string]bool{email + ".workload-identity.runner": true, email + ".cloudsql-client.orders-db": true},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			checkAppTurnedOff(t, holder{deskOff: true, orders: c.orders}, c.want)
		})
	}
}

func checkAppTurnedOff(t *testing.T, h holder, want map[string]bool) {
	t.Helper()
	staging, preview := h.mustResolve(t, "Staging"), h.mustResolve(t, "Preview")
	for id, inherits := range want {
		if makes := applied(staging, id); makes != inherits {
			t.Errorf("Staging makes %s: %v, want %v", id, makes, inherits)
		}
		if res := preview.Resources.Resource(id); res == nil || res.Inherited != inherits || applied(preview, id) == inherits {
			t.Errorf("Preview's %s is %+v, want inherited %v", id, res, inherits)
		}
	}
}
