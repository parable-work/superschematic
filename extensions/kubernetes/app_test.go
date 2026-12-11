package kubernetes_test

import (
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
	"github.com/parable-work/superschematic/stack/stacktest"

	"github.com/parable-work/superschematic/extensions/kubernetes"
)

// The apps of the apps stack (D78): orders-api (Rust) declares Backoffice,
// a Topcoat app whose program answers /stock/readyz once it is ready, and
// Kiosk, which declares no readiness path. Both call catalog-api, as
// orders-api does, whose reindex only orders-api may call with no end
// user.
const (
	backofficeApp  = "orders-api-backoffice"
	kioskApp       = "orders-api-kiosk"
	backofficePath = "/stock/readyz"
)

var (
	backoffice = stacktest.AppOf(ordersAPI, "Backoffice")
	kiosk      = stacktest.AppOf(ordersAPI, "Kiosk")
)

func appServices() []stack.Service {
	return []stack.Service{
		{
			Name: catalogAPI.Name, Kind: ir.SchemaKindAPI, Language: registry.APILanguageGo,
			Operations: []stack.Operation{
				{Name: "CatalogQueries.listProducts"},
				{Name: "CatalogMutations.reindex", ServiceCallers: &ir.ServiceCallers{Mode: ir.ServiceCallersRequire, From: []string{ordersAPI.Name}}},
			},
		},
		{
			Name: ordersAPI.Name, Kind: ir.SchemaKindAPI, Language: registry.APILanguageRust,
			Calls:      []ir.ServiceRef{catalogAPI},
			Operations: []stack.Operation{{Name: "OrderQueries.getOrder", UserClause: true}},
			Apps: []ir.App{
				{Name: "Backoffice", Extensions: []string{"topcoat"}, Readiness: backofficePath},
				{Name: "Kiosk"},
			},
		},
	}
}

// apps is the stack: both APIs, Backoffice exposed. Staging runs both
// apps; Preview extends it with a parameter; Production turns Kiosk off
// and runs two replicas of Backoffice.
func apps() *ir.Stack {
	off := false
	return &ir.Stack{
		Name:   "Apps",
		Deploy: []ir.ServiceRef{catalogAPI, ordersAPI},
		Expose: []ir.DeployableRef{backoffice},
		Environments: []*ir.Environment{
			{
				Name:   "Staging",
				Target: kubernetes.Target,
				Values: map[string]any{
					"namespace":            "apps-staging",
					"imageRepository":      "ghcr.io/acme",
					"serviceAccountIssuer": "https://kubernetes.default.svc.cluster.local",
				},
			},
			{
				Name:       "Preview",
				Extends:    "Staging",
				Parameters: []string{"pr"},
			},
			{
				Name:   "Production",
				Target: kubernetes.Target,
				Values: map[string]any{
					"namespace":            "apps",
					"imageRepository":      "ghcr.io/acme",
					"serviceAccountIssuer": "https://kubernetes.default.svc.cluster.local",
				},
				Settings: []*ir.DeployableSettings{
					{Of: backoffice, Values: map[string]any{"replicas": float64(2)}},
					{Of: kiosk, Enabled: &off},
				},
			},
		},
	}
}

// TestAppsGolden resolves the apps stack in each environment and checks
// the environment.json it writes against the golden file.
func TestAppsGolden(t *testing.T) {
	reg := assemble(t)
	s := apps()
	for _, env := range s.Environments {
		t.Run(env.Name, func(t *testing.T) {
			checkGolden(t, reg, s, appServices(), env.Name)
		})
	}
}

// container is the one container of a Deployment's pods.
func container(t *testing.T, env *ir.ResolvedEnvironment, deployment string) map[string]any {
	t.Helper()
	spec := node(t, env, deployment).Properties["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	return spec["containers"].([]any)[0].(map[string]any)
}

// TestAppPlatform: each app is placed on kubernetes.app, a Deployment of
// its image behind a Service at its in-cluster address, listening on
// $PORT. An app whose `@app` declares a readiness path is started and
// kept in its Service by a GET of it, and kept alive by a TCP probe of
// its port; one that declares none is probed on its port alone. Its http
// edges are its API's, through the app connector, with a NetworkPolicy
// that admits it to its callee; the exposed app has a LoadBalancer
// Service and admits every peer, the other a ClusterIP Service and none.
func TestAppPlatform(t *testing.T) {
	env := resolve(t, assemble(t), apps(), appServices(), "Staging")
	for name, exposed := range map[string]bool{backofficeApp: true, kioskApp: false} {
		d := env.Deployable(name)
		if d == nil || d.Kind != ir.DeployableApp || d.Platform != kubernetes.App || d.Language != registry.APILanguageRust || d.Artifact != ir.ArtifactImage || d.Exposed != exposed {
			t.Fatalf("app %s is %+v", name, d)
		}
		if got, want := jsonOf(t, d.Address), `"http://`+name+`.apps-staging.svc.cluster.local"`; got != want {
			t.Errorf("%s's address = %s, want %s", name, got, want)
		}
		var http int
		for _, e := range env.Edges {
			if e.From != name {
				continue
			}
			if e.Kind != ir.EdgeHTTP || e.Connector != kubernetes.AppHTTPConnector || e.To != catalogAPI.Name {
				t.Errorf("edge %s: %s by %s to %s", e.ID, e.Kind, e.Connector, e.To)
			}
			http++
		}
		if http != 1 {
			t.Errorf("%s has %d http edges, want its API's one to catalog-api", name, http)
		}
		if got, want := jsonOf(t, node(t, env, name+".calls."+catalogAPI.Name).Properties["spec"].(map[string]any)["ingress"]), `[{"from":[{"podSelector":{"matchLabels":{"app.kubernetes.io/name":"`+name+`"}}}],"ports":[{"port":8080,"protocol":"TCP"}]}]`; got != want {
			t.Errorf("%s's edge admits %s, want %s", name, got, want)
		}
		serviceType := map[bool]string{true: "LoadBalancer", false: "ClusterIP"}[exposed]
		if got := node(t, env, name+".service").Properties["spec"].(map[string]any)["type"]; got != serviceType {
			t.Errorf("%s's Service is %v, want %s", name, got, serviceType)
		}
		if _, admitsAll := node(t, env, name+".ingress").Properties["spec"].(map[string]any)["ingress"]; admitsAll != exposed {
			t.Errorf("%s's own policy admits every peer: %v, want %v", name, admitsAll, exposed)
		}
		c := container(t, env, name+".deployment")
		if got := jsonOf(t, c["env"]); !strings.Contains(got, `{"name":"PORT","value":"8080"}`) {
			t.Errorf("%s's env lacks PORT: %s", name, got)
		}
		if got := jsonOf(t, c["livenessProbe"]); got != `{"failureThreshold":3,"periodSeconds":15,"tcpSocket":{"port":"http"},"timeoutSeconds":4}` {
			t.Errorf("%s's liveness probe = %s", name, got)
		}
	}

	c := container(t, env, backofficeApp+".deployment")
	for probe, want := range map[string]string{
		"startupProbe":   `{"failureThreshold":24,"httpGet":{"path":"` + backofficePath + `","port":"http"},"periodSeconds":5,"timeoutSeconds":4}`,
		"readinessProbe": `{"failureThreshold":2,"httpGet":{"path":"` + backofficePath + `","port":"http"},"periodSeconds":5,"timeoutSeconds":4}`,
	} {
		if got := jsonOf(t, c[probe]); got != want {
			t.Errorf("Backoffice's %s = %s, want %s", probe, got, want)
		}
	}
	c = container(t, env, kioskApp+".deployment")
	for probe, want := range map[string]string{
		"startupProbe":   `{"failureThreshold":24,"periodSeconds":5,"tcpSocket":{"port":"http"},"timeoutSeconds":4}`,
		"readinessProbe": `{"failureThreshold":2,"periodSeconds":5,"tcpSocket":{"port":"http"},"timeoutSeconds":4}`,
	} {
		if got := jsonOf(t, c[probe]); got != want {
			t.Errorf("Kiosk's %s = %s, want %s", probe, got, want)
		}
	}

	// catalog-api admits both apps as orders-api's callers, by their own
	// service accounts.
	callers := jsonOf(t, binding(t, env, catalogAPI.Name, "CATALOG_API_CALLERS").Value)
	for _, name := range []string{backofficeApp, kioskApp, ordersAPI.Name} {
		if want := `"subject":"system:serviceaccount:apps-staging:` + name + `"`; !strings.Contains(callers, want) {
			t.Errorf("catalog-api's callers field lacks %s: %s", want, callers)
		}
	}
}

// TestAppTurnedOff: an app the environment turns off stays in the
// environment with its edges, and has no address and no resource of its
// own; its edge derives its endpoint but admits no pod.
func TestAppTurnedOff(t *testing.T) {
	env := resolve(t, assemble(t), apps(), appServices(), "Production")
	d := env.Deployable(kioskApp)
	if d == nil || d.App == nil || d.App.Enabled {
		t.Fatalf("Kiosk is %+v, want it in the environment and off", d)
	}
	if d.Address != nil {
		t.Errorf("an app turned off has the address %v", d.Address)
	}
	for _, res := range env.Resources.Resources {
		if strings.HasPrefix(res.ID, kioskApp+".") {
			t.Errorf("an app turned off has %s", res.ID)
		}
	}
	if binding(t, env, kioskApp, "CATALOG_API_SERVICE") == nil {
		t.Errorf("an app turned off has no endpoint")
	}
	if got := node(t, env, backofficeApp+".deployment").Properties["spec"].(map[string]any)["replicas"]; got != float64(2) {
		t.Errorf("Backoffice's replicas = %v, want 2", got)
	}
}

// TestAppUnderADomain: an exposed app under the environment's domain is
// refused, as an exposed server is.
func TestAppUnderADomain(t *testing.T) {
	s := apps()
	s.Environments[0].Domain = "apps.acme.dev"
	_, err := stack.Resolve(assemble(t), stack.Input{Stack: s, Services: appServices(), Environment: "Staging"})
	if err == nil || !strings.Contains(err.Error(), "app "+backofficeApp+" is exposed under the domain apps.acme.dev") {
		t.Fatalf("Resolve = %v, want the app refused under the domain", err)
	}
}
