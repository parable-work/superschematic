// Package registry is the public face of the extension seam. A downstream
// module implements Extension against these names;
// the engine keeps its implementation in internal/registry, which Go's
// internal rule hides from other modules. Every identifier here is an alias
// or a forwarding function, so the two packages cannot drift.
//
// Design: docs/extension-model.md sections 3 and 10.
package registry

import (
	"fmt"
	"maps"
	"slices"

	ir "github.com/parable-work/superschematic/ir"

	scalars "github.com/parable-work/superscalar/go"
	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/goutil"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
	"github.com/parable-work/superschematic/internal/generator/rustutil"
	"github.com/parable-work/superschematic/internal/loader/projectbehaviors"
	"github.com/parable-work/superschematic/internal/registry"
)

type (
	Extension       = registry.Extension
	NamingReader    = registry.NamingReader
	Registry        = registry.Registry
	KindSpec        = registry.KindSpec
	DecoratorSpec   = registry.DecoratorSpec
	DecoratorTarget = registry.DecoratorTarget
	DocumentSpec    = registry.DocumentSpec
	GeneratorSpec   = registry.GeneratorSpec
	Node            = registry.Node
	Site            = registry.Site
	ArgError        = registry.ArgError
	// ClassRef is a class named as a value in a decorator argument:
	// {"class": "Accessory"} in every form; see ir.ClassRef.
	ClassRef        = registry.ClassRef
	LoadContext     = registry.LoadContext
	GenerateContext = registry.GenerateContext
	BuildAllHook    = registry.BuildAllHook
	BuildAllContext = registry.BuildAllContext
	BuildAllService = registry.BuildAllService
	// CheckSpec is a verification rule over schemas of any kind, reporting
	// through VerifyReporter.
	CheckSpec = registry.CheckSpec
	// OpenAPIHook edits the OpenAPI document the api generator builds.
	OpenAPIHook = registry.OpenAPIHook
	// ToolHook edits the vendor keys of an API's SDK tool documents and the
	// resolved @mcp records of its operations, and adds keys to each tool's
	// entries. Its Edit edits a ToolSet: the ToolKeys (with ToolKeyValue
	// entries) and one Tool per operation. Its Entry reads a ToolEntry and
	// returns ToolEntryKeys.
	ToolHook = registry.ToolHook
	// RateLimitKey is a principal @rateLimit key an extension names (D131).
	RateLimitKey = apigen.RateLimitKey
	// InputDecodeAnswer is an extension's answer to a request body its
	// input type's decoder refuses; RegisterInputDecodeAnswer registers it.
	InputDecodeAnswer = apigen.InputDecodeAnswer
	// PackageDir is an extension generator's output directory that holds
	// one package per service, which build-all's dependency graph reads.
	PackageDir = registry.PackageDir
	// RuntimeFeature is a feature that needs a runtime provider (D159):
	// RegisterRuntimeFeature registers it with the interface it needs, and
	// the stack refuses an environment that runs an API using it with no
	// provider of that interface. RuntimeFeatureInput is what its Uses
	// reads.
	RuntimeFeature      = registry.RuntimeFeature
	RuntimeFeatureInput = registry.RuntimeFeatureInput
	ToolSet             = apigen.ToolSet
	Tool                = apigen.Tool
	ToolKeys            = apigen.ToolKeys
	ToolKeyValue        = apigen.ToolKeyValue
	ToolEntry           = apigen.ToolEntry
	ToolEntryKeys       = apigen.ToolEntryKeys
	// ToolInvocationPolicy is the key, values and default of a visible
	// MCP tool's invocation policy; RegisterToolInvocationPolicy replaces
	// the core's.
	ToolInvocationPolicy = registry.ToolInvocationPolicy
	ScalarCatalog        = registry.ScalarCatalog
	// UploadCatalog is a ScalarCatalog that declares its file-upload
	// scalars; ScalarUpload is the metadata it declares for one.
	UploadCatalog = registry.UploadCatalog
	ScalarUpload  = registry.ScalarUpload
	// RawBodyCheckCatalog is a ScalarCatalog that declares raw-body checks
	// for some of its scalars; ScalarRawBodyCheck is the check it declares
	// for one: the Go function a generated route calls on the raw JSON of
	// its request body before decoding it.
	RawBodyCheckCatalog = registry.RawBodyCheckCatalog
	ScalarRawBodyCheck  = registry.ScalarRawBodyCheck
	// NpmPackageCatalog is a ScalarCatalog that names the npm package a
	// TypeScript schema imports each of some of its namespaces from.
	NpmPackageCatalog = registry.NpmPackageCatalog
	// SchemaCatalogEntry is one discovered service's identity facts, the
	// value type of LoadContext.Catalog.
	SchemaCatalogEntry = registry.SchemaCatalogEntry

	// BehaviorSpec registers a behavior from its JSON declaration, whose
	// shape is BehaviorDeclaration with its BehaviorField,
	// BehaviorOperation and BehaviorVeto entries, and BehaviorRust names
	// the Rust crate that implements an extension's (D58). Behavior is a
	// registered one, as Registry.Behavior returns it.
	BehaviorSpec        = registry.BehaviorSpec
	BehaviorRust        = registry.BehaviorRust
	BehaviorDeclaration = registry.BehaviorDeclaration
	BehaviorField       = registry.BehaviorField
	BehaviorOperation   = registry.BehaviorOperation
	BehaviorVeto        = registry.BehaviorVeto
	Behavior            = registry.Behavior

	// EnvConfig is a schema's resolved @envVars contract: the fields an
	// environment-driven configuration exposes, with their types, defaults
	// and @secret marks. GenerateContext.EnvConfig returns one; EnvConfigOf
	// builds one outside a run.
	EnvConfig      = envgen.ConfigOutput
	EnvConfigField = envgen.ConfigField

	// RustAPI is the Rust REST API crate the api generator writes for a
	// service whose API language is Rust (D39): its crate names, and each
	// operation, mounted (Endpoints), manual (ManualEndpoints) or the user
	// model's, which the identity runtime serves (IdentityEndpoints, D50),
	// as a RustEndpoint with its Args struct, its arguments (RustParam),
	// its input (RustInput), its page when it is @paginated (RustPage,
	// D60), its result type and its auth rules. Identity is set when the
	// crate authenticates with the identity runtime. A mounted endpoint
	// whose Behavior is set is a table's behavior operation (D103), which
	// the crate's handler runs through the behaviors' core: no namespace
	// trait has a method for it, so nothing calls it in-process.
	// RustAPIOf returns it.
	RustAPI      = rustrestgen.APIOutput
	RustEndpoint = rustrestgen.EndpointInfo
	RustParam    = rustrestgen.ParamInfo
	RustInput    = rustrestgen.InputInfo
	RustPage     = rustrestgen.PageInfo

	// The auth provider seam (docs/extension-model.md section 8). An
	// extension registers one with Registry.RegisterAuthProvider; the api
	// generator renders with the one Naming.AuthProvider names.
	AuthProvider = registry.AuthProvider
	AuthModel    = registry.AuthModel
	// UserModel is AuthModel.User: the user model (D50) the upstream
	// schema declares by its User trait, found whatever its table is
	// named.
	UserModel = registry.UserModel

	// What an AuthProvider's methods receive and return: the per-endpoint
	// record Endpoint fills, the module-level output Files and
	// OpenAPIParameters read, the parameter record inside EndpointInfo, and
	// the whole-file entry Files returns.
	EndpointInfo           = apigen.EndpointInfo
	APIOutput              = apigen.APIOutput
	EndpointParam          = apigen.Param
	ConditionalFile        = codegen.ConditionalFile
	RenderedFile           = apigen.RenderedFile
	TypeScriptAuthProvider = apigen.TypeScriptAuthProvider
	RustAuthProvider       = apigen.RustAuthProvider

	// The stack model's registrations (docs/stack-model.md, section 6): a
	// platform places a deployable kind on a runtime and lowers it to
	// resources, a connector realizes an edge between two platforms, a
	// target bundles a platform per deployable kind with its values
	// schema, resource type schemas and policy rules, a DNS platform holds
	// a domain's records, and a provisioner applies the resource graph.
	PlatformSpec            = registry.PlatformSpec
	PlatformContext         = registry.PlatformContext
	Lowered                 = registry.Lowered
	ConnectorSpec           = registry.ConnectorSpec
	ConnectorContext        = registry.ConnectorContext
	Connected               = registry.Connected
	TargetSpec              = registry.TargetSpec
	PolicyRule              = registry.PolicyRule
	DNSPlatformSpec         = registry.DNSPlatformSpec
	DNSContext              = registry.DNSContext
	NetworkMode             = registry.NetworkMode
	NetworkPlatformSpec     = registry.NetworkPlatformSpec
	NetworkContext          = registry.NetworkContext
	NetworkLowered          = registry.NetworkLowered
	NetworkBootstrapRequest = registry.NetworkBootstrapRequest
	NetworkBootstrapper     = registry.NetworkBootstrapper
	PeerJoinRequest         = registry.PeerJoinRequest
	PeerJoinResult          = registry.PeerJoinResult
	PeerStatus              = registry.PeerStatus
	PeerManager             = registry.PeerManager
	HostDeployRequest       = registry.HostDeployRequest
	HostDeployResult        = registry.HostDeployResult
	HostServiceStatus       = registry.HostServiceStatus
	HostDeployer            = registry.HostDeployer
	OIDCIdentity            = registry.OIDCIdentity
	ProvisionerSpec         = registry.ProvisionerSpec
	Provisioner             = registry.Provisioner
	ProvisionRequest        = registry.ProvisionRequest
	StateBackend            = registry.StateBackend
	PlannedChange           = registry.PlannedChange
	StackEnvironment        = registry.StackEnvironment

	// A Provisioner that is a SecretOutputReader reads a secret output of
	// an applied node, which a bootstrap hands on: the cloudflare target's
	// CI tokens (D64).
	SecretOutputReader = registry.SecretOutputReader

	// The seams the cloud half of the `stack` commands drives
	// (docs/stack-model.md, sections 7.3 and 11): a target's StateStore
	// keeps its provisioner's state backend and each Run's deploy
	// manifest, its SecretStore the values of secrets and platform
	// Credentials, its Bootstrapper prepares a cloud project
	// (BootstrapRequest) and returns the BootstrapValues the core records
	// in the schema (BootstrapResult), its MigrationRunner runs
	// MigrationPlans (MigrationRequest) between the deploy's steps, its
	// ImageBuilder builds a server's or a job's image (BuildRequest)
	// before them, and its JobRunner runs a deployed job once on demand
	// (JobRunRequest, D52).
	Run              = registry.Run
	StateStore       = registry.StateStore
	SecretStore      = registry.SecretStore
	Bootstrapper     = registry.Bootstrapper
	BootstrapRequest = registry.BootstrapRequest
	BootstrapResult  = registry.BootstrapResult
	BootstrapValue   = registry.BootstrapValue
	MigrationRunner  = registry.MigrationRunner
	MigrationRequest = registry.MigrationRequest
	MigrationPlan    = registry.MigrationPlan
	ImageBuilder     = registry.ImageBuilder
	BuildRequest     = registry.BuildRequest
	JobRunner        = registry.JobRunner
	JobRunRequest    = registry.JobRunRequest
	Credential       = registry.Credential

	// A target's MigrationRunner that is a MigrationPreparer readies what
	// its phases need, the runner's image on gcp, before a deploy's first
	// step (D46).
	MigrationPreparer = registry.MigrationPreparer

	// A target's MigrationRunner that is a DeployingMachineMigrations runs
	// superschematic-migrate on the deploying machine, so a generated CI
	// job that deploys a database installs the runner (D64).
	DeployingMachineMigrations = registry.DeployingMachineMigrations

	// A target's MigrationRunner that is a PrivilegelessMigrations grants
	// no roles, so a deploy prepares it only for steps to migrate (D64).
	PrivilegelessMigrations = registry.PrivilegelessMigrations

	// A target's StateStore that is a StateLocker keeps each run's
	// DeployLock beside its manifest, which a deploy and a destroy hold
	// while they run; a lock another holds is refused with a
	// LockHeldError, which wraps ErrLockHeld (D46, amended).
	StateLocker   = registry.StateLocker
	DeployLock    = registry.DeployLock
	LockHeldError = registry.LockHeldError

	// A target's QueueRunner runs an operator's operation on a queue's
	// dead messages in a deployed run (QueueRequest, D68, amended).
	QueueRunner  = registry.QueueRunner
	QueueRequest = registry.QueueRequest

	// A target's SitePublisher puts a site's files and its config for a
	// run where the site's platform serves them (SitePublishRequest, D55).
	SitePublisher      = registry.SitePublisher
	SitePublishRequest = registry.SitePublishRequest

	// A target's BundlePublisher keeps the files of each bundle a deploy
	// builds under their digest, and, as an ArtifactFetcher, writes them
	// back for a deploy that did not build them; a SitePublisher that is an
	// ArtifactFetcher has each site's files placed beside the program too.
	// Its DestroyPreparer readies a run's resources for the destroy (D64).
	BundlePublisher = registry.BundlePublisher
	ArtifactFetcher = registry.ArtifactFetcher
	DestroyPreparer = registry.DestroyPreparer

	// UnrealizableError is a platform's refusal of a deployable it cannot
	// realize, which Unrealizable makes: resolution reports it as
	// unrealizable rather than as a failed lowering (D64).
	UnrealizableError = registry.UnrealizableError

	// BucketCORSRule is one rule of a bucket's `cors` setting, which
	// BucketCORS reads from the settings a bucket platform's schema held
	// to BucketCORSSchema (D148).
	BucketCORSRule = registry.BucketCORSRule

	// The generated CI (docs/stack-model.md, section 11.3, D47): a CI
	// renderer (CIRendererSpec) renders a CIRequest, a stack (CIStack, with
	// its CISites) and its CIEnvironments with the renderer's CIOptions, to
	// CIFiles. A
	// target's CI seam (CIIdentities) gives each environment a CIIdentity
	// per CIRole, a provisioner's spec lists the CLITools a CI job
	// installs, and the request names the release's CIArchive for each
	// platform, which a job that compiles a Go server links, and the
	// CIApps of the services root's other stacks, whose extensions the
	// workflow's binary links (D78).
	CIRendererSpec = registry.CIRendererSpec
	CIRequest      = registry.CIRequest
	CITasksRequest = registry.CITasksRequest
	CIArchive      = registry.CIArchive
	CIApp          = registry.CIApp
	CIStack        = registry.CIStack
	CIQueryService = registry.CIQueryService
	CISite         = registry.CISite
	CIEnvironment  = registry.CIEnvironment
	CIOptions      = registry.CIOptions
	CIFile         = registry.CIFile
	CIIdentities   = registry.CIIdentities
	CIIdentity     = registry.CIIdentity
	CIRole         = registry.CIRole
	CLITool        = registry.CLITool

	Naming             = registry.Naming
	Options            = registry.Options
	Result             = registry.Result
	Outputs            = registry.Outputs
	TargetOutputConfig = registry.TargetOutputConfig
	APIOutputConfig    = registry.APIOutputConfig
)

// The Tasks kind's seams (D203, amended). An input resolver (TaskResolverSpec)
// turns one kind of input into tracked files of a commit, which it reads
// through a TaskTree: it gets a TaskResolveRequest and returns a
// TaskResolution, whose TaskGeneratedPaths are the paths a manifest names and
// the commit does not hold. A resolver that supports task families also
// provides Units, taking a TaskUnitsRequest and returning TaskUnits. A task
// section (TaskSectionSpec) is a part of the task file that one forge owns:
// the core checks it against the section's schemas, hands its Verify a
// TaskSectionRequest, and copies it.
type (
	TaskResolverSpec   = registry.TaskResolverSpec
	TaskResolveRequest = registry.TaskResolveRequest
	TaskResolution     = registry.TaskResolution
	TaskUnitsRequest   = registry.TaskUnitsRequest
	TaskUnit           = registry.TaskUnit
	TaskValue          = registry.TaskValue
	TaskGeneratedPath  = registry.TaskGeneratedPath
	TaskTree           = registry.TaskTree
	TaskTreeEntry      = registry.TaskTreeEntry
	TaskSectionSpec    = registry.TaskSectionSpec
	TaskSectionRequest = registry.TaskSectionRequest
	TaskPathSpec       = registry.TaskPathSpec
)

// TaskEntriesUnder returns the entries of a tree's sorted list that are
// dir or sit under it, and MatchTaskPaths the paths of a tree's entries a
// pattern covers; see internal/registry. A resolver reads a commit with
// them.
func TaskEntriesUnder(entries []TaskTreeEntry, dir string) []TaskTreeEntry {
	return registry.TaskEntriesUnder(entries, dir)
}

// MatchTaskPaths returns the paths of the tree's entries that pattern
// covers.
func MatchTaskPaths(tree TaskTree, pattern string) []string {
	return registry.MatchTaskPaths(tree, pattern)
}

const (
	TargetType         = registry.TargetType
	TargetField        = registry.TargetField
	TargetOperationSet = registry.TargetOperationSet
	TargetOperation    = registry.TargetOperation

	LangGo         = registry.LangGo
	LangTypeScript = registry.LangTypeScript
	LangPython     = registry.LangPython
	LangRust       = registry.LangRust

	APILanguageGo         = registry.APILanguageGo
	APILanguageRust       = registry.APILanguageRust
	APILanguageTypeScript = registry.APILanguageTypeScript
	APIProtocolREST       = registry.APIProtocolREST

	// BucketCORSSchema is the JSON Schema of a bucket's `cors` setting,
	// which a bucket platform's settings schema holds under `cors`, and
	// BucketCORSMaxAgeSeconds the longest a rule's maxAge may be (D148).
	BucketCORSSchema        = registry.BucketCORSSchema
	BucketCORSMaxAgeSeconds = registry.BucketCORSMaxAgeSeconds

	// ImageBaseArg is the build argument a Dockerfile that extends a
	// generated image takes, which names that image (D144): an
	// ImageBuilder passes it when a BuildRequest names one in Extend.
	ImageBaseArg = registry.ImageBaseArg

	// SQLDialectPostgres and SQLDialectSQLite are the SQL dialects a
	// database platform declares.
	SQLDialectPostgres = registry.SQLDialectPostgres
	SQLDialectSQLite   = registry.SQLDialectSQLite

	// NetworkModeSidecar, NetworkModeInContainer, NetworkModeLocal and
	// NetworkModeHost are the private overlay network attachment modes a
	// compute platform or network platform may declare.
	NetworkModeSidecar     = registry.NetworkModeSidecar
	NetworkModeInContainer = registry.NetworkModeInContainer
	NetworkModeLocal       = registry.NetworkModeLocal
	NetworkModeHost        = registry.NetworkModeHost

	// CIPlanner and CIDeployer are the roles a CI job signs in as;
	// PackageManagerBun and PackageManagerNPM the package managers a
	// CIStack names; DefaultCIBranch the branch CIOptions default to;
	// CIRustCodegenLLVM and CIRustCodegenCranelift the values of
	// CIOptions.RustCodegen.
	CIPlanner              = registry.CIPlanner
	CIDeployer             = registry.CIDeployer
	PackageManagerBun      = registry.PackageManagerBun
	PackageManagerNPM      = registry.PackageManagerNPM
	DefaultCIBranch        = registry.DefaultCIBranch
	CIRustCodegenLLVM      = registry.CIRustCodegenLLVM
	CIRustCodegenCranelift = registry.CIRustCodegenCranelift

	// OpenAPIDocsKey is the vendor-extension key an operation's @docs record
	// is written under in the OpenAPI document; an OpenAPIHook renames it.
	OpenAPIDocsKey = apigen.OpenAPIDocsKey

	// OpenAPIReferenceKey, OpenAPISearchKey and OpenAPISortKey are the
	// vendor-extension keys a value's reference (D61), a search argument's
	// mark (D62) and a sort argument's mark (D60, amended) are written
	// under in the OpenAPI document; an OpenAPIHook renames them.
	OpenAPIReferenceKey = apigen.OpenAPIReferenceKey
	OpenAPISearchKey    = apigen.OpenAPISearchKey
	OpenAPISortKey      = apigen.OpenAPISortKey

	// DefaultToolScalarKey, DefaultToolReferenceKey, DefaultToolSearchKey,
	// DefaultToolSortKey and DefaultToolGuidanceKey are the vendor keys the
	// SDK tool documents carry unless a ToolHook renames them.
	DefaultToolScalarKey    = apigen.DefaultToolScalarKey
	DefaultToolReferenceKey = apigen.DefaultToolReferenceKey
	DefaultToolSearchKey    = apigen.DefaultToolSearchKey
	DefaultToolSortKey      = apigen.DefaultToolSortKey
	DefaultToolGuidanceKey  = apigen.DefaultToolGuidanceKey

	// DefaultToolInvocationKey, ToolInvocationAuto and ToolInvocationAsk
	// are the core's invocation policy: the key, its values, and (auto)
	// the default.
	DefaultToolInvocationKey = apigen.DefaultToolInvocationKey
	ToolInvocationAuto       = apigen.ToolInvocationAuto
	ToolInvocationAsk        = apigen.ToolInvocationAsk
)

// ErrNoManifest is what a StateStore's ReadManifest wraps for a run that
// was never deployed; ErrSecretNotCreated is what a SecretStore's Set
// wraps when the secret's storage does not exist yet; ErrLockHeld is what
// a LockHeldError wraps.
var (
	ErrNoManifest       = registry.ErrNoManifest
	ErrSecretNotCreated = registry.ErrSecretNotCreated
	ErrLockHeld         = registry.ErrLockHeld
)

// Unrealizable returns the error a platform's Lower returns for a
// deployable it cannot realize, such as a name its provider refuses, whose
// reason is the format applied to args (D64).
func Unrealizable(format string, args ...any) error { return registry.Unrealizable(format, args...) }

// BucketCORS reads the `cors` rules of a bucket's settings, and refuses a
// rule that admits PUT from any origin (D148).
func BucketCORS(bucket string, settings map[string]any) ([]BucketCORSRule, error) {
	return registry.BucketCORS(bucket, settings)
}

// CheckWorkerTick checks a worker's fallback tick duration in every form.
func CheckWorkerTick(tick string) error { return registry.CheckWorkerTick(tick) }

// WorkerTick parses a worker's fallback tick duration into its length in
// seconds and the evenly spaced five-field UTC cron schedule that runs it.
func WorkerTick(tick string) (int, string, error) { return registry.WorkerTick(tick) }

// WorkerTickCron converts a worker's fallback tick in seconds to its short
// duration label ("1m", "15m", "1h") and five-field UTC cron expression.
func WorkerTickCron(seconds int) (string, string, error) { return registry.WorkerTickCron(seconds) }

// DefaultToolInvocationPolicy returns the core's invocation policy:
// invocationPolicy, auto or ask, auto by default.
func DefaultToolInvocationPolicy() ToolInvocationPolicy { return apigen.DefaultToolInvocationPolicy() }

// New returns a registry with the core kinds and decorators registered; see
// internal/registry.New. Core generators are not included: call RegisterCore
// before Use and Finalize (the assembly sequence in docs/extension-model.md
// section 3.2).
func New(n Naming) *Registry { return registry.New(n) }

// RegisterCore adds the core generators and build-all hooks whose closures
// live in internal/generator; see internal/generator.RegisterCore.
func RegisterCore(reg *Registry) error { return generator.RegisterCore(reg) }

// Assemble runs the whole sequence: New, RegisterCore, Use(exts...), the
// project's own behaviors, Finalize. It is what a superschematic binary
// calls once per process. The project's behaviors are those the directory
// its naming file names declares (behaviors, D103's step 5): each class
// of its *.behavior.ts files and each declaration its *.behavior.json and
// *.behavior.yaml files hold, registered under its name's prefix
// (internal/loader/projectbehaviors).
func Assemble(n Naming, exts ...Extension) (*Registry, error) {
	reg := registry.New(n)
	if err := generator.RegisterCore(reg); err != nil {
		return nil, err
	}
	if err := reg.Use(exts...); err != nil {
		return nil, err
	}
	if dir := n.BehaviorsDir(); dir != "" {
		specs, err := projectbehaviors.Specs(dir, reg)
		if err != nil {
			return nil, err
		}
		for _, spec := range specs {
			if err := reg.RegisterBehavior(spec); err != nil {
				return nil, err
			}
		}
	}
	// The task sections the naming file registers as data (D203): a forge
	// with no extension names the JSON Schemas of its section's two parts.
	for _, name := range slices.Sorted(maps.Keys(n.Tasks.Sections)) {
		file, task, loaded := n.Tasks.Sections[name].Schemas()
		if !loaded {
			return nil, fmt.Errorf("registry: [tasks.sections.%s] names schema files, and this naming was read from no file to find them beside", name)
		}
		if err := reg.RegisterTaskSection(TaskSectionSpec{Name: name, File: file, Task: task}); err != nil {
			return nil, err
		}
	}
	if err := reg.Finalize(); err != nil {
		return nil, err
	}
	return reg, nil
}

// DefaultNaming is the core's naming, the value used when no
// superschematic.toml is found; see internal/generator/naming.Default.
func DefaultNaming() Naming { return naming.Default() }

// LoadNaming reads <schemasRoot>/superschematic.toml, falling back to
// DefaultNaming when the file is absent; see internal/generator/naming.Load.
func LoadNaming(schemasRoot string) (Naming, error) { return naming.Load(schemasRoot) }

// ParseNaming decodes superschematic.toml bytes; name labels errors.
func ParseNaming(data []byte, name string) (Naming, error) { return naming.Parse(data, name) }

// DecodeArgs decodes a decorator's single argument into v; see
// internal/registry.DecodeArgs.
func DecodeArgs(args []any, v any) error { return registry.DecodeArgs(args, v) }

// DecodeClassRef decodes a class reference, a whole decorator argument or a
// value inside one, into the class's declared name; see
// internal/registry.DecodeClassRef.
func DecodeClassRef(v any) (string, error) { return registry.DecodeClassRef(v) }

// ClassRefSchema is the JSON Schema of a class reference, for a
// DecoratorSpec's Args to use wherever its argument takes a class; see
// internal/registry.ClassRefSchema.
var ClassRefSchema = registry.ClassRefSchema

// ArgErrorf reports a bad decorator argument by index; see
// internal/registry.ArgErrorf.
func ArgErrorf(index int, format string, a ...any) error {
	return registry.ArgErrorf(index, format, a...)
}

// ParseOutputs parses a schema config's outputs block against reg; see
// internal/registry.ParseOutputs.
func ParseOutputs(raw map[string]any, reg *Registry) (*Outputs, error) {
	return registry.ParseOutputs(raw, reg)
}

// DecodeOutput decodes one outputs section into v; see
// internal/registry.DecodeOutput.
func DecodeOutput(o *Outputs, key string, v any) error { return registry.DecodeOutput(o, key, v) }

// CoreScalars is the catalog of the scalar package the engine links, the one
// Registry.Scalars returns when no extension called RegisterScalars; see
// internal/registry.CoreScalars.
func CoreScalars() ScalarCatalog { return registry.CoreScalars() }

// ScalarCatalogOf wraps a scalar metadata map as a ScalarCatalog; see
// internal/registry.ScalarCatalogOf.
func ScalarCatalogOf(rows map[string]*scalars.ScalarMetadata) ScalarCatalog {
	return registry.ScalarCatalogOf(rows)
}

// ScalarCatalogWithUploads declares file-upload metadata on scalars of
// catalog; see internal/registry.ScalarCatalogWithUploads.
func ScalarCatalogWithUploads(catalog ScalarCatalog, uploads map[string]ScalarUpload) (UploadCatalog, error) {
	return registry.ScalarCatalogWithUploads(catalog, uploads)
}

// ScalarCatalogWithRawBodyChecks declares raw-body checks on scalars of
// catalog; see internal/registry.ScalarCatalogWithRawBodyChecks.
func ScalarCatalogWithRawBodyChecks(catalog ScalarCatalog, checks map[string]ScalarRawBodyCheck) (RawBodyCheckCatalog, error) {
	return registry.ScalarCatalogWithRawBodyChecks(catalog, checks)
}

// ScalarCatalogWithNpmPackages names the npm package that exports each
// namespace of packages, keyed by namespace ({"Acme": "@acme/schema"}); see
// internal/registry.ScalarCatalogWithNpmPackages.
func ScalarCatalogWithNpmPackages(catalog ScalarCatalog, packages map[string]string) (NpmPackageCatalog, error) {
	return registry.ScalarCatalogWithNpmPackages(catalog, packages)
}

// EnvConfigOf resolves schema's @envVars contract under the default naming
// with no dependency schemas, for extensions and tests that hold an IR but
// no run; see internal/generator/envgen.Generate. (nil, nil) when the schema
// declares no @envVars type.
func EnvConfigOf(schema *ir.Schema, schemaName string) (*EnvConfig, error) {
	return envgen.Generate(schema, schemaName)
}

// RustAPIOf is the Rust REST API crate the api generator writes for the
// service c generates, as the generator builds it; (nil, nil) for a schema
// without operations. It does not read the outputs block: an extension
// that writes Rust beside the crate checks that the service's API language
// is Rust. See internal/generator.RustAPIOf.
func RustAPIOf(c GenerateContext) (*RustAPI, error) { return generator.RustAPIOf(c) }

// RustAPIOfService is the Rust REST API crate the api generator writes for
// service, a dependency of the service c generates, as that service's own
// build makes it; (nil, nil) when its config generates no API server, its
// server is not Rust, or it has no operations. An extension that calls the
// dependency's crate in-process reads its operations here. See
// internal/generator.RustAPIOfService.
func RustAPIOfService(c GenerateContext, service string) (*RustAPI, error) {
	return generator.RustAPIOfService(c, service)
}

// APIDir is the directory the api generator writes service's server to
// under outputRoot, the Rust crate's directory for a Rust API; see
// internal/generator.APIDir.
func APIDir(outputRoot, service string) string { return generator.APIDir(outputRoot, service) }

// TypesDir is the directory the types generator writes service's types in
// lang ("go", "typescript", "rust", ...) to under outputRoot; see
// internal/generator.TypesDir.
func TypesDir(outputRoot, lang, service string) string {
	return generator.TypesDir(outputRoot, lang, service)
}

// RustIdentifier is name as a snake_case Rust identifier, a keyword
// escaped, or fallback when nothing is left: how the Rust server and SDK
// name an argument's field; see internal/generator/rustutil.Identifier.
func RustIdentifier(name, fallback string) string { return rustutil.Identifier(name, fallback) }

// GoPublicIdentifier converts an arbitrary handle into an exported Go
// identifier, the way the core generators name generated constants; see
// internal/generator/goutil.GoPublicIdentifier.
func GoPublicIdentifier(value string) string { return goutil.GoPublicIdentifier(value) }

// AuthSnippets names the hook points an AuthProvider's templates must
// define; see internal/generator/apigen.AuthSnippets.
var AuthSnippets = apigen.AuthSnippets

// HasTable reports whether upstream declares a DB table named name carrying
// every field in fields, for a store of the provider's own; see
// internal/generator/apigen.HasTable. The user model's tables are found by
// their traits instead (AnalyzeSessionStores).
func HasTable(upstream *ir.Schema, name string, fields ...string) bool {
	return apigen.HasTable(upstream, name, fields...)
}

// AnalyzeSessionStores is the core half of AuthProvider.Analyze: the user
// model the upstream schema declares by its User and UserRole traits (D50),
// which the identity runtime authenticates with; see
// internal/generator/apigen.AnalyzeSessionStores.
func AnalyzeSessionStores(upstream *ir.Schema) AuthModel {
	return apigen.AnalyzeSessionStores(upstream)
}

// AuthSnippetFunc parses provider's templates and returns the renderer the
// core templates call through authSnippet, or an error naming the first
// missing snippet. Providers test themselves with it; see
// internal/generator/apigen.AuthSnippetFunc.
func AuthSnippetFunc(provider AuthProvider) (func(name string, data any) (string, error), error) {
	return apigen.AuthSnippetFunc(provider)
}
