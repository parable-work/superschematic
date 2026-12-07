package pulumi

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/blang/semver"
	"github.com/pulumi/pulumi/sdk/v3/go/auto"
)

// noCLI is a PulumiCommand that runs nothing: the settings file is the
// workspace's, and reading or writing it needs no CLI.
type noCLI struct{}

func (noCLI) Run(context.Context, string, io.Reader, []io.Writer, []io.Writer, []string, ...string) (string, string, int, error) {
	return "", "", 1, errors.New("this test runs no pulumi command")
}

func (noCLI) Version() semver.Version { return semver.MustParse("3.259.0") }

// TestKeepSecretsProvider covers the settings file of a stack whose secrets
// provider is a cloud key, which no test can reach without credentials.
func TestKeepSecretsProvider(t *testing.T) {
	const kms = "gcpkms://projects/p/locations/l/keyRings/r/cryptoKeys/k"
	ctx := context.Background()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ProgramFile), []byte("name: shop\nruntime: yaml\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ws, err := auto.NewLocalWorkspace(ctx, auto.WorkDir(dir), auto.Pulumi(noCLI{}))
	if err != nil {
		t.Fatal(err)
	}
	r := &run{ws: ws, name: "staging"}
	path := filepath.Join(dir, "Pulumi.staging.yaml")
	read := func() string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// The passphrase provider needs no settings file.
	if err := r.keepSecretsProvider(ctx, PassphraseProvider); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the passphrase provider wrote %s: %v", path, err)
	}

	// A fresh checkout has no settings file, and gets the request's
	// provider.
	if err := r.keepSecretsProvider(ctx, kms); err != nil {
		t.Fatal(err)
	}
	if got := read(); !strings.Contains(got, "secretsprovider: "+kms) {
		t.Errorf("settings of a fresh checkout:\n%s", got)
	}

	// A file that names a provider keeps it, and its key.
	const named = "secretsprovider: gcpkms://projects/p/locations/l/keyRings/r/cryptoKeys/other\nencryptedkey: a2V5\n"
	write(named)
	if err := r.keepSecretsProvider(ctx, kms); err != nil {
		t.Fatal(err)
	}
	if got := read(); got != named {
		t.Errorf("a settings file that names a provider changed:\n%s", got)
	}

	// A file that names none gets the provider and keeps its config.
	write("config:\n  shop:pr: \"7\"\n")
	if err := r.keepSecretsProvider(ctx, kms); err != nil {
		t.Fatal(err)
	}
	if got := read(); !strings.Contains(got, "secretsprovider: "+kms) || !strings.Contains(got, `shop:pr: "7"`) {
		t.Errorf("settings with config and no provider:\n%s", got)
	}

	// A file that does not load is an error, and stays as it is.
	write("secretsprovider: [\n")
	if err := r.keepSecretsProvider(ctx, kms); err == nil {
		t.Error("a settings file that does not load was accepted")
	}
	if got := read(); got != "secretsprovider: [\n" {
		t.Errorf("a settings file that does not load was overwritten:\n%s", got)
	}
}

// TestExtraTargetsFromDeployment verifies that targeted updates include both
// dependent orphans removed from the graph and pending-delete resources
// (`"delete": true`) left behind by an interrupted create-before-replace
// rollout, while skipping Pulumi internal resources and deduplicating URNs.
func TestExtraTargetsFromDeployment(t *testing.T) {
	const (
		stackURN         = "urn:pulumi:prod::shop::pulumi:pulumi:Stack::shop-prod"
		providerURN      = "urn:pulumi:prod::shop::pulumi:providers:cloudflare::default"
		bucketURN        = "urn:pulumi:prod::shop::cloudflare:index/r2Bucket:R2Bucket::storage.bucket"
		orphanDirectURN  = "urn:pulumi:prod::shop::cloudflare:index/apiToken:ApiToken::old.token"
		orphanNestedURN  = "urn:pulumi:prod::shop::random:index/randomId:RandomId::old.nested"
		unrelatedOrphURN = "urn:pulumi:prod::shop::random:index/randomId:RandomId::unrelated.orphan"
		pendingDeleteURN = "urn:pulumi:prod::shop::cloudflare:index/workerVersion:WorkerVersion::worker.version"
		liveWorkerURN    = "urn:pulumi:prod::shop::cloudflare:index/worker:Worker::worker.worker"
	)

	deployment := []byte(`{
		"resources": [
			{"urn": "` + stackURN + `", "type": "pulumi:pulumi:Stack", "delete": true},
			{"urn": "` + providerURN + `", "type": "pulumi:providers:cloudflare", "delete": true},
			{"urn": "` + bucketURN + `", "type": "cloudflare:index/r2Bucket:R2Bucket"},
			{"urn": "` + orphanDirectURN + `", "type": "cloudflare:index/apiToken:ApiToken", "dependencies": ["` + bucketURN + `"]},
			{"urn": "` + orphanNestedURN + `", "type": "random:index/randomId:RandomId", "propertyDependencies": {"keepers": ["` + orphanDirectURN + `"]}},
			{"urn": "` + unrelatedOrphURN + `", "type": "random:index/randomId:RandomId"},
			{"urn": "` + liveWorkerURN + `", "type": "cloudflare:index/worker:Worker"},
			{"urn": "` + pendingDeleteURN + `", "type": "cloudflare:index/workerVersion:WorkerVersion", "delete": false},
			{"urn": "` + pendingDeleteURN + `", "type": "cloudflare:index/workerVersion:WorkerVersion", "delete": true}
		]
	}`)

	graphKeys := map[string]string{
		"storage.bucket": "storage_bucket",
		"worker.worker":  "worker_worker",
		"worker.version": "worker_version",
	}

	got, err := extraTargetsFromDeployment(deployment, graphKeys, []string{"storage.bucket"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		orphanDirectURN,
		pendingDeleteURN,
		orphanNestedURN,
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("extraTargetsFromDeployment:\n got: %v\nwant: %v", got, want)
	}

	// Empty deployment produces no extra targets.
	empty, err := extraTargetsFromDeployment(nil, graphKeys, []string{"storage.bucket"})
	if err != nil {
		t.Fatal(err)
	}
	if len(empty) != 0 {
		t.Fatalf("empty deployment returned %v, want empty", empty)
	}
}
