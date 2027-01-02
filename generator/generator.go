// Package generator is the public face of superschematic's generators: the
// entry points that assemble a registry with the core generators and run a
// kind's generator pipeline, which an extension module calls from its tests
// and generators.
//
// The core generators live in internal/generator, whose closures call the
// generator tree's internals, and internal/generator imports the registry
// package. The registry therefore cannot hold these entry points without an
// import cycle, and the generator tree is not public, so every identifier
// here forwards to an implementation under internal/generator
// (docs/extension-model.md section 3.1).
//
// Design: docs/extension-model.md sections 3.2, 7.1 and 10.
package generator

import (
	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
	"github.com/parable-work/superschematic/internal/generator/rustutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// RustVersion is the rust-version an extension can use to match the
// generated Rust API crate.
const RustVersion = rustutil.RustVersion

// RustAPI is the Rust REST API crate the api generator writes for a
// service whose API language is Rust (D39): its crate names, and each
// operation, mounted (Endpoints), manual (ManualEndpoints) or the user
// model's, which the identity runtime serves (IdentityEndpoints, D50), as a
// RustEndpoint with its Args struct, its arguments (RustParam), its input
// (RustInput), its page when it is @paginated (RustPage, D60), its result
// type and its auth rules. Identity is set when the crate authenticates
// with the identity runtime. A mounted endpoint whose Behavior is set is a
// table's behavior operation (D103), which the crate's handler runs through
// the behaviors' core: no namespace trait has a method for it, so nothing
// calls it in-process. RustAPIOf returns it.
type (
	RustAPI      = rustrestgen.APIOutput
	RustEndpoint = rustrestgen.EndpointInfo
	RustParam    = rustrestgen.ParamInfo
	RustInput    = rustrestgen.InputInfo
	RustPage     = rustrestgen.PageInfo
)

// Assemble runs the whole sequence: registry.New, RegisterCore,
// Use(exts...), the project's own behaviors, Finalize. It is what a
// superschematic binary calls once per process; see
// internal/generator.Assemble.
func Assemble(n registry.Naming, exts ...registry.Extension) (*registry.Registry, error) {
	return generator.Assemble(n, exts...)
}

// RegisterCore adds the core generators and build-all hooks to reg; see
// internal/generator.RegisterCore. Call it between registry.New and Use
// (the assembly sequence in docs/extension-model.md section 3.2).
func RegisterCore(reg *registry.Registry) error { return generator.RegisterCore(reg) }

// Run resolves schema's kind in opts.Registry and runs the kind's generator
// pipeline; see internal/generator.Run. Extension tests use it to exercise
// their generators against a loaded fixture.
func Run(schema *ir.Schema, cfg *registry.SchemaConfig, opts registry.Options) (*registry.Result, error) {
	return generator.Run(schema, cfg, opts)
}

// RustAPIOf is the Rust REST API crate the api generator writes for the
// service c generates, as the generator builds it; (nil, nil) for a schema
// without operations. It does not read the outputs block: an extension
// that writes Rust beside the crate checks that the service's API language
// is Rust. See internal/generator.RustAPIOf.
func RustAPIOf(c registry.GenerateContext) (*RustAPI, error) { return generator.RustAPIOf(c) }

// RustAPIOfService is the Rust REST API crate the api generator writes for
// service, a dependency of the service c generates, as that service's own
// build makes it; (nil, nil) when its config generates no API server, its
// server is not Rust, or it has no operations. An extension that calls the
// dependency's crate in-process reads its operations here. See
// internal/generator.RustAPIOfService.
func RustAPIOfService(c registry.GenerateContext, service string) (*RustAPI, error) {
	return generator.RustAPIOfService(c, service)
}

// APIDir is the directory the api generator writes service's server to
// under outputRoot, the Rust crate's directory for a Rust API; see
// internal/generator.APIDir.
func APIDir(outputRoot, service string) string { return generator.APIDir(outputRoot, service) }

// StandaloneDir is the directory the api generator writes service's
// standalone package to under outputRoot when its config sets
// outputs.api.standalone (#1098): the entry and the script of its
// standalone bundle, openapi.json and mcp-manifest.json; see
// internal/generator.StandaloneDir.
func StandaloneDir(outputRoot, service string) string {
	return generator.StandaloneDir(outputRoot, service)
}

// TypesDir is the directory the types generator writes service's types in
// lang ("go", "typescript", "rust", ...) to under outputRoot; see
// internal/generator.TypesDir.
func TypesDir(outputRoot, lang, service string) string {
	return generator.TypesDir(outputRoot, lang, service)
}

// PydanticModelJSONSchema is the JSON Schema of typeName, a model of the
// Python type package the types generator writes for the service c
// generates: the bytes Python writes for
//
//	schema = Model.model_json_schema(by_alias=True)
//	schema["$schema"] = "https://json-schema.org/draft/2020-12/schema"
//	json.dumps(schema, indent=2, sort_keys=True) + "\n"
//
// so a file an extension writes from it is the one that Python step would
// write, with no Python in the build. It supports the shapes a parameter
// contract uses (the schema's own object types, standard scalars, the
// string, number and boolean primitives, lists, maps and optional fields)
// and returns an error naming any other. It is an error when the service
// generates no Python types. A pattern is the one the generated scalar
// compiles, Python's dialect of the schema's. See
// internal/generator.PydanticModelJSONSchema.
func PydanticModelJSONSchema(c registry.GenerateContext, typeName string) ([]byte, error) {
	return generator.PydanticModelJSONSchema(c, typeName)
}

// PythonTypesModuleDir is the directory of the module the types generator
// writes the Python types of the service c generates into, inside
// TypesDir(root, "python", service): the directory Python imports, which a
// file shipped with the package goes in. See
// internal/generator.PythonTypesModuleDir.
func PythonTypesModuleDir(c registry.GenerateContext) string {
	return generator.PythonTypesModuleDir(c)
}
