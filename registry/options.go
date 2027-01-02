package registry

import (
	"io"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/profile"
	"github.com/parable-work/superschematic/internal/release"
	ir "github.com/parable-work/superschematic/ir"
)

// Naming is the set of names generated artifacts carry, loaded from
// superschematic.toml at the schemas root.
type Naming = naming.Naming

// TypeCommentsLeading and PrivateRemarksDrop are the naming file's
// type_comments and private_remarks values the TypeScript reader acts on.
const (
	TypeCommentsLeading = naming.TypeCommentsLeading
	PrivateRemarksDrop  = naming.PrivateRemarksDrop
)

// Options configures a generator run.
type Options struct {
	// OutputRoot is the shadow output root (e.g., schemas/dist).
	OutputRoot string

	// ServicePath is the service directory the schema was loaded from.
	// Relative output paths (e.g., API scaffoldsOutputDir) resolve against it.
	ServicePath string

	// Paths locates the runtime modules in the repository for generated
	// manifests to point path dependencies at; the CLI resolves it from the
	// [paths] table. An unset entry emits no path dependency.
	Paths naming.LocalPaths

	// Naming supplies every module, package and crate name the generators
	// emit. Empty fields fall back to naming.Default() (today's names); the
	// CLI fills it from superschematic.toml at the schemas root.
	Naming Naming

	// Registry supplies the kinds and generators Run dispatches on. Nil
	// selects the core registry built from Naming.
	Registry *Registry

	// LoadDependency loads the IR schema of a declared service dependency by
	// name. Generators that alias imported definitions require it whenever
	// the schema config declares dependencies.
	LoadDependency func(name string) (*ir.Schema, error)

	// DependencyConfig returns the config of a service dependency by name,
	// false when the build does not know it. Run uses it to check that each
	// dependency whose types this schema's type libraries import generates
	// its own types in the same languages. build-all and build --with-deps
	// set it; nil (a single build) makes Run log the check it skipped.
	DependencyConfig func(name string) (*schemaconfig.SchemaConfig, bool)

	// LoadDependencyConfig reads the config of a service by name, from where
	// LoadDependency loads the service. Every build sets it, a single build
	// included: the Stack kind's generator reads the outputs of each service
	// a stack reaches from it, the API's language and the database's
	// dialects (docs/stack-model.md, section 6.10).
	LoadDependencyConfig func(name string) (*schemaconfig.SchemaConfig, error)

	// DependencyFieldNames optionally returns the [derived_fields] naming
	// rules compiled into an imported service's prebuilt binaries. Nil (or a
	// nil return) falls back to the stack's own Naming.DerivedFields.
	DependencyFieldNames func(name string) *ir.DerivedFieldNames

	// DependencyArtifacts optionally returns the digest-pinned prebuilt image
	// artifacts exported by an imported service's bundle, keyed by deployable
	// role ("server", "worker:<name>", "job:<name>", "deriver:<name>", "app:<name>").
	DependencyArtifacts func(name string) map[string]ir.PrebuiltImage

	// Clock stamps generated file headers. Defaults to the wall clock.
	Clock codegen.Clock

	// Log receives human-readable progress output. Nil silences it.
	Log io.Writer

	// Profile receives opt-in phase timing. Nil disables profiling.
	Profile *profile.Profiler

	// SkipFormat bypasses developer-friendly formatting for generated files.
	// Generated files remain syntactically valid, but may not be gofmt/prettier-like.
	SkipFormat bool

	// Stage runs part of the pipeline: StageBase every generator but
	// those that read the service's calls, and the documents; StageServer
	// only those that read the calls. The empty stage runs all of it. The
	// build plan splits a service whose API calls one built after it
	// (docs/stack-model.md, section 3.3).
	Stage BuildStage

	// ImplementationRoot, when set, is the repository root under which the
	// Go, TypeScript and Rust API generators scaffold a missing implementation,
	// at the naming file's [implementation_paths] template of the API's
	// language (docs/stack-model.md, sections 8.5 and 8.6). Empty writes no
	// scaffold; build and build-all set it under --scaffold.
	ImplementationRoot string

	// ForceWorkersBundles, when true, directs the stack server generator to
	// emit Cloudflare Workers / workerd entrypoints (fetch.ts, scheduled.ts,
	// drain.ts, behavior_drain.ts, bundle.ts, workers.d.ts) for every
	// TypeScript server, job and worker in the stack even when no environment
	// declared a bundle platform (used by `stack dev --runtime workerd`, #1085).
	ForceWorkersBundles bool

	// RepositoryRoot is the repository root, the parent of the schemas
	// root, which every build of the CLI sets. A stack's server
	// entrypoints find each served API's implementation under it at the
	// naming file's [implementation_paths] template, scaffolding a missing
	// one, and their Dockerfiles take it as the build context
	// (docs/stack-model.md, sections 8.1, 8.2 and 8.5). Empty writes no
	// entrypoint.
	RepositoryRoot string

	// SchemasRoot is the schemas root, the parent of the services root,
	// which every build of the CLI sets. The Stack kind's generator
	// resolves each environment in the checkout it names, so a local
	// environment's containers and default ports are the checkout's own
	// (docs/stack-model.md, section 8.3). Empty resolves them for no
	// checkout.
	SchemasRoot string

	// RewriteMigrations are projection migration stamps the sql generator
	// writes again, and records again in the service's projections.lock,
	// although the lock records other files under them (D102): build
	// --rewrite-migration, for a stamp no database has applied. Without
	// it, a stamp whose files would change fails the build.
	RewriteMigrations []string

	// WroteSource, when set, receives each file the run writes in the place
	// ServicePath, the config and the naming file give it, and the content
	// it writes: the projection migrations under outputs.sql.migrationsDir,
	// the route scaffolds under outputs.api.scaffoldsOutputDir, and the
	// scaffolds of implementations and sites. Such a file may lie among the
	// sources the service's input hash covers, and the CLI's builds tell it
	// from a file an editor saved meanwhile.
	WroteSource func(path string, content []byte)

	// Release is the release of superschematic the generated code pins:
	// the one a stack's workflow installs, and the modules and static
	// archives a server takes when no [paths] key names a checkout of them
	// (docs/stack-model.md, sections 8.2 and 11.3). Nil is the running
	// binary's, release.Current; tests set it.
	Release *release.Release
}

// ReleaseInfo is the release the generated code pins: Release, else the
// running binary's.
func (o Options) ReleaseInfo() release.Release {
	if o.Release != nil {
		return *o.Release
	}
	return release.Current()
}

// BuildStage is the part of a service's generator pipeline one run
// executes (Options.Stage).
type BuildStage string

const (
	// StageAll runs every generator and document.
	StageAll BuildStage = ""

	// StageBase runs every generator but those that read calls
	// (GeneratorSpec.ReadsCalls), and the documents.
	StageBase BuildStage = "base"

	// StageServer runs only the generators that read calls.
	StageServer BuildStage = "server"
)

// Result reports what a generator run produced.
type Result struct {
	// Outputs maps output keys (e.g., "types-go", "sql", "api") to the
	// directory each was written to.
	Outputs map[string]string

	// Skipped lists requested outputs that did not produce anything: an
	// unknown target language, or an output the schema cannot back (e.g. an
	// SDK for a schema that declares no operations).
	Skipped []string

	// Warnings are what the run found that fails nothing now, in the
	// order it found them, each once (GenerateContext.Warnf, D100).
	Warnings []string
}
