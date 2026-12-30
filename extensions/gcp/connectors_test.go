package gcp_test

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
	"github.com/parable-work/superschematic/stack/stacktest"

	"github.com/parable-work/superschematic/extensions/gcp"
)

// ownedBy returns the IDs of the nodes an owner produced, sorted.
func ownedBy(env *ir.ResolvedEnvironment, owner string) []string {
	var ids []string
	for _, res := range env.Resources.Resources {
		if slices.Contains(res.Owners, owner) {
			ids = append(ids, res.ID)
		}
	}
	return ids
}

func binding(t *testing.T, env *ir.ResolvedEnvironment, server, field string) *ir.Binding {
	t.Helper()
	d := env.Deployable(server)
	if d == nil {
		t.Fatalf("no deployable %s", server)
	}
	for _, b := range d.Bindings {
		if b.Field == field {
			return b
		}
	}
	t.Fatalf("%s has no binding %s", server, field)
	return nil
}

func node(t *testing.T, env *ir.ResolvedEnvironment, id string) *ir.Resource {
	t.Helper()
	res := env.Resources.Resource(id)
	if res == nil {
		t.Fatalf("no resource %s", id)
	}
	return res
}

func wantJSON(t *testing.T, what string, got any, want string) {
	t.Helper()
	if g := mustJSON(t, got); g != want {
		t.Errorf("%s =\n  %s\nwant\n  %s", what, g, want)
	}
}

// TestSQLConnectorGrants checks what the Cloud Run to Cloud SQL connector
// gives a server for its sql edge: the Cloud SQL client and instance user
// roles, each held to the edge's instance, and an IAM database user; and
// the Cloud SQL connection it derives, which the server's service carries
// as variables and mounts as its Cloud SQL connection.
func TestSQLConnectorGrants(t *testing.T) {
	env := resolve(t, assemble(t), shop(), stacktest.AcmeShop(), "Staging")
	edge := "sql:shop-api->shop-db"
	if got, want := strings.Join(ownedBy(env, edge), ", "), "shop-api.cloudsql-client.shop-db, shop-api.cloudsql-login.shop-db, shop-api.database-user.shop-db"; got != want {
		t.Errorf("%s produces %s, want %s", edge, got, want)
	}
	condition := map[string]any{
		"title":      "Cloud SQL instance shop-db",
		"expression": `resource.type == "sqladmin.googleapis.com/Instance" && resource.name == "projects/acme-staging/instances/shop-db"`,
	}
	for id, role := range map[string]string{
		"shop-api.cloudsql-client.shop-db": "roles/cloudsql.client",
		"shop-api.cloudsql-login.shop-db":  "roles/cloudsql.instanceUser",
	} {
		res := node(t, env, id)
		if res.Type != gcp.TypeProjectIAMMember || res.Properties["role"] != role {
			t.Errorf("%s is a %s granting %v, want a %s granting %s", id, res.Type, res.Properties["role"], gcp.TypeProjectIAMMember, role)
		}
		wantJSON(t, id+" member", res.Properties["member"], `{"$output":{"resource":"shop-api.account","name":"member"}}`)
		wantJSON(t, id+" condition", res.Properties["condition"], mustJSON(t, condition))
	}
	user := node(t, env, "shop-api.database-user.shop-db")
	wantJSON(t, "database user", user.Properties,
		`{"deletionPolicy":"ABANDON","instance":{"$output":{"resource":"shop-db.instance","name":"name"}},"name":"shop-api@acme-staging.iam","project":"acme-staging","type":"CLOUD_IAM_SERVICE_ACCOUNT"}`)
	if !slices.Contains(user.DependsOn, "shop-api.account") {
		t.Errorf("the database user depends on %v, which lacks the account it names", user.DependsOn)
	}

	b := binding(t, env, "shop-api", "SHOP_DB_DATABASE")
	wantJSON(t, "derived connection", b.Value,
		`{"cloudSql":{"database":{"$output":{"resource":"shop-db.database.shop-db","name":"name"}},"instance":{"$output":{"resource":"shop-db.instance","name":"connectionName"}},"user":"shop-api@acme-staging.iam"}}`)

	template := node(t, env, "shop-api.service").Properties["template"].(map[string]any)
	container := template["containers"].([]any)[0].(map[string]any)
	var names []string
	for _, e := range container["envs"].([]any) {
		if name := e.(map[string]any)["name"].(string); strings.HasPrefix(name, "SHOP_DB_DATABASE") {
			names = append(names, name)
		}
	}
	if got, want := strings.Join(names, ", "), "SHOP_DB_DATABASE_CLOUD_SQL_DATABASE, SHOP_DB_DATABASE_CLOUD_SQL_INSTANCE, SHOP_DB_DATABASE_CLOUD_SQL_USER"; got != want {
		t.Errorf("connection variables = %s, want %s", got, want)
	}
	wantJSON(t, "Cloud SQL volume", template["volumes"],
		`[{"cloudSqlInstance":{"instances":[{"$output":{"resource":"shop-db.instance","name":"connectionName"}}]},"name":"cloudsql"}]`)
}

// TestSQLConnectorUnderParameter checks that a preview member's database
// user is its own account's, on the instance it inherits.
func TestSQLConnectorUnderParameter(t *testing.T) {
	env := resolve(t, assemble(t), shop(), stacktest.AcmeShop(), "Preview")
	user := node(t, env, "shop-api.database-user.shop-db")
	if user.Inherited {
		t.Error("the preview's database user is inherited; each member creates its own")
	}
	wantJSON(t, "preview database user", user.Properties["name"], `{"$concat":["shop-api-pr",{"$parameter":"pr"},"@acme-staging.iam"]}`)
	if !node(t, env, "shop-db.instance").Inherited {
		t.Error("the preview's instance is not inherited from Staging")
	}
}

// rustShop is the acme-shop services with shop-api written in Rust (D57):
// its server's sql edge is its authDb's, to shop-db, and its bucket edge
// is to shop-media (D54).
func rustShop() []stack.Service {
	return stacktest.InRust(stacktest.AcmeShop(), "shop-api")
}

// TestSQLConnectorServesRust checks that a Rust server's sql edge lowers
// as a Go server's does (D57): the same grants, database user and Cloud
// SQL connection, and the Cloud SQL volume on its service, mounted at
// /cloudsql, where the Rust runtime dials the instance's socket as the
// IAM user.
func TestSQLConnectorServesRust(t *testing.T) {
	reg := assemble(t)
	goEnv := resolve(t, reg, shop(), stacktest.AcmeShop(), "Staging")
	env := resolve(t, reg, shop(), rustShop(), "Staging")
	if got := env.Deployable("shop-api").Language; got != registry.APILanguageRust {
		t.Fatalf("shop-api's server is %s, want %s", got, registry.APILanguageRust)
	}
	edge := "sql:shop-api->shop-db"
	ids := ownedBy(env, edge)
	if got, want := strings.Join(ids, ", "), "shop-api.cloudsql-client.shop-db, shop-api.cloudsql-login.shop-db, shop-api.database-user.shop-db"; got != want {
		t.Fatalf("%s produces %s, want %s", edge, got, want)
	}
	for _, id := range ids {
		res, goRes := node(t, env, id), node(t, goEnv, id)
		if res.Type != goRes.Type {
			t.Errorf("%s is a %s, and a %s for a Go server", id, res.Type, goRes.Type)
		}
		wantJSON(t, id, res.Properties, mustJSON(t, goRes.Properties))
	}
	wantJSON(t, "derived connection", binding(t, env, "shop-api", "SHOP_DB_DATABASE").Value,
		`{"cloudSql":{"database":{"$output":{"resource":"shop-db.database.shop-db","name":"name"}},"instance":{"$output":{"resource":"shop-db.instance","name":"connectionName"}},"user":"shop-api@acme-staging.iam"}}`)

	template := node(t, env, "shop-api.service").Properties["template"].(map[string]any)
	container := template["containers"].([]any)[0].(map[string]any)
	wantJSON(t, "Cloud SQL volume", template["volumes"],
		`[{"cloudSqlInstance":{"instances":[{"$output":{"resource":"shop-db.instance","name":"connectionName"}}]},"name":"cloudsql"}]`)
	wantJSON(t, "Cloud SQL mount", container["volumeMounts"], `[{"mountPath":"/cloudsql","name":"cloudsql"}]`)
}

// TestHTTPConnectorGrants checks the Cloud Run to Cloud Run connector on
// an exposed callee: the caller's account invokes the callee, the caller
// reaches the callee's run.app URL with a Google ID token for the
// callee's custom audience, which the callee's service lists, in
// Service-Authorization alone, since the callee's invoker check is off,
// and the caller's traffic leaves through the environment's VPC.
func TestHTTPConnectorGrants(t *testing.T) {
	env := resolve(t, assemble(t), shop(), stacktest.AcmeShop(), "Staging")
	edge := "http:Orders->shop-api"
	if got := strings.Join(ownedBy(env, edge), ", "); got != "Orders.run-invoker.shop-api" {
		t.Errorf("%s produces %s, want Orders.run-invoker.shop-api", edge, got)
	}
	grant := node(t, env, "Orders.run-invoker.shop-api")
	if grant.Type != gcp.TypeServiceIAMMember {
		t.Errorf("the invoker grant is a %s, want a %s", grant.Type, gcp.TypeServiceIAMMember)
	}
	wantJSON(t, "invoker grant", grant.Properties,
		`{"location":"us-east1","member":{"$output":{"resource":"Orders.account","name":"member"}},"name":{"$output":{"resource":"shop-api.service","name":"name"}},"project":"acme-staging","role":"roles/run.invoker"}`)

	wantJSON(t, "derived endpoint", binding(t, env, "Orders", "SHOP_API_SERVICE").Value,
		`{"credential":{"audience":"//run.googleapis.com/projects/acme-staging/locations/us-east1/services/shop-api","source":"google-id-token"},"url":{"$output":{"resource":"shop-api.service","name":"uri"}}}`)

	callee := node(t, env, "shop-api.service").Properties
	wantJSON(t, "callee's custom audiences", callee["customAudiences"], `["//run.googleapis.com/projects/acme-staging/locations/us-east1/services/shop-api"]`)
	if callee["ingress"] != "INGRESS_TRAFFIC_INTERNAL_LOAD_BALANCER" || callee["invokerIamDisabled"] != true {
		t.Errorf("exposed shop-api takes %v with invokerIamDisabled %v, want the load balancer's traffic with the check off", callee["ingress"], callee["invokerIamDisabled"])
	}
	wantJSON(t, "caller's egress", node(t, env, "Orders.service").Properties["template"].(map[string]any)["vpcAccess"],
		`{"egress":"ALL_TRAFFIC","networkInterfaces":[{"network":{"$output":{"resource":"network","name":"name"}},"subnetwork":{"$output":{"resource":"network.subnet","name":"name"}}}]}`)
	if _, ok := node(t, env, "shop-api.service").Properties["template"].(map[string]any)["vpcAccess"]; ok {
		t.Error("shop-api calls no other server, yet has VPC egress")
	}
	if got := strings.Join(node(t, env, "network.nat").Owners, ", "); got != "Orders, shop-orders-fulfil-orders, shop-orders-ship-orders" {
		t.Errorf("the network's owners are %s, want the one calling server, Orders, and shop-orders' job and worker, which call what their API calls", got)
	}
}

// TestHTTPConnectorGivesTheCalleeItsCaller checks what the connector
// gives a callee with a service clause: SHOP_API_CALLERS holds Google's
// issuer and keys, shop-api's custom audience, which Orders's token is
// for, and Orders's service account by the email claim, as the deployable
// Orders that serves shop-orders; and shop-orders' job and worker each by
// its own account's email, as the deployables shop-orders-ship-orders
// (D52) and shop-orders-fulfil-orders (D53), which serve shop-orders too.
// On the server, the field is one variable per member, the lists of
// objects counted and indexed.
func TestHTTPConnectorGivesTheCalleeItsCaller(t *testing.T) {
	env := resolve(t, assemble(t), shop(), stacktest.RequireServiceShop(), "Staging")
	callers := binding(t, env, "shop-api", "SHOP_API_CALLERS")
	if callers.Source != ir.BindingDerived || callers.CallersOf != "shop-api" ||
		strings.Join(callers.Edges, ",") != "http:Orders->shop-api,http:shop-orders-fulfil-orders->shop-api,http:shop-orders-ship-orders->shop-api" {
		t.Errorf("SHOP_API_CALLERS = %+v, want the derived callers of shop-api from Orders's edge, the worker's and the job's", callers)
	}
	wantJSON(t, "SHOP_API_CALLERS", callers.Value,
		`{"issuers":[{"algorithms":["RS256"],"audience":"//run.googleapis.com/projects/acme-staging/locations/us-east1/services/shop-api","callers":[`+
			`{"deployable":"Orders","serves":["shop-orders"],"subject":"orders@acme-staging.iam.gserviceaccount.com"},`+
			`{"deployable":"shop-orders-fulfil-orders","serves":["shop-orders"],"subject":"shop-orders-fulfil-orders@acme-staging.iam.gserviceaccount.com"},`+
			`{"deployable":"shop-orders-ship-orders","serves":["shop-orders"],"subject":"shop-orders-ship-orders@acme-staging.iam.gserviceaccount.com"}],`+
			`"issuer":"https://accounts.google.com","issuerAliases":["accounts.google.com"],"jwksUrl":"https://www.googleapis.com/oauth2/v3/certs","subjectClaim":"email"}]}`)
	if err := ir.CheckServiceAuth(callers.Value); err != nil {
		t.Error(err)
	}
	for _, caller := range []string{"Orders", "shop-orders-fulfil-orders", "shop-orders-ship-orders"} {
		token := binding(t, env, caller, "SHOP_API_SERVICE").Value.(map[string]any)["credential"].(map[string]any)["audience"]
		if token != callers.Value.(map[string]any)["issuers"].([]any)[0].(map[string]any)["audience"] {
			t.Errorf("%s's token is for %v, which shop-api does not accept", caller, token)
		}
	}

	envs, _ := node(t, env, "shop-api.service").Properties["template"].(map[string]any)["containers"].([]any)[0].(map[string]any)["envs"].([]any)
	vars := map[string]any{}
	for _, e := range envs {
		m := e.(map[string]any)
		vars[m["name"].(string)] = m["value"]
	}
	for name, want := range map[string]any{
		"SHOP_API_CALLERS_ISSUERS":                        "1",
		"SHOP_API_CALLERS_ISSUERS_0_ISSUER":               "https://accounts.google.com",
		"SHOP_API_CALLERS_ISSUERS_0_ISSUER_ALIASES":       "accounts.google.com",
		"SHOP_API_CALLERS_ISSUERS_0_ALGORITHMS":           "RS256",
		"SHOP_API_CALLERS_ISSUERS_0_JWKS_URL":             "https://www.googleapis.com/oauth2/v3/certs",
		"SHOP_API_CALLERS_ISSUERS_0_SUBJECT_CLAIM":        "email",
		"SHOP_API_CALLERS_ISSUERS_0_CALLERS":              "3",
		"SHOP_API_CALLERS_ISSUERS_0_CALLERS_0_SUBJECT":    "orders@acme-staging.iam.gserviceaccount.com",
		"SHOP_API_CALLERS_ISSUERS_0_CALLERS_0_SERVES":     "shop-orders",
		"SHOP_API_CALLERS_ISSUERS_0_CALLERS_0_DEPLOYABLE": "Orders",
		"SHOP_API_CALLERS_ISSUERS_0_CALLERS_1_SUBJECT":    "shop-orders-fulfil-orders@acme-staging.iam.gserviceaccount.com",
		"SHOP_API_CALLERS_ISSUERS_0_CALLERS_1_SERVES":     "shop-orders",
		"SHOP_API_CALLERS_ISSUERS_0_CALLERS_1_DEPLOYABLE": "shop-orders-fulfil-orders",
		"SHOP_API_CALLERS_ISSUERS_0_CALLERS_2_SUBJECT":    "shop-orders-ship-orders@acme-staging.iam.gserviceaccount.com",
		"SHOP_API_CALLERS_ISSUERS_0_CALLERS_2_SERVES":     "shop-orders",
		"SHOP_API_CALLERS_ISSUERS_0_CALLERS_2_DEPLOYABLE": "shop-orders-ship-orders",
	} {
		if got := vars[name]; got != want {
			t.Errorf("shop-api's service sets %s to %v, want %v", name, got, want)
		}
	}
	if _, ok := vars["SHOP_API_CALLERS_ISSUERS_0_AUDIENCE"]; !ok {
		t.Error("shop-api's service does not set its audience")
	}
}

// internalShop is shop with nothing exposed and no domain.
func internalShop() *ir.Stack {
	s := shop()
	s.Expose = nil
	for _, env := range s.Environments {
		env.Domain, env.DNS = "", nil
	}
	return s
}

// TestHTTPConnectorInternalCallee checks the connector on an internal
// callee: the callee takes internal traffic only with its invoker check
// on, and the token also travels in X-Serverless-Authorization, which the
// check reads, so the end user's Authorization reaches the application.
func TestHTTPConnectorInternalCallee(t *testing.T) {
	env := resolve(t, assemble(t), internalShop(), stacktest.AcmeShop(), "Staging")
	wantJSON(t, "derived endpoint", binding(t, env, "Orders", "SHOP_API_SERVICE").Value,
		`{"credential":{"audience":"//run.googleapis.com/projects/acme-staging/locations/us-east1/services/shop-api","headers":["Service-Authorization","X-Serverless-Authorization"],"source":"google-id-token"},"url":{"$output":{"resource":"shop-api.service","name":"uri"}}}`)
	callee := node(t, env, "shop-api.service").Properties
	if callee["ingress"] != "INGRESS_TRAFFIC_INTERNAL_ONLY" || callee["invokerIamDisabled"] != false {
		t.Errorf("internal shop-api takes %v with invokerIamDisabled %v, want internal traffic with the check on", callee["ingress"], callee["invokerIamDisabled"])
	}
	if node(t, env, "Orders.run-invoker.shop-api") == nil {
		t.Error("no invoker grant")
	}
	for _, res := range env.Resources.Resources {
		if res.Phase == ir.PhaseExposure {
			t.Errorf("%s is an exposure resource in an environment that exposes nothing", res.ID)
		}
	}
}

// TestExternalCallers checks a caller from outside the stack on Cloud Run
// (#1409): its service account is one more caller of Google's issuer, for
// the custom audience the server's own callers send, and it is granted the
// invoker role on an internal server, whose invoker check would turn it
// away, and not on an exposed one, whose check is off.
func TestExternalCallers(t *testing.T) {
	const member = "chronicle@crm-prod.iam.gserviceaccount.com"
	admit := func(s *ir.Stack) *ir.Stack {
		s.Environments[0].Settings = append(s.Environments[0].Settings, &ir.DeployableSettings{
			Of:              stacktest.Of(stacktest.ShopAPI),
			ExternalCallers: []*ir.ExternalCaller{{Name: "chronicle", Issuer: ir.GoogleIssuer, Subject: member, Serves: []ir.ServiceRef{stacktest.ShopOrders}}},
		})
		return s
	}
	const grant = "shop-api.run-invoker.external.chronicle"
	for _, tc := range []struct {
		name    string
		stack   *ir.Stack
		granted bool
	}{{"exposed", shop(), false}, {"internal", internalShop(), true}} {
		t.Run(tc.name, func(t *testing.T) {
			env := resolve(t, assemble(t), admit(tc.stack), stacktest.RequireServiceShop(), "Staging")
			issuers := binding(t, env, "shop-api", "SHOP_API_CALLERS").Value.(map[string]any)["issuers"].([]any)
			if len(issuers) != 1 {
				t.Fatalf("issuers = %s, want Google's alone", mustJSON(t, issuers))
			}
			issuer := issuers[0].(map[string]any)
			wantJSON(t, "audience", issuer["audience"], `"//run.googleapis.com/projects/acme-staging/locations/us-east1/services/shop-api"`)
			if got, want := mustJSON(t, issuer["callers"]), `{"deployable":"external:chronicle","serves":["shop-orders"],"subject":"`+member+`"}`; !strings.Contains(got, want) {
				t.Errorf("callers = %s, want %s among them", got, want)
			}
			if !tc.granted {
				if env.Resources.Resource(grant) != nil {
					t.Errorf("%s grants the invoker role on an exposed server, whose check is off", grant)
				}
				return
			}
			wantJSON(t, "invoker grant", node(t, env, grant).Properties,
				`{"location":"us-east1","member":"serviceAccount:`+member+`","name":{"$output":{"resource":"shop-api.service","name":"name"}},"project":"acme-staging","role":"roles/run.invoker"}`)
		})
	}
}

// TestCallsBetweenStacks resolves two stacks in two projects: one deploys
// shop-api and names its callers in externalCallers, the other deploys
// shop-orders and names shop-api in uses. Each of the second's workloads
// that calls shop-api, its server, its job and its worker, sends a Google ID
// token for its own service account, and the issuer, the subject and the
// audience are what the first's callers field lists. Its config holds the
// credential as the runtimes' loaders read it, and nothing else of the
// entry.
func TestCallsBetweenStacks(t *testing.T) {
	const audience = "//run.googleapis.com/projects/acme-stock/locations/us-east1/services/shop-api"
	callers := map[string]string{
		"shop-orders":               "shop-orders@acme-orders.iam.gserviceaccount.com",
		"shop-orders-fulfil-orders": "shop-orders-fulfil-orders@acme-orders.iam.gserviceaccount.com",
		"shop-orders-ship-orders":   "shop-orders-ship-orders@acme-orders.iam.gserviceaccount.com",
	}
	settings := &ir.DeployableSettings{Of: stacktest.Of(stacktest.ShopAPI)}
	for _, name := range slices.Sorted(maps.Keys(callers)) {
		settings.ExternalCallers = append(settings.ExternalCallers, &ir.ExternalCaller{
			Name: name, Issuer: ir.GoogleIssuer, Subject: callers[name], Serves: []ir.ServiceRef{stacktest.ShopOrders},
		})
	}
	stock := &ir.Stack{
		Name:   "Stock",
		Deploy: []ir.ServiceRef{stacktest.ShopAPI},
		Expose: []ir.DeployableRef{stacktest.Of(stacktest.ShopAPI)},
		Environments: []*ir.Environment{{
			Name: "Production", Target: gcp.Target,
			Values:   map[string]any{"project": "acme-stock", "region": "us-east1"},
			Settings: []*ir.DeployableSettings{settings},
		}},
	}
	orders := &ir.Stack{
		Name:   "Orders",
		Deploy: []ir.ServiceRef{stacktest.ShopOrders},
		Environments: []*ir.Environment{{
			Name: "Production", Target: gcp.Target,
			Values: map[string]any{"project": "acme-orders", "region": "us-east1"},
			Uses: map[string]*ir.StackUse{"stock": {
				Stack: "Stock", Environment: "Production", Audience: audience, Services: []ir.ServiceRef{stacktest.ShopAPI},
			}},
			Settings: []*ir.DeployableSettings{{Of: stacktest.Of(stacktest.ShopOrders), Env: map[string]ir.EnvValue{"FULFILLMENT_REGION": {Value: "us"}}}},
		}},
	}
	reg := assemble(t)
	callee := resolve(t, reg, stock, stacktest.RequireServiceShop(), "Production")
	caller := resolve(t, reg, orders, stacktest.RequireServiceShop(), "Production")

	issuers := binding(t, callee, "shop-api", "SHOP_API_CALLERS").Value.(map[string]any)["issuers"].([]any)
	if len(issuers) != 1 {
		t.Fatalf("issuers = %s, want Google's alone", mustJSON(t, issuers))
	}
	issuer := issuers[0].(map[string]any)
	if issuer["issuer"] != ir.GoogleIssuer || issuer["subjectClaim"] != "email" {
		t.Errorf("shop-api's issuer is %v by its claim %v, want Google's by email", issuer["issuer"], issuer["subjectClaim"])
	}
	admitted := map[any]bool{}
	for _, c := range issuer["callers"].([]any) {
		admitted[c.(map[string]any)["subject"]] = true
	}

	for name := range callers {
		t.Run(name, func(t *testing.T) {
			endpoint := binding(t, caller, name, "SHOP_API_SERVICE").Value.(map[string]any)
			wantJSON(t, "derived endpoint", endpoint,
				`{"credential":{"audience":"`+audience+`","headers":["Service-Authorization","X-Serverless-Authorization"],"source":"google-id-token"},"url":{"$output":{"resource":"external.stock.shop-api","name":"address"}}}`)
			if sent := endpoint["credential"].(map[string]any)["audience"]; sent != issuer["audience"] {
				t.Errorf("%s's token is for %v, and shop-api accepts %v", name, sent, issuer["audience"])
			}
			// The metadata server's token names the workload's own account.
			account := node(t, caller, name+".account").Properties
			if email := fmt.Sprintf("%s@%s.iam.gserviceaccount.com", account["accountId"], account["project"]); !admitted[email] {
				t.Errorf("%s calls as %s, which shop-api does not admit: %s", name, email, mustJSON(t, issuer["callers"]))
			}
		})
	}

	vars := map[string]any{}
	template := node(t, caller, "shop-orders.service").Properties["template"].(map[string]any)
	for _, e := range template["containers"].([]any)[0].(map[string]any)["envs"].([]any) {
		if m := e.(map[string]any); strings.HasPrefix(m["name"].(string), "SHOP_API_SERVICE") {
			vars[m["name"].(string)] = m["value"]
		}
	}
	wantJSON(t, "shop-orders's variables", vars,
		`{"SHOP_API_SERVICE_CREDENTIAL_AUDIENCE":"`+audience+`","SHOP_API_SERVICE_CREDENTIAL_HEADERS":"Service-Authorization,X-Serverless-Authorization","SHOP_API_SERVICE_CREDENTIAL_SOURCE":"google-id-token","SHOP_API_SERVICE_URL":{"$output":{"resource":"external.stock.shop-api","name":"address"}}}`)
	if template["vpcAccess"] == nil {
		t.Error("shop-orders's service has no VPC egress, which an internal callee's ingress needs")
	}
}

// TestOAuthOnRunApp checks an OAuth API on an exposed server with no domain
// (#1385): its public URL is the run.app URL its own service outputs, which
// the service's config does not hold, so the graph has no cycle.
func TestOAuthOnRunApp(t *testing.T) {
	s := shop()
	for _, env := range s.Environments {
		env.Domain, env.DNS = "", nil
	}
	services := stacktest.AcmeShop()
	for i := range services {
		if services[i].Name == "shop-api" {
			services[i].Identity, services[i].OAuth = true, true
		}
	}
	env := resolve(t, assemble(t), s, services, "Staging")
	wantJSON(t, "public address", env.Deployable("shop-api").PublicAddress, `{"$output":{"resource":"shop-api.service","name":"uri"}}`)
	for _, b := range env.Deployable("shop-api").Bindings {
		if b.IdentityOf == "shop-api" {
			t.Errorf("identity config = %s, want none", mustJSON(t, b.Value))
		}
	}
}

// TestExposedWithoutDomain checks that an exposed server in an environment
// without a domain is reached at its run.app URL: it takes all traffic,
// and there is no load balancer and no record.
func TestExposedWithoutDomain(t *testing.T) {
	s := shop()
	for _, env := range s.Environments {
		env.Domain, env.DNS = "", nil
	}
	env := resolve(t, assemble(t), s, stacktest.AcmeShop(), "Staging")
	callee := node(t, env, "shop-api.service").Properties
	if callee["ingress"] != "INGRESS_TRAFFIC_ALL" || callee["invokerIamDisabled"] != true {
		t.Errorf("shop-api takes %v with invokerIamDisabled %v, want all traffic with the check off", callee["ingress"], callee["invokerIamDisabled"])
	}
	if ids := ownedBy(env, "shop-api"); slices.Contains(ids, "shop-api.forwarding-rule") || env.DNS != nil {
		t.Errorf("shop-api has %v and DNS %+v without a domain", ids, env.DNS)
	}
}

// TestHTTPConnectorSelfCall checks a server that serves both APIs: its
// call to shop-api, which it serves itself, stays on loopback with no
// grant, no credential and no VPC egress. shop-orders' job runs apart from
// the server, so its call to shop-api reaches the server's run.app URL
// through the VPC, with the invoker role and an ID token (D52).
func TestHTTPConnectorSelfCall(t *testing.T) {
	s := shop()
	s.Expose = nil
	s.Deployables = []*ir.DeployableDecl{{
		Name:   "Backend",
		Kind:   ir.DeployableServer,
		Serves: []ir.ServiceRef{stacktest.ShopAPI, stacktest.ShopOrders},
	}}
	for _, env := range s.Environments {
		env.Domain, env.DNS = "", nil
		for _, set := range env.Settings {
			if set.Of.Deployable == "Orders" {
				set.Of = ir.DeployableRef{Deployable: "Backend"}
			}
		}
	}
	env := resolve(t, assemble(t), s, stacktest.AcmeShop(), "Staging")
	wantJSON(t, "self endpoint", binding(t, env, "Backend", "SHOP_API_SERVICE").Value, `{"url":"http://127.0.0.1:8080"}`)
	if ids := ownedBy(env, "http:Backend->shop-api"); len(ids) > 0 {
		t.Errorf("the self edge produces %v", ids)
	}
	if got := strings.Join(node(t, env, "network").Owners, ", "); got != "shop-orders-fulfil-orders, shop-orders-ship-orders" {
		t.Errorf("the network's owners are %s, want the job and the worker alone: a server that calls only itself has no VPC", got)
	}
	wantJSON(t, "the job's endpoint", binding(t, env, "shop-orders-ship-orders", "SHOP_API_SERVICE").Value,
		`{"credential":{"audience":"//run.googleapis.com/projects/acme-staging/locations/us-east1/services/backend","headers":["Service-Authorization","X-Serverless-Authorization"],"source":"google-id-token"},"url":{"$output":{"resource":"Backend.service","name":"uri"}}}`)
	if got := strings.Join(ownedBy(env, "http:shop-orders-ship-orders->shop-api"), ", "); got != "shop-orders-ship-orders.run-invoker.Backend" {
		t.Errorf("the job's edge produces %s, want its invoker grant on Backend", got)
	}
}

// TestAccountIDLength checks that a server whose name makes a service
// account id GCP refuses fails to lower, before anything reaches GCP.
func TestAccountIDLength(t *testing.T) {
	s := shop()
	s.Deployables[0].Name = "OrdersFulfillmentAndInvoicingServer"
	for _, env := range s.Environments {
		for _, set := range env.Settings {
			if set.Of.Deployable == "Orders" {
				set.Of.Deployable = s.Deployables[0].Name
			}
		}
	}
	_, err := stack.Resolve(assemble(t), stack.Input{Stack: s, Services: stacktest.AcmeShop(), Environment: "Staging"})
	if err == nil || !strings.Contains(err.Error(), "GCP allows 30") {
		t.Fatalf("err = %v, want the service account id refused for its length", err)
	}
}

// TestIAMDatabaseUserLength checks that Cloud SQL IAM database users
// (<account>@<project>.iam) are checked against Postgres's 63-byte
// identifier limit for both workload accounts (plain and parameterized)
// and the stack's migrator account (D97).
func TestIAMDatabaseUserLength(t *testing.T) {
	reg := assemble(t)
	project30 := "a-thirty-character-gcp-project"
	if len(project30) != 30 {
		t.Fatalf("len(project30) = %d, want 30", len(project30))
	}
	withProject := func(s *ir.Stack, project string) *ir.Stack {
		for _, env := range s.Environments {
			if env.Values != nil {
				env.Values["project"] = project
			}
		}
		return s
	}

	t.Run("plain workload account at 63 bytes passes and past 63 refuses", func(t *testing.T) {
		renameOrders := func(name string) *ir.Stack {
			s := withProject(shop(), project30)
			s.Deployables[0].Name = name
			for _, env := range s.Environments {
				for _, set := range env.Settings {
					if set.Of.Deployable == "Orders" {
						set.Of.Deployable = name
					}
				}
			}
			return s
		}
		// 28-char account + "@" + 30-char project + ".iam" = 63 bytes.
		ok28 := strings.Repeat("o", 28)
		if _, err := stack.Resolve(reg, stack.Input{Stack: renameOrders(ok28), Services: stacktest.AcmeShop(), Environment: "Staging"}); err != nil {
			t.Fatalf("63-byte workload IAM user failed: %v", err)
		}
		// 29-char account + "@" + 30-char project + ".iam" = 64 bytes.
		bad29 := strings.Repeat("o", 29)
		_, err := stack.Resolve(reg, stack.Input{Stack: renameOrders(bad29), Services: stacktest.AcmeShop(), Environment: "Staging"})
		if err == nil || !strings.Contains(err.Error(), bad29) || !strings.Contains(err.Error(), project30) || !strings.Contains(err.Error(), "Postgres allows at most 63") {
			t.Fatalf("64-byte workload IAM user err = %v, want refusal naming account, project and 63-byte Postgres limit", err)
		}
	})

	t.Run("shortened 30-char job account in 30-char project refuses", func(t *testing.T) {
		s := withProject(shop(), project30)
		_, err := stack.Resolve(reg, stack.Input{Stack: s, Services: longNamesShop(), Environment: "Staging"})
		if err == nil || !strings.Contains(err.Error(), project30) || !strings.Contains(err.Error(), "Postgres allows at most 63") {
			t.Fatalf("65-byte shortened job IAM user err = %v, want refusal naming project and 63-byte Postgres limit", err)
		}
	})

	t.Run("parameterized workload account leaves room within 63 bytes", func(t *testing.T) {
		// In Preview (parameter pr), shop-orders-fulfil-orders (25 chars) + "-pr" (3) = 28 literal chars.
		// With a 24-char project: 28 + 1 + 24 + 4 = 57 literal bytes; 57 + 6 = 63 (ok).
		project24 := "a-24-char-gcp-project-id"
		if len(project24) != 24 {
			t.Fatalf("len(project24) = %d, want 24", len(project24))
		}
		if _, err := stack.Resolve(reg, stack.Input{Stack: withProject(shop(), project24), Services: stacktest.AcmeShop(), Environment: "Preview"}); err != nil {
			t.Fatalf("57-byte parameterized workload IAM user (63 with room) failed: %v", err)
		}
		// With a 25-char project: 28 + 1 + 25 + 4 = 58 literal bytes; 58 + 6 = 64 > 63 (refused).
		project25 := "a-25-char-gcp-project-id0"
		if len(project25) != 25 {
			t.Fatalf("len(project25) = %d, want 25", len(project25))
		}
		_, err := stack.Resolve(reg, stack.Input{Stack: withProject(shop(), project25), Services: stacktest.AcmeShop(), Environment: "Preview"})
		if err == nil || !strings.Contains(err.Error(), "shop-orders-fulfil-orders-pr<pr>") || !strings.Contains(err.Error(), project25) || !strings.Contains(err.Error(), "Postgres allows at most 63") {
			t.Fatalf("58-byte parameterized workload IAM user err = %v, want refusal naming account, project and 63-byte Postgres limit", err)
		}
	})

	t.Run("migrator user at 63 bytes passes and past 63 refuses", func(t *testing.T) {
		// 19-char stack -> accountID(..., "migrator") is 28 chars -> 28 + 1 + 30 + 4 = 63 bytes.
		sOK := withProject(shop(), project30)
		sOK.Name = strings.Repeat("s", 19)
		if _, err := stack.Resolve(reg, stack.Input{Stack: sOK, Services: stacktest.AcmeShop(), Environment: "Staging"}); err != nil {
			t.Fatalf("63-byte migrator IAM user failed: %v", err)
		}
		// Long stack shortens to 21 chars + "-migrator" = 30 chars -> 30 + 1 + 30 + 4 = 65 bytes.
		sBad := withProject(shop(), project30)
		sBad.Name = "FinancesProductionStackOfTheHousehold"
		_, err := stack.Resolve(reg, stack.Input{Stack: sBad, Services: stacktest.AcmeShop(), Environment: "Staging"})
		if err == nil || !strings.Contains(err.Error(), "-migrator") || !strings.Contains(err.Error(), project30) || !strings.Contains(err.Error(), "Postgres allows at most 63") {
			t.Fatalf("65-byte migrator IAM user err = %v, want refusal naming migrator account, project and 63-byte Postgres limit", err)
		}
	})
}
