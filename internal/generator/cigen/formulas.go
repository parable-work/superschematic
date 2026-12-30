package cigen

import (
	"slices"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// formulasOf sets st's FormulasPackage and FormulasTypeScript (#1314): the
// TypeScript servers, jobs and workers of envs with a sql edge to a
// database one of whose tables gives a Formulas field its source, which
// each settles with the formula evaluator and so depends on its npm
// package, when the naming file's [paths] formulas_typescript names the
// package's directory. A package outside the repository, where a CI job
// starts, is logged and left out. A database the build cannot load is left
// to the generators that read it.
func formulasOf(c registry.GenerateContext, name string, st *registry.CIStack, envs []*ir.ResolvedEnvironment, rel func(what, p string) (string, error)) {
	pkg := c.Options.Paths.FormulasTypeScript
	if pkg == "" {
		return
	}
	typeScript := map[string]bool{}
	for _, env := range envs {
		for _, d := range env.Deployables {
			if d.Kind.RunsCode() && d.Language == registry.APILanguageTypeScript {
				typeScript[d.Name] = true
			}
		}
	}
	sources := map[string]bool{}
	var names []string
	for _, env := range envs {
		for _, e := range env.Edges {
			if e.Kind != ir.EdgeSQL || !typeScript[e.From] {
				continue
			}
			has, ok := sources[e.Service.Name]
			if !ok {
				has = formulaSources(c, e.Service.Name)
				sources[e.Service.Name] = has
			}
			if has {
				names = append(names, e.From)
			}
		}
	}
	if len(names) == 0 {
		return
	}
	dir, err := rel("the formula evaluator's package", pkg)
	if err != nil {
		c.Logf("  - %s CI of stack %s does not build the formula evaluator's package: %v\n", Name, name, err)
		return
	}
	slices.Sort(names)
	st.FormulasPackage = dir
	st.FormulasTypeScript = slices.Compact(names)
}

// formulaSources reports whether a table of the database db gives a
// Formulas field its source (#1314).
func formulaSources(c registry.GenerateContext, db string) bool {
	if c.LoadDependency == nil {
		return false
	}
	schema, err := c.LoadDependency(db)
	if err != nil {
		return false
	}
	_, _, found := schema.FindFormulaSource()
	return found
}

// formulasBundlePackages are the packages the prepare job builds in the
// repository before it installs the workspace, when one of environments
// runs a deployable of the stack's FormulasTypeScript from a bundle:
// `stack prepare` bundles it on the runner, and the bundle holds the
// evaluator and its engine. It holds the behaviors' core too, which the
// workspace takes from a checkout when [paths] rules_typescript names one.
func (g github) formulasBundlePackages(environments []string) []step {
	st := g.req.Stack
	var bundles []deployable
	for _, env := range g.req.Environments {
		if !slices.Contains(environments, env.Environment.Environment) {
			continue
		}
		for _, d := range env.Environment.Deployables {
			if d.HasBundle() && slices.Contains(st.FormulasTypeScript, d.Name) {
				bundles = append(bundles, deployable{d.Kind, d.Name})
			}
		}
	}
	if len(bundles) == 0 {
		return nil
	}
	var steps []step
	if linksRules(bundles, st.RulesTypeScript) {
		// buildSteps set Rust up for a stack with a Rust deployable.
		if len(g.deployables(registry.APILanguageRust)) == 0 {
			steps = append(steps, setupRust())
		}
		steps = append(steps, rulesTypeScriptPackage(st.RulesCheckout))
	}
	return append(steps, formulasTypeScriptPackage(st.FormulasPackage))
}

// formulasTypeScriptPackage builds the dist/ of the @superschematic/formulas
// at dir, which the output root's workspace takes in place of the
// published one, which no release ships yet (#1314): its compiled ESM,
// with its own install, frozen to its lockfile, for the compiler. The
// workspace's install, after it, takes it. It needs no Rust: the engine it
// runs sources in is a WebAssembly module the package's directory holds.
func formulasTypeScriptPackage(dir string) step {
	return step{
		name: "Build @superschematic/formulas at " + dir,
		dir:  dir,
		run:  "bun install --frozen-lockfile && bun run build",
	}
}
