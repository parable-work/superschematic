package ir

import (
	"encoding/json"
	"slices"
	"strings"
)

// SchemaKind classifies the purpose of a schema definition.
// It determines which outputs and toolchain imports are valid for the schema.
type SchemaKind string

const (
	// SchemaKindDB represents a database schema that generates SQL DDL, ORM, and type code.
	SchemaKindDB SchemaKind = "DB"

	// SchemaKindAPI represents an API schema that generates REST server, SDK, and type code.
	SchemaKindAPI SchemaKind = "API"

	// SchemaKindGeneral represents a general-purpose schema that generates types only.
	SchemaKindGeneral SchemaKind = "General"

	// SchemaKindStack represents a stack: what runs where, over the services
	// it references (docs/stack-model.md, section 4.1). Its schema declares
	// a [Stack]; it generates each environment's environment.json.
	SchemaKindStack SchemaKind = "Stack"

	// SchemaKindSite represents a static site: a directory a front-end
	// build writes, served as files (docs/stack-model.md, section 8.10,
	// D55). Its config names the APIs it calls and how it builds
	// (SiteConfig); its code sits at its implementation path.
	SchemaKindSite SchemaKind = "Site"

	// SchemaKindBucket represents a bucket: private object storage that the
	// APIs listing it in their config's buckets reach through a
	// provider-neutral interface (docs/stack-model.md, section 8.9, D54).
	// Its config is all it has: it declares nothing in schema files and
	// generates nothing, and each Bucket service a stack reaches is a
	// deployable of kind bucket.
	SchemaKindBucket SchemaKind = "Bucket"

	// SchemaKindMemoryStore represents a memory store: a Redis or Valkey
	// server the replicas of a stack share, which holds no fact (D75).
	// Its schema declares each channel and key it carries with @channel
	// and @key (MemoryStoreDeclaration); the APIs that use it list it in
	// their config's memoryStores, and each MemoryStore service a stack
	// reaches is a deployable of kind memoryStore.
	SchemaKindMemoryStore SchemaKind = "MemoryStore"

	// SchemaKindTasks represents a repository's tasks: the work a commit
	// needs, each task a command with what it reads and what it produces
	// (D203). Its schema declares each task with @task; it generates the
	// task file a forge reads at a commit, and nothing names it.
	SchemaKindTasks SchemaKind = "Tasks"
)

// String returns the string representation of a SchemaKind.
func (k SchemaKind) String() string {
	return string(k)
}

// Schema is the top-level format-agnostic intermediate representation of a
// schema documents. It contains all definitions extracted from a
// service's schema files, regardless of whether the source format was
// TypeScript, JSON, or YAML.
//
// Named definitions use maps keyed by definition name for O(1) lookups during
// type resolution and cross-referencing. Object and input types share the
// Types map; [TypeDef.Role] carries the classification that v1 split across
// the Types and Inputs maps.
type Schema struct {
	// Name is the schema identifier (e.g., "web-api", "web-db").
	Name string `json:"name" yaml:"name"`

	// Kind classifies the schema purpose and determines valid outputs.
	Kind SchemaKind `json:"kind" yaml:"kind"`

	// Description is an optional human-readable description of the schema.
	Description string `json:"description,omitempty" yaml:"description,omitempty"`

	// Comment stores the node-attached comment for the schema declaration.
	// Comments are IR metadata and round-trip through all formats.
	Comment string `json:"comment,omitempty" yaml:"comment,omitempty"`

	// Imports lists cross-schema dependencies for type resolution.
	// Imports are always named; wildcard imports do not exist in v2.
	Imports []Import `json:"imports,omitempty" yaml:"imports,omitempty"`

	// AuthDB names the service the schema authenticates against: the
	// config's authDb. It, Dependencies and Calls come from the service
	// config, not the schema files, so generators and the stack resolver
	// read every reference a service makes from the IR.
	AuthDB string `json:"authDb,omitempty" yaml:"authDb,omitempty"`

	// Dependencies lists the services the config declares as dependencies.
	Dependencies []ServiceRef `json:"dependencies,omitempty" yaml:"dependencies,omitempty"`

	// Calls lists the API services an API's implementation calls, or a
	// site's code calls from the browser: the config's calls
	// (docs/stack-model.md, sections 3.3 and 8.10).
	Calls []ServiceRef `json:"calls,omitempty" yaml:"calls,omitempty"`

	// Site is a Site service's `site` config: how its code builds and what
	// it serves (D55). Nil for every other kind, and for a site that takes
	// every default.
	Site *SiteConfig `json:"site,omitempty" yaml:"site,omitempty"`

	// Buckets lists the Bucket services an API's implementation uses: the
	// config's buckets (D54). Each gives the API's server and jobs a bucket
	// edge, and its Deps a Bucket.
	Buckets []ServiceRef `json:"buckets,omitempty" yaml:"buckets,omitempty"`

	// MemoryStores lists the MemoryStore services an API's implementation
	// uses: the config's memoryStores, with its rateLimitStore when the
	// list leaves it out (D75). Each gives the API's server, jobs and
	// workers a memoryStore edge, and its Deps a MemoryStore.
	MemoryStores []ServiceRef `json:"memoryStores,omitempty" yaml:"memoryStores,omitempty"`

	// Providers are the runtime provider packages an API's config lists
	// (D159), each as its package.json declares it and the loader checked
	// it against its interface's contract, in the order the config lists
	// them. An environment's provider slots name one of them.
	Providers []*RuntimeProvider `json:"providers,omitempty" yaml:"providers,omitempty"`

	// RateLimitStore is the MemoryStore service an API's @rateLimit
	// routes count in, shared by its replicas: the config's
	// rateLimitStore, which MemoryStores also lists (D75). Nil keeps each
	// replica's own in-process budget.
	RateLimitStore *ServiceRef `json:"rateLimitStore,omitempty" yaml:"rateLimitStore,omitempty"`

	// ClientVersions is an API config's clientVersions (D143): its server
	// reads the optional setting MinClientVersionsSetting and turns away a
	// request whose X-Client-Version names a listed client at a lower
	// version.
	ClientVersions bool `json:"clientVersions,omitempty" yaml:"clientVersions,omitempty"`

	// Tenancy is the service config's row-level multi-tenancy block (#923).
	// Nil when the service declares no tenancy config.
	Tenancy *TenancyConfig `json:"tenancy,omitempty" yaml:"tenancy,omitempty"`

	// MemoryStoreDeclarations are a MemoryStore schema's channels and keys,
	// each an @channel or @key class, sorted by name, with the core's
	// reserved rate-limit declaration among them (D75). Such a class is no
	// type, so Types does not hold it.
	MemoryStoreDeclarations []*MemoryStoreDeclaration `json:"memoryStoreDeclarations,omitempty" yaml:"memoryStoreDeclarations,omitempty"`

	// References lists the services the schema's decorator arguments name
	// by a service handle, other than as identities: a stack's `deploy`,
	// for example, but not `@requireService`'s `from` (D41). Each is a cache
	// edge: the build cache keys the schema on the referenced service's
	// sources and on those of every service it reaches through its config.
	// None orders the build. The TypeScript form records the handles it
	// evaluates; the data forms state the list, as they state imports.
	// Sorted by name, then kind, with no repeats and never the schema
	// itself (AddReference).
	References []ServiceRef `json:"references,omitempty" yaml:"references,omitempty"`

	// IdentitySentinels are the sentinel files, as absolute paths, of the
	// handles the schema's decorator arguments import as identities. An
	// identity reads only the service's name and kind, which its sentinel
	// holds, so the build cache hashes the file and nothing else of that
	// service (D41). Only the TypeScript form has them: a data form spells
	// the name itself. Not part of the decoded document contract.
	IdentitySentinels []string `json:"-" yaml:"-"`

	// RootType is retained for services that still consume the legacy runtime
	// runtime schema shape during the IR flip.
	RootType string `json:"rootType,omitempty" yaml:"rootType,omitempty"`

	// Scalars maps scalar names to their definitions.
	Scalars map[string]*ScalarDef `json:"scalars,omitempty" yaml:"scalars,omitempty"`

	// Types maps type names to their definitions. All roles share this map;
	// generators key off [TypeDef.Role].
	Types map[string]*TypeDef `json:"types,omitempty" yaml:"types,omitempty"`

	// Inputs is retained for services that still consume the legacy runtime
	// runtime schema shape during the IR flip.
	Inputs map[string]*TypeDef `json:"inputs,omitempty" yaml:"inputs,omitempty"`

	// Enums maps enum type names to their definitions.
	Enums map[string]*EnumDef `json:"enums,omitempty" yaml:"enums,omitempty"`

	// Unions maps union type names to their definitions.
	Unions map[string]*UnionDef `json:"unions,omitempty" yaml:"unions,omitempty"`

	// CompositeDefaults maps target type names to validated canonical JSON
	// defaults. Each target type may declare at most one platform default.
	CompositeDefaults map[string]*CompositeDefaultDef `json:"compositeDefaults,omitempty" yaml:"compositeDefaults,omitempty"`

	// OperationSets lists named operation sets in declaration order.
	// This replaces the v1 Queries/Mutations split: the set name carries
	// intent, and each operation carries its HTTP method explicitly.
	OperationSets []*OperationSet `json:"operationSets,omitempty" yaml:"operationSets,omitempty"`

	// Jobs lists the jobs an API service declares with `@job`, in
	// declaration order (D52). A job's class is no type, so Types does not
	// hold it.
	Jobs []*Job `json:"jobs,omitempty" yaml:"jobs,omitempty"`

	// Workers lists the workers an API service declares with `@worker`, in
	// declaration order (D53). A worker's class is no type, so Types does
	// not hold it.
	Workers []*Worker `json:"workers,omitempty" yaml:"workers,omitempty"`

	// Derivers lists the derivers an API service declares with `@deriver`,
	// in declaration order (D74). A deriver's class is no type, so Types
	// does not hold it.
	Derivers []*Deriver `json:"derivers,omitempty" yaml:"derivers,omitempty"`

	// Apps lists the apps an API service declares with `@app`, in
	// declaration order (D78). An app's class is no type, so Types does not
	// hold it.
	Apps []*App `json:"apps,omitempty" yaml:"apps,omitempty"`

	// ClassificationPolicies lists the ordered confidentiality policies a DB
	// schema declares with `@classificationPolicy` (#924). Each policy's class
	// is no DB table, so Types does not hold it.
	ClassificationPolicies []*ClassificationPolicyDef `json:"classificationPolicies,omitempty" yaml:"classificationPolicies,omitempty"`

	// Documents holds the loaded sidecar documents keyed by document name
	// (the registered DocumentSpec.Name), each in canonical JSON (see
	// [CanonicalJSON]). The registering extension owns the codec; typed
	// access goes through [GetDocument] and [SetDocument].
	Documents map[string]json.RawMessage `json:"documents,omitempty" yaml:"documents,omitempty"`

	// Extensions holds schema-level extension data keyed by extension name.
	// Each value is one JSON object whose keys are that extension's
	// decorator names. Core decorators write the typed fields above; only
	// extensions write here. Typed access goes through [GetExtension] and
	// [SetExtension].
	Extensions map[string]json.RawMessage `json:"extensions,omitempty" yaml:"extensions,omitempty"`

	// AuthoringImports is the union of the sidecar documents' transitive
	// module graphs, as absolute file paths reported by the bun harness.
	// The build layer persists the files under the schemas root but outside
	// the service directory for cache invalidation. Not part of the decoded
	// document contract.
	AuthoringImports []string `json:"-" yaml:"-"`
}

// NewSchema creates a Schema with initialized maps to prevent nil-map panics.
func NewSchema(name string, kind SchemaKind) *Schema {
	return &Schema{
		Name:              name,
		Kind:              kind,
		Scalars:           make(map[string]*ScalarDef),
		Types:             make(map[string]*TypeDef),
		Inputs:            make(map[string]*TypeDef),
		Enums:             make(map[string]*EnumDef),
		Unions:            make(map[string]*UnionDef),
		CompositeDefaults: make(map[string]*CompositeDefaultDef),
	}
}

// AddReference records a service the schema's body references (see
// References), keeping the list sorted and free of repeats. A local reference
// to the schema itself is dropped: a service is no edge of its own.
func (s *Schema) AddReference(ref ServiceRef) {
	if ref.Import == "" && ref.Name == s.Name {
		return
	}
	i, found := slices.BinarySearchFunc(s.References, ref, compareServiceRefs)
	if !found {
		s.References = slices.Insert(s.References, i, ref)
	}
}

// compareServiceRefs orders references by import alias, then name, then kind.
func compareServiceRefs(a, b ServiceRef) int {
	if c := strings.Compare(a.Import, b.Import); c != 0 {
		return c
	}
	if c := strings.Compare(a.Name, b.Name); c != 0 {
		return c
	}
	return strings.Compare(string(a.Kind), string(b.Kind))
}

// CompositeDefaultDef is a complete platform-owned default for one schema
// object type. CanonicalJSON is validated during loading and has stable key
// ordering for generated language accessors and SQL literals.
type CompositeDefaultDef struct {
	Type          string `json:"type" yaml:"type"`
	CanonicalJSON string `json:"canonicalJson" yaml:"canonicalJson"`
	Owner         string `json:"owner,omitempty" yaml:"owner,omitempty"`
}

// Import represents a cross-schema dependency reference.
//
// Imports are always named: Types is a non-empty list of symbols and never
// contains the "*" wildcard. Readers reject wildcard imports at parse time;
// [Schema.Validate] enforces the invariant on the assembled IR.
type Import struct {
	// From is retained for legacy runtime schema payloads.
	From string `json:"from,omitempty" yaml:"from,omitempty"`

	// Package is the resolved package name (e.g., "@schemas/web-db").
	Package string `json:"package" yaml:"package"`

	// Types lists the imported symbol names. Never empty, never "*".
	Types []string `json:"types" yaml:"types"`
}

// ServiceRef names another service by name, kind, and optional import alias:
// a service handle of the config, as service({ name, kind, import? }) or an
// imported sentinel writes it. Empty Import names a service in the same
// repository; a non-empty Import names an alias declared under [imports] in
// superschematic.toml.
type ServiceRef struct {
	// Name is the service name.
	Name string `json:"name" yaml:"name"`

	// Kind is the kind the reference gives the service.
	Kind SchemaKind `json:"kind" yaml:"kind"`

	// Import is the optional import alias from [imports.<alias>] in
	// superschematic.toml for a service owned by another repository.
	Import string `json:"import,omitempty" yaml:"import,omitempty"`
}

// IsImported reports whether the service lives in an imported repository.
func (r ServiceRef) IsImported() bool {
	return r.Import != ""
}

// QualifiedName returns "<import>:<name>" for an imported service and "<name>"
// for a local service.
func (r ServiceRef) QualifiedName() string {
	if r.Import == "" {
		return r.Name
	}
	return r.Import + ":" + r.Name
}

// ParseQualifiedServiceName splits a qualified service name ("<import>:<name>")
// into its import alias and bare service name. A bare name returns ("", name).
func ParseQualifiedServiceName(key string) (importAlias, name string) {
	if alias, bare, ok := strings.Cut(key, ":"); ok {
		return alias, bare
	}
	return "", key
}
