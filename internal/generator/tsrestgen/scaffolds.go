package tsrestgen

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// ScaffoldReadmeOutput is the template data for scaffold-readme.tmpl.
type ScaffoldReadmeOutput struct {
	SchemaName     string
	PackageName    string
	RuntimePackage string
	Namespaces     []ScaffoldNamespaceOutput
	HasManual      bool
	HasBehaviors   bool
	HasTables      bool
	HasIdentity    bool
}

// ScaffoldNamespaceOutput is the template data for scaffold-namespace.tmpl.
type ScaffoldNamespaceOutput struct {
	SchemaName     string
	PackageName    string
	RuntimePackage string
	Namespace      NamespaceInfo
	FactoryName    string
	Endpoints      []ScaffoldEndpointEntry
	HasTenancy     bool
}

// ScaffoldEndpointEntry pairs an endpoint with its generated scaffold file stem
// and TypeScript function identifier.
type ScaffoldEndpointEntry struct {
	Endpoint     EndpointInfo
	FileStem     string
	FunctionName string
}

// ScaffoldEndpointOutput is the template data for scaffold-endpoint.tmpl.
type ScaffoldEndpointOutput struct {
	SchemaName     string
	PackageName    string
	RuntimePackage string
	Namespace      NamespaceInfo
	Endpoint       EndpointInfo
	FunctionName   string
	AllowsService  bool
	HasTenancy     bool
}

// WriteScaffolds writes per-route TypeScript implementation scaffold files into
// scaffoldsDir using codegen.WriteScaffolds, skipping any files that already
// exist so service-owned implementations are preserved.
//
// Each implementable namespace gets a directory containing implementation.ts
// (exporting create<Namespace>Implementation) and one kebab-case .ts file per
// implementable operation. Manual routes and router-served operations (user
// model, behaviors, tables, graphs, row features, triage, access grants) are
// omitted, matching Go and Rust scaffolds.
func WriteScaffolds(output *APIOutput, scaffoldsDir string) (*codegen.ScaffoldResult, error) {
	if output == nil {
		return nil, fmt.Errorf("tsrestgen: WriteScaffolds requires a non-nil APIOutput")
	}

	namespaces := make([]string, 0, len(output.Namespaces))
	nsByName := make(map[string]ScaffoldNamespaceOutput, len(output.Namespaces))
	nsList := make([]ScaffoldNamespaceOutput, 0, len(output.Namespaces))
	var endpoints []EndpointInfo

	for _, ns := range output.Namespaces {
		entries := make([]ScaffoldEndpointEntry, 0, len(ns.Endpoints))
		for _, ep := range ns.Endpoints {
			entries = append(entries, ScaffoldEndpointEntry{
				Endpoint:     ep,
				FileStem:     scaffoldFileStem(ep.Name),
				FunctionName: scaffoldFunctionName(ep.Name),
			})
			endpoints = append(endpoints, ep)
		}
		nsOut := ScaffoldNamespaceOutput{
			SchemaName:     output.SchemaName,
			PackageName:    output.PackageName,
			RuntimePackage: output.RuntimePackage,
			Namespace:      ns,
			FactoryName:    "create" + codegen.ToPascalCase(ns.Name) + "Implementation",
			Endpoints:      entries,
			HasTenancy:     output.HasTenancy,
		}
		namespaces = append(namespaces, ns.Name)
		nsByName[ns.Name] = nsOut
		nsList = append(nsList, nsOut)
	}

	readme := ScaffoldReadmeOutput{
		SchemaName:     output.SchemaName,
		PackageName:    output.PackageName,
		RuntimePackage: output.RuntimePackage,
		Namespaces:     nsList,
		HasManual:      len(output.ManualEndpoints) > 0,
		HasBehaviors:   output.HasBehaviors(),
		HasTables:      output.HasTableOperations(),
		HasIdentity:    output.Identity != nil && output.Identity.Routes > 0,
	}

	return codegen.WriteScaffolds(codegen.ScaffoldConfig[EndpointInfo]{
		ScaffoldsDir: scaffoldsDir,
		ReadmeData:   readme,
		Namespaces:   namespaces,
		Endpoints:    endpoints,
		EndpointNamespace: func(ep EndpointInfo) string {
			return ep.Namespace
		},
		NamespaceData: func(namespace string) any {
			return nsByName[namespace]
		},
		EndpointData: func(namespace string, ep EndpointInfo) any {
			nsOut := nsByName[namespace]
			return ScaffoldEndpointOutput{
				SchemaName:     output.SchemaName,
				PackageName:    output.PackageName,
				RuntimePackage: output.RuntimePackage,
				Namespace:      nsOut.Namespace,
				Endpoint:       ep,
				FunctionName:   scaffoldFunctionName(ep.Name),
				AllowsService:  ep.ServiceCallers != nil && ep.ServiceCallers.Mode == ir.ServiceCallersAllow,
				HasTenancy:     output.HasTenancy,
			}
		},
		EndpointFileName: func(ep EndpointInfo) string {
			return scaffoldFileStem(ep.Name) + ".ts"
		},
		ImplFileName: "implementation.ts",
		GenerateFile: func(templateName, outputPath string, data any) error {
			switch templateName {
			case "scaffold-struct.tmpl":
				templateName = "scaffold-namespace.tmpl"
			case "scaffold-impl.tmpl":
				templateName = "scaffold-endpoint.tmpl"
			}
			return generateFile(templateName, outputPath, data)
		},
	})
}

func scaffoldFileStem(name string) string {
	stem := strings.ReplaceAll(codegen.ToSnakeCase(name), "_", "-")
	if stem == "" || stem == "implementation" {
		return stem + "-endpoint"
	}
	return stem
}

// tsReservedWords are ECMAScript/TypeScript identifiers that cannot be used as
// standalone function declarations.
var tsReservedWords = map[string]bool{
	"await": true, "break": true, "case": true, "catch": true, "class": true,
	"const": true, "continue": true, "debugger": true, "default": true,
	"delete": true, "do": true, "else": true, "enum": true, "export": true,
	"extends": true, "false": true, "finally": true, "for": true,
	"function": true, "if": true, "implements": true, "import": true,
	"in": true, "instanceof": true, "interface": true, "let": true,
	"new": true, "null": true, "package": true, "private": true,
	"protected": true, "public": true, "return": true, "static": true,
	"super": true, "switch": true, "this": true, "throw": true, "true": true,
	"try": true, "typeof": true, "var": true, "void": true, "while": true,
	"with": true, "yield": true,
}

func scaffoldFunctionName(name string) string {
	if tsReservedWords[name] {
		return name + "Handler"
	}
	return name
}
