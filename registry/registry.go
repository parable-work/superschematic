// Package registry is the extension seam of superschematic: the kinds, decorators,
// documents, generators and build-all hooks a superschematic binary knows about are
// registered here rather than enumerated in switches. Core registers today's
// behaviour; a downstream Extension, in this module or another, adds its own
// without editing engine code.
//
// The package sits below both the loader and internal/generator so each can
// consult it: it imports schema-ir, schemaconfig, codegen, apigen, naming
// and profile, none of which import the loader root, the generator root,
// tsreader, schemafile or buildplan. It must never import any of those five;
// they import it (design: docs/extension-model.md sections 3.1 and 10). The
// entry points that run the core generators, Assemble, RegisterCore and Run,
// are in the generator package for that reason.
package registry

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"

	validator "github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/jsonschemas"
	ir "github.com/parable-work/superschematic/ir"
)

// Extension is the one interface a downstream project implements. Name is
// the registry key for everything the extension owns; Register adds its
// specs to r.
type Extension interface {
	Name() string
	Register(r *Registry) error
}

// Registry is built once per CLI process (or per test) and threaded through
// Options.Registry. It is not a package-level global. Generators keep
// registration order; kinds and documents are reported sorted.
type Registry struct {
	naming naming.Naming

	kinds          map[string]KindSpec
	decorators     map[decoratorKey]DecoratorSpec
	documents      map[string]DocumentSpec
	generators     map[string]GeneratorSpec
	generatorOrder []string
	hooks          []BuildAllHook
	authProviders  map[string]AuthProvider
	checks         []CheckSpec
	openAPIHooks   []OpenAPIHook
	toolHooks      []ToolHook
	// packageDirs are the output directories of extension generators that
	// hold one package per service, for the dependency graph.
	packageDirs []PackageDir
	// rateLimitKeys are the principal @rateLimit keys extensions name
	// (D131), in registration order.
	rateLimitKeys []RateLimitKey
	// inputDecodeAnswers are the extensions' answers to a body an input
	// type's decoder refuses, by input type name.
	inputDecodeAnswers map[string]apigen.InputDecodeAnswer
	// runtimeFeatures are the features that need a runtime provider
	// (D159), in registration order.
	runtimeFeatures []RuntimeFeature
	// toolInvocation is the policy RegisterToolInvocationPolicy installed;
	// nil means ToolInvocationPolicy returns the core's.
	toolInvocation *ToolInvocationPolicy
	// behaviors holds every RegisterBehavior declaration by name.
	behaviors map[string]Behavior
	// bundles holds the core's bundle declarations by name (D103, step 5).
	bundles map[string]Bundle
	// stack holds the stack model's platforms, connectors, targets, DNS
	// platforms and provisioners (stack.go).
	stack stackSpecs
	// tasks holds the Tasks kind's input resolvers and task sections
	// (tasks.go, D203).
	tasks taskSpecs

	// authoring is Naming.AuthoringPackages plus every registered
	// decorator's Packages: the set IsAuthoringPackage answers from.
	authoring map[string]bool
	// extensions is every extension name seen in Use or on a spec, for the
	// closed `extensions` object of the data-form JSON Schema.
	extensions map[string]bool
	// namingReads are the naming file's keys each extension says its code
	// reads (NamingReader), by extension name; an extension absent here
	// may read any key (naming_reads.go).
	namingReads map[string][]string

	// scalars is the catalog RegisterScalars installed; nil means Scalars
	// falls back to CoreScalars (scalars.go).
	scalars      ScalarCatalog
	scalarsOwner string

	// typeWrappers holds the core's type wrapper names (type_wrappers.go).
	typeWrappers map[string]bool
	// profile is the capability profile RegisterCapabilityProfile
	// installed; nil means the core is not narrowed
	// (capability_profile.go).
	profile *CapabilityProfile

	// registering is the name of the extension whose Register Use is
	// running, so RegisterBehavior can hold a behavior's name to it.
	registering string

	failed    error
	finalized bool
}

type decoratorKey struct {
	name   string
	target DecoratorTarget
}

// New returns a registry with the core kinds, core decorators and core
// behaviors registered: everything the loader consults. It never errors. Core
// generators and the build-all hook are added by generator.RegisterCore,
// whose closures live in that package; generator.CoreRegistry runs the whole
// sequence for callers that want the core in one call.
func New(n naming.Naming) *Registry {
	r := &Registry{
		naming:        n.OrDefault(),
		kinds:         map[string]KindSpec{},
		decorators:    map[decoratorKey]DecoratorSpec{},
		documents:     map[string]DocumentSpec{},
		generators:    map[string]GeneratorSpec{},
		authProviders: map[string]AuthProvider{},
		behaviors:     map[string]Behavior{},
		bundles:       map[string]Bundle{},
		stack:         newStackSpecs(),
		tasks:         newTaskSpecs(),
		authoring:     map[string]bool{},
		extensions:    map[string]bool{},
		namingReads:   map[string][]string{},
		typeWrappers:  map[string]bool{},
	}
	for _, name := range coreTypeWrappers {
		r.typeWrappers[name] = true
	}
	for _, pkg := range r.naming.AuthoringPackages {
		r.authoring[pkg] = true
	}
	for specifier := range r.naming.PackageAliases {
		r.authoring[specifier] = true
	}
	for _, spec := range coreKinds(r) {
		if err := r.RegisterKind(spec); err != nil {
			panic("registry: core kinds: " + err.Error())
		}
	}
	for _, spec := range coreDecorators(r) {
		if err := r.RegisterDecorator(spec); err != nil {
			panic("registry: core decorators: " + err.Error())
		}
	}
	// The core declares its behaviors (core_behaviors.go), which the
	// behaviors' core runs (D103), so a binary with no extension linked
	// accepts a schema that composes them.
	for _, spec := range coreBehaviorSpecs() {
		if err := r.RegisterBehavior(spec); err != nil {
			panic("registry: core behaviors: " + err.Error())
		}
	}
	// The core's bundles (bundles.go, D103's step 5), whose parts are the
	// core's behaviors above.
	for _, data := range coreBundleDeclarations() {
		if err := r.registerBundle(data); err != nil {
			panic("registry: core bundles: " + err.Error())
		}
	}
	// The core session provider is the only one the core registers; every
	// other provider arrives through an extension. Finalize rejects a Naming whose
	// AuthProvider names one that never arrived. See
	// docs/extension-model.md section 8.
	if err := r.RegisterAuthProvider(sessionauth.Provider{}); err != nil {
		panic("registry: core auth provider: " + err.Error())
	}
	// The core's runtime features (D159): notifications need a channel
	// adapter (D153).
	if err := r.RegisterRuntimeFeature(notificationsFeature()); err != nil {
		panic("registry: core runtime features: " + err.Error())
	}
	// Email confirmation sends its code through a channel adapter (#815).
	if err := r.RegisterRuntimeFeature(emailConfirmationFeature()); err != nil {
		panic("registry: core runtime features: " + err.Error())
	}
	// Agent runs need a sandbox provider and a model provider (D158),
	// search over attachments' text needs a file processor (D154, #702),
	// and @attachments media sanitization / derivatives need one too (#933).
	for _, feature := range append(agentFeatures(), filesFeature(), mediaProcessingFeature()) {
		if err := r.RegisterRuntimeFeature(feature); err != nil {
			panic("registry: core runtime features: " + err.Error())
		}
	}
	return r
}

// Use calls ext.Register for each extension in order and returns the first
// error. Registration is fail-closed: after a failed Use, Finalize returns
// that error and the registry must not be used. An extension name may not
// contain a dot: an extension's behaviors are named <extension>.<Name>, so
// the dot separates the two.
func (r *Registry) Use(exts ...Extension) error {
	for _, ext := range exts {
		name := ext.Name()
		if name == "" {
			r.failed = fmt.Errorf("registry: extension has no name")
			return r.failed
		}
		if strings.Contains(name, ".") {
			r.failed = fmt.Errorf("registry: extension name %q contains a dot, which separates an extension's name from the names of its behaviors", name)
			return r.failed
		}
		r.extensions[name] = true
		r.noteNamingReads(ext)
		r.registering = name
		err := ext.Register(r)
		r.registering = ""
		if err != nil {
			r.failed = fmt.Errorf("registry: extension %s: %w", name, err)
			return r.failed
		}
	}
	return nil
}

func (r *Registry) noteExtension(name string) {
	if name != "" {
		r.extensions[name] = true
	}
}

// Finalize checks cross-references once everything is registered: every
// KindSpec.Pipeline entry names a registered generator that accepts the kind,
// every Kinds list of a generator, decorator, document or check names
// registered kinds, every OutputKey is unique, Naming.AuthProvider names
// a registered auth provider, and every behavior's requires and conflicts
// name registered behaviors and its operations' invocation policies are
// values of the policy in force, and the stack specs name registered
// platforms, DNS platforms and provisioners of the right kinds
// (checkStackReferences), and a capability profile names registered
// constructs alone (checkCapabilityProfile). A second capability profile
// fails here too. Registration after Finalize is an error.
func (r *Registry) Finalize() error {
	if r.failed != nil {
		return r.failed
	}
	if _, ok := r.authProviders[r.naming.AuthProvider]; !ok {
		return fmt.Errorf("registry: auth_provider %q names no registered auth provider (registered: %v)", r.naming.AuthProvider, r.AuthProviders())
	}
	for _, kindName := range r.Kinds() {
		for _, genName := range r.kinds[kindName].Pipeline {
			gen, ok := r.generators[genName]
			if !ok {
				return fmt.Errorf("registry: kind %s pipeline names unregistered generator %q", kindName, genName)
			}
			if len(gen.Kinds) > 0 && !slices.Contains(gen.Kinds, kindName) {
				return fmt.Errorf("registry: kind %s pipeline includes generator %q, which is restricted to kinds %v", kindName, genName, gen.Kinds)
			}
		}
	}
	if err := r.checkKindLists(); err != nil {
		return err
	}
	owners := map[string]string{}
	for _, name := range r.generatorOrder {
		key := r.generators[name].OutputKey
		if key == "" {
			continue
		}
		if prev, dup := owners[key]; dup {
			return fmt.Errorf("registry: generators %s and %s both claim output key %q", prev, name, key)
		}
		owners[key] = name
	}
	if err := r.checkBehaviorReferences(); err != nil {
		return err
	}
	if err := r.checkBehaviorFieldTypes(); err != nil {
		return err
	}
	if err := r.checkStackReferences(); err != nil {
		return err
	}
	if err := r.checkCapabilityProfile(); err != nil {
		return err
	}
	r.finalized = true
	return nil
}

// checkKindLists rejects a spec whose Kinds names a kind no one registered.
// Such a spec would be inert for that name instead of failing assembly, and
// a misspelt kind would switch a decorator or check off without a word.
func (r *Registry) checkKindLists() error {
	unknown := func(what string, kinds []string) error {
		for _, kind := range kinds {
			if _, ok := r.kinds[kind]; !ok {
				return fmt.Errorf("registry: %s lists kind %q, which is not registered (registered kinds: %v)", what, kind, r.Kinds())
			}
		}
		return nil
	}
	for _, name := range r.generatorOrder {
		if err := unknown(fmt.Sprintf("generator %q", name), r.generators[name].Kinds); err != nil {
			return err
		}
	}
	for _, spec := range r.Decorators() {
		if err := unknown("decorator @"+spec.Name, spec.Kinds); err != nil {
			return err
		}
	}
	for _, spec := range r.Documents() {
		if err := unknown(fmt.Sprintf("document %q", spec.Name), spec.Kinds); err != nil {
			return err
		}
	}
	for _, spec := range r.checks {
		if err := unknown(fmt.Sprintf("check %q", spec.Name), spec.Kinds); err != nil {
			return err
		}
	}
	return nil
}

func (r *Registry) registrable(what string) error {
	if r.finalized {
		return fmt.Errorf("registry: cannot register %s after Finalize", what)
	}
	return nil
}

// RegisterKind adds a schema kind. Duplicate names are an error.
func (r *Registry) RegisterKind(spec KindSpec) error {
	if err := r.registrable("kind " + spec.Name); err != nil {
		return err
	}
	if spec.Name == "" {
		return fmt.Errorf("registry: kind spec has no name")
	}
	if _, dup := r.kinds[spec.Name]; dup {
		return fmt.Errorf("registry: kind %q is already registered", spec.Name)
	}
	r.kinds[spec.Name] = spec
	r.noteExtension(spec.Extension)
	return nil
}

// RegisterDecorator adds a decorator keyed by (Name, Target). Its Packages
// join the authoring set and its Args schema, when set, is compiled here so
// a malformed schema fails at registration rather than on first use.
func (r *Registry) RegisterDecorator(spec DecoratorSpec) error {
	if err := r.registrable("decorator " + spec.Name); err != nil {
		return err
	}
	if spec.Name == "" || spec.Target == 0 {
		return fmt.Errorf("registry: decorator spec needs a name and a target")
	}
	if len(spec.Packages) == 0 {
		return fmt.Errorf("registry: decorator @%s names no authoring package", spec.Name)
	}
	if spec.Apply == nil && spec.Extension != "" {
		return fmt.Errorf("registry: decorator @%s has no Apply function", spec.Name)
	}
	key := decoratorKey{name: spec.Name, target: spec.Target}
	if _, dup := r.decorators[key]; dup {
		return fmt.Errorf("registry: decorator @%s is already registered for that target", spec.Name)
	}
	if len(spec.Args) > 0 {
		compiled, err := compileArgs(spec)
		if err != nil {
			return err
		}
		spec.compiledArgs = compiled
	}
	r.decorators[key] = spec
	for _, pkg := range spec.Packages {
		r.authoring[pkg] = true
	}
	r.noteExtension(spec.Extension)
	return nil
}

func compileArgs(spec DecoratorSpec) (*validator.Schema, error) {
	compiled, err := compileSchema(spec.Args, fmt.Sprintf("superschematic://decorators/%s/%d.json", spec.Name, spec.Target))
	if err != nil {
		return nil, fmt.Errorf("registry: decorator @%s Args: %w", spec.Name, err)
	}
	return compiled, nil
}

// compiledSchemas holds what compileSchema returned for each document it
// has compiled, by the document's url and bytes. A compile reads nothing
// else, and each one loads and checks the draft's meta-schema again, which
// is most of its cost: a registry compiles some hundred documents, the
// core behaviors' among them, and a process that builds a registry a load
// (the tests do, thousands of times) spent most of its time compiling the
// same documents. A compiled schema is never written to, so every registry
// in the process can hold the one copy.
var compiledSchemas sync.Map // compiledSchemaKey -> compiledSchemaResult

type compiledSchemaKey struct{ url, schema string }

type compiledSchemaResult struct {
	schema *validator.Schema
	err    error
}

// compileSchema compiles one JSON Schema document registered under url.
func compileSchema(schema []byte, url string) (*validator.Schema, error) {
	key := compiledSchemaKey{url: url, schema: string(schema)}
	if cached, ok := compiledSchemas.Load(key); ok {
		result := cached.(compiledSchemaResult)
		return result.schema, result.err
	}
	compiled, err := jsonschemas.Compile(url, schema)
	compiledSchemas.Store(key, compiledSchemaResult{schema: compiled, err: err})
	return compiled, err
}

// RegisterDocument adds a sidecar document. Duplicate names are an error.
func (r *Registry) RegisterDocument(spec DocumentSpec) error {
	if err := r.registrable("document " + spec.Name); err != nil {
		return err
	}
	if spec.Name == "" {
		return fmt.Errorf("registry: document spec has no name")
	}
	if _, dup := r.documents[spec.Name]; dup {
		return fmt.Errorf("registry: document %q is already registered", spec.Name)
	}
	r.documents[spec.Name] = spec
	r.noteExtension(spec.Extension)
	return nil
}

// RegisterGenerator adds a generator. Duplicate names are an error; output
// key collisions are reported by Finalize, once every generator is known.
func (r *Registry) RegisterGenerator(spec GeneratorSpec) error {
	if err := r.registrable("generator " + spec.Name); err != nil {
		return err
	}
	if spec.Name == "" {
		return fmt.Errorf("registry: generator spec has no name")
	}
	if spec.Generate == nil {
		return fmt.Errorf("registry: generator %q has no Generate function", spec.Name)
	}
	if _, dup := r.generators[spec.Name]; dup {
		return fmt.Errorf("registry: generator %q is already registered", spec.Name)
	}
	if len(spec.OutputSchema) > 0 {
		if spec.OutputKey == "" {
			return fmt.Errorf("registry: generator %q has an OutputSchema but no OutputKey", spec.Name)
		}
		compiled, err := compileSchema(spec.OutputSchema, "superschematic://outputs/"+spec.OutputKey+".json")
		if err != nil {
			return fmt.Errorf("registry: generator %q OutputSchema: %w", spec.Name, err)
		}
		spec.compiledOutput = compiled
	}
	r.generators[spec.Name] = spec
	r.generatorOrder = append(r.generatorOrder, spec.Name)
	r.noteExtension(spec.Extension)
	return nil
}

// RegisterAuthProvider adds an auth provider for the api generator to render
// with. Duplicate names are an error.
func (r *Registry) RegisterAuthProvider(p AuthProvider) error {
	if p == nil {
		return fmt.Errorf("registry: auth provider is nil")
	}
	if err := r.registrable("auth provider " + p.Name()); err != nil {
		return err
	}
	if p.Name() == "" {
		return fmt.Errorf("registry: auth provider has no name")
	}
	if _, dup := r.authProviders[p.Name()]; dup {
		return fmt.Errorf("registry: auth provider %q is already registered", p.Name())
	}
	r.authProviders[p.Name()] = p
	return nil
}

// AuthProvider returns the registered provider named name.
func (r *Registry) AuthProvider(name string) (AuthProvider, bool) {
	p, ok := r.authProviders[name]
	return p, ok
}

// AuthProviders returns the registered provider names, sorted.
func (r *Registry) AuthProviders() []string {
	names := make([]string, 0, len(r.authProviders))
	for name := range r.authProviders {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// SelectedAuthProvider returns the provider Naming.AuthProvider names: the
// one the api generator renders with. Finalize has checked it exists.
func (r *Registry) SelectedAuthProvider() (AuthProvider, error) {
	p, ok := r.authProviders[r.naming.AuthProvider]
	if !ok {
		return nil, fmt.Errorf("registry: auth_provider %q names no registered auth provider (registered: %v)", r.naming.AuthProvider, r.AuthProviders())
	}
	return p, nil
}

// ExternalUsers reports whether the selected auth provider signs the
// project's users in as rows of the core User table (#1323,
// ExternalUserProvider), which the loader reads: a DB schema with a User
// table then has UserExternalIdentity beside it. False for a nil registry
// and for a provider the registry does not hold, which Finalize refuses.
func (r *Registry) ExternalUsers() bool {
	if r == nil {
		return false
	}
	p, err := r.SelectedAuthProvider()
	return err == nil && apigen.ExternalUsers(p)
}

// DirectoryUsers reports whether the selected auth provider's issuer keeps
// the project's users from its directory (#1323, DirectoryUserProvider),
// which the loader reads as it reads ExternalUsers.
func (r *Registry) DirectoryUsers() bool {
	if r == nil {
		return false
	}
	p, err := r.SelectedAuthProvider()
	return err == nil && apigen.DirectoryUsers(p)
}

// RegisterBuildAllHook adds a hook `superschematic build-all` runs once every
// service's output is in place, whether built, restored from the cache or
// up to date. Hooks run in registration order. Like every other
// Register*, it refuses registrations after Finalize: a hook added later
// would run in some builds and not others depending on when the registering
// code ran, and Finalize is the point after which the registry's contents
// are fixed. Hooks need a Name so build-all can attribute their errors and
// a Run so the registration does something.
func (r *Registry) RegisterBuildAllHook(h BuildAllHook) error {
	if err := r.registrable("build-all hook " + h.Name); err != nil {
		return err
	}
	if h.Name == "" {
		return fmt.Errorf("registry: build-all hook has no name")
	}
	if h.Run == nil {
		return fmt.Errorf("registry: build-all hook %q has no Run function", h.Name)
	}
	for _, existing := range r.hooks {
		if existing.Name == h.Name {
			return fmt.Errorf("registry: build-all hook %q is already registered", h.Name)
		}
	}
	r.hooks = append(r.hooks, h)
	r.noteExtension(h.Extension)
	return nil
}

// RegisterCheck adds a verification rule that runs on every loaded schema
// of the kinds it lists (all kinds when it lists none), after the core
// checks and the kind's own Verify. It needs a Name, unique among checks,
// and a Verify.
func (r *Registry) RegisterCheck(spec CheckSpec) error {
	if err := r.registrable("check " + spec.Name); err != nil {
		return err
	}
	if spec.Name == "" {
		return fmt.Errorf("registry: check has no name")
	}
	if spec.Verify == nil {
		return fmt.Errorf("registry: check %q has no Verify function", spec.Name)
	}
	for _, existing := range r.checks {
		if existing.Name == spec.Name {
			return fmt.Errorf("registry: check %q is already registered", spec.Name)
		}
	}
	r.checks = append(r.checks, spec)
	r.noteExtension(spec.Extension)
	return nil
}

// Checks returns the checks that run on a schema of kind, in registration
// order.
func (r *Registry) Checks(kind string) []CheckSpec {
	var out []CheckSpec
	for _, spec := range r.checks {
		if spec.AllowsKind(kind) {
			out = append(out, spec)
		}
	}
	return out
}

// RegisterOpenAPIHook adds a hook that edits the OpenAPI document the api
// generator builds, before it is written. Hooks run in registration order.
// It needs a Name, unique among OpenAPI hooks, and an Edit.
func (r *Registry) RegisterOpenAPIHook(h OpenAPIHook) error {
	if err := r.registrable("OpenAPI hook " + h.Name); err != nil {
		return err
	}
	if h.Name == "" {
		return fmt.Errorf("registry: OpenAPI hook has no name")
	}
	if h.Edit == nil {
		return fmt.Errorf("registry: OpenAPI hook %q has no Edit function", h.Name)
	}
	for _, existing := range r.openAPIHooks {
		if existing.Name == h.Name {
			return fmt.Errorf("registry: OpenAPI hook %q is already registered", h.Name)
		}
	}
	r.openAPIHooks = append(r.openAPIHooks, h)
	r.noteExtension(h.Extension)
	return nil
}

// OpenAPIHooks returns the registered OpenAPI hooks in registration order.
func (r *Registry) OpenAPIHooks() []OpenAPIHook {
	return append([]OpenAPIHook(nil), r.openAPIHooks...)
}

// RegisterToolHook adds a hook that edits what the SDK generators publish
// about an API's MCP tools: the vendor keys of the tool documents, each
// operation's resolved @mcp record, and keys of its own in each tool's
// entries. Hooks run in registration order. It needs a Name, unique among
// tool hooks, and an Edit, an Entry or both.
func (r *Registry) RegisterToolHook(h ToolHook) error {
	if err := r.registrable("tool hook " + h.Name); err != nil {
		return err
	}
	if h.Name == "" {
		return fmt.Errorf("registry: tool hook has no name")
	}
	if h.Edit == nil && h.Entry == nil {
		return fmt.Errorf("registry: tool hook %q has no Edit or Entry function", h.Name)
	}
	for _, existing := range r.toolHooks {
		if existing.Name == h.Name {
			return fmt.Errorf("registry: tool hook %q is already registered", h.Name)
		}
	}
	r.toolHooks = append(r.toolHooks, h)
	r.noteExtension(h.Extension)
	return nil
}

// ToolHooks returns the registered tool hooks in registration order.
func (r *Registry) ToolHooks() []ToolHook {
	return append([]ToolHook(nil), r.toolHooks...)
}

// PackageDir is an output directory, relative to the output root, under
// which an extension's generator writes one package per service, each in
// a directory named after the service: "memstore/go" holds
// memstore/go/<service>/go.mod. build-all's dependency graph (dist/.deps.json)
// reads each package's manifest there as it reads the core's packages, and
// gives it the ID <service>-<Kind>.
type PackageDir struct {
	// Extension is the registering extension's Name().
	Extension string
	// Language is the manifest's language: LangGo (go.mod), LangRust
	// (Cargo.toml), LangPython (pyproject.toml) or LangTypeScript
	// (package.json).
	Language string
	// Dir is the directory, in slash form.
	Dir string
	// Kind is the package kind the graph records, a lower-case word that
	// is none of the core's: types, sdk, api, orm and provider (D159).
	Kind string
}

// packageKind is a package kind of PackageDir.
var packageKind = regexp.MustCompile(`^[a-z][a-z0-9]*$`)

// RegisterPackageDir adds an extension's package directory to the
// dependency graph build-all writes. A directory is registered once.
func (r *Registry) RegisterPackageDir(d PackageDir) error {
	if err := r.registrable("package directory " + d.Dir); err != nil {
		return err
	}
	switch d.Language {
	case LangGo, LangRust, LangPython, LangTypeScript:
	default:
		return fmt.Errorf("registry: package directory %q: language %q is none of go, rust, python and typescript", d.Dir, d.Language)
	}
	if !packageKind.MatchString(d.Kind) || slices.Contains([]string{"types", "sdk", "api", "orm", "provider"}, d.Kind) {
		return fmt.Errorf("registry: package directory %q: kind %q must be a lower-case word other than types, sdk, api, orm and provider", d.Dir, d.Kind)
	}
	if d.Dir == "" || path.IsAbs(d.Dir) || path.Clean(d.Dir) != d.Dir || strings.HasPrefix(d.Dir, "..") {
		return fmt.Errorf("registry: package directory %q must be a clean relative path in slash form", d.Dir)
	}
	for _, existing := range r.packageDirs {
		if existing.Dir == d.Dir {
			return fmt.Errorf("registry: package directory %q is already registered by %s", d.Dir, existing.Extension)
		}
	}
	r.packageDirs = append(r.packageDirs, d)
	r.noteExtension(d.Extension)
	return nil
}

// PackageDirs returns the registered package directories in registration
// order.
func (r *Registry) PackageDirs() []PackageDir {
	return append([]PackageDir(nil), r.packageDirs...)
}

// RegisterRateLimitKey adds a principal @rateLimit key under an
// extension's own word for the principal its Go routers count per (D131):
// a schema writes @rateLimit({ requestsPerMinute, key: k.Name }), and the
// route counts per the principal k.GoPrincipal reads, as a route with the
// core's "principal" key counts per the session's. It needs a name that is
// neither "ip" nor "principal" nor another extension's, and a GoPrincipal.
func (r *Registry) RegisterRateLimitKey(k RateLimitKey) error {
	if err := r.registrable("rate limit key " + k.Name); err != nil {
		return err
	}
	if err := k.Validate(); err != nil {
		return fmt.Errorf("registry: %w", err)
	}
	for _, existing := range r.rateLimitKeys {
		if existing.Name == k.Name {
			return fmt.Errorf("registry: rate limit key %q is already registered", k.Name)
		}
	}
	r.rateLimitKeys = append(r.rateLimitKeys, k)
	r.noteExtension(k.Extension)
	return nil
}

// RegisterInputDecodeAnswer adds an extension's answer to a request body
// its input type's decoder refuses (apigen.InputDecodeAnswer): every Go
// route that decodes that input type answers 400 with the message the
// answer's function returns for the decoder's error, in place of the
// refusal every generated server sends. It needs the registering Extension
// and an answer that passes Validate. One input type takes one answer: a
// second registration for it is an error that names both extensions.
func (r *Registry) RegisterInputDecodeAnswer(a apigen.InputDecodeAnswer) error {
	if err := r.registrable("input decode answer for " + a.InputType); err != nil {
		return err
	}
	if a.Extension == "" {
		return fmt.Errorf("registry: input decode answer for %q names no extension", a.InputType)
	}
	if err := a.Validate(); err != nil {
		return fmt.Errorf("registry: extension %s: %w", a.Extension, err)
	}
	if existing, ok := r.inputDecodeAnswers[a.InputType]; ok {
		return fmt.Errorf("registry: extension %s registered the input decode answer for %s; extension %s cannot register another",
			existing.Extension, a.InputType, a.Extension)
	}
	if r.inputDecodeAnswers == nil {
		r.inputDecodeAnswers = map[string]apigen.InputDecodeAnswer{}
	}
	r.inputDecodeAnswers[a.InputType] = a
	r.noteExtension(a.Extension)
	return nil
}

// InputDecodeAnswers returns the registered input decode answers by input
// type name; the api generator reads them as
// apigen.Options.InputDecodeAnswers.
func (r *Registry) InputDecodeAnswers() map[string]apigen.InputDecodeAnswer {
	answers := make(map[string]apigen.InputDecodeAnswer, len(r.inputDecodeAnswers))
	for name, answer := range r.inputDecodeAnswers {
		answers[name] = answer
	}
	return answers
}

// RateLimitKeys returns the extensions' principal @rateLimit keys in
// registration order.
func (r *Registry) RateLimitKeys() []RateLimitKey {
	return append([]RateLimitKey(nil), r.rateLimitKeys...)
}

// isRateLimitKey reports whether a @rateLimit may name key: the core's
// "ip" and "principal", or a key an extension registered.
func (r *Registry) isRateLimitKey(key string) bool {
	if key == ir.RateLimitKeyIP || key == ir.RateLimitKeyPrincipal {
		return true
	}
	for _, k := range r.rateLimitKeys {
		if k.Name == key {
			return true
		}
	}
	return false
}

// RegisterToolInvocationPolicy replaces the core's invocation policy
// (apigen.DefaultToolInvocationPolicy) with an extension's: the key @mcp
// reads a visible tool's policy from and every output writes it under, the
// values it allows, the default a tool that omits it gets, and the values
// whose tools an API's MCP endpoint confirms before it runs them (D93),
// every value but the default unless it lists them. It needs the
// registering Extension and a policy that passes Validate. One registry
// holds one policy: a second registration is an error that names both
// extensions, so two extensions that disagree fail at assembly.
func (r *Registry) RegisterToolInvocationPolicy(p ToolInvocationPolicy) error {
	if err := r.registrable("tool invocation policy " + p.Key); err != nil {
		return err
	}
	if p.Extension == "" {
		return fmt.Errorf("registry: tool invocation policy %q names no extension", p.Key)
	}
	if r.toolInvocation != nil {
		return fmt.Errorf("registry: extension %s registered the tool invocation policy %q; extension %s cannot register %q as well",
			r.toolInvocation.Extension, r.toolInvocation.Key, p.Extension, p.Key)
	}
	if err := p.Validate(); err != nil {
		return fmt.Errorf("registry: tool invocation policy of extension %s: %w", p.Extension, err)
	}
	p.Values = append([]string(nil), p.Values...)
	p.Confirm = append([]string(nil), p.Confirm...)
	r.toolInvocation = &p
	r.noteExtension(p.Extension)
	return nil
}

// ToolInvocationPolicy returns the registered invocation policy, or the
// core's when no extension registered one.
func (r *Registry) ToolInvocationPolicy() ToolInvocationPolicy {
	if r.toolInvocation == nil {
		return apigen.DefaultToolInvocationPolicy()
	}
	p := *r.toolInvocation
	p.Values = append([]string(nil), p.Values...)
	p.Confirm = append([]string(nil), p.Confirm...)
	return p
}

// Kind returns the spec registered under name.
func (r *Registry) Kind(name string) (KindSpec, bool) {
	spec, ok := r.kinds[name]
	return spec, ok
}

// KnowsKind reports whether kind is registered. The schemaconfig readers
// take it as their kind predicate: the registry's kind set is the only set
// of schema kinds, core or extension.
func (r *Registry) KnowsKind(kind ir.SchemaKind) bool {
	_, ok := r.kinds[string(kind)]
	return ok
}

// Kinds returns the registered kind names, sorted.
func (r *Registry) Kinds() []string {
	names := make([]string, 0, len(r.kinds))
	for name := range r.kinds {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Decorator returns the spec registered for (name, target).
func (r *Registry) Decorator(name string, target DecoratorTarget) (DecoratorSpec, bool) {
	spec, ok := r.decorators[decoratorKey{name: name, target: target}]
	return spec, ok
}

// Decorators returns every registered decorator sorted by extension, name
// and target, the order the JSON Schema composition emits them in.
func (r *Registry) Decorators() []DecoratorSpec {
	specs := make([]DecoratorSpec, 0, len(r.decorators))
	for _, spec := range r.decorators {
		specs = append(specs, spec)
	}
	sort.Slice(specs, func(i, j int) bool {
		a, b := specs[i], specs[j]
		if a.Extension != b.Extension {
			return a.Extension < b.Extension
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.Target < b.Target
	})
	return specs
}

// IsAuthoringPackage reports whether pkg is a schema authoring package: one
// of Naming.AuthoringPackages or the declaring package of a registered
// decorator. The TS frontend accepts decorators and type wrappers only from
// these, and verify applies the per-kind import rules to them.
// IsAuthoringPackage reports whether pkg is an authoring package: one of
// Naming.AuthoringPackages, a specifier the [package_aliases] table maps onto
// one, or a package some registered decorator declares.
func (r *Registry) IsAuthoringPackage(pkg string) bool {
	return r.authoring[pkg]
}

// PackageAllowsKind reports whether a schema of kind may import authoring
// package pkg as far as the registered decorators go: true when no decorator
// is declared in pkg (type wrappers, enums, config helpers), or when at least
// one decorator declared in pkg allows kind. A package whose every decorator
// is restricted to other kinds offers a schema of this kind nothing it may
// use, so verify rejects the import the way it rejects
// KindSpec.ForbiddenPackages. This is how a grouping kind's authoring
// package stays out of DB, API and General schemas without those kinds
// naming it.
func (r *Registry) PackageAllowsKind(pkg string, kind string) bool {
	declared := false
	for _, spec := range r.decorators {
		if !spec.DeclaredIn(pkg) {
			continue
		}
		declared = true
		if spec.AllowsKind(kind) {
			return true
		}
	}
	return !declared
}

// Extensions returns the names of every extension that registered
// something or was passed to Use, sorted.
func (r *Registry) Extensions() []string {
	names := make([]string, 0, len(r.extensions))
	for name := range r.extensions {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Document returns the document spec registered under name.
func (r *Registry) Document(name string) (DocumentSpec, bool) {
	spec, ok := r.documents[name]
	return spec, ok
}

// Documents returns every registered document, sorted by Name.
func (r *Registry) Documents() []DocumentSpec {
	specs := make([]DocumentSpec, 0, len(r.documents))
	for _, spec := range r.documents {
		specs = append(specs, spec)
	}
	sort.Slice(specs, func(i, j int) bool { return specs[i].Name < specs[j].Name })
	return specs
}

// Generator returns the generator spec registered under name.
func (r *Registry) Generator(name string) (GeneratorSpec, bool) {
	spec, ok := r.generators[name]
	return spec, ok
}

// Pipeline returns the generators Run executes for kind: the kind's own
// Pipeline in order, then every other generator whose Kinds names this kind,
// in registration order. Unknown kinds yield nil.
func (r *Registry) Pipeline(kind string) []GeneratorSpec {
	spec, ok := r.kinds[kind]
	if !ok {
		return nil
	}
	seen := make(map[string]bool, len(spec.Pipeline))
	pipeline := make([]GeneratorSpec, 0, len(spec.Pipeline))
	for _, name := range spec.Pipeline {
		gen, ok := r.generators[name]
		if !ok || seen[name] {
			continue
		}
		seen[name] = true
		pipeline = append(pipeline, gen)
	}
	for _, name := range r.generatorOrder {
		gen := r.generators[name]
		if seen[name] || !slices.Contains(gen.Kinds, kind) {
			continue
		}
		seen[name] = true
		pipeline = append(pipeline, gen)
	}
	return pipeline
}

// OutputKeys returns the schema.config outputs keys some generator claims.
// Core keys come first in registration order, extension keys after them
// sorted: the ParseOutputs error message lists them and its text must not
// change for core-only registries.
func (r *Registry) OutputKeys() []string {
	var core, ext []string
	for _, name := range r.generatorOrder {
		gen := r.generators[name]
		if gen.OutputKey == "" {
			continue
		}
		if gen.Extension == "" {
			core = append(core, gen.OutputKey)
		} else {
			ext = append(ext, gen.OutputKey)
		}
	}
	sort.Strings(ext)
	return append(core, ext...)
}

// BuildAllHooks returns the registered hooks in registration order.
func (r *Registry) BuildAllHooks() []BuildAllHook {
	return append([]BuildAllHook(nil), r.hooks...)
}

// Naming returns the naming configuration the registry was built with.
func (r *Registry) Naming() Naming {
	return r.naming
}

// ExtensionConfig returns the [extension.<ext>] table from superschematic.toml,
// nil when the file declares none.
func (r *Registry) ExtensionConfig(ext string) map[string]any {
	cfg, _ := r.naming.ExtensionConfig(ext)
	return cfg
}
