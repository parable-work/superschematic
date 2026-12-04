package gosdkgen

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/loader"
)

// toolBindingService is a schema local to this package's testdata with one
// operation of each argument shape, so its operations change no other
// generator's goldens.
const toolBindingService = "tool-binding-api"

// writeToolBindingSDK writes the Go SDK of a service, with its tool
// documents, and returns the SDK output and the directory.
func writeToolBindingSDK(t *testing.T, serviceDir, service string) (*SDKOutput, string) {
	t.Helper()
	schema, err := loader.LoadService(filepath.Join(serviceDir, service))
	if err != nil {
		t.Fatalf("load %s: %v", service, err)
	}
	apiOutput, err := apigen.Generate(schema, apigen.Options{
		Provider:    sessionauth.Provider{},
		SchemaName:  service,
		ModulePath:  "example.com/schemas/api/" + service,
		TypesModule: "example.com/schemas/types/go/" + service,
		Clock:       nestedArraysClock,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	sdkOutput, err := Generate(apiOutput, "example.com/schemas/sdk/go/"+service, "sdk", nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	outDir := t.TempDir()
	if err := WriteSDKWithTools(sdkOutput, apiOutput, outDir, t.TempDir(), nestedArraysClock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}
	return sdkOutput, outDir
}

// goMethodParams parses the generated namespace files and returns each
// method's parameter types after its context, keyed "Struct.Method".
func goMethodParams(t *testing.T, outDir string) map[string][]string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(outDir, "namespaces", "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	methods := map[string][]string{}
	fset := token.NewFileSet()
	for _, path := range files {
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || len(fn.Recv.List) != 1 {
				continue
			}
			recv := types.ExprString(fn.Recv.List[0].Type)
			if star, ok := fn.Recv.List[0].Type.(*ast.StarExpr); ok {
				recv = types.ExprString(star.X)
			}
			var params []string
			for _, field := range fn.Type.Params.List {
				typ := types.ExprString(field.Type)
				if typ == "context.Context" {
					continue
				}
				names := len(field.Names)
				if names == 0 {
					names = 1
				}
				for range names {
					params = append(params, typ)
				}
			}
			methods[recv+"."+fn.Name.Name] = params
		}
	}
	return methods
}

// bindingTool is one tool of tools/mcp-binding.json.
type bindingTool struct {
	ToolName   string `json:"toolName"`
	MethodArgs []struct {
		Position int      `json:"position"`
		Kind     string   `json:"kind"`
		Target   string   `json:"target"`
		Sources  []string `json:"sources"`
	} `json:"methodArgs"`
}

// readJSON decodes a generated document.
func readJSON(t *testing.T, path string, into any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, into); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
}

// checkBindingsMatchGoMethods checks each tool's method arguments in the Go
// SDK's tools/mcp-binding.json against the parameters of the Go method the
// SDK generated for the operation: positions run 0, 1, 2 in order, a path
// argument fills one parameter per path parameter, an input argument is of
// kind "input" and fills the one parameter of the type InputGoType names, a
// query argument fills the query struct and an option argument the
// encryption options, and every parameter is filled. It returns the tools
// whose input argument the Go method takes as a struct of the scalar
// arguments.
func checkBindingsMatchGoMethods(t *testing.T, sdkOutput *SDKOutput, outDir string) []string {
	t.Helper()
	type goMethod struct {
		key string
		ep  EndpointInfo
	}
	byOperation := map[string]goMethod{}
	for _, ns := range sdkOutput.Namespaces {
		for _, ep := range ns.Endpoints {
			byOperation[ep.OperationID] = goMethod{ns.StructName + "." + ep.MethodName, ep}
		}
		for _, member := range ns.Members {
			for _, ep := range member.Endpoints {
				byOperation[ep.OperationID] = goMethod{member.StructName + "." + ep.MethodName, ep}
			}
		}
	}
	methods := goMethodParams(t, outDir)

	var schemaDoc struct {
		Tools []struct {
			Name        string `json:"name"`
			OperationID string `json:"operationId"`
		} `json:"tools"`
	}
	readJSON(t, filepath.Join(outDir, "tools", "schema.json"), &schemaDoc)
	operations := map[string]string{}
	for _, tool := range schemaDoc.Tools {
		operations[tool.Name] = tool.OperationID
	}
	var bindingDoc struct {
		Tools []bindingTool `json:"tools"`
	}
	readJSON(t, filepath.Join(outDir, "tools", "mcp-binding.json"), &bindingDoc)
	if len(bindingDoc.Tools) == 0 {
		t.Fatal("tools/mcp-binding.json has no tools")
	}

	var scalarInputs []string
	for _, tool := range bindingDoc.Tools {
		method, ok := byOperation[operations[tool.ToolName]]
		if !ok {
			t.Errorf("%s: no Go method for operation %q", tool.ToolName, operations[tool.ToolName])
			continue
		}
		params, ok := methods[method.key]
		if !ok {
			t.Errorf("%s: the namespace files declare no method %s", tool.ToolName, method.key)
			continue
		}
		ep := method.ep
		next := 0
		take := func(what string) (string, bool) {
			if next >= len(params) {
				t.Errorf("%s: %s binds past the last parameter of %s%v", tool.ToolName, what, method.key, params)
				return "", false
			}
			next++
			return params[next-1], true
		}
		for i, methodArg := range tool.MethodArgs {
			if methodArg.Position != i {
				t.Errorf("%s: method argument %d (%s) has position %d", tool.ToolName, i, methodArg.Target, methodArg.Position)
			}
			switch methodArg.Target {
			case "path":
				for range methodArg.Sources {
					take("a path argument")
				}
			case "input":
				param, ok := take("the input argument")
				if !ok {
					continue
				}
				if methodArg.Kind != "input" {
					t.Errorf("%s: the input argument has kind %q; the Go method takes it as one %s", tool.ToolName, methodArg.Kind, param)
				}
				if param != ep.InputGoType() {
					t.Errorf("%s: the input argument binds parameter %d of type %s, want %s", tool.ToolName, next-1, param, ep.InputGoType())
				}
				if !ep.HasInput {
					scalarInputs = append(scalarInputs, tool.ToolName)
				}
			case "query":
				if param, ok := take("the query argument"); ok && param != "*"+ep.QueryStructName {
					t.Errorf("%s: the query argument binds parameter %d of type %s, want *%s", tool.ToolName, next-1, param, ep.QueryStructName)
				}
			case "options":
				if param, ok := take("the option argument"); ok && param != "*runtime.EncryptedRequestOptions" {
					t.Errorf("%s: the option argument binds parameter %d of type %s", tool.ToolName, next-1, param)
				}
			default:
				t.Errorf("%s: method argument %d has target %q", tool.ToolName, i, methodArg.Target)
			}
		}
		if next != len(params) {
			t.Errorf("%s: the binding fills %d of the %d parameters of %s%v", tool.ToolName, next, len(params), method.key, params)
		}
	}
	return scalarInputs
}

// TestToolBindingsMatchTheGoMethods: the Go SDK's tools/mcp-binding.json
// binds each tool's parameters to the Go method's parameters, whatever the
// operation's shape. A Go method takes an operation's scalar arguments in
// one input struct, so their method argument is of kind "input", not
// "scalar", and an option argument after them takes the next position.
func TestToolBindingsMatchTheGoMethods(t *testing.T) {
	for _, service := range []struct{ dir, name string }{
		{filepath.Join("testdata", "services"), toolBindingService},
		{filepath.Join("..", "apigen", "testdata", "services"), "body-args-api"},
		{filepath.Join("..", "apigen", "testdata", "services"), encryptedBodyService},
	} {
		t.Run(service.name, func(t *testing.T) {
			sdkOutput, outDir := writeToolBindingSDK(t, service.dir, service.name)
			scalarInputs := checkBindingsMatchGoMethods(t, sdkOutput, outDir)
			if len(scalarInputs) == 0 {
				t.Errorf("no tool of %s takes scalar arguments; the test checks none", service.name)
			}
		})
	}
}

// TestToolBindingFixtureCoversEachShape: tool-binding-api's operations are
// the shapes TestToolBindingsMatchTheGoMethods checks, and its scalar
// arguments are bound as the Go input struct.
func TestToolBindingFixtureCoversEachShape(t *testing.T) {
	sdkOutput, outDir := writeToolBindingSDK(t, filepath.Join("testdata", "services"), toolBindingService)
	var bindingDoc struct {
		Tools []bindingTool `json:"tools"`
	}
	readJSON(t, filepath.Join(outDir, "tools", "mcp-binding.json"), &bindingDoc)
	shapes := map[string]string{}
	for _, tool := range bindingDoc.Tools {
		shape := ""
		for _, methodArg := range tool.MethodArgs {
			if shape != "" {
				shape += " "
			}
			shape += methodArg.Kind
		}
		shapes[tool.ToolName] = shape
	}
	scalarInputs := map[string]bool{}
	for _, name := range checkBindingsMatchGoMethods(t, sdkOutput, outDir) {
		scalarInputs[name] = true
	}
	for name, want := range map[string]string{
		"sync.listSyncs":                  "query",
		"sync.readSyncDetail":             "input",
		"sync.readSync":                   "path",
		"sync.readSyncStep":               "path query",
		"sync.countSyncs":                 "",
		"sync.verifyToken":                "input",
		"sync.startSync":                  "input",
		"sync.renameSync":                 "path input",
		"sync.restartSync":                "path input",
		"sync-secrets.setSyncCredentials": "path input option",
	} {
		got, ok := shapes[name]
		if !ok {
			t.Errorf("no tool %s; tools: %v", name, shapes)
			continue
		}
		if got != want {
			t.Errorf("%s method arguments = %q, want %q", name, got, want)
		}
	}
	for _, name := range []string{"sync.readSyncDetail", "sync.verifyToken", "sync.renameSync", "sync-secrets.setSyncCredentials"} {
		if !scalarInputs[name] {
			t.Errorf("%s does not bind scalar arguments as the Go input struct", name)
		}
	}
}
