package workerdconfig_test

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/stack/workerdconfig"
)

func TestConfigMarshalAndExperimental(t *testing.T) {
	plain := workerdconfig.Config{
		Name:               "plain-worker",
		Main:               "main.js",
		CompatibilityDate:  workerdconfig.DefaultCompatibilityDate,
		CompatibilityFlags: []string{"nodejs_als"},
		NoBundle:           true,
		Vars:               map[string]string{"FOO": "bar"},
	}
	if plain.NeedsExperimental() {
		t.Fatal("plain worker should not require --experimental")
	}
	raw, err := plain.Marshal()
	if err != nil {
		t.Fatalf("Marshal plain: %v", err)
	}
	if !strings.HasSuffix(string(raw), "\n") {
		t.Fatal("expected trailing newline")
	}

	full := workerdconfig.Config{
		Name:               "full-worker",
		Main:               "main.js",
		CompatibilityDate:  workerdconfig.DefaultCompatibilityDate,
		CompatibilityFlags: []string{"nodejs_als"},
		NoBundle:           true,
		Exports: map[string]workerdconfig.Export{
			"MemoryStoreObject": {Type: "durable-object", Storage: "sqlite"},
		},
		DurableObjects: &workerdconfig.DurableObjects{
			Bindings: []workerdconfig.DurableObjectBinding{
				{Name: "MEMORY_STORE", ClassName: "MemoryStoreObject"},
			},
		},
		D1Databases: []workerdconfig.D1Database{
			{Binding: "DB", DatabaseName: "app-db"},
		},
		R2Buckets: []workerdconfig.R2Bucket{
			{Binding: "MEDIA", BucketName: "app-media"},
		},
		Workflows: []workerdconfig.Workflow{
			{Name: "job-run", Binding: "JOB_RUN", ClassName: "JobRun"},
		},
		Assets: &workerdconfig.Assets{
			Directory:      "./assets",
			Binding:        "ASSETS",
			RunWorkerFirst: true,
		},
		SecretsStoreSecrets: []workerdconfig.SecretsStoreSecret{
			{Binding: "STRIPE_KEY", StoreID: "local", SecretName: "stripe-key"},
		},
	}
	if !full.NeedsExperimental() {
		t.Fatal("full worker should require --experimental")
	}
	path := filepath.Join(t.TempDir(), "nested", workerdconfig.DefaultFilename)
	if err := full.WriteFile(path); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(written, &decoded); err != nil {
		t.Fatalf("Unmarshal written json: %v\n%s", err, written)
	}
	if decoded["main"] != "main.js" || decoded["no_bundle"] != true {
		t.Fatalf("unexpected decoded config: %v", decoded)
	}
}

func TestConfigValidateRefusals(t *testing.T) {
	cases := []struct {
		name string
		cfg  workerdconfig.Config
		want string
	}{
		{
			name: "missing main and assets",
			cfg:  workerdconfig.Config{Name: "empty"},
			want: "either main or assets.directory",
		},
		{
			name: "invalid compatibility date",
			cfg:  workerdconfig.Config{Main: "main.js", CompatibilityDate: "2026/09/15"},
			want: "invalid compatibility_date",
		},
		{
			name: "duplicate binding across var and d1",
			cfg: workerdconfig.Config{
				Main:        "main.js",
				Vars:        map[string]string{"DB": "oops"},
				D1Databases: []workerdconfig.D1Database{{Binding: "DB", DatabaseName: "app"}},
			},
			want: "duplicate binding",
		},
		{
			name: "unsupported export storage",
			cfg: workerdconfig.Config{
				Main:    "main.js",
				Exports: map[string]workerdconfig.Export{"Obj": {Type: "durable-object", Storage: "postgres"}},
			},
			want: "unsupported storage",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestSecretEnvVar(t *testing.T) {
	if got, want := workerdconfig.SecretEnvVar("api-key"), "WORKERD_SECRET_API_KEY"; got != want {
		t.Fatalf("SecretEnvVar(api-key) = %q, want %q", got, want)
	}
	if got, want := workerdconfig.SecretEnvVar("Payments.STRIPE_KEY"), "WORKERD_SECRET_PAYMENTS_STRIPE_KEY"; got != want {
		t.Fatalf("SecretEnvVar(Payments.STRIPE_KEY) = %q, want %q", got, want)
	}
}

// TestComposedDataDirs: an image makes a directory for every disk a composed
// workerd.capnp may name, single or clustered, and none for the data
// directory itself, which it makes anyway.
func TestComposedDataDirs(t *testing.T) {
	want := map[string]bool{}
	for _, disk := range append(workerdconfig.ComposedDisks(false), workerdconfig.ComposedDisks(true)...) {
		if disk.Dir != "" {
			want[disk.Dir] = true
		}
	}
	if got := workerdconfig.ComposedDataDirs(); !slices.Equal(got, slices.Sorted(maps.Keys(want))) {
		t.Errorf("ComposedDataDirs() = %q, want the directories of the disks, %v", got, want)
	}
}
