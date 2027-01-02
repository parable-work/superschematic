package tsrestgen

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	ir "github.com/parable-work/superschematic/ir"
)

// The apps of a TypeScript API (D78, #654): each `@app` class gets a Parts
// interface in apps.ts holding what the app's entrypoint builds from the
// environment as the API's server does: the API's Deps, its Implementations,
// its identity service or authenticator when applicable, its service
// authenticator when applicable, its listen port and address, its shutdown
// AbortSignal, and its MCP confirmation key. The app's own package lives at
// the naming file's [implementation_paths] typescript_app template and
// exports serve(parts).

// ServeFunc is the function an app's TypeScript package exports, which the
// app's entrypoint calls with the generated Parts object.
const ServeFunc = "serve"

// AppsFile is the file of the generated API package that declares each app's
// Parts interface.
const AppsFile = "apps.ts"

// AppInfo is an app of the API (D78, #654): its `@app` class and the
// interface in apps.ts that holds its parts.
type AppInfo struct {
	// Name is the app's `@app` class.
	Name string

	// Parts is the interface in apps.ts that holds what the app's entrypoint
	// hands its serve: BackofficeParts.
	Parts string

	// CallsAPI is whether the app calls its API's own server over HTTP
	// (#1394): its parts then hold the server's endpoint.
	CallsAPI bool
}

// PartsName is the name of the interface in apps.ts that holds the app's
// parts.
func (a AppInfo) PartsName() string {
	if a.Parts != "" {
		return a.Parts
	}
	return tsutil.ToClassName(a.Name) + "Parts"
}

// AppsOf reads the API's apps from schema, sorted by name.
func AppsOf(schema *ir.Schema) []AppInfo {
	if schema == nil {
		return nil
	}
	var apps []AppInfo
	for _, app := range schema.Apps {
		if app == nil {
			continue
		}
		apps = append(apps, AppInfo{
			Name:     app.Name,
			Parts:    tsutil.ToClassName(app.Name) + "Parts",
			CallsAPI: app.CallsAPI,
		})
	}
	slices.SortFunc(apps, func(a, b AppInfo) int { return strings.Compare(a.Name, b.Name) })
	return apps
}

// Apps returns the API's apps, sorted by name.
func (o *APIOutput) Apps() []AppInfo { return o.Deps.Apps }

// HasApps reports whether the API declares an app, for which WriteAPI writes
// apps.ts and index.ts re-exports it.
func (o *APIOutput) HasApps() bool { return len(o.Deps.Apps) > 0 }

// AppsCallAPI reports whether an app of the API calls the API's own server
// over HTTP (#1394).
func (o *APIOutput) AppsCallAPI() bool {
	return slices.ContainsFunc(o.Deps.Apps, func(a AppInfo) bool { return a.CallsAPI })
}

// AppsRuntimeTypes are the types apps.ts imports from the HTTP runtime's main
// entry.
func (o *APIOutput) AppsRuntimeTypes() []string {
	var out []string
	if o.ChecksEndUsers() {
		out = append(out, "Authenticator")
	}
	if o.HasServiceCallers {
		out = append(out, "ServiceAuthenticator")
	}
	if o.AppsCallAPI() {
		out = append(out, "Service")
	}
	return out
}

// App returns the API's app named name, or nil when it declares none.
func (o *APIOutput) App(name string) *AppInfo {
	for i := range o.Deps.Apps {
		if o.Deps.Apps[i].Name == name {
			return &o.Deps.Apps[i]
		}
	}
	return nil
}

// SetApps sets the API's apps directly on Deps.
func (o *APIOutput) SetApps(apps []AppInfo) {
	o.Deps.Apps = slices.Clone(apps)
}

// AppDependencies returns what a scaffolded TypeScript app's package.json
// depends on: the API's package from the workspace.
func (o *APIOutput) AppDependencies() []tsutil.Dependency {
	return []tsutil.Dependency{
		{Name: o.PackageName, Spec: tsutil.WorkspaceSpec},
	}
}

// AppScaffold is the template view WriteAppScaffold renders package.json,
// tsconfig.json and index.ts from.
type AppScaffold struct {
	*APIOutput
	App          AppInfo
	AppPackage   string
	Dependencies []tsutil.Dependency
}

// WriteAppScaffold writes the one-time TypeScript scaffold of app into dir
// when dir holds no .ts file. It never overwrites an existing package and
// reports whether it wrote.
func WriteAppScaffold(output *APIOutput, app, dir string, names naming.Naming) (bool, error) {
	exists, err := ImplementationExists(dir)
	if err != nil || exists {
		return false, err
	}
	info := output.App(app)
	if info == nil {
		return false, fmt.Errorf("tsrestgen: %s declares no app %s", output.SchemaName, app)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, fmt.Errorf("create app package %s: %w", dir, err)
	}
	view := AppScaffold{
		APIOutput:    output,
		App:          *info,
		AppPackage:   names.OrDefault().NpmAppImplementationPackage(output.SchemaName, info.Name),
		Dependencies: output.AppDependencies(),
	}
	for _, file := range []struct{ template, name string }{
		{"app-package.tmpl", "package.json"},
		{"implementation-tsconfig.tmpl", "tsconfig.json"},
		{"app-index.tmpl", ImplementationFile},
	} {
		target := filepath.Join(dir, file.name)
		if _, err := os.Stat(target); err == nil {
			continue
		}
		if err := generateFile(file.template, target, view); err != nil {
			return false, fmt.Errorf("write app scaffold: %w", err)
		}
	}
	return true, nil
}

// writeApps writes apps.ts when output declares apps, or removes a stale one
// from an earlier build when it declares none.
func writeApps(output *APIOutput, outputDir string) error {
	if !output.HasApps() {
		if err := os.Remove(filepath.Join(outputDir, AppsFile)); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove stale %s: %w", AppsFile, err)
		}
		return nil
	}
	if err := generateFile("apps.tmpl", filepath.Join(outputDir, AppsFile), output); err != nil {
		return fmt.Errorf("generate %s: %w", AppsFile, err)
	}
	return nil
}
