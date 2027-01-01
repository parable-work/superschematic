package pulumi_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/parable-work/superschematic/extensions/pulumi"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// requirePulumi skips a test that runs the pulumi CLI when the CLI is not
// on PATH. Under SUPERSCHEMATIC_REQUIRE_PULUMI=1, as CI sets it, a missing
// CLI fails the test instead: there a skip is a broken gate.
func requirePulumi(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("pulumi"); err != nil {
		if os.Getenv("SUPERSCHEMATIC_REQUIRE_PULUMI") == "1" {
			t.Fatal("SUPERSCHEMATIC_REQUIRE_PULUMI=1, but the pulumi CLI is not on PATH")
		}
		t.Skip("the pulumi CLI is not on PATH")
	}
}

// passphraseBackend is a file:// backend in a temporary directory, with
// the passphrase secrets provider: state that needs no cloud credentials.
func passphraseBackend(t *testing.T) registry.StateBackend {
	return registry.StateBackend{URL: "file://" + t.TempDir(), SecretsProvider: pulumi.PassphraseProvider}
}

// renderRequest renders env into a new directory and returns a request
// over it.
func renderRequest(t *testing.T, p *pulumi.Provisioner, env *ir.ResolvedEnvironment, params map[string]string, backend registry.StateBackend) registry.ProvisionRequest {
	t.Helper()
	req := registry.ProvisionRequest{Environment: env, Parameters: params, Dir: t.TempDir(), Backend: backend}
	if err := p.Render(env, req.Dir); err != nil {
		t.Fatal(err)
	}
	return req
}

// TestRequestChecks covers the refusals a run makes before it starts the
// CLI, so they need none.
func TestRequestChecks(t *testing.T) {
	p := new(pulumi.Provisioner)
	backend := registry.StateBackend{URL: "file:///nowhere", SecretsProvider: pulumi.PassphraseProvider}
	member := previewEnvironment(8, false)
	stale := renderRequest(t, p, previewEnvironment(8, false), map[string]string{"pr": "1"}, backend)
	stale.Environment = previewEnvironment(9, false)
	cases := []struct {
		name string
		req  registry.ProvisionRequest
		want string
	}{
		{"no environment", registry.ProvisionRequest{Dir: t.TempDir(), Backend: backend}, "no environment"},
		{"no program", registry.ProvisionRequest{Environment: sharedEnvironment(), Dir: t.TempDir(), Backend: backend}, "render environment Shared first"},
		{"stale program", stale, "render it again"},
		{"missing parameter", renderRequest(t, p, member, nil, backend), "takes parameters [pr]"},
		{"bad parameter value", renderRequest(t, p, member, map[string]string{"pr": "a b"}, backend), "a value is letters"},
		{"no backend", renderRequest(t, p, sharedEnvironment(), nil, registry.StateBackend{SecretsProvider: "passphrase"}), "no state backend"},
		{"no secrets provider", renderRequest(t, p, sharedEnvironment(), nil, registry.StateBackend{URL: "file:///nowhere"}), "no secrets provider"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := p.Plan(context.Background(), tc.req)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an error containing %q", err, tc.want)
			}
		})
	}
}

// TestNoCLI checks that every run fails with ErrNoCLI when the pulumi CLI
// is not on PATH, and that Render needs no CLI.
func TestNoCLI(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	p := new(pulumi.Provisioner)
	env := sharedEnvironment()
	req := renderRequest(t, p, env, nil, passphraseBackend(t))
	ctx := context.Background()
	_, planErr := p.Plan(ctx, req)
	_, outErr := p.Outputs(ctx, req)
	for name, err := range map[string]error{
		"plan":    planErr,
		"apply":   p.Apply(ctx, req, *env.DeployOrder[0]),
		"destroy": p.Destroy(ctx, req),
		"outputs": outErr,
	} {
		if !errors.Is(err, pulumi.ErrNoCLI) {
			t.Errorf("%s: got %v, want ErrNoCLI", name, err)
		}
	}
	if !strings.Contains(pulumi.ErrNoCLI.Error(), "not on PATH") {
		t.Errorf("ErrNoCLI says %q", pulumi.ErrNoCLI)
	}
}

// syncBuffer collects the CLI's progress for a failing test's log.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestProvisionRandom runs every operation against a file:// backend with
// the random provider, which needs no cloud credentials: a parent
// environment, then a member of a parameterized environment that inherits
// the parent's node, applied a step at a time, changed, read from a fresh
// directory and destroyed.
func TestProvisionRandom(t *testing.T) {
	requirePulumi(t)
	ctx := context.Background()
	progress := &syncBuffer{}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("pulumi progress:\n%s", progress.buf.String())
		}
	})
	p := pulumi.Extension{
		ProviderVersions: map[string]string{"random": randomVersion},
		Env:              map[string]string{"PULUMI_CONFIG_PASSPHRASE": "superschematic-test"},
		Progress:         progress,
	}.Provisioner()
	backend := passphraseBackend(t)

	// A member whose parent has no stack yet fails before it runs.
	member := renderRequest(t, p, previewEnvironment(8, true), map[string]string{"pr": "7"}, backend)
	if _, err := p.Plan(ctx, member); err == nil || !strings.Contains(err.Error(), "apply Shared first") {
		t.Fatalf("plan before the parent is applied: got %v", err)
	}

	// The parent: one node in one step, which is the last step.
	shared := renderRequest(t, p, sharedEnvironment(), nil, backend)
	expectPlan(t, p, shared, "shared.pet:create")
	if err := p.Apply(ctx, shared, *shared.Environment.DeployOrder[0]); err != nil {
		t.Fatal(err)
	}
	sharedOut := outputs(t, p, shared)
	pet, _ := sharedOut["shared.pet"]["id"].(string)
	if !strings.HasPrefix(pet, "demo-") {
		t.Fatalf("shared.pet.id is %q", pet)
	}
	expectPlan(t, p, shared)

	// The member plans its own nodes and none of the parent's.
	expectPlan(t, p, member, "api.id:create", "api.name:create", "api.suffix:create")

	// Each step applies its own nodes only.
	steps := member.Environment.DeployOrder
	if err := p.Apply(ctx, member, *steps[0]); err != nil {
		t.Fatal(err)
	}
	out := outputs(t, p, member)
	if _, ok := out["api.id"]; ok {
		t.Errorf("api.id was applied with the infrastructure step: %v", out)
	}
	suffix, _ := out["api.suffix"]["result"].(string)
	if !regexp.MustCompile(`^[a-z0-9]{8}$`).MatchString(suffix) {
		t.Errorf("api.suffix.result is %q", suffix)
	}
	for _, step := range steps[1:] {
		if err := p.Apply(ctx, member, *step); err != nil {
			t.Fatal(err)
		}
	}
	out = outputs(t, p, member)
	// A random ID's hex carries its prefix, which reads the parameter.
	hex, _ := out["api.id"]["hex"].(string)
	if !regexp.MustCompile(`^api-7-[0-9a-f]{8}$`).MatchString(hex) {
		t.Errorf("api.id.hex is %q", hex)
	}
	if id, _ := out["api.id"]["id"].(string); id == "" {
		t.Error("api.id.id is empty")
	}
	if name, _ := out["api.name"]["id"].(string); !strings.HasPrefix(name, hex+"-") {
		t.Errorf("api.name.id is %q, want it prefixed with %s", name, hex)
	}
	if got := out["shared.pet"]["id"]; got != pet {
		t.Errorf("the member reads the inherited pet as %v, want %s", got, pet)
	}
	expectPlan(t, p, member)

	// The state lives in the backend: a fresh directory, as a CI checkout
	// has, plans no change.
	fresh := renderRequest(t, p, member.Environment, member.Parameters, backend)
	expectPlan(t, p, fresh)

	// A changed property replaces its node, and a node the graph no longer
	// has is deleted by the last step that holds nodes.
	changed := renderRequest(t, p, previewEnvironment(10, false), member.Parameters, backend)
	changes := plan(t, p, changed)
	for _, want := range []string{"api.suffix:replace", "api.name:delete"} {
		if !strings.Contains(changes, want) {
			t.Errorf("plan of the change lacks %s:\n%s", want, changes)
		}
	}
	for _, step := range changed.Environment.DeployOrder {
		if err := p.Apply(ctx, changed, *step); err != nil {
			t.Fatal(err)
		}
	}
	out = outputs(t, p, changed)
	if _, ok := out["api.name"]; ok {
		t.Errorf("api.name survived the last step: %v", out)
	}
	if suffix, _ := out["api.suffix"]["result"].(string); len(suffix) != 10 {
		t.Errorf("api.suffix.result is %q after the change to length 10", suffix)
	}
	expectPlan(t, p, changed)

	// Another member is a stack of its own.
	other := renderRequest(t, p, previewEnvironment(10, false), map[string]string{"pr": "8"}, backend)
	expectPlan(t, p, other, "api.id:create", "api.suffix:create")
	if err := p.Destroy(ctx, other); err != nil {
		t.Fatal(err)
	}

	// Destroy removes the member's stack and its settings file; a second
	// destroy finds nothing to do.
	if err := p.Destroy(ctx, changed); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Outputs(ctx, changed); err == nil || !strings.Contains(err.Error(), "apply it first") {
		t.Errorf("outputs after destroy: got %v", err)
	}
	if matches, _ := filepath.Glob(filepath.Join(changed.Dir, "Pulumi.*.yaml")); len(matches) > 0 {
		t.Errorf("destroy left %v", matches)
	}
	if err := p.Destroy(ctx, changed); err != nil {
		t.Errorf("a second destroy: %v", err)
	}
	if err := p.Destroy(ctx, shared); err != nil {
		t.Fatal(err)
	}
}

// TestProvisionHandOver covers a node that becomes Inherited after the
// member was deployed with the node as its own. The random provider runs
// each operation, and the CLI's progress says what it deletes: where the
// parent's stack holds the same resource, a deploy and a destroy of the
// member delete it from neither stack, and where the resource is the
// member's alone, both delete it.
func TestProvisionHandOver(t *testing.T) {
	requirePulumi(t)
	const grant = "shared.grant"
	owning := func() *ir.ResolvedEnvironment { return withGrant(previewEnvironment(8, false), false) }
	inheriting := func() *ir.ResolvedEnvironment { return withGrant(previewEnvironment(8, false), true) }
	parent := func() *ir.ResolvedEnvironment { return withGrant(sharedEnvironment(), false) }

	t.Run("a deploy leaves the parent's node", func(t *testing.T) {
		t.Parallel()
		h := newHandOver(t)
		// The member makes the grant before its parent does.
		h.apply(sharedEnvironment())
		h.apply(owning())
		h.apply(parent())
		id := outputs(t, h.p, h.request(parent()))[grant]["id"]
		member := h.request(inheriting())
		before := outputs(t, h.p, member)
		if id == nil || id == "" || before["api.suffix"]["result"] == nil {
			t.Fatalf("the parent's grant is %v, and the member holds %v", id, before)
		}

		// In the member's state, api.suffix depends on the grant that leaves.
		// The plan writes no state, and says the same before and after.
		expectPlan(t, h.p, member)
		if got := h.deleted(func() { h.apply(inheriting()) }); len(got) > 0 {
			t.Errorf("the deploy deleted %v", got)
		}
		if line := "preview.pr-7 no longer holds shared.grant, which stack shared holds"; strings.Count(h.progress.String(), line) != 1 {
			t.Errorf("the progress does not say once that %q", line)
		}
		expectPlan(t, h.p, member)
		after := outputs(t, h.p, member)
		if got, want := after["api.suffix"]["result"], before["api.suffix"]["result"]; got != want {
			t.Errorf("the deploy replaced api.suffix: %v, was %v", got, want)
		}
		if got := after[grant]["id"]; got != id {
			t.Errorf("the member reads the grant as %v, want the parent's %v", got, id)
		}
		h.expectDestroy(inheriting(), "api.id", "api.suffix")
		h.expectHeld(parent(), grant, id)
	})

	t.Run("a destroy leaves the parent's node", func(t *testing.T) {
		t.Parallel()
		h := newHandOver(t)
		h.apply(parent())
		id := outputs(t, h.p, h.request(parent()))[grant]["id"]
		h.apply(owning())
		h.expectDestroy(inheriting(), "api.id", "api.suffix")
		h.expectHeld(parent(), grant, id)
	})

	t.Run("a parent that lacks the node", func(t *testing.T) {
		t.Parallel()
		h := newHandOver(t)
		h.apply(sharedEnvironment())
		h.apply(owning())
		member := h.request(inheriting())
		if _, err := h.p.Plan(h.ctx, member); err == nil || !strings.Contains(err.Error(), "apply Shared first") {
			t.Errorf("plan: got %v", err)
		}
		if err := h.p.Apply(h.ctx, member, *member.Environment.DeployOrder[0]); err == nil || !strings.Contains(err.Error(), "apply Shared first") {
			t.Errorf("apply: got %v", err)
		}
		h.expectDestroy(inheriting(), "api.id", "api.suffix", grant)
	})

	t.Run("a parent with no stack", func(t *testing.T) {
		t.Parallel()
		h := newHandOver(t)
		h.apply(sharedEnvironment())
		h.apply(owning())
		h.expectDestroy(sharedEnvironment(), "shared.pet")
		h.expectDestroy(inheriting(), "api.id", "api.suffix", grant)
	})

	// A resource the member made for itself under a node it now inherits is
	// not the parent's, and the deploy deletes it as the plan says.
	t.Run("a resource of the member's own", func(t *testing.T) {
		t.Parallel()
		h := newHandOver(t)
		h.apply(sharedEnvironment())
		id := outputs(t, h.p, h.request(sharedEnvironment()))["shared.pet"]["id"]
		h.apply(withOwnPet(previewEnvironment(8, false)))
		member := previewEnvironment(8, false)
		if changes := plan(t, h.p, h.request(member)); !strings.Contains(changes, "shared.pet:delete") {
			t.Errorf("the plan does not delete the member's own pet:\n%s", changes)
		}
		if got := h.deleted(func() { h.apply(member) }); !slices.Contains(got, "shared.pet") {
			t.Errorf("the deploy deleted %v, want the member's own shared.pet", got)
		}
		expectPlan(t, h.p, h.request(member))
		h.expectHeld(sharedEnvironment(), "shared.pet", id)
	})
}

// TestProvisionSharedNodes covers an environment that was deployed with a
// node for each workload that makes a grant, and whose workloads now share
// one node for each grant. The next deploy moves the grants in the state:
// it deletes none that a node still makes, which would take it from the
// node's workloads, and makes none anew.
func TestProvisionSharedNodes(t *testing.T) {
	requirePulumi(t)
	t.Parallel()
	const shared = "app@acme.grant"
	// The environment has three steps, and its parent's stack.
	environment := func(grants ...*ir.Resource) *ir.ResolvedEnvironment {
		return withGrants(previewEnvironment(8, true), grants...)
	}
	deployed := func(t *testing.T) (*handOver, map[string]map[string]any) {
		h := newHandOver(t)
		h.apply(sharedEnvironment())
		before := environment(grant("api.grant", "app"), grant("desk.grant", "app"))
		h.apply(before)
		out := outputs(t, h.p, h.request(before))
		if id := out["api.grant"]["id"]; id == nil || id != out["desk.grant"]["id"] {
			t.Fatalf("the two nodes hold %v and %v, want one resource", id, out["desk.grant"]["id"])
		}
		return h, out
	}

	t.Run("two workloads on one account", func(t *testing.T) {
		t.Parallel()
		h, before := deployed(t)
		after := environment(grant(shared, "app"))
		expectPlan(t, h.p, h.request(after))
		if got := h.changed(func() { h.apply(after) }); len(got) > 0 {
			t.Errorf("the deploy changed %v", got)
		}
		if line := "preview.pr-7 holds api.grant, desk.grant as " + shared + " now"; strings.Count(h.progress.String(), line) != 1 {
			t.Errorf("the progress does not say once that %q", line)
		}
		h.expectHeld(after, shared, before["api.grant"]["id"])
		for _, id := range []string{"api.suffix", "api.id", "api.name"} {
			if got, want := outputs(t, h.p, h.request(after))[id]["id"], before[id]["id"]; got != want {
				t.Errorf("the deploy replaced %s: %v, was %v", id, got, want)
			}
		}
		// The last workload that needs the grant takes it along.
		h.expectDestroy(after, "api.id", "api.name", "api.suffix", shared)
	})

	t.Run("a workload on an account of its own", func(t *testing.T) {
		t.Parallel()
		h, before := deployed(t)
		after := environment(grant(shared, "app"), grant("desk.grant", "desk"))
		expectPlan(t, h.p, h.request(after), "desk.grant:create")
		if got := h.changed(func() { h.apply(after) }); !slices.Equal(got, []string{"desk.grant created"}) {
			t.Errorf("the deploy changed %v, want desk.grant created alone", got)
		}
		h.expectHeld(after, shared, before["api.grant"]["id"])
	})

	t.Run("another account", func(t *testing.T) {
		t.Parallel()
		h, before := deployed(t)
		after := environment(grant("pods@acme.grant", "pods"))
		expectPlan(t, h.p, h.request(after), "api.grant:delete", "desk.grant:delete", "pods@acme.grant:create")
		if got, want := h.changed(func() { h.apply(after) }), []string{"api.grant deleted", "desk.grant deleted", "pods@acme.grant created"}; !slices.Equal(got, want) {
			t.Errorf("the deploy changed %v, want %v", got, want)
		}
		if got := outputs(t, h.p, h.request(after))["pods@acme.grant"]["id"]; got == nil || got == before["api.grant"]["id"] {
			t.Errorf("the grant to the new account is %v", got)
		}
		expectPlan(t, h.p, h.request(after))
	})
}

// TestProvisionSharedNodesOfAParent covers a member and its parent that were
// both deployed with a node for each workload that makes a grant. Neither
// the member's deploy nor its destroy deletes the grant the parent's stack
// holds, whichever ID it holds it under.
func TestProvisionSharedNodesOfAParent(t *testing.T) {
	requirePulumi(t)
	t.Parallel()
	const shared = "app@acme.grant"
	oldParent := func() *ir.ResolvedEnvironment { return withGrants(sharedEnvironment(), grant("api.grant", "app")) }
	parent := func() *ir.ResolvedEnvironment { return withGrants(sharedEnvironment(), grant(shared, "app")) }
	oldMember := func() *ir.ResolvedEnvironment {
		return withGrants(previewEnvironment(8, false), grant("api.grant", "app"), grant("desk.grant", "app"))
	}
	member := func() *ir.ResolvedEnvironment {
		inherited := grant(shared, "app")
		inherited.Inherited = true
		return withGrants(previewEnvironment(8, false), inherited)
	}
	deployed := func(t *testing.T) (*handOver, any) {
		h := newHandOver(t)
		h.apply(oldParent())
		h.apply(oldMember())
		return h, outputs(t, h.p, h.request(oldParent()))["api.grant"]["id"]
	}

	t.Run("a destroy before the parent's next deploy", func(t *testing.T) {
		t.Parallel()
		h, id := deployed(t)
		h.expectDestroy(member(), "api.id", "api.suffix")
		h.expectHeld(oldParent(), "api.grant", id)
	})

	t.Run("a deploy after the parent's", func(t *testing.T) {
		t.Parallel()
		h, id := deployed(t)
		if _, err := h.p.Plan(h.ctx, h.request(member())); err == nil || !strings.Contains(err.Error(), "apply Shared first") {
			t.Errorf("plan before the parent's deploy: got %v", err)
		}
		if got := h.changed(func() { h.apply(parent()); h.apply(member()) }); len(got) > 0 {
			t.Errorf("the deploys changed %v", got)
		}
		expectPlan(t, h.p, h.request(member()))
		h.expectDestroy(member(), "api.id", "api.suffix")
		h.expectHeld(parent(), shared, id)
	})
}

// handOver runs a parent and its member 7 in a backend of their own, and
// reads what the CLI says it deletes.
type handOver struct {
	t        *testing.T
	ctx      context.Context
	p        *pulumi.Provisioner
	progress *syncBuffer
	backend  registry.StateBackend
}

func newHandOver(t *testing.T) *handOver {
	h := &handOver{t: t, ctx: context.Background(), progress: &syncBuffer{}, backend: passphraseBackend(t)}
	h.p = pulumi.Extension{
		ProviderVersions: map[string]string{"random": randomVersion},
		Env:              map[string]string{"PULUMI_CONFIG_PASSPHRASE": "superschematic-test"},
		Progress:         h.progress,
	}.Provisioner()
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("pulumi progress:\n%s", h.progress.String())
		}
	})
	return h
}

// request renders env in a new directory: the parent, or member 7.
func (h *handOver) request(env *ir.ResolvedEnvironment) registry.ProvisionRequest {
	h.t.Helper()
	var params map[string]string
	if len(env.Parameters) > 0 {
		params = map[string]string{"pr": "7"}
	}
	return renderRequest(h.t, h.p, env, params, h.backend)
}

// apply deploys every step of env.
func (h *handOver) apply(env *ir.ResolvedEnvironment) {
	h.t.Helper()
	req := h.request(env)
	for _, step := range env.DeployOrder {
		if err := h.p.Apply(h.ctx, req, *step); err != nil {
			h.t.Fatal(err)
		}
	}
}

// deletedLine is the CLI's progress line of a deleted node.
var deletedLine = regexp.MustCompile(`(?m)^ *- +random:\S+ (\S+) deleted`)

// deleted runs f and returns the nodes it deleted, sorted.
func (h *handOver) deleted(f func()) []string {
	h.t.Helper()
	from := len(h.progress.String())
	f()
	var nodes []string
	for _, match := range deletedLine.FindAllStringSubmatch(h.progress.String()[from:], -1) {
		nodes = append(nodes, match[1])
	}
	slices.Sort(nodes)
	return nodes
}

// changedLine is the CLI's progress line of a resource it has changed.
var changedLine = regexp.MustCompile(`(?m)^ *[-+~]+ +random:\S+ (\S+) (created|updated|replaced|deleted)`)

// changed runs f and returns what it did to each node it changed, sorted.
func (h *handOver) changed(f func()) []string {
	h.t.Helper()
	from := len(h.progress.String())
	f()
	var out []string
	for _, match := range changedLine.FindAllStringSubmatch(h.progress.String()[from:], -1) {
		out = append(out, match[1]+" "+match[2])
	}
	slices.Sort(out)
	return out
}

// expectDestroy destroys env and checks the nodes that deletes.
func (h *handOver) expectDestroy(env *ir.ResolvedEnvironment, want ...string) {
	h.t.Helper()
	got := h.deleted(func() {
		if err := h.p.Destroy(h.ctx, h.request(env)); err != nil {
			h.t.Fatal(err)
		}
	})
	if !slices.Equal(got, want) {
		h.t.Errorf("destroy of %s deleted %v, want %v", env.Environment, got, want)
	}
}

// expectHeld checks that env's stack plans no change and holds a node of an
// ID.
func (h *handOver) expectHeld(env *ir.ResolvedEnvironment, node string, id any) {
	h.t.Helper()
	req := h.request(env)
	expectPlan(h.t, h.p, req)
	if got := outputs(h.t, h.p, req)[node]["id"]; got != id {
		h.t.Errorf("%s of %s is %v, was %v", node, env.Environment, got, id)
	}
}

// TestStateBackendEnv: the CLI reads what the state store gives a run in
// StateBackend.Env, after the run's credentials, so a store that keeps the
// passphrase of its secrets provider hands it to each run (D64). The
// provisioner and the process hold none, and a wrong one among the run's
// credentials loses to the backend's.
func TestStateBackendEnv(t *testing.T) {
	requirePulumi(t)
	t.Setenv("PULUMI_CONFIG_PASSPHRASE", "")
	if err := os.Unsetenv("PULUMI_CONFIG_PASSPHRASE"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PULUMI_CONFIG_PASSPHRASE_FILE", "")
	if err := os.Unsetenv("PULUMI_CONFIG_PASSPHRASE_FILE"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	progress := &syncBuffer{}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("pulumi progress:\n%s", progress.buf.String())
		}
	})
	p := pulumi.Extension{ProviderVersions: map[string]string{"random": randomVersion}, Progress: progress}.Provisioner()
	backend := passphraseBackend(t)
	env := sharedEnvironment()

	// With no passphrase anywhere, the CLI cannot make the stack's key.
	bare := renderRequest(t, p, env, nil, backend)
	if err := p.Apply(ctx, bare, *env.DeployOrder[0]); err == nil || !strings.Contains(err.Error(), "PULUMI_CONFIG_PASSPHRASE") {
		t.Fatalf("apply with no passphrase: got %v, want an error naming PULUMI_CONFIG_PASSPHRASE", err)
	}

	backend.Env = map[string]string{"PULUMI_CONFIG_PASSPHRASE": "the store's passphrase"}
	req := renderRequest(t, p, env, nil, backend)
	if err := p.Apply(ctx, req, *env.DeployOrder[0]); err != nil {
		t.Fatal(err)
	}
	if pet, _ := outputs(t, p, req)["shared.pet"]["id"].(string); !strings.HasPrefix(pet, "demo-") {
		t.Fatalf("shared.pet.id is %q", pet)
	}

	// The stack's key is the store's passphrase's: a plan with another one
	// cannot open the state.
	wrong := renderRequest(t, p, env, nil, registry.StateBackend{
		URL: backend.URL, SecretsProvider: backend.SecretsProvider,
		Env: map[string]string{"PULUMI_CONFIG_PASSPHRASE": "a wrong one"},
	})
	if _, err := p.Plan(ctx, wrong); err == nil || !strings.Contains(err.Error(), "passphrase") {
		t.Fatalf("plan with another passphrase: got %v, want a refusal of it", err)
	}

	// The backend's passphrase wins over one among the run's credentials.
	mixed := renderRequest(t, p, env, nil, backend)
	mixed.Env = map[string]string{"PULUMI_CONFIG_PASSPHRASE": "a wrong one"}
	expectPlan(t, p, mixed)
	if err := p.Destroy(ctx, mixed); err != nil {
		t.Fatal(err)
	}
}

// plan returns a request's planned changes, one `node:action` per line.
func plan(t *testing.T, p *pulumi.Provisioner, req registry.ProvisionRequest) string {
	t.Helper()
	changes, err := p.Plan(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, c := range changes {
		lines = append(lines, c.Resource+":"+c.Action)
	}
	return strings.Join(lines, "\n")
}

// expectPlan checks a request's planned changes, sorted by node.
func expectPlan(t *testing.T, p *pulumi.Provisioner, req registry.ProvisionRequest, want ...string) {
	t.Helper()
	if got := plan(t, p, req); got != strings.Join(want, "\n") {
		t.Errorf("plan of %s:\n%s\nwant:\n%s", req.Environment.Environment, got, strings.Join(want, "\n"))
	}
}

func outputs(t *testing.T, p *pulumi.Provisioner, req registry.ProvisionRequest) map[string]map[string]any {
	t.Helper()
	out, err := p.Outputs(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return out
}
