package generator

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	ir "github.com/parable-work/superschematic/ir"
)

// The apps of a stack (D78, #654): each `@app` of a Go, TypeScript or Rust
// API is a deployable whose entrypoint the stack's build writes beside the
// servers', and whose program is a Go package, TypeScript package or Rust
// library crate the project writes, at the naming file's
// [implementation_paths] go_app, typescript_app or rust_app template. The
// build scaffolds a missing app once, with a Serve/serve that answers 501
// Not Implemented, and refuses an existing app that declares no Serve/serve.

// appScaffold is the package or crate of an app the build writes, because it
// is missing, once the stack's plans pass.
type appScaffold struct {
	goOutput    *apigen.APIOutput
	goImpl      servergen.Implementation
	goNewModule bool
	goModules   []servergen.Module

	tsOutput *tsrestgen.APIOutput

	rustOutput *rustrestgen.APIOutput

	app string
	dir string
}

// write writes the scaffold, unless an app is there by now.
func (sc appScaffold) write(r run) error {
	switch {
	case sc.goOutput != nil:
		written, err := apigen.WriteAppScaffold(sc.goOutput, sc.app, sc.dir)
		if err != nil {
			return fmt.Errorf("generator: the package of app %s of %s: %w", sc.app, sc.goOutput.SchemaName, err)
		}
		if !written {
			return nil
		}
		r.Logf("  + app scaffold of %s of %s written to %s\n", sc.app, sc.goOutput.SchemaName, sc.dir)
		if sc.goNewModule {
			if err := servergen.WriteAppModule(r.Options.Naming, sc.goOutput.SchemaName, sc.app, sc.goImpl, sc.goOutput.ModulePath, sc.goModules); err != nil {
				return err
			}
		}
		return nil
	case sc.tsOutput != nil:
		written, err := tsrestgen.WriteAppScaffold(sc.tsOutput, sc.app, sc.dir, r.Options.Naming)
		if err != nil {
			return fmt.Errorf("generator: the package of app %s of %s: %w", sc.app, sc.tsOutput.SchemaName, err)
		}
		if written {
			r.Logf("  + app scaffold of %s of %s written to %s\n", sc.app, sc.tsOutput.SchemaName, sc.dir)
		}
		return nil
	default:
		written, err := rustrestgen.WriteAppScaffold(sc.rustOutput, sc.app, sc.dir, APIDir(r.Options.OutputRoot, sc.rustOutput.SchemaName), r.Options.Naming)
		if err != nil {
			return fmt.Errorf("generator: the crate of app %s of %s: %w", sc.app, sc.rustOutput.SchemaName, err)
		}
		if written {
			r.Logf("  + app scaffold of %s of %s written to %s\n", sc.app, sc.rustOutput.SchemaName, sc.dir)
		}
		return nil
	}
}

// goAppImplementation locates the Go module that holds the Go app package at
// dir, or returns the module path the scaffold writes when no go.mod encloses
// dir under the repository root.
func (r run) goAppImplementation(service, app, dir string) (impl servergen.Implementation, newModule bool, err error) {
	impl.Dir = dir
	module, moduleDir, found, err := servergen.FindModule(dir, r.Options.RepositoryRoot)
	if err != nil {
		return impl, false, fmt.Errorf("generator: app %s of %s: %w", app, service, err)
	}
	if !found {
		module, moduleDir, newModule = servergen.AppModulePath(r.Options.Naming, service, app), dir, true
	}
	impl.Module, impl.ModuleDir = module, moduleDir
	if impl.Import, err = servergen.ImportPath(module, moduleDir, dir); err != nil {
		return impl, false, err
	}
	return impl, newModule, nil
}

// planGoApp plans the entrypoint of a, an app of a Go API of the stack, whose
// package is at dir, and its scaffold when it is missing. It refuses a package
// that exists and declares no Serve, or exists in no Go module.
func (r *serverPlanner) planGoApp(stackName string, a *ir.ResolvedDeployable, dir string, cloudSQL []string) (*servergen.Server, *appScaffold, error) {
	impl, newModule, err := r.goAppImplementation(a.App.API, a.App.Name, dir)
	if err != nil {
		return nil, nil, fmt.Errorf("stack %s: %w", stackName, err)
	}
	exists, err := apigen.ImplementationExists(dir)
	if err != nil {
		return nil, nil, err
	}
	if newModule && exists {
		return nil, nil, fmt.Errorf("stack %s: app %s of %s, at %s, is in no Go module; add a go.mod at it or above it, under %s", stackName, a.App.Name, a.App.API, dir, r.Options.RepositoryRoot)
	}
	if exists {
		if err := r.checkGoApp(stackName, a, dir); err != nil {
			return nil, nil, err
		}
	}
	server, _, output, apiModules, err := r.planGo(stackName, a, cloudSQL, nil, &servergen.GoAppInput{Name: a.App.Name, Implementation: impl}, nil)
	if err != nil {
		return nil, nil, err
	}
	if exists {
		r.warnGoModuleReplaces(fmt.Sprintf("stack %s: app %s of %s", stackName, a.App.Name, a.App.API), impl, apiModules, "its module needs to build on its own")
		return server, nil, nil
	}
	return server, &appScaffold{
		goOutput:    output,
		goImpl:      impl,
		goNewModule: newModule,
		goModules:   apiModules,
		app:         a.App.Name,
		dir:         dir,
	}, nil
}

// checkGoApp refuses the package of Go app a, at dir, that declares no Serve.
func (r run) checkGoApp(stackName string, a *ir.ResolvedDeployable, dir string) error {
	declares, err := apigen.DeclaresFunc(dir, apigen.ServeFunc)
	if err != nil || declares {
		return err
	}
	parts := apigen.AppInfo{Name: a.App.Name}.PartsName()
	return fmt.Errorf("stack %s: app %s of %s is the package at %s, which declares no %s; add\n\n"+
		"\tfunc %s(ctx context.Context, parts api.%s) error\n\n"+
		"where api is %s, serving the app on parts.Addr until ctx ends or the process should exit (D78, #654)",
		stackName, a.App.Name, a.App.API, dir, apigen.ServeFunc, apigen.ServeFunc, parts, r.Options.Naming.GoAPIModule(a.App.API))
}

// planTypeScriptApp plans the entrypoint of a, an app of a TypeScript API of
// the stack, whose package is at dir, and its scaffold when it is missing. It
// refuses a package that exists without package.json or without a serve export.
func (r *serverPlanner) planTypeScriptApp(stackName string, a *ir.ResolvedDeployable, dir string, cloudSQL []string) (*servergen.TypeScriptServer, *appScaffold, []string, error) {
	exists, err := tsrestgen.ImplementationExists(dir)
	if err != nil {
		return nil, nil, nil, err
	}
	if exists {
		if _, err := os.Stat(filepath.Join(dir, servergen.TypeScriptPackageFile)); errors.Is(err, fs.ErrNotExist) {
			return nil, nil, nil, fmt.Errorf("stack %s: app %s of %s, at %s, holds no package.json, by which the Bun workspace links it; add one named %s", stackName, a.App.Name, a.App.API, dir, r.Options.Naming.NpmAppImplementationPackage(a.App.API, a.App.Name))
		}
		if err := r.checkTypeScriptApp(stackName, a, dir); err != nil {
			return nil, nil, nil, err
		}
	}
	pkg, err := servergen.AppPackage(r.Options.Naming, a.App.API, a.App.Name, dir)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("stack %s: %w", stackName, err)
	}
	server, _, output, providers, err := r.planTypeScript(stackName, a, cloudSQL, nil, false, nil, &servergen.TypeScriptAppInput{
		Name:           a.App.Name,
		Implementation: servergen.TypeScriptImplementation{Dir: dir, Package: pkg},
	}, nil)
	if err != nil {
		return nil, nil, nil, err
	}
	if exists {
		r.warnScaffoldDependencies(fmt.Sprintf("stack %s: app %s of %s", stackName, a.App.Name, a.App.API), dir, output.AppDependencies(), "its scaffold depends on now")
		return server, nil, providers, nil
	}
	return server, &appScaffold{
		tsOutput: output,
		app:      a.App.Name,
		dir:      dir,
	}, providers, nil
}

// checkTypeScriptApp refuses the package of TypeScript app a, at dir, that
// exports no serve.
func (r run) checkTypeScriptApp(stackName string, a *ir.ResolvedDeployable, dir string) error {
	exports, err := tsrestgen.ExportsName(dir, tsrestgen.ServeFunc)
	if err != nil || exports {
		return err
	}
	parts := tsrestgen.AppInfo{Name: a.App.Name}.PartsName()
	return fmt.Errorf("stack %s: app %s of %s is the package at %s, which exports no %s; add\n\n"+
		"  export const %s: %sServe = async (parts: %s): Promise<void> => {\n    // serve on parts.port until parts.signal aborts\n  };\n\n"+
		"importing %s and %sServe from %s (D78, #654)",
		stackName, a.App.Name, a.App.API, dir, tsrestgen.ServeFunc, tsrestgen.ServeFunc, a.App.Name, parts, parts, a.App.Name, r.Options.Naming.NpmAPIPackage(a.App.API))
}

// planRustApp plans the entrypoint of a, an app of a Rust API of the
// stack, whose crate is at dir, and the scaffold of the crate when it is
// missing. It refuses a crate that exists and declares no serve.
func (r *serverPlanner) planRustApp(stackName string, a *ir.ResolvedDeployable, dir string) (*servergen.RustServer, *appScaffold, error) {
	impl, err := servergen.ReadRustApp(r.Options.Naming, a.App.API, a.App.Name, dir)
	if err != nil {
		return nil, nil, fmt.Errorf("stack %s: %w", stackName, err)
	}
	if impl.Manifest != nil {
		if err := r.checkRustApp(stackName, a, dir); err != nil {
			return nil, nil, err
		}
	}
	server, _, output, err := r.planRust(stackName, a, nil, &servergen.AppInput{Name: a.App.Name, Implementation: impl}, nil)
	if err != nil {
		return nil, nil, err
	}
	if impl.Manifest != nil {
		if deps, err := rustrestgen.AppDependencies(output, a.App.Name, dir, APIDir(r.Options.OutputRoot, a.App.API), r.Options.Naming); err == nil {
			r.warnCrateDependencies(fmt.Sprintf("stack %s: app %s of %s", stackName, a.App.Name, a.App.API), dir, deps, "its scaffold depends on now")
		}
		return server, nil, nil
	}
	return server, &appScaffold{rustOutput: output, app: a.App.Name, dir: dir}, nil
}

// checkRustApp refuses the crate of app a, at dir, whose src/lib.rs
// declares no serve, which the app's entrypoint calls: the build never
// writes into the crate, and cargo would fail only when it builds the
// app's entrypoint.
func (r run) checkRustApp(stackName string, a *ir.ResolvedDeployable, dir string) error {
	declares, err := rustrestgen.DeclaresFunc(dir, rustrestgen.ServeFunc)
	if err != nil || declares {
		return err
	}
	crate := strings.ReplaceAll(r.Options.Naming.RustAPICrate(a.App.API), "-", "_")
	parts := rustrestgen.AppInfo{Name: a.App.Name}.PartsName()
	return fmt.Errorf("stack %s: app %s of %s is the crate at %s, which declares no %s in %s; add\n\n"+
		"  pub async fn %s(parts: %s::%s::%s) -> std::io::Result<()>\n\n"+
		"which serves the app on parts.addr until the process should exit, with the API's Deps and implementations in parts (D78)",
		stackName, a.App.Name, a.App.API, dir, rustrestgen.ServeFunc, rustrestgen.ImplementationLib, rustrestgen.ServeFunc, crate, rustrestgen.AppsModule, parts)
}
