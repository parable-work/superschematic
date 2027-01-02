package stackdeploy_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/stackdeploy"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/stacktest"
)

// staging is Staging's deploy order on the fake target, as the call log
// records it: infrastructure, shop-api's bucket in it (D54), the expand
// phase, the servers and shop-orders' job callee first, the contract phase,
// exposure.
var staging = []string{
	"render 22 nodes",
	"apply infrastructure: Orders.account, Orders.reads.PaymentsSecrets.STRIPE_KEY, Orders.sql.shop-db, secret.PaymentsSecrets.STRIPE_KEY, " +
		"shop-api.account, shop-api.reads.PaymentsSecrets.STRIPE_KEY, shop-api.sql.shop-db, shop-api.storage.shop-media, shop-db.database.shop-db, shop-db.instance, " +
		"shop-media.bucket, shop-orders-ship-orders.account, shop-orders-ship-orders.reads.PaymentsSecrets.STRIPE_KEY, shop-orders-ship-orders.sql.shop-db",
	"migrate expand shop-db: shop-db",
	"apply rollout 1: Orders.invokes.shop-api, shop-api.service, shop-orders-ship-orders.invokes.shop-api",
	"apply rollout 2: Orders.service, shop-orders-ship-orders.job, shop-orders-ship-orders.schedule",
	"migrate contract shop-db: shop-db",
	"apply exposure: dns.shop-api.1, shop-api.route",
}

func deployOptions(f *fixture, t *testing.T, env *ir.ResolvedEnvironment, params map[string]string, p *planner, imgs map[string]string) stackdeploy.DeployOptions {
	return stackdeploy.DeployOptions{
		Options:  f.options(t, env, params),
		Images:   imgs,
		Planner:  p.plan,
		Services: map[string]string{"shop-api": "sha256:api", "shop-db": "sha256:db"},
		Gate:     stackdeploy.Gate{Allow: []string{"destructive:table/product/column/name", "destructive:table/product/column/title"}},
		Now:      fixedNow,
	}
}

// TestDeployOrder deploys Staging twice: a first deploy from an empty
// database, which has only expand steps, then a change whose plan has
// both phases, around the rollout.
func TestDeployOrder(t *testing.T) {
	f := newFixture(t)
	env := f.env(t, "Staging")
	f.ready(t, env)
	ctx := context.Background()

	p := &planner{to: 1}
	m, err := stackdeploy.Deploy(ctx, deployOptions(f, t, env, nil, p, images(1)))
	if err != nil {
		t.Fatal(err)
	}
	want := slices.Clone(staging)
	want = slices.DeleteFunc(want, func(call string) bool { return strings.HasPrefix(call, "migrate contract") })
	if got := f.calls(0); !slices.Equal(got, want) {
		t.Fatalf("first deploy ran:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if m.Status != stackdeploy.StatusDeployed || m.Step != "exposure" || m.Run != "Staging" {
		t.Errorf("manifest: status %s, step %s, run %s", m.Status, m.Step, m.Run)
	}
	if got := m.Databases["shop-db"]["shop-db"].Hash; got != modelHash(t, 1) {
		t.Errorf("shop-db holds %s, want v1 %s", got, modelHash(t, 1))
	}
	if !maps(m.Images, images(1)) {
		t.Errorf("images %v", m.Images)
	}
	if got := f.ext.Provisioner.Env()[dnsToken.Env]; got != "dns-token-value" {
		t.Errorf("the provisioner was handed DNS token %q", got)
	}
	service := f.ext.Provisioner.Rendered().Resources.Resource("shop-api.service")
	if got := service.Properties["image"]; got != image("shop-api", 1) {
		t.Errorf("shop-api.service renders image %v", got)
	}
	if strings.Contains(f.log.String(), "sk_test_value") || strings.Contains(f.log.String(), "dns-token-value") {
		t.Errorf("the log holds a secret value:\n%s", f.log)
	}

	// The change: a new image of shop-api only, and v2 of shop-db, whose
	// plan expands before the rollout and contracts after it.
	p.to = 2
	n := len(f.ext.Provisioner.Calls())
	m, err = stackdeploy.Deploy(ctx, deployOptions(f, t, env, nil, p, map[string]string{"shop-api": image("shop-api", 2)}))
	if err != nil {
		t.Fatal(err)
	}
	if got := f.calls(n); !slices.Equal(got, staging) {
		t.Fatalf("second deploy ran:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(staging, "\n"))
	}
	if !slices.Equal(p.from, []string{"", modelHash(t, 1)}) {
		t.Errorf("planned from %v, want an empty database then v1", p.from)
	}
	if got := m.Databases["shop-db"]["shop-db"].Hash; got != modelHash(t, 2) {
		t.Errorf("shop-db holds %s, want v2", got)
	}
	if m.Images["shop-api"] != image("shop-api", 2) || m.Images["Orders"] != image("Orders", 1) {
		t.Errorf("images %v: want shop-api's new one and Orders' carried forward", m.Images)
	}
}

// TestDeployMember deploys a member of the parameterized Preview: a run of
// its own, with the parent's infrastructure inherited.
func TestDeployMember(t *testing.T) {
	f := newFixture(t)
	env := f.env(t, "Preview")
	f.ready(t, env)
	m, err := stackdeploy.Deploy(context.Background(), deployOptions(f, t, env, map[string]string{"pr": "7"}, &planner{to: 1}, images(1)))
	if err != nil {
		t.Fatal(err)
	}
	if m.Run != "Preview.pr-7" || m.Parameters["pr"] != "7" {
		t.Errorf("manifest of run %s, parameters %v", m.Run, m.Parameters)
	}
	calls := f.calls(0)
	if !slices.Contains(calls, "migrate expand shop-db: shop-db") || slices.ContainsFunc(calls, func(c string) bool { return strings.Contains(c, "shop-db.instance") }) {
		t.Errorf("the member's deploy ran:\n%s", strings.Join(calls, "\n"))
	}
	// The member's outputs file names its environment and parameter.
	out, err := stackdeploy.Outputs(context.Background(), f.options(t, env, map[string]string{"pr": "7"}))
	if err != nil {
		t.Fatal(err)
	}
	if out.Environment != "Preview" || out.Parameters["pr"] != "7" || len(out.Resources) == 0 {
		t.Errorf("the member's outputs file %+v", out)
	}
	if _, err := stackdeploy.Deploy(context.Background(), deployOptions(f, t, env, nil, &planner{to: 1}, images(1))); err == nil || !strings.Contains(err.Error(), "takes parameter pr") {
		t.Errorf("a member without its parameter: %v", err)
	}
}

// TestDeployFailedRollout: a rollout that fails runs no contract step, and
// the manifest records the model between the phases, from which the next
// deploy plans; its plan supersedes the pending contract (D27, amended).
func TestDeployFailedRollout(t *testing.T) {
	f := newFixture(t)
	env := f.env(t, "Staging")
	f.ready(t, env)
	ctx := context.Background()
	p := &planner{to: 1}
	if _, err := stackdeploy.Deploy(ctx, deployOptions(f, t, env, nil, p, images(1))); err != nil {
		t.Fatal(err)
	}

	p.to = 2
	f.ext.Provisioner.Fail = map[string]error{"rollout 2": errors.New("Orders is not ready")}
	n := len(f.ext.Provisioner.Calls())
	m, err := stackdeploy.Deploy(ctx, deployOptions(f, t, env, nil, p, images(2)))
	if err == nil || !strings.Contains(err.Error(), "step rollout 2: Orders is not ready") {
		t.Fatalf("deploy = %v", err)
	}
	if slices.ContainsFunc(f.calls(n), func(c string) bool { return strings.HasPrefix(c, "migrate contract") }) {
		t.Errorf("a failed rollout ran the contract phase:\n%s", strings.Join(f.calls(n), "\n"))
	}
	applied := m.Databases["shop-db"]["shop-db"]
	expanded := expandedHash(t, 1, 2)
	if m.Status != stackdeploy.StatusFailed || m.Step != "rollout 2" || applied.Hash != expanded || applied.Pending != nil {
		t.Fatalf("manifest: status %s, step %s, shop-db at %s (want the expanded %s), pending %+v", m.Status, m.Step, applied.Hash, expanded, applied.Pending)
	}
	if m.Images["shop-api"] != image("shop-api", 2) || m.Images["Orders"] != image("Orders", 1) {
		t.Errorf("images %v: want wave 1's new image and Orders' previous one", m.Images)
	}

	// The next deploy plans from the expanded model (0 expand, 1 contract)
	// and runs the runner's "all" phase after rollout to supersede the prior
	// expanded plan and apply the contract steps.
	f.ext.Provisioner.Fail = nil
	n = len(f.ext.Provisioner.Calls())
	m, err = stackdeploy.Deploy(ctx, deployOptions(f, t, env, nil, p, images(2)))
	if err != nil {
		t.Fatal(err)
	}
	if got := p.from[len(p.from)-1]; got != expanded {
		t.Errorf("the next deploy planned from %s, want the expanded model %s", got, expanded)
	}
	calls := f.calls(n)
	rollout := slices.IndexFunc(calls, func(c string) bool { return strings.HasPrefix(c, "apply rollout 2") })
	migrateAll := slices.Index(calls, "migrate all shop-db: shop-db")
	exposure := slices.IndexFunc(calls, func(c string) bool { return strings.HasPrefix(c, "apply exposure") })
	if rollout < 0 || migrateAll < rollout || exposure < migrateAll ||
		slices.Contains(calls, "migrate expand shop-db: shop-db") ||
		slices.Contains(calls, "migrate contract shop-db: shop-db") {
		t.Errorf("the next deploy ran:\n%s\nwant runner phase all after rollout and before exposure, with no expand or contract call", strings.Join(calls, "\n"))
	}
	if m.Databases["shop-db"]["shop-db"].Hash != modelHash(t, 2) || m.Status != stackdeploy.StatusDeployed {
		t.Errorf("after the next deploy: %s, %s", m.Status, m.Databases["shop-db"]["shop-db"].Hash)
	}
}

// expandedHash is the hash of the model between the phases of the plan
// from version from to version to.
func expandedHash(t *testing.T, from, to int) string {
	t.Helper()
	p := &planner{to: to}
	data, err := model(from).CanonicalJSON()
	if err != nil {
		t.Fatal(err)
	}
	plan, err := p.plan("shop-db", "postgres", data)
	if err != nil {
		t.Fatal(err)
	}
	return plan.Expanded
}

// TestDeployFailedMigration: a migration phase that fails is recorded as
// pending on the schema the database held before it, and the next deploy
// finishes it before it runs anything else.
func TestDeployFailedMigration(t *testing.T) {
	for _, phase := range []ir.MigrationPhase{ir.MigrationExpand, ir.MigrationContract} {
		t.Run(string(phase), func(t *testing.T) {
			f := newFixture(t)
			env := f.env(t, "Staging")
			f.ready(t, env)
			ctx := context.Background()
			p := &planner{to: 1}
			if _, err := stackdeploy.Deploy(ctx, deployOptions(f, t, env, nil, p, images(1))); err != nil {
				t.Fatal(err)
			}
			p.to = 2
			f.ext.Migrations.Fail = map[string]error{string(phase) + " shop-db": errors.New("lock timeout")}
			m, err := stackdeploy.Deploy(ctx, deployOptions(f, t, env, nil, p, images(2)))
			if err == nil || !strings.Contains(err.Error(), "lock timeout") {
				t.Fatalf("deploy = %v", err)
			}
			applied := m.Databases["shop-db"]["shop-db"]
			before := modelHash(t, 1)
			if phase == ir.MigrationContract {
				before = expandedHash(t, 1, 2)
			}
			if applied.Hash != before || applied.Pending == nil || applied.Pending.Phase != phase {
				t.Fatalf("shop-db: at %s (want %s), pending %+v", applied.Hash, before, applied.Pending)
			}

			// The next deploy, of a v3 that is v1 again, first finishes
			// the pending phase, then plans from where it ends.
			f.ext.Migrations.Fail = nil
			p.to = 1
			n := len(f.ext.Provisioner.Calls())
			if _, err := stackdeploy.Deploy(ctx, deployOptions(f, t, env, nil, p, images(3))); err != nil {
				t.Fatal(err)
			}
			calls := f.calls(n)
			pending := slices.Index(calls, "migrate "+string(phase)+" shop-db: shop-db")
			expand := slices.IndexFunc(calls, func(c string) bool { return strings.HasPrefix(c, "apply rollout 1") })
			if pending < 0 || pending > expand {
				t.Errorf("the next deploy ran:\n%s\nwant the pending %s phase before the rollout", strings.Join(calls, "\n"), phase)
			}
			after := expandedHash(t, 1, 2)
			if phase == ir.MigrationContract {
				after = modelHash(t, 2)
			}
			if got := p.from[len(p.from)-1]; got != after {
				t.Errorf("planned from %s, want %s, where the pending phase ends", got, after)
			}
		})
	}
}

// TestDeployPreparesTheMigrationRunner: a deploy with a migration phase to
// run readies the target's runner once, before its first step, and stops
// there when the runner cannot run it; a deploy with nothing to migrate
// does not ask. A phase with no steps, which runs for a new connecting
// deployable, counts as one to run (D46).
func TestDeployPreparesTheMigrationRunner(t *testing.T) {
	f := newFixture(t)
	env := f.env(t, "Staging")
	f.ready(t, env)
	ctx := context.Background()
	if _, err := stackdeploy.Deploy(ctx, deployOptions(f, t, env, nil, &planner{to: 1}, images(1))); err != nil {
		t.Fatal(err)
	}
	if want := []string{"Staging"}; !slices.Equal(f.ext.Migrations.Prepared, want) {
		t.Fatalf("the first deploy readied the runner for %v, want %v", f.ext.Migrations.Prepared, want)
	}

	// Nothing to migrate: no new steps, the same servers.
	if _, err := stackdeploy.Deploy(ctx, deployOptions(f, t, env, nil, &planner{to: 1}, images(2))); err != nil {
		t.Fatal(err)
	}
	if len(f.ext.Migrations.Prepared) != 1 {
		t.Errorf("a deploy with nothing to migrate readied the runner: %v", f.ext.Migrations.Prepared)
	}

	// A runner that cannot run v2's steps stops the deploy before it
	// changes anything; the manifest stays the last deploy's.
	f.ext.Migrations.PrepareFail = errors.New("no image of the runner")
	n := len(f.ext.Provisioner.Calls())
	if _, err := stackdeploy.Deploy(ctx, deployOptions(f, t, env, nil, &planner{to: 2}, images(3))); err == nil ||
		!strings.Contains(err.Error(), "the migration runner of target "+stacktest.Target+": no image of the runner") {
		t.Fatalf("deploy = %v", err)
	}
	if got := f.calls(n); len(got) > 0 {
		t.Errorf("a deploy whose runner was not ready ran:\n%s", strings.Join(got, "\n"))
	}
	data, err := f.ext.State.ReadManifest(ctx, registry.Run{Environment: env})
	if err != nil {
		t.Fatal(err)
	}
	m, err := stackdeploy.UnmarshalManifest(data)
	if err != nil {
		t.Fatal(err)
	}
	if m.Status != stackdeploy.StatusDeployed || m.Images["shop-api"] != image("shop-api", 2) {
		t.Errorf("the manifest after the refusal: %s, shop-api at %s", m.Status, m.Images["shop-api"])
	}

	// A worker that joins shop-db's connections runs its expand phase with
	// no steps, so the runner is readied for it.
	f.ext.Migrations.PrepareFail = nil
	with := f.workerEnv(t, "Staging")
	imgs := images(2)
	imgs[stacktest.FulfilOrdersWorker] = image(stacktest.FulfilOrdersWorker, 2)
	if _, err := stackdeploy.Deploy(ctx, deployOptions(f, t, with, nil, &planner{to: 1}, imgs)); err != nil {
		t.Fatal(err)
	}
	if want := []string{"Staging", "Staging", "Staging"}; !slices.Equal(f.ext.Migrations.Prepared, want) {
		t.Errorf("the runner was readied for %v, want %v", f.ext.Migrations.Prepared, want)
	}
}

// TestDeployPreparesAPrivilegelessRunnerForSteps: a runner whose databases
// have no roles, as D1's (D64), is readied only for a phase with steps: a
// worker that joins shop-db's connections runs its expand phase with no
// steps through it, which needs neither the runner nor a token there, so
// the deploy does not ask. Each phase reads the applied graph's outputs
// through the request.
func TestDeployPreparesAPrivilegelessRunnerForSteps(t *testing.T) {
	f := newFixtureOf(t, &stacktest.Extension{PrivilegelessMigrations: true, Migrations: &stacktest.FakeMigrations{ReadOutputs: true}})
	env := f.env(t, "Staging")
	f.ready(t, env)
	ctx := context.Background()
	if _, err := stackdeploy.Deploy(ctx, deployOptions(f, t, env, nil, &planner{to: 1}, images(1))); err != nil {
		t.Fatal(err)
	}
	if want := []string{"Staging"}; !slices.Equal(f.ext.Migrations.Prepared, want) {
		t.Fatalf("a deploy with steps readied the runner for %v, want %v", f.ext.Migrations.Prepared, want)
	}
	n := len(f.ext.Provisioner.Calls())
	with := f.workerEnv(t, "Staging")
	imgs := images(2)
	imgs[stacktest.FulfilOrdersWorker] = image(stacktest.FulfilOrdersWorker, 2)
	if _, err := stackdeploy.Deploy(ctx, deployOptions(f, t, with, nil, &planner{to: 1}, imgs)); err != nil {
		t.Fatal(err)
	}
	if len(f.ext.Migrations.Prepared) != 1 {
		t.Errorf("a deploy whose connecting servers alone changed readied the runner: %v", f.ext.Migrations.Prepared)
	}
	calls := f.calls(n)
	outputs := slices.Index(calls, "outputs Staging")
	migrate := slices.IndexFunc(calls, func(c string) bool {
		return strings.HasPrefix(c, "migrate expand shop-db: ") && strings.Contains(c, "no steps")
	})
	if outputs < 0 || migrate < 0 || outputs > migrate {
		t.Errorf("the deploy ran:\n%s\nwant the expand phase with no steps, after it read the outputs", strings.Join(calls, "\n"))
	}
}

// TestDeploySecrets: the deploy applies the infrastructure, which creates
// a secret's storage, then needs a value for every secret: it fails
// without a terminal and asks on one.
func TestDeploySecrets(t *testing.T) {
	f := newFixture(t)
	env := f.env(t, "Staging")
	f.setSecret(t, env, dnsToken.Secret, "dns-token-value")
	ctx := context.Background()
	m, err := stackdeploy.Deploy(ctx, deployOptions(f, t, env, nil, &planner{to: 1}, images(1)))
	if err == nil || !strings.Contains(err.Error(), "secret PaymentsSecrets.STRIPE_KEY has no value: run `stack secrets set Staging`") {
		t.Fatalf("deploy without the secret = %v", err)
	}
	if got := f.calls(0); len(got) != 2 || !strings.HasPrefix(got[1], "apply infrastructure") {
		t.Errorf("ran:\n%s\nwant the infrastructure step alone", strings.Join(got, "\n"))
	}
	if m.Status != stackdeploy.StatusFailed {
		t.Errorf("status %s", m.Status)
	}

	term := &terminal{answers: []string{"sk_live_typed"}}
	o := deployOptions(f, t, env, nil, &planner{to: 1}, images(1))
	o.Prompter = term
	if _, err := stackdeploy.Deploy(ctx, o); err != nil {
		t.Fatal(err)
	}
	if len(term.prompts) != 1 || term.prompts[0] != "Value of PaymentsSecrets.STRIPE_KEY (read by Orders, shop-api, shop-orders-ship-orders): " {
		t.Errorf("prompts %q", term.prompts)
	}
	if got, _ := f.ext.Secrets.Get(ctx, env, "PaymentsSecrets.STRIPE_KEY"); string(got) != "sk_live_typed" {
		t.Errorf("stored %q", got)
	}
	if strings.Contains(f.log.String(), "sk_live_typed") {
		t.Errorf("the log holds the value:\n%s", f.log)
	}
}

// TestDeployRefusals covers what a deploy refuses before it applies
// anything.
func TestDeployRefusals(t *testing.T) {
	f := newFixture(t)
	env := f.env(t, "Staging")
	f.ready(t, env)
	ctx := context.Background()
	destructive := func(o *stackdeploy.DeployOptions) { o.Gate = stackdeploy.Gate{} }
	for _, tc := range []struct {
		name  string
		first bool
		edit  func(*stackdeploy.DeployOptions)
		want  string
	}{
		{"missing image", true, func(o *stackdeploy.DeployOptions) { delete(o.Images, "Orders") }, "no image for server Orders: the manifest records none"},
		{"image of no server", false, func(o *stackdeploy.DeployOptions) { o.Images["shop-db"] = "shop-db@" + digest(1) }, "--image names shop-db, which is no server or job"},
		{"image of another repository", false, func(o *stackdeploy.DeployOptions) { o.Images["Orders"] = "elsewhere/orders@" + digest(1) }, "no property of its nodes holds the image repository elsewhere/orders"},
		{"unacknowledged hazard", false, destructive, "destructive:table/product/column/name"},
		{"plans not the ones shown", false, func(o *stackdeploy.DeployOptions) { o.Expected = map[string]string{"shop-db": "abc"} }, "not the expected abc"},
		{"no planner", false, func(o *stackdeploy.DeployOptions) { o.Planner = nil }, "no migration planner"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A previous deploy at v1, so v2's plan drops a column.
			f := newFixture(t)
			f.ready(t, env)
			if !tc.first {
				if _, err := stackdeploy.Deploy(ctx, deployOptions(f, t, env, nil, &planner{to: 1}, images(1))); err != nil {
					t.Fatal(err)
				}
			}
			n := len(f.ext.Provisioner.Calls())
			o := deployOptions(f, t, env, nil, &planner{to: 2}, images(1))
			tc.edit(&o)
			_, err := stackdeploy.Deploy(ctx, o)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("deploy = %v, want an error containing %q", err, tc.want)
			}
			if got := f.calls(n); len(got) > 0 {
				t.Errorf("a refused deploy ran %v", got)
			}
		})
	}
}

func TestDisabledDeployableSkipsImageRequirement(t *testing.T) {
	f := newFixture(t)
	env := f.env(t, "Staging")
	orders := env.Deployable("Orders")
	if orders == nil {
		t.Fatal("missing Orders deployable")
	}
	if orders.Settings == nil {
		orders.Settings = map[string]any{}
	}
	orders.Settings["disabled"] = true
	f.ready(t, env)

	// Passing an image for a disabled deployable is refused clearly.
	o := deployOptions(f, t, env, nil, &planner{to: 1}, images(1))
	if _, err := stackdeploy.Deploy(context.Background(), o); err == nil || !strings.Contains(err.Error(), "which environment Staging disables") {
		t.Fatalf("deploy with image for disabled deployable = %v, want disabled error", err)
	}

	// Omitting the disabled deployable's image succeeds with --no-build.
	o2 := deployOptions(f, t, env, nil, &planner{to: 1}, images(1))
	delete(o2.Images, "Orders")
	if _, err := stackdeploy.Deploy(context.Background(), o2); err != nil {
		t.Fatalf("deploy omitting disabled deployable image: %v", err)
	}
}

// TestPlanNamesExternalCallers: a plan says who from outside the stack a
// deploy lets in (#1409).
func TestPlanNamesExternalCallers(t *testing.T) {
	f := newFixture(t)
	env := f.env(t, "Staging")
	caller := &ir.ResolvedExternalCaller{Name: "chronicle", Issuer: ir.GoogleIssuer, Subject: "run@crm.iam.gserviceaccount.com", Audience: "shop-api", Serves: []string{"shop-orders"}}
	api := env.Deployable("shop-api")
	api.Bindings = append(api.Bindings, &ir.Binding{Field: "SHOP_API_CALLERS", Source: ir.BindingDerived, CallersOf: "shop-api", ExternalCallers: []*ir.ResolvedExternalCaller{caller}, Value: map[string]any{"issuers": []any{}}})
	f.ready(t, env)
	out, err := stackdeploy.Plan(context.Background(), stackdeploy.PlanOptions{Options: f.options(t, env, nil), Planner: (&planner{to: 1}).plan})
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(out.ExternalCallers)
	if err != nil {
		t.Fatal(err)
	}
	if want := `[{"server":"shop-api","api":"shop-api","name":"chronicle","issuer":"https://accounts.google.com","subject":"run@crm.iam.gserviceaccount.com","audience":"shop-api","serves":["shop-orders"]}]`; string(data) != want {
		t.Errorf("external callers = %s, want %s", data, want)
	}
}

// TestPlanNamesExternalCalls: a plan says which calls leave the stack, each
// with the audience of its service credential, and leaves a site's out.
func TestPlanNamesExternalCalls(t *testing.T) {
	f := newFixture(t)
	env := f.env(t, "Staging")
	env.ExternalStacks = []*ir.ResolvedExternalStack{
		{Alias: "billing", URL: "https://billing.example", Services: []ir.ServiceRef{{Name: "billing-api"}}},
		{Alias: "pods", Stack: "pods-stack", Environment: "Production", Audience: "pods-prod", Services: []ir.ServiceRef{{Name: "pods-api"}, {Name: "pods-admin"}}},
	}
	for _, e := range []*ir.Edge{
		{Kind: ir.EdgeHTTP, From: "shop-api", Service: ir.ServiceRef{Name: "billing-api"}},
		{Kind: ir.EdgeHTTP, From: "shop-api", Service: ir.ServiceRef{Name: "pods-api"}},
		{Kind: ir.EdgeSite, From: "shop-web", Service: ir.ServiceRef{Name: "pods-api"}},
	} {
		e.ID, e.Connector = ir.EdgeID(e.Kind, e.From, e.Service.Name), "external"
		env.Edges = append(env.Edges, e)
	}
	f.ready(t, env)
	out, err := stackdeploy.Plan(context.Background(), stackdeploy.PlanOptions{Options: f.options(t, env, nil), Planner: (&planner{to: 1}).plan})
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(out.ExternalCalls)
	if err != nil {
		t.Fatal(err)
	}
	if want := `[{"caller":"shop-api","api":"billing-api","use":"billing","url":"https://billing.example"},{"caller":"shop-api","api":"pods-api","use":"pods","stack":"pods-stack","environment":"Production","audience":"pods-prod"}]`; string(data) != want {
		t.Errorf("external calls = %s, want %s", data, want)
	}
}

// TestPlan plans a first deploy and then a change, with no image given.
func TestPlan(t *testing.T) {
	f := newFixture(t)
	env := f.env(t, "Staging")
	f.setSecret(t, env, dnsToken.Secret, "dns-token-value")
	ctx := context.Background()
	out, err := stackdeploy.Plan(ctx, stackdeploy.PlanOptions{Options: f.options(t, env, nil), Planner: (&planner{to: 1}).plan})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Changes) != 22 || len(out.Databases) != 1 || out.Databases[0].ExpandSteps == 0 {
		t.Errorf("plan: %d changes, databases %+v", len(out.Changes), out.Databases)
	}
	if !slices.Equal(out.Unpinned, []string{"Orders", "shop-api", "shop-orders-ship-orders"}) || !slices.Equal(out.MissingSecrets, []string{"PaymentsSecrets.STRIPE_KEY"}) {
		t.Errorf("unpinned %v, missing secrets %v", out.Unpinned, out.MissingSecrets)
	}
	if got := out.Expected(); got["shop-db"] != out.Databases[0].Hash {
		t.Errorf("Expected = %v", got)
	}
	if calls := f.calls(0); slices.ContainsFunc(calls, func(c string) bool {
		return strings.HasPrefix(c, "apply") || strings.HasPrefix(c, "migrate") || strings.HasPrefix(c, "build ")
	}) {
		t.Errorf("plan built or applied something: %v", calls)
	}

	f.setSecret(t, env, "PaymentsSecrets.STRIPE_KEY", "sk")
	if _, err := stackdeploy.Deploy(ctx, deployOptions(f, t, env, nil, &planner{to: 1}, images(1))); err != nil {
		t.Fatal(err)
	}
	out, err = stackdeploy.Plan(ctx, stackdeploy.PlanOptions{Options: f.options(t, env, nil), Planner: (&planner{to: 2}).plan})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Unpinned) > 0 || len(out.MissingSecrets) > 0 {
		t.Errorf("after a deploy: unpinned %v, missing %v", out.Unpinned, out.MissingSecrets)
	}
	if len(out.Unallowed) != 1 || out.Unallowed[0].ID != "destructive:table/product/column/name" {
		t.Errorf("unallowed %+v", out.Unallowed)
	}
	if out.Databases[0].From != modelHash(t, 1) || out.Databases[0].ContractSteps == 0 {
		t.Errorf("plan from %s with %d contract steps", out.Databases[0].From, out.Databases[0].ContractSteps)
	}
}

// TestDestroyAndOutputs reads a run's outputs and destroys it, which drops
// its manifest.
func TestDestroyAndOutputs(t *testing.T) {
	f := newFixture(t)
	env := f.env(t, "Staging")
	f.ready(t, env)
	ctx := context.Background()
	if _, err := stackdeploy.Deploy(ctx, deployOptions(f, t, env, nil, &planner{to: 1}, images(1))); err != nil {
		t.Fatal(err)
	}
	out, err := stackdeploy.Outputs(ctx, f.options(t, env, nil))
	if err != nil {
		t.Fatal(err)
	}
	if out.Version != stackdeploy.OutputsVersion || out.Stack != env.Stack || out.Environment != "Staging" || out.Parameters != nil {
		t.Errorf("outputs file %+v", out)
	}
	if out.Resources["shop-api.service"]["id"] != "shop-api.service" {
		t.Errorf("outputs %v", out.Resources)
	}
	if err := stackdeploy.Destroy(ctx, f.options(t, env, nil)); err != nil {
		t.Fatal(err)
	}
	if calls := f.calls(0); calls[len(calls)-1] != "destroy Staging" {
		t.Errorf("last call %s", calls[len(calls)-1])
	}
	run := f.options(t, env, nil).Run
	if _, err := f.ext.State.ReadManifest(ctx, run); err == nil {
		t.Error("destroy left the manifest")
	}
}

func maps(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// TestRunJob runs a deployed job on demand through the target's job
// runner, with the image the last deploy rolled out, and covers its
// refusals: a run never deployed, a name that is no job, and a target that
// runs no job on demand (D52).
func TestRunJob(t *testing.T) {
	f := newFixture(t)
	env := f.env(t, "Staging")
	f.ready(t, env)
	ctx := context.Background()
	run := func(job string) error {
		return stackdeploy.RunJob(ctx, stackdeploy.RunJobOptions{Options: f.options(t, env, nil), Job: job})
	}
	if err := run(stacktest.ShipOrdersJob); err == nil || !strings.Contains(err.Error(), "Staging was never deployed; deploy it, then run job "+stacktest.ShipOrdersJob) {
		t.Errorf("RunJob before a deploy = %v", err)
	}
	if _, err := stackdeploy.Deploy(ctx, deployOptions(f, t, env, nil, &planner{to: 1}, images(1))); err != nil {
		t.Fatal(err)
	}
	from := len(f.calls(0))
	if err := run(stacktest.ShipOrdersJob); err != nil {
		t.Fatal(err)
	}
	if calls := f.calls(from); !slices.Equal(calls, []string{"run job " + stacktest.ShipOrdersJob + ": " + images(1)[stacktest.ShipOrdersJob]}) {
		t.Errorf("calls %v", calls)
	}
	f.ext.Jobs.Fail = map[string]error{stacktest.ShipOrdersJob: errors.New("the run failed")}
	if err := run(stacktest.ShipOrdersJob); err == nil || err.Error() != "the run failed" {
		t.Errorf("RunJob of a failing run = %v", err)
	}
	if err := run("shop-api"); err == nil || !strings.Contains(err.Error(), "environment Staging has no job shop-api (its jobs: "+stacktest.ShipOrdersJob+")") {
		t.Errorf("RunJob of a server = %v", err)
	}

	none := &stacktest.Extension{NoJobRunner: true}
	reg, err := generator.Assemble(registry.DefaultNaming(), none)
	if err != nil {
		t.Fatal(err)
	}
	o := f.options(t, env, nil)
	o.Registry = reg
	if err := stackdeploy.RunJob(ctx, stackdeploy.RunJobOptions{Options: o, Job: stacktest.ShipOrdersJob}); err == nil || !strings.Contains(err.Error(), "target fake runs no job on demand, so `stack run` does not run job "+stacktest.ShipOrdersJob+" of environment Staging") {
		t.Errorf("RunJob on a target with no job runner = %v", err)
	}
}

// TestRunQueue runs a queue document on a deployed run's database through
// the target's queue runner (D68, amended), and covers its refusals: a
// run never deployed, a database that does not host the DB service, and a
// target with no queue runner. The log names the operation and holds none
// of its result.
func TestRunQueue(t *testing.T) {
	f := newFixture(t)
	env := f.env(t, "Staging")
	f.ready(t, env)
	ctx := context.Background()
	doc := []byte(`{"version": 1, "service": "shop-db", "queue": "OrderPlaced", "operation": "dead", "limit": 10}`)
	run := func(database, service string) ([]byte, error) {
		return stackdeploy.RunQueue(ctx, stackdeploy.RunQueueOptions{Options: f.options(t, env, nil), Database: database, Service: service, Document: doc})
	}
	if _, err := run("shop-db", "shop-db"); err == nil || err.Error() != "Staging was never deployed, so its database shop-db holds no queue yet; deploy it first" {
		t.Errorf("RunQueue before a deploy = %v", err)
	}
	if _, err := stackdeploy.Deploy(ctx, deployOptions(f, t, env, nil, &planner{to: 1}, images(1))); err != nil {
		t.Fatal(err)
	}
	const secret = "a private note"
	f.ext.Queues.Results = map[string][]byte{"dead": []byte(`{"messages": [{"note": "` + secret + `"}]}`)}
	from := len(f.calls(0))
	f.log.Reset()
	out, err := run("shop-db", "shop-db")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), secret) {
		t.Errorf("the result is %s", out)
	}
	if calls := f.calls(from); !slices.Equal(calls, []string{"queue shop-db: shop-db.OrderPlaced dead"}) {
		t.Errorf("calls %v", calls)
	}
	if docs := f.ext.Queues.Documents(); len(docs) != 1 || string(docs[0]) != string(doc) {
		t.Errorf("the runner was handed %q", docs)
	}
	if got := f.log.String(); got != "run a queue operation on shop-db, in database shop-db of Staging\n" {
		t.Errorf("the log:\n%s", got)
	}
	f.ext.Queues.Fail = errors.New("the operation failed")
	if _, err := run("shop-db", "shop-db"); err == nil || err.Error() != "the operation failed" {
		t.Errorf("RunQueue of a failing operation = %v", err)
	}
	if _, err := run("shop-db", "shop-api"); err == nil || err.Error() != "queue: database shop-db of environment Staging hosts no DB service \"shop-api\"" {
		t.Errorf("RunQueue of a service the database does not host = %v", err)
	}

	none := &stacktest.Extension{NoQueueRunner: true}
	reg, err := generator.Assemble(registry.DefaultNaming(), none)
	if err != nil {
		t.Fatal(err)
	}
	o := f.options(t, env, nil)
	o.Registry = reg
	if _, err := stackdeploy.RunQueue(ctx, stackdeploy.RunQueueOptions{Options: o, Database: "shop-db", Service: "shop-db", Document: doc}); err == nil ||
		err.Error() != "target fake runs no queue operation, so `stack queue` does not reach the databases of environment Staging" {
		t.Errorf("RunQueue on a target with no queue runner = %v", err)
	}
}

// TestDeployAcknowledged deploys a change whose hazard the repository
// acknowledges (#636): the acknowledgment of the move lets it
// through, stays harmless once the run holds the model, and is refused,
// by a deploy and in a plan, once the schema moves on.
func TestDeployAcknowledged(t *testing.T) {
	f := newFixture(t)
	env := f.env(t, "Staging")
	f.ready(t, env)
	ctx := context.Background()
	if _, err := stackdeploy.Deploy(ctx, deployOptions(f, t, env, nil, &planner{to: 1}, images(1))); err != nil {
		t.Fatal(err)
	}
	drop := "destructive:table/product/column/name"
	gate := stackdeploy.Gate{
		Acknowledged: []stackdeploy.Acknowledgment{{Service: "shop-db", Hazard: drop, To: modelHash(t, 2), Reason: "title replaces name"}},
		File:         "shop-stack/acknowledgments/Staging.json",
	}
	deploy := func(to int) (*stackdeploy.Manifest, error) {
		o := deployOptions(f, t, env, nil, &planner{to: to}, images(1))
		o.Gate = gate
		return stackdeploy.Deploy(ctx, o)
	}
	m, err := deploy(2)
	if err != nil {
		t.Fatalf("the acknowledged deploy: %v", err)
	}
	if got := m.Databases["shop-db"]["shop-db"].Hash; got != modelHash(t, 2) {
		t.Errorf("shop-db holds %s, want v2", got)
	}
	// Spent: the run holds v2, and the plan has no step.
	if _, err := deploy(2); err != nil {
		t.Fatalf("a deploy with a spent acknowledgment: %v", err)
	}

	// v3 drops title: the acknowledgment of the move to v2 acknowledges
	// nothing, and is refused before anything runs.
	n := len(f.ext.Provisioner.Calls())
	_, err = deploy(3)
	var acks *stackdeploy.AcknowledgmentsError
	if !errors.As(err, &acks) || !strings.Contains(err.Error(), "shop-stack/acknowledgments/Staging.json") || !strings.Contains(err.Error(), "the schema changed since it was acknowledged") {
		t.Fatalf("deploy of v3 = %v, want the stale acknowledgment refused", err)
	}
	if got := f.calls(n); len(got) > 0 {
		t.Errorf("a refused deploy ran %v", got)
	}
	out, err := stackdeploy.Plan(ctx, stackdeploy.PlanOptions{Options: f.options(t, env, nil), Planner: (&planner{to: 3}).plan, Gate: gate})
	if err != nil {
		t.Fatalf("a plan with a stale acknowledgment fails rather than printing it: %v", err)
	}
	if len(out.Unmatched) != 1 || !strings.Contains(out.Unmatched[0], drop) {
		t.Errorf("plan's unmatched acknowledgments %v", out.Unmatched)
	}
	if len(out.Unallowed) != 1 || out.Unallowed[0].ID != "destructive:table/product/column/title" || out.Unallowed[0].Service != "shop-db" || out.Unallowed[0].To != modelHash(t, 3) {
		t.Errorf("plan's unallowed hazards %+v", out.Unallowed)
	}
}
