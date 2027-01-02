package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/internal/buildcache"
	"github.com/parable-work/superschematic/internal/console"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/stack"
	"github.com/parable-work/superschematic/internal/stack/local"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/stacktest"
)

// TestStackDevRefusesAWatchItDoesNotRun: an interval with no watch or that
// never looks, and an environment that runs as one process, whether a flag,
// the shell, its value or its target says so.
func TestStackDevRefusesAWatchItDoesNotRun(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		runtime string
		want    string
	}{
		{"interval alone", []string{"--interval", "1s"}, "", "--interval 1s: it is how often --watch looks for edits; give --watch too"},
		{"no interval", []string{"--watch", "--interval", "0s"}, "", "--interval 0s: look for edits at some interval"},
		{"workerd flag", []string{"--watch", "--runtime", "workerd"}, "", "--watch: the workerd runtime runs the environment's TypeScript as one process, which --watch does not restart"},
		{"workerd variable", []string{"--watch"}, "workerd", "--watch: the workerd runtime"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(local.RuntimeEnv, tc.runtime)
			root := New(Config{})
			root.SetOut(new(bytes.Buffer))
			root.SetErr(new(bytes.Buffer))
			root.SetArgs(append([]string{"stack", "dev", filepath.Join(t.TempDir(), "no-stack")}, tc.args...))
			assert.ErrorContains(t, root.Execute(), tc.want)
		})
	}
	dev := func(target string) *ir.ResolvedEnvironment {
		return &ir.ResolvedEnvironment{Stack: "notes-stack", Environment: "Dev", Target: target}
	}
	binary := dev("embedded")
	binary.Deployables = []*ir.ResolvedDeployable{{Name: "notes-api", Kind: ir.DeployableServer, Artifact: ir.ArtifactBinary}}
	for _, tc := range []struct {
		name    string
		env     *ir.ResolvedEnvironment
		runtime string
		want    string
	}{
		{"one binary", binary, "", "environment Dev builds as one binary"},
		{"workerd target", dev(workerdTargetName), "", "environment Dev is on the workerd target"},
		{"workerd value", dev(local.Target), local.RuntimeWorkerd, "environment Dev runs its TypeScript in the workerd runtime"},
		{"processes", dev(local.Target), local.RuntimeBun, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkWatchEnvironment(tc.env, tc.runtime)
			if tc.want == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tc.want)
			assert.ErrorContains(t, err, "it runs the Go, Rust and Bun processes of an environment on the local target")
		})
	}
}

// reloadRecorder is a local provisioner that runs nothing: Sources is its
// own, and Reload keeps each request and answers as the test says.
type reloadRecorder struct {
	*local.Provisioner

	mu      sync.Mutex
	reloads []registry.ProvisionRequest
	// next answers the next reloads, in order; none restarts shop-api.
	next []func() (*local.Reloaded, error)
}

func (p *reloadRecorder) Supervise(context.Context, registry.ProvisionRequest) func() {
	return func() {}
}

func (p *reloadRecorder) Reload(_ context.Context, req registry.ProvisionRequest) (*local.Reloaded, error) {
	p.mu.Lock()
	p.reloads = append(p.reloads, req)
	var answer func() (*local.Reloaded, error)
	if len(p.next) > 0 {
		answer, p.next = p.next[0], p.next[1:]
	}
	p.mu.Unlock()
	if answer != nil {
		return answer()
	}
	return &local.Reloaded{Restarted: []string{"shop-api"}, Kept: 2}, nil
}

func (p *reloadRecorder) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.reloads)
}

// stackWatched is a stack dev --watch over the shop, whose environment Dev
// a reloadRecorder runs.
type stackWatched struct {
	t                                  *testing.T
	repoRoot, servicesRoot, outputRoot string
	prov                               *reloadRecorder
	watch                              *stackWatch
	cmd                                *cobra.Command
	out                                *lockedBuffer
	stop                               func()
	read                               int
	shown                              int

	// opened runs between the project's opening and the watch's start, and
	// checks is an extension's check, which each load of a service runs.
	opened func()
	checks func()
}

// watchShop writes the shop's services, with Dev, an environment of
// shop-stack on the local target, and other-api, which the stack does not
// deploy, builds the stack and watches it. The output root is the default
// one, or one that holds its own copies of the sites when mirrored. before
// writes what the repository holds beside them.
func watchShop(t *testing.T, mirrored bool, interval time.Duration, before ...func(repoRoot string)) *stackWatched {
	t.Helper()
	return watchShopWith(t, mirrored, interval, func(w *stackWatched) {
		for _, f := range before {
			f(w.repoRoot)
		}
	})
}

// watchShopWith is watchShop, before getting the watch to be.
func watchShopWith(t *testing.T, mirrored bool, interval time.Duration, before func(*stackWatched)) *stackWatched {
	t.Helper()
	w := &stackWatched{t: t, servicesRoot: prepareStackServicesRoot(t), out: &lockedBuffer{}, prov: &reloadRecorder{Provisioner: &local.Provisioner{}}}
	w.repoRoot = filepath.Dir(filepath.Dir(w.servicesRoot))
	w.outputRoot = filepath.Join(filepath.Dir(w.servicesRoot), "dist")
	if mirrored {
		w.outputRoot = filepath.Join(w.repoRoot, "out")
	}
	other := filepath.Join(w.servicesRoot, "other-api")
	copyDir(t, filepath.Join(w.servicesRoot, "shop-api"), other)
	for file, edits := range map[string][]string{
		"schema.config.ts":         {`"shop-api"`, `"other-api"`},
		"package.json":             {"shop-api", "other-api"},
		"src/service.generated.ts": {"ShopApi = ", "OtherApi = ", `"shop-api"`, `"other-api"`},
		"src/products.schema.ts":   {"products/{id}", "others/{id}"},
	} {
		path := filepath.Join(other, file)
		require.NoError(t, os.WriteFile(path, []byte(strings.NewReplacer(edits...).Replace(string(mustRead(t, path)))), 0o644))
	}
	stackFile := filepath.Join(w.servicesRoot, "shop-stack", "src", "stack.schema.ts")
	require.NoError(t, os.WriteFile(stackFile, append(mustRead(t, stackFile), `
@environment({ target: "local", settings: [{ of: Orders, env: { FULFILLMENT_REGION: "us" } }] })
export abstract class Dev {}
`...), 0o644))

	before(w)
	w.begin("shop-stack", interval)
	return w
}

// loadHook is an extension whose check runs the function it holds.
type loadHook struct{ run func() }

func (loadHook) Name() string { return "loadhook" }

func (h loadHook) Register(r *registry.Registry) error {
	return r.RegisterCheck(registry.CheckSpec{Name: "load-hook", Extension: "loadhook", Verify: func(*ir.Schema, registry.VerifyReporter) { h.run() }})
}

// begin builds the stack named stackName under the services root and
// watches its environment Dev, as stack dev --watch does.
func (w *stackWatched) begin(stackName string, interval time.Duration) {
	t := w.t
	t.Helper()
	flags := &stackDevFlags{environment: "Dev", out: w.outputRoot, watch: true, interval: interval}
	w.cmd = &cobra.Command{}
	w.cmd.SetOut(w.out)
	w.cmd.SetErr(w.out)
	w.cmd.SetContext(context.Background())
	a := &app{exts: []registry.Extension{&stacktest.Extension{}}}
	if w.checks != nil {
		a.exts = append(a.exts, loadHook{w.checks})
	}
	project, err := openStackProject(w.cmd, a, filepath.Join(w.servicesRoot, stackName), w.outputRoot, "")
	require.NoError(t, err)
	if w.opened != nil {
		w.opened()
	}
	w.watch, err = newStackWatch(w.cmd, a, project, flags)
	require.NoError(t, err)
	version := buildWhole(t, w.cmd, project)
	env, err := project.devEnvironment("Dev")
	require.NoError(t, err)
	stateDir, err := local.EnsureStateDir(project.schemasRoot, env.Stack, env.Environment)
	require.NoError(t, err)
	hosted, err := version.writeModels(env, programDir(w.outputRoot, env.Stack, env.Environment))
	require.NoError(t, err)
	req := registry.ProvisionRequest{Environment: env, Dir: programDir(w.outputRoot, env.Stack, env.Environment), OutputRoot: w.outputRoot, RepositoryRoot: w.repoRoot, Backend: local.StateBackend(stateDir)}
	require.NoError(t, w.watch.start(w.prov, req, hosted, w.out))
	w.watch.shown = func() { w.shown++ }

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.watch.run(ctx)
	}()
	w.stop = func() {
		cancel()
		<-done
		w.cmd.SetContext(context.Background()) // for a round of the test's own
	}
	t.Cleanup(w.stop)
}

// settle looks at the files until a look applies an edit, or finds none,
// and returns what was printed: the last look's edit is over at the next.
func (w *stackWatched) settle() string {
	w.t.Helper()
	w.read = len(w.out.String())
	last := w.watch.seen
	for range 3 {
		last = w.watch.poll(context.Background(), last)
	}
	return w.out.String()[w.read:]
}

// buildWhole builds the whole stack, as stack dev starts, and returns the
// version it built.
func buildWhole(t *testing.T, cmd *cobra.Command, project *stackProject) *schemaVersion {
	t.Helper()
	version, err := project.openVersion()
	require.NoError(t, err)
	t.Cleanup(version.close)
	require.NoError(t, project.build(cmd, version, false))
	return version
}

// changedLine ends what one edit prints.
var changedLine = regexp.MustCompile(`(?m)^\d\d:\d\d:\d\d changed: .*\n`)

// next waits for the next edit's line and returns what was printed up to
// it since the last one.
func (w *stackWatched) next() string {
	w.t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		printed := w.out.String()[w.read:]
		if at := changedLine.FindStringIndex(printed); at != nil {
			w.read += at[1]
			return printed[:at[1]]
		}
		time.Sleep(5 * time.Millisecond)
	}
	w.t.Fatalf("no edit was applied:\n%s", w.out.String()[w.read:])
	return ""
}

func (w *stackWatched) path(parts ...string) string {
	return filepath.Join(append([]string{w.servicesRoot}, parts...)...)
}

// edit replaces old, which the file holds, with text, as an editor saves.
func (w *stackWatched) edit(path, old, text string) {
	w.t.Helper()
	data := string(mustRead(w.t, path))
	require.Contains(w.t, data, old, path)
	writeByRename(w.t, path, []byte(strings.Replace(data, old, text, 1)))
}

// environment is the environment of the last reload.
func (w *stackWatched) environment() *ir.ResolvedEnvironment {
	w.prov.mu.Lock()
	defer w.prov.mu.Unlock()
	return w.prov.reloads[len(w.prov.reloads)-1].Environment
}

// treeOf reads every file under root.
func treeOf(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	require.NoError(t, filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		files[rel] = string(mustRead(t, path))
		return nil
	}))
	return files
}

// TestStackDevWatchFollowsAnEdit: an edit to an implementation generates
// nothing and reloads; one to a schema generates its service, what depends
// on it and the stack; one that does not check is printed and reloads
// nothing; one to a service outside the stack is passed over, and generated
// once the stack deploys it. What the edits left in the output root is
// what a build of the whole stack writes.
func TestStackDevWatchFollowsAnEdit(t *testing.T) {
	w := watchShop(t, false, 10*time.Millisecond)
	w.read = len(w.out.String())
	names := w.watch.project.names
	implementation := names.GoImplementationDir(w.repoRoot, "shop-orders")
	implFile := firstGoFile(t, implementation)

	// An implementation.
	writeByRename(t, implFile, append(mustRead(t, implFile), "\n// An edit.\n"...))
	printed := w.next()
	assert.NotContains(t, printed, "Resolved ")
	assert.Contains(t, printed, "changed: "+implFile+"; restarted shop-api; kept 2 (")
	assert.Equal(t, 1, w.prov.count())
	// A test beside it is no part of the environment.
	writeByRename(t, filepath.Join(implementation, "more_test.go"), []byte("package x\n"))

	// A schema.
	products := w.path("shop-api", "src", "products.schema.ts")
	w.edit(products, "  name: string;\n", "  name: string;\n  brand: string;\n")
	printed = w.next()
	assert.Contains(t, printed, "Resolved 4 schema services for shop-stack: shop-api, shop-orders, shop-web, shop-stack\n")
	assert.Contains(t, printed, "changed: "+products+"; restarted shop-api")

	// One that does not check, and its fix.
	w.edit(products, "  brand: string;\n", "  brand: NoSuchType;\n")
	printed = w.next()
	assert.Regexp(t, regexp.QuoteMeta(products)+`:\d+:\d+: error: .*NoSuchType`, printed)
	assert.Contains(t, printed, "; not applied: the environment runs on as it was (")
	assert.NotContains(t, printed, "Resolved ")
	assert.Equal(t, 2, w.prov.count())
	w.edit(products, "  brand: NoSuchType;\n", "  brand: string;\n")
	assert.Contains(t, w.next(), "Resolved 4 schema services")

	// The stack's settings.
	stackFile := w.path("shop-stack", "src", "stack.schema.ts")
	w.edit(stackFile, `target: "local", settings: [{ of: Orders, env: { FULFILLMENT_REGION: "us"`, `target: "local", settings: [{ of: Orders, env: { FULFILLMENT_REGION: "eu"`)
	assert.Contains(t, w.next(), "Resolved 1 schema services for shop-stack: shop-stack\n")
	data, err := os.ReadFile(filepath.Join(w.outputRoot, "stack", "shop-stack", "Dev", "environment.json"))
	require.NoError(t, err)
	assert.Contains(t, string(data), `"eu"`)
	data, err = json.Marshal(w.environment())
	require.NoError(t, err)
	assert.Contains(t, string(data), `"eu"`, "the reload applies the environment the edit resolved")

	// A secret.
	secrets := filepath.Join(local.StateDir(filepath.Dir(w.servicesRoot), "shop-stack", "Dev"), local.SecretsFile)
	writeByRename(t, secrets, []byte("PaymentsSecrets.STRIPE_KEY=sk_test_1\n"))
	printed = w.next()
	assert.Contains(t, printed, "changed: "+secrets+"; restarted")
	assert.NotContains(t, printed, "Resolved ")

	// A service outside the stack, passed over with what is wrong in it,
	// until the stack deploys it.
	others := w.path("other-api", "src", "products.schema.ts")
	reloads := w.prov.count()
	w.edit(others, "  name: string;\n", "  name: NoSuchType;\n")
	time.Sleep(time.Second)
	w.edit(others, "  name: NoSuchType;\n", "  name: string;\n  maker: string;\n")
	time.Sleep(time.Second)
	assert.Equal(t, reloads, w.prov.count())
	assert.NotContains(t, w.out.String()[w.read:], "changed: ")
	writeByRename(t, stackFile, []byte(strings.NewReplacer(
		`import { ShopApi } from`, "import { OtherApi } from \"@schemas/other-api\";\nimport { ShopApi } from",
		`deploy: [ShopApi, ShopOrders, ShopWeb]`, `deploy: [OtherApi, ShopApi, ShopOrders, ShopWeb]`,
	).Replace(string(mustRead(t, stackFile)))))
	assert.Contains(t, w.next(), "Resolved 2 schema services for shop-stack: other-api, shop-stack\n")
	require.NotNil(t, w.environment().Deployable("other-api"))

	// A config, which every service may read.
	w.edit(w.path("shop-web", "schema.config.ts"), `fallback: "index.html"`, `fallback: "200.html"`)
	assert.Contains(t, w.next(), "Resolved 7 schema services for shop-stack")

	// Two more slices, then the whole.
	w.edit(w.path("shop-db", "src", "shop.schema.ts"), "  name: string;\n", "  name: string;\n  weight: number;\n")
	assert.Contains(t, w.next(), "Resolved ")
	w.edit(products, "  brand: string;\n", "")
	assert.Contains(t, w.next(), "Resolved 4 schema services")
	parts := treeOf(t, w.outputRoot)
	require.NoError(t, os.RemoveAll(w.outputRoot))
	buildWhole(t, w.cmd, w.watch.project)
	whole := treeOf(t, w.outputRoot)
	for name, content := range whole {
		assert.Equal(t, content, parts[name], name)
		delete(parts, name)
	}
	for name := range parts {
		if !strings.HasPrefix(name, "program"+string(filepath.Separator)) {
			t.Errorf("the edits left %s, which a build of the stack does not write", name)
		}
	}
}

// TestStackDevWatchReusesNoEarlierBuild: some generated files name the time
// of their build, and every build of a watch names one. Its first build
// writes each file again, over an up to date one of an earlier stack dev,
// so an edit leaves the files it does not change as they are.
func TestStackDevWatchReusesNoEarlierBuild(t *testing.T) {
	earlier := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	w := watchShop(t, false, time.Hour, func(repoRoot string) {
		cmd := &cobra.Command{}
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetContext(context.Background())
		services := filepath.Join(repoRoot, "schemas", "services")
		project, err := openStackProject(cmd, &app{exts: []registry.Extension{&stacktest.Extension{}}}, filepath.Join(services, "shop-stack"), "", "")
		require.NoError(t, err)
		project.clock = codegen.FixedClock(earlier)
		buildWhole(t, cmd, project)
		named := 0
		for _, content := range treeOf(t, project.outputRoot) {
			if strings.Contains(content, earlier.Format(time.RFC3339)) {
				named++
			}
		}
		require.Positive(t, named, "no generated file names the time of its build")
	})
	for name, content := range treeOf(t, w.outputRoot) {
		assert.NotContains(t, content, earlier.Format(time.RFC3339), name)
	}
}

// firstGoFile is a file of the implementation the build scaffolds in dir.
func firstGoFile(t *testing.T, dir string) string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	require.NoError(t, err)
	require.NotEmpty(t, files, dir)
	return files[0]
}

// TestStackDevWatchPrintsWhatAReloadDid: a held migration, one that did not
// apply, a process that did not start, and an error that left the
// environment alone; the console shows what runs.
func TestStackDevWatchPrintsWhatAReloadDid(t *testing.T) {
	w := watchShop(t, false, 10*time.Millisecond)
	w.read = len(w.out.String())
	w.prov.next = []func() (*local.Reloaded, error){
		func() (*local.Reloaded, error) {
			return &local.Reloaded{}, &local.HeldError{Hazards: []local.HeldHazard{{Service: "shop-db", ID: "destructive:table/product/column/name", Reason: "Dropping product.name deletes the values of Product.name."}}}
		},
		func() (*local.Reloaded, error) {
			return &local.Reloaded{}, &local.HeldError{Hazards: []local.HeldHazard{{Service: "shop-db", ID: "data-dependent:table/product/column/sku", Reason: "Product.sku is required and has no default: adding it fails when product has rows.", Table: "product"}}}
		},
		func() (*local.Reloaded, error) {
			return &local.Reloaded{}, &local.HeldError{Hazards: []local.HeldHazard{{Service: "shop-db", ID: "a", Table: "product"}, {Service: "shop-db", ID: "b", Table: "product"}, {Service: "shop-db", ID: "c"}}}
		},
		func() (*local.Reloaded, error) {
			return &local.Reloaded{}, &local.MigrationError{Service: "shop-db", Left: local.LeftNothing, Err: errors.New("step 1 failed")}
		},
		func() (*local.Reloaded, error) {
			return &local.Reloaded{Migrated: []string{"audit-db"}}, &local.MigrationError{Service: "shop-db", Left: local.LeftExpanding, Err: errors.New("step 2 failed")}
		},
		func() (*local.Reloaded, error) {
			return &local.Reloaded{}, &local.MigrationError{Service: "shop-db", Left: local.LeftExpanded, Err: errors.New("step 3 failed")}
		},
		func() (*local.Reloaded, error) {
			return &local.Reloaded{}, &local.MigrationError{Service: "shop-db", Left: local.LeftPart, Err: errors.New("step 4 failed")}
		},
		func() (*local.Reloaded, error) {
			return &local.Reloaded{}, errors.New("local: build server Orders: undefined: y")
		},
		func() (*local.Reloaded, error) {
			return &local.Reloaded{Migrated: []string{"shop-db"}, Restarted: []string{"Orders"}, Failed: []string{"shop-api"}, Jobs: []string{"shop-orders-ship-orders"}, Kept: 1}, errors.New("local: server shop-api exited before it was ready: exit status 1")
		},
	}
	implementation := firstGoFile(t, w.watch.project.names.GoImplementationDir(w.repoRoot, "shop-api"))
	original := mustRead(t, implementation)
	for i, want := range []struct {
		lines []string
		shown int
	}{
		{[]string{
			"shop-db: destructive:table/product/column/name: Dropping product.name deletes the values of Product.name.\n",
			"; held: this edit's migration deletes data. Restart stack dev to apply it, or undo the edit. (",
		}, 0},
		{[]string{
			"shop-db: data-dependent:table/product/column/sku: Product.sku is required and has no default: adding it fails when product has rows.\n",
			"; held: rows of product may refuse this edit's migration. Change or undo the edit, or restart stack dev, which tries the migration and does not start if a row refuses it. (",
		}, 0},
		{[]string{"; held: this edit's migration deletes data, and rows of product may refuse it. Change or undo the edit, or restart stack dev, which tries the migration and does not start if a row refuses it. ("}, 0},
		{[]string{
			"Error: local: migrate shop-db: step 1 failed\n",
			"; not applied: the migration of shop-db changed nothing, and every process runs on as it was. Change or undo the edit, or put right what stopped it and save again. (",
		}, 0},
		{[]string{
			"Error: local: migrate shop-db: step 2 failed\n",
			"; migrated audit-db; not applied: the migration of shop-db began and did not finish, so its database holds part of that edit; every process runs on as it was. Put right in the database what stopped it and save that edit again as it was: no other edit to its schema applies before, nor does that one with its SQL corrected. Or start over without the environment's data (stack dev --remove-data). With the edit undone, edits that leave its schema alone apply. (",
		}, 1},
		{[]string{"; not applied: the migration of shop-db added what its edit adds and stopped before it removed anything; every process runs on as it was. Put right what stopped it and save again, or save another edit, which takes its place. ("}, 1},
		{[]string{
			"; not applied: the migration of shop-db began and did not finish, so its database holds part of that edit; ",
			" Or start over without the environment's data (stack dev --remove-data). (",
		}, 1},
		{[]string{"Error: local: build server Orders: undefined: y\n", "; not applied: the environment runs on as it was ("}, 1},
		{[]string{
			"Error: local: server shop-api exited before it was ready: exit status 1\n",
			"; migrated shop-db; restarted Orders; did not start shop-api; replaced job shop-orders-ship-orders; kept 1 (",
		}, 2},
		{[]string{"; restarted shop-api; kept 2 ("}, 3},
	} {
		writeByRename(t, implementation, append(original, fmt.Sprintf("\n// Edit %d.\n", i)...))
		printed := w.next()
		for _, line := range want.lines {
			assert.Contains(t, printed, line)
		}
		assert.Equal(t, want.shown, w.shown, "the console was told %d times after edit %d", w.shown, i)
	}
}

// TestStackDevWatchAppliesAHeldEditOnce: one go.mod at the repository's root
// holds the site's package too, and the page its build writes as a reload
// holds the edit is no edit.
func TestStackDevWatchAppliesAHeldEditOnce(t *testing.T) {
	w := watchShop(t, false, 10*time.Millisecond, func(repoRoot string) {
		require.NoError(t, os.WriteFile(filepath.Join(repoRoot, "go.mod"), []byte("module example.com/shop\n\ngo 1.24\n"), 0o644))
	})
	w.read = len(w.out.String())
	names := w.watch.project.names
	implementation := firstGoFile(t, names.GoImplementationDir(w.repoRoot, "shop-api"))
	assert.Contains(t, w.watch.seen.sources, implementation)
	require.NoFileExists(t, filepath.Join(filepath.Dir(implementation), "go.mod"))
	page := filepath.Join(names.SiteImplementationDir(w.repoRoot, "shop-web"), "dist", "index.html")
	builds := 0
	held := func() (*local.Reloaded, error) {
		builds++
		require.NoError(t, os.MkdirAll(filepath.Dir(page), 0o755))
		writeByRename(t, page, fmt.Appendf(nil, "build %d", builds))
		return &local.Reloaded{}, &local.HeldError{Hazards: []local.HeldHazard{{Service: "shop-db", ID: "destructive:table/product/column/name", Reason: "Dropping product.name deletes the values of Product.name."}}}
	}
	w.prov.next = []func() (*local.Reloaded, error){held, held, held}
	writeByRename(t, implementation, append(mustRead(t, implementation), "\n// An edit.\n"...))
	assert.Contains(t, w.next(), "changed: "+implementation+"; held: ")
	time.Sleep(time.Second)
	assert.Equal(t, 1, w.prov.count())
	assert.NotContains(t, w.out.String()[w.read:], "changed: ")
}

// TestStackDevWatchTriesAgain: a service whose generation failed is
// generated with the next edit, here the implementation's, which the
// stack's build reads: one without the constructor of its jobs is refused.
func TestStackDevWatchTriesAgain(t *testing.T) {
	w := watchShop(t, false, 10*time.Millisecond)
	w.read = len(w.out.String())
	dir := w.watch.project.names.GoImplementationDir(w.repoRoot, "shop-orders")
	var file string
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	require.NoError(t, err)
	for _, path := range files {
		if strings.Contains(string(mustRead(t, path)), "func NewJobs(") {
			file = path
		}
	}
	require.NotEmpty(t, file, "no scaffold declares NewJobs")
	w.edit(file, "func NewJobs(", "func NoJobs(")
	assert.Contains(t, w.next(), "restarted shop-api") // go build is the reload's

	w.edit(w.path("shop-orders", "src", "orders.schema.ts"), "  id: string;\n", "  id: string;\n  note: string;\n")
	printed := w.next()
	assert.Contains(t, printed, "declares no NewJobs")
	assert.Contains(t, printed, "; not applied: the environment runs on as it was (")
	assert.Equal(t, 1, w.prov.count())

	w.edit(file, "func NoJobs(", "func NewJobs(")
	printed = w.next()
	assert.Contains(t, printed, "Resolved 2 schema services for shop-stack: shop-orders, shop-stack\n")
	assert.Contains(t, printed, "restarted shop-api")
	assert.Equal(t, 2, w.prov.count())
}

// TestStackDevWatchWaitsUntilAnEditSettles: files saved one after another
// are one edit, and a file saved while an edit is applied is the next. It
// looks at the files itself, so how fast the machine is decides nothing.
func TestStackDevWatchWaitsUntilAnEditSettles(t *testing.T) {
	w := watchShop(t, false, time.Hour)
	w.stop()
	file := firstGoFile(t, w.watch.project.names.GoImplementationDir(w.repoRoot, "shop-api"))
	original := mustRead(t, file)
	saves := 0
	// Each save leaves another size, whatever the clock of the files.
	save := func() {
		saves++
		writeByRename(t, file, append(original, "\n// Edit "+strings.Repeat("x", saves)+"\n"...))
	}
	w.prov.next = []func() (*local.Reloaded, error){func() (*local.Reloaded, error) {
		save()
		return &local.Reloaded{Kept: 3}, nil
	}}
	last := w.watch.seen
	look := func() int {
		last = w.watch.poll(context.Background(), last)
		return w.prov.count()
	}
	assert.Equal(t, 0, look(), "nothing was saved")
	for range 3 {
		save()
		assert.Equal(t, 0, look(), "a look that finds another save applies none")
	}
	assert.Equal(t, 1, look(), "the looks after the last save find the same files")
	assert.Equal(t, 1, look(), "what was saved meanwhile is another edit, which may go on")
	assert.Equal(t, 2, look())
	assert.Equal(t, 2, look())
	assert.Regexp(t, `; kept 3 \([^\n]*\n[^\n]*; restarted shop-api; kept 2 \([^\n]*\n$`, w.out.String())
}

// TestStackDevWatchOfAMirroredSite: in an output root that builds its
// sites from copies, an edit to a site's package is copied by the site's
// build before the reload, and in the default one it reloads at once.
func TestStackDevWatchOfAMirroredSite(t *testing.T) {
	for _, mirrored := range []bool{true, false} {
		t.Run(fmt.Sprint(mirrored), func(t *testing.T) {
			w := watchShop(t, mirrored, 10*time.Millisecond)
			w.read = len(w.out.String())
			page := filepath.Join(w.watch.project.names.SiteImplementationDir(w.repoRoot, "shop-web"), "index.html")
			writeByRename(t, page, []byte("<title>An edit</title>"))
			printed := w.next()
			assert.Contains(t, printed, "changed: "+page+"; restarted")
			if !mirrored {
				assert.NotContains(t, printed, "Resolved ")
				return
			}
			assert.Contains(t, printed, "Resolved 2 schema services for shop-stack: shop-web, shop-stack\n")
			assert.Equal(t, "<title>An edit</title>", string(mustRead(t, filepath.Join(w.outputRoot, "impl", "shop-web", "index.html"))))
		})
	}
}

// TestStackDevWatchMissesNoEditOfABuild: a file saved while the build that
// reads it runs is an edit of the next look, unless the build's copy has
// it; what the build itself wrote is none.
func TestStackDevWatchMissesNoEditOfABuild(t *testing.T) {
	w := watchShop(t, true, 10*time.Millisecond)
	w.stop()
	watch := w.watch
	require.True(t, watch.look().equal(watch.seen))
	schema := w.path("shop-db", "src", "shop.schema.ts")
	site := watch.project.names.SiteImplementationDir(w.repoRoot, "shop-web")
	page, script := filepath.Join(site, "index.html"), filepath.Join(site, "late.js")
	lock := w.path("shop-db", "projections.lock")

	// The build begins, and while it runs its copy takes one edit and
	// misses two, and it writes a lock.
	watch.began = time.Now().Add(-time.Second)
	writeByRename(t, page, []byte("<title>In the copy</title>"))
	writeByRename(t, filepath.Join(w.outputRoot, "impl", "shop-web", "index.html"), []byte("<title>In the copy</title>"))
	writeByRename(t, script, []byte("late()\n"))
	writeByRename(t, schema, append(mustRead(t, schema), "\n"...))
	writeByRename(t, lock, []byte("{}\n"))
	require.NoError(t, watch.absorb())
	now := watch.look()
	assert.Equal(t, []string{script}, changedFiles(watch.seen.sources, now.sources))
	assert.Equal(t, []string{schema}, changedFiles(watch.seen.schemas, now.schemas))
}

// TestStackDevWatchFollowsItsProject: an edit that leaves the environment
// for another run to start says so, and one that undoes it is applied.
func TestStackDevWatchFollowsItsProject(t *testing.T) {
	w := watchShop(t, false, 10*time.Millisecond)
	w.read = len(w.out.String())
	stackFile := w.path("shop-stack", "src", "stack.schema.ts")
	w.edit(stackFile, "export abstract class Dev {}", "export abstract class Laptop {}")
	printed := w.next()
	assert.Contains(t, printed, "stack shop-stack has no environment Dev")
	assert.Contains(t, printed, "; start stack dev again to run another")
	assert.Contains(t, printed, "; not applied: the environment runs on as it was (")
	assert.Equal(t, 0, w.prov.count())
	w.edit(stackFile, "export abstract class Laptop {}", "export abstract class Dev {}")
	assert.Contains(t, w.next(), "restarted shop-api")

	// A config that does not load is a finding, and its fix opens the
	// project again.
	config := w.path("shop-api", "schema.config.ts")
	w.edit(config, `name: "shop-api",`, `name: "shop-api`)
	printed = w.next()
	assert.Contains(t, printed, "schema.config.ts")
	assert.Contains(t, printed, "; not applied: ")
	w.edit(config, `name: "shop-api`, `name: "shop-api",`)
	assert.Contains(t, w.next(), "Resolved 6 schema services for shop-stack")
}

// TestAConsoleShowsTheReloadedEnvironment: the console of a watch answers
// for the environment of the last reload on the port it has.
func TestAConsoleShowsTheReloadedEnvironment(t *testing.T) {
	env := func(job string) *ir.ResolvedEnvironment {
		return &ir.ResolvedEnvironment{
			Version: ir.ResolvedEnvironmentVersion, Stack: "shop-stack", Environment: "Dev", Target: local.Target,
			Deployables: []*ir.ResolvedDeployable{{Name: job, Kind: ir.DeployableJob, Platform: "local.job",
				Job: &ir.ResolvedJob{API: "shop-orders", Name: "ShipOrders", TimeZone: "UTC", TimeoutSeconds: 60}}},
		}
	}
	port, output := freeTCPPort(t), console.NewOutputLog(0)
	live := consoleLive{prov: &statusProvisioner{}}
	served := startWatchedConsole(context.Background(), &lockedBuffer{}, port, env("before"), nil, live, output)
	defer served.stop()
	jobs := func() string {
		_, body := httpGet(t, fmt.Sprintf("http://127.0.0.1:%d/api/jobs", port))
		return body
	}
	assert.Contains(t, jobs(), `"before"`)
	_, err := served.show(context.Background(), env("after"), nil, live, output)
	require.NoError(t, err)
	assert.Contains(t, jobs(), `"after"`)
	assert.NotContains(t, jobs(), `"before"`)
}

// TestStackDevWatchAppliesEditsToARunningEnvironment runs `stack dev
// --watch` for real, with Docker: the server an implementation edit
// rebuilds answers with it, and keeps answering through one that does not
// build; a schema edit migrates the database, one that deletes data is
// held and its undo leaves everything running; and a cancellation, as
// Ctrl-C's, in the middle of a build ends the command with no process left.
func TestStackDevWatchAppliesEditsToARunningEnvironment(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: stack dev runs Docker, Postgres and a server")
	}
	if err := exec.Command("docker", "info").Run(); err != nil {
		t.Skipf("Docker is not available: %v", err)
	}
	runner := filepath.Join(t.TempDir(), local.MigrateBinary)
	build := exec.Command("go", "build", "-o", runner, "./cmd/superschematic-migrate")
	build.Dir = filepath.Join("..", "runtime", "migrate", "go")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOWORK=off")
	built, err := build.CombinedOutput()
	require.NoError(t, err, string(built))
	t.Setenv(local.MigrateEnv, runner)

	servicesRoot := prepareStackServicesRoot(t)
	apiPort := freeTCPPort(t)
	writeFiles(t, filepath.Join(servicesRoot, "dev-stack"), devStack(freeTCPPort(t), freeTCPPort(t), apiPort))
	writeRuntimePaths(t, filepath.Dir(servicesRoot))
	outputRoot := t.TempDir()
	schemasRoot, err := stack.CanonicalSchemasRoot(filepath.Dir(servicesRoot))
	require.NoError(t, err)
	stateDir, err := local.EnsureStateDir(schemasRoot, "dev-stack", "Dev")
	require.NoError(t, err)
	require.NoError(t, local.WriteSecret(filepath.Join(stateDir, local.SecretsFile), "PaymentsSecrets.STRIPE_KEY", "sk_test_dev"))
	checkout := local.Checkout(schemasRoot, "dev-stack", "Dev")
	postgres := local.ContainerName("dev-stack", "Dev", checkout)
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "--force", "--volumes", postgres, local.StorageContainerName("dev-stack", "Dev", checkout)).Run()
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := &lockedBuffer{}
	root := New(Config{})
	root.SetOut(out)
	root.SetErr(out)
	root.SetArgs([]string{"stack", "dev", filepath.Join(servicesRoot, "dev-stack"), "--out", outputRoot, "--watch", "--remove-data"})
	done := make(chan error, 1)
	go func() { done <- root.ExecuteContext(ctx) }()

	read := 0
	// await returns what stack dev printed since the last call, up to the
	// first match of until.
	await := func(until *regexp.Regexp) string {
		t.Helper()
		deadline := time.Now().Add(4 * time.Minute)
		for {
			printed := out.String()[read:]
			if at := until.FindStringIndex(printed); at != nil {
				read += at[1]
				return printed[:at[1]]
			}
			select {
			case err := <-done:
				t.Fatalf("stack dev returned: %v\n%s", err, out)
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("stack dev did not print %s:\n%s", until, out)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	product := func() (int, string) {
		t.Helper()
		return httpGet(t, local.ServerURL(apiPort)+"/api/products/p-1")
	}
	columns := func() string {
		t.Helper()
		listed, err := exec.Command("docker", "exec", postgres, "psql", "--host", "127.0.0.1", "--username", "postgres", "--dbname", "shop_db", "--tuples-only", "--no-align",
			"--command", "SELECT string_agg(column_name, ',' ORDER BY column_name) FROM information_schema.columns WHERE table_name = 'product'").CombinedOutput()
		require.NoError(t, err, string(listed))
		return strings.TrimSpace(string(listed))
	}
	edit := func(path, old, text string) {
		t.Helper()
		data := string(mustRead(t, path))
		require.Contains(t, data, old, path)
		writeByRename(t, path, []byte(strings.Replace(data, old, text, 1)))
	}

	await(regexp.MustCompile(`(?m)^Watching .* for edits\n`))
	code, body := product()
	require.Equal(t, http.StatusNotImplemented, code, body)

	// An edit to the implementation, a build that fails, and its fix.
	implementation := ""
	files, err := filepath.Glob(filepath.Join(naming.Default().GoImplementationDir(filepath.Dir(filepath.Dir(servicesRoot)), "shop-api"), "*.go"))
	require.NoError(t, err)
	const scaffolded = `return nil, api.NotImplementedError("Product.GetProduct")`
	for _, path := range files {
		if strings.Contains(string(mustRead(t, path)), scaffolded) {
			implementation = path
		}
	}
	require.NotEmpty(t, implementation, "no scaffold implements getProduct")
	edit(implementation, scaffolded, `return &types.ProductView{Id: id, Name: "first"}, nil`)
	require.Contains(t, await(changedLine), "changed: "+implementation+"; restarted shop-api (")
	code, body = product()
	require.Equal(t, http.StatusOK, code, body)
	require.Contains(t, body, `"first"`)

	edit(implementation, `"first"`, `second`)
	printed := await(changedLine)
	require.Contains(t, printed, "undefined: second")
	require.Contains(t, printed, "; not applied: the environment runs on as it was (")
	code, body = product()
	require.Equal(t, http.StatusOK, code, body)
	require.Contains(t, body, `"first"`)

	edit(implementation, `second`, `"second"`)
	require.Contains(t, await(changedLine), "; restarted shop-api")
	_, body = product()
	require.Contains(t, body, `"second"`)

	// A column, and a row in it; then the edit that drops it, and its undo.
	require.Equal(t, "id,name", columns())
	schema := filepath.Join(servicesRoot, "shop-db", "src", "shop.schema.ts")
	edit(schema, "  name: string;\n", "  name: string;\n\n  weight: number;\n")
	require.Contains(t, await(changedLine), "; migrated shop-db; restarted shop-api")
	require.Equal(t, "id,name,weight", columns())
	inserted, err := exec.Command("docker", "exec", postgres, "psql", "--host", "127.0.0.1", "--username", "postgres", "--dbname", "shop_db",
		"--command", "INSERT INTO product (id, name, weight) VALUES (gen_random_uuid(), 'anvil', 50)").CombinedOutput()
	require.NoError(t, err, string(inserted))

	edit(schema, "\n  weight: number;\n", "")
	printed = await(changedLine)
	require.Contains(t, printed, "shop-db: destructive:table/product/column/weight: ")
	require.Contains(t, printed, "; held: this edit's migration deletes data. Restart stack dev to apply it, or undo the edit. (")
	require.Equal(t, "id,name,weight", columns())
	code, body = product()
	require.Equal(t, http.StatusOK, code, body)

	edit(schema, "  name: string;\n", "  name: string;\n\n  weight: number;\n")
	printed = await(changedLine)
	require.Contains(t, printed, "changed: "+schema+"; kept 1 (")
	require.NotContains(t, printed, "stop shop-api")

	// Ctrl-C while go builds the server. Every process stack dev runs
	// outside Docker names the output root in its command line.
	edit(implementation, `"second"`, `"third"`)
	processes := func(what string) string {
		found, _ := exec.Command("pgrep", "-f", "-l", what).Output()
		return string(found)
	}
	resolvedOutput, err := filepath.EvalSymlinks(outputRoot)
	require.NoError(t, err)
	running := regexp.QuoteMeta(filepath.Base(filepath.Dir(resolvedOutput)) + "/" + filepath.Base(resolvedOutput))
	require.Eventually(t, func() bool { return processes("go build .*"+running) != "" }, time.Minute, time.Millisecond, "no build began:\n%s", out)
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err, out.String())
	case <-time.After(time.Minute):
		t.Fatalf("stack dev did not stop:\n%s", out)
	}
	assert.Empty(t, processes(running), "processes outlived stack dev")
	rest := out.String()[read:]
	assert.NotRegexp(t, changedLine, rest, "the edit was applied")
	assert.NotContains(t, rest, "Error: ")
	assert.Contains(t, rest, "stop shop-api")
	assert.Contains(t, rest, "removed container "+postgres)
	_, err = http.Get(local.ServerURL(apiPort) + "/healthz")
	assert.Error(t, err, "shop-api still answers")
	if t.Failed() {
		t.Log(out.String())
	}
}

// whenPrinted is a writer that runs then once, as soon as text is printed.
type whenPrinted struct {
	io.Writer
	text string
	then func()
}

func (w *whenPrinted) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	if then := w.then; then != nil && strings.Contains(string(p), w.text) {
		w.then = nil
		then()
	}
	return n, err
}

// TestStackDevWatchStampsNoOtherEdit: a file saved while a round generates
// its service is the next round's, and the stamp of a build that did not
// read it is left out, so a stack dev started after the watch ended builds
// the service.
func TestStackDevWatchStampsNoOtherEdit(t *testing.T) {
	for _, tc := range []struct{ service, file, loaded string }{
		{"shop-api", "products.schema.ts", "Loaded schema shop-api "},
		{"shop-db", "shop.schema.ts", "Loaded schema shop-db "},
	} {
		t.Run(tc.service, func(t *testing.T) {
			w := watchShop(t, false, time.Hour)
			w.stop()
			require.NotEmpty(t, buildcache.ReadStamp(w.outputRoot, tc.service))
			schema := w.path(tc.service, "src", tc.file)
			w.edit(schema, "  name: string;\n", "  name: string;\n  firstEdit?: string;\n")
			w.cmd.SetOut(&whenPrinted{Writer: w.out, text: tc.loaded, then: func() {
				w.edit(schema, "  firstEdit?: string;\n", "  firstEdit?: string;\n  secondEdit?: string;\n")
			}})
			last := w.watch.poll(context.Background(), w.watch.seen)
			w.watch.poll(context.Background(), last)
			assert.Contains(t, w.out.String(), "  OK: "+tc.service+" (built, not stamped: "+diagnosticPath(schema)+" changed while it built)\n")
			assert.Empty(t, buildcache.ReadStamp(w.outputRoot, tc.service))

			// Another stack dev, without the watch's clock.
			built := func(text string) bool {
				for _, content := range treeOf(t, filepath.Join(w.outputRoot, "types", "go", tc.service)) {
					if strings.Contains(content, text) {
						return true
					}
				}
				return false
			}
			require.True(t, built("FirstEdit"))
			require.False(t, built("SecondEdit"))
			project, err := openStackProject(w.cmd, w.watch.app, w.path("shop-stack"), w.outputRoot, "")
			require.NoError(t, err)
			buildWhole(t, w.cmd, project)
			assert.True(t, built("SecondEdit"), "the build after the watch takes the output of the edit before for current")
			assert.NotEmpty(t, buildcache.ReadStamp(w.outputRoot, tc.service))
		})
	}
}

// TestStackDevWatchTakesAnEditSavedAsItStarts: a file saved once the project
// is open, while the watch's first check runs or before it, is the watch's
// first edit: the naming file and a config, which the project read before,
// and a service it did not find. What opening and checking write is none.
func TestStackDevWatchTakesAnEditSavedAsItStarts(t *testing.T) {
	naming := func(w *stackWatched) string {
		path := filepath.Join(filepath.Dir(w.servicesRoot), "superschematic.toml")
		require.NoError(t, os.WriteFile(path, []byte("npm_scope = \"@edited\"\n"), 0o644))
		return path
	}
	config := func(w *stackWatched) string {
		path := w.path("shop-api", "schema.config.ts")
		w.edit(path, `name: "shop-api",`, `name: "shop-api", // edited`)
		return path
	}
	service := func(w *stackWatched) string {
		writeFiles(t, w.servicesRoot, map[string]string{"late-general/schema.config.json": `{"name": "late-general", "kind": "General", "outputs": {"types": {"go": {"enabled": true}}}}`})
		return w.path("late-general", "schema.config.json")
	}
	for _, tc := range []struct {
		name        string
		save        func(*stackWatched) string
		whileChecks bool
		applied     func(*stackWatched) bool
	}{
		{"naming file", naming, false, func(w *stackWatched) bool { return w.watch.project.names.NpmScope == "@edited" }},
		{"naming file during the check", naming, true, func(w *stackWatched) bool { return w.watch.project.names.NpmScope == "@edited" }},
		{"config during the check", config, true, nil},
		{"new service", service, false, func(w *stackWatched) bool {
			_, found := w.watch.checker.results["late-general"]
			return found
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var saved string
			w := watchShopWith(t, false, time.Hour, func(w *stackWatched) {
				// The project writes a service's sentinel and its export as it
				// opens, and the check writes the sentinel again.
				require.NoError(t, os.Remove(w.path("shop-db", "src", "service.generated.ts")))
				require.NoError(t, os.WriteFile(w.path("shop-db", "src", "index.ts"), []byte("export { OrderPlaced } from \"./shop.schema\";"), 0o644))
				require.NoError(t, os.RemoveAll(w.path("shop-media", "src")))
				if !tc.whileChecks {
					w.opened = func() { saved = tc.save(w) }
					return
				}
				open := false
				w.opened = func() { open = true }
				w.checks = func() {
					if open && saved == "" {
						saved = tc.save(w)
					}
				}
			})
			w.stop()
			assert.Equal(t, []string{saved}, changedFiles(w.watch.seen.schemas, w.watch.look().schemas))
			w.prov.next = []func() (*local.Reloaded, error){func() (*local.Reloaded, error) { return &local.Reloaded{Kept: 3}, nil }}
			assert.Contains(t, w.settle(), "changed: "+diagnosticPath(saved)+"; kept 3 (")
			if tc.applied != nil {
				assert.True(t, tc.applied(w))
			}
			assert.Empty(t, w.settle())
		})
	}
}

// TestStackDevWatchFollowsARemovedReExport: taking the re-export of its
// sentinel out of a service's index is an edit, which the stack's other
// services are checked with and whose round writes the line back.
func TestStackDevWatchFollowsARemovedReExport(t *testing.T) {
	const line = "export * from \"./service.generated\";\n"
	w := watchShop(t, false, time.Hour)
	w.stop()
	index := w.path("shop-api", "src", "index.ts")
	for range 2 {
		w.edit(index, line, "")
		printed := w.settle()
		assert.Contains(t, printed, "changed: "+diagnosticPath(index)+"; ")
		assert.NotContains(t, printed, "rror")
		assert.Contains(t, string(mustRead(t, index)), line)
		assert.Empty(t, w.settle(), "the line the round wrote is an edit")
	}
}

// TestStackDevWatchFollowsAStackThatReachesAnImport: an edit to a service
// of a stack that calls an imported API, and one to the import, are applied
// as any other; a round that touches neither the import nor the files that
// say which it is resolves nothing to check.
func TestStackDevWatchFollowsAStackThatReachesAnImport(t *testing.T) {
	services, upstream := importingRepo(t)
	w := &stackWatched{t: t, servicesRoot: services, out: &lockedBuffer{}, prov: &reloadRecorder{Provisioner: &local.Provisioner{}}}
	w.repoRoot = filepath.Dir(filepath.Dir(services))
	w.outputRoot = filepath.Join(filepath.Dir(services), "dist")
	w.begin("consumer-stack", time.Hour)
	w.stop()
	require.True(t, w.watch.look().equal(w.watch.seen), "%v", changedFiles(w.watch.seen.schemas, w.watch.look().schemas))

	schema := w.path("consumer-api", "src", "api.schema.yaml")
	w.edit(schema, "      - name: ok\n", "      - name: fine\n")
	printed := w.settle()
	assert.Contains(t, printed, "changed: "+diagnosticPath(schema)+"; restarted shop-api; kept 2 (")
	assert.Equal(t, 1, w.prov.count(), printed)

	api := filepath.Join(upstream, "up-api", "src", "api.schema.yaml")
	w.edit(api, "      - name: ok\n", "      - name: fine\n")
	printed = w.settle()
	assert.Contains(t, printed, "changed: "+diagnosticPath(api)+"; restarted shop-api; kept 2 (")
	assert.Equal(t, 2, w.prov.count(), printed)
	assert.Empty(t, w.settle())
}

// TestStackDevWatchTakesAnImportTheStacksBuildTakes: a service the stack does
// not reach may have the name of one that an import of the stack's depends
// on. check refuses it, as build-all does; the stack builds, and its edits
// are applied.
func TestStackDevWatchTakesAnImportTheStacksBuildTakes(t *testing.T) {
	services, upstream := importingRepo(t)
	dependOnDB(t, services, upstream)
	copyDir(t, filepath.Join(upstream, "up-db"), filepath.Join(services, "up-db"))
	_, err := checkJSON(t, services)
	require.Error(t, err)

	w := &stackWatched{t: t, servicesRoot: services, out: &lockedBuffer{}, prov: &reloadRecorder{Provisioner: &local.Provisioner{}}}
	w.repoRoot = filepath.Dir(filepath.Dir(services))
	w.outputRoot = filepath.Join(filepath.Dir(services), "dist")
	w.begin("consumer-stack", time.Hour)
	w.stop()
	schema := w.path("consumer-api", "src", "api.schema.yaml")
	w.edit(schema, "      - name: ok\n", "      - name: fine\n")
	printed := w.settle()
	assert.Contains(t, printed, "changed: "+diagnosticPath(schema)+"; restarted shop-api; kept 2 (")
	assert.Equal(t, 1, w.prov.count(), printed)
}
