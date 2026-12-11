package kubernetes_test

import (
	"bytes"
	"encoding/json"
	"flag"
	"github.com/parable-work/superschematic/generator"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
	"github.com/parable-work/superschematic/stack/stacktest"

	"github.com/parable-work/superschematic/extensions/kubernetes"
	"github.com/parable-work/superschematic/extensions/kubernetes/schemas"
)

var update = flag.Bool("update", false, "rewrite the golden environment.json files")

// goldenRoot is the output root the golden files live under, laid out as
// a build writes them: stack/<stack>/<environment>/environment.json.
const goldenRoot = "testdata/golden"

// pulumiStub registers a provisioner under the name the kubernetes target
// names. The real one is the pulumi extension's; a distribution links
// both.
type pulumiStub struct{}

func (pulumiStub) Name() string { return "pulumi-stub" }

func (pulumiStub) Register(r *registry.Registry) error {
	return r.RegisterProvisioner(registry.ProvisionerSpec{
		Name: kubernetes.Provisioner, Extension: "pulumi-stub", Provisioner: &stacktest.FakeProvisioner{},
		Tools: []registry.CLITool{{Name: "pulumi", Version: "3.259.0"}},
	})
}

func assemble(t *testing.T, extra ...registry.Extension) *registry.Registry {
	t.Helper()
	reg, err := generator.Assemble(registry.DefaultNaming(), append([]registry.Extension{kubernetes.Extension{}, pulumiStub{}}, extra...)...)
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	return reg
}

// The services of the mesh stack: three APIs in the three server
// languages and no database, since the target places servers only.
// catalog-api (Go) has reindex, which only orders-api's server may call
// with no end user; pricing-api (Rust) has quote, which orders-api's
// server may call on its own; orders-api (TypeScript) calls both, and
// reads a secret and a literal field.
var (
	catalogAPI = ir.ServiceRef{Name: "catalog-api", Kind: ir.SchemaKindAPI}
	ordersAPI  = ir.ServiceRef{Name: "orders-api", Kind: ir.SchemaKindAPI}
	pricingAPI = ir.ServiceRef{Name: "pricing-api", Kind: ir.SchemaKindAPI}
)

func meshServices() []stack.Service {
	def := func(v string) *string { return &v }
	return []stack.Service{
		{
			Name: catalogAPI.Name, Kind: ir.SchemaKindAPI, Language: registry.APILanguageGo,
			Operations: []stack.Operation{
				{Name: "CatalogQueries.listProducts"},
				{Name: "CatalogMutations.reindex", ServiceCallers: &ir.ServiceCallers{Mode: ir.ServiceCallersRequire, From: []string{ordersAPI.Name}}},
			},
		},
		{
			Name: pricingAPI.Name, Kind: ir.SchemaKindAPI, Language: registry.APILanguageRust,
			Operations: []stack.Operation{
				{Name: "Quotes.quote", UserClause: true, ServiceCallers: &ir.ServiceCallers{Mode: ir.ServiceCallersAllow, From: []string{ordersAPI.Name}}},
			},
		},
		{
			Name: ordersAPI.Name, Kind: ir.SchemaKindAPI, Language: registry.APILanguageTypeScript,
			Calls: []ir.ServiceRef{catalogAPI, pricingAPI},
			Config: &stack.Config{
				Type: "OrdersConfig",
				Fields: []stack.ConfigField{
					{Name: "STRIPE_KEY", Required: true, Secret: true, InheritedFrom: "PaymentsSecrets"},
					{Name: "LOG_LEVEL", Required: true, Default: def("info")},
				},
			},
			Operations: []stack.Operation{{Name: "OrderQueries.getOrder", UserClause: true}},
		},
	}
}

// mesh is the stack: the three APIs, orders-api exposed. Staging runs in
// a kind or kubeadm cluster, whose callees fetch the cluster's keys from
// the API server with their pods' tokens under the cluster's CA; Preview
// extends it with a parameter, so each member names its resources, its
// address and its callers' subjects under it; Production runs on GKE,
// whose callees fetch the cluster's public key set with the system's
// roots, with two replicas of each server and catalog-api's service
// account bound to a Google service account.
func mesh() *ir.Stack {
	return &ir.Stack{
		Name:   "Mesh",
		Deploy: []ir.ServiceRef{catalogAPI, ordersAPI, pricingAPI},
		Expose: []ir.DeployableRef{stacktest.Of(ordersAPI)},
		Environments: []*ir.Environment{
			{
				Name:   "Staging",
				Target: kubernetes.Target,
				Values: map[string]any{
					"namespace":            "mesh-staging",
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
					"namespace":            "mesh",
					"imageRepository":      "us-docker.pkg.dev/acme-prod/images",
					"serviceAccountIssuer": "https://container.googleapis.com/v1/projects/acme-prod/locations/us-east1/clusters/mesh",
					"jwksUrl":              "https://container.googleapis.com/v1/projects/acme-prod/locations/us-east1/clusters/mesh/jwks",
				},
				Settings: []*ir.DeployableSettings{
					{Of: stacktest.Of(catalogAPI), Values: map[string]any{
						"replicas": float64(2), "cpu": "1", "memory": "1Gi",
						"serviceAccountAnnotations": map[string]any{"iam.gke.io/gcp-service-account": "catalog@acme-prod.iam.gserviceaccount.com"},
					}},
					{Of: stacktest.Of(ordersAPI), Values: map[string]any{"replicas": float64(2)}},
					{Of: stacktest.Of(pricingAPI), Values: map[string]any{"replicas": float64(2)}},
				},
			},
		},
	}
}

func resolve(t *testing.T, reg *registry.Registry, s *ir.Stack, services []stack.Service, env string) *ir.ResolvedEnvironment {
	t.Helper()
	resolved, err := stack.Resolve(reg, stack.Input{Stack: s, Services: services, Environment: env})
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

// TestGolden resolves the mesh stack on kubernetes in each environment and
// checks the environment.json it writes, resource graph included, against
// the golden file. Resolution validated every node against the pinned
// schema of its type on the way, and ran the target's policy rule.
func TestGolden(t *testing.T) {
	reg := assemble(t)
	s := mesh()
	for _, env := range s.Environments {
		t.Run(env.Name, func(t *testing.T) {
			checkGolden(t, reg, s, meshServices(), env.Name)
		})
	}
}

// checkGolden resolves env of s and checks the environment.json it writes
// against the golden file, which -update rewrites.
func checkGolden(t *testing.T, reg *registry.Registry, s *ir.Stack, services []stack.Service, env string) {
	t.Helper()
	resolved := resolve(t, reg, s, services, env)
	path, err := stack.Write(t.TempDir(), resolved)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	golden := stack.EnvironmentPath(goldenRoot, s.Name, env)
	if *update {
		if err := os.MkdirAll(filepath.Dir(golden), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("%v (run with -update to write it)", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("environment.json differs from %s; run with -update and review the diff", golden)
	}
}

// node returns the resolved node id, failing the test without it.
func node(t *testing.T, env *ir.ResolvedEnvironment, id string) *ir.Resource {
	t.Helper()
	for _, res := range env.Resources.Resources {
		if res.ID == id {
			return res
		}
	}
	t.Fatalf("no node %s", id)
	return nil
}

// jsonOf is v's JSON form, for comparing a value with references in it.
func jsonOf(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// binding returns d's binding of field.
func binding(t *testing.T, env *ir.ResolvedEnvironment, deployable, field string) *ir.Binding {
	t.Helper()
	d := env.Deployable(deployable)
	if d == nil {
		t.Fatalf("no deployable %s", deployable)
	}
	for _, b := range d.Bindings {
		if b.Field == field {
			return b
		}
	}
	t.Fatalf("%s has no binding %s", deployable, field)
	return nil
}

// TestServiceAuthOverProjectedTokens holds the edge's two ends to section
// 9.2's Kubernetes row: the caller's credential reads a token file its
// pod mounts as a projected service account token whose audience is the
// callee's address and whose lifetime is ten minutes; the callee's
// callers field names the cluster's issuer, its keys at the API server,
// fetched with the pod's own token under the cluster's CA, and the caller
// by its service account in sub.
func TestServiceAuthOverProjectedTokens(t *testing.T) {
	env := resolve(t, assemble(t), mesh(), meshServices(), "Staging")
	const address = "http://catalog-api.mesh-staging.svc.cluster.local"

	endpoint := binding(t, env, ordersAPI.Name, "CATALOG_API_SERVICE")
	if got, want := jsonOf(t, endpoint.Value), `{"credential":{"source":"token-file","tokenFile":"/var/run/secrets/superschematic.dev/calls/catalog-api/token"},"url":"`+address+`"}`; got != want {
		t.Errorf("orders-api's endpoint = %s, want %s", got, want)
	}
	pod := node(t, env, ordersAPI.Name+".deployment").Properties["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	volumes := jsonOf(t, pod["volumes"])
	if want := `{"name":"calls-catalog-api","projected":{"sources":[{"serviceAccountToken":{"audience":"` + address + `","expirationSeconds":600,"path":"token"}}]}}`; !strings.Contains(volumes, want) {
		t.Errorf("orders-api's volumes %s lack %s", volumes, want)
	}
	mounts := jsonOf(t, pod["containers"].([]any)[0].(map[string]any)["volumeMounts"])
	if want := `{"mountPath":"/var/run/secrets/superschematic.dev/calls/catalog-api","name":"calls-catalog-api","readOnly":true}`; !strings.Contains(mounts, want) {
		t.Errorf("orders-api's mounts %s lack %s", mounts, want)
	}

	callers := binding(t, env, catalogAPI.Name, "CATALOG_API_CALLERS")
	if got, want := jsonOf(t, callers.Value), `{"issuers":[{"algorithms":["RS256","ES256"],"audience":"`+address+`",`+
		`"callers":[{"deployable":"orders-api","serves":["orders-api"],"subject":"system:serviceaccount:mesh-staging:orders-api"}],`+
		`"issuer":"https://kubernetes.default.svc.cluster.local","jwksBearerTokenFile":"/var/run/secrets/kubernetes.io/serviceaccount/token",`+
		`"jwksCaFile":"/var/run/secrets/kubernetes.io/serviceaccount/ca.crt","jwksUrl":"https://kubernetes.default.svc/openid/v1/jwks","maxLifetimeSeconds":600}]}`; got != want {
		t.Errorf("catalog-api's callers field =\n%s\nwant\n%s", got, want)
	}
	if err := ir.CheckServiceAuth(callers.Value); err != nil {
		t.Errorf("the callers field breaks its contract: %v", err)
	}
	callee := node(t, env, catalogAPI.Name+".deployment").Properties["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	if callee["automountServiceAccountToken"] != true {
		t.Errorf("catalog-api's pods do not mount their own token and the cluster's CA: %v", callee["automountServiceAccountToken"])
	}
	envs := jsonOf(t, callee["containers"].([]any)[0].(map[string]any)["env"])
	for _, want := range []string{
		`{"name":"CATALOG_API_CALLERS_ISSUERS_0_JWKS_BEARER_TOKEN_FILE","value":"/var/run/secrets/kubernetes.io/serviceaccount/token"}`,
		`{"name":"CATALOG_API_CALLERS_ISSUERS_0_JWKS_CA_FILE","value":"/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"}`,
		`{"name":"CATALOG_API_CALLERS_ISSUERS_0_CALLERS_0_SUBJECT","value":"system:serviceaccount:mesh-staging:orders-api"}`,
	} {
		if !strings.Contains(envs, want) {
			t.Errorf("catalog-api's env lacks %s:\n%s", want, envs)
		}
	}

	// On GKE the public key set needs neither the pod's token nor the
	// cluster's CA.
	prod := resolve(t, assemble(t), mesh(), meshServices(), "Production")
	got := jsonOf(t, binding(t, prod, catalogAPI.Name, "CATALOG_API_CALLERS").Value)
	if strings.Contains(got, "jwksCaFile") || strings.Contains(got, "jwksBearerTokenFile") || !strings.Contains(got, `"jwksUrl":"https://container.googleapis.com/v1/projects/acme-prod/locations/us-east1/clusters/mesh/jwks"`) {
		t.Errorf("Production's callers field fetches the public key set with the cluster's files: %s", got)
	}
}

// TestAdmissionFollowsTheEdges: each server's NetworkPolicy admits no
// peer, and each edge adds one that admits its caller's pods to its
// callee's on the container port; the exposed server's admits every peer,
// and only it has a LoadBalancer Service.
func TestAdmissionFollowsTheEdges(t *testing.T) {
	env := resolve(t, assemble(t), mesh(), meshServices(), "Staging")
	if got := jsonOf(t, node(t, env, catalogAPI.Name+".ingress").Properties["spec"]); got != `{"podSelector":{"matchLabels":{"app.kubernetes.io/name":"catalog-api"}},"policyTypes":["Ingress"]}` {
		t.Errorf("catalog-api's own policy = %s, want one that admits no peer", got)
	}
	if got := jsonOf(t, node(t, env, ordersAPI.Name+".calls."+catalogAPI.Name).Properties["spec"]); got != `{"ingress":[{"from":[{"podSelector":{"matchLabels":{"app.kubernetes.io/name":"orders-api"}}}],"ports":[{"port":8080,"protocol":"TCP"}]}],"podSelector":{"matchLabels":{"app.kubernetes.io/name":"catalog-api"}},"policyTypes":["Ingress"]}` {
		t.Errorf("the edge's policy = %s", got)
	}
	if got := jsonOf(t, node(t, env, ordersAPI.Name+".ingress").Properties["spec"].(map[string]any)["ingress"]); got != `[{}]` {
		t.Errorf("the exposed orders-api's policy admits %s, want every peer", got)
	}
	for name, want := range map[string]string{catalogAPI.Name: "ClusterIP", pricingAPI.Name: "ClusterIP", ordersAPI.Name: "LoadBalancer"} {
		if got := node(t, env, name+".service").Properties["spec"].(map[string]any)["type"]; got != want {
			t.Errorf("%s's Service is %v, want %s", name, got, want)
		}
	}
}

// TestPolicyRefusesPublicServicesOfInternalServers: the policy rule finds
// a LoadBalancer Service and a NetworkPolicy that admits every peer on
// behalf of a server that is not exposed.
func TestPolicyRefusesPublicServicesOfInternalServers(t *testing.T) {
	env := resolve(t, assemble(t), mesh(), meshServices(), "Staging")
	node(t, env, catalogAPI.Name+".service").Properties["spec"].(map[string]any)["type"] = "LoadBalancer"
	node(t, env, catalogAPI.Name+".ingress").Properties["spec"].(map[string]any)["ingress"] = []any{map[string]any{}}
	reg := assemble(t)
	target, ok := reg.Target(kubernetes.Target)
	if !ok {
		t.Fatal("no kubernetes target")
	}
	var found []string
	for _, rule := range target.Policies {
		found = append(found, rule.Check(env)...)
	}
	if len(found) != 2 || !strings.Contains(found[0]+found[1], "catalog-api.service of catalog-api is of type LoadBalancer") || !strings.Contains(found[0]+found[1], "catalog-api.ingress of catalog-api admits every peer") {
		t.Errorf("findings = %q, want the Service and the policy of catalog-api", found)
	}
}

// TestRefusals: a kind the target does not place yet, and an exposed
// server under a domain, are refused with a reason; a value the schema
// refuses is refused.
func TestRefusals(t *testing.T) {
	reg := assemble(t)
	for _, tc := range []struct {
		name     string
		edit     func(*ir.Stack)
		services []stack.Service
		want     string
	}{
		{"a database", nil, stacktest.AcmeShop(), "places servers, apps, jobs, workers and derivers only so far"},
		{"a domain", func(s *ir.Stack) { s.Environments[0].Domain = "mesh.acme.dev" }, meshServices(), "is exposed under the domain mesh.acme.dev"},
		{"no issuer", func(s *ir.Stack) { delete(s.Environments[0].Values, "serviceAccountIssuer") }, meshServices(), "serviceAccountIssuer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := mesh()
			if tc.services != nil && tc.edit == nil {
				s.Deploy = []ir.ServiceRef{stacktest.ShopAPI, stacktest.ShopOrders}
				s.Expose = nil
				s.Environments[2].Settings = nil
			}
			if tc.edit != nil {
				tc.edit(s)
			}
			_, err := stack.Resolve(reg, stack.Input{Stack: s, Services: tc.services, Environment: "Staging"})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Resolve = %v, want an error containing %q", err, tc.want)
			}
		})
	}
}

// TestThePinIsTheProviderVersion: the embedded pin is at ProviderVersion,
// and each type the target emits is pinned.
func TestThePinIsTheProviderVersion(t *testing.T) {
	pin, err := schemas.ReadPin()
	if err != nil {
		t.Fatal(err)
	}
	if pin.Version != kubernetes.ProviderVersion || !pin.Native {
		t.Errorf("pin = %s native %v, want %s native", pin.Version, pin.Native, kubernetes.ProviderVersion)
	}
	for _, token := range []string{kubernetes.TypeDeployment, kubernetes.TypeCronJob, kubernetes.TypeService, kubernetes.TypeServiceAccount, kubernetes.TypeSecret, kubernetes.TypeNetworkPolicy} {
		if _, err := schemas.Load(token); err != nil {
			t.Errorf("%s: %v", token, err)
		}
	}
}
