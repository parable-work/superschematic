package pulumi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/blang/semver"
	"github.com/pulumi/pulumi/sdk/v3/go/auto"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource/plugin"

	ir "github.com/parable-work/superschematic/ir"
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

// TestRepointDefaultProvidersInDeployment covers both single-provider upgrades
// (renaming `default_6_22_0` -> `default_6_25_0` in place) and interrupted
// partial-upgrade states where both `default_6_22_0` and `default_6_25_0` exist
// in the snapshot (merging into `default_6_25_0` and preserving snapshot order
// so the provider precedes every resource that references it).
func TestRepointDefaultProvidersInDeployment(t *testing.T) {
	versions := map[string]string{"cloudflare": "6.25.0"}

	// Case 1: clean upgrade with only the old default provider in state.
	single := []byte(`{
		"manifest": {"time": "2026-12-09T00:00:00Z"},
		"resources": [
			{"urn": "urn:pulumi:prod::shop::pulumi:pulumi:Stack::shop-prod", "type": "pulumi:pulumi:Stack"},
			{"urn": "urn:pulumi:prod::shop::pulumi:providers:cloudflare::default_6_22_0", "id": "old-id", "type": "pulumi:providers:cloudflare", "inputs": {"version": "6.22.0"}, "outputs": {"version": "6.22.0"}},
			{"urn": "urn:pulumi:prod::shop::pulumi:providers:cloudflare::explicit", "id": "exp-id", "type": "pulumi:providers:cloudflare", "inputs": {"version": "6.22.0"}},
			{"urn": "urn:pulumi:prod::shop::cloudflare:index/worker:Worker::api.worker", "type": "cloudflare:index/worker:Worker", "provider": "urn:pulumi:prod::shop::pulumi:providers:cloudflare::default_6_22_0::old-id"}
		]
	}`)
	got, changed, err := repointDefaultProvidersInDeployment(single, versions, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("expected single-provider deployment to change")
	}
	s := string(got)
	if strings.Contains(s, "default_6_22_0") {
		t.Fatalf("stale default provider remained:\n%s", s)
	}
	if !strings.Contains(s, `"urn":"urn:pulumi:prod::shop::pulumi:providers:cloudflare::default_6_25_0"`) ||
		!strings.Contains(s, `"provider":"urn:pulumi:prod::shop::pulumi:providers:cloudflare::default_6_25_0::old-id"`) ||
		!strings.Contains(s, `"version":"6.25.0"`) ||
		!strings.Contains(s, `"urn":"urn:pulumi:prod::shop::pulumi:providers:cloudflare::explicit"`) {
		t.Fatalf("unexpected rewritten deployment:\n%s", s)
	}

	// Re-running on an already-migrated deployment is a no-op.
	if _, again, err := repointDefaultProvidersInDeployment(got, versions, nil); err != nil || again {
		t.Fatalf("second pass changed=%v err=%v, want false nil", again, err)
	}

	// Case 2: interrupted upgrade where the new default provider was appended
	// after an untargeted resource still referencing the old default provider.
	split := []byte(`{
		"resources": [
			{"urn": "urn:pulumi:prod::shop::pulumi:pulumi:Stack::shop-prod", "type": "pulumi:pulumi:Stack"},
			{"urn": "urn:pulumi:prod::shop::pulumi:providers:cloudflare::default_6_22_0", "id": "old-id", "type": "pulumi:providers:cloudflare", "inputs": {"version": "6.22.0"}, "outputs": {"version": "6.22.0"}},
			{"urn": "urn:pulumi:prod::shop::cloudflare:index/workerVersion:WorkerVersion::api.version", "type": "cloudflare:index/workerVersion:WorkerVersion", "provider": "urn:pulumi:prod::shop::pulumi:providers:cloudflare::default_6_22_0::old-id"},
			{"urn": "urn:pulumi:prod::shop::pulumi:providers:cloudflare::default_6_25_0", "id": "new-id", "type": "pulumi:providers:cloudflare", "inputs": {"version": "6.25.0"}, "outputs": {"version": "6.25.0"}},
			{"urn": "urn:pulumi:prod::shop::cloudflare:index/worker:Worker::api.worker", "type": "cloudflare:index/worker:Worker", "provider": "urn:pulumi:prod::shop::pulumi:providers:cloudflare::default_6_25_0::new-id"}
		]
	}`)
	merged, changed, err := repointDefaultProvidersInDeployment(split, versions, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("expected split-provider deployment to change")
	}
	ms := string(merged)
	if strings.Contains(ms, "default_6_22_0") || strings.Contains(ms, "old-id") {
		t.Fatalf("stale provider remained after merge:\n%s", ms)
	}
	provIdx := strings.Index(ms, `"urn":"urn:pulumi:prod::shop::pulumi:providers:cloudflare::default_6_25_0"`)
	verIdx := strings.Index(ms, `"urn":"urn:pulumi:prod::shop::cloudflare:index/workerVersion:WorkerVersion::api.version"`)
	if provIdx < 0 || verIdx < 0 || provIdx >= verIdx {
		t.Fatalf("merged target provider must precede dependent resource (provIdx=%d verIdx=%d):\n%s", provIdx, verIdx, ms)
	}
	if !strings.Contains(ms, `"provider":"urn:pulumi:prod::shop::pulumi:providers:cloudflare::default_6_25_0::new-id"`) {
		t.Fatalf("dependent resource not repointed to new provider:\n%s", ms)
	}
}

// TestTakeOutOfState covers the state edit of a hand-over: what leaves the
// state, what stays, and the references of what stays.
func TestTakeOutOfState(t *testing.T) {
	const (
		prefix    = "urn:pulumi:preview.pr-7::shop::"
		stackURN  = prefix + "pulumi:pulumi:Stack::shop-preview.pr-7"
		typeGrant = "gcp:projects/iAMMember:IAMMember"
		typeRun   = "gcp:cloudrunv2/service:Service"
		typeGroup = "kubernetes:yaml/v2:ConfigGroup"
		grantURN  = prefix + typeGrant + "::api.grant"
		ownURN    = prefix + typeGrant + "::api.own"
		otherURN  = prefix + typeRun + "::api.grant"
		runURN    = prefix + typeRun + "::api.service"
		childURN  = prefix + typeGrant + "$" + typeRun + "::api.child"
		groupURN  = prefix + typeGroup + "::api.route"
		partURN   = prefix + typeGroup + "$kubernetes:gateway.networking.k8s.io/v1:HTTPRoute::shop/api-route"
		oldRunURN = prefix + typeRun + "::api.old"
	)
	nodes := map[string]parentNode{
		"api.grant": {typ: typeGrant, id: "acme/role/api"},
		"api.route": {typ: typeGroup},
	}
	inherited := func(t *testing.T, state string) map[int]handOver {
		t.Helper()
		resources, err := stateResources([]byte(state))
		if err != nil {
			t.Fatal(err)
		}
		decided := map[int]handOver{}
		for i, res := range resources {
			if node, ok := nodes[urnName(res.URN)]; ok && node.holds(res) {
				decided[i] = handOver{leaves: true}
			}
		}
		return decided
	}
	stack := `{"urn": "` + stackURN + `", "custom": false, "type": "pulumi:pulumi:Stack"}`
	grant := `{"urn": "` + grantURN + `", "custom": true, "id": "acme/role/api", "type": "` + typeGrant + `", "parent": "` + stackURN + `"}`
	oldGrant := func(id string) string {
		return `{"urn": "` + grantURN + `", "custom": true, "delete": true, "id": "` + id + `", "type": "` + typeGrant + `", "parent": "` + stackURN + `"}`
	}
	service := func(urn, fields string) string {
		return `{"urn": "` + urn + `", "custom": true, "id": "s", "type": "` + typeRun + `"` + fields + `}`
	}

	cases := []struct {
		name      string
		resources []string
		want      []string // the resources that stay
		taken     []string // the URN and ID of each that leaves
	}{
		{
			name:      "every kind of reference to a node that leaves goes with it",
			resources: []string{stack, grant, service(ownURN, ``), service(runURN, `, "parent": "`+stackURN+`", "dependencies": ["`+ownURN+`", "`+grantURN+`"], "propertyDependencies": {"a": ["`+grantURN+`"], "b": ["`+grantURN+`", "`+ownURN+`"], "c": []}, "deletedWith": "`+grantURN+`", "replaceWith": ["`+grantURN+`"]`)},
			want:      []string{stack, service(ownURN, ``), service(runURN, `, "parent": "`+stackURN+`", "dependencies": ["`+ownURN+`"], "propertyDependencies": {"a": [], "b": ["`+ownURN+`"], "c": []}, "replaceWith": []`)},
			taken:     []string{grantURN + " acme/role/api"},
		},
		{
			name:      "a child gets the parent of the node that leaves",
			resources: []string{stack, grant, service(childURN, `, "parent": "`+grantURN+`"`)},
			want:      []string{stack, service(childURN, `, "parent": "`+stackURN+`"`)},
			taken:     []string{grantURN + " acme/role/api"},
		},
		{
			name: "a component goes with what it made",
			resources: []string{
				stack,
				`{"urn": "` + groupURN + `", "custom": false, "type": "` + typeGroup + `", "parent": "` + stackURN + `"}`,
				service(partURN, `, "parent": "`+groupURN+`"`),
				service(childURN, `, "parent": "`+partURN+`"`),
				service(runURN, `, "dependencies": ["`+groupURN+`", "`+partURN+`"]`),
			},
			want:  []string{stack, service(runURN, `, "dependencies": []`)},
			taken: []string{groupURN + " ", partURN + " s", childURN + " s"},
		},
		{
			name:      "another type, ID or name stays",
			resources: []string{stack, service(otherURN, ``), strings.Replace(grant, "acme/role/api", "acme/role/own", 1), strings.Replace(grant, "::api.grant", "::api.own", 1), service(runURN, `, "dependencies": ["`+grantURN+`"]`)},
		},
		{
			name:      "an old half of the parent's ID leaves beside the node",
			resources: []string{stack, grant, service(runURN, `, "dependencies": ["`+grantURN+`"]`), oldGrant("acme/role/api")},
			want:      []string{stack, service(runURN, `, "dependencies": []`)},
			taken:     []string{grantURN + " acme/role/api", grantURN + " acme/role/api"},
		},
		{
			name: "an old half of the member's own ID stays, with what is deleted before it",
			resources: []string{
				stack, grant, oldGrant("acme/role/own"),
				service(runURN, `, "dependencies": ["`+grantURN+`"]`),
				service(oldRunURN, `, "delete": true, "dependencies": ["`+grantURN+`"]`),
			},
			want: []string{
				stack, oldGrant("acme/role/own"),
				service(runURN, `, "dependencies": []`),
				service(oldRunURN, `, "delete": true, "dependencies": ["`+grantURN+`"]`),
			},
			taken: []string{grantURN + " acme/role/api"},
		},
		{
			name:      "a node of the member's own ID keeps its references when an old half leaves",
			resources: []string{stack, oldGrant("acme/role/api"), strings.Replace(grant, "acme/role/api", "acme/role/own", 1), service(runURN, `, "dependencies": ["`+grantURN+`"]`)},
			want:      []string{stack, strings.Replace(grant, "acme/role/api", "acme/role/own", 1), service(runURN, `, "dependencies": ["`+grantURN+`"]`)},
			taken:     []string{grantURN + " acme/role/api"},
		},
	}
	// What the edit does not read stays as it is, a number past a float's
	// precision among it.
	wrap := func(resources []string) string {
		return `{"manifest": {"magic": "m"}, "secrets_providers": {"type": "passphrase"}, "pending_operations": [{"type": "creating", "n": 12345678901234567890}], "resources": [` + strings.Join(resources, ",") + `]}`
	}
	compact := func(data string) string {
		t.Helper()
		var v any
		dec := json.NewDecoder(strings.NewReader(data))
		dec.UseNumber()
		if err := dec.Decode(&v); err != nil {
			t.Fatalf("%v in %s", err, data)
		}
		out, err := json.MarshalIndent(v, "", " ")
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := wrap(tc.resources)
			out, taken, err := takeOutOfState([]byte(in), inherited(t, in))
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, res := range taken {
				got = append(got, res.URN+" "+res.ID)
			}
			if !slices.Equal(got, tc.taken) {
				t.Errorf("took out %q, want %q", got, tc.taken)
			}
			if len(tc.taken) == 0 {
				if string(out) != in {
					t.Errorf("a state that holds none of the parent's changed:\n%s", out)
				}
				return
			}
			if got, want := compact(string(out)), compact(wrap(tc.want)); got != want {
				t.Errorf("state:\n%s\nwant:\n%s", got, want)
			}
			if _, again, err := takeOutOfState(out, inherited(t, string(out))); err != nil || len(again) > 0 {
				t.Errorf("a second edit took out %v, error %v", again, err)
			}
		})
	}

	for _, empty := range []string{"", `{}`, `{"resources": null}`} {
		if out, taken, err := takeOutOfState([]byte(empty), map[int]handOver{0: {leaves: true}}); err != nil || len(taken) > 0 || string(out) != empty {
			t.Errorf("state %q became %q, took out %v, error %v", empty, out, taken, err)
		}
	}
	const broken = `{"resources": [{"urn": 1}]}`
	if _, _, err := takeOutOfState([]byte(broken), map[int]handOver{0: {leaves: true}}); err == nil {
		t.Error("a state that does not parse was edited")
	}
	if _, err := stateResources([]byte(broken)); err == nil {
		t.Error("a state that does not parse was read")
	}
}

// TestParentNodes covers which inherited nodes the parent's stack holds, by
// its outputs.
func TestParentNodes(t *testing.T) {
	node := func(id, typ string, inherited bool) *ir.Resource {
		return &ir.Resource{ID: id, Type: typ, Inherited: inherited}
	}
	prog, err := newProgram(&ir.ResolvedEnvironment{
		Stack: "Shop", Environment: "Preview", Extends: "Staging",
		Resources: &ir.ResourceGraph{Resources: []*ir.Resource{
			node("api.grant", "gcp:projects/iAMMember:IAMMember", true),
			node("api.missing", "gcp:projects/iAMMember:IAMMember", true),
			node("api.own", "gcp:projects/iAMMember:IAMMember", false),
			node("api.pending", "gcp:projects/iAMMember:IAMMember", true),
			node("api.route", "kubernetes:yaml/v2:ConfigGroup", true),
			node("cluster", "pulumi:providers:kubernetes", true),
		}},
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := prog.parentNodes(auto.OutputMap{
		"api.grant.id":   {Value: "acme/role/api"},
		"api.own.id":     {Value: "acme/role/own"},
		"api.pending.id": {Value: plugin.UnknownStringValue},
		"api.route.urn":  {Value: "urn:pulumi:staging::shop::kubernetes:yaml/v2:ConfigGroup::api.route"},
		"cluster.id":     {Value: "0f4e"},
	})
	want := map[string]parentNode{
		"api.grant": {typ: "gcp:projects/iAMMember:IAMMember", id: "acme/role/api"},
		"api.route": {typ: "kubernetes:yaml/v2:ConfigGroup"},
	}
	if !maps.Equal(got, want) {
		t.Errorf("the parent holds %v, want %v", got, want)
	}
}
