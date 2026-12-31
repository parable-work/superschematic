package sdkgen

import (
	"fmt"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/toolsutil"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	ir "github.com/parable-work/superschematic/ir"
)

type ToolPathParam = toolsutil.ToolPathParam
type ToolScalarArg = toolsutil.ToolScalarArg
type ToolQueryArg = toolsutil.ToolQueryArg
type JSONSchemaObject = toolsutil.JSONSchemaObject
type JSONSchemaProperty = toolsutil.JSONSchemaProperty
type JSONSchemaReturn = toolsutil.JSONSchemaReturn

// ToolDefinition represents a single tool for LLM function calling
type ToolDefinition struct {
	toolsutil.ToolOperation // the operation as every SDK's tool documents write it

	Name                 string             // Namespaced name e.g., "auth.sendMagicLink"
	OperationID          string             // OpenAPI operation id
	APIID                string             // API identifier e.g., "orders-api"
	MethodName           string             // SDK method name e.g., "sendMagicLink"
	HTTPMethod           string             // HTTP method e.g., "GET", "POST"
	HTTPPath             string             // HTTP path template e.g., "/api/auth/send-magic-link"
	Description          string             // @docs description, else the comment with an auth note
	RequiresAuth         bool               // Whether authentication is required
	Namespace            string             // Namespace for grouping e.g., "auth"
	IsScopedNS           bool               // Whether the endpoint's namespace hoists a scope parameter
	Parameters           JSONSchemaObject   // JSON Schema for parameters
	ParamTypes           map[string]string  // TypeScript type of each parameter, keyed like Parameters.Properties
	TypeImports          []string           // types-package types ParamTypes names, sorted
	Returns              JSONSchemaReturn   // JSON Schema for return type
	PathParams           []ToolPathParam    // Path parameters for invocation
	HasInput             bool               // Whether endpoint has input type
	InputType            string             // Input type name if HasInput
	InputFields          []ToolInputField   // the input type's fields, in order, if HasInput
	ScalarArgs           []ToolScalarArg    // Scalar arguments (not path params)
	QueryArgs            []ToolQueryArg     // Query arguments, with shape and bounds
	Page                 *apigen.PageInfo   // @paginated (D60): cursor and limit join the query; nil otherwise
	Filter               *apigen.FilterInfo // FilterBy (D106): the filter joins the query; nil otherwise
	FilterParam          string             // the filter's parameter, the argument's name in camelCase; set with Filter
	FilterType           string             // the SDK's type of the filter, which tools/index.ts types the parameter with; set with Filter
	Sort                 *apigen.PageSort   // SortBy (D60, amended): paged or unpaged; nil otherwise
	SortParam            string             // the sort's parameter in camelCase; set with Sort
	SortType             string             // the SDK's type of the sort; set with Sort
	Encrypted            bool               // Whether endpoint payload must be encrypted
	IdempotencyKeyOption bool               // Whether @idempotent adds an idempotencyKey option parameter (#594)
	MCPBinding           MCPToolBinding     // Explicit MCP invocation binding metadata
}

// ToolInputField is one field of a tool's input type: its name in the types
// package, which the SDK method's input takes, and its key in the tool's
// parameters.
type ToolInputField struct {
	Name string
	Key  string
}

// MCPToolBinding, MCPToolArgumentBinding and MCPMethodArgumentBinding are
// the ir wire types, so tools/mcp-binding.json and its Go consumers share
// one field list.
type (
	MCPToolBinding           = ir.ToolBinding
	MCPToolArgumentBinding   = ir.ToolArgumentBinding
	MCPMethodArgumentBinding = ir.ToolMethodArgumentBinding
)

// ToolsOutput contains all generated tool definitions
type ToolsOutput struct {
	SchemaName        string                      // Schema name e.g., "orders-api"
	APIID             string                      // API identifier for MCP binding artifacts
	SDKClassName      string                      // SDK class name e.g., "OrdersApiSDK"
	TypesPackage      string                      // Types package name
	Keys              apigen.ToolKeys             // vendor keys the documents are written with
	Invocation        apigen.ToolInvocationPolicy // the key and values the documents write a tool's invocation policy with
	Tools             []ToolDefinition            // All tool definitions
	TypeImports       []string                    // types-package types tools/index.ts imports, sorted
	FilterTypes       []string                    // the SDK's filter types tools/index.ts imports (D106), sorted
	SortTypes         []string                    // the SDK's sort types tools/index.ts imports (D60, amended), sorted
	VisibleTools      []ToolDefinition            // Tools with a visible @mcp record: the provider tool lists
	Namespaces        []ToolsNamespace            // Tools grouped by namespace
	Timestamp         string                      // Generation timestamp
	MCPBindingVersion string                      // MCP binding manifest schema version

	// HasListOfListsReturns reports whether a tool returns an array of
	// arrays (T[][]), whose return schema nests a second items level.
	HasListOfListsReturns bool
	// HasPagedReturns reports whether a tool returns a page (D60), whose
	// return schema has properties, {items, next}.
	HasPagedReturns bool
	// HasReferences, HasSearch and HasSort report whether a tool's
	// parameters hold a reference (D61), a search argument (D62) or a sort
	// argument (D60, amended), which tools/index.ts then types under the
	// keys' names.
	HasReferences bool
	HasSearch     bool
	HasSort       bool
	// HasFilters reports whether a tool takes a filter (D106), whose
	// members are a value or an object of operators and so have no type
	// of their own: tools/index.ts then leaves a property's type optional.
	HasFilters bool
}

// ToolsNamespace groups tools by namespace for TypeScript generation
type ToolsNamespace struct {
	Name       string           // Namespace name e.g., "auth"
	ClassName  string           // Namespace class name e.g., "AuthNamespace"
	Tools      []ToolDefinition // Tools in this namespace
	IsScopedNS bool             // Whether the namespace hoists a scope parameter
	ScopeParam string           // Name of the hoisted scope parameter if IsScopedNS
}

// GenerateTools generates tool calling bindings from SDK and API output. It
// fails when an operation's @docs replay pointers do not resolve against
// its tool arguments.
func GenerateTools(sdkOutput *SDKOutput, apiOutput *apigen.APIOutput, clock codegen.Clock) (*ToolsOutput, error) {
	if sdkOutput == nil || len(sdkOutput.Namespaces) == 0 {
		return nil, nil
	}

	output := &ToolsOutput{
		SchemaName:        sdkOutput.SchemaName,
		APIID:             sdkOutput.SchemaName,
		SDKClassName:      sdkOutput.SDKClassName,
		TypesPackage:      sdkOutput.TypesPackage,
		Keys:              apiOutput.ToolKeys,
		Invocation:        apiOutput.ToolInvocation.OrDefault(),
		Tools:             []ToolDefinition{},
		VisibleTools:      []ToolDefinition{},
		Namespaces:        []ToolsNamespace{},
		Timestamp:         clock.RFC3339(),
		MCPBindingVersion: "1.0",
	}

	inputTypeFields := toolsutil.BuildInputTypeFieldsMap(apiOutput)
	scalars := apiOutput.Scalars
	typeImports := map[string]bool{}
	filterTypes := map[string]bool{}
	sortTypes := map[string]bool{}

	// A @requireService operation keeps its SDK method, which a service
	// calls, but is no tool: no end user's agent can call it. The SDK
	// endpoint's operation id is the API endpoint's handler name. Nor is an
	// export (#820), whose rows are no answer to a model: its list, a page
	// at a time, is the tool.
	noTool := map[string]bool{}
	for _, endpoint := range apiOutput.Endpoints {
		if endpoint.ServiceOnly() || endpoint.Exports() {
			noTool[endpoint.HandlerName] = true
		}
	}

	for _, ns := range sdkOutput.Namespaces {
		toolsNS := ToolsNamespace{
			Name:       ns.Name,
			ClassName:  ns.ClassName,
			Tools:      []ToolDefinition{},
			IsScopedNS: ns.IsScopedNS,
			ScopeParam: ns.ScopeParamName,
		}

		for _, endpoint := range ns.AllEndpoints() {
			if noTool[endpoint.OperationID] {
				continue
			}
			tool := endpointToTool(output.APIID, endpoint, ns, inputTypeFields, apiOutput.TypeUnions, apiOutput.TypeEnums, scalars, apiOutput.ToolKeys)
			if err := toolsutil.ValidateReplayContract(tool.Parameters, tool.ReplayMode, tool.IdempotencyKeyPointers, tool.ExpectedRevisionPointers); err != nil {
				return nil, fmt.Errorf("operation %s replay contract: %w", tool.OperationID, err)
			}
			if err := tool.SetEntryKeys(apiOutput, tool.Name, tool.OperationID, tool.Namespace, tool.Description, tool.Parameters); err != nil {
				return nil, err
			}
			toolsNS.Tools = append(toolsNS.Tools, tool)
			output.Tools = append(output.Tools, tool)
			for _, name := range tool.TypeImports {
				typeImports[name] = true
			}
			if tool.Returns.Items != nil && tool.Returns.Items.Items != nil {
				output.HasListOfListsReturns = true
			}
			if len(tool.Returns.Properties) > 0 {
				output.HasPagedReturns = true
			}
			holding := tool.Parameters.Holds()
			output.HasReferences = output.HasReferences || holding.Reference
			output.HasSearch = output.HasSearch || holding.Search
			output.HasSort = output.HasSort || holding.Sort
			if tool.Filter != nil {
				output.HasFilters = true
				filterTypes[tool.FilterType] = true
			}
			if tool.Sort != nil {
				sortTypes[tool.SortType] = true
			}
			if tool.MCP != nil && !tool.MCP.Hidden {
				output.VisibleTools = append(output.VisibleTools, tool)
			}
		}

		output.Namespaces = append(output.Namespaces, toolsNS)
	}
	output.TypeImports = sortedSet(typeImports)
	output.FilterTypes = sortedSet(filterTypes)
	output.SortTypes = sortedSet(sortTypes)

	return output, nil
}

// endpointToTool converts an SDK endpoint to a tool definition
func endpointToTool(
	apiID string,
	endpoint EndpointInfo,
	ns NamespaceInfo,
	inputTypeFields map[string][]apigen.Param,
	inputTypeUnions map[string]apigen.ToolUnionInfo,
	inputTypeEnums map[string]apigen.ToolEnumInfo,
	scalars map[string]apigen.ScalarJSONSchemaInfo,
	keys apigen.ToolKeys,
) ToolDefinition {
	toolName := endpoint.ToolName

	description := toolsutil.ToolDescription(endpoint.Description, endpoint.Name, endpoint.Docs, endpoint.RequiresAuth, endpoint.InputChecks, endpoint.Page, endpoint.Filter)

	pathParams := make([]ToolPathParam, len(endpoint.PathParams))
	for i, p := range endpoint.PathParams {
		pathParams[i] = ToolPathParam{
			Name:        p.Name,
			TSName:      p.TSName,
			Type:        p.IRType,
			Reference:   p.Reference,
			Description: p.Description,
			In:          p.In,
		}
	}

	scalarArgs := make([]ToolScalarArg, len(endpoint.ScalarArgs))
	for i, arg := range endpoint.ScalarArgs {
		scalarArgs[i] = toolsutil.NewToolScalarArg(arg.ScalarArg)
	}

	queryArgs := make([]ToolQueryArg, len(endpoint.QueryParams))
	for i, arg := range endpoint.QueryParams {
		queryArgs[i] = ToolQueryArg{
			Name: arg.Name, TSName: tsutil.ToCamelCase(arg.Name), Type: arg.IRType,
			Required: arg.Required, IsArray: arg.IsArray, IsMap: arg.IsMap,
			ValueRules: arg.ValueRules,
			Reference:  arg.Reference, Search: arg.Search, Sort: arg.Sort,
			Description: arg.Description,
		}
	}

	parameters := toolsutil.BuildParametersSchema(
		pathParams, queryArgs, endpoint.HasInput, endpoint.InputType, inputTypeFields, inputTypeUnions, inputTypeEnums,
		scalarArgs, endpoint.Encrypted, scalars,
		func(name, tsName string) string {
			if tsName != "" {
				return tsName
			}
			return tsutil.ToCamelCase(name)
		},
		keys,
		endpoint.Page,
		endpoint.Filter,
		endpoint.Idempotent,
	)
	paramTypes, typeImports := toolParamTSTypes(endpoint, parameters, inputTypeFields, scalars)

	var inputFields []ToolInputField
	if endpoint.HasInput {
		for _, field := range inputTypeFields[endpoint.InputType] {
			inputFields = append(inputFields, ToolInputField{Name: field.Name, Key: tsutil.ToCamelCase(field.Name)})
		}
	}

	binding := buildMCPToolBinding(apiID, toolName, endpoint, ns, inputTypeFields, parameters)
	hasIdempotencyOption := false
	for _, arg := range binding.Arguments {
		if arg.Kind == "option" && arg.Target == "options.idempotencyKey" {
			hasIdempotencyOption = true
			break
		}
	}

	return ToolDefinition{
		ToolOperation:        toolsutil.NewToolOperation(endpoint.Title, endpoint.Docs, endpoint.MCP, endpoint.RequiredPerms, endpoint.HasFileUpload, parameters, keys),
		Name:                 toolName,
		OperationID:          endpoint.OperationID,
		APIID:                apiID,
		MethodName:           endpoint.MethodPath(),
		HTTPMethod:           endpoint.Method,
		HTTPPath:             endpoint.Path,
		Description:          description,
		RequiresAuth:         endpoint.RequiresAuth,
		Namespace:            ns.Name,
		IsScopedNS:           ns.IsScopedNS,
		Parameters:           parameters,
		ParamTypes:           paramTypes,
		TypeImports:          typeImports,
		Returns:              toolsutil.BuildEndpointReturnSchema(endpoint.OutputType, endpoint.OutputArrayDepth(), endpoint.Page, scalars),
		PathParams:           pathParams,
		HasInput:             endpoint.HasInput,
		InputType:            endpoint.InputType,
		InputFields:          inputFields,
		ScalarArgs:           scalarArgs,
		QueryArgs:            queryArgs,
		Page:                 endpoint.Page,
		Filter:               endpoint.Filter,
		FilterParam:          endpoint.FilterParam(),
		FilterType:           endpoint.FilterType,
		Sort:                 endpoint.Sort,
		SortParam:            endpoint.SortParam(),
		SortType:             endpoint.SortType,
		Encrypted:            endpoint.Encrypted,
		IdempotencyKeyOption: hasIdempotencyOption,
		MCPBinding:           binding,
	}
}

// toolParamTSTypes returns the TypeScript type tools/index.ts gives each
// parameter of a tool, keyed like its JSON Schema properties, and the
// types-package types those name. invokeTool passes the parameters to the
// SDK method, which takes the types package's types, so they must match:
// an argument of an enum, object type or union names that type at its list
// and map shape (Shade, Point[][], Record<string, Swatch>), and a field of
// the input type whose type is a scalar takes the input type's own field
// type (PaintInput['at']), because a scalar's TypeScript type is the
// types package's choice (JSDate for a date-time). Anything else is typed
// from its JSON Schema, but a filter (D106), which takes the type the SDK
// method takes it under (CatalogListPartsFilter), exported by the SDK.
func toolParamTSTypes(
	endpoint EndpointInfo,
	parameters JSONSchemaObject,
	inputTypeFields map[string][]apigen.Param,
	scalars map[string]apigen.ScalarJSONSchemaInfo,
) (map[string]string, []string) {
	types := make(map[string]string, len(parameters.Properties))
	for key, prop := range parameters.Properties {
		types[key] = jsonSchemaToTSType(prop)
	}
	imports := map[string]bool{}
	nameType := func(key, typeName string, depth int, isMap bool) bool {
		if _, ok := types[key]; !ok || codegen.IsLanguagePrimitive(typeName) || isScalarType(typeName, scalars) {
			return false
		}
		named := normalizeTSTypeIdentifier(typeName)
		tsType := codegen.WrapArray(named, depth, func(inner string) string { return inner + "[]" })
		if isMap {
			tsType = "Record<string, " + tsType + ">"
		}
		types[key] = tsType
		imports[named] = true
		return true
	}

	// The order BuildParametersSchema adds the properties in.
	for _, param := range endpoint.PathParams {
		nameType(param.TSName, param.IRType, 0, false)
	}
	for _, param := range endpoint.QueryParams {
		depth := 0
		if param.IsArray {
			depth = 1
		}
		nameType(tsutil.ToCamelCase(param.Name), param.IRType, depth, param.IsMap)
	}
	if endpoint.HasInput && endpoint.InputType != "" {
		input := normalizeTSTypeIdentifier(endpoint.InputType)
		for _, field := range inputTypeFields[endpoint.InputType] {
			key := tsutil.ToCamelCase(field.Name)
			if nameType(key, field.Type, field.ArrayDepth(), field.IsMap) {
				continue
			}
			if _, ok := types[key]; ok && isScalarType(field.Type, scalars) {
				types[key] = fmt.Sprintf("%s['%s']", input, field.Name)
				imports[input] = true
			}
		}
	}
	for _, arg := range endpoint.ScalarArgs {
		nameType(tsutil.ToCamelCase(arg.Name), arg.Type, arg.ArrayDepth(), arg.IsMap)
	}
	if endpoint.Filter != nil {
		types[endpoint.FilterParam()] = endpoint.FilterType
	}
	if endpoint.Sort != nil {
		types[endpoint.SortParam()] = endpoint.SortType
	}
	return types, sortedSet(imports)
}

// isScalarType reports whether typeName is a schema scalar, as opposed to a
// language primitive or a generated enum, object type or union. A dotted
// name is a scalar even when the API's scalar table misses it.
func isScalarType(typeName string, scalars map[string]apigen.ScalarJSONSchemaInfo) bool {
	if codegen.IsLanguagePrimitive(typeName) {
		return false
	}
	_, ok := scalars[typeName]
	return ok || strings.Contains(typeName, ".")
}

func sortedSet(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func buildMCPToolBinding(
	apiID string,
	toolName string,
	endpoint EndpointInfo,
	ns NamespaceInfo,
	inputTypeFields map[string][]apigen.Param,
	parameters JSONSchemaObject,
) MCPToolBinding {
	required := make(map[string]struct{}, len(parameters.Required))
	for _, name := range parameters.Required {
		required[name] = struct{}{}
	}

	arguments := make([]MCPToolArgumentBinding, 0)
	methodArgs := make([]MCPMethodArgumentBinding, 0)
	position := 0

	nonScopePathSources := make([]string, 0)
	for _, pathParam := range endpoint.PathParams {
		paramName := pathParam.TSName
		_, isRequired := required[paramName]
		arguments = append(arguments, MCPToolArgumentBinding{
			ToolParameter: paramName,
			Required:      isRequired,
			Kind:          "path",
			Target:        fmt.Sprintf("path.%s", pathParam.Name),
		})
		if ns.IsScopedNS && pathParam.Name == ns.ScopeParamName {
			continue
		}
		nonScopePathSources = append(nonScopePathSources, paramName)
	}
	if len(nonScopePathSources) > 0 {
		methodArgs = append(methodArgs, MCPMethodArgumentBinding{
			Position: position,
			Kind:     "path",
			Target:   "path",
			Sources:  nonScopePathSources,
		})
		position++
	}

	querySources := make([]string, 0, len(endpoint.QueryParams))
	for _, queryParam := range endpoint.QueryParams {
		paramName := tsutil.ToCamelCase(queryParam.Name)
		_, isRequired := required[paramName]
		arguments = append(arguments, MCPToolArgumentBinding{
			ToolParameter: paramName,
			Required:      isRequired,
			Kind:          "query",
			Target:        fmt.Sprintf("query.%s", queryParam.Name),
		})
		querySources = append(querySources, paramName)
	}
	// A filtered endpoint's filter (D106) is a member of the method's query
	// object, which the method writes as the bracket form.
	if endpoint.Filter != nil {
		paramName := endpoint.FilterParam()
		_, isRequired := required[paramName]
		arguments = append(arguments, MCPToolArgumentBinding{
			ToolParameter: paramName,
			Required:      isRequired,
			Kind:          "query",
			Target:        "query." + endpoint.Filter.Argument,
		})
		querySources = append(querySources, paramName)
	}
	// A paged endpoint's cursor and limit (D60) are query parameters the
	// method takes in its query object.
	if endpoint.Page != nil {
		for _, name := range []string{apigen.PageCursorParam, apigen.PageLimitParam} {
			_, isRequired := required[name]
			arguments = append(arguments, MCPToolArgumentBinding{
				ToolParameter: name,
				Required:      isRequired,
				Kind:          "query",
				Target:        "query." + name,
			})
			querySources = append(querySources, name)
		}
	}

	inputPosition := position
	inputSources := make([]string, 0)
	inputKind := ""
	if endpoint.HasInput && endpoint.InputType != "" {
		inputKind = "input"
		if fields, ok := inputTypeFields[endpoint.InputType]; ok {
			for _, field := range fields {
				paramName := tsutil.ToCamelCase(field.Name)
				_, isRequired := required[paramName]
				arguments = append(arguments, MCPToolArgumentBinding{
					ToolParameter: paramName,
					Required:      isRequired,
					Kind:          "input",
					Target:        fmt.Sprintf("input.%s", field.Name),
				})
				inputSources = append(inputSources, paramName)
			}
		}
	} else if len(endpoint.ScalarArgs) > 0 {
		inputKind = "scalar"
		for _, scalarArg := range endpoint.ScalarArgs {
			paramName := tsutil.ToCamelCase(scalarArg.Name)
			_, isRequired := required[paramName]
			arguments = append(arguments, MCPToolArgumentBinding{
				ToolParameter: paramName,
				Required:      isRequired,
				Kind:          "scalar",
				Target:        fmt.Sprintf("input.%s", scalarArg.Name),
			})
			inputSources = append(inputSources, paramName)
		}
	}
	if len(inputSources) > 0 {
		methodArgs = append(methodArgs, MCPMethodArgumentBinding{
			Position: position,
			Kind:     inputKind,
			Target:   "input",
			Sources:  inputSources,
		})
		position++
	}
	// The generated method takes its query object after the input.
	if len(querySources) > 0 {
		methodArgs = append(methodArgs, MCPMethodArgumentBinding{
			Position: position,
			Kind:     "query",
			Target:   "query",
			Sources:  querySources,
		})
		position++
	}

	hasOwnIdempotencyKey := false
	for _, arg := range arguments {
		if arg.ToolParameter == toolsutil.IdempotencyKeyParam {
			hasOwnIdempotencyKey = true
			break
		}
	}
	hasIdempotencyOption := endpoint.Idempotent != nil && !hasOwnIdempotencyKey

	if endpoint.Encrypted || hasIdempotencyOption {
		// Body arguments without an input type are one positional
		// parameter each, and the options follow the query parameter
		// after the last of them.
		if inputKind == "scalar" && len(endpoint.ScalarArgs) > 1 {
			position = inputPosition + len(endpoint.ScalarArgs)
			if len(querySources) > 0 {
				position++
			}
		}
		var optionSources []string
		if endpoint.Encrypted {
			_, isRequired := required["publicEncryptionKey"]
			arguments = append(arguments, MCPToolArgumentBinding{
				ToolParameter: "publicEncryptionKey",
				Required:      isRequired,
				Kind:          "option",
				Target:        "options.publicEncryptionKey",
			})
			optionSources = append(optionSources, "publicEncryptionKey")
		}
		if hasIdempotencyOption {
			_, isRequired := required[toolsutil.IdempotencyKeyParam]
			arguments = append(arguments, MCPToolArgumentBinding{
				ToolParameter: toolsutil.IdempotencyKeyParam,
				Required:      isRequired,
				Kind:          "option",
				Target:        "options.idempotencyKey",
			})
			optionSources = append(optionSources, toolsutil.IdempotencyKeyParam)
		}
		methodArgs = append(methodArgs, MCPMethodArgumentBinding{
			Position: position,
			Kind:     "option",
			Target:   "options",
			Sources:  optionSources,
		})
	}

	scopeParam := ""
	if ns.IsScopedNS {
		scopeParam = ns.ScopeParamName
	}

	return MCPToolBinding{
		ToolName:   toolName,
		APIID:      apiID,
		Namespace:  ns.Name,
		MethodName: endpoint.Name,
		IsScoped:   ns.IsScopedNS,
		ScopeParam: scopeParam,
		Arguments:  arguments,
		MethodArgs: methodArgs,
	}
}

// GetToolByName returns a tool definition by its namespaced name
func (t *ToolsOutput) GetToolByName(name string) *ToolDefinition {
	for i := range t.Tools {
		if t.Tools[i].Name == name {
			return &t.Tools[i]
		}
	}
	return nil
}

// GetToolsForNamespace returns all tools for a given namespace
func (t *ToolsOutput) GetToolsForNamespace(namespace string) []ToolDefinition {
	for _, ns := range t.Namespaces {
		if ns.Name == namespace {
			return ns.Tools
		}
	}
	return nil
}

// formatToolNameForTS formats a tool name for TypeScript constant
// e.g., "auth.sendMagicLink" -> "AUTH_SEND_MAGIC_LINK"
func formatToolNameForTS(name string) string {
	// Replace dots with underscores and convert to screaming snake case
	result := strings.ReplaceAll(name, ".", "_")
	return toScreamingSnakeCase(result)
}

// toScreamingSnakeCase converts camelCase to SCREAMING_SNAKE_CASE,
// treating hyphens as word boundaries.
func toScreamingSnakeCase(s string) string {
	var result strings.Builder
	for i, r := range s {
		if r == '-' {
			result.WriteRune('_')
			continue
		}
		if i > 0 && r >= 'A' && r <= 'Z' {
			result.WriteRune('_')
		}
		result.WriteRune(r)
	}
	return strings.ToUpper(result.String())
}
