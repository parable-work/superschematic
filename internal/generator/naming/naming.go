// Package naming holds every package, module and crate name the generators
// stamp into their output. The values come from superschematic.toml at the
// schemas root; a missing file yields Default(), the superschematic and
// superscalar coordinates, so a tree with no file builds against the
// published modules.
//
// Structural suffixes (-types, -sdk, -api, the types/go and sdk/go subpaths)
// are not configurable: they describe the artifact kind and mirror the dist/
// layout in generator/paths.go. Only the organisation-specific prefixes,
// scopes and runtime coordinates live here.
//
// The same file carries [extension.<name>] tables for registered extensions.
// The loader keeps them undecoded (Naming.Extensions, ExtensionConfig) and
// rejects any other unknown top-level key.
//
// A downstream distribution that keeps older package names (a fork, or an
// extension that re-exports the authoring packages under its own scope)
// declares every name it needs in its own superschematic.toml; nothing in
// the generators carries a literal.
package naming

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"

	ir "github.com/parable-work/superschematic/ir"
)

// FileName is the configuration file read from the schemas root.
const FileName = "superschematic.toml"

// Naming is the set of names generated artifacts carry. Every field has a
// default; an empty field in a loaded file keeps the default.
type Naming struct {
	// GoModuleRoot prefixes every generated Go module path:
	// <root>/types/go/<name>, <root>/orm/<name>, <root>/api/<name>,
	// <root>/sdk/go/<name>.
	GoModuleRoot string `toml:"go_module_root"`

	// NpmScope is the npm scope of generated TypeScript packages and of the
	// service authoring packages schemas import from each other:
	// <scope>/<name>-types, <scope>/<name>-sdk, <scope>/<name>-api,
	// <scope>/<name>.
	NpmScope string `toml:"npm_scope"`

	// PythonTypesModulePrefix prefixes generated Python type modules:
	// <prefix><stem>, where stem is the schema name with '-' folded to '_'.
	PythonTypesModulePrefix string `toml:"python_types_module_prefix"`

	// PythonSDKModulePrefix and PythonSDKModuleSuffix wrap the schema stem
	// for generated Python SDK modules: <prefix><stem><suffix>.
	PythonSDKModulePrefix string `toml:"python_sdk_module_prefix"`
	PythonSDKModuleSuffix string `toml:"python_sdk_module_suffix"`

	// RustCratePrefix prefixes generated crates: <prefix><name>-types,
	// <prefix><name>-sdk, <prefix><name>-api, <prefix><name>-rules.
	RustCratePrefix string `toml:"rust_crate_prefix"`

	// Scalar library coordinates, one per target language.
	ScalarGoModule     string `toml:"scalar_go_module"`
	ScalarNpmPackage   string `toml:"scalar_npm_package"`
	ScalarPyPIDist     string `toml:"scalar_pypi_dist"`
	ScalarPythonModule string `toml:"scalar_python_module"`
	ScalarRustCrate    string `toml:"scalar_rust_crate"`

	// ScalarRustRegistry is the Rust expression a generated validator
	// reads the scalar registry from, of type `&'static Registry` of the
	// scalar crate. Unset, it is the crate's builtin registry
	// (`<scalar crate>::Registry::builtin()`); a scalar crate that adds
	// its own scalars names the function that returns the assembled one,
	// so their values are not refused as unknown scalars.
	ScalarRustRegistry string `toml:"scalar_rust_registry"`

	// Runtime module coordinates the generated Go modules require.
	SchemaIRGoModule      string `toml:"schema_ir_go_module"`
	SchemaRuntimeGoModule string `toml:"schema_runtime_go_module"`
	HTTPRuntimeGoModule   string `toml:"http_runtime_go_module"`
	HTTPRuntimeRustCrate  string `toml:"http_runtime_rust_crate"`
	PtrGoModule           string `toml:"ptr_go_module"`

	// SchemaRuntimeRustCrate is the crate a generated Rust types crate's
	// validators call: the error map, the JSON type checks and compiled
	// patterns.
	SchemaRuntimeRustCrate string `toml:"schema_runtime_rust_crate"`

	// VersionGraphGoModule is the Go binding of the version-graph core
	// (D17), which a generated ORM imports when its schema declares a
	// graph. It links the core's static archive through cgo.
	VersionGraphGoModule string `toml:"versiongraph_go_module"`

	// RulesGoModule is the Go binding and adapter of the behaviors' core
	// (D103), which a generated Go ORM requires when its schema has a
	// table whose fields are behaviors: its repositories run their writes
	// and each use's operations through the core. It links the core's
	// static archive through cgo.
	RulesGoModule string `toml:"rules_go_module"`

	// FormulasGoModule is the Go formula evaluator (#1314), which a
	// generated Go server, job or worker requires when its database has a
	// formula that gives its source: it settles such formulas with it. The
	// module is pure Go.
	FormulasGoModule string `toml:"formulas_go_module"`

	// VersionGraphRustCrate is the Rust engine of the version graph (D19),
	// which a generated Rust types crate depends on when its schema
	// declares a graph: its typed facade runs on the engine.
	VersionGraphRustCrate string `toml:"versiongraph_rust_crate"`

	// HTTPRuntimeNpmPackage is the npm package the generated TypeScript
	// API router imports its request pipeline from.
	HTTPRuntimeNpmPackage string `toml:"http_runtime_npm_package"`

	// VersionGraphNpmPackage is the TypeScript version-graph runtime (D19):
	// the engine, its Postgres adapter and the facade base the generated
	// TypeScript types import when their schema declares a graph.
	VersionGraphNpmPackage string `toml:"versiongraph_npm_package"`

	// RulesNpmPackage is the behaviors' core built for WebAssembly (D103):
	// the generated TypeScript repositories of a database whose tables'
	// fields are behaviors import its initSync and pass the core to the
	// HTTP runtime's adapter.
	RulesNpmPackage string `toml:"rules_npm_package"`

	// FormulasNpmPackage is the formula evaluator (#1314), which runs a
	// Formulas field's source in a sandbox: a generated TypeScript server
	// whose database has a table with such a field depends on it, makes
	// the evaluator and passes it to the repositories it opens, which
	// settle the field in the write's transaction.
	FormulasNpmPackage string `toml:"formulas_npm_package"`

	// VersionGraphPyPIDist and VersionGraphPythonModule are the Python
	// version-graph runtime (D19): the engine, its Postgres adapter and the
	// facade base, which the generated Python types depend on and import
	// when their schema declares a graph.
	VersionGraphPyPIDist     string `toml:"versiongraph_pypi_dist"`
	VersionGraphPythonModule string `toml:"versiongraph_python_module"`

	// SchemaLanguage is how generated readmes and the schema-file JSON
	// Schema name the schema language ("generated from <SchemaLanguage>
	// definitions").
	SchemaLanguage string `toml:"schema_language"`

	// PackageAuthor is the author field generated package manifests carry
	// (package.json, pyproject.toml, setup.py).
	PackageAuthor string `toml:"package_author"`

	// MetaSchemaURLPrefix prefixes the $id of the JSON Schemas the tool
	// emits and validates against (the schema-file document schema).
	MetaSchemaURLPrefix string `toml:"meta_schema_url_prefix"`

	// MetadataKeyPrefix prefixes every key of the metadata the generated
	// projection Arrow schemas carry (<prefix>scalar.canonical_name,
	// <prefix>projection.settings, ...), so the keys land in the namespace
	// the schemas' readers expect.
	MetadataKeyPrefix string `toml:"metadata_key_prefix"`

	// VendorExtensionPrefix prefixes the vendor-extension keys written into
	// generated OpenAPI documents (<prefix>-docs, <prefix>-reference,
	// <prefix>-search, <prefix>-sort), SDK and MCP tool documents
	// (<prefix>-scalar, <prefix>-reference, <prefix>-search, <prefix>-sort),
	// and values-schema.json (<prefix>). OpenAPIHook and ToolHook still run
	// after prefix seeding and take precedence when they rename a key.
	VendorExtensionPrefix string `toml:"vendor_extension_prefix"`

	// IdentityPermissionPrefix prefixes the permissions the user model's
	// administration routes need (D50): <prefix>.users.read,
	// <prefix>.users.write, <prefix>.roles.read and <prefix>.roles.write.
	// It takes a permission's form, dotted segments of letters, digits, _
	// and -, so each of the four is a permission a role can hold.
	IdentityPermissionPrefix string `toml:"identity_permission_prefix"`

	// HistoryActorSetting names the transaction-local Postgres setting the
	// history trigger of a versioned table reads a hard delete's actor from:
	// the tombstone's image carries it in deleted_by (or updated_by), and
	// generated hard deletes set it from the context user for the statement.
	// It is a custom setting, so it needs a dot: "<prefix>.<name>".
	HistoryActorSetting string `toml:"history_actor_setting"`

	// ScalarJSDocTag names the JSDoc tag the generated TypeScript types
	// write above every scalar-typed field, followed by the scalar's
	// canonical name: "scalar" gives `/** @scalar Contact.Email */`. A tool
	// that reads the declaration files finds each field's scalar through it.
	// Empty, the default, writes no tag line; unlike the other keys it has
	// no fallback, so leaving it out is the way to turn the line off.
	ScalarJSDocTag string `toml:"scalar_jsdoc_tag"`

	// ModelInputSchemaBudget turns on the schema a model is shown for each
	// visible MCP tool in tools/schema.json (modelInputSchema, and
	// modelInputSchemaFull when it abbreviates a shape): the parameters
	// with a shape used twice or more written once under $defs, the
	// descriptions that only restate a name left out, and no vendor keys.
	// When a tool's definition (its handle, description and guidance, and
	// that schema, as compact JSON) is longer than this many characters,
	// the named shapes that carry the most are cut to a stub until it fits.
	// The parameters stay the contract a server validates. 0, the default,
	// writes neither key.
	ModelInputSchemaBudget int `toml:"model_input_schema_budget"`

	// ToolAnyJSONNull is "nullable" (default) or "always": when the type
	// list the SDK tool documents write for an argument property of the
	// internal `any` type (Generic.JSON) holds null. "nullable" is the
	// core's (D14, amended): the five other JSON types, and null only for
	// a nullable property, as for any other type. "always" writes all six
	// for every one, nullable or not, in the parameters and the
	// model-facing schema, for a server whose argument checks expect that
	// list.
	ToolAnyJSONNull string `toml:"tool_any_json_null"`

	// AuthoringPackages lists the npm packages whose exports the TypeScript
	// frontend treats as toolchain: decorators and type wrappers must
	// resolve from one of them, and the per-kind import rules apply to
	// them. OrDefault always adds ScalarNpmPackage so a fork that renames
	// the scalar package keeps it in scope.
	AuthoringPackages []string `toml:"authoring_packages"`

	// PackageAliases maps an import specifier a schema may write to the
	// authoring package that declares the symbols it re-exports, for a
	// distribution that publishes the core packages under its own names
	// (["@acme/db"] = "@superschematic/db"). The loader resolves symbols to
	// their declaring package, so the map is what lets the per-kind import
	// rules, the writer and the diagnostics speak the author's spelling.
	// Absent, every specifier is its own declaring package.
	PackageAliases map[string]string `toml:"package_aliases"`

	// AuthProvider names the registered auth provider the api generator
	// renders with. The core registers "session"; an extension that
	// registers another provider names it here.
	AuthProvider string `toml:"auth_provider"`

	// Extensions holds every [extension.<name>] table verbatim. Nothing in
	// the core reads them; Registry.ExtensionConfig(name) hands each table to
	// the extension that owns it, which validates its own keys. Nil when the
	// file declares none.
	Extensions map[string]map[string]any `toml:"extension"`

	// Cache is the [cache] table: where build-all keeps its entries and
	// which files outside the schema tree feed every cache key.
	Cache CacheConfig `toml:"cache"`

	// Paths is the [paths] table: in-tree locations generated modules point
	// replace directives at.
	Paths PathsConfig `toml:"paths"`

	// Deps is the [deps] table: where build-all also writes the dependency
	// graph of the generated packages.
	Deps DepsConfig `toml:"deps"`

	// DerivedFields is the [derived_fields] table: how the config fields
	// an API's edges derive are named.
	DerivedFields DerivedFieldsConfig `toml:"derived_fields"`

	// ImplementationPaths is the [implementation_paths] table: where each
	// API service's implementation lives, per language.
	ImplementationPaths ImplementationPathsConfig `toml:"implementation_paths"`

	// SQL is the [sql] table: what the generated DDL adds to a column
	// beyond its type, and the text of the errors its triggers raise.
	SQL SQLConfig `toml:"sql"`

	// Go is the [go] table: shapes of the generated Go types and ORM that
	// a project whose Go code another compiler's output shaped can set.
	Go GoConfig `toml:"go"`
	// Rust is the [rust] table: shapes of the generated Rust types and env
	// loader that a project whose Rust code another compiler's output
	// shaped can set.
	Rust RustConfig `toml:"rust"`
	// GoAPI is the [go_api] table: how the generated Go API routers answer
	// a request they refuse, and the symbols they write beside the routes.
	GoAPI GoAPIConfig `toml:"go_api"`
	// RustAPI is the [rust_api] table: how the generated Rust API routers
	// read a request's input.
	RustAPI RustAPIConfig `toml:"rust_api"`
	// TypeScript is the [typescript] table: shapes of the generated
	// TypeScript types package that a project whose TypeScript code
	// another compiler's output shaped can set.
	TypeScript TypeScriptConfig `toml:"typescript"`
	// Python is the [python] table: shapes of the generated Python types
	// package that a project whose Python code another compiler's output
	// shaped can set.
	Python PythonConfig `toml:"python"`

	// TypeComments is how the TypeScript reader reads the comment of a
	// declaration: a class, an interface, a type alias or an enum.
	// "attached" (default) reads the comments no blank line parts from
	// it, without the rules and banners that mark a file's sections
	// (D100). "leading" reads every comment above it, up to the previous
	// token, as written. A member's comment is read as "attached" says
	// under either value. Every output that carries a comment, a table's
	// COMMENT among them, carries what the reader reads.
	TypeComments string `toml:"type_comments"`

	// PrivateRemarks is "keep" (default) or "drop". "drop" leaves each
	// @privateRemarks section out of every comment the TypeScript reader
	// reads, as TSDoc leaves it out of the published docs: from the tag's
	// line to the next block tag or the end of the comment.
	PrivateRemarks string `toml:"private_remarks"`

	// ValuesSchemaWithoutEnvVars is "write" (default) or "skip": whether
	// a service that declares no @envVars class still writes
	// values-schema.json when it has variables to list, the fields its
	// edges derive, its callers field or its client versions. "skip"
	// writes the file only for a service with an @envVars class of its
	// own, and removes one an earlier build left. The loaders do not
	// change.
	ValuesSchemaWithoutEnvVars string `toml:"values_schema_without_env_vars"`

	// Behaviors is the directory of the project's own behaviors (D103's
	// step 5), relative to the schemas root: the classes of its
	// *.behavior.ts files, read by the TypeScript reader through the
	// tsconfig.json beside them, and the declarations its *.behavior.json
	// and *.behavior.yaml files hold as data. Each is named <prefix>.<Name>,
	// and every command registers them before it reads a schema, so a table
	// implements one as it implements the core's. Empty, the project
	// declares none.
	Behaviors string `toml:"behaviors"`

	// Tasks is the [tasks] table: the task sections the project registers
	// as data (D203).
	Tasks TasksConfig `toml:"tasks"`

	// Imports is the [imports.<alias>] table: external Superschematic
	// repositories or published Schema Bundles this schemas root imports
	// services, types, SDKs, or task sections from.
	Imports map[string]ImportConfig `toml:"imports"`

	// dir is the directory the file this naming was read from sits in,
	// the schemas root, which Behaviors and relative import paths resolve
	// against; empty for the defaults.
	dir string
}

// LocalOverridesFileName is the optional gitignored override file beside
// superschematic.toml that redirects [imports.<alias>] to local checkouts
// during cross-repo development.
const LocalOverridesFileName = "superschematic.local.toml"

// ImportConfig is one [imports.<alias>] table in superschematic.toml.
// Exactly one transport is set:
//   - OCI bundle: oci + (tag and/or digest)
//   - Git repository: git + rev (+ optional schemas subdirectory, default "schemas")
//   - Local path: path (relative to schemas root or absolute when overridden)
type ImportConfig struct {
	// OCI is an OCI registry artifact reference (for example
	// "oci://us-east1-docker.pkg.dev/acme-org/schemas/pods").
	OCI string `toml:"oci"`
	// Tag is the OCI tag to resolve when Digest is unset or as a label beside Digest.
	Tag string `toml:"tag"`
	// Digest pins an OCI manifest digest ("sha256:...").
	Digest string `toml:"digest"`

	// Git is a git repository URL to fetch a pinned commit from.
	Git string `toml:"git"`
	// Rev is the git commit SHA (or ref pinned in superschematic.lock) to check out.
	Rev string `toml:"rev"`
	// Schemas is the path to the schemas root inside the git repo (default "schemas").
	Schemas string `toml:"schemas"`

	// Path is a local filesystem path to either a schemas root directory or a
	// schema bundle directory/archive.
	Path string `toml:"path"`
}

// Kind returns "oci", "git", "path", or "" if unset/ambiguous.
func (c ImportConfig) Kind() string {
	n := 0
	kind := ""
	if c.OCI != "" {
		n++
		kind = "oci"
	}
	if c.Git != "" {
		n++
		kind = "git"
	}
	if c.Path != "" {
		n++
		kind = "path"
	}
	if n != 1 {
		return ""
	}
	return kind
}

// SchemasSubdir returns the schemas subdirectory within a git checkout,
// defaulting to "schemas".
func (c ImportConfig) SchemasSubdir() string {
	if c.Schemas == "" {
		return "schemas"
	}
	return c.Schemas
}

// EnvOverrideKey returns the environment variable name that overrides the
// import alias to a local path: SUPERSCHEMATIC_IMPORT_<UPPER_SNAKE_ALIAS>.
func ImportEnvOverrideKey(alias string) string {
	return "SUPERSCHEMATIC_IMPORT_" + strings.ToUpper(strings.ReplaceAll(alias, "-", "_"))
}

// Dir returns the schemas root directory the naming file was loaded from, or
// "" for Default() or Parse().
func (n Naming) Dir() string {
	return n.dir
}

var importAliasRE = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)

func checkImports(imports map[string]ImportConfig) error {
	for _, alias := range slices.Sorted(maps.Keys(imports)) {
		if !importAliasRE.MatchString(alias) {
			return fmt.Errorf("[imports.%s]: an import alias is lowercase words joined by hyphens", alias)
		}
		cfg := imports[alias]
		switch cfg.Kind() {
		case "oci":
			if !strings.HasPrefix(cfg.OCI, "oci://") {
				return fmt.Errorf("[imports.%s]: oci %q must start with \"oci://\"", alias, cfg.OCI)
			}
			if cfg.Tag == "" && cfg.Digest == "" {
				return fmt.Errorf("[imports.%s]: oci import must set tag or digest", alias)
			}
			if cfg.Digest != "" && !strings.HasPrefix(cfg.Digest, "sha256:") {
				return fmt.Errorf("[imports.%s]: digest %q must start with \"sha256:\"", alias, cfg.Digest)
			}
			if cfg.Rev != "" || cfg.Schemas != "" {
				return fmt.Errorf("[imports.%s]: oci import may not set git keys (rev, schemas)", alias)
			}
		case "git":
			if cfg.Rev == "" {
				return fmt.Errorf("[imports.%s]: git import must set rev", alias)
			}
			if cfg.Schemas != "" {
				if isAbsPath(cfg.Schemas) || strings.Contains(cfg.Schemas, `\`) || filepath.ToSlash(filepath.Clean(cfg.Schemas)) != cfg.Schemas || cfg.Schemas == ".." || strings.HasPrefix(cfg.Schemas, "../") {
					return fmt.Errorf("[imports.%s]: schemas %q must be a clean relative path inside the repository", alias, cfg.Schemas)
				}
			}
			if cfg.Tag != "" || cfg.Digest != "" {
				return fmt.Errorf("[imports.%s]: git import may not set oci keys (tag, digest)", alias)
			}
		case "path":
			if strings.Contains(cfg.Path, `\`) {
				return fmt.Errorf("[imports.%s]: path %q must use forward slashes", alias, cfg.Path)
			}
			if cfg.Tag != "" || cfg.Digest != "" || cfg.Rev != "" || cfg.Schemas != "" {
				return fmt.Errorf("[imports.%s]: path import may not set oci or git keys", alias)
			}
		default:
			return fmt.Errorf("[imports.%s]: set exactly one of oci, git, or path", alias)
		}
	}
	return nil
}

// LocalOverrides holds optional local overrides from superschematic.local.toml.
type LocalOverrides struct {
	Imports map[string]ImportConfig `toml:"imports"`
}

// ApplyLocalOverrides applies overrides from <schemasRoot>/superschematic.local.toml
// and SUPERSCHEMATIC_IMPORT_<ALIAS> environment variables to n.Imports.
func (n *Naming) ApplyLocalOverrides(schemasRoot string) error {
	if len(n.Imports) == 0 {
		return nil
	}
	if schemasRoot != "" {
		localPath := filepath.Join(schemasRoot, LocalOverridesFileName)
		if data, err := os.ReadFile(localPath); err == nil {
			var ov LocalOverrides
			md, err := toml.Decode(string(data), &ov)
			if err != nil {
				return fmt.Errorf("naming: parse %s: %w", localPath, err)
			}
			if len(md.Undecoded()) > 0 {
				var keys []string
				for _, k := range md.Undecoded() {
					keys = append(keys, k.String())
				}
				return fmt.Errorf("naming: %s: unknown keys: %s", localPath, strings.Join(keys, ", "))
			}
			for _, alias := range slices.Sorted(maps.Keys(ov.Imports)) {
				if _, declared := n.Imports[alias]; !declared {
					return fmt.Errorf("naming: %s: [imports.%s] overrides an alias not declared in %s", localPath, alias, FileName)
				}
				n.Imports[alias] = ov.Imports[alias]
			}
			if err := checkImports(n.Imports); err != nil {
				return fmt.Errorf("naming: %s: %w", localPath, err)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("naming: read %s: %w", localPath, err)
		}
	}
	for _, alias := range slices.Sorted(maps.Keys(n.Imports)) {
		if envPath := strings.TrimSpace(os.Getenv(ImportEnvOverrideKey(alias))); envPath != "" {
			n.Imports[alias] = ImportConfig{Path: filepath.ToSlash(envPath)}
		}
	}
	return nil
}

// TasksConfig is the [tasks] table of superschematic.toml.
type TasksConfig struct {
	// Sections registers task sections as data, keyed by the section's
	// name: [tasks.sections.<name>]. A section is a part of a Tasks
	// service's task file that one forge owns and reads; the core checks
	// each part against the section's schema and copies it. A forge with
	// no extension registers its section here, and checks what a JSON
	// Schema cannot say when it reads the file.
	Sections map[string]TaskSectionConfig `toml:"sections"`
}

// TaskSectionConfig is one [tasks.sections.<name>] table: either the JSON
// Schema files of the section's two parts (relative to the schemas root and
// slash-separated), or `from = "<import-alias>"` to load the section directly
// from a declared [imports.<alias>] repository or bundle.
type TaskSectionConfig struct {
	// File is the JSON Schema of the section's part that belongs to the
	// task file, which @tasks holds.
	File string `toml:"file"`
	// Task is the JSON Schema of the section's part of one task, which
	// @task holds.
	Task string `toml:"task"`
	// From names an alias in [imports] whose exported task section of the same
	// name supplies File and Task. Mutually exclusive with File and Task.
	From string `toml:"from"`

	// fileSchema and taskSchema are the files' bytes, read when the naming
	// is read from a file or populated from an imported bundle. They are part
	// of the value, so the build cache, which keys on it, rebuilds a Tasks
	// service when a schema changes.
	fileSchema []byte
	taskSchema []byte
	// fromLoaded marks that an import-backed section's schemas were populated.
	fromLoaded bool
}

// SetSchemas populates the raw JSON Schema bytes for an import-backed section.
func (c *TaskSectionConfig) SetSchemas(file, task []byte) {
	c.fileSchema = slices.Clone(file)
	c.taskSchema = slices.Clone(task)
	c.fromLoaded = true
}

// Schemas returns the bytes of the section's two schema files, nil for a
// part the section does not give. loaded is false for a naming that was
// parsed from bytes and never read from a file (or whose imported section has
// not been resolved yet).
func (c TaskSectionConfig) Schemas() (file, task []byte, loaded bool) {
	if c.From != "" {
		return c.fileSchema, c.taskSchema, c.fromLoaded
	}
	loaded = (c.File == "" || c.fileSchema != nil) && (c.Task == "" || c.taskSchema != nil)
	return c.fileSchema, c.taskSchema, loaded
}

var taskSectionNameRE = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)

// check refuses a section whose name is no section name, that gives
// neither schema nor from, mixes from with file/task, names an undeclared
// import alias, or whose schema is no path under the schemas root.
func (c TasksConfig) check(imports map[string]ImportConfig) error {
	for _, name := range slices.Sorted(maps.Keys(c.Sections)) {
		section := c.Sections[name]
		if !taskSectionNameRE.MatchString(name) {
			return fmt.Errorf("[tasks.sections.%s]: a section's name is lowercase words joined by hyphens", name)
		}
		if section.From != "" {
			if section.File != "" || section.Task != "" {
				return fmt.Errorf("[tasks.sections.%s]: from cannot be combined with file or task", name)
			}
			if _, ok := imports[section.From]; !ok {
				return fmt.Errorf("[tasks.sections.%s]: from %q names no declared [imports.%s]", name, section.From, section.From)
			}
			continue
		}
		if section.File == "" && section.Task == "" {
			return fmt.Errorf("[tasks.sections.%s] names neither file, task, nor from, so the section holds nothing", name)
		}
		for _, part := range []struct {
			key string
			rel string
		}{
			{"file", section.File},
			{"task", section.Task},
		} {
			if part.rel == "" {
				continue
			}
			if isAbsPath(part.rel) || strings.Contains(part.rel, `\`) || filepath.ToSlash(filepath.Clean(part.rel)) != part.rel || part.rel == ".." || strings.HasPrefix(part.rel, "../") {
				return fmt.Errorf("[tasks.sections.%s] %s is %q: it is a JSON Schema file's path under the schemas root, slash-separated", name, part.key, part.rel)
			}
		}
	}
	return nil
}

// load reads each local section's schema files from dir, the schemas root.
// Import-backed sections (From != "") are populated when imports resolve.
func (c *TasksConfig) load(dir string) error {
	for _, name := range slices.Sorted(maps.Keys(c.Sections)) {
		section := c.Sections[name]
		if section.From != "" {
			continue
		}
		for _, part := range []struct {
			key string
			rel string
		}{
			{"file", section.File},
			{"task", section.Task},
		} {
			if part.rel == "" {
				continue
			}
			data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(part.rel)))
			if err != nil {
				return fmt.Errorf("[tasks.sections.%s] %s: %w", name, part.key, err)
			}
			if part.key == "file" {
				section.fileSchema = data
			} else {
				section.taskSchema = data
			}
		}
		c.Sections[name] = section
	}
	return nil
}

// BehaviorsDir is the absolute directory Behaviors names, or "" when the
// project names none or the naming was read from no file.
func (n Naming) BehaviorsDir() string {
	if n.Behaviors == "" || n.dir == "" {
		return ""
	}
	return filepath.Join(n.dir, filepath.FromSlash(n.Behaviors))
}

// The values of type_comments and private_remarks.
const (
	TypeCommentsAttached = "attached"
	TypeCommentsLeading  = "leading"
	PrivateRemarksKeep   = "keep"
	PrivateRemarksDrop   = "drop"
)

// The values of values_schema_without_env_vars.
const (
	ValuesSchemaWrite = "write"
	ValuesSchemaSkip  = "skip"
)

// The values of tool_any_json_null.
const (
	ToolAnyJSONNullNullable = "nullable"
	ToolAnyJSONNullAlways   = "always"
)

// WritesValuesSchemaWithoutEnvVars reports whether a service that declares
// no @envVars class writes values-schema.json (values_schema_without_env_vars
// is not "skip").
func (n Naming) WritesValuesSchemaWithoutEnvVars() bool {
	return n.ValuesSchemaWithoutEnvVars != ValuesSchemaSkip
}

// SQLConfig is the [sql] table of superschematic.toml. Its defaults are
// the core's DDL (D83, D88, D118). A project whose databases another
// compiler built sets it, so the DDL a build writes gives the catalog
// those databases hold. The migration planner reads the same table, so a
// plan and create.sql agree.
type SQLConfig struct {
	// ColumnChecks is "on" (default) or "off". "on" gives a column the
	// CHECK of its enum's members and of its Validate bounds (D83). "off"
	// gives it no CHECK, so the validators alone hold those rules.
	ColumnChecks string `toml:"column_checks"`
	// ColumnDefaults is "on" (default) or "off". "on" gives a required
	// field's column the DEFAULT of its Default<T, V> (D83). "off" gives
	// it none, so the decoders and the ORMs write the default into each
	// insert. Default<T, "now"> is a DEFAULT under either value.
	ColumnDefaults string `toml:"column_defaults"`
	// NowDefaults is "declared" (default) or "required". "declared"
	// gives a required date, time or timestamp column the time of the
	// insert only where something says so (D88). "required" gives it to
	// every such column that has no other default.
	NowDefaults string `toml:"now_defaults"`
	// StateGuardTerminal is the message the Postgres guard of a
	// @stateMachine raises for a move out of a terminal state (D118).
	// {column} is the guarded column as table.column, and the two %
	// signs are the old and the new value, in that order.
	StateGuardTerminal string `toml:"state_guard_terminal"`
	// StateGuardRefused is the message the Postgres guard raises for a
	// move the machine does not list, with the same placeholders.
	StateGuardRefused string `toml:"state_guard_refused"`
	// ProjectionTimestamptz is "utc" (default) or "naive": the Arrow type
	// a projection's Arrow schema and docs give a TIMESTAMPTZ column.
	// "utc" is Timestamp(Microsecond, "UTC"), which keeps the column
	// apart from a TIMESTAMP one, Timestamp(Microsecond) without a zone.
	// "naive" gives it no zone either: the column's UTC wall clock, for
	// a reader that holds every date-time as one physical type or cannot
	// read a zoned timestamp. The view and its column are the same under
	// either value.
	ProjectionTimestamptz string `toml:"projection_timestamptz"`
	// DefaultRowRulePermission, when non-empty, generates a permission-only
	// security_barrier row-rule view (<table>_row_rule) for every eligible
	// DB table not already listed in outputs.sql.rowRuleViews. Empty writes
	// only the views outputs.sql.rowRuleViews explicitly lists.
	DefaultRowRulePermission string `toml:"default_row_rule_permission"`
}

// The values the [sql] keys take, and the placeholder of the guard
// messages.
const (
	SQLOn                = "on"
	SQLOff               = "off"
	SQLNowDeclared       = "declared"
	SQLNowRequired       = "required"
	SQLTimestamptzUTC    = "utc"
	SQLTimestamptzNaive  = "naive"
	SQLGuardColumn       = "{column}"
	DefaultGuardTerminal = "{column} is terminal at %: it cannot move to %"
	DefaultGuardRefused  = "{column} cannot move from % to %"
)

// check refuses a value the [sql] table does not take.
func (c SQLConfig) check() error {
	for _, kv := range [][2]string{{"column_checks", c.ColumnChecks}, {"column_defaults", c.ColumnDefaults}} {
		if kv[1] != "" && kv[1] != SQLOn && kv[1] != SQLOff {
			return fmt.Errorf("sql.%s is %q: use %q or %q", kv[0], kv[1], SQLOn, SQLOff)
		}
	}
	if c.NowDefaults != "" && c.NowDefaults != SQLNowDeclared && c.NowDefaults != SQLNowRequired {
		return fmt.Errorf("sql.now_defaults is %q: use %q or %q", c.NowDefaults, SQLNowDeclared, SQLNowRequired)
	}
	if c.ProjectionTimestamptz != "" && c.ProjectionTimestamptz != SQLTimestamptzUTC && c.ProjectionTimestamptz != SQLTimestamptzNaive {
		return fmt.Errorf("sql.projection_timestamptz is %q: use %q or %q", c.ProjectionTimestamptz, SQLTimestamptzUTC, SQLTimestamptzNaive)
	}
	for _, kv := range [][2]string{{"state_guard_terminal", c.StateGuardTerminal}, {"state_guard_refused", c.StateGuardRefused}} {
		if kv[1] == "" {
			continue
		}
		if n := strings.Count(kv[1], "%"); n != 2 {
			return fmt.Errorf("sql.%s %q has %d %% signs: write two, the old value's place and the new value's", kv[0], kv[1], n)
		}
		if strings.ContainsAny(kv[1], "\x00\n\r") {
			return fmt.Errorf("sql.%s %q holds a line break or a NUL: write one line", kv[0], kv[1])
		}
	}
	if p := c.DefaultRowRulePermission; p != "" {
		if p != strings.TrimSpace(p) || strings.ContainsAny(p, " \t\n\r\x00") {
			return fmt.Errorf("sql.default_row_rule_permission %q must not contain whitespace or control characters", p)
		}
	}
	return nil
}

// DerivedFieldsConfig is the [derived_fields] table of superschematic.toml:
// a template per edge kind that names the config field the edge derives
// (docs/stack-model.md, section 3.4). `{SERVICE}` stands for the DB,
// called API, Bucket or MemoryStore service's name in upper snake case, and the rest of
// a template holds upper-case letters, digits and underscores. The envgen
// loaders and the stack resolver name the fields by it.
type DerivedFieldsConfig struct {
	// Database names an API's database field: "{SERVICE}_DATABASE".
	Database string `toml:"database"`
	// Service names the field of an API it calls: "{SERVICE}_SERVICE".
	Service string `toml:"service"`
	// Bucket names the field of a bucket it lists: "{SERVICE}_BUCKET"
	// (D54).
	Bucket string `toml:"bucket"`
	// MemoryStore names the field of a memory store it lists:
	// "{SERVICE}_MEMORY_STORE" (D75).
	MemoryStore string `toml:"memory_store"`
}

// FieldNames returns the templates as the IR's rule takes them.
func (d DerivedFieldsConfig) FieldNames() ir.DerivedFieldNames {
	return ir.DerivedFieldNames{Database: d.Database, Service: d.Service, Bucket: d.Bucket, MemoryStore: d.MemoryStore}
}

// ImplementationPathsConfig is the [implementation_paths] table of
// superschematic.toml: where each API service's implementation lives, per
// language, as a path from the repository root (the parent of the schemas
// root) in which `{service}` stands for the service's name
// (docs/stack-model.md, sections 8.5 and 8.6). The build scaffolds a
// missing implementation there.
type ImplementationPathsConfig struct {
	// Go is the Go implementation's package directory: "go/{service}".
	Go string `toml:"go"`

	// TypeScript is the TypeScript implementation's package directory:
	// "typescript/{service}" (D51).
	TypeScript string `toml:"typescript"`

	// Rust is the Rust implementation's crate directory: "rust/{service}"
	// (D57).
	Rust string `toml:"rust"`

	// GoApp is the package directory of the program of an app of a Go API
	// (D78, #654): "apps/{app}", in which `{app}` stands for the app's name
	// in kebab case, and `{service}`, when it is there, for its API's. The
	// package declares `Serve(ctx, parts)`; the build scaffolds a missing
	// one there.
	GoApp string `toml:"go_app"`

	// TypeScriptApp is the package directory of the program of an app of a
	// TypeScript API (D78, #654): "apps/{app}", in which `{app}` stands for
	// the app's name in kebab case, and `{service}`, when it is there, for
	// its API's. The package exports `serve(parts)`; the build scaffolds a
	// missing one there.
	TypeScriptApp string `toml:"typescript_app"`

	// RustApp is the crate directory of the program of an app of a Rust
	// API (D78): "apps/{app}", in which `{app}` stands for the app's name
	// in kebab case, and `{service}`, when it is there, for its API's. The
	// crate is a library the project writes, whose `serve` the app's
	// entrypoint calls with the app's parts; the build scaffolds a missing
	// one there.
	RustApp string `toml:"rust_app"`

	// Site is a Site service's package directory, its code: "web/{service}"
	// (D55). It is a member of the Bun workspace, as a TypeScript
	// implementation is, and the build writes the site's typed browser
	// config into it.
	Site string `toml:"site"`

	// TypeScriptPackages lists further directories of the project's own
	// TypeScript packages (#1045), each a path from the repository root
	// in which `*` stands for any run of characters in one directory's
	// name: "jobs/*", "tools/ledger-import". A
	// package.json there is a member of the default output root's Bun
	// workspace, beside the implementations, the sites and the apps, so a
	// one-off job or a tool depends on the generated packages with
	// workspace:*, which an install links and does not copy. Unset by
	// default. No server, job or worker package depends on one of them,
	// so none goes into an image or into another output root's mirrors.
	TypeScriptPackages []string `toml:"typescript_packages"`
}

// TypeScriptPackageGlobs are the [implementation_paths] typescript_packages
// patterns, slash-separated and relative to the repository root: the Bun
// workspace's patterns for the project's TypeScript packages that are no
// implementation, site or app (#1045).
func (n Naming) TypeScriptPackageGlobs() []string {
	return append([]string(nil), n.ImplementationPaths.TypeScriptPackages...)
}

// ServicePathPlaceholder is what an implementation path template replaces
// with the service's name.
const ServicePathPlaceholder = "{service}"

// AppPathPlaceholder is what the [implementation_paths] rust_app template
// replaces with the app's name in kebab case (D78).
const AppPathPlaceholder = "{app}"

// GoImplementationDir resolves the Go implementation path of service
// against repoRoot.
func (n Naming) GoImplementationDir(repoRoot, service string) string {
	template := n.ImplementationPaths.Go
	if template == "" {
		template = Default().ImplementationPaths.Go
	}
	return filepath.Join(repoRoot, filepath.FromSlash(strings.ReplaceAll(template, ServicePathPlaceholder, service)))
}

// TypeScriptImplementationDir resolves the TypeScript implementation path
// of service against repoRoot (D51).
func (n Naming) TypeScriptImplementationDir(repoRoot, service string) string {
	return filepath.Join(repoRoot, filepath.FromSlash(strings.ReplaceAll(n.typeScriptImplementationTemplate(), ServicePathPlaceholder, service)))
}

// TypeScriptImplementationGlob is the [implementation_paths] typescript
// template with `*` for the service, slash-separated and relative to the
// repository root: the Bun workspace's pattern for every TypeScript
// implementation (D51).
func (n Naming) TypeScriptImplementationGlob() string {
	return strings.ReplaceAll(n.typeScriptImplementationTemplate(), ServicePathPlaceholder, "*")
}

// RustImplementationDir resolves the Rust implementation crate's
// directory of service against repoRoot (D57).
func (n Naming) RustImplementationDir(repoRoot, service string) string {
	return filepath.Join(repoRoot, filepath.FromSlash(strings.ReplaceAll(n.rustImplementationTemplate(), ServicePathPlaceholder, service)))
}

// RustImplementationGlob is the [implementation_paths] rust template with
// `*` for the service, slash-separated and relative to the repository
// root: the pattern a Rust server's image context takes every Rust
// implementation in by (D57).
func (n Naming) RustImplementationGlob() string {
	return strings.ReplaceAll(n.rustImplementationTemplate(), ServicePathPlaceholder, "*")
}

// GoAppDir resolves the directory of the package of app, an @app class of
// the Go API service, against repoRoot (D78, #654): the [implementation_paths]
// go_app template with the app's name in kebab case and the service's.
func (n Naming) GoAppDir(repoRoot, service, app string) string {
	template := n.ImplementationPaths.GoApp
	if template == "" {
		template = Default().ImplementationPaths.GoApp
	}
	dir := strings.ReplaceAll(strings.ReplaceAll(template, AppPathPlaceholder, ir.Kebab(app)), ServicePathPlaceholder, service)
	return filepath.Join(repoRoot, filepath.FromSlash(dir))
}

// TypeScriptAppDir resolves the directory of the package of app, an @app
// class of the TypeScript API service, against repoRoot (D78, #654): the
// [implementation_paths] typescript_app template with the app's name in
// kebab case and the service's.
func (n Naming) TypeScriptAppDir(repoRoot, service, app string) string {
	dir := strings.ReplaceAll(strings.ReplaceAll(n.typeScriptAppTemplate(), AppPathPlaceholder, ir.Kebab(app)), ServicePathPlaceholder, service)
	return filepath.Join(repoRoot, filepath.FromSlash(dir))
}

// TypeScriptAppGlob is the [implementation_paths] typescript_app template
// with `*` for the app and service, slash-separated and relative to the
// repository root (D78, #654).
func (n Naming) TypeScriptAppGlob() string {
	return strings.ReplaceAll(strings.ReplaceAll(n.typeScriptAppTemplate(), AppPathPlaceholder, "*"), ServicePathPlaceholder, "*")
}

func (n Naming) typeScriptAppTemplate() string {
	if n.ImplementationPaths.TypeScriptApp != "" {
		return n.ImplementationPaths.TypeScriptApp
	}
	return Default().ImplementationPaths.TypeScriptApp
}

// RustAppDir resolves the directory of the crate of app, an @app class of
// the Rust API service, against repoRoot (D78): the [implementation_paths]
// rust_app template with the app's name in kebab case and the service's.
func (n Naming) RustAppDir(repoRoot, service, app string) string {
	template := n.ImplementationPaths.RustApp
	if template == "" {
		template = Default().ImplementationPaths.RustApp
	}
	dir := strings.ReplaceAll(strings.ReplaceAll(template, AppPathPlaceholder, ir.Kebab(app)), ServicePathPlaceholder, service)
	return filepath.Join(repoRoot, filepath.FromSlash(dir))
}

func (n Naming) rustImplementationTemplate() string {
	if n.ImplementationPaths.Rust != "" {
		return n.ImplementationPaths.Rust
	}
	return Default().ImplementationPaths.Rust
}

func (n Naming) typeScriptImplementationTemplate() string {
	if n.ImplementationPaths.TypeScript != "" {
		return n.ImplementationPaths.TypeScript
	}
	return Default().ImplementationPaths.TypeScript
}

// SiteImplementationDir resolves the package directory of the Site service
// named service against repoRoot (D55).
func (n Naming) SiteImplementationDir(repoRoot, service string) string {
	return filepath.Join(repoRoot, filepath.FromSlash(n.SiteImplementationPath(service)))
}

// SiteImplementationPath is the package directory of the Site service
// named service relative to the repository root, slash-separated: the
// [implementation_paths] site template with the service's name (D55).
func (n Naming) SiteImplementationPath(service string) string {
	return path.Clean(strings.ReplaceAll(n.siteImplementationTemplate(), ServicePathPlaceholder, service))
}

// SiteImplementationGlob is the [implementation_paths] site template with
// `*` for the service, slash-separated and relative to the repository
// root: the Bun workspace's pattern for every site (D55).
func (n Naming) SiteImplementationGlob() string {
	return strings.ReplaceAll(n.siteImplementationTemplate(), ServicePathPlaceholder, "*")
}

func (n Naming) siteImplementationTemplate() string {
	if n.ImplementationPaths.Site != "" {
		return n.ImplementationPaths.Site
	}
	return Default().ImplementationPaths.Site
}

// check refuses an absolute template, which the ImplementationDir
// functions would join under the root, and one without the service,
// which would put every service's implementation in one package.
func (c ImplementationPathsConfig) check() error {
	for _, t := range []struct{ key, template string }{
		{"go", c.Go},
		{"typescript", c.TypeScript},
		{"rust", c.Rust},
		{"site", c.Site},
		{"go_app", c.GoApp},
		{"typescript_app", c.TypeScriptApp},
		{"rust_app", c.RustApp},
	} {
		if t.template == "" {
			continue
		}
		if isAbsPath(t.template) {
			return fmt.Errorf("implementation_paths.%s %q is an absolute path: it is relative to the parent of the schemas root", t.key, t.template)
		}
		if t.key == "go_app" || t.key == "typescript_app" || t.key == "rust_app" {
			// An app's package or crate is named after the app (D78, #654).
			if !strings.Contains(t.template, AppPathPlaceholder) {
				what := "package"
				if t.key == "rust_app" {
					what = "crate"
				}
				return fmt.Errorf("implementation_paths.%s %q does not contain %s: each app has a %s of its own", t.key, t.template, AppPathPlaceholder, what)
			}
			continue
		}
		if !strings.Contains(t.template, ServicePathPlaceholder) {
			return fmt.Errorf("implementation_paths.%s %q does not contain %s: each API service has a package of its own", t.key, t.template, ServicePathPlaceholder)
		}
	}
	seen := map[string]bool{}
	for i, pattern := range c.TypeScriptPackages {
		key := fmt.Sprintf("implementation_paths.typescript_packages[%d] %q", i, pattern)
		switch {
		case pattern == "":
			return fmt.Errorf("%s is empty: name a directory of packages, such as \"jobs/*\"", key)
		case isAbsPath(pattern):
			return fmt.Errorf("%s is an absolute path: it is relative to the parent of the schemas root", key)
		case strings.HasPrefix(pattern, "!"):
			return fmt.Errorf("%s leaves packages out: list the directories to take in, and leave a package out by not matching it", key)
		case strings.Contains(pattern, `\`) || path.Clean(pattern) != pattern || pattern == "." || pattern == ".." || strings.HasPrefix(pattern, "../"):
			return fmt.Errorf("%s is not a path under the parent of the schemas root, written with / and no ./ or ../", key)
		case strings.Contains(pattern, "**"):
			return fmt.Errorf("%s holds **: a * stays within one directory's name, so write one for each level, as in \"tools/*/*\"", key)
		case strings.ContainsAny(pattern, "?[]{}"):
			return fmt.Errorf("%s holds one of ? [ ] { }: a pattern is directory names and *, which stands for any run of characters in one name", key)
		case seen[pattern]:
			return fmt.Errorf("%s is listed twice", key)
		}
		seen[pattern] = true
	}
	return nil
}

// DepsConfig is the [deps] table of superschematic.toml. The zero value
// writes the graph only to <output root>/.deps.json.
type DepsConfig struct {
	// Copy is a repo-relative path (the repository root is the parent of
	// the schemas root, as for [paths]) that build-all also writes the
	// graph to, byte for byte. The output root is usually ignored by
	// version control; a copy outside it can be committed, so a tool reads
	// the graph without building. The --deps-copy flag overrides it. Parse
	// refuses an absolute value, which DepsCopyPath would join under the
	// root.
	Copy string `toml:"copy"`
}

// DepsCopyPath resolves [deps] copy against repoRoot, or "" when unset.
func (n Naming) DepsCopyPath(repoRoot string) string {
	if n.Deps.Copy == "" {
		return ""
	}
	return filepath.Join(repoRoot, filepath.FromSlash(n.Deps.Copy))
}

// checkRelative returns an error when copy is an absolute path.
func (d DepsConfig) checkRelative() error {
	if isAbsPath(d.Copy) {
		return fmt.Errorf("deps.copy %q is an absolute path: [deps] copy is relative to the parent of the schemas root", d.Copy)
	}
	return nil
}

// PathsConfig is the [paths] table of superschematic.toml: where the
// runtime modules the generated code imports live in the repository, for
// generated manifests to point path dependencies at (go.mod replace, Cargo
// path, npm file:). Every key is optional and repo-relative (the repository
// root is the parent of the schemas root, as for [cache] inputs) and names
// the directory that holds the module, package or crate itself. Parse
// refuses an absolute value, which LocalPaths would join under the root. An
// unset key emits no path dependency, so the generated manifest resolves
// the published module instead.
type PathsConfig struct {
	// ScalarGo holds the scalar library's Go module (its go.mod).
	ScalarGo string `toml:"scalar_go"`
	// ScalarTypeScript holds the scalar library's npm package (its
	// package.json).
	ScalarTypeScript string `toml:"scalar_typescript"`
	// ScalarRust holds the scalar library's Rust crate (its Cargo.toml).
	ScalarRust string `toml:"scalar_rust"`
	// SchemaIR holds the schema IR Go module.
	SchemaIR string `toml:"schema_ir"`
	// SchemaRuntimeGo holds the schema runtime Go module.
	SchemaRuntimeGo string `toml:"schema_runtime_go"`
	// SchemaRuntimeRust holds the schema runtime Rust crate the generated
	// Rust validators call.
	SchemaRuntimeRust string `toml:"schema_runtime_rust"`
	// VersionGraphGo holds the version-graph core's Go binding module.
	VersionGraphGo string `toml:"versiongraph_go"`
	// RulesGo holds the behaviors' core's Go module (D103): its binding of
	// the core's static archive and the adapter a generated Go ORM runs
	// over.
	RulesGo string `toml:"rules_go"`
	// FormulasGo holds the formula evaluator's Go module (#1314), which a
	// generated Go server, job or worker over a formula that gives its
	// source requires, beside RulesGo.
	FormulasGo string `toml:"formulas_go"`
	// VersionGraphTypeScript holds the version-graph runtime's npm package
	// (its package.json).
	VersionGraphTypeScript string `toml:"versiongraph_typescript"`
	// VersionGraphRust holds the version graph's Rust engine crate.
	VersionGraphRust string `toml:"versiongraph_rust"`
	// RulesAdapterRust holds the behaviors' adapter for a Rust server,
	// superschematic-rules-adapter (D103), which a Rust API crate whose
	// @behaviorOperations sets serve a table's behavior operations depends
	// on, with its postgres feature, to run each through the core on a
	// transaction of its database's pool. The crate is unpublished, so a
	// Rust server with behavior operations builds only in a checkout.
	RulesAdapterRust string `toml:"rules_adapter_rust"`
	// RulesBehaviorsRust holds the behaviors ported onto the core,
	// superschematic-rules-behaviors (D103), whose core() the same API
	// crate builds its core with, beside RulesAdapterRust. Unpublished too.
	RulesBehaviorsRust string `toml:"rules_behaviors_rust"`
	// FormulasRust holds the formula evaluator for a Rust host,
	// superschematic-formulas (#1314), which a generated Rust server, job
	// or worker whose database has a formula that gives its source depends
	// on, beside RulesAdapterRust. Unpublished too.
	FormulasRust string `toml:"formulas_rust"`
	// MigrateRust holds the migration runner a binary links,
	// superschematic-migrate (D116), which the crate of an environment on
	// the embedded target depends on to migrate each database's file as it
	// starts, from the plans it carries. The crate is unpublished, so an
	// embedded environment builds only in a checkout.
	MigrateRust string `toml:"migrate_rust"`
	// VersionGraphPython holds the version graph's Python package.
	VersionGraphPython string `toml:"versiongraph_python"`
	// HTTPRuntimeGo holds the http runtime Go module.
	HTTPRuntimeGo string `toml:"http_runtime_go"`
	// HTTPRuntimeRust holds the http runtime Rust crate.
	HTTPRuntimeRust string `toml:"http_runtime_rust"`
	// HTTPRuntimeTypeScript holds the http runtime's npm package (its
	// package.json), which the output root's Bun workspace overrides the
	// generated packages' dependency on it with (D51).
	HTTPRuntimeTypeScript string `toml:"http_runtime_typescript"`
	// RulesTypeScript holds the behaviors' core's npm package (its
	// package.json, D103), which the output root's Bun workspace overrides
	// the generated types packages' dependency on it with.
	RulesTypeScript string `toml:"rules_typescript"`
	// FormulasTypeScript holds the formula evaluator's npm package (its
	// package.json, #1314), which the output root's Bun workspace
	// overrides a generated server's dependency on it with.
	FormulasTypeScript string `toml:"formulas_typescript"`
	// Ptr holds the ptr Go module when it is a module of its own rather
	// than a package of the schema runtime.
	Ptr string `toml:"ptr"`
	// BuildContext is the build context of the server images a stack's
	// build writes Dockerfiles for (docs/stack-model.md, section 8.2):
	// every module a server's go.mod points at must lie under it. Unset,
	// it is the repository root itself. A project whose runtime modules
	// lie above the parent of the schemas root, as in a checkout of the
	// compiler, names the directory that holds both.
	BuildContext string `toml:"build_context"`
}

// LocalPaths is PathsConfig resolved against a repository root: every set
// key as an absolute path, every unset key "".
type LocalPaths struct {
	ScalarGo               string
	ScalarTypeScript       string
	ScalarRust             string
	SchemaIR               string
	SchemaRuntimeGo        string
	SchemaRuntimeRust      string
	VersionGraphGo         string
	RulesGo                string
	FormulasGo             string
	VersionGraphTypeScript string
	VersionGraphRust       string
	RulesAdapterRust       string
	RulesBehaviorsRust     string
	FormulasRust           string
	MigrateRust            string
	VersionGraphPython     string
	HTTPRuntimeGo          string
	HTTPRuntimeRust        string
	HTTPRuntimeTypeScript  string
	RulesTypeScript        string
	FormulasTypeScript     string
	Ptr                    string
	BuildContext           string
}

// LocalPaths resolves the [paths] table against repoRoot.
func (n Naming) LocalPaths(repoRoot string) LocalPaths {
	resolve := func(rel string) string {
		if rel == "" {
			return ""
		}
		return filepath.Join(repoRoot, filepath.FromSlash(rel))
	}
	return LocalPaths{
		ScalarGo:               resolve(n.Paths.ScalarGo),
		ScalarTypeScript:       resolve(n.Paths.ScalarTypeScript),
		ScalarRust:             resolve(n.Paths.ScalarRust),
		SchemaIR:               resolve(n.Paths.SchemaIR),
		SchemaRuntimeGo:        resolve(n.Paths.SchemaRuntimeGo),
		SchemaRuntimeRust:      resolve(n.Paths.SchemaRuntimeRust),
		VersionGraphGo:         resolve(n.Paths.VersionGraphGo),
		RulesGo:                resolve(n.Paths.RulesGo),
		FormulasGo:             resolve(n.Paths.FormulasGo),
		VersionGraphTypeScript: resolve(n.Paths.VersionGraphTypeScript),
		VersionGraphRust:       resolve(n.Paths.VersionGraphRust),
		RulesAdapterRust:       resolve(n.Paths.RulesAdapterRust),
		RulesBehaviorsRust:     resolve(n.Paths.RulesBehaviorsRust),
		FormulasRust:           resolve(n.Paths.FormulasRust),
		MigrateRust:            resolve(n.Paths.MigrateRust),
		VersionGraphPython:     resolve(n.Paths.VersionGraphPython),
		HTTPRuntimeGo:          resolve(n.Paths.HTTPRuntimeGo),
		HTTPRuntimeRust:        resolve(n.Paths.HTTPRuntimeRust),
		HTTPRuntimeTypeScript:  resolve(n.Paths.HTTPRuntimeTypeScript),
		RulesTypeScript:        resolve(n.Paths.RulesTypeScript),
		FormulasTypeScript:     resolve(n.Paths.FormulasTypeScript),
		Ptr:                    resolve(n.Paths.Ptr),
		BuildContext:           resolve(n.Paths.BuildContext),
	}
}

// BuildContext returns the build context of the stack's server images:
// [paths] build_context resolved against repoRoot, else repoRoot.
func (n Naming) BuildContext(repoRoot string) string {
	if n.Paths.BuildContext == "" {
		return repoRoot
	}
	return filepath.Join(repoRoot, filepath.FromSlash(n.Paths.BuildContext))
}

// checkRelative returns an error naming the first key whose value is an
// absolute path. A leading slash counts on every platform, so a value
// written on macOS or Linux fails the same way on Windows.
func (p PathsConfig) checkRelative() error {
	for _, entry := range []struct{ key, value string }{
		{"scalar_go", p.ScalarGo},
		{"scalar_typescript", p.ScalarTypeScript},
		{"scalar_rust", p.ScalarRust},
		{"schema_ir", p.SchemaIR},
		{"schema_runtime_go", p.SchemaRuntimeGo},
		{"schema_runtime_rust", p.SchemaRuntimeRust},
		{"versiongraph_go", p.VersionGraphGo},
		{"rules_go", p.RulesGo},
		{"formulas_go", p.FormulasGo},
		{"versiongraph_typescript", p.VersionGraphTypeScript},
		{"versiongraph_rust", p.VersionGraphRust},
		{"rules_adapter_rust", p.RulesAdapterRust},
		{"rules_behaviors_rust", p.RulesBehaviorsRust},
		{"formulas_rust", p.FormulasRust},
		{"migrate_rust", p.MigrateRust},
		{"versiongraph_python", p.VersionGraphPython},
		{"http_runtime_go", p.HTTPRuntimeGo},
		{"http_runtime_rust", p.HTTPRuntimeRust},
		{"http_runtime_typescript", p.HTTPRuntimeTypeScript},
		{"rules_typescript", p.RulesTypeScript},
		{"formulas_typescript", p.FormulasTypeScript},
		{"ptr", p.Ptr},
		{"build_context", p.BuildContext},
	} {
		if strings.HasPrefix(entry.value, "/") || filepath.IsAbs(entry.value) {
			return fmt.Errorf("paths.%s %q is an absolute path: [paths] values are relative to the parent of the schemas root", entry.key, entry.value)
		}
	}
	return nil
}

// RelPath returns target relative to outputDir in slash form for a
// generated manifest, or "" when target is unset so the manifest omits the
// path dependency.
func RelPath(outputDir, target string) (string, error) {
	if target == "" || outputDir == "" {
		return "", nil
	}
	absOutput, err := filepath.Abs(outputDir)
	if err != nil {
		return "", fmt.Errorf("resolve output dir: %w", err)
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", target, err)
	}
	rel, err := filepath.Rel(absOutput, absTarget)
	if err != nil {
		return "", fmt.Errorf("relate %s to %s: %w", target, outputDir, err)
	}
	return filepath.ToSlash(rel), nil
}

// PhysicalRelPath is RelPath for a path a package manager resolves, such
// as a package.json's file: dependency or a Bun workspace's pattern. Bun
// resolves it from the directory it runs in, whose path the kernel reports
// with its symbolic links resolved, so a path that climbs out of a linked
// directory, such as a temporary output root under macOS's /var, which
// links to /private/var, climbs out of the link's target instead. The path
// it returns climbs from outputDir's physical path to that of the deepest
// directory outputDir and target share, then descends to target as
// target names it, through any link on the way. Where no link is involved
// it is RelPath's.
func PhysicalRelPath(outputDir, target string) (string, error) {
	if target == "" || outputDir == "" {
		return "", nil
	}
	absOutput, err := filepath.Abs(outputDir)
	if err != nil {
		return "", fmt.Errorf("resolve output dir: %w", err)
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", target, err)
	}
	common := absOutput
	for {
		if r, err := filepath.Rel(common, absTarget); err == nil && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator)) {
			break
		}
		parent := filepath.Dir(common)
		if parent == common {
			break
		}
		common = parent
	}
	up, err := filepath.Rel(PhysicalPath(absOutput), PhysicalPath(common))
	if err != nil {
		return "", fmt.Errorf("relate %s to %s: %w", common, outputDir, err)
	}
	down, err := filepath.Rel(common, absTarget)
	if err != nil {
		return "", fmt.Errorf("relate %s to %s: %w", target, common, err)
	}
	return filepath.ToSlash(filepath.Join(up, down)), nil
}

// PhysicalPath is path with the symbolic links of its deepest existing
// ancestor resolved, and the rest as it is: two paths name one directory,
// whether or not it exists yet, when their physical paths are equal.
func PhysicalPath(path string) string {
	rest := ""
	for dir := path; ; dir = filepath.Dir(dir) {
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(resolved, rest)
		}
		if filepath.Dir(dir) == dir {
			return path
		}
		rest = filepath.Join(filepath.Base(dir), rest)
	}
}

// CacheConfig is the [cache] table of superschematic.toml. Both keys are
// optional; the zero value keeps the platform default root and hashes no
// extra files.
type CacheConfig struct {
	// Root is the build cache directory ("~" expands). Empty means the XDG
	// cache directory. The SUPERSCHEMATIC_BUILD_CACHE_DIR environment
	// variable and the --cache-root flag override it, in that order of
	// precedence.
	Root string `toml:"root"`

	// Inputs are repo-relative files hashed into every build-all cache key
	// alongside the schema tree, the tool tree and the workspace lockfile:
	// files generation reads that live outside the schema tree, so a change
	// to them cannot reuse an entry built before it. Parse refuses an
	// absolute entry, which the cache would join under the root and hash as
	// a missing file.
	Inputs []string `toml:"inputs"`
}

// checkRelative returns an error naming the first inputs entry that is an
// absolute path. Root is not checked: it may be absolute.
func (c CacheConfig) checkRelative() error {
	for i, input := range c.Inputs {
		if isAbsPath(input) {
			return fmt.Errorf("cache.inputs[%d] %q is an absolute path: [cache] inputs are relative to the parent of the schemas root", i, input)
		}
	}
	return nil
}

// isAbsPath reports whether a repo-relative value is an absolute path. A
// leading slash counts on every platform, so a value written on macOS or
// Linux fails the same way on Windows.
func isAbsPath(value string) bool {
	return strings.HasPrefix(value, "/") || filepath.IsAbs(value)
}

// ExtensionConfig returns the [extension.<name>] table from the loaded file
// and whether it was declared.
func (n Naming) ExtensionConfig(name string) (map[string]any, bool) {
	cfg, ok := n.Extensions[name]
	return cfg, ok
}

// Default returns the superschematic defaults: the published module, package
// and crate coordinates of this repository and of superscalar. This is the
// defaults table: the only place these literals appear.
func Default() Naming {
	return Naming{
		GoModuleRoot:             "example.com/schemas",
		NpmScope:                 "@schemas",
		PythonTypesModulePrefix:  "schemas_types_",
		PythonSDKModulePrefix:    "schemas_",
		PythonSDKModuleSuffix:    "_sdk",
		RustCratePrefix:          "schemas-",
		ScalarGoModule:           "github.com/parable-work/superscalar/go",
		ScalarNpmPackage:         "superscalar",
		ScalarPyPIDist:           "superscalar",
		ScalarPythonModule:       "superscalar",
		ScalarRustCrate:          "superscalar",
		SchemaIRGoModule:         "github.com/parable-work/superschematic/ir",
		SchemaRuntimeGoModule:    "github.com/parable-work/superschematic/runtime/schema/go",
		SchemaRuntimeRustCrate:   "superschematic-schema-runtime",
		VersionGraphGoModule:     "github.com/parable-work/superschematic/runtime/versiongraph/go",
		RulesGoModule:            "github.com/parable-work/superschematic/runtime/rules/go",
		FormulasGoModule:         "github.com/parable-work/superschematic/runtime/formulas/go",
		VersionGraphRustCrate:    "superschematic-versiongraph-engine",
		HTTPRuntimeGoModule:      "github.com/parable-work/superschematic/runtime/http/go",
		HTTPRuntimeRustCrate:     "superschematic-http-runtime",
		PtrGoModule:              "github.com/parable-work/superschematic/runtime/schema/go/ptr",
		HTTPRuntimeNpmPackage:    "@superschematic/http-runtime",
		VersionGraphNpmPackage:   "@superschematic/versiongraph",
		RulesNpmPackage:          "@superschematic/rules",
		FormulasNpmPackage:       "@superschematic/formulas",
		VersionGraphPyPIDist:     "superschematic-versiongraph",
		VersionGraphPythonModule: "superschematic_versiongraph",
		SchemaLanguage:           "Superschematic",
		PackageAuthor:            "superschematic",
		MetaSchemaURLPrefix:      "superschematic://",
		MetadataKeyPrefix:        "superschematic.",
		VendorExtensionPrefix:    "x-superschematic",
		IdentityPermissionPrefix: ir.DefaultIdentityPermissionPrefix,
		HistoryActorSetting:      "superschematic.history_actor_id",
		AuthProvider:             "session",
		DerivedFields: DerivedFieldsConfig{
			Database:    ir.DefaultDatabaseField,
			Service:     ir.DefaultServiceField,
			Bucket:      ir.DefaultBucketField,
			MemoryStore: ir.DefaultMemoryStoreField,
		},
		ImplementationPaths: ImplementationPathsConfig{
			Go:            "go/" + ServicePathPlaceholder,
			TypeScript:    "typescript/" + ServicePathPlaceholder,
			Rust:          "rust/" + ServicePathPlaceholder,
			Site:          "web/" + ServicePathPlaceholder,
			GoApp:         "apps/" + AppPathPlaceholder,
			TypeScriptApp: "apps/" + AppPathPlaceholder,
			RustApp:       "apps/" + AppPathPlaceholder,
		},
		TypeComments:   TypeCommentsAttached,
		PrivateRemarks: PrivateRemarksKeep,

		ValuesSchemaWithoutEnvVars: ValuesSchemaWrite,
		ToolAnyJSONNull:            ToolAnyJSONNullNullable,
		SQL: SQLConfig{
			ColumnChecks:          SQLOn,
			ColumnDefaults:        SQLOn,
			NowDefaults:           SQLNowDeclared,
			StateGuardTerminal:    DefaultGuardTerminal,
			StateGuardRefused:     DefaultGuardRefused,
			ProjectionTimestamptz: SQLTimestamptzUTC,
		},
		Go:         defaultGoConfig(),
		Rust:       defaultRustConfig(),
		TypeScript: defaultTypeScriptConfig(),
		Python:     defaultPythonConfig(),
		AuthoringPackages: []string{
			"@superschematic/api",
			"@superschematic/db",
			"@superschematic/deploy",
			"@superschematic/schema",
			"@superschematic/schema-config",
			"superscalar",
		},
	}
}

// OrDefault returns n with every empty field filled from Default(). Callers
// that receive a zero Naming (tests, older call sites) get the defaults.
func (n Naming) OrDefault() Naming {
	d := Default()
	fill := func(dst *string, def string) {
		if *dst == "" {
			*dst = def
		}
	}
	fill(&n.GoModuleRoot, d.GoModuleRoot)
	fill(&n.NpmScope, d.NpmScope)
	fill(&n.PythonTypesModulePrefix, d.PythonTypesModulePrefix)
	fill(&n.PythonSDKModulePrefix, d.PythonSDKModulePrefix)
	fill(&n.PythonSDKModuleSuffix, d.PythonSDKModuleSuffix)
	fill(&n.RustCratePrefix, d.RustCratePrefix)
	fill(&n.ScalarGoModule, d.ScalarGoModule)
	fill(&n.ScalarNpmPackage, d.ScalarNpmPackage)
	fill(&n.ScalarPyPIDist, d.ScalarPyPIDist)
	fill(&n.ScalarPythonModule, d.ScalarPythonModule)
	fill(&n.ScalarRustCrate, d.ScalarRustCrate)
	fill(&n.SchemaIRGoModule, d.SchemaIRGoModule)
	fill(&n.SchemaRuntimeGoModule, d.SchemaRuntimeGoModule)
	fill(&n.SchemaRuntimeRustCrate, d.SchemaRuntimeRustCrate)
	fill(&n.VersionGraphGoModule, d.VersionGraphGoModule)
	fill(&n.RulesGoModule, d.RulesGoModule)
	fill(&n.FormulasGoModule, d.FormulasGoModule)
	fill(&n.VersionGraphRustCrate, d.VersionGraphRustCrate)
	fill(&n.HTTPRuntimeGoModule, d.HTTPRuntimeGoModule)
	fill(&n.HTTPRuntimeRustCrate, d.HTTPRuntimeRustCrate)
	fill(&n.PtrGoModule, d.PtrGoModule)
	fill(&n.HTTPRuntimeNpmPackage, d.HTTPRuntimeNpmPackage)
	fill(&n.VersionGraphNpmPackage, d.VersionGraphNpmPackage)
	fill(&n.RulesNpmPackage, d.RulesNpmPackage)
	fill(&n.FormulasNpmPackage, d.FormulasNpmPackage)
	fill(&n.VersionGraphPyPIDist, d.VersionGraphPyPIDist)
	fill(&n.VersionGraphPythonModule, d.VersionGraphPythonModule)
	fill(&n.SchemaLanguage, d.SchemaLanguage)
	fill(&n.PackageAuthor, d.PackageAuthor)
	fill(&n.MetaSchemaURLPrefix, d.MetaSchemaURLPrefix)
	fill(&n.MetadataKeyPrefix, d.MetadataKeyPrefix)
	fill(&n.VendorExtensionPrefix, d.VendorExtensionPrefix)
	fill(&n.IdentityPermissionPrefix, d.IdentityPermissionPrefix)
	fill(&n.HistoryActorSetting, d.HistoryActorSetting)
	fill(&n.AuthProvider, d.AuthProvider)
	fill(&n.DerivedFields.Database, d.DerivedFields.Database)
	fill(&n.DerivedFields.Service, d.DerivedFields.Service)
	fill(&n.DerivedFields.Bucket, d.DerivedFields.Bucket)
	fill(&n.DerivedFields.MemoryStore, d.DerivedFields.MemoryStore)
	fill(&n.ImplementationPaths.Go, d.ImplementationPaths.Go)
	fill(&n.ImplementationPaths.TypeScript, d.ImplementationPaths.TypeScript)
	fill(&n.ImplementationPaths.Rust, d.ImplementationPaths.Rust)
	fill(&n.ImplementationPaths.Site, d.ImplementationPaths.Site)
	fill(&n.ImplementationPaths.GoApp, d.ImplementationPaths.GoApp)
	fill(&n.ImplementationPaths.TypeScriptApp, d.ImplementationPaths.TypeScriptApp)
	fill(&n.ImplementationPaths.RustApp, d.ImplementationPaths.RustApp)
	fill(&n.TypeComments, d.TypeComments)
	fill(&n.PrivateRemarks, d.PrivateRemarks)
	fill(&n.ValuesSchemaWithoutEnvVars, d.ValuesSchemaWithoutEnvVars)
	fill(&n.ToolAnyJSONNull, d.ToolAnyJSONNull)
	fill(&n.SQL.ColumnChecks, d.SQL.ColumnChecks)
	fill(&n.SQL.ColumnDefaults, d.SQL.ColumnDefaults)
	fill(&n.SQL.NowDefaults, d.SQL.NowDefaults)
	fill(&n.SQL.StateGuardTerminal, d.SQL.StateGuardTerminal)
	fill(&n.SQL.StateGuardRefused, d.SQL.StateGuardRefused)
	fill(&n.SQL.ProjectionTimestamptz, d.SQL.ProjectionTimestamptz)
	n.Go.fill(d.Go, fill)
	n.Rust.fill(d.Rust, fill)
	n.TypeScript.fill(d.TypeScript, fill)
	n.Python.fill(d.Python, fill)
	if len(n.AuthoringPackages) == 0 {
		n.AuthoringPackages = append([]string(nil), d.AuthoringPackages...)
		// The default list names the default scalar package; a fork that
		// renames the scalar package replaces that entry rather than
		// keeping a package it does not ship.
		if n.ScalarNpmPackage != d.ScalarNpmPackage {
			n.AuthoringPackages = slices.DeleteFunc(n.AuthoringPackages, func(pkg string) bool { return pkg == d.ScalarNpmPackage })
		}
	}
	if !slices.Contains(n.AuthoringPackages, n.ScalarNpmPackage) {
		n.AuthoringPackages = append(n.AuthoringPackages, n.ScalarNpmPackage)
	}
	return n
}

// AuthoringScope is the npm scope shared by every authoring package other
// than the scalar package ("@superschematic" for the defaults), used to word
// the decorator-origin diagnostic. The scalar package is exempt because it is
// a separate project with its own name; AuthoringScope is "" when the
// remaining packages share no scope.
func (n Naming) AuthoringScope() string {
	scope := ""
	seen := false
	for _, pkg := range n.AuthoringPackages {
		if pkg == n.ScalarNpmPackage {
			continue
		}
		slash := strings.Index(pkg, "/")
		if slash < 0 {
			return ""
		}
		if !seen {
			scope = pkg[:slash]
			seen = true
			continue
		}
		if pkg[:slash] != scope {
			return ""
		}
	}
	return scope
}

// MetaSchemaURL returns the $id for one of the tool's JSON Schemas.
func (n Naming) MetaSchemaURL(name string) string {
	return n.MetaSchemaURLPrefix + name
}

// VendorKey returns the vendor-extension key for suffix under
// VendorExtensionPrefix (defaulting via OrDefault when unset): the prefix
// itself when suffix is empty, else "<prefix>-<suffix>".
func (n Naming) VendorKey(suffix string) string {
	prefix := n.OrDefault().VendorExtensionPrefix
	if suffix == "" {
		return prefix
	}
	return prefix + "-" + suffix
}

// DeclaringPackage returns the authoring package the import specifier
// resolves to: its PackageAliases target when one is declared, else the
// specifier itself.
func (n Naming) DeclaringPackage(specifier string) string {
	if declaring, ok := n.PackageAliases[specifier]; ok {
		return declaring
	}
	return specifier
}

// Specifier returns the import specifier a schema author writes for a
// declaring package: the alphabetically first alias that maps to it, else
// the declaring package itself. The writer and the diagnostics use it so a
// distribution's authors read their own package names.
func (n Naming) Specifier(declaring string) string {
	keys := make([]string, 0, len(n.PackageAliases))
	for specifier, target := range n.PackageAliases {
		if target == declaring {
			keys = append(keys, specifier)
		}
	}
	if len(keys) == 0 {
		return declaring
	}
	sort.Strings(keys)
	return keys[0]
}

// GoTypesModule returns the module path of a schema's generated Go types.
func (n Naming) GoTypesModule(schemaName string) string {
	return n.GoModuleRoot + "/types/go/" + schemaName
}

// GoORMModule returns the module path of a DB schema's generated Go ORM.
func (n Naming) GoORMModule(schemaName string) string {
	return n.GoModuleRoot + "/orm/" + schemaName
}

// GoAPIModule returns the module path of an API schema's generated Go server
// (and of the standalone env-config module, which shares the directory).
func (n Naming) GoAPIModule(schemaName string) string {
	return n.GoModuleRoot + "/api/" + schemaName
}

// GoSDKModule returns the module path of an API schema's generated Go SDK.
func (n Naming) GoSDKModule(schemaName string) string {
	return n.GoModuleRoot + "/sdk/go/" + schemaName
}

// GoModulePrefix is GoModuleRoot with a trailing slash, the form consumers'
// go.mod require and replace lines are matched against.
func (n Naming) GoModulePrefix() string {
	return n.GoModuleRoot + "/"
}

// NpmServicePackage returns the authoring package name of a schema service,
// the name other schemas import its types from.
func (n Naming) NpmServicePackage(schemaName string) string {
	return n.NpmScope + "/" + schemaName
}

// NpmServicePackagePrefix is NpmScope with a trailing slash; imports under
// it are service references.
func (n Naming) NpmServicePackagePrefix() string {
	return n.NpmScope + "/"
}

// NpmTypesPackage returns the npm name of a schema's generated TypeScript
// types. A schema already named *-types keeps a single suffix.
func (n Naming) NpmTypesPackage(schemaName string) string {
	if strings.HasSuffix(schemaName, "-types") {
		return n.NpmScope + "/" + schemaName
	}
	return n.NpmScope + "/" + schemaName + "-types"
}

// NpmSDKPackage returns the npm name of a schema's generated TypeScript SDK.
func (n Naming) NpmSDKPackage(schemaName string) string {
	return n.NpmScope + "/" + schemaName + "-sdk"
}

// NpmAPIPackage returns the npm name of a schema's generated TypeScript API
// server.
func (n Naming) NpmAPIPackage(schemaName string) string {
	return n.NpmScope + "/" + schemaName + "-api"
}

// NpmStandalonePackage returns the npm name of the standalone package of a
// TypeScript API (#1098), which holds the entry and the script of its
// standalone bundle.
func (n Naming) NpmStandalonePackage(schemaName string) string {
	return n.NpmScope + "/" + schemaName + "-standalone"
}

// NpmImplementationPackage returns the npm name the scaffold gives an API
// service's TypeScript implementation (D51), which the engineer may
// rename. NpmServicePackage is the service's authoring package, so the
// implementation takes a suffix of its own.
func (n Naming) NpmImplementationPackage(schemaName string) string {
	return n.NpmScope + "/" + schemaName + "-implementation"
}

// NpmAppImplementationPackage returns the npm name the scaffold gives the
// program of app, an @app class of the TypeScript API service (D78, #654),
// which the engineer may rename: the API's name and the app's in kebab
// case, with the suffix -app.
func (n Naming) NpmAppImplementationPackage(service, app string) string {
	return n.NpmScope + "/" + ir.AppDeployableName(service, app) + "-app"
}

// NpmAppPackage returns the npm name of the entrypoint package of a
// TypeScript app of a stack (D78, #654), as NpmServerPackage names a
// server's, with the suffix -app.
func (n Naming) NpmAppPackage(stack, app string) string {
	return strings.TrimSuffix(n.NpmServerPackage(stack, app), "-server") + "-app"
}

// NpmServerPackage returns the npm name of the entrypoint package of a
// TypeScript server of a stack (D51): the stack's name and the server's,
// in lower case with a hyphen before each capital (ShopStorefront is
// shop-storefront), and a suffix of its own.
func (n Naming) NpmServerPackage(stack, server string) string {
	var b strings.Builder
	for i, r := range server {
		if r >= 'A' && r <= 'Z' {
			if i > 0 {
				if prev := server[i-1]; prev != '-' && prev != '_' && (prev < 'A' || prev > 'Z') {
					b.WriteByte('-')
				}
			}
			r += 'a' - 'A'
		}
		b.WriteRune(r)
	}
	return n.NpmScope + "/" + strings.ToLower(stack) + "-" + b.String() + "-server"
}

// NpmWorkspacePackage returns the npm name of the Bun workspace root the
// output root holds (D51). No generated package or implementation takes
// it: each of theirs ends in a suffix.
func (n Naming) NpmWorkspacePackage() string {
	return n.NpmScope + "/workspace"
}

// PythonTypesModule returns the Python module name for a schema stem (the
// schema name already folded to identifier characters by the caller).
func (n Naming) PythonTypesModule(stem string) string {
	return n.PythonTypesModulePrefix + stem
}

// PythonSDKModule returns the Python SDK module name for a schema stem.
func (n Naming) PythonSDKModule(stem string) string {
	return n.PythonSDKModulePrefix + stem + n.PythonSDKModuleSuffix
}

// RustTypesCrate returns the crate name of a schema's generated Rust types.
func (n Naming) RustTypesCrate(schemaName string) string {
	return n.RustCratePrefix + schemaName + "-types"
}

// RustSDKCrate returns the crate name of a schema's generated Rust SDK.
func (n Naming) RustSDKCrate(schemaName string) string {
	return n.RustCratePrefix + schemaName + "-sdk"
}

// RustAPICrate returns the crate name of a schema's generated Rust server.
func (n Naming) RustAPICrate(schemaName string) string {
	return n.RustCratePrefix + schemaName + "-api"
}

// RustRulesCrate returns the crate name of a DB schema's rules crate
// (D103's step 5): the behaviors' core with the behaviors its tables
// compose that the core's crate does not ship (internal/generator/
// rulescore).
func (n Naming) RustRulesCrate(schemaName string) string {
	return n.RustCratePrefix + schemaName + "-rules"
}

// RustImplementationCrate returns the crate name the scaffold gives an API
// service's Rust implementation (D57), which the engineer may rename.
func (n Naming) RustImplementationCrate(schemaName string) string {
	return n.RustCratePrefix + schemaName + "-implementation"
}

// RustServerCrate returns the crate name of the entrypoint of a Rust server
// of a stack (D57): the stack's name and the server's, as NpmServerPackage
// spells them, and a suffix of its own. Two stacks of one output root may
// each have a server of one name, and the crates of both are members of
// the output root's Cargo workspace, which names each package once; the
// crate's binary is the server's name.
func (n Naming) RustServerCrate(stack, server string) string {
	npm := n.NpmServerPackage(stack, server)
	return n.RustCratePrefix + strings.TrimPrefix(npm, n.NpmScope+"/")
}

// RustJobCrate returns the crate name of the entrypoint of a Rust job of a
// stack (D65): the stack's name and the job's deployable, as
// RustServerCrate spells them, with a suffix of its own, so a job and a
// server of one name in one stack are two packages of the workspace. The
// crate's binary is the job's name.
func (n Naming) RustJobCrate(stack, job string) string {
	return strings.TrimSuffix(n.RustServerCrate(stack, job), "-server") + "-job"
}

// RustWorkerCrate returns the crate name of the entrypoint of a Rust worker
// of a stack (D65), as RustJobCrate names a job's, with the suffix -worker.
func (n Naming) RustWorkerCrate(stack, worker string) string {
	return strings.TrimSuffix(n.RustServerCrate(stack, worker), "-server") + "-worker"
}

// RustDeriverCrate returns the crate name of the entrypoint of a Rust
// deriver of a stack (D74), as RustJobCrate names a job's, with the suffix
// -deriver.
func (n Naming) RustDeriverCrate(stack, deriver string) string {
	return strings.TrimSuffix(n.RustServerCrate(stack, deriver), "-server") + "-deriver"
}

// RustAppCrate returns the crate name of the entrypoint of a Rust app of a
// stack (D78), as RustJobCrate names a job's, with the suffix -app.
func (n Naming) RustAppCrate(stack, app string) string {
	return strings.TrimSuffix(n.RustServerCrate(stack, app), "-server") + "-app"
}

// RustAppImplementationCrate returns the crate name the scaffold gives the
// program of app, an @app class of the Rust API service (D78), which the
// engineer may rename: the API's name and the app's in kebab case, with the
// suffix -app.
func (n Naming) RustAppImplementationCrate(service, app string) string {
	return n.RustCratePrefix + ir.AppDeployableName(service, app) + "-app"
}

// ScalarRustCrateIdent is the scalar crate as Rust source spells it: the
// Cargo name with '-' folded to '_'.
func (n Naming) ScalarRustCrateIdent() string {
	return strings.ReplaceAll(n.ScalarRustCrate, "-", "_")
}

// ScalarRustRegistryExpr is the Rust expression a generated validator
// reads the scalar registry from: scalar_rust_registry when the naming file
// sets it, otherwise the scalar crate's builtin registry, spelled with the
// crate's identifier so a renamed scalar crate keeps a working default.
func (n Naming) ScalarRustRegistryExpr() string {
	if n.ScalarRustRegistry != "" {
		return n.ScalarRustRegistry
	}
	return n.ScalarRustCrateIdent() + "::Registry::builtin()"
}

// SchemaRuntimeRustCrateIdent is the schema runtime crate as Rust source
// spells it: the Cargo name with '-' folded to '_'.
func (n Naming) SchemaRuntimeRustCrateIdent() string {
	return strings.ReplaceAll(n.SchemaRuntimeRustCrate, "-", "_")
}

// VersionGraphRustCrateIdent is the version graph's Rust engine crate as
// Rust source spells it: the Cargo name with '-' folded to '_'.
func (n Naming) VersionGraphRustCrateIdent() string {
	return strings.ReplaceAll(n.VersionGraphRustCrate, "-", "_")
}

// Load reads <schemasRoot>/superschematic.toml. A missing file returns
// Default(); a file that exists but does not parse, or that names a key the
// struct does not have, is an error.
func Load(schemasRoot string) (Naming, error) {
	return LoadFile(filepath.Join(schemasRoot, FileName))
}

// Discover walks up from start looking for superschematic.toml and loads the
// first one found. Commands that take a file rather than the schemas root
// (format) use it; no file within the walk returns Default().
func Discover(start string) (Naming, error) {
	dir, err := filepath.Abs(start)
	if err != nil {
		return Naming{}, fmt.Errorf("naming: resolve %s: %w", start, err)
	}
	if info, statErr := os.Stat(dir); statErr == nil && !info.IsDir() {
		dir = filepath.Dir(dir)
	}
	for {
		path := filepath.Join(dir, FileName)
		if _, statErr := os.Stat(path); statErr == nil {
			return LoadFile(path)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return Default(), nil
		}
		dir = parent
	}
}

// LoadFile is Load for an explicit path.
func LoadFile(path string) (Naming, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Default(), nil
	}
	if err != nil {
		return Naming{}, fmt.Errorf("naming: read %s: %w", path, err)
	}
	n, err := Parse(data, path)
	if err != nil {
		return n, err
	}
	// The schemas of the task sections the file registers (D203) are read
	// here, relative to the file, and held in the value.
	if err := n.Tasks.load(filepath.Dir(path)); err != nil {
		return Naming{}, fmt.Errorf("naming: %s: %w", path, err)
	}
	abs, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return Naming{}, fmt.Errorf("naming: resolve %s: %w", path, err)
	}
	n.dir = abs
	if err := n.ApplyLocalOverrides(abs); err != nil {
		return Naming{}, err
	}
	return n, nil
}

// Parse decodes TOML bytes over Default(). name labels errors.
func Parse(data []byte, name string) (Naming, error) {
	n := Default()
	md, err := toml.Decode(string(data), &n)
	if err != nil {
		return Naming{}, fmt.Errorf("naming: parse %s: %w", name, err)
	}
	// Keys under [extension.*] decode into map[string]any, which the toml
	// package reports as undecoded; they are the extension's to validate,
	// so only keys outside that table are unknown here.
	var unknown []string
	for _, key := range md.Undecoded() {
		if len(key) >= 2 && key[0] == "extension" {
			continue
		}
		unknown = append(unknown, key.String())
	}
	if len(unknown) > 0 {
		return Naming{}, fmt.Errorf("naming: %s: unknown keys: %s", name, strings.Join(unknown, ", "))
	}
	if n.ScalarJSDocTag != "" && !jsdocTagRE.MatchString(n.ScalarJSDocTag) {
		return Naming{}, fmt.Errorf("naming: %s: scalar_jsdoc_tag %q is not a JSDoc tag name: use letters, digits and _, not starting with a digit, without the @", name, n.ScalarJSDocTag)
	}
	if n.ToolAnyJSONNull != ToolAnyJSONNullNullable && n.ToolAnyJSONNull != ToolAnyJSONNullAlways {
		return Naming{}, fmt.Errorf("naming: %s: tool_any_json_null is %q: use %q or %q", name, n.ToolAnyJSONNull, ToolAnyJSONNullNullable, ToolAnyJSONNullAlways)
	}
	if n.ModelInputSchemaBudget < 0 {
		return Naming{}, fmt.Errorf("naming: %s: model_input_schema_budget is %d: use a number of characters, or 0 to leave the model schema out", name, n.ModelInputSchemaBudget)
	}
	if err := n.Paths.checkRelative(); err != nil {
		return Naming{}, fmt.Errorf("naming: %s: %w", name, err)
	}
	if err := n.Deps.checkRelative(); err != nil {
		return Naming{}, fmt.Errorf("naming: %s: %w", name, err)
	}
	if err := n.Cache.checkRelative(); err != nil {
		return Naming{}, fmt.Errorf("naming: %s: %w", name, err)
	}
	if err := n.DerivedFields.FieldNames().Validate(); err != nil {
		return Naming{}, fmt.Errorf("naming: %s: %w", name, err)
	}
	if err := n.ImplementationPaths.check(); err != nil {
		return Naming{}, fmt.Errorf("naming: %s: %w", name, err)
	}
	if err := n.SQL.check(); err != nil {
		return Naming{}, fmt.Errorf("naming: %s: %w", name, err)
	}
	if err := n.Go.check(); err != nil {
		return Naming{}, fmt.Errorf("naming: %s: %w", name, err)
	}
	if err := n.Rust.check(); err != nil {
		return Naming{}, fmt.Errorf("naming: %s: %w", name, err)
	}
	if err := n.GoAPI.check(); err != nil {
		return Naming{}, fmt.Errorf("naming: %s: %w", name, err)
	}
	if err := n.RustAPI.check(); err != nil {
		return Naming{}, fmt.Errorf("naming: %s: %w", name, err)
	}
	if err := n.TypeScript.check(); err != nil {
		return Naming{}, fmt.Errorf("naming: %s: %w", name, err)
	}
	if err := n.Python.check(); err != nil {
		return Naming{}, fmt.Errorf("naming: %s: %w", name, err)
	}
	if err := checkImports(n.Imports); err != nil {
		return Naming{}, fmt.Errorf("naming: %s: %w", name, err)
	}
	if err := n.Tasks.check(n.Imports); err != nil {
		return Naming{}, fmt.Errorf("naming: %s: %w", name, err)
	}
	if n.TypeComments != TypeCommentsAttached && n.TypeComments != TypeCommentsLeading {
		return Naming{}, fmt.Errorf("naming: %s: type_comments is %q: use %q or %q", name, n.TypeComments, TypeCommentsAttached, TypeCommentsLeading)
	}
	if n.PrivateRemarks != PrivateRemarksKeep && n.PrivateRemarks != PrivateRemarksDrop {
		return Naming{}, fmt.Errorf("naming: %s: private_remarks is %q: use %q or %q", name, n.PrivateRemarks, PrivateRemarksKeep, PrivateRemarksDrop)
	}
	if n.ValuesSchemaWithoutEnvVars != ValuesSchemaWrite && n.ValuesSchemaWithoutEnvVars != ValuesSchemaSkip {
		return Naming{}, fmt.Errorf("naming: %s: values_schema_without_env_vars is %q: use %q or %q", name, n.ValuesSchemaWithoutEnvVars, ValuesSchemaWrite, ValuesSchemaSkip)
	}
	if b := n.Behaviors; b != "" && (filepath.IsAbs(b) || strings.Contains(b, `\`) || filepath.ToSlash(filepath.Clean(b)) != b) {
		return Naming{}, fmt.Errorf("naming: %s: behaviors is %q: a clean slash-separated directory relative to the schemas root", name, b)
	}
	n = n.OrDefault()
	if !historyActorSettingRE.MatchString(n.HistoryActorSetting) {
		return Naming{}, fmt.Errorf("naming: %s: history_actor_setting %q is not a custom Postgres setting name: use two or more identifiers (letters, digits and _, not starting with a digit) joined by dots", name, n.HistoryActorSetting)
	}
	if !identityPermissionPrefixRE.MatchString(n.IdentityPermissionPrefix) {
		return Naming{}, fmt.Errorf("naming: %s: identity_permission_prefix %q is not a permission's form: use segments of letters, digits, _ and - joined by dots", name, n.IdentityPermissionPrefix)
	}
	if !vendorExtensionPrefixRE.MatchString(n.VendorExtensionPrefix) {
		return Naming{}, fmt.Errorf("naming: %s: vendor_extension_prefix %q is not an OpenAPI/JSON vendor extension prefix: start with \"x-\" followed by a letter or digit and letters, digits, _ or -", name, n.VendorExtensionPrefix)
	}
	for _, module := range []struct{ key, path string }{
		{"go_module_root", n.GoModuleRoot},
		{"scalar_go_module", n.ScalarGoModule},
		{"schema_ir_go_module", n.SchemaIRGoModule},
		{"schema_runtime_go_module", n.SchemaRuntimeGoModule},
		{"http_runtime_go_module", n.HTTPRuntimeGoModule},
		{"ptr_go_module", n.PtrGoModule},
		{"versiongraph_go_module", n.VersionGraphGoModule},
		{"rules_go_module", n.RulesGoModule},
		{"formulas_go_module", n.FormulasGoModule},
	} {
		if !goModulePathRE.MatchString(module.path) {
			return Naming{}, fmt.Errorf("naming: %s: %s %q is not a Go module path: use slash-separated elements of letters, digits, '.', '_', '~' and '-' (#1223)", name, module.key, module.path)
		}
	}
	return n, nil
}

// goModulePathRE is the paths the Go module keys accept: slash-separated
// elements of the characters a Go module path takes, so the path sits in
// a go.mod directive and a Go import unquoted and whole.
var goModulePathRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._~-]*(/[A-Za-z0-9._~-]+)*$`)

// vendorExtensionPrefixRE is the prefixes vendor_extension_prefix accepts:
// an OpenAPI/JSON vendor extension prefix starting with "x-" followed by
// safe key characters.
var vendorExtensionPrefixRE = regexp.MustCompile(`^x-[A-Za-z0-9][A-Za-z0-9_-]*$`)

// identityPermissionPrefixRE is the prefixes identity_permission_prefix
// accepts: the form of a permission (D50), so the prefix and the suffix the
// routes add make one.
var identityPermissionPrefixRE = regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*$`)

// historyActorSettingRE is the setting names history_actor_setting accepts:
// dotted identifiers, the form Postgres takes for a custom setting, so the
// name also sits in a generated SQL string literal without quoting.
var historyActorSettingRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)+$`)

// jsdocTagRE is the tag names scalar_jsdoc_tag accepts: an identifier, so
// the tag parses as one in a JSDoc comment and cannot close the comment.
var jsdocTagRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

var (
	activeMu sync.RWMutex
	active   = Default()
)

// Active returns the process-wide naming, the fallback for the two packages
// with no options path: the schema writer (format) and schemadeps (the
// depfile build-all emits). Everything reached from
// generator.Run reads Options.Naming and the loader reads
// loader.WithNaming; new code should take the value as a parameter rather
// than read it here.
func Active() Naming {
	activeMu.RLock()
	defer activeMu.RUnlock()
	return active
}

// SetActive replaces the process-wide naming. Only the CLI commands call it,
// once, after loading the file and before any work runs. Tests that call it
// must restore Default() in t.Cleanup. Empty fields fall back to the
// defaults.
func SetActive(n Naming) {
	activeMu.Lock()
	defer activeMu.Unlock()
	active = n.OrDefault()
}
