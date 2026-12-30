// Package standalonegen writes the standalone package of a TypeScript API
// (outputs.api.standalone, #1098), at <out>/standalone/<service>: the
// artifacts a host stores by digest and loads without the stack a server
// runs in.
//
// The build writes five files there. entry.ts re-exports the API's package,
// its database's repositories and the runtime they run on; bundle.ts
// bundles it, after the workspace's install, into bundle.mjs, one ES module
// for Node, beside the WebAssembly modules it reads and artifacts.json,
// which lists each file with its digest; openapi.json is the API's OpenAPI
// document and mcp-manifest.json its MCP tools (mcptools.Manifest), which a
// host reads without running the bundle; package.json makes the directory a
// member of the output root's workspace. An API whose database gives a
// Formulas field its source gets formulas.ts too, the formula evaluator its
// repositories settle the field with (#1314).
//
// Every file is a function of the schema alone: no time, no random
// identifier and no path of the build is written into one, and the JSON
// documents are codegen.CanonicalJSON.
package standalonegen

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/template"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/mcptools"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	ir "github.com/parable-work/superschematic/ir"
)

const (
	// Root is the directory of the output root that holds the standalone
	// packages, one per API: tsgen.StandalonePackagePattern's.
	Root = "standalone"

	// The files the build writes in a standalone package.
	EntryFile        = "entry.ts"
	BundleScriptFile = "bundle.ts"
	PackageFile      = "package.json"
	OpenAPIFile      = "openapi.json"
	ManifestFile     = mcptools.ManifestFile

	// FormulasFile makes the formula evaluator, in the package of an API
	// whose database gives a Formulas field its source (#1314).
	FormulasFile = "formulas.ts"

	// The files bundle.ts writes beside the two documents: the bundle, and
	// the list of every artifact with its digest.
	BundleFile    = "bundle.mjs"
	ArtifactsFile = "artifacts.json"

	// ArtifactsVersion is the version of artifacts.json's shape. A key
	// added keeps it; a key renamed, removed or given another meaning
	// raises it.
	ArtifactsVersion = 1

	// NodeVersion is the oldest Node the bundle runs on: tools.env's
	// NODE_VERSION.
	NodeVersion = 24

	// WasmCondition is the export condition of the entry of a package
	// that imports its WebAssembly module as a file beside it, which
	// bundle.ts resolves the scalar library, the behaviors' core and the
	// version graph's to.
	WasmCondition = "workerd"
)

//go:embed templates/*.tmpl
var templatesFS embed.FS

// Dir is the directory of service's standalone package under outputRoot.
func Dir(outputRoot, service string) string {
	return filepath.Join(outputRoot, Root, service)
}

// Input is what a standalone package is planned from.
type Input struct {
	// API is the API's TypeScript package as the api generator writes it,
	// with its Deps set, and Routes the endpoints it was generated from.
	API    *tsrestgen.APIOutput
	Routes *apigen.APIOutput
	// MCP reports whether the API's router serves its MCP endpoint
	// (outputs.api.mcp). The manifest lists the tools either way.
	MCP bool
	// Naming names the packages.
	Naming naming.Naming
	// Clock is the build's; no file of the package states its time.
	Clock codegen.Clock
}

// Namespace is one namespace of the bundle: a module of the build, exported
// under Name.
type Namespace struct {
	Name   string
	Module string
	// Doc says what the namespace is, in entry.ts's header.
	Doc string
}

// Dependency is one dependency of package.json.
type Dependency struct {
	Name string
	Spec string
}

// Formulas is what FormulasFile says of the formula evaluator (#1314).
type Formulas struct {
	// Package is the evaluator's npm package, and Runtime the HTTP
	// runtime's entry that takes a TypeScript source's types out.
	Package string
	Runtime string
	// Source is the first field of Database's tables that gives its
	// source, <Table>.<field>.
	Source   string
	Database string
	// Subject is who a generated server of the API settles as.
	Subject string
}

// Package is a standalone package, planned.
type Package struct {
	// Service is the API, and Package the npm name of its standalone
	// package.
	Service string
	Package string
	// APIPackage is the API's package, which entry.ts re-exports whole.
	APIPackage string
	// Namespaces are the namespaces entry.ts exports beside it, in order.
	Namespaces []Namespace
	// BehaviorWorkers reports whether the API's package exports behavior
	// workers.
	BehaviorWorkers bool
	// WasmPackages are the packages bundle.ts resolves to the entry that
	// imports its WebAssembly module as a file: the scalar library, the
	// behaviors' core and the version graph's, whether or not the API
	// reaches each.
	WasmPackages []string
	// Formulas is the formula evaluator FormulasFile makes, nil when the
	// API's database gives no Formulas field its source.
	Formulas *Formulas
	// Dependencies are package.json's, sorted by name.
	Dependencies []Dependency
	// BunVersion is the Bun bundle.ts builds with.
	BunVersion string

	// OpenAPI and Manifest are openapi.json and mcp-manifest.json, as
	// written.
	OpenAPI  []byte
	Manifest []byte
}

// Plan plans the standalone package of in.API. It refuses an API whose
// database lists sqlite first: the bundle opens a Postgres database.
func Plan(in Input) (*Package, error) {
	api := in.API
	if api == nil || in.Routes == nil {
		return nil, fmt.Errorf("standalonegen: no API package to bundle")
	}
	n := in.Naming.OrDefault()
	if api.DepsSQLite() {
		return nil, fmt.Errorf("standalonegen: outputs.api.standalone is set on %s, whose database %s lists sqlite first: the standalone bundle runs on Node over Postgres; list postgres first in %s's outputs.sql.dialects, or remove standalone", api.SchemaName, api.Deps.Database, api.Deps.Database)
	}
	p := &Package{
		Service:         api.SchemaName,
		Package:         n.NpmStandalonePackage(api.SchemaName),
		APIPackage:      api.PackageName,
		BehaviorWorkers: api.HasBehaviorWorkers(),
		WasmPackages:    []string{n.ScalarNpmPackage, n.RulesNpmPackage, n.VersionGraphNpmPackage},
		BunVersion:      servergen.BunVersion,
	}
	runtime := n.HTTPRuntimeNpmPackage
	deps := map[string]string{
		api.PackageName: "workspace:*",
		runtime:         "*",
		// The types' validators import the scalar library, which bundle.ts
		// resolves from this package.
		n.ScalarNpmPackage: "*",
	}
	if api.DepsORM() {
		p.Namespaces = append(p.Namespaces, Namespace{
			Name:   "orm",
			Module: api.Deps.DatabaseTypesPackage + tsgen.ORMEntry,
			Doc:    fmt.Sprintf("the repositories of %s, which createOrm opens over a pool", api.Deps.Database),
		})
		deps[api.Deps.DatabaseTypesPackage] = "workspace:*"
		if api.TableBehaviors {
			// orm.ts of a database whose fields are behaviors imports the
			// behaviors' core (D103).
			deps[n.RulesNpmPackage] = "*"
		}
		if source := api.Deps.FormulaSource; source != "" {
			// The repositories settle a formula's source with the
			// evaluator their host gives them (#1314): a server's
			// entrypoint makes one, and a host of the bundle makes one from
			// this namespace.
			p.Formulas = &Formulas{
				Package:  n.FormulasNpmPackage,
				Runtime:  runtime + "/formulas",
				Source:   source,
				Database: api.Deps.Database,
				Subject:  ir.BehaviorWorkerSubject(api.SchemaName, ir.FormulasBehavior),
			}
			deps[n.FormulasNpmPackage] = "*"
			p.Namespaces = append(p.Namespaces, Namespace{
				Name:   "formulas",
				Module: "./" + strings.TrimSuffix(FormulasFile, ".ts"),
				Doc:    fmt.Sprintf("the formula evaluator, whose openFormulaEvaluator makes the one orm.createOrm takes to compute %s's formulas that give their source", api.Deps.Database),
			})
		}
	}
	graphs := api.DepsGraphs() || api.HasGraphs()
	if graphs {
		// A graph's facade runs on the version graph's core (D138), over
		// the version-graph package's client of the database's pool.
		deps[n.VersionGraphNpmPackage] = "*"
		deps[api.Deps.DatabaseTypesPackage] = "workspace:*"
		p.Namespaces = append(p.Namespaces, Namespace{
			Name:   "graphs",
			Module: api.GraphFacadeModule(),
			Doc:    fmt.Sprintf("the facade of each version graph of %s, built over versiongraph.pgPool of a pool", api.Deps.Database),
		})
	}
	p.Namespaces = append(p.Namespaces,
		Namespace{Name: "runtime", Module: runtime, Doc: "the HTTP runtime the API runs on: its logger, its problems and its request context"},
		Namespace{Name: "hono", Module: runtime + "/hono", Doc: "the runtime's handlers for a Hono app the router is mounted in"},
	)
	if api.DepsPool() {
		p.Namespaces = append(p.Namespaces, Namespace{
			Name: "postgres", Module: runtime + "/postgres",
			Doc: "the runtime's Postgres entry, whose connectPostgres opens the pool Deps.db is",
		})
	}
	if graphs {
		p.Namespaces = append(p.Namespaces, Namespace{
			Name: "versiongraph", Module: n.VersionGraphNpmPackage + "/postgres",
			Doc: "the version graph's Postgres client, whose pgPool a graph's facade is built over",
		})
	}
	p.Namespaces = append(p.Namespaces, Namespace{
		Name: "worker", Module: runtime + "/worker",
		Doc: "the loop that runs a worker's queues, a behavior worker's among them",
	})
	for _, name := range slices.Sorted(maps.Keys(deps)) {
		p.Dependencies = append(p.Dependencies, Dependency{Name: name, Spec: deps[name]})
	}

	openAPI, err := codegen.CanonicalJSON([]byte(api.OpenAPISpecRaw))
	if err != nil {
		return nil, fmt.Errorf("standalonegen: the OpenAPI document of %s: %w", api.SchemaName, err)
	}
	p.OpenAPI = openAPI
	endpoint, err := tsrestgen.MCPEndpointOf(api, in.Routes, in.Clock)
	if err != nil {
		return nil, err
	}
	manifest, err := endpoint.Manifest(api.SchemaName, in.MCP, api.OpenAPISpecRaw)
	if err != nil {
		return nil, fmt.Errorf("standalonegen: %w", err)
	}
	if p.Manifest, err = manifest.JSON(); err != nil {
		return nil, fmt.Errorf("standalonegen: the MCP manifest of %s: %w", api.SchemaName, err)
	}
	return p, nil
}

// The constants the templates read.
func (p *Package) EntryFile() string        { return EntryFile }
func (p *Package) BundleScriptFile() string { return BundleScriptFile }
func (p *Package) BundleFile() string       { return BundleFile }
func (p *Package) OpenAPIFile() string      { return OpenAPIFile }
func (p *Package) ManifestFile() string     { return ManifestFile }
func (p *Package) ArtifactsFile() string    { return ArtifactsFile }
func (p *Package) ArtifactsVersion() int    { return ArtifactsVersion }
func (p *Package) NodeVersion() int         { return NodeVersion }
func (p *Package) NodeRange() string        { return ">=" + strconv.Itoa(NodeVersion) }
func (p *Package) WasmCondition() string    { return WasmCondition }
func (p *Package) Root() string             { return Root }
func (p *Package) FormulasFile() string     { return FormulasFile }

// Files returns the package's files as written, by name.
func (p *Package) Files() (map[string][]byte, error) {
	tmpl, err := template.New("standalonegen").Funcs(template.FuncMap{
		"tsQuote": tsutil.Quote,
		// package.json is JSON, whose strings Go's %q does not always
		// write: it has \a, \x7f and \U0001xxxx escapes JSON has not.
		"jsonQuote": tsutil.QuoteDouble,
	}).ParseFS(templatesFS, "templates/*.tmpl")
	if err != nil {
		return nil, fmt.Errorf("standalonegen: parse templates: %w", err)
	}
	files := map[string][]byte{OpenAPIFile: p.OpenAPI, ManifestFile: p.Manifest}
	names := []string{EntryFile, BundleScriptFile, PackageFile}
	if p.Formulas != nil {
		names = append(names, FormulasFile)
	}
	for _, name := range names {
		var buf bytes.Buffer
		if err := tmpl.ExecuteTemplate(&buf, name+".tmpl", p); err != nil {
			return nil, fmt.Errorf("standalonegen: render %s for %s: %w", name, p.Service, err)
		}
		files[name] = buf.Bytes()
	}
	return files, nil
}

// Write writes the package's files into dir.
func (p *Package) Write(dir string) error {
	files, err := p.Files()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("standalonegen: create %s: %w", dir, err)
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if err := os.WriteFile(filepath.Join(dir, name), files[name], 0o644); err != nil {
			return fmt.Errorf("standalonegen: write %s: %w", name, err)
		}
	}
	if _, ok := files[FormulasFile]; !ok {
		// One an earlier build wrote, when a formula gave its source.
		if err := os.Remove(filepath.Join(dir, FormulasFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("standalonegen: remove %s: %w", FormulasFile, err)
		}
	}
	return nil
}
