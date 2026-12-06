package rustsdkgen

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/toolsutil"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
)

// toolDispatch is what tool-dispatch.tmpl renders src/tool_dispatch.rs
// from (outputs.sdk.rust.mcpDispatch): a typed call for each tool of the
// SDK's tool documents, by the name tools/schema.json gives it.
type toolDispatch struct {
	SDKStructName string
	// Tools are the tools of tools/schema.json, sorted by name.
	Tools []dispatchTool
}

// AnyDispatches reports whether dispatch_tool calls any tool.
func (d toolDispatch) AnyDispatches() bool {
	return slices.ContainsFunc(d.Tools, dispatchTool.Dispatches)
}

// AnyInput reports whether a tool dispatch_tool calls takes an input,
// whose body the call's shaper is shared for.
func (d toolDispatch) AnyInput() bool {
	return slices.ContainsFunc(d.Tools, func(tool dispatchTool) bool { return tool.Dispatches() && tool.HasInput() })
}

// Filters are the typed filters (D106) dispatch_tool reads a tool's filter
// argument into, in the tools' order.
func (d toolDispatch) Filters() []dispatchFilter {
	var filters []dispatchFilter
	for _, tool := range d.Tools {
		if tool.Dispatches() && tool.Filter != nil {
			filters = append(filters, *tool.Filter)
		}
	}
	return filters
}

// AnyFilterGroups reports whether one of Filters takes groups (#816).
func (d toolDispatch) AnyFilterGroups() bool {
	return slices.ContainsFunc(d.Filters(), func(filter dispatchFilter) bool { return filter.Groups })
}

// dispatchTool is one tool's arm of dispatch_tool. Its arguments are the
// properties of the tool's parameters in tools/schema.json, each bound to
// the place its method takes it: buildToolDispatch refuses a tool whose
// properties and bindings differ, so the dispatch and the document cannot
// drift apart.
type dispatchTool struct {
	// Name is the tool's name in tools/schema.json (order.getOrder).
	Name string
	// Unsupported is why the dispatch cannot call the tool; empty for one
	// it calls.
	Unsupported string
	// Receiver is the expression the method is called on: sdk.order, or
	// sdk.account.pool for a behavior member's.
	Receiver string
	// MethodName is the Rust method.
	MethodName string
	// Keys are every argument the tool takes, sorted.
	Keys []string
	// PathParams are the method's path arguments, in order.
	PathParams []dispatchField
	// InputType is the method's input type; InputFields are its fields,
	// the tool argument and the wire name of each.
	InputType   string
	InputFields []dispatchField
	// InputStruct is the method's input struct of body or query arguments
	// (<Operation>Input), by its path; ScalarArgs are its fields.
	InputStruct string
	ScalarArgs  []dispatchField
	// QueryStruct is the method's query struct, by its path; QueryFields
	// are its fields.
	QueryStruct string
	QueryFields []dispatchField
	// Filter is the tool's filter argument (D106), which the dispatch reads
	// into the method's typed filter (#1009); nil without one.
	Filter *dispatchFilter
	// IdempotencyKey is the tool argument that carries the call's
	// Idempotency-Key in the method's options (D140); empty without one.
	IdempotencyKey string
	// Binary reports whether the method answers a stream.
	Binary bool
}

// Dispatches reports whether dispatch_tool calls the tool.
func (t dispatchTool) Dispatches() bool { return t.Unsupported == "" }

// HasInput reports whether the method takes an input, of its type or of
// its arguments.
func (t dispatchTool) HasInput() bool { return t.InputType != "" || t.InputStruct != "" }

// dispatchField is one tool argument and the place it goes.
type dispatchField struct {
	// Key is the argument's name in the tool's parameters.
	Key string
	// Name is the wire name: the input type's field.
	Name string
	// RustName is the Rust binding: the method's argument or the struct's
	// field.
	RustName string
	// RustType is the path argument's type.
	RustType string
	// Filter marks the query struct's filter field, which the dispatch
	// reads from the argument as the method's typed filter.
	Filter bool
}

// dispatchFilter is a tool's filter argument (D106) and the typed filter
// of its method that the dispatch reads it into.
type dispatchFilter struct {
	// Key is the argument's name in the tool's parameters.
	Key string
	// Struct is the method's filter struct (<Operation>Filter), by its
	// path.
	Struct string
	// Fields are its members, in FilterBy's order.
	Fields []dispatchFilterField
	// Groups is set when the filter takes groups (#816), the struct's or.
	Groups bool
}

// dispatchFilterField is one member of a dispatchFilter.
type dispatchFilterField struct {
	// Name is the item's field, as the argument names it; RustName is the
	// filter struct's member.
	Name     string
	RustName string
	// Reader is the dispatch's function that reads the member's shape:
	// filter_equals, filter_ordered or filter_text.
	Reader string
}

// dispatchTarget is where a tool's method lives in the SDK.
type dispatchTarget struct {
	namespace NamespaceInfo
	member    *MemberInfo
	endpoint  EndpointInfo
}

// toolKey is the name a tool's parameters give an argument, as
// endpointToTool's key function writes it.
func toolKey(name string) string { return tsutil.ToCamelCase(name) }

// buildToolDispatch builds the dispatch of the SDK's tools: one arm per
// tool of tools (the tools tools/schema.json is written from), calling the
// tool's method in output.
func buildToolDispatch(output *SDKOutput, apiOutput *apigen.APIOutput, tools *ToolsOutput) (*toolDispatch, error) {
	targets := map[string]dispatchTarget{}
	for _, ns := range output.Namespaces {
		for _, endpoint := range ns.Endpoints {
			targets[endpoint.OperationID] = dispatchTarget{namespace: ns, endpoint: endpoint}
		}
		for i := range ns.Members {
			for _, endpoint := range ns.Members[i].Endpoints {
				targets[endpoint.OperationID] = dispatchTarget{namespace: ns, member: &ns.Members[i], endpoint: endpoint}
			}
		}
	}
	inputTypeFields := toolsutil.BuildInputTypeFieldsMap(apiOutput)

	dispatch := &toolDispatch{SDKStructName: output.SDKStructName}
	for _, tool := range tools.Tools {
		target, ok := targets[tool.OperationID]
		if !ok {
			return nil, fmt.Errorf("tool dispatch: tool %s names operation %s, which the SDK has no method for", tool.Name, tool.OperationID)
		}
		arm, err := dispatchToolOf(tool, target, inputTypeFields)
		if err != nil {
			return nil, fmt.Errorf("tool dispatch: tool %s: %w", tool.Name, err)
		}
		dispatch.Tools = append(dispatch.Tools, arm)
	}
	sort.Slice(dispatch.Tools, func(i, j int) bool { return dispatch.Tools[i].Name < dispatch.Tools[j].Name })
	for i := 1; i < len(dispatch.Tools); i++ {
		if dispatch.Tools[i].Name == dispatch.Tools[i-1].Name {
			return nil, fmt.Errorf("tool dispatch: two tools are named %s", dispatch.Tools[i].Name)
		}
	}
	return dispatch, nil
}

// dispatchToolOf is the arm of one tool, whose method is target's.
func dispatchToolOf(tool ToolDefinition, target dispatchTarget, inputTypeFields map[string][]apigen.Param) (dispatchTool, error) {
	ns, endpoint := target.namespace, target.endpoint
	arm := dispatchTool{Name: tool.Name, MethodName: endpoint.MethodName, Receiver: "sdk." + ns.FieldName}
	if target.member != nil {
		arm.Receiver += "." + target.member.FieldName
	}
	switch {
	case ns.IsScopedNS:
		arm.Unsupported = "a scoped namespace"
	case endpoint.HasFileUpload:
		arm.Unsupported = "a file upload"
	case endpoint.FileDownload:
		arm.Unsupported = "a file download"
	case endpoint.HasEncryptedBody || endpoint.Encrypted:
		arm.Unsupported = "an encrypted body"
	}
	if arm.Unsupported != "" {
		return arm, nil
	}

	module := "crate::namespaces::" + ns.ModuleName + "::"
	bound := map[string]bool{}
	bind := func(key string) string {
		bound[key] = true
		return key
	}
	for _, param := range endpoint.PathParams {
		arm.PathParams = append(arm.PathParams, dispatchField{Key: bind(toolKey(param.Name)), RustName: param.RustName, RustType: param.RustType})
	}
	if endpoint.HasQueryParams {
		arm.QueryStruct = module + endpoint.QueryStructName
		for _, param := range endpoint.QueryParams {
			field := dispatchField{Key: bind(toolKey(param.Name)), RustName: param.RustName, Filter: param.FilterFields != nil}
			if field.Filter {
				arm.Filter = dispatchFilterOf(field.Key, module, param, endpoint.Filter)
			}
			arm.QueryFields = append(arm.QueryFields, field)
		}
	}
	switch {
	case endpoint.HasInput:
		arm.InputType = endpoint.InputType
		for _, field := range inputTypeFields[endpoint.InputSchemaName] {
			arm.InputFields = append(arm.InputFields, dispatchField{Key: bind(toolKey(field.Name)), Name: field.Name})
		}
	case endpoint.HasScalarArgs:
		arm.InputStruct = module + endpoint.ScalarInputStructName
		for _, arg := range endpoint.ScalarArgs {
			arm.ScalarArgs = append(arm.ScalarArgs, dispatchField{Key: bind(toolKey(arg.Name)), Name: arg.Name, RustName: arg.RustName})
		}
	}
	// An @idempotent operation's key is an option of the call unless the
	// operation takes an argument of that name itself (D140).
	if endpoint.Idempotent && !bound[toolsutil.IdempotencyKeyParam] {
		arm.IdempotencyKey = bind(toolsutil.IdempotencyKeyParam)
	}
	arm.Binary = endpoint.BinaryStreamContentType != ""

	arm.Keys = slices.Sorted(maps.Keys(bound))
	if properties := slices.Sorted(maps.Keys(tool.Parameters.Properties)); !slices.Equal(properties, arm.Keys) {
		return arm, fmt.Errorf("its parameters in tools/schema.json are %s, and its method %s takes %s",
			strings.Join(properties, ", "), endpoint.MethodName, strings.Join(arm.Keys, ", "))
	}
	return arm, nil
}

// dispatchFilterOf is the filter argument key of a tool, read into the
// filter struct of its method's query field param, which module holds: a
// member per field of filter, the operation's FilterBy, read by the shape
// its operators give, as convertFilterFields types it.
func dispatchFilterOf(key, module string, param QueryParam, filter *apigen.FilterInfo) *dispatchFilter {
	out := &dispatchFilter{Key: key, Struct: module + param.RustType, Groups: param.FilterGroups}
	for i, field := range param.FilterFields {
		out.Fields = append(out.Fields, dispatchFilterField{
			Name:     field.Name,
			RustName: field.RustName,
			Reader:   "filter_" + strings.ToLower(filter.Fields[i].Shape()),
		})
	}
	return out
}
