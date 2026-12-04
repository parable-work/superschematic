package rustsdkgen

import (
	"fmt"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/toolsutil"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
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
	scalars := apiOutput.Scalars
	if scalars == nil {
		scalars = map[string]apigen.ScalarJSONSchemaInfo{}
	}

	namespaceMeta := make(map[string]NamespaceInfo, len(sdkOutput.Namespaces))
	for _, ns := range sdkOutput.Namespaces {
		namespaceMeta[ns.Name] = ns
	}

	endpointsByNamespace := make(map[string][]apigen.EndpointInfo)
	for _, endpoint := range apiOutput.Endpoints {
		// A webhook has no SDK method, so no tool, as in the TypeScript
		// and Go SDKs, whose tools come from the TypeScript SDK's methods.
		// A @requireService operation has a method, which a service calls,
		// but no tool: no end user's agent can call it.
		if endpoint.IsWebhook || endpoint.ServiceOnly() {
			continue
		}
		nsName := endpoint.Namespace
		if strings.TrimSpace(nsName) == "" {
			nsName = "root"
		}
		endpointsByNamespace[nsName] = append(endpointsByNamespace[nsName], endpoint)
	}

	namespaceNames := make([]string, 0, len(endpointsByNamespace))
	for nsName := range endpointsByNamespace {
		namespaceNames = append(namespaceNames, nsName)
	}
	sort.Strings(namespaceNames)

	for _, nsName := range namespaceNames {
		endpoints := endpointsByNamespace[nsName]
		sort.Slice(endpoints, func(i, j int) bool {
			return endpoints[i].Name < endpoints[j].Name
		})

		nsMeta, hasMeta := namespaceMeta[nsName]
		isScopedNS := hasMeta && nsMeta.IsScopedNS
		if !isScopedNS {
			for _, endpoint := range endpoints {
				if endpoint.IsScopedEndpoint {
					isScopedNS = true
					break
				}
			}
		}

		toolsNS := ToolsNamespace{
			Name:       nsName,
			StructName: nsMeta.StructName,
			Tools:      []ToolDefinition{},
			IsScopedNS: isScopedNS,
		}

		for _, endpoint := range endpoints {
			tool := endpointToTool(endpoint, toolsNS, inputTypeFields, apiOutput.TypeUnions, apiOutput.TypeEnums, scalars, apiOutput.ToolKeys)
			tool.APIID = output.APIID
			if !sdkOutput.MCPDispatch {
				// The model-facing schema is the input of an MCP server
				// that serves the SDK's tools, which a Rust SDK has with
				// its tool dispatch alone.
				tool.ModelInputSchema, tool.ModelInputSchemaFull = "", ""
			}
			if err := toolsutil.ValidateReplayContract(tool.Parameters, tool.ReplayMode, tool.IdempotencyKeyPointers, tool.ExpectedRevisionPointers); err != nil {
				return nil, fmt.Errorf("operation %s replay contract: %w", tool.OperationID, err)
			}
			if err := tool.SetEntryKeys(apiOutput, tool.Name, tool.OperationID, tool.Namespace, tool.Description, tool.Parameters); err != nil {
				return nil, err
			}
			toolsNS.Tools = append(toolsNS.Tools, tool)
			output.Tools = append(output.Tools, tool)
			if tool.MCP != nil && !tool.MCP.Hidden {
				output.VisibleTools = append(output.VisibleTools, tool)
			}
		}

		output.Namespaces = append(output.Namespaces, toolsNS)
	}

	return output, nil
}

// endpointToTool converts an API endpoint to a tool definition.
func endpointToTool(
	endpoint apigen.EndpointInfo,
	ns ToolsNamespace,
	inputTypeFields map[string][]apigen.FieldArgument,
	inputTypeUnions map[string]apigen.ToolUnionInfo,
	inputTypeEnums map[string]apigen.ToolEnumInfo,
	scalars map[string]apigen.ScalarJSONSchemaInfo,
	keys apigen.ToolKeys,
) ToolDefinition {
	toolName := apigen.ToolName(ns.Name, endpoint.Name)
	methodName := toRustMethodName(endpoint.Name)
	if marker := endpoint.BehaviorOperation(); marker != nil {
		// A behavior operation's tool is named for its member's method,
		// order.status.transition, and its Rust method is the member's
		// (D103).
		toolName = toolsutil.BehaviorToolName(ns.Name, marker.Use, marker.Operation)
		methodName = toRustFieldName(codegen.ToSnakeCase(marker.Use)) + "." + toRustMethodName(codegen.ToSnakeCase(marker.Operation))
	}
	description := endpoint.Description
	if endpoint.Docs != nil {
		description = endpoint.Docs.Description
	}
	description = toolsutil.ToolDescription(description, endpoint.Name, endpoint.Docs, endpoint.RequiresAuth, endpoint.Page, endpoint.Filter)

	pathParams := make([]ToolPathParam, len(endpoint.PathParams))
	for i, p := range endpoint.PathParams {
		pathParams[i] = ToolPathParam{
			Name:        p.Name,
			TSName:      tsutil.ToCamelCase(p.Name),
			Type:        p.Type,
			Reference:   p.Reference,
			Description: p.Description,
		}
	}

	scalarArgs := make([]ToolScalarArg, len(endpoint.ScalarArgs))
	for i, arg := range endpoint.ScalarArgs {
		scalarArgs[i] = toolsutil.NewToolScalarArg(arg)
	}
	queryArgs := make([]ToolQueryArg, len(endpoint.QueryParams))
	for i, arg := range endpoint.QueryParams {
		queryArgs[i] = ToolQueryArg{
			Name: arg.Name, TSName: tsutil.ToCamelCase(arg.Name), Type: arg.Type,
			Required: arg.Required, IsArray: arg.IsArray, IsMap: arg.IsMap,
			ValueRules: arg.ValueRules,
			Reference:  arg.Reference, Search: arg.Search, Sort: arg.Sort,
			Description: arg.Description,
		}
	}

	parameters := toolsutil.BuildParametersSchema(
		pathParams, queryArgs, endpoint.HasInput, endpoint.InputType, inputTypeFields, inputTypeUnions, inputTypeEnums,
		scalarArgs, endpoint.Encrypted, scalars,
		func(name, _ string) string {
			return tsutil.ToCamelCase(name)
		},
		keys,
		endpoint.Page,
		endpoint.Filter,
		endpoint.Idempotent,
	)

	return ToolDefinition{
		ToolOperation: toolsutil.NewToolOperation(endpoint.Title, endpoint.Docs, endpoint.MCP, endpoint.RequiredPerms, endpoint.HasFileUpload, parameters, keys),
		Name:          toolName,
		OperationID:   endpoint.HandlerName,
		MethodName:    methodName,
		HTTPMethod:    strings.ToUpper(endpoint.Method),
		HTTPPath:      endpoint.Path,
		Description:   description,
		RequiresAuth:  endpoint.RequiresAuth,
		Namespace:     ns.Name,
		IsScopedNS:    ns.IsScopedNS || endpoint.IsScopedEndpoint,
		Parameters:    parameters,
		Returns:       toolsutil.BuildEndpointReturnSchema(endpoint.OutputType, endpoint.OutputArrayDepth(), endpoint.Page, scalars),
		PathParams:    pathParams,
		HasInput:      endpoint.HasInput,
		InputType:     endpoint.InputType,
		ScalarArgs:    scalarArgs,
		QueryArgs:     queryArgs,
		Encrypted:     endpoint.Encrypted,
	}
}
