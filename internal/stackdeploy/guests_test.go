package stackdeploy_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/generator"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/internal/stackdeploy"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
	"github.com/parable-work/superschematic/stack/stacktest"
)

// A mixed environment (D63, issue #643): GuestShop on the fake target,
// with shop-storefront, shop-pricing and pricing-db on the guest provider's
// platforms, which a second target, the guest's, serves.

const guestToken = "guest-token-value"

// guestFixture is the fixture over the fake target and the guest's.
type guestFixture struct {
	*fixture
	guest *stacktest.GuestExtension
}

func newGuestFixture(t *testing.T) *guestFixture {
	t.Helper()
	ext, guest := &stacktest.Extension{}, &stacktest.GuestExtension{}
	reg, err := generator.Assemble(registry.DefaultNaming(), ext, guest)
	if err != nil {
		t.Fatal(err)
	}
	return &guestFixture{fixture: &fixture{reg: reg, ext: ext, log: &bytes.Buffer{}}, guest: guest}
}

// guestEnv resolves an environment of GuestShop.
func (f *guestFixture) guestEnv(t *testing.T, name string) *ir.ResolvedEnvironment {
	t.Helper()
	s, services := stacktest.GuestShop()
	return f.resolve(t, s, services, name)
}

// ready stores every value a deploy of env reads: the application secret
// in both targets' stores, since shop-api and Orders read it on the fake
// target and shop-pricing on the guest's, and the DNS platform's and the
// guest provider's tokens in the fake target's store, beside each other.
func (f *guestFixture) ready(t *testing.T, env *ir.ResolvedEnvironment) {
	t.Helper()
	f.fixture.ready(t, env)
	f.setSecret(t, env, guestTokenSecret(env), guestToken)
	if err := f.guest.Secrets.Set(context.Background(), env, "PaymentsSecrets.STRIPE_KEY", []byte("sk_test_value")); err != nil {
		t.Fatal(err)
	}
}

func guestTokenSecret(env *ir.ResolvedEnvironment) string {
	return stacktest.GuestTokenSecret(registry.StackEnvironment{Stack: env.Stack, Name: env.Environment})
}

// publishBundles keeps a bundle of each guest server in the guest's store,
// as an earlier build would have, and returns their digests.
func (f *guestFixture) publishBundles(t *testing.T, env *ir.ResolvedEnvironment) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, name := range []string{stacktest.ShopPricing.Name, stacktest.StorefrontServer} {
		dir := t.TempDir()
		for _, file := range stacktest.BundleFiles {
			if err := os.WriteFile(filepath.Join(dir, file), []byte(name+" "+file+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		files, err := stackdeploy.DigestBundle(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.guest.Bundles.Publish(context.Background(), registry.Run{Environment: env}, name, dir, files.Digest); err != nil {
			t.Fatal(err)
		}
		out[name] = files.Digest
	}
	return out
}

// guestPlanner plans shop-db in Postgres and pricing-db in SQLite to the
// models of version to.
func guestPlanner(to int) stackdeploy.Planner {
	return func(service, dialect string, from json.RawMessage) (*stackdeploy.DatabasePlan, error) {
		var fromModel *sqlmigrate.Model
		if len(from) > 0 {
			fromModel = &sqlmigrate.Model{}
			if err := json.Unmarshal(from, fromModel); err != nil {
				return nil, err
			}
		}
		toModel := model(to)
		toModel.Service, toModel.Dialect = service, sqlmigrate.Dialect(dialect)
		plan, err := sqlmigrate.Diff(fromModel, toModel, sqlmigrate.Options{})
		if err != nil {
			return nil, err
		}
		return stackdeploy.PlanOf(plan)
	}
}

// TestAMixedEnvironmentResolvesItsGuest: GuestShop's Staging names its
// guest provider, the target that serves it, its deployables and the token
// its platforms read; the generic connector joins the two providers' http
// edges and the guest's own connector its sql edge. Production resolves
// though pricing-db is not highly available, since the fake target's
// production-ha rule judges its own nodes alone; and the guest target's
// rules judge only the guest's, so a guest server that is not exposed is
// refused by the guest's rule and by no other.
func TestAMixedEnvironmentResolvesItsGuest(t *testing.T) {
	f := newGuestFixture(t)
	fake, _ := f.reg.Target(stacktest.Target)
	if got := f.reg.TargetProvider(fake); got != stacktest.Provider {
		t.Errorf("the fake target's provider = %q", got)
	}
	if target, ok := f.reg.ProviderTarget(stacktest.GuestProvider); !ok || target.Name != stacktest.GuestTarget {
		t.Errorf("the guest provider's target = %q, %v", target.Name, ok)
	}
	if _, ok := f.reg.ProviderTarget("elsewhere"); ok {
		t.Error("a provider no target has has a target")
	}

	env := f.guestEnv(t, "Staging")
	if len(env.Guests) != 1 {
		t.Fatalf("guests = %s", mustJSON(t, env.Guests))
	}
	want := `{"provider":"fake-guest","target":"fake-guest","deployables":["pricing-db","shop-pricing","shop-storefront"],` +
		`"credentials":[{"secret":"GuestShop-fake-guest-api-token","env":"FAKE_GUEST_API_TOKEN","description":"An API token of the fake guest provider's account"}]}`
	if got := mustJSON(t, env.Guests[0]); got != want {
		t.Errorf("guest = %s\nwant %s", got, want)
	}
	for edge, connector := range map[string]string{
		"http:Orders->shop-pricing":                          stack.GenericHTTPConnector,
		"http:shop-storefront->shop-api":                     stack.GenericHTTPConnector,
		"sql:shop-pricing->pricing-db":                       stacktest.GuestSQLConnector,
		"http:Orders->shop-api":                              stacktest.HTTPConnector,
		"http:" + stacktest.ShipOrdersJob + "->shop-pricing": stack.GenericHTTPConnector,
	} {
		i := slices.IndexFunc(env.Edges, func(e *ir.Edge) bool { return e.ID == edge })
		if i < 0 || env.Edges[i].Connector != connector {
			t.Errorf("edge %s: want connector %s; edges %s", edge, connector, mustJSON(t, env.Edges))
		}
	}
	if got := stackdeploy.CredentialsOf(env); len(got) != 2 || got[1].Secret != guestTokenSecret(env) || got[1].Env != stacktest.GuestTokenEnv {
		t.Errorf("CredentialsOf = %+v, want the DNS platform's token and the guest's", got)
	}

	production := f.guestEnv(t, "Production")
	if res := production.Resources.Resource("pricing-db.instance"); res == nil || res.Properties["highAvailability"] != false {
		t.Errorf("Production's pricing-db instance = %s", mustJSON(t, res))
	}

	s, services := stacktest.GuestShop()
	s.Expose = slices.DeleteFunc(s.Expose, func(r ir.DeployableRef) bool { return r.Service != nil && r.Service.Name == stacktest.StorefrontServer })
	_, err := stack.Resolve(f.reg, stack.Input{Stack: s, Services: services, Environment: "Staging"})
	var errs *stack.Errors
	if !errors.As(err, &errs) || len(errs.List) != 1 ||
		errs.List[0].Message != "target fake-guest policy guest-servers-exposed (guest provider fake-guest): server shop-storefront is not exposed" {
		t.Errorf("an unexposed guest server = %v", err)
	}
}

// TestDeployDrivesEachProvidersSeams deploys GuestShop's Staging: one
// program applies both providers' nodes with both tokens in its
// environment; the guest's bundles come from the guest target's store, its
// database migrates through the guest target's runner, which is readied
// first, and each of those calls carries the guest's token, read from the
// fake target's store, while the fake target's seams see none of the
// guest's deployables. The application secret must have a value in both
// stores.
func TestDeployDrivesEachProvidersSeams(t *testing.T) {
	f := newGuestFixture(t)
	env := f.guestEnv(t, "Staging")
	f.ready(t, env)
	bundles := f.publishBundles(t, env)
	from := len(f.ext.Provisioner.Calls())

	m, err := stackdeploy.Deploy(context.Background(), stackdeploy.DeployOptions{
		Options: f.options(t, env, nil), Images: images(1), Bundles: bundles, Planner: guestPlanner(1), Now: fixedNow,
	})
	if err != nil {
		t.Fatalf("deploy: %v\n%s", err, f.log)
	}

	if got := f.ext.Provisioner.Env(); got[stacktest.GuestTokenEnv] != guestToken || got[dnsToken.Env] != "dns-token-value" {
		t.Errorf("the provisioner's environment = %v, want both tokens", got)
	}
	home := strings.Join(f.calls(from), "\n")
	for _, call := range []string{"migrate expand shop-db", "apply infrastructure", "apply exposure"} {
		if !strings.Contains(home, call) {
			t.Errorf("the fake target's log has no %q:\n%s", call, home)
		}
	}
	// The one program applies the guest's nodes beside the fake target's.
	if !strings.Contains(home, "pricing-db.instance") || !strings.Contains(home, "shop-pricing.script") {
		t.Errorf("the program did not apply the guest's nodes:\n%s", home)
	}
	if strings.Contains(home, "migrate expand pricing-db") || strings.Contains(home, "bundle") {
		t.Errorf("the fake target's seams were handed a guest's deployable:\n%s", home)
	}
	guest := strings.Join(f.guest.Log.Calls(), "\n")
	for _, call := range []string{
		"fetch bundle shop-pricing: " + bundles["shop-pricing"],
		"fetch bundle shop-storefront: " + bundles["shop-storefront"],
		"migrate expand pricing-db: pricing-db",
	} {
		if !strings.Contains(guest, call) {
			t.Errorf("the guest target's log has no %q:\n%s", call, guest)
		}
	}
	if strings.Contains(guest, "shop-db") {
		t.Errorf("the guest target's runner migrated the fake target's database:\n%s", guest)
	}
	tokens := f.guest.Tokens()
	if len(tokens) == 0 || !strings.HasPrefix(tokens[0], "prepare migrations") {
		t.Errorf("the guest's runner was not readied first: %v", tokens)
	}
	for _, call := range tokens {
		if !strings.HasSuffix(call, ": "+guestToken) {
			t.Errorf("a call of the guest target's seams saw %q, want the guest's token", call)
		}
	}
	if got := strings.Join(f.guest.Migrations.Prepared, ","); got != "Staging" {
		t.Errorf("the guest's runner was readied for %q", got)
	}
	if m.Bundles["shop-pricing"] == nil || m.Bundles["shop-pricing"].Digest != bundles["shop-pricing"] {
		t.Errorf("the manifest records shop-pricing's bundle as %+v", m.Bundles["shop-pricing"])
	}
	if applied := m.Databases["pricing-db"]["pricing-db"]; applied == nil || applied.Dialect != "sqlite" {
		t.Errorf("the manifest records pricing-db as %+v", applied)
	}
	if script := f.ext.Provisioner.Rendered().Resources.Resource("shop-pricing.script"); script == nil {
		t.Errorf("the program has no script for shop-pricing")
	}

	t.Run("a secret the guest's store lacks", func(t *testing.T) {
		f := newGuestFixture(t)
		env := f.guestEnv(t, "Staging")
		f.fixture.ready(t, env)
		f.setSecret(t, env, guestTokenSecret(env), guestToken)
		_, err := stackdeploy.Deploy(context.Background(), stackdeploy.DeployOptions{
			Options: f.options(t, env, nil), Images: images(1), Bundles: f.publishBundles(t, env), Planner: guestPlanner(1), Now: fixedNow,
		})
		if err == nil || !strings.Contains(err.Error(), "secret PaymentsSecrets.STRIPE_KEY has no value") {
			t.Errorf("a deploy whose guest store lacks the secret = %v", err)
		}
	})

	t.Run("a guest target this binary does not link", func(t *testing.T) {
		data, err := stack.Marshal(env)
		if err != nil {
			t.Fatal(err)
		}
		unlinked, err := stack.Unmarshal(data)
		if err != nil {
			t.Fatal(err)
		}
		unlinked.Guests[0].Target = "elsewhere"
		_, err = stackdeploy.Deploy(context.Background(), stackdeploy.DeployOptions{
			Options: f.options(t, unlinked, nil), Images: images(1), Bundles: bundles, Planner: guestPlanner(1), Now: fixedNow,
		})
		if err == nil || !strings.Contains(err.Error(), "places pricing-db, shop-pricing, shop-storefront on provider fake-guest, whose target elsewhere this binary does not link") {
			t.Errorf("a deploy with an unlinked guest target = %v", err)
		}
	})
}

// TestDeployPublishesAGuestsSite deploys GuestSiteShop's Staging, whose
// site shop-web is on the guest provider's site platform: the deploy
// builds it as any site, and publishes its files and its config, shop-api's
// public address on the fake target, through the guest target's publisher,
// with the guest's token; it fetches them back from there to place beside
// the program, and the fake target's publisher sees none of it. A build
// uploads the site's files through the guest target too.
func TestDeployPublishesAGuestsSite(t *testing.T) {
	f := newGuestFixture(t)
	s, services := stacktest.GuestSiteShop()
	env := f.resolve(t, s, services, "Staging")
	if i := slices.IndexFunc(env.Edges, func(e *ir.Edge) bool { return e.ID == "site:shop-web->shop-api" }); i < 0 || env.Edges[i].Connector != stack.GenericSiteConnector {
		t.Fatalf("shop-web's edge to shop-api: %s", mustJSON(t, env.Edges))
	}
	if !slices.Contains(env.Guests[0].Deployables, "shop-web") {
		t.Fatalf("the guest's deployables are %v", env.Guests[0].Deployables)
	}
	f.ready(t, env)
	bundles := f.publishBundles(t, env)
	src := newSiteSources(t)
	program := t.TempDir()
	from := len(f.ext.Provisioner.Calls())
	o := f.options(t, env, nil)
	o.Dir = program
	m, err := stackdeploy.Deploy(context.Background(), stackdeploy.DeployOptions{
		Options: o, Images: images(1), Bundles: bundles, Sources: src.sources(), Planner: guestPlanner(1), Now: fixedNow,
	})
	if err != nil {
		t.Fatalf("deploy: %v\n%s", err, f.log)
	}
	digest := m.Sites["shop-web"]
	if !strings.HasPrefix(digest, "sha256:") {
		t.Fatalf("the manifest records the site's files as %q", digest)
	}
	guest := strings.Join(f.guest.Log.Calls(), "\n")
	publish := `publish site shop-web: ` + digest + `, upload 2 files, config {"apis":{"shop-api":{"url":"https://shop-api.staging.acme.dev"}}}`
	if !strings.Contains(guest, publish) {
		t.Errorf("the guest target did not publish the site:\n%s", guest)
	}
	if home := strings.Join(f.calls(from), "\n"); strings.Contains(home, "site shop-web") {
		t.Errorf("the fake target's publisher was handed the guest's site:\n%s", home)
	}
	if !slices.Contains(f.guest.Tokens(), "publish site shop-web: "+guestToken) {
		t.Errorf("the guest's publish did not carry its token: %v", f.guest.Tokens())
	}
	if got := strings.Join(f.guest.Sites.Files("shop-web", digest), ","); got != "assets/app.js,index.html" {
		t.Errorf("the guest holds files %s", got)
	}
	site := f.ext.Provisioner.Rendered().Resources.Resource("shop-web.site")
	if want := "/" + strings.TrimPrefix(digest, "sha256:") + "/"; site == nil || site.Properties["prefix"] != want {
		t.Errorf("the rendered site = %s, want it to serve from %s", mustJSON(t, site), want)
	}
	if data, err := os.ReadFile(filepath.Join(program, ir.ArtifactsDir, "shop-web", strings.TrimPrefix(digest, "sha256:"), "index.html")); err != nil || string(data) != "<main>v1</main>" {
		t.Errorf("the placed index.html holds %q, %v", data, err)
	}

	// A rollback with --site fetches the files from the guest's store.
	again, err := stackdeploy.Deploy(context.Background(), stackdeploy.DeployOptions{
		Options: o, Images: images(1), Bundles: bundles, Sites: map[string]string{"shop-web": digest}, Planner: guestPlanner(1), Now: fixedNow,
	})
	if err != nil || again.Sites["shop-web"] != digest {
		t.Fatalf("a deploy with --site: %v\n%s", err, f.log)
	}
	if !slices.Contains(f.guest.Tokens(), "fetch site shop-web: "+guestToken) {
		t.Errorf("the deploy did not fetch the site from the guest's store: %v", f.guest.Tokens())
	}

	src.page = "<main>v2</main>"
	result, err := stackdeploy.Build(context.Background(), stackdeploy.BuildOptions{Options: f.options(t, env, nil), Sources: *src.sources(), Deployables: []string{"shop-web"}})
	if err != nil {
		t.Fatalf("build: %v\n%s", err, f.log)
	}
	built := result.Sites["shop-web"]
	if built == "" || built == digest {
		t.Fatalf("the build made site files %q", built)
	}
	if guest := strings.Join(f.guest.Log.Calls(), "\n"); !strings.Contains(guest, "publish site shop-web: "+built+", upload 2 files") {
		t.Errorf("the build did not upload the site through the guest target:\n%s", guest)
	}
}

// TestRunQueueReachesAGuestsDatabase: `stack queue` on pricing-db, the
// guest provider's database, runs through the guest target's queue runner
// with the guest's token, and the fake target's runner sees nothing.
func TestRunQueueReachesAGuestsDatabase(t *testing.T) {
	f := newGuestFixture(t)
	env := f.guestEnv(t, "Staging")
	f.ready(t, env)
	ctx := context.Background()
	if _, err := stackdeploy.Deploy(ctx, stackdeploy.DeployOptions{
		Options: f.options(t, env, nil), Images: images(1), Bundles: f.publishBundles(t, env), Planner: guestPlanner(1), Now: fixedNow,
	}); err != nil {
		t.Fatalf("deploy: %v\n%s", err, f.log)
	}
	doc := []byte(`{"version": 1, "service": "pricing-db", "queue": "PriceChanged", "operation": "dead", "limit": 10}`)
	out, err := stackdeploy.RunQueue(ctx, stackdeploy.RunQueueOptions{Options: f.options(t, env, nil), Database: "pricing-db", Service: "pricing-db", Document: doc})
	if err != nil {
		t.Fatalf("stack queue: %v\n%s", err, f.log)
	}
	if !strings.Contains(string(out), `"total": 0`) {
		t.Errorf("the result is %s", out)
	}
	if docs := f.guest.Queues.Documents(); len(docs) != 1 || string(docs[0]) != string(doc) {
		t.Errorf("the guest's runner was handed %q", docs)
	}
	if len(f.ext.Queues.Documents()) != 0 {
		t.Errorf("the fake target's runner was handed %q", f.ext.Queues.Documents())
	}
	if !slices.Contains(f.guest.Tokens(), "queue pricing-db: "+guestToken) {
		t.Errorf("the guest's runner did not see its token: %v", f.guest.Tokens())
	}
}

// TestSetSecretsStoresInEachReadersTarget: `stack secrets set` stores an
// application secret in the store of each target its readers are on, and
// the guest's token, a credential, in the environment's target's store
// alone; with every value set, nothing is asked.
func TestSetSecretsStoresInEachReadersTarget(t *testing.T) {
	f := newGuestFixture(t)
	env := f.guestEnv(t, "Staging")
	term := &terminal{answers: []string{"sk_new", "dns-token-value", guestToken}}
	stored, err := stackdeploy.SetSecrets(context.Background(), stackdeploy.SecretsOptions{Options: f.options(t, env, nil), Prompter: term})
	if err != nil {
		t.Fatalf("secrets set: %v\n%s", err, f.log)
	}
	if got, want := strings.Join(stored, ","), "PaymentsSecrets.STRIPE_KEY,"+dnsToken.Secret+","+guestTokenSecret(env); got != want {
		t.Errorf("stored %s, want %s", got, want)
	}
	ctx := context.Background()
	for _, store := range []registry.SecretStore{f.ext.Secrets, f.guest.Secrets} {
		if value, err := store.Get(ctx, env, "PaymentsSecrets.STRIPE_KEY"); err != nil || string(value) != "sk_new" {
			t.Errorf("a store holds the secret as %q, %v", value, err)
		}
	}
	if value, err := f.ext.Secrets.Get(ctx, env, guestTokenSecret(env)); err != nil || string(value) != guestToken {
		t.Errorf("the fake target's store holds the guest's token as %q, %v", value, err)
	}
	if ok, _ := f.guest.Secrets.Exists(ctx, env, guestTokenSecret(env)); ok {
		t.Error("the guest's store holds its token, which only the environment's target's store keeps")
	}
	if !strings.Contains(f.log.String(), "stored a value of PaymentsSecrets.STRIPE_KEY in target fake-guest") {
		t.Errorf("the log does not say the secret went to the guest's store:\n%s", f.log)
	}

	again, err := stackdeploy.SetSecrets(ctx, stackdeploy.SecretsOptions{Options: f.options(t, env, nil), Prompter: &terminal{}})
	if err != nil || len(again) != 0 {
		t.Errorf("a second secrets set stored %v, %v", again, err)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestDestroyReadiesEachGuest: stack destroy of GuestShop's Staging has
// the fake target's DestroyPreparer ready the run, then the guest
// target's, with the guest's token in the run, before the one program is
// destroyed; the guest's failure stops the destroy, as the target's does
// (D63, issue #643; D64).
func TestDestroyReadiesEachGuest(t *testing.T) {
	f := newGuestFixture(t)
	env := f.guestEnv(t, "Staging")
	f.ready(t, env)
	if _, err := stackdeploy.Deploy(context.Background(), stackdeploy.DeployOptions{
		Options: f.options(t, env, nil), Images: images(1), Bundles: f.publishBundles(t, env), Planner: guestPlanner(1), Now: fixedNow,
	}); err != nil {
		t.Fatalf("deploy: %v\n%s", err, f.log)
	}

	f.guest.PreDestroy.Fail = errors.New("the bucket is not empty")
	from := len(f.ext.Provisioner.Calls())
	err := stackdeploy.Destroy(context.Background(), f.options(t, env, nil))
	if err == nil || err.Error() != "ready Staging for its destroy on guest provider fake-guest (target fake-guest): the bucket is not empty" {
		t.Fatalf("destroy = %v", err)
	}
	if calls := f.calls(from); !slices.Contains(calls, "prepare destroy Staging") || slices.Contains(calls, "destroy Staging") {
		t.Errorf("the fake target's log after a guest's failed preparation = %v", calls)
	}
	if _, err := f.ext.State.ReadManifest(context.Background(), registry.Run{Environment: env}); err != nil {
		t.Errorf("a guest's failed preparation removed the manifest: %v", err)
	}

	f.guest.PreDestroy.Fail = nil
	f.log.Reset()
	from, guestFrom := len(f.ext.Provisioner.Calls()), len(f.guest.Log.Calls())
	if err := stackdeploy.Destroy(context.Background(), f.options(t, env, nil)); err != nil {
		t.Fatalf("destroy: %v\n%s", err, f.log)
	}
	calls := f.calls(from)
	if got := strings.Join(calls[len(calls)-2:], "; "); got != "prepare destroy Staging; destroy Staging" {
		t.Errorf("the fake target's log ends %s, want its preparation then the destroy", got)
	}
	// The destroy fetches the guest's bundles it renders the program with,
	// then readies the guest.
	if got := f.guest.Log.Calls()[guestFrom:]; len(got) != 3 || got[2] != "prepare destroy Staging" || !strings.HasPrefix(got[0], "fetch bundle ") {
		t.Errorf("the guest target's log = %v, want its bundles fetched, then its preparation", got)
	}
	if tokens := f.guest.Tokens(); tokens[len(tokens)-1] != "prepare destroy: "+guestToken {
		t.Errorf("the guest's preparation saw %v, want the guest's token", tokens)
	}
	log := f.log.String()
	home, guest := strings.Index(log, "ready Staging for its destroy\n"), strings.Index(log, "ready Staging for its destroy on guest provider fake-guest (target fake-guest)")
	if home < 0 || guest < home {
		t.Errorf("the destroy did not ready the fake target, then the guest's:\n%s", log)
	}
}
