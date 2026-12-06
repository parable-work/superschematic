package gcp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/parable-work/superschematic/generator"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
	"github.com/parable-work/superschematic/stack/stacktest"

	"github.com/parable-work/superschematic/extensions/gcp"
)

// originShop is siteShop with shop-web serving shop-api on its origin
// (D91), and shop-api in no expose of the stack's.
func originShop(fallback string) (*ir.Stack, []stack.Service) {
	s, services := siteShop(fallback)
	s.Expose = nil
	s.Origins = []*ir.Origin{{Site: stacktest.ShopWeb, APIs: []ir.ServiceRef{stacktest.ShopAPI}}}
	return s, services
}

// TestOriginOnGCP reads shop-web serving shop-api on its origin in Staging
// (D91): the site's load balancer gains a serverless network endpoint
// group of shop-api's Cloud Run service and a backend service over it
// without Cloud CDN, in the site's rollout step after shop-api's; the URL
// map sends /api/shop-api, and every path under it, there with the path
// taken off and X-Forwarded-Prefix set, ahead of the files' rule, and the
// fallback sits on the files' rules alone. shop-api, exposed by no one but
// the origin, takes load balancers' traffic with its invoker check off and
// has no load balancer, certificate or record of its own, so the
// environment holds one certificate, the site's host's. The site's config
// names shop-api on the site's origin, and shop-api answers no CORS.
func TestOriginOnGCP(t *testing.T) {
	s, services := originShop("index.html")
	env := resolve(t, assemble(t), s, services, "Staging")
	group := node(t, env, "shop-web.api.shop-api.endpoint-group")
	wantJSON(t, "the endpoint group", group.Properties,
		`{"cloudRun":{"service":{"$output":{"resource":"shop-api.service","name":"name"}}},"name":"shop-web-shop-api-neg","networkEndpointType":"SERVERLESS","project":"acme-staging","region":"us-east1"}`)
	backend := node(t, env, "shop-web.api.shop-api.backend")
	wantJSON(t, "the API's backend", backend.Properties,
		`{"backends":[{"group":{"$output":{"resource":"shop-web.api.shop-api.endpoint-group","name":"id"}}}],"enableCdn":false,"loadBalancingScheme":"EXTERNAL_MANAGED","name":"shop-web-shop-api-api","project":"acme-staging"}`)
	matcher := node(t, env, "shop-web.url-map").Properties["pathMatchers"].([]any)[0].(map[string]any)
	if _, ok := matcher["defaultCustomErrorResponsePolicy"]; ok {
		t.Errorf("the path matcher serves the fallback for an API's 404 too: %s", mustJSON(t, matcher))
	}
	notFound := `{"errorResponseRules":[{"matchResponseCodes":["404"],"overrideResponseCode":200,"path":"/{site-digest}/index.html"}],"errorService":{"$output":{"resource":"shop-web.backend","name":"id"}}}`
	api := func(priority int, match string) string {
		return fmt.Sprintf(`{"headerAction":{"requestHeadersToAdds":[{"headerName":"X-Forwarded-Prefix","headerValue":"/api/shop-api","replace":true}]},"matchRules":[%s],"priority":%d,"routeAction":{"urlRewrite":{"pathPrefixRewrite":"/"}},"service":{"$output":{"resource":"shop-web.api.shop-api.backend","name":"id"}}}`, match, priority)
	}
	files := `{"$output":{"resource":"shop-web.backend","name":"id"}}`
	wantJSON(t, "the route rules", matcher["routeRules"], "["+strings.Join([]string{
		`{"customErrorResponsePolicy":` + notFound + `,"matchRules":[{"fullPathMatch":"/"}],"priority":1,"routeAction":{"urlRewrite":{"pathPrefixRewrite":"/{site-digest}/index.html"}},"service":` + files + `}`,
		`{"matchRules":[{"fullPathMatch":"/__superschematic/none"}],"priority":2,"service":{"$output":{"resource":"shop-web.anchor","name":"id"}}}`,
		api(3, `{"fullPathMatch":"/api/shop-api"}`),
		api(4, `{"prefixMatch":"/api/shop-api/"}`),
		`{"customErrorResponsePolicy":` + notFound + `,"matchRules":[{"prefixMatch":"/"}],"priority":5,"routeAction":{"urlRewrite":{"pathPrefixRewrite":"/{site-digest}/"}},"service":` + files + `}`,
	}, ",")+"]")

	service := node(t, env, "shop-api.service").Properties
	if service["ingress"] != "INGRESS_TRAFFIC_INTERNAL_LOAD_BALANCER" || service["invokerIamDisabled"] != true {
		t.Errorf("shop-api's service takes %v with invokerIamDisabled %v; want load balancers' traffic with the check off", service["ingress"], service["invokerIamDisabled"])
	}
	if d := env.Deployable("shop-api"); d.Exposed || d.PublicAddress != nil || !slices.Equal(d.Origins, []string{"shop-web"}) {
		t.Errorf("shop-api: exposed %v at %v, origins %v", d.Exposed, d.PublicAddress, d.Origins)
	}
	for _, id := range ownedBy(env, "shop-api") {
		if strings.HasPrefix(id, "shop-api.address") || strings.HasPrefix(id, "shop-api.certificate") {
			t.Errorf("shop-api has a load balancer of its own: %s", id)
		}
	}
	var certificates []string
	for _, res := range env.Resources.Resources {
		if res.Type == gcp.TypeCertificate {
			certificates = append(certificates, mustJSON(t, res.Properties["managed"].(map[string]any)["domains"]))
		}
	}
	if !slices.Equal(certificates, []string{`["shop-web.staging.acme.dev"]`}) {
		t.Errorf("certificates = %v, want the site's host's alone", certificates)
	}
	for _, rec := range env.DNS.Records {
		if rec.Deployable != "shop-web" {
			t.Errorf("a record of %s: %s", rec.Deployable, mustJSON(t, rec.Name))
		}
	}
	wantJSON(t, "shop-web's binding", binding(t, env, "shop-web", "shop-api").Value, `{"url":"https://shop-web.staging.acme.dev/api/shop-api"}`)
	for _, b := range env.Deployable("shop-api").Bindings {
		if b.CORSOf != "" {
			t.Errorf("shop-api has the CORS field %s", b.Field)
		}
	}
	for _, step := range env.DeployOrder {
		if slices.Contains(step.Resources, "shop-web.api.shop-api.endpoint-group") && !slices.Contains(step.Deployables, "shop-web") {
			t.Errorf("the endpoint group applies in step %s %d, without shop-web", step.Step, step.Wave)
		}
	}
}

// TestOriginGolden resolves OriginShop, the shop with shop-web serving
// shop-api on its origin (D91), in Staging and in Preview, whose members
// name the endpoint group, the backend and the services under their
// parameter, and checks each environment.json, its graph and its deploy
// order, against its golden file. Resolution validated every node against
// the pinned schema of its type on the way.
func TestOriginGolden(t *testing.T) {
	reg := assemble(t)
	s, services := originShop("index.html")
	s.Name = "OriginShop"
	for _, env := range []string{"Staging", "Preview"} {
		t.Run(env, func(t *testing.T) {
			checkGolden(t, reg, s, services, env)
		})
	}
}

// TestOriginWithoutDomainOnGCP: with no domain, the site's origin is its
// load balancer's address over HTTP, where shop-api's path is, and shop-api
// still takes load balancers' traffic alone, its run.app URL not public.
func TestOriginWithoutDomainOnGCP(t *testing.T) {
	s, services := originShop("")
	for _, env := range s.Environments {
		env.Domain, env.DNS = "", nil
	}
	env := resolve(t, assemble(t), s, services, "Staging")
	wantJSON(t, "shop-web's binding", binding(t, env, "shop-web", "shop-api").Value,
		`{"url":{"$concat":["http://",{"$output":{"resource":"shop-web.address","name":"address"}},"/api/shop-api"]}}`)
	if ingress := node(t, env, "shop-api.service").Properties["ingress"]; ingress != "INGRESS_TRAFFIC_INTERNAL_LOAD_BALANCER" {
		t.Errorf("shop-api's service takes %v", ingress)
	}
	matcher := node(t, env, "shop-web.url-map").Properties["pathMatchers"].([]any)[0].(map[string]any)
	if rules := matcher["routeRules"].([]any); len(rules) != 4 {
		t.Errorf("route rules without a fallback = %s, want /, the API's two and the files'", mustJSON(t, rules))
	}
}

// otherRun registers other.run, a server platform of another provider
// with a public address, and its edges to Cloud SQL and Cloud Storage.
type otherRun struct {
	publicAddress func(registry.PlatformContext) any
}

func (otherRun) Name() string { return "other" }

func (o otherRun) Register(r *registry.Registry) error {
	pub := o.publicAddress
	if pub == nil {
		pub = func(ctx registry.PlatformContext) any { return "https://" + ctx.Deployable.Name + ".other.test" }
	}
	if err := r.RegisterPlatform(registry.PlatformSpec{
		Name: "other.run", Provider: "other", Kind: ir.DeployableServer, Languages: []string{registry.APILanguageGo},
		NameOf: func(ctx registry.PlatformContext) any {
			if len(ctx.Environment.Parameters) == 0 {
				return ctx.Deployable.Name
			}
			parts := ir.Concat{ctx.Deployable.Name}
			for _, p := range ctx.Environment.Parameters {
				parts = append(parts, "-"+p, ir.Parameter(p))
			}
			return parts
		},
		AddressOf:       pub,
		PublicAddressOf: pub,
		Lower:           func(registry.PlatformContext) (registry.Lowered, error) { return registry.Lowered{}, nil },
	}); err != nil {
		return err
	}
	return r.RegisterConnector(registry.ConnectorSpec{
		Name: "other.sql", Edge: ir.EdgeSQL, From: "other.run", To: gcp.CloudSQL,
		Connect: func(registry.ConnectorContext) (registry.Connected, error) {
			return registry.Connected{Value: ir.DatabaseConnection{URL: "postgres://shop-db"}}, nil
		},
	})
}

// resolveOriginOnOtherProvider resolves originShop with shop-api placed on
// other.run (using pub for its PublicAddressOf) in environment envName.
func resolveOriginOnOtherProvider(t *testing.T, pub func(registry.PlatformContext) any, envName string, edit func(*ir.Stack, []stack.Service) []stack.Service) (*ir.ResolvedEnvironment, error) {
	t.Helper()
	reg, err := generator.Assemble(registry.DefaultNaming(), gcp.Extension{}, pulumiStub{}, otherRun{publicAddress: pub})
	if err != nil {
		t.Fatal(err)
	}
	s, services := originShop("index.html")
	s.Expose = []ir.DeployableRef{stacktest.Of(stacktest.ShopAPI)}
	drop := func(e *ir.DeployableSettings) bool {
		return e.Of.Service != nil && (*e.Of.Service == stacktest.ShopMedia || *e.Of.Service == stacktest.ShopAPI)
	}
	for _, env := range s.Environments {
		env.Settings = append(slices.DeleteFunc(env.Settings, drop), &ir.DeployableSettings{Of: stacktest.Of(stacktest.ShopAPI), Platform: "other.run"})
	}
	services = stacktest.WithoutBuckets(services)
	if edit != nil {
		services = edit(s, services)
	}
	return stack.Resolve(reg, stack.Input{Stack: s, Services: services, Environment: envName})
}

// TestOriginAPIOnAnotherProviderOnGCP verifies that an API of a GCP site's
// origin whose server runs on another provider lowers to a global internet
// network endpoint group (INTERNET_FQDN_PORT), a global network endpoint
// with the upstream's FQDN and port, a backend service over it with the
// upstream's protocol and no CDN, and URL map rules that rewrite Host to
// the upstream FQDN while stripping the API prefix and setting
// X-Forwarded-Prefix (D91).
func TestOriginAPIOnAnotherProviderOnGCP(t *testing.T) {
	env, err := resolveOriginOnOtherProvider(t, nil, "Staging", nil)
	if err != nil {
		t.Fatalf("resolution: %v", err)
	}
	var gcpResources []*ir.Resource
	for _, res := range env.Resources.Resources {
		if strings.HasPrefix(res.Type, "gcp:") {
			gcpResources = append(gcpResources, res)
		}
	}
	checkNoDeprecated(t, "", []*ir.ResolvedEnvironment{{
		Environment: env.Environment,
		Resources:   &ir.ResourceGraph{Resources: gcpResources},
	}})

	group := node(t, env, "shop-web.api.shop-api.endpoint-group")
	if group.Type != gcp.TypeGlobalEndpointGroup || group.Phase != ir.PhaseRollout {
		t.Fatalf("endpoint-group type=%s phase=%s, want %s rollout", group.Type, group.Phase, gcp.TypeGlobalEndpointGroup)
	}
	wantJSON(t, "the global endpoint group", group.Properties,
		`{"defaultPort":443,"name":"shop-web-shop-api-neg","networkEndpointType":"INTERNET_FQDN_PORT","project":"acme-staging"}`)

	endpoint := node(t, env, "shop-web.api.shop-api.endpoint")
	if endpoint.Type != gcp.TypeGlobalEndpoint || endpoint.Phase != ir.PhaseRollout {
		t.Fatalf("endpoint type=%s phase=%s, want %s rollout", endpoint.Type, endpoint.Phase, gcp.TypeGlobalEndpoint)
	}
	wantJSON(t, "the global endpoint", endpoint.Properties,
		`{"fqdn":"shop-api.other.test","globalNetworkEndpointGroup":{"$output":{"resource":"shop-web.api.shop-api.endpoint-group","name":"name"}},"port":443,"project":"acme-staging"}`)

	backend := node(t, env, "shop-web.api.shop-api.backend")
	if backend.Type != gcp.TypeBackendService || backend.Phase != ir.PhaseRollout {
		t.Fatalf("backend type=%s phase=%s, want %s rollout", backend.Type, backend.Phase, gcp.TypeBackendService)
	}
	if !slices.Equal(backend.DependsOn, []string{"shop-web.api.shop-api.endpoint", "shop-web.api.shop-api.endpoint-group"}) {
		t.Errorf("backend DependsOn = %v, want endpoint and endpoint-group", backend.DependsOn)
	}
	wantJSON(t, "the API's backend", backend.Properties,
		`{"backends":[{"group":{"$output":{"resource":"shop-web.api.shop-api.endpoint-group","name":"id"}}}],"enableCdn":false,"loadBalancingScheme":"EXTERNAL_MANAGED","name":"shop-web-shop-api-api","project":"acme-staging","protocol":"HTTPS"}`)

	matcher := node(t, env, "shop-web.url-map").Properties["pathMatchers"].([]any)[0].(map[string]any)
	notFound := `{"errorResponseRules":[{"matchResponseCodes":["404"],"overrideResponseCode":200,"path":"/{site-digest}/index.html"}],"errorService":{"$output":{"resource":"shop-web.backend","name":"id"}}}`
	apiRule := func(priority int, match string) string {
		return fmt.Sprintf(`{"headerAction":{"requestHeadersToAdds":[{"headerName":"X-Forwarded-Prefix","headerValue":"/api/shop-api","replace":true}]},"matchRules":[%s],"priority":%d,"routeAction":{"urlRewrite":{"hostRewrite":"shop-api.other.test","pathPrefixRewrite":"/"}},"service":{"$output":{"resource":"shop-web.api.shop-api.backend","name":"id"}}}`, match, priority)
	}
	files := `{"$output":{"resource":"shop-web.backend","name":"id"}}`
	wantJSON(t, "the route rules", matcher["routeRules"], "["+strings.Join([]string{
		`{"customErrorResponsePolicy":` + notFound + `,"matchRules":[{"fullPathMatch":"/"}],"priority":1,"routeAction":{"urlRewrite":{"pathPrefixRewrite":"/{site-digest}/index.html"}},"service":` + files + `}`,
		`{"matchRules":[{"fullPathMatch":"/__superschematic/none"}],"priority":2,"service":{"$output":{"resource":"shop-web.anchor","name":"id"}}}`,
		apiRule(3, `{"fullPathMatch":"/api/shop-api"}`),
		apiRule(4, `{"prefixMatch":"/api/shop-api/"}`),
		`{"customErrorResponsePolicy":` + notFound + `,"matchRules":[{"prefixMatch":"/"}],"priority":5,"routeAction":{"urlRewrite":{"pathPrefixRewrite":"/{site-digest}/"}},"service":` + files + `}`,
	}, ",")+"]")

	wantJSON(t, "shop-web's binding", binding(t, env, "shop-web", "shop-api").Value,
		`{"upstream":"https://shop-api.other.test","url":"https://shop-web.staging.acme.dev/api/shop-api"}`)
	for _, b := range env.Deployable("shop-api").Bindings {
		if b.CORSOf != "" {
			t.Errorf("shop-api has the CORS field %s", b.Field)
		}
	}
	for _, id := range []string{"shop-web.api.shop-api.endpoint-group", "shop-web.api.shop-api.endpoint", "shop-web.api.shop-api.backend"} {
		found := false
		for _, step := range env.DeployOrder {
			if slices.Contains(step.Resources, id) {
				found = true
				if !slices.Contains(step.Deployables, "shop-web") {
					t.Errorf("%s applies in step %s %d, without shop-web", id, step.Step, step.Wave)
				}
			}
		}
		if !found {
			t.Errorf("%s missing from DeployOrder", id)
		}
	}

	// Verify urlMapLoadBalancer rewrites Host to the upstream FQDN while
	// stripping /api/shop-api and setting X-Forwarded-Prefix.
	var seen *http.Request
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Clone(r.Context())
		w.WriteHeader(http.StatusOK)
	})
	lb := &urlMapLoadBalancer{
		t:       t,
		urlMap:  node(t, env, "shop-web.url-map"),
		objects: func(string) ([]byte, bool) { return []byte("site"), true },
		apis:    map[string]http.Handler{"shop-web.api.shop-api.backend": upstream},
	}
	rec := httptest.NewRecorder()
	lb.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "https://shop-web.staging.acme.dev/api/shop-api/products?inStock=true", nil))
	if rec.Code != http.StatusOK || seen == nil {
		t.Fatalf("forwarded request: status=%d seen=%v", rec.Code, seen)
	}
	if seen.Host != "shop-api.other.test" || seen.URL.Path != "/products" || seen.URL.RawQuery != "inStock=true" || seen.Header.Get("X-Forwarded-Prefix") != "/api/shop-api" {
		t.Fatalf("upstream saw host=%q path=%q query=%q prefix=%q", seen.Host, seen.URL.Path, seen.URL.RawQuery, seen.Header.Get("X-Forwarded-Prefix"))
	}

	t.Run("protocols and explicit ports", func(t *testing.T) {
		for _, tc := range []struct {
			raw      string
			fqdn     string
			port     int
			protocol string
		}{
			{"http://shop-api.other.test", "shop-api.other.test", 80, "HTTP"},
			{"http://shop-api.other.test:8080", "shop-api.other.test", 8080, "HTTP"},
			{"https://Shop-API.Other.Test:8443/", "shop-api.other.test", 8443, "HTTPS"},
		} {
			t.Run(tc.raw, func(t *testing.T) {
				env, err := resolveOriginOnOtherProvider(t, func(registry.PlatformContext) any { return tc.raw }, "Staging", nil)
				if err != nil {
					t.Fatalf("resolution for %s: %v", tc.raw, err)
				}
				group := node(t, env, "shop-web.api.shop-api.endpoint-group").Properties
				endpoint := node(t, env, "shop-web.api.shop-api.endpoint").Properties
				backend := node(t, env, "shop-web.api.shop-api.backend").Properties
				if int(number(group["defaultPort"])) != tc.port || int(number(endpoint["port"])) != tc.port || endpoint["fqdn"] != tc.fqdn || backend["protocol"] != tc.protocol {
					t.Fatalf("got defaultPort=%v port=%v fqdn=%v protocol=%v, want %d %d %q %q",
						group["defaultPort"], endpoint["port"], endpoint["fqdn"], backend["protocol"], tc.port, tc.port, tc.fqdn, tc.protocol)
				}
				rules := node(t, env, "shop-web.url-map").Properties["pathMatchers"].([]any)[0].(map[string]any)["routeRules"].([]any)
				urlRewrite := rules[2].(map[string]any)["routeAction"].(map[string]any)["urlRewrite"].(map[string]any)
				if urlRewrite["hostRewrite"] != tc.fqdn || urlRewrite["pathPrefixRewrite"] != "/" {
					t.Fatalf("urlRewrite = %v, want hostRewrite=%q pathPrefixRewrite=/", urlRewrite, tc.fqdn)
				}
			})
		}
	})

	t.Run("parameterized preview environment", func(t *testing.T) {
		pub := func(ctx registry.PlatformContext) any {
			if len(ctx.Environment.Parameters) == 0 {
				return "https://" + ctx.Deployable.Name + ".other.test"
			}
			return ir.Concat{"https://", ctx.Deployable.Name, "-pr", ir.Parameter("pr"), ".other.test"}
		}
		env, err := resolveOriginOnOtherProvider(t, pub, "Preview", nil)
		if err != nil {
			t.Fatalf("Preview resolution: %v", err)
		}
		wantJSON(t, "preview endpoint", node(t, env, "shop-web.api.shop-api.endpoint").Properties,
			`{"fqdn":{"$concat":["shop-api-pr",{"$parameter":"pr"},".other.test"]},"globalNetworkEndpointGroup":{"$output":{"resource":"shop-web.api.shop-api.endpoint-group","name":"name"}},"port":443,"project":"acme-staging"}`)
		rules := node(t, env, "shop-web.url-map").Properties["pathMatchers"].([]any)[0].(map[string]any)["routeRules"].([]any)
		wantJSON(t, "preview hostRewrite", rules[2].(map[string]any)["routeAction"].(map[string]any)["urlRewrite"],
			`{"hostRewrite":{"$concat":["shop-api-pr",{"$parameter":"pr"},".other.test"]},"pathPrefixRewrite":"/"}`)
	})

	t.Run("oauth well-known rules rewrite host without pathPrefixRewrite", func(t *testing.T) {
		env, err := resolveOriginOnOtherProvider(t, nil, "Staging", func(_ *ir.Stack, services []stack.Service) []stack.Service {
			for i := range services {
				if services[i].Name == "shop-api" {
					services[i].Identity = true
					services[i].OAuth = true
				}
			}
			return services
		})
		if err != nil {
			t.Fatalf("OAuth resolution: %v", err)
		}
		rules := node(t, env, "shop-web.url-map").Properties["pathMatchers"].([]any)[0].(map[string]any)["routeRules"].([]any)
		// Rules 4..9 are the 3 path-suffixed and 3 bare /.well-known rules.
		for _, idx := range []int{4, 5, 6, 7, 8, 9} {
			rule := rules[idx].(map[string]any)
			wantJSON(t, fmt.Sprintf("well-known rule %d routeAction", idx), rule["routeAction"],
				`{"urlRewrite":{"hostRewrite":"shop-api.other.test"}}`)
		}
	})

	t.Run("long api name shortens neg and backend without adding description to endpoint", func(t *testing.T) {
		longAPI := "very-long-external-partner-payments-settlement-gateway-api-name"
		env, err := resolveOriginOnOtherProvider(t, nil, "Staging", func(s *ir.Stack, services []stack.Service) []stack.Service {
			ref := ir.ServiceRef{Name: longAPI, Kind: ir.SchemaKindAPI}
			s.Deploy = []ir.ServiceRef{ref, stacktest.ShopWeb}
			s.Deployables = nil
			s.Expose = []ir.DeployableRef{{Service: &ref}}
			s.Origins = []*ir.Origin{{Site: stacktest.ShopWeb, APIs: []ir.ServiceRef{ref}}}
			for _, env := range s.Environments {
				env.Settings = []*ir.DeployableSettings{{Of: ir.DeployableRef{Service: &ref}, Platform: "other.run"}}
			}
			var kept []stack.Service
			for _, svc := range services {
				switch svc.Name {
				case stacktest.ShopAPI.Name:
					svc.Name = longAPI
					svc.AuthDB = nil
					svc.Dependencies = nil
					svc.MemoryStores = nil
					kept = append(kept, svc)
				case stacktest.ShopWeb.Name:
					svc.Calls = []ir.ServiceRef{ref}
					kept = append(kept, svc)
				}
			}
			return kept
		})
		if err != nil {
			t.Fatalf("long name resolution: %v", err)
		}
		group := node(t, env, "shop-web.api."+longAPI+".endpoint-group").Properties
		endpoint := node(t, env, "shop-web.api."+longAPI+".endpoint").Properties
		backend := node(t, env, "shop-web.api."+longAPI+".backend").Properties
		if name := group["name"].(string); len(name) > 63 || !strings.HasSuffix(name, "-neg") {
			t.Errorf("shortened NEG name = %q (len %d), want <=63 ending in -neg", name, len(name))
		}
		if name := backend["name"].(string); len(name) > 63 || !strings.HasSuffix(name, "-api") {
			t.Errorf("shortened backend name = %q (len %d), want <=63 ending in -api", name, len(name))
		}
		if group["description"] == nil || backend["description"] == nil {
			t.Errorf("expected description on shortened group and backend")
		}
		if _, hasDesc := endpoint["description"]; hasDesc {
			t.Errorf("GlobalNetworkEndpoint must not set description: %v", endpoint)
		}
	})
}

// TestOriginRefusesInvalidUpstreamOnGCP checks that a GCP site's internet
// NEG refuses dynamic output upstreams and URLs that GlobalNetworkEndpoint
// (INTERNET_FQDN_PORT) cannot represent statically.
func TestOriginRefusesInvalidUpstreamOnGCP(t *testing.T) {
	cases := []struct {
		name     string
		upstream func(registry.PlatformContext) any
		wantSub  string
	}{
		{
			name:     "dynamic output",
			upstream: func(registry.PlatformContext) any { return ir.Output{Resource: "shop-api.service", Name: "url"} },
			wantSub:  "dynamic resource output",
		},
		{
			name: "concat with dynamic output",
			upstream: func(registry.PlatformContext) any {
				return ir.Concat{"https://", ir.Output{Resource: "shop-api.service", Name: "host"}}
			},
			wantSub: "dynamic resource output",
		},
		{
			name:     "unsupported scheme ftp",
			upstream: func(registry.PlatformContext) any { return "ftp://shop-api.other.test" },
			wantSub:  "unsupported scheme",
		},
		{
			name:     "unsupported scheme ws",
			upstream: func(registry.PlatformContext) any { return "ws://shop-api.other.test" },
			wantSub:  "unsupported scheme",
		},
		{
			name:     "missing scheme",
			upstream: func(registry.PlatformContext) any { return "shop-api.other.test" },
			wantSub:  "unsupported scheme",
		},
		{
			name:     "missing host",
			upstream: func(registry.PlatformContext) any { return "https://" },
			wantSub:  "has no host",
		},
		{
			name:     "missing host with port",
			upstream: func(registry.PlatformContext) any { return "https://:443" },
			wantSub:  "has no host",
		},
		{
			name:     "ipv4 literal",
			upstream: func(registry.PlatformContext) any { return "https://203.0.113.10" },
			wantSub:  "IP address",
		},
		{
			name:     "ipv4 literal with port",
			upstream: func(registry.PlatformContext) any { return "http://127.0.0.1:8080" },
			wantSub:  "IP address",
		},
		{
			name:     "ipv6 literal",
			upstream: func(registry.PlatformContext) any { return "https://[2001:db8::1]" },
			wantSub:  "IP address",
		},
		{
			name:     "single-label host",
			upstream: func(registry.PlatformContext) any { return "https://localhost" },
			wantSub:  "not a valid FQDN",
		},
		{
			name:     "non-root path",
			upstream: func(registry.PlatformContext) any { return "https://shop-api.other.test/v1" },
			wantSub:  "non-root path",
		},
		{
			name:     "double slash path",
			upstream: func(registry.PlatformContext) any { return "https://shop-api.other.test//" },
			wantSub:  "non-root path",
		},
		{
			name:     "query string",
			upstream: func(registry.PlatformContext) any { return "https://shop-api.other.test?foo=bar" },
			wantSub:  "query string",
		},
		{
			name:     "empty query marker",
			upstream: func(registry.PlatformContext) any { return "https://shop-api.other.test?" },
			wantSub:  "query string",
		},
		{
			name:     "fragment",
			upstream: func(registry.PlatformContext) any { return "https://shop-api.other.test#frag" },
			wantSub:  "fragment",
		},
		{
			name:     "empty fragment marker",
			upstream: func(registry.PlatformContext) any { return "https://shop-api.other.test#" },
			wantSub:  "fragment",
		},
		{
			name:     "userinfo",
			upstream: func(registry.PlatformContext) any { return "https://user:pass@shop-api.other.test" },
			wantSub:  "userinfo",
		},
		{
			name:     "port zero",
			upstream: func(registry.PlatformContext) any { return "https://shop-api.other.test:0" },
			wantSub:  "invalid port",
		},
		{
			name:     "port out of range",
			upstream: func(registry.PlatformContext) any { return "https://shop-api.other.test:70000" },
			wantSub:  "invalid port",
		},
		{
			name:     "empty port",
			upstream: func(registry.PlatformContext) any { return "https://shop-api.other.test:" },
			wantSub:  "empty port",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := resolveOriginOnOtherProvider(t, tc.upstream, "Staging", nil)
			if err == nil || !strings.Contains(err.Error(), "unrealizable") || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("resolution = %v, want unrealizable containing %q", err, tc.wantSub)
			}
		})
	}
}

// TestDeployOriginOnGCP deploys Staging with shop-web serving shop-api on
// its origin: the config the deploy writes names shop-api on the site's
// own origin, and the rendered URL map, pinned to the build, is what a
// browser meets. A load balancer that follows the URL map as Google's URL
// map reference documents it (matchRules by priority, pathPrefixRewrite
// on the matched part, headerAction, the custom error response of the
// rule or else the path matcher, the browser's Host passed on and
// X-Forwarded-Proto set), in front of the bucket's objects and a stand-in
// for shop-api that runs the identity runtime's cross-origin check, the
// standard library's CrossOriginProtection with no trusted origin, serves
// the config, the page and the fallback; a cookie login with
// Sec-Fetch-Site, and one with Origin alone, reach shop-api at /auth/login
// with the site's Host and X-Forwarded-Prefix; a login from another origin
// is refused; a call with the session cookie, host-only, keeps its query;
// and shop-api's 404 reaches the page as it answered it.
func TestDeployOriginOnGCP(t *testing.T) {
	f := newDeployFixture(t, true)
	s, services := originShop("index.html")
	env := resolve(t, f.reg, s, services, "Staging")
	ctx := context.Background()
	if _, err := f.cloud.EnsureSecret(ctx, "acme-staging", "Shop-PaymentsSecrets-STRIPE_KEY"); err != nil {
		t.Fatal(err)
	}
	if err := f.cloud.AddSecretVersion(ctx, "acme-staging", "Shop-PaymentsSecrets-STRIPE_KEY", []byte("sk")); err != nil {
		t.Fatal(err)
	}
	target, _ := f.reg.Target(gcp.Target)
	if err := target.Sites.Publish(ctx, registry.SitePublishRequest{Run: registry.Run{Environment: env}, Site: "shop-web", Digest: siteDigest, Dir: writeSite(t)}); err != nil {
		t.Fatal(err)
	}
	if _, err := stack.Deploy(ctx, stack.DeployOptions{
		Options: stack.Options{Registry: f.reg, Run: registry.Run{Environment: env}, Dir: t.TempDir()},
		Images:  shopImages("acme-staging", 1),
		Sites:   map[string]string{"shop-web": siteDigest},
		Planner: shopPlanner,
	}); err != nil {
		t.Fatal(err)
	}
	const host = "shop-web.staging.acme.dev"
	api := &identityStandIn{}
	objects := func(path string) ([]byte, bool) {
		data, ok := f.cloud.objects["acme-staging-shop-web"+path]
		return data, ok
	}
	lb := &urlMapLoadBalancer{
		t:       t,
		urlMap:  f.prov.Rendered().Resources.Resource("shop-web.url-map"),
		objects: objects,
		apis:    map[string]http.Handler{"shop-web.api.shop-api.backend": api},
	}
	server := httptest.NewServer(lb)
	t.Cleanup(server.Close)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	browser := &http.Client{Jar: jar, Transport: &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}}}
	call := func(method, path string, headers map[string]string) (int, http.Header, string) {
		t.Helper()
		req, err := http.NewRequest(method, "http://"+host+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		for name, value := range headers {
			req.Header.Set(name, value)
		}
		resp, err := browser.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header, string(body)
	}

	status, _, body := call(http.MethodGet, ir.SiteConfigPath, nil)
	var config struct {
		APIs map[string]struct{ URL string } `json:"apis"`
	}
	if err := json.Unmarshal([]byte(body), &config); status != http.StatusOK || err != nil || config.APIs["shop-api"].URL != "https://"+host+"/api/shop-api" {
		t.Fatalf("the config: %d %s", status, body)
	}
	if status, _, body := call(http.MethodGet, "/", nil); status != http.StatusOK || !strings.Contains(body, "<!doctype html>") {
		t.Fatalf("the page: %d %q", status, body)
	}
	if status, _, body := call(http.MethodGet, "/orders/42", nil); status != http.StatusOK || !strings.Contains(body, "<!doctype html>") {
		t.Fatalf("a route of the page, the fallback: %d %q", status, body)
	}
	for _, headers := range []map[string]string{
		{"Origin": "https://" + host, "Sec-Fetch-Site": "same-origin"},
		{"Origin": "https://" + host},
	} {
		status, header, body := call(http.MethodPost, "/api/shop-api/auth/login", headers)
		if status != http.StatusNoContent {
			t.Fatalf("a cookie login with %v: %d %s", headers, status, body)
		}
		if cookie := header.Get("Set-Cookie"); cookie == "" || strings.Contains(strings.ToLower(cookie), "domain=") {
			t.Fatalf("the session cookie = %q, want one with no domain", cookie)
		}
		seen := api.last()
		if seen.URL.Path != "/auth/login" || seen.Host != host || seen.Header.Get("X-Forwarded-Prefix") != "/api/shop-api" || seen.Header.Get("X-Forwarded-Proto") != "https" {
			t.Fatalf("shop-api saw %s with Host %q, X-Forwarded-Prefix %q and X-Forwarded-Proto %q", seen.URL.Path, seen.Host, seen.Header.Get("X-Forwarded-Prefix"), seen.Header.Get("X-Forwarded-Proto"))
		}
	}
	if status, _, _ := call(http.MethodPost, "/api/shop-api/auth/login", map[string]string{"Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site"}); status != http.StatusForbidden {
		t.Fatalf("a login from another origin: %d, want 403", status)
	}
	if status, _, body := call(http.MethodGet, "/api/shop-api/me?view=full", nil); status != http.StatusOK || body != `{"name":"Ada"}` || api.last().URL.RawQuery != "view=full" {
		t.Fatalf("a call with the session cookie: %d %q, query %q", status, body, api.last().URL.RawQuery)
	}
	if status, _, body := call(http.MethodGet, "/api/shop-api/orders/9", nil); status != http.StatusNotFound || !strings.Contains(body, `"not_found"`) {
		t.Fatalf("shop-api's 404: %d %q, want the API's own answer", status, body)
	}
	if status, _, _ := call(http.MethodGet, "/api/shop-api", nil); status != http.StatusNotFound || api.last().URL.Path != "/" {
		t.Fatalf("the API's own path: %d, shop-api saw %s, want /", status, api.last().URL.Path)
	}
}

// TestOriginOAuthWellKnownOnGCP checks that an origin API with OAuth enabled
// (#695) gains URL map routeRules without urlRewrite for path-suffixed and bare
// /.well-known OAuth/OIDC discovery paths, keeping the well-known path intact
// and setting X-Forwarded-Prefix to the API's path, while a non-OAuth sibling
// API on the same origin gets no well-known rules.
func TestOriginOAuthWellKnownOnGCP(t *testing.T) {
	s, services := originShop("index.html")
	for i := range services {
		if services[i].Name == "shop-api" {
			services[i].Identity = true
			services[i].OAuth = true
		}
	}
	env := resolve(t, assemble(t), s, services, "Staging")
	originAPI := env.Deployable("shop-web").Site.OriginAPI("shop-api")
	if originAPI == nil || !originAPI.OAuth {
		t.Fatalf("shop-web OriginAPI(shop-api) = %+v, want OAuth=true", originAPI)
	}
	matcher := node(t, env, "shop-web.url-map").Properties["pathMatchers"].([]any)[0].(map[string]any)
	notFound := `{"errorResponseRules":[{"matchResponseCodes":["404"],"overrideResponseCode":200,"path":"/{site-digest}/index.html"}],"errorService":{"$output":{"resource":"shop-web.backend","name":"id"}}}`
	apiRule := func(priority int, match string) string {
		return fmt.Sprintf(`{"headerAction":{"requestHeadersToAdds":[{"headerName":"X-Forwarded-Prefix","headerValue":"/api/shop-api","replace":true}]},"matchRules":[%s],"priority":%d,"routeAction":{"urlRewrite":{"pathPrefixRewrite":"/"}},"service":{"$output":{"resource":"shop-web.api.shop-api.backend","name":"id"}}}`, match, priority)
	}
	wkRule := func(priority int, matches string) string {
		return fmt.Sprintf(`{"headerAction":{"requestHeadersToAdds":[{"headerName":"X-Forwarded-Prefix","headerValue":"/api/shop-api","replace":true}]},"matchRules":[%s],"priority":%d,"service":{"$output":{"resource":"shop-web.api.shop-api.backend","name":"id"}}}`, matches, priority)
	}
	files := `{"$output":{"resource":"shop-web.backend","name":"id"}}`
	wantJSON(t, "OAuth origin route rules", matcher["routeRules"], "["+strings.Join([]string{
		`{"customErrorResponsePolicy":` + notFound + `,"matchRules":[{"fullPathMatch":"/"}],"priority":1,"routeAction":{"urlRewrite":{"pathPrefixRewrite":"/{site-digest}/index.html"}},"service":` + files + `}`,
		`{"matchRules":[{"fullPathMatch":"/__superschematic/none"}],"priority":2,"service":{"$output":{"resource":"shop-web.anchor","name":"id"}}}`,
		apiRule(3, `{"fullPathMatch":"/api/shop-api"}`),
		apiRule(4, `{"prefixMatch":"/api/shop-api/"}`),
		wkRule(5, `{"fullPathMatch":"/.well-known/oauth-protected-resource/api/shop-api"},{"prefixMatch":"/.well-known/oauth-protected-resource/api/shop-api/"}`),
		wkRule(6, `{"fullPathMatch":"/.well-known/oauth-authorization-server/api/shop-api"},{"prefixMatch":"/.well-known/oauth-authorization-server/api/shop-api/"}`),
		wkRule(7, `{"fullPathMatch":"/.well-known/openid-configuration/api/shop-api"},{"prefixMatch":"/.well-known/openid-configuration/api/shop-api/"}`),
		wkRule(8, `{"fullPathMatch":"/.well-known/oauth-protected-resource"}`),
		wkRule(9, `{"fullPathMatch":"/.well-known/oauth-authorization-server"}`),
		wkRule(10, `{"fullPathMatch":"/.well-known/openid-configuration"}`),
		`{"customErrorResponsePolicy":` + notFound + `,"matchRules":[{"prefixMatch":"/"}],"priority":11,"routeAction":{"urlRewrite":{"pathPrefixRewrite":"/{site-digest}/"}},"service":` + files + `}`,
	}, ",")+"]")

	// Verify forwarding through urlMapLoadBalancer preserves well-known paths and sets X-Forwarded-Prefix.
	var seen []*http.Request
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Clone(r.Context()))
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"path":%q,"prefix":%q}`, r.URL.Path, r.Header.Get("X-Forwarded-Prefix"))
	})
	lb := &urlMapLoadBalancer{
		t:       t,
		urlMap:  node(t, env, "shop-web.url-map"),
		objects: func(string) ([]byte, bool) { return []byte("fallback"), true },
		apis:    map[string]http.Handler{"shop-web.api.shop-api.backend": api},
	}
	for _, wk := range []string{
		"/.well-known/oauth-protected-resource/api/shop-api/api/mcp",
		"/.well-known/oauth-protected-resource/api/shop-api",
		"/.well-known/oauth-authorization-server/api/shop-api",
		"/.well-known/openid-configuration/api/shop-api",
		"/.well-known/oauth-protected-resource",
		"/.well-known/oauth-authorization-server",
		"/.well-known/openid-configuration",
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "https://shop-web.staging.acme.dev"+wk, nil)
		lb.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status %d", wk, rec.Code)
		}
		last := seen[len(seen)-1]
		if last.URL.Path != wk || last.Header.Get("X-Forwarded-Prefix") != "/api/shop-api" {
			t.Fatalf("GET %s: backend saw path %q prefix %q", wk, last.URL.Path, last.Header.Get("X-Forwarded-Prefix"))
		}
	}
	// Non-matching well-known path falls through to static site files (not the API).
	rec := httptest.NewRecorder()
	lb.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "https://shop-web.staging.acme.dev/.well-known/oauth-protected-resource/api/other", nil))
	if rec.Body.String() != "fallback" {
		t.Fatalf("non-matching well-known path reached API: %q", rec.Body.String())
	}
}

// identityStandIn stands in for shop-api over the core user model (D50): a
// cookie login behind the identity runtime's cross-origin check, the
// standard library's CrossOriginProtection with the config's trusted
// origins, none here, which sets a host-only SameSite=Lax session cookie,
// as the runtime does with no cookie.domain; a route that needs the
// cookie; and a JSON 404 for any other path. It records each request.
type identityStandIn struct {
	mu   sync.Mutex
	seen []*http.Request
}

func (s *identityStandIn) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.seen = append(s.seen, r.Clone(r.Context()))
	s.mu.Unlock()
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/auth/login":
		if err := http.NewCrossOriginProtection().Check(r); err != nil {
			http.Error(w, `{"code":"cross_origin"}`, http.StatusForbidden)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "session", Value: "tok-1", Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode})
		w.WriteHeader(http.StatusNoContent)
	case r.URL.Path == "/me":
		if c, err := r.Cookie("session"); err != nil || c.Value != "tok-1" {
			http.Error(w, `{"code":"unauthenticated"}`, http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"name":"Ada"}`)
	default:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"code":"not_found"}`)
	}
}

func (s *identityStandIn) last() *http.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seen[len(s.seen)-1]
}

// urlMapLoadBalancer follows a site's URL map, as the platform lowered it
// and the deploy pinned it, the way Google's URL map reference documents a
// global external Application Load Balancer's route rules: the first rule
// by priority whose matchRule matches the path, fullPathMatch exactly or
// prefixMatch as a prefix; the matched part of the path replaced by
// pathPrefixRewrite, the query kept; each of headerAction's request
// headers set; the browser's Host passed on, and X-Forwarded-Proto set as
// the load balancer's front end sets it; and a 404 from the backend
// answered with the rule's custom error response, else the path matcher's.
// A backend bucket's objects are read from objects, a backend service's
// answers from apis, by the node a rule's service names.
type urlMapLoadBalancer struct {
	t       *testing.T
	urlMap  *ir.Resource
	objects func(path string) ([]byte, bool)
	apis    map[string]http.Handler
}

func (lb *urlMapLoadBalancer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	matcher := lb.urlMap.Properties["pathMatchers"].([]any)[0].(map[string]any)
	rules := slices.Clone(matcher["routeRules"].([]any))
	slices.SortFunc(rules, func(a, b any) int {
		return int(number(a.(map[string]any)["priority"]) - number(b.(map[string]any)["priority"]))
	})
	for _, raw := range rules {
		rule := raw.(map[string]any)
		matched, ok := "", false
		for _, m := range rule["matchRules"].([]any) {
			match := m.(map[string]any)
			if full, set := match["fullPathMatch"].(string); set && r.URL.Path == full {
				matched, ok = full, true
			}
			if prefix, set := match["prefixMatch"].(string); set && strings.HasPrefix(r.URL.Path, prefix) {
				matched, ok = prefix, true
			}
		}
		if !ok {
			continue
		}
		out := r.Clone(r.Context())
		if action, set := rule["routeAction"].(map[string]any); set {
			if urlRewrite, set := action["urlRewrite"].(map[string]any); set {
				if rewrite, set := urlRewrite["pathPrefixRewrite"].(string); set {
					out.URL.Path = rewrite + strings.TrimPrefix(r.URL.Path, matched)
				}
				if host, set := urlRewrite["hostRewrite"].(string); set {
					out.Host = host
				}
			}
		}
		out.Header.Set("X-Forwarded-Proto", "https")
		if action, set := rule["headerAction"].(map[string]any); set {
			for _, h := range action["requestHeadersToAdds"].([]any) {
				header := h.(map[string]any)
				out.Header.Set(header["headerName"].(string), header["headerValue"].(string))
			}
		}
		rec := httptest.NewRecorder()
		lb.backend(rule["service"]).ServeHTTP(rec, out)
		policy, set := rule["customErrorResponsePolicy"].(map[string]any)
		if !set {
			policy, _ = matcher["defaultCustomErrorResponsePolicy"].(map[string]any)
		}
		if rec.Code == http.StatusNotFound && policy != nil {
			errorRule := policy["errorResponseRules"].([]any)[0].(map[string]any)
			fallback := httptest.NewRecorder()
			page := r.Clone(r.Context())
			page.Method, page.URL.Path = http.MethodGet, errorRule["path"].(string)
			lb.backend(policy["errorService"]).ServeHTTP(fallback, page)
			fallback.Code = int(number(errorRule["overrideResponseCode"]))
			rec = fallback
		}
		for name, values := range rec.Header() {
			w.Header()[name] = values
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
		return
	}
	lb.t.Errorf("no route rule of the URL map matches %s", r.URL.Path)
	http.NotFound(w, r)
}

// backend is the handler of the node a rule's service names: the bucket's
// objects for the site's backend bucket, an API's stand-in otherwise.
func (lb *urlMapLoadBalancer) backend(service any) http.Handler {
	out, _ := service.(ir.Output)
	if out.Resource == "shop-web.backend" {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			data, ok := lb.objects(r.URL.Path)
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(data)
		})
	}
	if h, ok := lb.apis[out.Resource]; ok {
		return h
	}
	lb.t.Errorf("the URL map names service %v, which no stand-in answers", service)
	return http.NotFoundHandler()
}

// number reads a number of a property, as JSON or Go gives it.
func number(v any) float64 {
	switch v := v.(type) {
	case float64:
		return v
	case int:
		return float64(v)
	}
	return 0
}
