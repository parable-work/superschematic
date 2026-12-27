package stackdeploy_test

import (
	"context"
	"testing"

	"github.com/parable-work/superschematic/internal/stackdeploy"
	"github.com/parable-work/superschematic/registry"
)

func TestStatusAndProvenance(t *testing.T) {
	f := newFixture(t)
	env := f.env(t, "Staging")
	ctx := context.Background()

	// Before any deploy, Status returns Deployed=false without error.
	res, err := stackdeploy.ReadStatus(ctx, stackdeploy.StatusOptions{
		Options: f.options(t, env, nil),
	})
	if err != nil {
		t.Fatalf("Status before deploy: %v", err)
	}
	if res.Deployed || res.Stack != env.Stack || res.Environment != env.Environment || res.Target != env.Target {
		t.Fatalf("unexpected undeployed status: %+v", res)
	}

	// Deploy with provenance (repo, commit, version, imported bundle pin).
	prov := &stackdeploy.DeployProvenance{
		Repo:    "https://github.com/example/shop",
		Commit:  "0123456789abcdef0123456789abcdef01234567",
		Version: "v1.4.0",
		Imports: map[string]*stackdeploy.ImportProvenance{
			"payments": {
				Kind:          "oci",
				Source:        "oci://registry.example.com/schemas/payments",
				Repo:          "https://github.com/example/payments",
				Tag:           "v0.9.1",
				Digest:        "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				ContentSHA256: "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			},
		},
	}
	for _, id := range []string{"PaymentsSecrets.STRIPE_KEY", "shop-stack-fake-dns-acme_dev"} {
		if err := f.ext.Secrets.Set(ctx, env, id, []byte("secret-value")); err != nil {
			t.Fatal(err)
		}
	}
	m, err := stackdeploy.Deploy(ctx, stackdeploy.DeployOptions{
		Options:    f.options(t, env, nil),
		Images:     images(1),
		Planner:    (&planner{to: 1}).plan,
		Services:   map[string]string{"shop-api": "sha256:svc1"},
		Provenance: prov,
		Now:        fixedNow,
	})
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	if m.Provenance == nil || m.Provenance.Version != "v1.4.0" || m.Provenance.Imports["payments"].Tag != "v0.9.1" {
		t.Fatalf("manifest missing provenance: %+v", m.Provenance)
	}

	// Hold a lock to verify Status surfaces active locks without acquiring one.
	lock := registry.DeployLock{
		ID:        "lock-1",
		Run:       m.Run,
		Operation: "deploy",
		Holder:    "alice",
		Host:      "runner-1",
		PID:       42,
		Time:      fixedNow(),
	}
	if err := f.ext.State.Lock(ctx, registry.Run{Environment: env}, lock); err != nil {
		t.Fatal(err)
	}

	after, err := stackdeploy.ReadStatus(ctx, stackdeploy.StatusOptions{
		Options:        f.options(t, env, nil),
		IncludeOutputs: true,
	})
	if err != nil {
		t.Fatalf("Status after deploy: %v", err)
	}
	if !after.Deployed || after.Status != stackdeploy.StatusDeployed {
		t.Fatalf("expected deployed status, got %+v", after)
	}
	if after.Provenance == nil || after.Provenance.Version != "v1.4.0" || after.Provenance.Commit != prov.Commit {
		t.Fatalf("unexpected status provenance: %+v", after.Provenance)
	}
	if got := after.Provenance.Imports["payments"]; got == nil || got.Repo != "https://github.com/example/payments" || got.Tag != "v0.9.1" {
		t.Fatalf("unexpected import provenance: %+v", got)
	}
	if after.Images["shop-api"] != images(1)["shop-api"] {
		t.Fatalf("unexpected status images: %+v", after.Images)
	}
	if after.Databases["shop-db"]["shop-db"] == nil || after.Databases["shop-db"]["shop-db"].Dialect != "postgres" {
		t.Fatalf("unexpected database status: %+v", after.Databases)
	}
	if after.Lock == nil || after.Lock.ID != "lock-1" {
		t.Fatalf("expected lock to be reported, got %+v", after.Lock)
	}
	if after.Outputs == nil || after.Outputs.Stack != env.Stack {
		t.Fatalf("expected outputs to be included, got %+v", after.Outputs)
	}
}
