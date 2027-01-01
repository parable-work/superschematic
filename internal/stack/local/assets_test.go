package local_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/stack/local"
)

// topcoatLock is the output root's Cargo.lock with the app's entrypoint
// crate reaching topcoat through the app's own crate, as acme's back
// office does, or, unless reaches, reaching none.
func topcoatLock(entrypoint string, reaches bool) string {
	dep := "serde"
	if reaches {
		dep = "topcoat 0.12.1"
	}
	return `version = 4

[[package]]
name = "` + entrypoint + `"
version = "0.0.0"
dependencies = [
 "backoffice",
]

[[package]]
name = "backoffice"
version = "0.1.0"
dependencies = [
 "` + dep + `",
]

[[package]]
name = "topcoat"
version = "0.12.1"
source = "registry+https://github.com/rust-lang/crates.io-index"

[[package]]
name = "serde"
version = "1.0.0"
source = "registry+https://github.com/rust-lang/crates.io-index"
`
}

// TestApplyBundlesATopcoatApp: stack dev gives a Rust app whose crate
// reaches topcoat its asset bundle, as its image does (#654): with the
// Topcoat CLI on PATH it runs `topcoat asset bundle --release --bin
// <binary>` in the app's module, over the environment's Cargo target
// directory, into apps/<app>/assets, and starts the app from its own copy
// of the binary beside it, where AssetBundle::load finds the bundle.
// Without the CLI it says how to install it and runs the binary as built;
// an app that reaches no topcoat is not bundled.
func TestApplyBundlesATopcoatApp(t *testing.T) {
	t.Setenv("CLOUDFLARE_API_TOKEN", "test-credential")
	t.Setenv("SUPERSCHEMATIC_CHILD_ENV", "")
	const entrypoint = "rust-orders-stack-" + backofficeApp + "-app"
	for _, tc := range []struct {
		name            string
		reaches, hasCLI bool
	}{
		{"bundled", true, true},
		{"no CLI", true, false},
		{"no topcoat", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixtureWith(t, rustOrdersStack(), appShop(), "Dev")
			f.writeRustOrders(t)
			f.writeCrate(t, backofficeApp, binCrate(entrypoint, backofficeApp))
			if err := os.WriteFile(filepath.Join(f.req.OutputRoot, "Cargo.lock"), []byte(topcoatLock(entrypoint, tc.reaches)), 0o644); err != nil {
				t.Fatal(err)
			}
			target, err := filepath.Abs(filepath.Join(f.req.Dir, local.RustTargetDir))
			if err != nil {
				t.Fatal(err)
			}
			built := filepath.Join(target, "release", backofficeApp)
			if err := os.MkdirAll(filepath.Dir(built), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(built, []byte("the app's binary"), 0o755); err != nil {
				t.Fatal(err)
			}
			if !tc.hasCLI {
				f.runner.missing = append(f.runner.missing, local.TopcoatCLI)
			}
			f.runner.listens = map[string]bool{backofficeApp: true}
			f.runner.rules = append(f.runningContainers("postgres:16-alpine"),
				rule{prefix: migrateStatus, stderr: "superschematic-migrate: service shop-db has no applied model"},
				rule{prefix: "/bin/superschematic-migrate apply", out: "applied 2 steps\n"},
			)
			if err := f.applyAll(t); err != nil {
				t.Fatalf("%v\n%s", err, f.out)
			}
			defer func() { _ = f.prov.Destroy(context.Background(), f.req) }()

			module := filepath.Join(f.req.OutputRoot, local.ModulePath(f.env.Stack, backofficeApp))
			dir, err := filepath.Abs(filepath.Join(f.req.Dir, local.AppsDir, backofficeApp))
			if err != nil {
				t.Fatal(err)
			}
			bundle := slices.IndexFunc(f.runner.commands, func(c local.Command) bool { return c.Path == "/bin/"+local.TopcoatCLI })
			var app *fakeProcess
			for _, p := range f.runner.started {
				if filepath.Base(p.cmd.Path) == backofficeApp {
					app = p
				}
			}
			if app == nil || app.cmd.Dir != module {
				t.Fatalf("the app started as %+v, want it in its module", app)
			}
			if !tc.reaches || !tc.hasCLI {
				if bundle >= 0 {
					t.Errorf("the app was bundled: %s", f.runner.commands[bundle])
				}
				if app.cmd.Path != built {
					t.Errorf("the app runs %s, want %s as built", app.cmd.Path, built)
				}
				hint := "cargo install --locked topcoat-cli --version " + servergen.TopcoatCLIVersion
				if got := strings.Contains(f.out.String(), hint); got != (tc.reaches && !tc.hasCLI) {
					t.Errorf("output names the install (%s): %v, want %v:\n%s", hint, got, tc.reaches && !tc.hasCLI, f.out)
				}
				return
			}
			if bundle < 0 {
				t.Fatalf("the app was not bundled; commands: %v", f.runner.commands)
			}
			cmd := f.runner.commands[bundle]
			if got, want := strings.Join(cmd.Args, " "), "asset bundle --release --bin "+backofficeApp+" --out "+filepath.Join(dir, "assets"); got != want || cmd.Dir != module {
				t.Errorf("the bundle ran %q in %s, want %q in %s", got, cmd.Dir, want, module)
			}
			if got := envValue(cmd.Env, "CARGO_TARGET_DIR"); got != target {
				t.Errorf("the bundle builds into %q, want %s", got, target)
			}
			if envValue(cmd.Env, "CLOUDFLARE_API_TOKEN") != "" {
				t.Error("the asset bundle inherited a deployment credential")
			}
			if home := envValue(cmd.Env, "HOME"); home == "" || home == os.Getenv("HOME") {
				t.Error("the asset bundle did not get a scratch home")
			}
			if app.cmd.Path != filepath.Join(dir, backofficeApp) {
				t.Errorf("the app runs %s, want its copy beside its bundle in %s", app.cmd.Path, dir)
			}
			if data, err := os.ReadFile(app.cmd.Path); err != nil || string(data) != "the app's binary" {
				t.Errorf("the app's copy holds %q, %v", data, err)
			}
			if !strings.Contains(f.out.String(), "bundle "+backofficeApp+": topcoat asset bundle --release --bin "+backofficeApp) {
				t.Errorf("output does not say it bundles:\n%s", f.out)
			}
		})
	}
}
