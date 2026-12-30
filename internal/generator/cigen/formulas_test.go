package cigen_test

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/cigen"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// TestFormulasWorkersCICheckBuildsTheEvaluatorsPackage (#1314): in a stack whose
// TypeScript server storefront connects to a database that gives a
// Formulas field its source, with the evaluator's package at
// vendor/superschematic/runtime/formulas/typescript, check builds the
// package there, with its own frozen install, after Bun is set up and
// before it installs the TypeScript workspace, which takes the package's
// dist/, and so before the server's type-check. It sets up no Rust for
// it. A release's check builds it too, since no release ships the
// package. A stack none of whose deployables is listed, and one whose
// listed deployable no environment places, render as before.
func TestFormulasWorkersCICheckBuildsTheEvaluatorsPackage(t *testing.T) {
	render := func(t *testing.T, pkg string, names ...string) []byte {
		t.Helper()
		req := storefrontRequest()
		// The Go server would set up Rust for nothing here; leave the
		// TypeScript ones alone, so the steps below are the evaluator's.
		env := *req.Environments[0].Environment
		env.Deployables = env.Deployables[1:]
		req.Environments[0].Environment = &env
		req.Stack.FormulasPackage = pkg
		req.Stack.FormulasTypeScript = names
		files, err := cigen.GitHub().Render(req)
		if err != nil {
			t.Fatal(err)
		}
		return files[0].Data
	}
	const (
		pkg     = "vendor/superschematic/runtime/formulas/typescript"
		build   = "Build @superschematic/formulas at " + pkg
		install = "Install the TypeScript workspace from schemas/dist/bun.lock"
	)
	before := render(t, "")
	data := render(t, pkg, "storefront")
	workflow := parseWorkflow(t, data)
	check := workflow.jobs["check"]
	var names []string
	for _, s := range check.Steps {
		names = append(names, s.Name)
	}
	index := func(name string) int { return slices.Index(names, name) }
	for _, name := range []string{"Set up Bun", build, install, "Type-check server storefront"} {
		if index(name) < 0 {
			t.Fatalf("check has no step %q:\n%q", name, names)
		}
	}
	if !(index("Set up Bun") < index(build) && index(build) < index(install) && index(install) < index("Type-check server storefront")) {
		t.Errorf("check builds the evaluator's package out of order:\n%q", names)
	}
	if s := check.step(build); s.WorkingDirectory != pkg || s.Run != "bun install --frozen-lockfile && bun run build" {
		t.Errorf("%s: %+v", build, s)
	}
	if index("Set up Rust") >= 0 {
		t.Errorf("check sets up Rust for the evaluator's package, which needs none:\n%q", names)
	}
	for id, j := range workflow.jobs {
		if id != "check" && j.step(build) != nil {
			t.Errorf("job %s builds the evaluator's package, though it neither type-checks nor bundles a server", id)
		}
	}

	// No deployable listed, and one listed that no environment places: the
	// workflow of a stack with no formula source.
	if got := render(t, pkg); !bytes.Equal(got, before) {
		t.Errorf("a stack that lists no deployable over a formula source renders another workflow:\n%s", got)
	}
	if got := render(t, pkg, "elsewhere"); !bytes.Equal(got, before) {
		t.Errorf("a stack whose listed deployable no environment places renders another workflow:\n%s", got)
	}
}

// TestFormulasWorkersCIPrepareBuildsTheEvaluatorsPackageForABundle (#1314): an
// environment that runs a server over a formula's source from a Workers
// bundle has the prepare job, which bundles it, build the evaluator's
// package before it installs the workspace, and the behaviors' core's too
// when a checkout holds it, with Rust set up. A bundled server over
// behaviors and no source has it build the core's alone (D103), without
// which the bundle resolves no @superschematic/rules. Where every
// environment runs the server from an image, and where the bundled server
// is over neither, prepare builds neither.
func TestFormulasWorkersCIPrepareBuildsTheEvaluatorsPackageForABundle(t *testing.T) {
	const (
		pkg      = "vendor/superschematic/runtime/formulas/typescript"
		formulas = "Build @superschematic/formulas at " + pkg
		rules    = "Build @superschematic/rules of the checkout vendor/superschematic"
		install  = "Install the TypeScript workspace from schemas/dist/bun.lock"
	)
	prepare := func(t *testing.T, bundled, pricing string, rulesTypeScript ...string) []string {
		t.Helper()
		req := storefrontRequest()
		env := *req.Environments[0].Environment
		env.Deployables = slices.Clone(env.Deployables)
		for i, d := range env.Deployables {
			placed := *d
			if d.Name == bundled {
				placed.Artifact = ir.ArtifactBundle
			}
			if d.Name == "pricing" {
				placed.Language = pricing
			}
			env.Deployables[i] = &placed
		}
		req.Environments[0].Environment = &env
		req.Stack.FormulasPackage = pkg
		req.Stack.FormulasTypeScript = []string{"storefront"}
		if len(rulesTypeScript) > 0 {
			req.Stack.RulesCheckout = "vendor/superschematic"
			req.Stack.RulesTypeScript = rulesTypeScript
		}
		files, err := cigen.GitHub().Render(req)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, s := range parseWorkflow(t, files[0].Data).jobs["prepare"].Steps {
			names = append(names, s.Name)
		}
		return names
	}
	const ts, rust = registry.APILanguageTypeScript, registry.APILanguageRust
	for _, tc := range []struct {
		name, bundled, pricing string
		rules                  []string
		want                   []string
	}{
		{"a bundle", "storefront", ts, nil, []string{"Build the services", formulas, install}},
		{"a bundle, with the core's checkout", "storefront", ts, []string{"pricing", "storefront"}, []string{"Build the services", "Set up Rust", rules, formulas, install}},
		{"a bundle beside a Rust server, whose build set Rust up", "storefront", rust, []string{"storefront"}, []string{"Build the services", rules, formulas, install}},
		{"an image", "", ts, []string{"storefront"}, []string{"Build the services"}},
		{"a bundle over behaviors and no source", "pricing", ts, []string{"pricing", "storefront"}, []string{"Build the services", "Set up Rust", rules, install}},
		{"a bundle over neither", "pricing", ts, []string{"storefront"}, []string{"Build the services", install}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			names := prepare(t, tc.bundled, tc.pricing, tc.rules...)
			from, to := slices.Index(names, "Build the services"), slices.IndexFunc(names, func(name string) bool { return strings.HasPrefix(name, "Prepare ") })
			if from < 0 || to < from || !slices.Equal(names[from:to], tc.want) {
				t.Errorf("prepare's steps before it prepares = %q, want %q", names, tc.want)
			}
		})
	}
}
