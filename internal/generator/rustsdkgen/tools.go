package rustsdkgen

import (
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/toolsutil"
)

// ToolDefinition represents a single tool for LLM function calling.
type ToolDefinition struct {
	toolsutil.ToolOperation // the operation as every SDK's tool documents write it

	Name         string           // Namespaced name (e.g. "auth.sendMagicLink")
	OperationID  string           // OpenAPI operation id (the handler name)
	APIID        string           // generated API identifier
	MethodName   string           // Rust SDK method name (e.g. "send_magic_link")
	HTTPMethod   string           // HTTP method e.g., "GET", "POST"
	HTTPPath     string           // HTTP path template e.g., "/api/auth/send-magic-link"
	Description  string           // @docs description, else the comment with an auth note
	RequiresAuth bool             // Whether authentication is required
	Namespace    string           // Namespace for grouping (e.g. "auth")
	IsScopedNS   bool             // Whether the endpoint's namespace hoists a scope parameter
	Parameters   JSONSchemaObject // JSON Schema for parameters
	Returns      JSONSchemaReturn // JSON Schema for return type
	PathParams   []ToolPathParam  // Path parameters for invocation helpers
	HasInput     bool             // Whether endpoint has input type
	InputType    string           // Input type name when HasInput
	ScalarArgs   []ToolScalarArg  // Scalar arguments (not path params)
	QueryArgs    []ToolQueryArg   // Query arguments, with shape and bounds
	Encrypted    bool             // Whether endpoint payload must be encrypted
}

type ToolPathParam = toolsutil.ToolPathParam
type ToolScalarArg = toolsutil.ToolScalarArg
type ToolQueryArg = toolsutil.ToolQueryArg
type JSONSchemaObject = toolsutil.JSONSchemaObject
type JSONSchemaProperty = toolsutil.JSONSchemaProperty
type JSONSchemaReturn = toolsutil.JSONSchemaReturn

// ToolsOutput contains all generated tool definitions.
type ToolsOutput struct {
	SchemaName    string                      // Schema name (e.g. "orders-api")
	APIID         string                      // API identifier for the audit document
	SDKStructName string                      // SDK struct name (e.g. "OrdersApiSdk")
	TypesCrate    string                      // Rust types crate
	Keys          apigen.ToolKeys             // vendor keys the documents are written with
	Invocation    apigen.ToolInvocationPolicy // the key and values the documents write a tool's invocation policy with
	Tools         []ToolDefinition            // All tool definitions
	VisibleTools  []ToolDefinition            // Tools with a visible @mcp record: the provider tool lists
	Namespaces    []ToolsNamespace            // Tools grouped by namespace
	Timestamp     string                      // Generation timestamp
}

// SDKClassName is the SDK's struct, under the name the tool documents
// (toolsutil.WriteDocuments) title it with.
func (t *ToolsOutput) SDKClassName() string {
	return t.SDKStructName
}

// ToolsNamespace groups tools by namespace.
type ToolsNamespace struct {
	Name       string           // Namespace name
	StructName string           // Namespace struct name
	Tools      []ToolDefinition // Tools in this namespace
	IsScopedNS bool             // Whether the namespace hoists a scope parameter
}

// GenerateTools generates tool-calling bindings metadata from Rust SDK and API output.
func GenerateTools(sdkOutput *SDKOutput, apiOutput *apigen.APIOutput, clock codegen.Clock) (*ToolsOutput, error) {
	if sdkOutput == nil || len(sdkOutput.Namespaces) == 0 || apiOutput == nil {
		return nil, nil
	}

	output := &ToolsOutput{
		SchemaName:    sdkOutput.SchemaName,
		APIID:         sdkOutput.SchemaName,
		SDKStructName: sdkOutput.SDKStructName,
		TypesCrate:    sdkOutput.TypesCrate,
		Keys:          apiOutput.ToolKeys,
		Invocation:    apiOutput.ToolInvocation.OrDefault(),
		Tools:         []ToolDefinition{},
		VisibleTools:  []ToolDefinition{},
		Namespaces:    []ToolsNamespace{},
		Timestamp:     clock.RFC3339(),
	}

	inputTypeFields := toolsutil.BuildInputTypeFieldsMap(apiOutput)

	endpoints := apiOutput.EndpointsByHandler()
	for _, ns := range sdkOutput.Namespaces {
		toolsNS := ToolsNamespace{Name: ns.Name, StructName: ns.StructName, IsScopedNS: ns.IsScopedNS}
		for _, method := range ns.AllEndpoints() {
			endpoint := endpoints[method.OperationID]
			if endpoint == nil || !endpoint.IsTool() {
				continue
			}
			spec, err := toolsutil.DescribeEndpoint(apiOutput, endpoint, ns.Name, inputTypeFields)
			if err != nil {
				return nil, err
			}
			tool := endpointToTool(endpoint, toolsNS, spec)
			tool.APIID = output.APIID
			if !sdkOutput.MCPDispatch {
				// The model-facing schema is the input of an MCP server
				// that serves the SDK's tools, which a Rust SDK has with
				// its tool dispatch alone.
				tool.ModelInputSchema, tool.ModelInputSchemaFull = "", ""
			}
			toolsNS.Tools = append(toolsNS.Tools, tool)
			output.Tools = append(output.Tools, tool)
			if tool.MCP != nil && !tool.MCP.Hidden {
				output.VisibleTools = append(output.VisibleTools, tool)
			}
		}

		if len(toolsNS.Tools) > 0 {
			output.Namespaces = append(output.Namespaces, toolsNS)
		}
	}

	return output, nil
}

// endpointToTool converts an API endpoint to a tool definition.
func endpointToTool(endpoint *apigen.EndpointInfo, ns ToolsNamespace, spec toolsutil.EndpointTool) ToolDefinition {
	methodName := toRustMethodName(endpoint.Name)
	if marker := endpoint.BehaviorOperation(); marker != nil {
		// A behavior operation's tool is named for its member's method,
		// order.status.transition, and its Rust method is the member's
		// (D103).
		methodName = toRustFieldName(codegen.ToSnakeCase(marker.Use)) + "." + toRustMethodName(codegen.ToSnakeCase(marker.Operation))
	}
	return ToolDefinition{
		ToolOperation: spec.ToolOperation,
		Name:          spec.Name,
		OperationID:   endpoint.HandlerName,
		MethodName:    methodName,
		HTTPMethod:    strings.ToUpper(endpoint.Method),
		HTTPPath:      endpoint.Path,
		Description:   spec.Description,
		RequiresAuth:  endpoint.RequiresAuth,
		Namespace:     ns.Name,
		IsScopedNS:    ns.IsScopedNS || endpoint.IsScopedEndpoint,
		Parameters:    spec.Parameters,
		Returns:       spec.Returns,
		PathParams:    spec.PathParams,
		HasInput:      endpoint.HasInput,
		InputType:     endpoint.InputType,
		ScalarArgs:    spec.ScalarArgs,
		QueryArgs:     spec.QueryArgs,
		Encrypted:     endpoint.Encrypted,
	}
}
