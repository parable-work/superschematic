package apigen

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/template"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/goutil"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/permcatalog"
	"github.com/parable-work/superschematic/internal/profile"
)

//go:embed templates/*.tmpl
var templatesFS embed.FS

// WriteAPI writes the generated API module into outputDir as a flat,
// importable Go module:
//
//	{schema-name}/
//	├── go.mod           # Module definition
//	├── interfaces.go    # Implementation interfaces per namespace
//	├── routes.go        # RegisterRoutes() with handler factories
//	├── middleware.go    # Auth middleware and the database context (public only)
//	├── identity.go      # NewIdentity and the identity route table (D50; Auth.Identity only)
//	├── openapi.go       # Embedded OpenAPI spec constant
//	├── openapi.json     # Standalone spec for downstream tooling
//	├── permissions.json # Permission catalog (only when an operation names a permission)
//	├── index.go         # Index page HTML
//	├── rapidoc.go       # API docs page HTML
//	├── errors.go        # Error shims over superschematic-http-runtime
//	├── response.go      # Response shims over superschematic-http-runtime
//	├── context.go       # Request context shims
//	├── deps.go          # Deps and the implementation's Constructor
//	├── config.go        # EnvConfig and its loader (settings or derived fields)
//	├── constants.go     # SystemUserID (public schemas with a UUID scalar)
//	├── caller.go        # The ORM acting as each request's caller (D87; with a Deps database only)
//	├── behaviors.go     # The behavior operations' caller and refusals, and the behavior workers' queues (D103; with either only)
//	├── tables.go        # The table operations' handlers over the ORM (D106; with a @tableOperation only)
//	└── fileupload.go    # Multipart upload helpers (only with file uploads)
func WriteAPI(output *APIOutput, outputDir string) error {
	return WriteAPIWithProfile(output, outputDir, nil, false)
}

// WriteAPIWithProfile writes the generated API module with shared codegen profiling.
func WriteAPIWithProfile(output *APIOutput, outputDir string, prof *profile.Profiler, skipFormat bool, phasePrefixes ...string) error {
	// The user model's operations are the identity runtime's (D50): the
	// interfaces, the router and the Deps leave them out, and the router
	// mounts the runtime's handlers at their routes. A table's behavior
	// operations are the ORM's (D103): the router mounts generated handlers
	// that call it. The table operations are served from the database's
	// tables (D106): the router mounts the handlers tables.go holds.
	output, err := ImplementedOutput(output)
	if err != nil {
		return err
	}
	// A provider that signs users in over the user model (#1323) has no
	// sign-in in the Go runtime. An internal API takes no end user, so it is
	// served as it is without the user model.
	if ExternalUsers(output.Provider) {
		if output.IsPublic || len(output.IdentityEndpoints) > 0 {
			return fmt.Errorf("apigen: %s: the auth provider %s signs users in, and the Go server verifies none of its tokens; serve the API in TypeScript or Rust (outputs.api.language), or have the provider sign no users in", output.SchemaName, output.Provider.Name())
		}
		output.Auth.Identity = false
	}
	if len(output.IdentityEndpoints) > 0 && !output.Auth.Identity {
		return fmt.Errorf("apigen: %s declares the user model's routes (@userSessions or @userAdministration), which the identity runtime serves, and the auth provider %s does not authenticate with it", output.SchemaName, output.Provider.Name())
	}
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		return fmt.Errorf("failed to create output directory %s: %w", outputDir, err)
	}
	funcs, err := templateFuncs(output.Provider, output.Naming.GoAPI)
	if err != nil {
		return err
	}
	generator := codegen.NewFileGenerator(
		templatesFS,
		funcs,
		codegen.WithProfiler(prof, phasePrefixes...),
		codegen.WithSkipFormat(skipFormat),
	)
	providerGenerator := codegen.NewFileGenerator(
		output.Provider.Templates(),
		funcs,
		codegen.WithProfiler(prof, phasePrefixes...),
		codegen.WithSkipFormat(skipFormat),
	)

	staticFiles := []struct {
		template string
		filename string
	}{
		{"module.tmpl", "go.mod"},
		{"interfaces.tmpl", "interfaces.go"},
		{"routes.tmpl", "routes.go"},
		{"openapi.tmpl", "openapi.go"},
		{"index.tmpl", "index.go"},
		{"rapidoc.tmpl", "rapidoc.go"},
		{"errors.tmpl", "errors.go"},
		{"response.tmpl", "response.go"},
		{"context.tmpl", "context.go"},
		{"deps.tmpl", "deps.go"},
	}
	conditionalFiles := []codegen.ConditionalFile{
		{Condition: output.IsPublic, Template: "middleware.tmpl", Filename: "middleware.go"},
		{Condition: output.Auth.Identity, Template: "identity.tmpl", Filename: "identity.go"},
		{Condition: output.HasConstants(), Template: "constants.tmpl", Filename: "constants.go"},
		{Condition: output.HasFileUpload, Template: "fileupload.tmpl", Filename: "fileupload.go"},
		{Condition: output.Deps.Database != "", Template: "caller.tmpl", Filename: "caller.go"},
		{Condition: output.HasBehaviorEndpoints() || output.HasBehaviorWorkers(), Template: "behaviors.tmpl", Filename: "behaviors.go"},
		{Condition: output.Tables != nil, Template: "tables.tmpl", Filename: "tables.go"},
		{Condition: output.FilterCopies != nil && len(output.FilterCopies.Methods) > 0, Template: "filters.tmpl", Filename: "filters.go"},
		{Condition: output.BuildsBehaviorCaller(), Template: "behavior_caller.tmpl", Filename: "behavior_caller.go"},
		{Condition: output.Graphs != nil, Template: "graphs.tmpl", Filename: "graphs.go"},
		{Condition: len(output.RowFeatureEndpoints) > 0, Template: "rowfeatures.tmpl", Filename: "rowfeatures.go"},
		{Condition: len(output.AccessGrantEndpoints) > 0, Template: "accessgrants.tmpl", Filename: "accessgrants.go"},
		{Condition: len(output.ShareEndpoints) > 0, Template: "shares.tmpl", Filename: "shares.go"},
		{Condition: len(output.TriageEndpoints) > 0, Template: "triage.tmpl", Filename: "triage.go"},
		{Condition: len(output.ErasureEndpoints) > 0, Template: "erasure.tmpl", Filename: "erasure.go"},
		{Condition: len(output.ModerationEndpoints) > 0, Template: "moderation.tmpl", Filename: "moderation.go"},
		{Condition: len(output.WebhookEndpoints) > 0, Template: "webhook_endpoints.tmpl", Filename: "webhook_endpoints.go"},
		{Condition: output.HasImporters(), Template: "importers.tmpl", Filename: "importers.go"},
		{Condition: output.Deps.Providers != nil, Template: "providers.tmpl", Filename: "providers.go"},
		{Condition: output.HasWiring(), Template: "wiring.tmpl", Filename: "wiring.go"},
		{Condition: output.HasMCP(), Template: "mcp.tmpl", Filename: MCPFile},
		{Condition: output.HasApps(), Template: "apps.tmpl", Filename: AppsFile},
		{Condition: output.HasSubscribableEndpoints(), Template: "subscribable.tmpl", Filename: "subscribable.go"},
	}
	// A provider file with the name of a core file replaces it when its
	// condition holds, and leaves the core's file alone when it does not
	// (AuthProvider.Files).
	coreNames := make(map[string]bool, len(staticFiles)+len(conditionalFiles))
	for _, file := range staticFiles {
		coreNames[file.filename] = true
	}
	for _, file := range conditionalFiles {
		coreNames[file.Filename] = true
	}
	providerFiles, replaced := providerFilesOver(output.Provider.Files(output), coreNames)
	staticTasks := make([]func() error, 0, len(staticFiles))
	for _, file := range staticFiles {
		file := file
		if replaced[file.filename] {
			continue
		}
		staticTasks = append(staticTasks, func() error {
			if err := generateFile(generator, templatesFS, file.template, filepath.Join(outputDir, file.filename), output, funcs); err != nil {
				return fmt.Errorf("failed to write %s: %w", file.filename, err)
			}
			return nil
		})
	}
	if err := codegen.RunParallel(staticTasks); err != nil {
		return err
	}

	if output.OpenAPISpecRaw != "" {
		if err := os.WriteFile(filepath.Join(outputDir, "openapi.json"), []byte(output.OpenAPISpecRaw), 0o644); err != nil {
			return fmt.Errorf("failed to write openapi.json: %w", err)
		}
	}
	if output.PermissionCatalogJSON != "" {
		if err := os.WriteFile(filepath.Join(outputDir, permcatalog.FileName), []byte(output.PermissionCatalogJSON), 0o644); err != nil {
			return fmt.Errorf("failed to write %s: %w", permcatalog.FileName, err)
		}
	}

	coreFiles := conditionalFiles[:0]
	for _, file := range conditionalFiles {
		if !replaced[file.Filename] {
			coreFiles = append(coreFiles, file)
		}
	}
	if err := codegen.WriteConditionalFilesParallel(coreFiles, outputDir, func(templateName, outputPath string) error {
		return generateFile(generator, templatesFS, templateName, outputPath, output, funcs)
	}); err != nil {
		return err
	}
	if err := codegen.WriteConditionalFilesParallel(providerFiles, outputDir, func(templateName, outputPath string) error {
		return generateFile(providerGenerator, output.Provider.Templates(), templateName, outputPath, output, funcs)
	}); err != nil {
		return err
	}

	if output.EnvConfig != nil {
		if err := envgen.WriteConfig(output.EnvConfig, outputDir); err != nil {
			return fmt.Errorf("failed to write env config: %w", err)
		}
	}

	return nil
}

// providerFilesOver returns the provider files to write over the core
// files named in coreNames, and the core files they replace. A provider
// file whose condition holds and whose name is a core file's replaces that
// file: the core does not write it. One whose condition does not hold is
// dropped when the name is a core file's, so the stale-file removal of a
// conditional file does not delete the core's copy.
func providerFilesOver(files []codegen.ConditionalFile, coreNames map[string]bool) ([]codegen.ConditionalFile, map[string]bool) {
	kept := make([]codegen.ConditionalFile, 0, len(files))
	replaced := make(map[string]bool, len(files))
	for _, file := range files {
		switch {
		case file.Condition:
			replaced[file.Filename] = true
		case coreNames[file.Filename]:
			continue
		}
		kept = append(kept, file)
	}
	return kept, replaced
}

// WriteScaffolds writes route-impl scaffold files into scaffoldsDir, skipping
// files that already exist so service-owned implementations are preserved.
func WriteScaffolds(output *APIOutput, scaffoldsDir string) (*codegen.ScaffoldResult, error) {
	return WriteScaffoldsWithProfile(output, scaffoldsDir, nil, false)
}

// WriteScaffoldsWithProfile writes route-impl scaffold files with shared codegen profiling.
func WriteScaffoldsWithProfile(output *APIOutput, scaffoldsDir string, prof *profile.Profiler, skipFormat bool, phasePrefixes ...string) (*codegen.ScaffoldResult, error) {
	// No scaffold for a user model operation, which the identity runtime
	// serves (D50).
	output, err := ImplementedOutput(output)
	if err != nil {
		return nil, err
	}
	funcs, err := templateFuncs(output.Provider, output.Naming.GoAPI)
	if err != nil {
		return nil, err
	}
	generator := codegen.NewFileGenerator(
		templatesFS,
		funcs,
		codegen.WithProfiler(prof, phasePrefixes...),
		codegen.WithSkipFormat(skipFormat),
	)
	return codegen.WriteScaffolds(codegen.ScaffoldConfig[EndpointInfo]{
		ScaffoldsDir: scaffoldsDir,
		ReadmeData:   output,
		Namespaces:   output.Namespaces,
		Endpoints:    output.Endpoints,
		EndpointNamespace: func(ep EndpointInfo) string {
			return ep.Namespace
		},
		NamespaceData: func(namespace string) any {
			return NamespaceOutput{
				SchemaName:  output.SchemaName,
				ModulePath:  output.ModulePath,
				TypesModule: output.TypesModule,
				ORMModule:   output.ORMModule,
				IsPublic:    output.IsPublic,
				Namespace:   namespace,
				Naming:      output.Naming,
			}
		},
		EndpointData: func(namespace string, ep EndpointInfo) any {
			return EndpointOutput{
				SchemaName:  output.SchemaName,
				ModulePath:  output.ModulePath,
				TypesModule: output.TypesModule,
				ORMModule:   output.ORMModule,
				IsPublic:    output.IsPublic,
				Endpoint:    ep,
				Naming:      output.Naming,
			}
		},
		EndpointFileName: func(ep EndpointInfo) string {
			return codegen.ToSnakeCase(ep.ShortImplName) + ".go"
		},
		ImplFileName: "implementation.go",
		GenerateFile: func(templateName, outputPath string, data any) error {
			return generateFile(generator, templatesFS, templateName, outputPath, data, funcs)
		},
	})
}

// SetReplacePaths sets the go.mod replace directive paths for the runtime
// modules relative to the output directory where the generated module will
// live. An unset path emits no directive.
func SetReplacePaths(output *APIOutput, paths naming.LocalPaths, outputDir string) error {
	var err error
	if output.ScalarLibReplacePath, err = naming.RelPath(outputDir, paths.ScalarGo); err != nil {
		return fmt.Errorf("scalar library replace path: %w", err)
	}
	if output.SchemaIRReplacePath, err = naming.RelPath(outputDir, paths.SchemaIR); err != nil {
		return fmt.Errorf("schema-ir replace path: %w", err)
	}
	if output.SchemaRuntimeReplacePath, err = naming.RelPath(outputDir, paths.SchemaRuntimeGo); err != nil {
		return fmt.Errorf("schema runtime replace path: %w", err)
	}
	if output.HTTPRuntimeReplacePath, err = naming.RelPath(outputDir, paths.HTTPRuntimeGo); err != nil {
		return fmt.Errorf("http runtime replace path: %w", err)
	}
	if output.PtrReplacePath, err = naming.RelPath(outputDir, paths.Ptr); err != nil {
		return fmt.Errorf("ptr replace path: %w", err)
	}
	if (output.IsPublic && output.UpstreamVersionGraph) || output.Deps.VersionGraph || output.HasGraphEndpoints() {
		if output.VersionGraphReplacePath, err = naming.RelPath(outputDir, paths.VersionGraphGo); err != nil {
			return fmt.Errorf("version-graph binding replace path: %w", err)
		}
	}
	if output.Deps.Rules {
		if output.RulesReplacePath, err = naming.RelPath(outputDir, paths.RulesGo); err != nil {
			return fmt.Errorf("rules module replace path: %w", err)
		}
	}
	return nil
}

// SetReleasePins keeps the pins (naming.Naming.ReleasePins) of the runtime
// modules the API module reaches: the HTTP runtime, the schema runtime it
// builds on, the schema IR, the scalar library and, when the API reads a
// version graph, the version-graph binding, and, when its database's
// tables' fields are behaviors, the rules module (D103). go.mod requires those it
// requires at their pins and replaces every version of each pinned module
// with its pin.
func SetReleasePins(output *APIOutput, pins naming.Pins) {
	n := output.Naming
	modules := []string{n.HTTPRuntimeGoModule, n.SchemaRuntimeGoModule, n.SchemaIRGoModule, n.ScalarGoModule}
	if (output.IsPublic && output.UpstreamVersionGraph) || output.Deps.VersionGraph || output.HasGraphEndpoints() {
		modules = append(modules, n.VersionGraphGoModule)
	}
	if output.Deps.Rules {
		modules = append(modules, n.RulesGoModule)
	}
	output.Pins = pins.Of(modules...)
}

// generateFile generates a file from an embedded template, running .go
// outputs through gofmt.
func generateFile(generator *codegen.FileGenerator, fs embed.FS, templateName, outputPath string, data any, funcs template.FuncMap) error {
	return generator.GenerateFile(
		codegen.NewGoFileConfig(fs, templateName, outputPath, data, funcs),
	)
}

// templateFuncs returns apigen-specific template functions merged on top of
// the shared base set by codegen.GenerateFile, plus the provider's own and
// authSnippet, which renders the provider's hook-point snippets. router is
// the naming file's [go_api] table, which pathParamError, validatorName and
// the input reading functions read.
func templateFuncs(provider AuthProvider, router naming.GoAPIConfig) (template.FuncMap, error) {
	funcs := template.FuncMap{
		"pathParamError":          router.PathParamErrorOf,
		"validatorName":           router.ValidatorNameOf,
		"goDefaultLiteral":        goDefaultLiteral,
		"commentText":             commentText,
		"goQuote":                 goQuote,
		"renamesValidators":       func() bool { return len(router.ValidatorNames) > 0 },
		"readInputOptions":        func(endpoint EndpointInfo) string { return readInputOptions(router, endpoint) },
		"readInputNote":           func(endpoint EndpointInfo) string { return readInputNote(router, endpoint) },
		"decodeRefusalOptions":    func(endpoint EndpointInfo) string { return decodeRefusalOptions(router, endpoint) },
		"appErrorContext":         router.AppErrorContextArg,
		"deref":                   func(p *int) int { return *p },
		"bodyArgsAsStruct":        func(endpoint EndpointInfo) bool { return bodyArgsAsStruct(router, endpoint) },
		"routesCheckMembers":      func(output *APIOutput) bool { return routesCheckMembers(router, output) },
		"queryListEmptyItem":      func(arg Param) string { return queryListEmptyItem(router, arg) },
		"base":                    filepath.Base,
		"toGoName":                codegen.ToPascalCase,
		"toKebabCase":             codegen.ToKebabCase,
		"toPackageName":           toPackageName,
		"contains":                strings.Contains,
		"trimPrefix":              strings.TrimPrefix,
		"splitLines":              splitLines,
		"commentLines":            commentLines,
		"isPlainImage":            isPlainImage,
		"isImageWithTransparency": isImageWithTransparency,
		"route":                   newRouteData,
		"behaviorArticle":         behaviorArticle,
	}
	for name, fn := range provider.Funcs() {
		funcs[name] = fn
	}
	snippet, err := authSnippetFunc(provider, funcs)
	if err != nil {
		return nil, err
	}
	funcs["authSnippet"] = snippet
	funcs["webhookInputShapes"] = func(output *APIOutput) ([]WebhookInputShape, error) {
		return webhookInputShapes(output, snippet)
	}
	return funcs, nil
}

// routeData is what routes.tmpl renders a mounted route's middlewares from:
// the endpoint, and the API whose Config and setup the chain reads.
type routeData struct {
	EndpointInfo
	// Output is the API the endpoint belongs to.
	Output *APIOutput
}

// newRouteData is the template function route.
func newRouteData(output *APIOutput, endpoint EndpointInfo) routeData {
	return routeData{EndpointInfo: endpoint, Output: output}
}

// AuthSnippetFunc returns the authSnippet template function for provider:
// what the core templates call at their hook points, with the core and
// provider template functions in scope. Provider tests render single
// snippets through it.
func AuthSnippetFunc(provider AuthProvider) (func(name string, data any) (string, error), error) {
	funcs, err := templateFuncs(provider, naming.GoAPIConfig{})
	if err != nil {
		return nil, err
	}
	return funcs["authSnippet"].(func(name string, data any) (string, error)), nil
}

func authSnippetFunc(provider AuthProvider, funcs template.FuncMap) (func(name string, data any) (string, error), error) {
	snippets, err := parseAuthSnippets(provider, funcs)
	if err != nil {
		return nil, err
	}
	return func(name string, data any) (string, error) {
		var buf bytes.Buffer
		if err := snippets.ExecuteTemplate(&buf, name, data); err != nil {
			return "", fmt.Errorf("auth provider %s: snippet %s: %w", provider.Name(), name, err)
		}
		return buf.String(), nil
	}, nil
}

// parseAuthSnippets parses every template under the provider's templates/
// into one set, so a {{ define }} in any file is callable, and checks that
// the set defines every hook point in AuthSnippets.
func parseAuthSnippets(provider AuthProvider, funcs template.FuncMap) (*template.Template, error) {
	set := template.New("authSnippets").Funcs(funcs)
	entries, err := fs.ReadDir(provider.Templates(), "templates")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("auth provider %s: read templates: %w", provider.Name(), err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".tmpl") {
			continue
		}
		content, err := fs.ReadFile(provider.Templates(), "templates/"+entry.Name())
		if err != nil {
			return nil, fmt.Errorf("auth provider %s: read template %s: %w", provider.Name(), entry.Name(), err)
		}
		if _, err := set.New(entry.Name()).Parse(string(content)); err != nil {
			return nil, fmt.Errorf("auth provider %s: parse template %s: %w", provider.Name(), entry.Name(), err)
		}
	}
	var missing []string
	for _, name := range AuthSnippets {
		if set.Lookup(name) == nil {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return nil, fmt.Errorf("auth provider %s: templates define no snippet for %s", provider.Name(), strings.Join(missing, ", "))
	}
	return set, nil
}

// toPackageName converts a schema or namespace name to a valid Go package
// name (e.g. "fixture-api" -> "fixtureapi").
func toPackageName(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "api"
	}
	return b.String()
}

// splitLines splits doc text into lines for comment rendering.
func splitLines(s string) []string {
	// Each line is written after a "// ": a carriage return is a line
	// break, and a NUL, which Go source cannot hold, is U+FFFD (#1223).
	s = goutil.CommentSource(s)
	return strings.Split(strings.TrimRight(s, "\n"), "\n")
}

// isPlainImage reports an image upload field that does not require
// transparency.
func isPlainImage(field FileUploadField) bool {
	return field.Category == "image" &&
		(field.ImageConstraints == nil || !field.ImageConstraints.RequireTransparency)
}

// isImageWithTransparency reports an image upload field that requires an
// alpha channel (logos, icons).
func isImageWithTransparency(field FileUploadField) bool {
	return field.Category == "image" &&
		field.ImageConstraints != nil &&
		field.ImageConstraints.RequireTransparency
}
