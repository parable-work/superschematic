package stack_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/stack"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/stacktest"
)

// callersOf returns the callers field of api on server, or nil.
func callersOf(env *ir.ResolvedEnvironment, server, api string) *ir.Binding {
	for _, b := range env.Deployable(server).Bindings {
		if b.CallersOf == api {
			return b
		}
	}
	return nil
}

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// jobEdge is the edge from shop-orders' job to shop-api, which it takes
// from its API (D52).
const jobEdge = "http:" + stacktest.ShipOrdersJob + "->shop-api"

// workerEdge is the edge from shop-orders' worker to shop-api, which it
// takes from its API as a job does (D53).
const workerEdge = "http:" + stacktest.FulfilOrdersWorker + "->shop-api"

// TestCallersField: shop-api has a service clause, so its server gets
// SHOP_API_CALLERS, derived from the edges from Orders and from
// shop-orders' job and worker, which take their API's edges (D52, D53):
// the fake issuer with each one's account as a caller that serves
// shop-orders, so a route's from: [ShopOrders] admits all three. Orders,
// whose API has no clause, gets no callers field, and the job and the
// worker, which serve no request, get none.
func TestCallersField(t *testing.T) {
	env := mustResolve(t, assemble(t), stacktest.Shop(), stacktest.RequireServiceShop(), "Staging")
	b := callersOf(env, "shop-api", "shop-api")
	if b == nil {
		t.Fatal("shop-api has no callers field")
	}
	if want := "http:Orders->shop-api," + workerEdge + "," + jobEdge; b.Field != "SHOP_API_CALLERS" || b.Source != ir.BindingDerived || strings.Join(b.Edges, ",") != want {
		t.Errorf("binding = %+v, want SHOP_API_CALLERS derived from %s", b, want)
	}
	if got, want := jsonOf(t, b.Value), `{"issuers":[{"algorithms":["RS256"],"audience":"shop-api","callers":[{"deployable":"Orders","serves":["shop-orders"],"subject":{"$output":{"resource":"Orders.account","name":"email"}}},{"deployable":"shop-orders-fulfil-orders","serves":["shop-orders"],"subject":{"$output":{"resource":"shop-orders-fulfil-orders.account","name":"email"}}},{"deployable":"shop-orders-ship-orders","serves":["shop-orders"],"subject":{"$output":{"resource":"shop-orders-ship-orders.account","name":"email"}}}],"issuer":"https://issuer.fake.test","jwksUrl":"https://issuer.fake.test/keys","subjectClaim":"email"}]}`; got != want {
		t.Errorf("SHOP_API_CALLERS =\n  %s\nwant\n  %s", got, want)
	}
	for _, name := range []string{stacktest.ShipOrdersJob, stacktest.FulfilOrdersWorker} {
		for _, b := range env.Deployable(name).Bindings {
			if b.CallersOf != "" {
				t.Errorf("%s has callers field %s", name, b.Field)
			}
		}
	}
	if callersOf(env, "Orders", "shop-orders") != nil {
		t.Error("Orders, whose API has no service clause, has a callers field")
	}
}

// TestCallersMergeByIssuer: two servers that call shop-api are two callers
// of the one issuer their connector names.
func TestCallersMergeByIssuer(t *testing.T) {
	s, services := stacktest.Shop(), stacktest.RequireServiceShop()
	billing := ir.ServiceRef{Name: "billing-api", Kind: ir.SchemaKindAPI}
	s.Deploy = append(s.Deploy, billing)
	services = append(services, stack.Service{
		Name: "billing-api", Kind: ir.SchemaKindAPI, Calls: []ir.ServiceRef{stacktest.ShopAPI},
		Operations: []stack.Operation{{Name: "Invoices.issue", UserClause: true}},
	})
	env := mustResolve(t, assemble(t), s, services, "Staging")
	b := callersOf(env, "shop-api", "shop-api")
	if got := strings.Join(b.Edges, ","); got != "http:Orders->shop-api,http:billing-api->shop-api,"+workerEdge+","+jobEdge {
		t.Errorf("edges = %s", got)
	}
	issuers := b.Value.(map[string]any)["issuers"].([]any)
	if len(issuers) != 1 {
		t.Fatalf("issuers = %s, want the fake issuer once", jsonOf(t, issuers))
	}
	var deployables []string
	for _, c := range issuers[0].(map[string]any)["callers"].([]any) {
		deployables = append(deployables, c.(map[string]any)["deployable"].(string))
	}
	if got := strings.Join(deployables, ","); got != "Orders,billing-api,"+stacktest.FulfilOrdersWorker+","+stacktest.ShipOrdersJob {
		t.Errorf("callers = %s, want Orders, billing-api, %s and %s", got, stacktest.FulfilOrdersWorker, stacktest.ShipOrdersJob)
	}
}

// TestCallersWithoutAnEdge: an API with a service clause that no other
// server calls gets a callers field with no issuers, so its server starts
// and refuses every service credential. A call within one server adds no
// caller: it stays on loopback, with the server's own loopback credential,
// which the field does not list (section 9.9).
func TestCallersWithoutAnEdge(t *testing.T) {
	env := mustResolve(t, assemble(t), stacktest.Shop(), stacktest.AllowServiceShop(), "Staging")
	b := callersOf(env, "Orders", "shop-orders")
	if b == nil || b.Field != "SHOP_ORDERS_CALLERS" || len(b.Edges) != 0 || jsonOf(t, b.Value) != `{"issuers":[]}` {
		t.Errorf("Orders's callers field = %+v, want SHOP_ORDERS_CALLERS with no edges and no issuers", b)
	}

	s := stacktest.WithoutWorkerSettings(stacktest.WithoutJobSettings(stacktest.Shop()))
	s.Deployables = []*ir.DeployableDecl{{Name: "Backend", Kind: ir.DeployableServer, Serves: []ir.ServiceRef{stacktest.ShopAPI, stacktest.ShopOrders}}}
	s.Expose = []ir.DeployableRef{{Deployable: "Backend"}}
	s.Environments[0].Settings = []*ir.DeployableSettings{{Of: ir.DeployableRef{Deployable: "Backend"}, Env: map[string]ir.EnvValue{"FULFILLMENT_REGION": {Value: "us"}}}}
	env = mustResolve(t, assemble(t), s, stacktest.WithoutWorkers(stacktest.WithoutJobs(stacktest.RequireServiceShop())), "Staging")
	if b := callersOf(env, "Backend", "shop-api"); b == nil || len(b.Edges) != 0 || jsonOf(t, b.Value) != `{"issuers":[]}` {
		t.Errorf("Backend's SHOP_API_CALLERS = %+v, want no issuers: its call to shop-api stays in the server, whose own loopback key signs it", b)
	}

	// shop-orders' job and worker are processes of their own, so their
	// calls to shop-api on Backend carry a credential and make each a
	// caller (D52, D53).
	env = mustResolve(t, assemble(t), s, stacktest.RequireServiceShop(), "Staging")
	if b := callersOf(env, "Backend", "shop-api"); b == nil || strings.Join(b.Edges, ",") != workerEdge+","+jobEdge {
		t.Errorf("Backend's SHOP_API_CALLERS = %+v, want the worker's and the job's edges", b)
	}
}

// TestCallersFieldCollisions: a setting or an env key that takes the
// callers field's name, or one of its variables', is refused.
func TestCallersFieldCollisions(t *testing.T) {
	services := stacktest.RequireServiceShop()
	api := service(services, "shop-api")
	api.Config.Fields = append(api.Config.Fields, stack.ConfigField{Name: "SHOP_API_CALLERS_LIMIT"})
	_, errs := resolve(t, assemble(t), stacktest.Shop(), services, "Staging")
	mustFail(t, errs, stack.CodeFieldCollision, "server shop-api: config field SHOP_API_CALLERS_LIMIT of ShopApiConfig collides with SHOP_API_CALLERS, the callers field of shop-api")

	s := stacktest.Shop()
	s.Environments[0].Settings = append(s.Environments[0].Settings, &ir.DeployableSettings{
		Of: stacktest.Of(stacktest.ShopAPI), Env: map[string]ir.EnvValue{"SHOP_API_CALLERS": {Value: "none"}},
	})
	_, errs = resolve(t, assemble(t), s, stacktest.RequireServiceShop(), "Staging")
	mustFail(t, errs, stack.CodeUnknownEnvKey, "environment Staging sets env SHOP_API_CALLERS on server shop-api, the callers field of shop-api")
	if got := len(errs.Of(stack.CodeUnknownEnvKey)); got != 1 {
		t.Errorf("got %d unknown-env-key failures, want one:\n%v", got, errs)
	}
}

// calleeTarget places servers on callee.run, whose http connector gives
// the callee what callee returns, and says with off that the call is off.
type calleeTarget struct {
	callee func(registry.ConnectorContext) any
	off    bool
}

func (*calleeTarget) Name() string { return "callee" }

func (c *calleeTarget) Register(r *registry.Registry) error {
	if err := r.RegisterPlatform(registry.PlatformSpec{
		Name: "callee.run", Provider: "callee", Kind: ir.DeployableServer, Languages: []string{registry.APILanguageGo},
		NameOf:    func(ctx registry.PlatformContext) any { return ctx.Deployable.Name },
		AddressOf: func(ctx registry.PlatformContext) any { return "http://" + ctx.Deployable.Name },
		Lower:     func(registry.PlatformContext) (registry.Lowered, error) { return registry.Lowered{}, nil },
	}); err != nil {
		return err
	}
	if err := r.RegisterConnector(registry.ConnectorSpec{
		Name: "callee.http", Edge: ir.EdgeHTTP, From: "callee.run", To: "callee.run",
		Connect: func(ctx registry.ConnectorContext) (registry.Connected, error) {
			return registry.Connected{Value: ir.ServiceEndpoint{URL: ctx.To.Address}, Callee: c.callee(ctx), Off: c.off}, nil
		},
	}); err != nil {
		return err
	}
	return r.RegisterTarget(registry.TargetSpec{
		Name:      "callee",
		Platforms: map[ir.DeployableKind]string{ir.DeployableServer: "callee.run"},
	})
}

// calleeStack deploys stock-api, whose reindex only a service may call,
// and orders-api, which calls it, on the callee target.
func calleeStack() (*ir.Stack, []stack.Service) {
	stock := ir.ServiceRef{Name: "stock-api", Kind: ir.SchemaKindAPI}
	orders := ir.ServiceRef{Name: "orders-api", Kind: ir.SchemaKindAPI}
	return &ir.Stack{
		Name:         "Callee",
		Deploy:       []ir.ServiceRef{stock, orders},
		Environments: []*ir.Environment{{Name: "Dev", Target: "callee"}},
	}, []stack.Service{
		{Name: "stock-api", Kind: ir.SchemaKindAPI, Operations: []stack.Operation{{
			Name: "Stock.reindex", ServiceCallers: &ir.ServiceCallers{Mode: ir.ServiceCallersRequire},
		}}},
		{Name: "orders-api", Kind: ir.SchemaKindAPI, Calls: []ir.ServiceRef{stock}, Operations: []stack.Operation{{Name: "Orders.place", UserClause: true}}},
	}
}

// keyIssuer is the entry a key-pair connector gives the callee for the
// caller of ctx.
func keyIssuer(ctx registry.ConnectorContext) *ir.ServiceAuthIssuer {
	return &ir.ServiceAuthIssuer{
		Issuer: ctx.From.Name, Audience: ctx.To.Name, Algorithms: []string{ir.AlgorithmEdDSA},
		Keys:    []ir.ServiceAuthKey{{JWK: `{"kty":"OKP","crv":"Ed25519","kid":"k1","x":"AAAA"}`}},
		Callers: []ir.ServiceAuthCaller{{Subject: ctx.From.Name, Deployable: ctx.From.Name, Serves: []string{"orders-api"}}},
	}
}

// TestCallerEntryContract: what a connector gives the callee must be an
// issuer listing the edge's caller alone, with the APIs it serves, and an
// edge to an API with a service clause must give one.
func TestCallerEntryContract(t *testing.T) {
	s, services := calleeStack()
	env := mustResolve(t, assemble(t, &calleeTarget{callee: func(ctx registry.ConnectorContext) any { return keyIssuer(ctx) }}), s, services, "Dev")
	if b := callersOf(env, "stock-api", "stock-api"); b == nil || jsonOf(t, b.Value) != `{"issuers":[{"algorithms":["EdDSA"],"audience":"stock-api","callers":[{"deployable":"orders-api","serves":["orders-api"],"subject":"orders-api"}],"issuer":"orders-api","keys":[{"jwk":"{\"kty\":\"OKP\",\"crv\":\"Ed25519\",\"kid\":\"k1\",\"x\":\"AAAA\"}"}]}]}` {
		t.Errorf("stock-api's callers field = %+v", b)
	}

	edit := func(f func(*ir.ServiceAuthIssuer)) func(registry.ConnectorContext) any {
		return func(ctx registry.ConnectorContext) any {
			issuer := keyIssuer(ctx)
			f(issuer)
			return issuer
		}
	}
	for _, tc := range []struct {
		name   string
		callee func(registry.ConnectorContext) any
		want   string
	}{
		{"none", func(registry.ConnectorContext) any { return nil },
			"connector callee.http on edge http:orders-api->stock-api gives stock-api nothing to verify orders-api's service credential with, but stock-api has operations with a service clause, which stock-api checks against its callers field STOCK_API_CALLERS"},
		{"no issuer", func(registry.ConnectorContext) any { return map[string]any{"audience": "stock-api"} },
			"connector callee.http on edge http:orders-api->stock-api gives stock-api a caller to verify that is no issuer of a callers field (ir.ServiceAuthIssuer): issuer is missing"},
		{"another caller", edit(func(i *ir.ServiceAuthIssuer) { i.Callers[0].Deployable = "billing-api" }),
			"its caller is billing-api, not the edge's caller orders-api"},
		{"two callers", edit(func(i *ir.ServiceAuthIssuer) {
			i.Callers = append(i.Callers, ir.ServiceAuthCaller{Subject: "x", Deployable: "x", Serves: []string{"x"}})
		}), "it lists 2 callers; an edge's entry lists the edge's caller, orders-api, alone"},
		{"what the caller serves", edit(func(i *ir.ServiceAuthIssuer) { i.Callers[0].Serves = []string{"stock-api"} }),
			"its caller serves stock-api, but orders-api serves orders-api"},
		{"an undeclared parameter", edit(func(i *ir.ServiceAuthIssuer) { i.Audience = ir.Parameter("pr") }),
			"connector callee.http gives the callee of http:orders-api->stock-api parameter pr, which environment Dev does not declare"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, errs := resolve(t, assemble(t, &calleeTarget{callee: tc.callee}), s, services, "Dev")
			code := stack.CodeLowering
			if tc.name == "an undeclared parameter" {
				code = stack.CodeUnknownParameter
			}
			mustFail(t, errs, code, tc.want)
		})
	}

	t.Run("a call within one server", func(t *testing.T) {
		s, services := calleeStack()
		s.Deployables = []*ir.DeployableDecl{{Name: "Backend", Kind: ir.DeployableServer, Serves: []ir.ServiceRef{
			{Name: "stock-api", Kind: ir.SchemaKindAPI}, {Name: "orders-api", Kind: ir.SchemaKindAPI},
		}}}
		_, errs := resolve(t, assemble(t, &calleeTarget{callee: func(ctx registry.ConnectorContext) any { return keyIssuer(ctx) }}), s, services, "Dev")
		mustFail(t, errs, stack.CodeLowering, "connector callee.http on edge http:Backend->stock-api gives the callee a caller to verify, but only an http edge between two servers has one")
	})
}

// TestCallsThatAreOff: an edge whose connector says the call is off gives
// the callee no caller, so an API no other server calls has a callers field
// without issuers, and the edge stays in the binding's.
func TestCallsThatAreOff(t *testing.T) {
	s, services := calleeStack()
	env := mustResolve(t, assemble(t, &calleeTarget{off: true, callee: func(registry.ConnectorContext) any { return nil }}), s, services, "Dev")
	b := callersOf(env, "stock-api", "stock-api")
	if b == nil || jsonOf(t, b.Value) != `{"issuers":[]}` || !slices.Equal(b.Edges, []string{"http:orders-api->stock-api"}) {
		t.Errorf("stock-api's callers field = %+v, want no issuers over the edge from orders-api", b)
	}

	_, errs := resolve(t, assemble(t, &calleeTarget{off: true, callee: func(ctx registry.ConnectorContext) any { return keyIssuer(ctx) }}), s, services, "Dev")
	mustFail(t, errs, stack.CodeLowering, "connector callee.http on edge http:orders-api->stock-api says the call is off and gives stock-api a caller to verify; a call that is off has none")
}

// withExternal gives shop-api's settings in the environment named name the
// callers from outside the stack.
func withExternal(s *ir.Stack, name string, callers ...*ir.ExternalCaller) *ir.Stack {
	settingsFor(s.Environment(name), stacktest.Of(stacktest.ShopAPI)).ExternalCallers = callers
	return s
}

// chronicle is a Google service account of another project, which counts as
// a server of shop-orders, as shop-api's operation asks of its callers.
func chronicle() *ir.ExternalCaller {
	return &ir.ExternalCaller{Name: "chronicle", Issuer: ir.GoogleIssuer, Subject: "chronicle-run@crm-prod.iam.gserviceaccount.com", Serves: []ir.ServiceRef{stacktest.ShopOrders}}
}

// TestExternalCallers: a caller from outside the stack that shop-api's
// settings name is an issuer of its callers field beside the edges' (#1409),
// for the audience of the server's own callers unless it names another, and
// the binding lists it by name. An environment that extends another takes
// its callers, and replaces one by its name.
func TestExternalCallers(t *testing.T) {
	audited := chronicle()
	audited.Name, audited.Subject, audited.Audience = "audit", "audit", "https://shop.example/api"
	audited.Issuer, audited.JWKSURL = "https://login.example", "https://login.example/keys"
	s := withExternal(stacktest.Shop(), "Staging", chronicle(), audited)
	preview := chronicle()
	preview.Subject = "chronicle-run@crm-dev.iam.gserviceaccount.com"
	withExternal(s, "Preview", preview)

	b := callersOf(mustResolve(t, assemble(t), s, stacktest.RequireServiceShop(), "Staging"), "shop-api", "shop-api")
	if got, want := jsonOf(t, b.ExternalCallers), `[{"name":"audit","issuer":"https://login.example","subject":"audit","audience":"https://shop.example/api","serves":["shop-orders"]},{"name":"chronicle","issuer":"https://accounts.google.com","subject":"chronicle-run@crm-prod.iam.gserviceaccount.com","audience":"shop-api","serves":["shop-orders"]}]`; got != want {
		t.Errorf("external callers =\n  %s\nwant\n  %s", got, want)
	}
	issuers := b.Value.(map[string]any)["issuers"].([]any)
	if len(issuers) != 3 {
		t.Fatalf("issuers = %s, want Google's, the fake target's and login.example", jsonOf(t, issuers))
	}
	if got, want := jsonOf(t, issuers[0]), `{"algorithms":["RS256"],"audience":"shop-api","callers":[{"deployable":"external:chronicle","serves":["shop-orders"],"subject":"chronicle-run@crm-prod.iam.gserviceaccount.com"}],"issuer":"https://accounts.google.com","issuerAliases":["accounts.google.com"],"jwksUrl":"https://www.googleapis.com/oauth2/v3/certs","subjectClaim":"email"}`; got != want {
		t.Errorf("Google's issuer =\n  %s\nwant\n  %s", got, want)
	}
	if got, want := jsonOf(t, issuers[2]), `{"algorithms":["RS256"],"audience":"https://shop.example/api","callers":[{"deployable":"external:audit","serves":["shop-orders"],"subject":"audit"}],"issuer":"https://login.example","jwksUrl":"https://login.example/keys"}`; got != want {
		t.Errorf("login.example's issuer =\n  %s\nwant\n  %s", got, want)
	}

	b = callersOf(mustResolve(t, assemble(t), s, stacktest.RequireServiceShop(), "Preview"), "shop-api", "shop-api")
	if len(b.ExternalCallers) != 2 || b.ExternalCallers[1].Subject != preview.Subject {
		t.Errorf("Preview's external callers = %s, want Staging's audit and Preview's own chronicle", jsonOf(t, b.ExternalCallers))
	}
}

// TestExternalCallerServesNothing: a caller that names no serves reaches an
// operation whose clause names no from, under a name no from holds.
func TestExternalCallerServesNothing(t *testing.T) {
	s, services := calleeStack()
	caller := chronicle()
	caller.Serves, caller.Audience = nil, "https://stock.example"
	s.Environments[0].Settings = []*ir.DeployableSettings{{Of: ir.DeployableRef{Service: &s.Deploy[0]}, ExternalCallers: []*ir.ExternalCaller{caller}}}
	target := &calleeTarget{callee: func(ctx registry.ConnectorContext) any { return keyIssuer(ctx) }}
	b := callersOf(mustResolve(t, assemble(t, target), s, services, "Dev"), "stock-api", "stock-api")
	if got := jsonOf(t, b.Value); !strings.Contains(got, `{"deployable":"external:chronicle","serves":["external:chronicle"],"subject":"chronicle-run@crm-prod.iam.gserviceaccount.com"}`) {
		t.Errorf("STOCK_API_CALLERS = %s, want chronicle serving nothing but its own name", got)
	}

	caller.Audience = ""
	_, errs := resolve(t, assemble(t, target), s, services, "Dev")
	mustFail(t, errs, stack.CodeInvalidSettings, "environment Dev names external caller chronicle of server stock-api with no audience, and platform callee.run gives its servers none; set audience")
}

// TestExternalCallerRefusals: what a caller from outside the stack may not
// be, and where it may not be named.
func TestExternalCallerRefusals(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*ir.Stack, *ir.ExternalCaller)
		code stack.Code
		want string
	}{
		{"no from admits it", func(_ *ir.Stack, c *ir.ExternalCaller) { c.Serves = nil }, stack.CodeUnreachableEdge,
			"environment Staging names external caller chronicle of server shop-api, but no operation of shop-api under @requireService or @allowService admits it: each names its callers in from, and it serves no API"},
		{"an API the server does not serve", func(_ *ir.Stack, c *ir.ExternalCaller) { to := stacktest.ShopOrders; c.To = &to }, stack.CodeInvalidSettings,
			"to shop-orders, which is no API of the server"},
		{"an API with no service clause", func(s *ir.Stack, c *ir.ExternalCaller) {
			withExternal(s, "Staging")
			settingsFor(s.Environment("Staging"), ir.DeployableRef{Deployable: "Orders"}).ExternalCallers = []*ir.ExternalCaller{c}
		}, stack.CodeInvalidSettings, "external caller chronicle of server Orders, but no API it serves has an operation under @requireService or @allowService"},
		{"a database", func(s *ir.Stack, c *ir.ExternalCaller) {
			withExternal(s, "Staging")
			settingsFor(s.Environment("Staging"), stacktest.Of(stacktest.ShopDB)).ExternalCallers = []*ir.ExternalCaller{c}
		}, stack.CodeInvalidSettings, "only a server takes them"},
		{"a subject that is no email", func(_ *ir.Stack, c *ir.ExternalCaller) { c.Subject = "1130240" }, stack.CodeInvalidSettings,
			`subject "1130240" is no service account's email`},
		{"no name", func(_ *ir.Stack, c *ir.ExternalCaller) { c.Name = "Chronicle Run" }, stack.CodeInvalidSettings, `name "Chronicle Run" is not lower-case words`},
		{"an issuer with no keys", func(_ *ir.Stack, c *ir.ExternalCaller) { c.Issuer = "https://login.example" }, stack.CodeInvalidSettings,
			"the issuer https://login.example needs a jwksUrl"},
		{"keys over http", func(_ *ir.Stack, c *ir.ExternalCaller) {
			c.Issuer, c.JWKSURL = "https://login.example", "http://login.example/keys"
		}, stack.CodeInvalidSettings, `jwksUrl "http://login.example/keys" is not an https URL`},
		{"Google's keys", func(_ *ir.Stack, c *ir.ExternalCaller) { c.JWKSURL = "https://keys.example" }, stack.CodeInvalidSettings, "Google's keys, algorithm and subject claim are known"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := chronicle()
			s := withExternal(stacktest.Shop(), "Staging", c)
			tc.edit(s, c)
			_, errs := resolve(t, assemble(t), s, stacktest.RequireServiceShop(), "Staging")
			mustFail(t, errs, tc.code, tc.want)
		})
	}
}

// TestExternalCallerConflicts: an external caller of an issuer an edge's
// connector names must agree with it on everything but the caller, and its
// subject is no caller's of the stack.
func TestExternalCallerConflicts(t *testing.T) {
	s, services := calleeStack()
	caller := &ir.ExternalCaller{Name: "door", Issuer: "orders-api", Subject: "door", Audience: "stock-api", JWKSURL: "https://keys.example"}
	s.Environments[0].Settings = []*ir.DeployableSettings{{Of: ir.DeployableRef{Service: &s.Deploy[0]}, ExternalCallers: []*ir.ExternalCaller{caller}}}
	_, errs := resolve(t, assemble(t, &calleeTarget{callee: func(ctx registry.ConnectorContext) any { return keyIssuer(ctx) }}), s, services, "Dev")
	mustFail(t, errs, stack.CodeLowering, "edge http:orders-api->stock-api and external caller door give the issuer")
}
