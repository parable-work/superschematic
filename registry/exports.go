package registry

import (
	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/goutil"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustutil"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	ir "github.com/parable-work/superschematic/ir"
)

// The names below are declared in the generator's leaf packages and the
// loader's schemaconfig, which sit below the registry in the import graph
// and stay internal; the registry re-exports them so an extension in
// another module can name them (docs/extension-model.md section 3.1).

type (
	// SchemaConfig is a loaded schema.config; GenerateContext.Config and
	// loader.LoadServiceWithConfig hand one out.
	SchemaConfig = schemaconfig.SchemaConfig

	// InputDecodeAnswer is an extension's answer to a request body its
	// input type's decoder refuses; RegisterInputDecodeAnswer registers it.
	InputDecodeAnswer = apigen.InputDecodeAnswer
	// ToolSet, Tool, ToolKeys, ToolKeyValue, ToolEntry and ToolEntryKeys
	// are what a ToolHook's Edit and Entry read and return.
	ToolSet       = apigen.ToolSet
	Tool          = apigen.Tool
	ToolKeys      = apigen.ToolKeys
	ToolKeyValue  = apigen.ToolKeyValue
	ToolEntry     = apigen.ToolEntry
	ToolEntryKeys = apigen.ToolEntryKeys

	// EnvConfig is a schema's resolved @envVars contract: the fields an
	// environment-driven configuration exposes, with their types, defaults
	// and @secret marks. GenerateContext.EnvConfig returns one; EnvConfigOf
	// builds one outside a run.
	EnvConfig      = envgen.ConfigOutput
	EnvConfigField = envgen.ConfigField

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
	ExternalUserProvider   = apigen.ExternalUserProvider
	DirectoryUserProvider  = apigen.DirectoryUserProvider
)

const (
	// OpenAPIDocsKey is the vendor-extension key an operation's @docs record
	// is written under in the OpenAPI document; an OpenAPIHook renames it.
	OpenAPIDocsKey = apigen.OpenAPIDocsKey

	// OpenAPIChecksKey, OpenAPIReferenceKey, OpenAPISearchKey and
	// OpenAPISortKey are the vendor-extension keys a type's checks
	// (@check), a value's reference (D61), a search argument's mark (D62)
	// and a sort argument's mark (D60, amended) are written under in the
	// OpenAPI document; an OpenAPIHook renames them.
	OpenAPIChecksKey    = apigen.OpenAPIChecksKey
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

// DefaultToolInvocationPolicy returns the core's invocation policy:
// invocationPolicy, auto or ask, auto by default.
func DefaultToolInvocationPolicy() ToolInvocationPolicy { return apigen.DefaultToolInvocationPolicy() }

// DefaultNaming is the core's naming, the value used when no
// superschematic.toml is found; see internal/generator/naming.Default.
func DefaultNaming() Naming { return naming.Default() }

// LoadNaming reads <schemasRoot>/superschematic.toml, falling back to
// DefaultNaming when the file is absent; see internal/generator/naming.Load.
func LoadNaming(schemasRoot string) (Naming, error) { return naming.Load(schemasRoot) }

// ParseNaming decodes superschematic.toml bytes; name labels errors.
func ParseNaming(data []byte, name string) (Naming, error) { return naming.Parse(data, name) }

// EnvConfigOf resolves schema's @envVars contract under the default naming
// with no dependency schemas, for extensions and tests that hold an IR but
// no run; see internal/generator/envgen.Generate. (nil, nil) when the schema
// declares no @envVars type.
func EnvConfigOf(schema *ir.Schema, schemaName string) (*EnvConfig, error) {
	return envgen.Generate(schema, schemaName)
}

// RustIdentifier is name as a snake_case Rust identifier, a keyword
// escaped, or fallback when nothing is left: how the Rust server and SDK
// name an argument's field; see internal/generator/rustutil.Identifier.
func RustIdentifier(name, fallback string) string { return rustutil.Identifier(name, fallback) }

// RustQuote renders text as a complete Rust string literal.
func RustQuote(text string) string { return rustutil.Quote(text) }

// RustEscapeFormat escapes literal text inside a Rust format string,
// doubling braces and leaving the surrounding quotes to the caller.
func RustEscapeFormat(text string) string { return rustutil.EscapeFormat(text) }

// RustDocText normalizes line breaks and escapes bidirectional controls in
// Rust comments. The caller must prefix each resulting line with a comment marker.
func RustDocText(text string) string { return rustutil.DocText(text) }

// TSQuote renders text as a double-quoted TypeScript and JSON string literal.
func TSQuote(text string) string { return tsutil.QuoteDouble(text) }

// TSQuoteSingle renders text as a single-quoted TypeScript string literal.
func TSQuoteSingle(text string) string { return tsutil.Quote(text) }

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
