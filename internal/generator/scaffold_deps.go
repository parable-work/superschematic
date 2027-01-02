package generator

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/sitegen"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// warnScaffoldDependencies warns when the TypeScript package at dir, which
// the build scaffolded once and no longer writes (D51, D55), lacks one of
// deps in every dependency table of its package.json (D100): what names
// the package, and why says what needs deps. The warning gives the lines
// to add; the build does not add them, since the package is the author's.
func (r run) warnScaffoldDependencies(what, dir string, deps []tsutil.Dependency, why string) {
	missing, err := tsutil.MissingDependencies(dir, deps)
	if err != nil {
		r.Warnf("%s, at %s: reading what its package.json depends on: %v", what, r.repositoryPath(dir), err)
		return
	}
	names := make([]string, len(missing))
	for i, dep := range missing {
		names[i] = dep.Name
	}
	r.warnScaffoldLacks(what, dir, names, why, "package's package.json", tsutil.DependencyLines(missing), "its dependencies")
}

// warnCrateDependencies is warnScaffoldDependencies for the Rust crate at
// dir, which the build scaffolded once and no longer writes (D57): a
// dependency of deps its Cargo.toml lacks (D100).
func (r run) warnCrateDependencies(what, dir string, deps []rustrestgen.CargoDependency, why string) {
	missing, err := rustrestgen.MissingCargoDependencies(dir, deps)
	if err != nil {
		r.Warnf("%s, at %s: reading what its Cargo.toml depends on: %v", what, r.repositoryPath(dir), err)
		return
	}
	names := make([]string, len(missing))
	lines := make([]string, len(missing))
	for i, dep := range missing {
		names[i], lines[i] = dep.Crate, "    "+dep.Line()
	}
	r.warnScaffoldLacks(what, dir, names, why, "crate's Cargo.toml", strings.Join(lines, "\n"), "its [dependencies]")
}

// warnGoModuleReplaces warns when the Go module at impl.ModuleDir that
// holds the implementation lacks a replace directive for one of modules
// (D100): what names the implementation, and why says what needs the
// replaces. The warning gives the lines to add; the build does not edit
// go.mod and does not fail, since go.work and server-only builds still
// work without them.
func (r run) warnGoModuleReplaces(what string, impl servergen.Implementation, modules []servergen.Module, why string) {
	modPath := filepath.Join(impl.ModuleDir, servergen.ModFile)
	missing, err := servergen.MissingImplementationReplaces(impl.ModuleDir, impl.Module, modules)
	if err != nil {
		r.Warnf("%s, at %s: reading what its go.mod replaces: %v", what, r.repositoryPath(modPath), err)
		return
	}
	if len(missing) == 0 {
		return
	}
	names := make([]string, len(missing))
	lines := make([]string, len(missing))
	for i, rep := range missing {
		names[i], lines[i] = rep.Path, "    "+rep.Line()
	}
	r.Warnf("%s, whose go.mod is at %s, has no replace for %s, which %s; the build does not edit go.mod, so add\n\n%s\n\nto its replace directives (D100)",
		what, r.repositoryPath(modPath), ir.JoinAnd(names), why, strings.Join(lines, "\n"))
}

// warnScaffoldLacks warns that the scaffold at dir, what, lacks the
// dependencies names, which why says what needs, and that manifest takes
// lines in where.
func (r run) warnScaffoldLacks(what, dir string, names []string, why, manifest, lines, where string) {
	if len(names) == 0 {
		return
	}
	r.Warnf("%s, at %s, does not depend on %s, which %s; the build wrote the %s once and does not write it again, so add\n\n%s\n\nto %s (D100)",
		what, r.repositoryPath(dir), ir.JoinAnd(names), why, manifest, lines, where)
}

// repositoryPath is dir from the repository root (or ImplementationRoot
// when RepositoryRoot is unset), as a message names a directory of the
// project, or dir itself when it lies elsewhere.
func (r run) repositoryPath(dir string) string {
	root := r.Options.RepositoryRoot
	if root == "" {
		root = r.Options.ImplementationRoot
	}
	if root == "" {
		return dir
	}
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return dir
	}
	return filepath.ToSlash(rel)
}

// ScaffoldWarning is one warning CheckScaffoldDependencies found for an
// existing scaffold manifest: File is the manifest's path (package.json,
// Cargo.toml or go.mod) and Message is what the scaffold lacks or builds
// with (D100, D101).
type ScaffoldWarning struct {
	File    string
	Message string
}

// CheckScaffoldDependencies inspects the existing scaffold manifests of the
// loaded service under opts.RepositoryRoot without writing any files: a
// Site service's package.json (missing SDK dependencies and pre-D101
// unchecked build script), and an API service's existing TypeScript
// implementation package.json, Rust implementation and app Cargo.toml, or
// Go implementation go.mod replaces (D100, D101). Missing manifests and
// schemas whose in-memory API output cannot be built are skipped: build
// reports those.
func CheckScaffoldDependencies(schema *ir.Schema, cfg *schemaconfig.SchemaConfig, opts Options) []ScaffoldWarning {
	if schema == nil || cfg == nil || opts.RepositoryRoot == "" {
		return nil
	}
	if opts.Clock == nil {
		opts.Clock = codegen.DefaultClock()
	}
	opts.Naming = opts.Naming.OrDefault()
	if opts.Registry == nil {
		core, err := assembleCore(opts.Naming)
		if err != nil {
			return nil
		}
		opts.Registry = core
	}
	outputs, err := registry.ParseOutputs(cfg.Outputs, opts.Registry)
	if err != nil {
		return nil
	}
	if opts.OutputRoot == "" {
		if opts.SchemasRoot != "" {
			opts.OutputRoot = filepath.Join(opts.SchemasRoot, "dist")
		} else {
			opts.OutputRoot = filepath.Join(opts.RepositoryRoot, "schemas", "dist")
		}
	}
	opts.Log = nil

	r, _ := newRun(schema, cfg, outputs, opts, opts.Registry)
	var out []ScaffoldWarning
	collect := func(file string, fn func()) {
		before := len(r.Result.Warnings)
		fn()
		for _, msg := range r.Result.Warnings[before:] {
			out = append(out, ScaffoldWarning{File: file, Message: msg})
		}
	}

	switch schema.Kind {
	case ir.SchemaKindSite:
		dir := r.Options.Naming.SiteImplementationDir(r.Options.RepositoryRoot, r.Config.Name)
		manifest := filepath.Join(dir, tsutil.ManifestFile)
		if _, err := os.Stat(manifest); err != nil {
			return nil
		}
		site, err := sitegen.Of(r.Schema, r.Options.Naming, r.siteSDKs, nil, nil)
		if err != nil {
			return nil
		}
		collect(manifest, func() {
			r.warnScaffoldDependencies(fmt.Sprintf("site %s: its package", r.Config.Name), dir, site.Dependencies(), "config.generated.ts imports")
			r.warnUncheckedSiteBuild(site, dir)
		})
	case ir.SchemaKindAPI:
		if !outputs.APIEnabled() || outputs.API.Protocol != APIProtocolREST {
			return nil
		}
		switch outputs.API.Language {
		case APILanguageTypeScript:
			dir := r.Options.Naming.TypeScriptImplementationDir(r.Options.RepositoryRoot, r.Config.Name)
			manifest := filepath.Join(dir, tsutil.ManifestFile)
			_, implStatErr := os.Stat(manifest)
			implExists := implStatErr == nil
			var apps []string
			for _, app := range r.Schema.Apps {
				if app == nil {
					continue
				}
				appDir := r.Options.Naming.TypeScriptAppDir(r.Options.RepositoryRoot, r.Config.Name, app.Name)
				if _, err := os.Stat(filepath.Join(appDir, tsutil.ManifestFile)); err == nil {
					apps = append(apps, app.Name)
				}
			}
			slices.Sort(apps)
			if !implExists && len(apps) == 0 {
				return nil
			}
			output, _, err := r.typeScriptAPI()
			if err != nil || output == nil {
				return nil
			}
			if implExists {
				collect(manifest, func() {
					r.warnScaffoldDependencies(fmt.Sprintf("the implementation of %s", r.Config.Name), dir, output.ImplementationDependencies(), "its scaffold depends on now")
				})
			}
			for _, app := range apps {
				appDir := r.Options.Naming.TypeScriptAppDir(r.Options.RepositoryRoot, r.Config.Name, app)
				appManifest := filepath.Join(appDir, tsutil.ManifestFile)
				collect(appManifest, func() {
					r.warnScaffoldDependencies(fmt.Sprintf("app %s of %s", app, r.Config.Name), appDir, output.AppDependencies(), "its scaffold depends on now")
				})
			}
		case APILanguageRust:
			implDir := r.Options.Naming.RustImplementationDir(r.Options.RepositoryRoot, r.Config.Name)
			implExists, _ := rustrestgen.ImplementationExists(implDir)
			var apps []string
			for _, app := range r.Schema.Apps {
				if app == nil {
					continue
				}
				appDir := r.Options.Naming.RustAppDir(r.Options.RepositoryRoot, r.Config.Name, app.Name)
				if ok, _ := rustrestgen.ImplementationExists(appDir); ok {
					apps = append(apps, app.Name)
				}
			}
			slices.Sort(apps)
			if !implExists && len(apps) == 0 {
				return nil
			}
			output, _, err := r.rustAPI()
			if err != nil || output == nil {
				return nil
			}
			apiDir := APIDir(r.Options.OutputRoot, r.Config.Name)
			if implExists {
				manifest := filepath.Join(implDir, rustrestgen.ImplementationManifest)
				if deps, err := rustrestgen.ImplementationDependencies(output, implDir, apiDir, r.Options.Paths, r.Options.Naming); err == nil {
					collect(manifest, func() {
						r.warnCrateDependencies(fmt.Sprintf("the implementation of %s", r.Config.Name), implDir, deps, "its scaffold depends on now")
					})
				}
			}
			for _, app := range apps {
				appDir := r.Options.Naming.RustAppDir(r.Options.RepositoryRoot, r.Config.Name, app)
				manifest := filepath.Join(appDir, rustrestgen.ImplementationManifest)
				if deps, err := rustrestgen.AppDependencies(output, app, appDir, apiDir, r.Options.Naming); err == nil {
					collect(manifest, func() {
						r.warnCrateDependencies(fmt.Sprintf("app %s of %s", app, r.Config.Name), appDir, deps, "its scaffold depends on now")
					})
				}
			}
		case APILanguageGo:
			type goTarget struct {
				what string
				impl servergen.Implementation
			}
			var targets []goTarget
			checkedDirs := map[string]bool{}
			addGoTarget := func(what, dir string) {
				exists, err := apigen.ImplementationExists(dir)
				if err != nil || !exists {
					return
				}
				module, moduleDir, found, err := servergen.FindModule(dir, r.Options.RepositoryRoot)
				if err != nil {
					out = append(out, ScaffoldWarning{
						File:    filepath.Join(dir, servergen.ModFile),
						Message: fmt.Sprintf("%s, at %s: reading its go.mod: %v", what, r.repositoryPath(dir), err),
					})
					return
				}
				if !found || checkedDirs[moduleDir] {
					return
				}
				checkedDirs[moduleDir] = true
				targets = append(targets, goTarget{
					what: what,
					impl: servergen.Implementation{Dir: dir, Module: module, ModuleDir: moduleDir},
				})
			}
			addGoTarget(fmt.Sprintf("the implementation of %s", r.Config.Name), r.Options.Naming.GoImplementationDir(r.Options.RepositoryRoot, r.Config.Name))
			var apps []string
			for _, app := range r.Schema.Apps {
				if app != nil {
					apps = append(apps, app.Name)
				}
			}
			slices.Sort(apps)
			for _, app := range apps {
				addGoTarget(fmt.Sprintf("app %s of %s", app, r.Config.Name), r.Options.Naming.GoAppDir(r.Options.RepositoryRoot, r.Config.Name, app))
			}
			if len(targets) == 0 {
				return out
			}
			output, err := r.goServerOutput()
			if err != nil || output == nil {
				return out
			}
			modules := r.goServerModules(output, false)
			for _, target := range targets {
				manifest := filepath.Join(target.impl.ModuleDir, servergen.ModFile)
				collect(manifest, func() {
					r.warnGoModuleReplaces(target.what, target.impl, modules, "its module needs to build on its own")
				})
			}
		}
	}
	return out
}
