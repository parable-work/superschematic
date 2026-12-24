package gcp_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
	"github.com/parable-work/superschematic/stack/resname"
	"github.com/parable-work/superschematic/stack/stacktest"

	"github.com/parable-work/superschematic/extensions/gcp"
)

// oneProject is the shop of TestGolden, with a site, a memory store, a
// job, a bucket and a scaled worker, whose Production is in Staging's
// project. names is each environment's resourceNames, left out when empty.
func oneProject(names map[string]string) *ir.Stack {
	s := withCacheSettings(stacktest.WithJobOnDeploy(stacktest.WithSite(shop()), "Staging"))
	s.Environment("Production").Values["project"] = "acme-staging"
	for env, value := range names {
		e := s.Environment(env)
		if e.Values == nil {
			e.Values = map[string]any{}
		}
		e.Values["resourceNames"] = value
	}
	return s
}

// nameProperties are the properties that hold a resource's name on Google
// Cloud.
var nameProperties = []string{"name", "accountId", "secretId", "instanceId"}

// literalNames maps each resource env makes, by type, region and name, to
// its node, leaving out what it inherits, a name another node gives, and a
// database or a user, whose name is its instance's.
func literalNames(t *testing.T, env *ir.ResolvedEnvironment) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, res := range env.Resources.Resources {
		if res.Inherited || res.Properties["instance"] != nil {
			continue
		}
		for _, property := range nameProperties {
			name := res.Properties[property]
			if name == nil {
				continue
			}
			if outputs, _ := ir.ValueRefs(name); len(outputs) > 0 {
				continue
			}
			out[mustJSON(t, []any{res.Type, res.Properties["region"], res.Properties["location"], name})] = res.ID
		}
	}
	return out
}

// shared are the nodes two environments give one name, sorted.
func shared(t *testing.T, a, b *ir.ResolvedEnvironment) []string {
	t.Helper()
	of := literalNames(t, b)
	var out []string
	for key, id := range literalNames(t, a) {
		if _, ok := of[key]; ok {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// conflictsOf are the target's conflicts of each pair of envs.
func conflictsOf(t *testing.T, reg *registry.Registry, envs []*ir.ResolvedEnvironment) []string {
	t.Helper()
	target, ok := reg.Target(gcp.Target)
	if !ok || target.Conflicts == nil {
		t.Fatal("the gcp target finds no conflicts")
	}
	var out []string
	for i, a := range envs {
		for _, b := range envs[i+1:] {
			out = append(out, target.Conflicts(a, b)...)
		}
	}
	return out
}

// TestTwoEnvironmentsInOneProject resolves two environments of the shop in
// one project. By default every resource is named after its deployable or
// the stack, so each is in both under one name. With resourceNames
// environment on either of them, or on both, none is.
func TestTwoEnvironmentsInOneProject(t *testing.T) {
	reg := assemble(t)
	services := withCache(stacktest.SiteShop())
	s := oneProject(nil)
	staging, production := resolve(t, reg, s, services, "Staging"), resolve(t, reg, s, services, "Production")
	got := shared(t, staging, production)
	for _, id := range []string{
		"shop-api.account", "shop-api.service", "shop-api.url-map", "shop-api.certificate-map",
		"shop-orders-ship-orders.job", "shop-db.instance", "shop-media.bucket",
		"shop-web.bucket", "shop-web.url-map", "shop-cache.instance", "network", "network.router",
		"secret.PaymentsSecrets.STRIPE_KEY",
	} {
		if !slices.Contains(got, id) {
			t.Errorf("Staging and Production do not share %s's name; they share %s", id, strings.Join(got, " "))
		}
	}
	for _, names := range []map[string]string{
		{"Staging": "environment"}, {"Production": "environment"},
		{"Staging": "environment", "Production": "environment"},
		{"Staging": "stack", "Production": "environment"},
	} {
		s := oneProject(names)
		staging, production := resolve(t, reg, s, services, "Staging"), resolve(t, reg, s, services, "Production")
		if got := shared(t, staging, production); len(got) > 0 {
			t.Errorf("with %v, Staging and Production share the names of %s", names, strings.Join(got, " "))
		}
		if got := conflictsOf(t, reg, []*ir.ResolvedEnvironment{staging, production}); len(got) > 0 {
			t.Errorf("with %v, the conflicts are %q", names, got)
		}
	}
}

// TestResourceNamesEnvironment: the environment's name in each name, and
// where it is not: a host under the environment's own domain. stack is the
// default, spelled out.
func TestResourceNamesEnvironment(t *testing.T) {
	reg := assemble(t)
	services := withCache(stacktest.SiteShop())
	env := resolve(t, reg, oneProject(map[string]string{"Staging": "environment"}), services, "Staging")
	for id, want := range map[string]struct{ property, name string }{
		"shop-api.account":                  {"accountId", "shop-api-staging"},
		"shop-api.service":                  {"name", "shop-api-staging"},
		"orders.service":                    {"name", "orders-staging"},
		"shop-api.url-map":                  {"name", "shop-api-staging-lb"},
		"shop-db.instance":                  {"name", "shop-db-staging"},
		"shop-db.database.shop-db":          {"name", "shop_db_staging"},
		"shop-media.bucket":                 {"name", "acme-staging-shop-shop-media-staging"},
		"shop-web.bucket":                   {"name", "acme-staging-shop-web-staging"},
		"shop-web.url-map":                  {"name", "shop-web-staging-lb"},
		"shop-cache.instance":               {"instanceId", "acme-staging-shop-shop-cache-staging"},
		"network":                           {"name", "shop-staging"},
		"network.router":                    {"name", "shop-staging-egress"},
		"secret.PaymentsSecrets.STRIPE_KEY": {"secretId", "Shop-staging-PaymentsSecrets-STRIPE_KEY"},
	} {
		res := env.Resources.Resource(id)
		if res == nil {
			// A declared deployable's nodes are named as it is declared.
			res = env.Resources.Resource(strings.Replace(id, "orders.", "Orders.", 1))
		}
		if res == nil {
			t.Errorf("no node %s", id)
			continue
		}
		if got := res.Properties[want.property]; got != want.name {
			t.Errorf("%s's %s is %v, want %s", id, want.property, got, want.name)
		}
	}
	for id, want := range map[string]string{"shop-api": "https://shop-api.staging.acme.dev", "shop-web": "https://shop-web.staging.acme.dev"} {
		if got := env.Deployable(id).PublicAddress; got != want {
			t.Errorf("%s's public address is %v, want %s", id, got, want)
		}
	}
	plain := resolve(t, reg, oneProject(nil), services, "Staging")
	spelled := resolve(t, reg, oneProject(map[string]string{"Staging": "stack"}), services, "Staging")
	if mustJSON(t, plain.Resources) != mustJSON(t, spelled.Resources) {
		t.Error("resourceNames stack changes the resource graph")
	}
	s := oneProject(map[string]string{"Staging": "project"})
	if _, err := stack.Resolve(reg, stack.Input{Stack: s, Services: services, Environment: "Staging"}); err == nil || !strings.Contains(err.Error(), "resourceNames") {
		t.Errorf("resourceNames project: err = %v, want a refusal naming resourceNames", err)
	}
}

// TestResourceNamesInAMember: a member of a parameterized environment names
// what it inherits as its parent does, whether the parent, the member or
// both take the environment's name, and its own resources by its own.
func TestResourceNamesInAMember(t *testing.T) {
	reg := assemble(t)
	services := withCache(stacktest.SiteShop())
	for _, tc := range []struct {
		names   map[string]string
		service any
	}{
		{nil, resname.Join("shop-api-pr", ir.Parameter("pr"))},
		{map[string]string{"Staging": "environment"}, resname.Join("shop-api-preview-pr", ir.Parameter("pr"))},
		{map[string]string{"Preview": "environment"}, resname.Join("shop-api-preview-pr", ir.Parameter("pr"))},
		{map[string]string{"Staging": "environment", "Preview": "stack"}, resname.Join("shop-api-pr", ir.Parameter("pr"))},
	} {
		s := oneProject(tc.names)
		staging, preview := resolve(t, reg, s, services, "Staging"), resolve(t, reg, s, services, "Preview")
		if got := node(t, preview, "shop-api.service").Properties["name"]; mustJSON(t, got) != mustJSON(t, tc.service) {
			t.Errorf("with %v, Preview's shop-api is %s, want %s", tc.names, mustJSON(t, got), mustJSON(t, tc.service))
		}
		inherited := 0
		for _, res := range preview.Resources.Resources {
			if !res.Inherited {
				continue
			}
			parent := staging.Resources.Resource(res.ID)
			if parent == nil {
				t.Errorf("with %v, Preview inherits %s, which Staging does not make", tc.names, res.ID)
				continue
			}
			for _, property := range nameProperties {
				if got, want := mustJSON(t, res.Properties[property]), mustJSON(t, parent.Properties[property]); got != want {
					t.Errorf("with %v, Preview names %s's %s %s; Staging names it %s", tc.names, res.ID, property, got, want)
				}
			}
			inherited++
		}
		if inherited < 5 {
			t.Errorf("with %v, Preview inherits %d resources; the test compares too few", tc.names, inherited)
		}
		if got := conflictsOf(t, reg, []*ir.ResolvedEnvironment{staging, preview}); len(got) > 0 {
			t.Errorf("with %v, Staging and its member conflict: %q", tc.names, got)
		}
	}
}

// TestResourceNamesInANestedFamily: a parameterized environment that
// extends another shares the resources of the nearest one without
// parameters, under that one's names.
func TestResourceNamesInANestedFamily(t *testing.T) {
	reg := assemble(t)
	services := withCache(stacktest.SiteShop())
	s := oneProject(map[string]string{"Staging": "environment"})
	s.Environments = append(s.Environments, &ir.Environment{Name: "Branch", Extends: "Preview", Parameters: []string{"branch"}})
	branch := resolve(t, reg, s, services, "Branch")
	for id, want := range map[string]string{"shop-db.instance": "shop-db-staging", "network": "shop-staging"} {
		if res := node(t, branch, id); !res.Inherited || res.Properties["name"] != want {
			t.Errorf("Branch's %s is %v, inherited %v; want Staging's %s", id, res.Properties["name"], res.Inherited, want)
		}
	}
	wantJSON(t, "Branch's shop-api", node(t, branch, "shop-api.service").Properties["name"],
		mustJSON(t, resname.Join("shop-api-branch-pr", ir.Parameter("pr"), "-branch", ir.Parameter("branch"))))
}

// TestResourceNamesFit: a name the environment's makes too long shortens
// the deployable's part and keeps the environment's, a declared
// deployable's among them, and names stay apart.
func TestResourceNamesFit(t *testing.T) {
	reg := assemble(t)
	s := oneProject(map[string]string{"Staging": "environment", "Production": "environment"})
	s.Deployables[0].Name = "OrdersFulfillmentAndInvoicing"
	for _, e := range s.Environments {
		for _, settings := range e.Settings {
			if settings.Of.Deployable == "Orders" {
				settings.Of.Deployable = s.Deployables[0].Name
			}
		}
	}
	services := withCache(stacktest.SiteShop())
	names := map[string]bool{}
	for _, env := range []string{"Staging", "Production"} {
		resolved := resolve(t, reg, s, services, env)
		name, _ := node(t, resolved, "OrdersFulfillmentAndInvoicing.account").Properties["accountId"].(string)
		if len(name) > 30 || !strings.HasPrefix(name, "orders-") || !strings.HasSuffix(name, "-"+strings.ToLower(env)) {
			t.Errorf("%s's account is %q, want at most 30 characters that keep the environment's name", env, name)
		}
		names[name] = true
	}
	if len(names) != 2 {
		t.Errorf("the two environments share a name: %v", names)
	}
}

// TestConflicts: two environments that would make resources under one name
// in one project, or serve one host, are reported with the way out, and
// ones that do not are not.
func TestConflicts(t *testing.T) {
	reg := assemble(t)
	services := withCache(stacktest.SiteShop())
	all := func(s *ir.Stack) []*ir.ResolvedEnvironment {
		var out []*ir.ResolvedEnvironment
		for _, e := range s.Environments {
			out = append(out, resolve(t, reg, s, services, e.Name))
		}
		return out
	}
	apart := oneProject(nil)
	apart.Environment("Production").Values["project"] = "acme-prod"
	if got := conflictsOf(t, reg, all(apart)); len(got) > 0 {
		t.Errorf("environments in projects of their own conflict: %q", got)
	}
	got := conflictsOf(t, reg, all(oneProject(nil)))
	if len(got) != 1 {
		t.Fatalf("conflicts = %q, want one, of Staging and Production", got)
	}
	for _, want := range []string{
		"environments Staging and Production of stack Shop are both in project acme-staging",
		"Cloud Run service orders", " more;", `resourceNames: "environment"`, "a project of its own", "replaces its resources",
	} {
		if !strings.Contains(got[0], want) {
			t.Errorf("the conflict %q does not say %q", got[0], want)
		}
	}

	host := oneProject(map[string]string{"Production": "environment"})
	host.Environment("Production").Domain = "staging.acme.dev"
	host.Environment("Production").DNS = host.Environment("Staging").DNS
	if got := conflictsOf(t, reg, all(host)); len(got) != 1 || !strings.Contains(got[0], "a domain of its own") {
		t.Errorf("one domain: conflicts = %q, want one that asks for a domain of its own", got)
	}

	alike := oneProject(map[string]string{"Staging": "environment", "Production": "environment"})
	alike.Environment("Production").Name = "staging"
	if got := conflictsOf(t, reg, all(alike)); len(got) != 1 || !strings.Contains(got[0], "rename one of them") {
		t.Errorf("names that read alike: conflicts = %q, want one that asks to rename an environment", got)
	}
}

// TestSecretStoreReadsTheEnvironmentsNames: secrets are set and read under
// the name their graph node has, a member's under its parent's.
func TestSecretStoreReadsTheEnvironmentsNames(t *testing.T) {
	f := newDeployFixture(t, false)
	target, _ := f.reg.Target(gcp.Target)
	ctx := context.Background()
	services := withCache(stacktest.SiteShop())
	s := oneProject(map[string]string{"Staging": "environment"})
	const name = "Shop-staging-PaymentsSecrets-STRIPE_KEY"
	if _, err := f.cloud.EnsureSecret(ctx, "acme-staging", name); err != nil {
		t.Fatal(err)
	}
	for i, env := range []string{"Staging", "Preview"} {
		resolved := resolve(t, f.reg, s, services, env)
		value := fmt.Sprintf("value-%d", i)
		if err := target.Secrets.Set(ctx, resolved, "PaymentsSecrets.STRIPE_KEY", []byte(value)); err != nil {
			t.Fatalf("%s: %v", env, err)
		}
		if got, err := f.cloud.AccessSecret(ctx, "acme-staging", name); err != nil || string(got) != value {
			t.Errorf("%s set %s to %q, %v", env, name, got, err)
		}
	}
}
