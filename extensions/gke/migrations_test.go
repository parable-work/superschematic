package gke_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/extensions/gcp"
	"github.com/parable-work/superschematic/extensions/gke"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

type kubectlCall struct {
	args  []string
	stdin []byte
}

func testGKEEnv(dbSettings map[string]any) *ir.ResolvedEnvironment {
	return &ir.ResolvedEnvironment{
		Stack:       "Shop",
		Environment: "Staging",
		Target:      gke.Target,
		Values: map[string]any{
			"project":         "acme-shop",
			"region":          "us-east1",
			"cluster":         "shop-cluster",
			"namespace":       "shop-ns",
			"imageRepository": "us-east1-docker.pkg.dev/acme-shop/shop",
		},
		Deployables: []*ir.ResolvedDeployable{
			{
				Name:     "shop-db",
				Kind:     ir.DeployableDatabase,
				Dialect:  "postgres",
				Services: []ir.ServiceRef{{Name: "shop-db", Kind: ir.SchemaKindDB}},
				Settings: dbSettings,
			},
			{
				Name: "shop-api",
				Kind: ir.DeployableServer,
				Settings: map[string]any{
					"serviceAccountName": "shop-api-ksa",
					"existingGsaEmail":   "shop-api@acme-shop.iam.gserviceaccount.com",
					"nodeSelector":       map[string]any{"workload-class": "app"},
				},
			},
		},
	}
}

func TestGKEMigrationRunnerPrepareValidatesDigest(t *testing.T) {
	reg := registry.New(naming.Default())
	if err := (gcp.Extension{}).Register(reg); err != nil {
		t.Fatal(err)
	}
	if err := (gke.Extension{}).Register(reg); err != nil {
		t.Fatal(err)
	}
	target, ok := reg.Target(gke.Target)
	if !ok || target.Migrations == nil {
		t.Fatal("expected gke target to register a MigrationRunner")
	}
	preparer, ok := target.Migrations.(registry.MigrationPreparer)
	if !ok {
		t.Fatal("expected gke MigrationRunner to implement MigrationPreparer")
	}

	run := registry.Run{Environment: testGKEEnv(nil)}

	// Rejects non-digest image pin.
	t.Setenv(gcp.MigrateImageEnv, "us-east1-docker.pkg.dev/acme-shop/shop/superschematic-migrate:latest")
	if err := preparer.PrepareMigrations(context.Background(), run, nil); err == nil || !strings.Contains(err.Error(), "@sha256:") {
		t.Fatalf("expected digest validation error, got %v", err)
	}

	// Accepts immutable @sha256:... image pin.
	t.Setenv(gcp.MigrateImageEnv, "us-east1-docker.pkg.dev/acme-shop/shop/superschematic-migrate@sha256:"+strings.Repeat("a", 64))
	if err := preparer.PrepareMigrations(context.Background(), run, nil); err != nil {
		t.Fatalf("PrepareMigrations with pinned digest: %v", err)
	}
}

func TestGKEMigrationRunnerSecretModeRunsHardenedApplyJob(t *testing.T) {
	img := "us-east1-docker.pkg.dev/acme-shop/shop/superschematic-migrate@sha256:" + strings.Repeat("b", 64)
	t.Setenv(gcp.MigrateImageEnv, img)

	var calls []kubectlCall
	ext := gke.Extension{
		Kubectl: func(_ context.Context, stdin []byte, args ...string) ([]byte, error) {
			calls = append(calls, kubectlCall{args: append([]string(nil), args...), stdin: append([]byte(nil), stdin...)})
			if len(args) >= 5 && args[4] == "get" {
				return []byte("1,"), nil
			}
			return []byte("ok"), nil
		},
	}
	reg := registry.New(naming.Default())
	if err := (gcp.Extension{}).Register(reg); err != nil {
		t.Fatal(err)
	}
	if err := ext.Register(reg); err != nil {
		t.Fatal(err)
	}
	target, _ := reg.Target(gke.Target)

	env := testGKEEnv(map[string]any{
		"existingInstance":    "acme-shop:us-east1:shop-db",
		"existingDatabase":    "shop",
		"migrationSecretName": "shop-api-secrets",
		"migrationSecretKey":  "SHOP_DB_DATABASE_URL",
	})
	var logBuf bytes.Buffer
	err := target.Migrations.Migrate(context.Background(), registry.MigrationRequest{
		Run:      registry.Run{Environment: env},
		Database: "shop-db",
		Phase:    ir.MigrationPhase("expand"),
		Plans: []registry.MigrationPlan{{
			Service: "shop-db",
			Plan:    json.RawMessage(`{"version":1,"service":"shop-db","steps":[]}`),
			Steps:   1,
			Servers: []string{"shop-api"},
		}},
		Log: &logBuf,
	})
	if err != nil {
		t.Fatalf("Migrate (secret mode): %v", err)
	}

	var appliedCM, appliedJob map[string]any
	var deletedJob, deletedCM bool
	for _, c := range calls {
		joined := strings.Join(c.args, " ")
		if strings.Contains(joined, "create -f -") {
			var obj map[string]any
			if err := json.Unmarshal(c.stdin, &obj); err != nil {
				t.Fatalf("unmarshal applied manifest: %v", err)
			}
			switch obj["kind"] {
			case "ConfigMap":
				appliedCM = obj
			case "Job":
				appliedJob = obj
			}
		}
		if strings.Contains(joined, "delete job ") {
			deletedJob = true
		}
		if strings.Contains(joined, "delete configmap ") {
			deletedCM = true
		}
	}
	if appliedCM == nil || appliedJob == nil {
		t.Fatalf("expected both ConfigMap and Job to be applied (got cm=%v job=%v)", appliedCM != nil, appliedJob != nil)
	}
	if !deletedJob || !deletedCM {
		t.Fatalf("expected ephemeral Job and ConfigMap cleanup (job=%v cm=%v)", deletedJob, deletedCM)
	}

	// ConfigMap holds only plan.json (zero credentials or job.json).
	cmData := appliedCM["data"].(map[string]any)
	if _, ok := cmData["plan.json"]; !ok {
		t.Fatalf("expected plan.json in ConfigMap, got %v", cmData)
	}
	if _, hasJob := cmData["job.json"]; hasJob {
		t.Fatalf("secret mode should run apply, not job.json")
	}

	// Job injects DATABASE_URL via secretKeyRef and enforces hardened non-root securityContext.
	jobJSON := mustJSON(t, appliedJob)
	for _, want := range []string{
		`"name":"DATABASE_URL"`,
		`"name":"shop-api-secrets"`,
		`"key":"SHOP_DB_DATABASE_URL"`,
		`"runAsNonRoot":true`,
		`"allowPrivilegeEscalation":false`,
		`"readOnlyRootFilesystem":true`,
		`"args":["apply","--plan","/var/run/superschematic-migrate/plan.json","--phase","expand"]`,
		`"workload-class":"app"`,
	} {
		if !strings.Contains(jobJSON, want) {
			t.Errorf("Job manifest missing %s:\n%s", want, jobJSON)
		}
	}
}

func TestGKEMigrationRunnerCloudSQLIAMModeAndFailureLogs(t *testing.T) {
	img := "us-east1-docker.pkg.dev/acme-shop/shop/superschematic-migrate@sha256:" + strings.Repeat("c", 64)
	t.Setenv(gcp.MigrateImageEnv, img)

	var appliedCM map[string]any
	ext := gke.Extension{
		Kubectl: func(_ context.Context, stdin []byte, args ...string) ([]byte, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "create -f -") {
				var obj map[string]any
				_ = json.Unmarshal(stdin, &obj)
				if obj["kind"] == "ConfigMap" {
					appliedCM = obj
				}
			}
			if strings.Contains(joined, " get job ") {
				return []byte(",1"), nil
			}
			if strings.Contains(joined, " logs job/") {
				return []byte("superschematic-migrate: relation already exists"), nil
			}
			return []byte("ok"), nil
		},
	}
	reg := registry.New(naming.Default())
	if err := (gcp.Extension{}).Register(reg); err != nil {
		t.Fatal(err)
	}
	if err := ext.Register(reg); err != nil {
		t.Fatal(err)
	}
	target, _ := reg.Target(gke.Target)

	env := testGKEEnv(map[string]any{
		"existingInstance": "acme-shop:us-east1:shop-db",
		"existingDatabase": "shop",
	})
	err := target.Migrations.Migrate(context.Background(), registry.MigrationRequest{
		Run:      registry.Run{Environment: env},
		Database: "shop-db",
		Phase:    ir.MigrationPhase("expand"),
		Plans: []registry.MigrationPlan{{
			Service: "shop-db",
			Plan:    json.RawMessage(`{"version":1,"service":"shop-db","steps":[]}`),
			Steps:   1,
			Servers: []string{"shop-api"},
		}},
	})
	if err == nil || !strings.Contains(err.Error(), "relation already exists") {
		t.Fatalf("expected surfaced pod failure log, got %v", err)
	}
	if appliedCM == nil {
		t.Fatal("expected ConfigMap to be created")
	}
	jobText, _ := appliedCM["data"].(map[string]any)["job.json"].(string)
	if !strings.Contains(jobText, `"instance": "acme-shop:us-east1:shop-db"`) || !strings.Contains(jobText, `"user": "shop-api@acme-shop.iam"`) {
		t.Fatalf("unexpected job.json:\n%s", jobText)
	}
}

func TestGKEMigrationRunnerGzipsLargePlanIntoBinaryData(t *testing.T) {
	img := "us-east1-docker.pkg.dev/acme-shop/shop/superschematic-migrate@sha256:" + strings.Repeat("d", 64)
	t.Setenv(gcp.MigrateImageEnv, img)

	var createdCM map[string]any
	ext := gke.Extension{
		Kubectl: func(_ context.Context, stdin []byte, args ...string) ([]byte, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "create -f -") {
				var obj map[string]any
				_ = json.Unmarshal(stdin, &obj)
				if obj["kind"] == "ConfigMap" {
					createdCM = obj
				}
			}
			if strings.Contains(joined, " get job ") {
				return []byte("1,"), nil
			}
			return []byte("ok"), nil
		},
	}
	reg := registry.New(naming.Default())
	if err := (gcp.Extension{}).Register(reg); err != nil {
		t.Fatal(err)
	}
	if err := ext.Register(reg); err != nil {
		t.Fatal(err)
	}
	target, _ := reg.Target(gke.Target)

	env := testGKEEnv(map[string]any{
		"existingInstance":    "acme-shop:us-east1:shop-db",
		"existingDatabase":    "shop",
		"migrationSecretName": "shop-api-secrets",
		"migrationSecretKey":  "SHOP_DB_DATABASE_URL",
	})
	largePlan := []byte(`{"version":1,"service":"shop-db","pad":"` + strings.Repeat("CREATE TABLE t (id UUID PRIMARY KEY); ", 12000) + `"}`)
	if err := target.Migrations.Migrate(context.Background(), registry.MigrationRequest{
		Run:      registry.Run{Environment: env},
		Database: "shop-db",
		Phase:    ir.MigrationPhase("expand"),
		Plans: []registry.MigrationPlan{{
			Service: "shop-db",
			Plan:    largePlan,
			Steps:   100,
			Servers: []string{"shop-api"},
		}},
	}); err != nil {
		t.Fatalf("Migrate large plan: %v", err)
	}
	if createdCM == nil {
		t.Fatal("expected ConfigMap to be created")
	}
	if _, hasPlain := createdCM["data"]; hasPlain {
		t.Fatalf("expected large plan in binaryData, not plain data: %v", createdCM["data"])
	}
	binData, _ := createdCM["binaryData"].(map[string]any)
	b64, _ := binData["plan.json"].(string)
	if b64 == "" {
		t.Fatalf("expected binaryData[plan.json], got %v", binData)
	}
	gzBytes, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatalf("decode base64 binaryData: %v", err)
	}
	if len(gzBytes) >= len(largePlan)/5 {
		t.Fatalf("expected strong gzip compression: compressed=%d raw=%d", len(gzBytes), len(largePlan))
	}
	zr, err := gzip.NewReader(bytes.NewReader(gzBytes))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer func() { _ = zr.Close() }()
	roundTrip, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("gunzip: %v", err)
	}
	if !bytes.Equal(roundTrip, largePlan) {
		t.Fatalf("decompressed plan length %d != original %d", len(roundTrip), len(largePlan))
	}
}
