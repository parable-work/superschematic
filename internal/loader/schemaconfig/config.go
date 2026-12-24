// Package schemaconfig owns the service configuration contract shared by the
// three schema frontends: the SchemaConfig struct, and validation of the
// JSON/YAML config forms (schema.config.json, schema.config.yaml) against
// the JSON Schema generated from @superschematic/schema-config.
//
// The TypeScript form (schema.config.ts) is read statically by the tsreader
// off the defineConfig({...}) object literal, which it converts to the JSON
// the data forms write and decodes through DecodeJSON too. So every form is
// held to one contract: @superschematic/schema-config declares it,
// gen-json-schema projects it to the embedded JSON Schema, and this package
// enforces it.
//
// A service has its config in one form: Locate finds it and refuses a
// directory that holds more than one.
package schemaconfig

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"

	validator "github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v3"

	"github.com/parable-work/superschematic/internal/jsonschemas"
	ir "github.com/parable-work/superschematic/ir"
)

// definitionBytes is the JSON Schema generated from the SchemaConfigDocument
// type in @superschematic/schema-config. Regenerate with:
//
//	cd packages/schema-config && bun run gen-json-schema
//
//go:embed schema-config.schema.json
var definitionBytes []byte

// ServiceDependency names another schema service this service depends on.
type ServiceDependency struct {
	// Name is the dependency's service name.
	Name string `json:"name" yaml:"name"`

	// Kind is the dependency's schema kind.
	Kind ir.SchemaKind `json:"kind" yaml:"kind"`

	// Import is the optional import alias from [imports.<alias>] in
	// superschematic.toml for a service owned by another repository.
	Import string `json:"import,omitempty" yaml:"import,omitempty"`
}

// TenancyConfig configures row-level multi-tenancy for a DB or API service
// (#923). A DB service uses Table and DefaultScoped; an API service uses
// Resolve, FailClosedOnUnknownHost, and IssuerClaim.
type TenancyConfig struct {
	Table                   string `json:"table,omitempty" yaml:"table,omitempty"`
	DefaultScoped           bool   `json:"defaultScoped,omitempty" yaml:"defaultScoped,omitempty"`
	Resolve                 string `json:"resolve,omitempty" yaml:"resolve,omitempty"`
	FailClosedOnUnknownHost *bool  `json:"failClosedOnUnknownHost,omitempty" yaml:"failClosedOnUnknownHost,omitempty"`
	IssuerClaim             string `json:"issuerClaim,omitempty" yaml:"issuerClaim,omitempty"`
}

// SchemaConfig is the service configuration extracted from
// schema.config.{ts,json,yaml}. The TypeScript form is read statically off
// the defineConfig({...}) object literal -- never executed. Every form
// decodes into this struct through DecodeJSON.
type SchemaConfig struct {
	// Name is the service name (e.g., "web-db").
	Name string `json:"name" yaml:"name"`

	// Kind classifies the schema and drives role assignment and the
	// kind/import rules during the walk.
	Kind ir.SchemaKind `json:"kind" yaml:"kind"`

	// Public marks a service whose API is exposed publicly.
	Public bool `json:"public,omitempty" yaml:"public,omitempty"`

	// AuthDB names the DB service used for authentication, when set.
	AuthDB string `json:"authDb,omitempty" yaml:"authDb,omitempty"`

	// AuthDBKind is the kind the authDb handle gives, when the config
	// spells it as a handle: the TypeScript form does, and the data forms
	// write the name alone. The build plan checks it against the service
	// AuthDB names.
	AuthDBKind ir.SchemaKind `json:"-" yaml:"-"`

	// Dependencies lists the services this service imports types from. The
	// JSON/YAML forms carry this as an explicit array: there is no import
	// system in the data forms to derive it from.
	Dependencies []ServiceDependency `json:"dependencies,omitempty" yaml:"dependencies,omitempty"`

	// Calls lists the API services an API's implementation calls, or a
	// site's code calls from the browser. It is valid on an API or a Site
	// config only, and each entry names an API service. The build plan
	// builds each callee before its caller (docs/stack-model.md, sections
	// 3.3 and 8.10).
	Calls []ServiceDependency `json:"calls,omitempty" yaml:"calls,omitempty"`

	// Site is a Site service's build: its package.json script, the
	// directory it writes and its single-page fallback (D55). It is valid
	// on a Site config only.
	Site *ir.SiteConfig `json:"site,omitempty" yaml:"site,omitempty"`

	// Buckets lists the Bucket services an API's implementation uses
	// (docs/stack-model.md, section 8.9, D54). It is valid on an API config
	// only, and each entry names a Bucket service.
	Buckets []ServiceDependency `json:"buckets,omitempty" yaml:"buckets,omitempty"`

	// MemoryStores lists the MemoryStore services an API's implementation
	// uses (D75). It is valid on an API config only, and each entry names a
	// MemoryStore service.
	MemoryStores []ServiceDependency `json:"memoryStores,omitempty" yaml:"memoryStores,omitempty"`

	// RateLimitStore names the MemoryStore service an API's @rateLimit
	// routes count in, which its replicas share (D75). It is valid on an
	// API config only, and the API uses the store whether or not
	// MemoryStores lists it.
	RateLimitStore *ServiceDependency `json:"rateLimitStore,omitempty" yaml:"rateLimitStore,omitempty"`

	// ClientVersions has an API turn away a client too old to speak to it
	// (D143): its EnvConfig gains the optional setting MIN_CLIENT_VERSIONS,
	// and its server answers a request whose X-Client-Version names a
	// listed client at a lower version 426. It is valid on an API config
	// only.
	ClientVersions bool `json:"clientVersions,omitempty" yaml:"clientVersions,omitempty"`

	// ContentAddressed has a Bucket service name its objects by their
	// content (D142): an API that lists it holds a content bucket in its
	// Deps, which puts a body under the SHA-256 of its bytes if no object
	// has that name. It is valid on a Bucket config only.
	ContentAddressed bool `json:"contentAddressed,omitempty" yaml:"contentAddressed,omitempty"`

	// MaxBytes is the largest object a content-addressed bucket puts, in
	// bytes; 0 is ir.DefaultContentMaxBytes. It is valid only beside
	// ContentAddressed.
	MaxBytes int64 `json:"maxBytes,omitempty" yaml:"maxBytes,omitempty"`

	// Providers lists the runtime provider packages an API may use (D159):
	// each its directory relative to the service's directory, in slash
	// form, which starts with "./" or "../", its npm name, which
	// resolves from the service's node_modules (#608, ResolveProvider),
	// or its Go module path, which the go command resolves from the
	// module cache (D184). The package's package.json declares the
	// provider, or its superschematic.json for a Go module. The loader reads
	// each into ir.Schema.Providers. It is valid on an API config only.
	Providers []string `json:"providers,omitempty" yaml:"providers,omitempty"`

	// Tenancy configures row-level multi-tenancy (#923). Valid on a DB or API
	// config only.
	Tenancy *TenancyConfig `json:"tenancy,omitempty" yaml:"tenancy,omitempty"`

	// Outputs is the raw outputs configuration. The v2 generators
	// own its typed interpretation.
	Outputs map[string]any `json:"outputs,omitempty" yaml:"outputs,omitempty"`
}

// Definition returns the JSON Schema the data config forms validate against.
// This is what `superschematic json-schema --config` emits.
func Definition() []byte {
	return definitionBytes
}

var (
	compileOnce sync.Once
	compiled    *validator.Schema
	compileErr  error
)

func compiledSchema() (*validator.Schema, error) {
	compileOnce.Do(func() {
		compiled, compileErr = jsonschemas.Compile("superschematic://schema-config.schema.json", definitionBytes)
		if compileErr != nil {
			compileErr = fmt.Errorf("compiling embedded schema-config JSON Schema: %w", compileErr)
		}
	})
	return compiled, compileErr
}

// KindSet is the set of schema kinds a config may name: the caller's
// registry (*registry.Registry satisfies it). This package cannot import
// registry, and there is no closed set of kinds here, so the readers take
// the set as an interface. Kinds is what the unknown-kind diagnostic lists.
type KindSet interface {
	KnowsKind(kind ir.SchemaKind) bool
	Kinds() []string
}

// ReadFile loads and validates the data-form service config, the one
// Locate finds. It returns os.ErrNotExist (wrapped) when the service has
// no config or has schema.config.ts, letting callers fall through to the
// TypeScript form, and Locate's error when it has more than one.
func ReadFile(servicePath string, known KindSet) (*SchemaConfig, error) {
	path, form, ok, err := Locate(servicePath)
	if err != nil {
		return nil, err
	}
	if !ok || form == FormTS {
		return nil, fmt.Errorf("service %s has no schema.config.{json,yaml}: %w", servicePath, os.ErrNotExist)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	name := form.FileName()
	if form == FormYAML {
		var raw any
		if err := yaml.Unmarshal(data, &raw); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if data, err = json.Marshal(raw); err != nil {
			return nil, fmt.Errorf("%s: converting to JSON: %w", name, err)
		}
	}
	return DecodeJSON(data, name, known)
}

// DecodeJSON validates a config payload against the generated JSON Schema,
// strict-decodes it and checks its shape with ValidateShapeWith. source
// prefixes each error. The schema checks the core output sections and
// admits any other outputs key; registry.ParseOutputs checks those against
// the registered generators and their OutputSchema. The data forms and the
// TypeScript form, converted to JSON, all decode here.
func DecodeJSON(data []byte, source string, known KindSet) (*SchemaConfig, error) {
	sch, err := compiledSchema()
	if err != nil {
		return nil, err
	}
	if err := jsonschemas.Validate(sch, data); err != nil {
		return nil, fmt.Errorf("%s: %w", source, err)
	}

	cfg := &SchemaConfig{}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", source, err)
	}
	// Only a Site service, which generates nothing under the output root,
	// leaves outputs out (D55); the schema cannot say so by kind.
	if cfg.Outputs == nil && cfg.Kind != ir.SchemaKindSite {
		return nil, fmt.Errorf("%s: schema config for %s has no outputs; only a %s service may leave them out", source, cfg.Name, ir.SchemaKindSite)
	}
	return ValidateShapeWith(cfg, known)
}

// ValidateShapeWith checks the required config fields, accepting the kinds
// in known. Both forms use it with the registry's kinds, so an
// extension-registered kind loads without touching this package. The JSON
// Schema the data forms are checked against first leaves kind open (any
// string), and the TS form's kind type admits any string too, so this is
// the one place a typo in kind is caught; the error lists the kinds the
// binary knows so the author can tell a typo from a missing extension.
func ValidateShapeWith(cfg *SchemaConfig, known KindSet) (*SchemaConfig, error) {
	if cfg.Name == "" {
		return nil, fmt.Errorf("schema config is missing a name")
	}
	if !known.KnowsKind(cfg.Kind) {
		return nil, fmt.Errorf("schema config for %s has unknown kind %q (registered kinds: %s)", cfg.Name, cfg.Kind, strings.Join(known.Kinds(), ", "))
	}
	for _, dep := range cfg.Dependencies {
		if dep.Name == "" || !known.KnowsKind(dep.Kind) {
			return nil, fmt.Errorf("schema config for %s has a malformed dependency (name %q, kind %q; registered kinds: %s)", cfg.Name, dep.Name, dep.Kind, strings.Join(known.Kinds(), ", "))
		}
	}
	if cfg.AuthDBKind != "" && !known.KnowsKind(cfg.AuthDBKind) {
		return nil, fmt.Errorf("schema config for %s has an authDb of unknown kind %q (registered kinds: %s)", cfg.Name, cfg.AuthDBKind, strings.Join(known.Kinds(), ", "))
	}
	if err := validateCalls(cfg); err != nil {
		return nil, err
	}
	if cfg.Site != nil && cfg.Kind != ir.SchemaKindSite {
		return nil, fmt.Errorf("schema config for %s sets site, which only a %s service may set (this service is kind %s)", cfg.Name, ir.SchemaKindSite, cfg.Kind)
	}
	if cfg.Site != nil {
		if err := cfg.Site.Check(); err != nil {
			return nil, fmt.Errorf("schema config for %s: %w", cfg.Name, err)
		}
	}
	if err := validateBuckets(cfg); err != nil {
		return nil, err
	}
	if err := validateMemoryStores(cfg); err != nil {
		return nil, err
	}
	if cfg.ClientVersions && cfg.Kind != ir.SchemaKindAPI {
		return nil, fmt.Errorf("schema config for %s sets clientVersions, which only an API service may set (this service is kind %s)", cfg.Name, cfg.Kind)
	}
	if err := validateProviders(cfg); err != nil {
		return nil, err
	}
	if err := validateTenancy(cfg); err != nil {
		return nil, err
	}
	if _, ok := cfg.Outputs["ci"]; ok && cfg.Kind != ir.SchemaKindStack {
		return nil, fmt.Errorf("schema config for %s sets outputs.ci, which only a %s service may set: the generated CI deploys a stack's environments (this service is kind %s)", cfg.Name, ir.SchemaKindStack, cfg.Kind)
	}
	return cfg, nil
}

// validateCalls checks calls on its own: an API or a Site config's list of
// other API services, each named once.
func validateCalls(cfg *SchemaConfig) error {
	if len(cfg.Calls) > 0 && cfg.Kind != ir.SchemaKindAPI && cfg.Kind != ir.SchemaKindSite {
		return fmt.Errorf("schema config for %s sets calls, which only an API or a Site service may set (this service is kind %s)", cfg.Name, cfg.Kind)
	}
	return checkHandles(cfg, handleList{
		field:     "calls",
		kind:      ir.SchemaKindAPI,
		wrongKind: "calls %s, a handle of kind %q; calls names API services only",
		self:      "calls itself",
		duplicate: "calls %s more than once",
	}, cfg.Calls)
}

// handleList is how checkHandles words the errors of one list of handles
// a config names, each of kind and named once. wrongKind formats the
// handle's name and kind, duplicate its name; self, when set, refuses the
// config's own name.
type handleList struct {
	field     string
	kind      ir.SchemaKind
	wrongKind string
	self      string
	duplicate string
}

// checkHandles checks the handles of one list of cfg's (calls, buckets,
// memoryStores): each has a name, is of the list's kind, and is listed
// once.
func checkHandles(cfg *SchemaConfig, list handleList, handles []ServiceDependency) error {
	seen := make(map[string]bool, len(handles))
	for _, h := range handles {
		switch {
		case h.Name == "":
			return fmt.Errorf("schema config for %s has a %s entry with no name", cfg.Name, list.field)
		case h.Kind != list.kind:
			return fmt.Errorf("schema config for %s "+list.wrongKind, cfg.Name, h.Name, h.Kind)
		case list.self != "" && h.Name == cfg.Name:
			return fmt.Errorf("schema config for %s "+list.self, cfg.Name)
		case seen[h.Name]:
			return fmt.Errorf("schema config for %s "+list.duplicate, cfg.Name, h.Name)
		}
		seen[h.Name] = true
	}
	return nil
}

// validateBuckets checks buckets, an API config's list of Bucket services,
// each named once (D54), and a Bucket service's own config: its name and
// kind, and whether it names its objects by their content, with the
// largest it puts (D142), are all it has, since it names no other service
// and generates nothing.
func validateBuckets(cfg *SchemaConfig) error {
	if cfg.Kind == ir.SchemaKindBucket {
		switch {
		case cfg.AuthDB != "" || len(cfg.Dependencies) > 0:
			return fmt.Errorf("schema config for %s sets authDb or dependencies; a %s service names no other service, and the APIs that use it list it in their buckets", cfg.Name, ir.SchemaKindBucket)
		case cfg.Public:
			return fmt.Errorf("schema config for %s sets public; a %s service is private, and a browser reaches an object through a signed URL", cfg.Name, ir.SchemaKindBucket)
		case len(cfg.Outputs) > 0:
			return fmt.Errorf("schema config for %s sets outputs; a %s service generates nothing, so its outputs are {}", cfg.Name, ir.SchemaKindBucket)
		}
	}
	switch {
	case cfg.ContentAddressed && cfg.Kind != ir.SchemaKindBucket:
		return fmt.Errorf("schema config for %s sets contentAddressed, which only a %s service may set (this service is kind %s)", cfg.Name, ir.SchemaKindBucket, cfg.Kind)
	case cfg.MaxBytes != 0 && !cfg.ContentAddressed:
		return fmt.Errorf("schema config for %s sets maxBytes without contentAddressed; maxBytes is the largest object a content-addressed %s puts", cfg.Name, ir.SchemaKindBucket)
	case cfg.MaxBytes < 0:
		return fmt.Errorf("schema config for %s sets maxBytes to %d; it is a whole number of bytes above 0", cfg.Name, cfg.MaxBytes)
	}
	if len(cfg.Buckets) > 0 && cfg.Kind != ir.SchemaKindAPI {
		return fmt.Errorf("schema config for %s sets buckets, which only an API service may set (this service is kind %s)", cfg.Name, cfg.Kind)
	}
	return checkHandles(cfg, handleList{
		field:     "buckets",
		kind:      ir.SchemaKindBucket,
		wrongKind: "lists %s in buckets, a handle of kind %q; buckets names " + string(ir.SchemaKindBucket) + " services only",
		duplicate: "lists bucket %s more than once",
	}, cfg.Buckets)
}

// validateMemoryStores checks memoryStores and rateLimitStore, an API
// config's MemoryStore services, each named once (D75), and a MemoryStore
// service's own config: it names no authDb and is not public, and its
// outputs are types alone, in Go, TypeScript or Rust. Its dependencies are
// the services whose object types its channels carry.
func validateMemoryStores(cfg *SchemaConfig) error {
	if cfg.Kind == ir.SchemaKindMemoryStore {
		switch {
		case cfg.AuthDB != "":
			return fmt.Errorf("schema config for %s sets authDb; a %s service authenticates no one, and the APIs that use it list it in their memoryStores", cfg.Name, ir.SchemaKindMemoryStore)
		case cfg.Public:
			return fmt.Errorf("schema config for %s sets public; a %s service is reached only by the workloads of the APIs that list it", cfg.Name, ir.SchemaKindMemoryStore)
		}
		for _, key := range slices.Sorted(maps.Keys(cfg.Outputs)) {
			if key != "types" {
				return fmt.Errorf("schema config for %s sets outputs.%s; a %s service's outputs are its definitions, outputs.types, in go, typescript or rust", cfg.Name, key, ir.SchemaKindMemoryStore)
			}
			langs, _ := cfg.Outputs[key].(map[string]any)
			for _, lang := range slices.Sorted(maps.Keys(langs)) {
				switch lang {
				case "go", "typescript", "rust":
				default:
					return fmt.Errorf("schema config for %s sets outputs.types.%s; a %s service's definitions are written in go, typescript or rust", cfg.Name, lang, ir.SchemaKindMemoryStore)
				}
			}
		}
	}
	if (len(cfg.MemoryStores) > 0 || cfg.RateLimitStore != nil) && cfg.Kind != ir.SchemaKindAPI {
		return fmt.Errorf("schema config for %s sets memoryStores or rateLimitStore, which only an API service may set (this service is kind %s)", cfg.Name, cfg.Kind)
	}
	if err := checkHandles(cfg, handleList{
		field:     "memoryStores",
		kind:      ir.SchemaKindMemoryStore,
		wrongKind: "lists %s in memoryStores, a handle of kind %q; memoryStores names " + string(ir.SchemaKindMemoryStore) + " services only",
		duplicate: "lists memory store %s more than once",
	}, cfg.MemoryStores); err != nil {
		return err
	}
	if store := cfg.RateLimitStore; store != nil {
		switch {
		case store.Name == "":
			return fmt.Errorf("schema config for %s has a rateLimitStore with no name", cfg.Name)
		case store.Kind != ir.SchemaKindMemoryStore:
			return fmt.Errorf("schema config for %s names %s its rateLimitStore, a handle of kind %q; rateLimitStore names a %s service", cfg.Name, store.Name, store.Kind, ir.SchemaKindMemoryStore)
		}
	}
	return nil
}

// ContentMaxBytes is the largest object a content-addressed bucket puts:
// its maxBytes, or ir.DefaultContentMaxBytes when it names none.
func (c *SchemaConfig) ContentMaxBytes() int64 {
	if c.MaxBytes > 0 {
		return c.MaxBytes
	}
	return ir.DefaultContentMaxBytes
}

// validateProviders checks providers (D159): an API config's list of
// runtime provider packages, each its directory, a clean relative path in
// slash form that starts with "./" or "../", its npm name (#608), or its
// Go module path (D184), listed once.
func validateProviders(cfg *SchemaConfig) error {
	if len(cfg.Providers) > 0 && cfg.Kind != ir.SchemaKindAPI {
		return fmt.Errorf("schema config for %s sets providers, which only an API service may set (this service is kind %s)", cfg.Name, cfg.Kind)
	}
	seen := make(map[string]bool, len(cfg.Providers))
	for _, entry := range cfg.Providers {
		if err := checkProviderEntry(entry); err != nil {
			return fmt.Errorf("schema config for %s lists provider %w", cfg.Name, err)
		}
		if seen[entry] {
			return fmt.Errorf("schema config for %s lists provider %s more than once", cfg.Name, entry)
		}
		seen[entry] = true
	}
	return nil
}

// validateTenancy checks tenancy (#923): valid on DB and API configs only,
// with DB options (table, defaultScoped) separated from API options (resolve,
// failClosedOnUnknownHost, issuerClaim).
func validateTenancy(cfg *SchemaConfig) error {
	t := cfg.Tenancy
	if t == nil {
		return nil
	}
	switch cfg.Kind {
	case ir.SchemaKindDB:
		if t.Resolve != "" || t.FailClosedOnUnknownHost != nil || t.IssuerClaim != "" {
			return fmt.Errorf("schema config for %s sets API tenancy options (resolve, failClosedOnUnknownHost, or issuerClaim) on a DB service; a DB tenancy block may set table and defaultScoped only", cfg.Name)
		}
	case ir.SchemaKindAPI:
		if t.Table != "" || t.DefaultScoped {
			return fmt.Errorf("schema config for %s sets DB tenancy options (table or defaultScoped) on an API service; an API tenancy block may set resolve, failClosedOnUnknownHost, and issuerClaim only", cfg.Name)
		}
		if t.Resolve != "" {
			switch t.Resolve {
			case ir.TenancyResolveHost, ir.TenancyResolvePathPrefix, ir.TenancyResolveIssuerClaim:
			default:
				return fmt.Errorf("schema config for %s sets tenancy.resolve to %q; want %q, %q, or %q",
					cfg.Name, t.Resolve, ir.TenancyResolveHost, ir.TenancyResolvePathPrefix, ir.TenancyResolveIssuerClaim)
			}
		}
	default:
		return fmt.Errorf("schema config for %s sets tenancy, which only a %s or %s service may set (this service is kind %s)",
			cfg.Name, ir.SchemaKindDB, ir.SchemaKindAPI, cfg.Kind)
	}
	return nil
}

// UsedMemoryStores are the MemoryStore services the config's API uses:
// its memoryStores in order, then its rateLimitStore when the list leaves
// it out (D75).
func (c *SchemaConfig) UsedMemoryStores() []ServiceDependency {
	stores := append([]ServiceDependency(nil), c.MemoryStores...)
	if c.RateLimitStore == nil {
		return stores
	}
	for _, store := range stores {
		if store.Name == c.RateLimitStore.Name {
			return stores
		}
	}
	return append(stores, *c.RateLimitStore)
}

// NewSchema returns an empty schema for the configured service, holding the
// references the config makes: its authDb, dependencies, calls, buckets,
// memory stores and rate limit store. Every frontend starts its schema here, so the IR records them
// whatever form the config takes.
func (c *SchemaConfig) NewSchema() *ir.Schema {
	schema := ir.NewSchema(c.Name, c.Kind)
	schema.AuthDB = c.AuthDB
	schema.Dependencies = serviceRefs(c.Dependencies)
	schema.Calls = serviceRefs(c.Calls)
	if c.Site != nil {
		site := *c.Site
		schema.Site = &site
	}
	schema.Buckets = serviceRefs(c.Buckets)
	schema.MemoryStores = serviceRefs(c.UsedMemoryStores())
	if c.RateLimitStore != nil {
		schema.RateLimitStore = &ir.ServiceRef{Name: c.RateLimitStore.Name, Kind: c.RateLimitStore.Kind, Import: c.RateLimitStore.Import}
	}
	schema.ClientVersions = c.ClientVersions
	if c.Tenancy != nil {
		tc := &ir.TenancyConfig{
			Table:         c.Tenancy.Table,
			DefaultScoped: c.Tenancy.DefaultScoped,
			Resolve:       c.Tenancy.Resolve,
			IssuerClaim:   c.Tenancy.IssuerClaim,
		}
		if c.Tenancy.FailClosedOnUnknownHost != nil {
			v := *c.Tenancy.FailClosedOnUnknownHost
			tc.FailClosedOnUnknownHost = &v
		}
		schema.Tenancy = tc
	}
	return schema
}

// serviceRefs converts config references to IR references; none is nil, so
// the IR leaves the key out.
func serviceRefs(deps []ServiceDependency) []ir.ServiceRef {
	if len(deps) == 0 {
		return nil
	}
	refs := make([]ir.ServiceRef, len(deps))
	for i, dep := range deps {
		refs[i] = ir.ServiceRef{Name: dep.Name, Kind: dep.Kind, Import: dep.Import}
	}
	return refs
}
