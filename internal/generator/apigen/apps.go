package apigen

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/goutil"
	ir "github.com/parable-work/superschematic/ir"
)

// The apps of a Go API (D78, #654): each `@app` class gets a Parts struct in
// apps.go holding what the app's entrypoint builds from the environment as
// the API's server does: the API's Deps, its Implementations, its identity
// service or auth middleware when applicable, its service authenticator when
// applicable, the address to listen on, and its MCP confirmation key. The
// app's own Go package lives at the naming file's [implementation_paths]
// go_app template and declares Serve(ctx, parts).

// ServeFunc is the function an app's Go package declares, which the app's
// entrypoint calls with the generated Parts struct.
const ServeFunc = "Serve"

// AppsFile is the file of the generated API module that declares each app's
// Parts struct.
const AppsFile = "apps.go"

// AppScaffoldFile is the file WriteAppScaffold writes into a missing app
// package.
const AppScaffoldFile = "app.go"

// AppInfo is an app of the API (D78, #654): its `@app` class and the struct
// in apps.go that holds its parts.
type AppInfo struct {
	// Name is the app's `@app` class.
	Name string

	// Parts is the struct in apps.go that holds what the app's entrypoint
	// hands its Serve: BackofficeParts.
	Parts string

	// CallsAPI is whether the app calls its API's own server over HTTP
	// (#1394): its parts then hold the server's endpoint.
	CallsAPI bool
}

// PartsName is the name of the struct in apps.go that holds the app's parts.
func (a AppInfo) PartsName() string {
	if a.Parts != "" {
		return a.Parts
	}
	return goutil.GoPublicIdentifier(a.Name) + "Parts"
}

// appsOf reads the API's apps, sorted by name.
func appsOf(schema *ir.Schema) []AppInfo {
	var apps []AppInfo
	for _, app := range schema.Apps {
		if app == nil {
			continue
		}
		apps = append(apps, AppInfo{
			Name:     app.Name,
			Parts:    goutil.GoPublicIdentifier(app.Name) + "Parts",
			CallsAPI: app.CallsAPI,
		})
	}
	slices.SortFunc(apps, func(a, b AppInfo) int { return strings.Compare(a.Name, b.Name) })
	return apps
}

// HasApps reports whether the API declares an app, for which WriteAPI writes
// apps.go.
func (o *APIOutput) HasApps() bool { return len(o.Apps) > 0 }

// AppsCallAPI reports whether an app of the API calls the API's own server
// over HTTP (#1394).
func (o *APIOutput) AppsCallAPI() bool {
	return slices.ContainsFunc(o.Apps, func(a AppInfo) bool { return a.CallsAPI })
}

// App returns the API's app named name, or nil when it declares none.
func (o *APIOutput) App(name string) *AppInfo {
	for i := range o.Apps {
		if o.Apps[i].Name == name {
			return &o.Apps[i]
		}
	}
	return nil
}

// AppPackageName returns the Go package name used for a scaffolded app
// package of app.
func AppPackageName(app string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(app) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	name := b.String()
	if name == "" {
		return "app"
	}
	if name[0] >= '0' && name[0] <= '9' {
		return "a" + name
	}
	return name
}

// AppScaffold is the template view WriteAppScaffold renders app.go from.
type AppScaffold struct {
	*APIOutput
	App         AppInfo
	PackageName string
}

// WriteAppScaffold writes the one-time Go scaffold of app into dir when dir
// holds no .go file. It never overwrites an existing package and reports
// whether it wrote.
func WriteAppScaffold(output *APIOutput, app, dir string) (bool, error) {
	exists, err := ImplementationExists(dir)
	if err != nil || exists {
		return false, err
	}
	info := output.App(app)
	if info == nil {
		return false, fmt.Errorf("apigen: %s declares no app %s", output.SchemaName, app)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, fmt.Errorf("create app package %s: %w", dir, err)
	}
	funcs, err := templateFuncs(output.Provider, output.Naming.GoAPI)
	if err != nil {
		return false, err
	}
	view := AppScaffold{
		APIOutput:   output,
		App:         *info,
		PackageName: AppPackageName(info.Name),
	}
	generator := codegen.NewFileGenerator(templatesFS, funcs)
	if err := generateFile(generator, templatesFS, "app-scaffold.tmpl", filepath.Join(dir, AppScaffoldFile), view, funcs); err != nil {
		return false, fmt.Errorf("write app scaffold: %w", err)
	}
	return true, nil
}
