package stackdeploy_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/stackdeploy"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/stack/stacktest"
)

// compiled are the paths an image that compiles superscalar takes in, as a
// generated Dockerfile.dockerignore names them, and bindings the ones a
// checkout staged with `superscalar-dep.sh --prebuilt` holds.
var (
	compiled = []string{"third_party/superscalar/Cargo.lock", "third_party/superscalar/Cargo.toml", "third_party/superscalar/crates", "third_party/superscalar/go"}
	bindings = []string{"third_party/superscalar/go"}
)

// takesIn has the ignore files of servers take in paths too.
func takesIn(t *testing.T, src *stackdeploy.Sources, paths []string, servers ...string) {
	t.Helper()
	for _, server := range servers {
		ignore := src.Dockerfile("shop-stack", server) + ".dockerignore"
		data, err := os.ReadFile(ignore)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ignore, append(data, "!"+strings.Join(paths, "\n!")+"\n"...), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// checkOut writes each of paths under the build context, as a directory
// with a file in it or, for one with an extension, a file.
func checkOut(t *testing.T, src *stackdeploy.Sources, paths []string) {
	t.Helper()
	for _, p := range paths {
		file := filepath.Join(src.RepositoryRoot, filepath.FromSlash(p))
		if filepath.Ext(p) == "" {
			file = filepath.Join(file, "file")
		}
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestACheckoutWithoutSuperscalarsSources: in a checkout with superscalar's
// prebuilt bindings and not its sources, the plan names the images it
// cannot build, the paths it lacks and the command that checks them out,
// and a deploy, a build and a prepare refuse with the same before they
// build anything. An image given with --image, an image whose Dockerfile
// takes no sources in, as one that a release's prebuilt archives serve,
// and a deploy that builds nothing need none.
func TestACheckoutWithoutSuperscalarsSources(t *testing.T) {
	f := newFixture(t)
	env := f.env(t, "Staging")
	f.ready(t, env)
	ctx := context.Background()
	src := sources(t, "shop-api", "Orders", stacktest.ShipOrdersJob)
	takesIn(t, src, compiled, "shop-api", "Orders")
	checkOut(t, src, bindings)

	plan := func(src *stackdeploy.Sources, images map[string]string) *stackdeploy.MissingSources {
		t.Helper()
		out, err := stackdeploy.Plan(ctx, stackdeploy.PlanOptions{Options: f.options(t, env, nil), Planner: (&planner{to: 1}).plan, Images: images, Sources: src})
		if err != nil {
			t.Fatal(err)
		}
		return out.MissingSources
	}
	want := &stackdeploy.MissingSources{
		Deployables: []string{"Orders", "shop-api"},
		Paths:       []string{"third_party/superscalar/Cargo.lock", "third_party/superscalar/Cargo.toml", "third_party/superscalar/crates"},
		Fix:         "scripts/superscalar-dep.sh --checkout",
	}
	if got := plan(src, nil); !reflect.DeepEqual(got, want) {
		t.Errorf("the plan's missing sources are %+v, want %+v", got, want)
	}
	if got := plan(src, map[string]string{"Orders": image("Orders", 1)}); got == nil || !slices.Equal(got.Deployables, []string{"shop-api"}) {
		t.Errorf("with Orders' image given, the plan's missing sources are %+v, want shop-api's alone", got)
	}
	if got := plan(src, images(1)); got != nil {
		t.Errorf("with every image given, the plan misses %+v", got)
	}
	if got := plan(nil, nil); got != nil {
		t.Errorf("with no sources, the plan misses %+v", got)
	}

	before := len(f.calls(0))
	refused := func(what string, err error) {
		t.Helper()
		var missing *stackdeploy.MissingSourcesError
		if !errors.As(err, &missing) || !reflect.DeepEqual(missing.Missing, want) {
			t.Errorf("%s: %v, want a refusal of %+v", what, err, want)
			return
		}
		for _, text := range append(slices.Clone(want.Paths), want.Fix, "Orders, shop-api") {
			if !strings.Contains(err.Error(), text) {
				t.Errorf("%s: %q does not say %s", what, err, text)
			}
		}
	}
	o := deployOptions(f, t, env, nil, &planner{to: 1}, nil)
	o.Sources = src
	_, err := stackdeploy.Deploy(ctx, o)
	refused("deploy", err)
	_, err = stackdeploy.Build(ctx, stackdeploy.BuildOptions{Options: f.options(t, env, nil), Sources: *src})
	refused("build", err)
	_, err = stackdeploy.Prepare(ctx, stackdeploy.PrepareOptions{Stack: env.Stack, Environments: []*ir.ResolvedEnvironment{env}, Sources: src, Dir: filepath.Join(t.TempDir(), "prepared")})
	refused("prepare", err)
	if calls := f.calls(before); len(calls) > 0 {
		t.Errorf("the refused operations ran %q", calls)
	}
	if _, err := stackdeploy.Build(ctx, stackdeploy.BuildOptions{Options: f.options(t, env, nil), Sources: *src, Deployables: []string{stacktest.ShipOrdersJob}}); err != nil {
		t.Errorf("a build of the job alone, which takes no sources in: %v", err)
	}

	// The command checks the sources out beside the bindings.
	checkOut(t, src, compiled)
	if got := plan(src, nil); got != nil {
		t.Errorf("with the sources checked out, the plan misses %+v", got)
	}
	if _, err := stackdeploy.Deploy(ctx, o); err != nil {
		t.Errorf("with the sources checked out: %v", err)
	}
}

// TestTheFixIsTheCheckouts: a project that builds from a superschematic
// checkout inside its own repository runs that checkout's script.
func TestTheFixIsTheCheckouts(t *testing.T) {
	f := newFixture(t)
	env := f.env(t, "Staging")
	src := sources(t, "shop-api")
	takesIn(t, src, []string{"vendor/superschematic/third_party/superscalar/crates"}, "shop-api")
	_, err := stackdeploy.Build(context.Background(), stackdeploy.BuildOptions{Options: f.options(t, env, nil), Sources: *src})
	if err == nil || !strings.Contains(err.Error(), "`vendor/superschematic/scripts/superscalar-dep.sh --checkout`") {
		t.Errorf("err = %v, want the script of vendor/superschematic", err)
	}
}
