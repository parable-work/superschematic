package toolsutil

import (
	"fmt"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
)

// EndpointTool holds the shared argument and result schemas of one SDK
// method. Each writer adds its language's method path and call bindings.
type EndpointTool struct {
	ToolOperation
	Name, Description string
	Parameters        JSONSchemaObject
	Returns           JSONSchemaReturn
	PathParams        []ToolPathParam
	QueryArgs         []ToolQueryArg
	ScalarArgs        []ToolScalarArg
}

// DescribeEndpoint derives the tool directly from the API so that its
// parameter keys, validation rules and replay contract agree across SDKs.
func DescribeEndpoint(api *apigen.APIOutput, ep *apigen.EndpointInfo, namespace string, fields map[string][]apigen.Param) (EndpointTool, error) {
	out := EndpointTool{
		Name:       EndpointToolName(*ep),
		PathParams: make([]ToolPathParam, len(ep.PathParams)),
		QueryArgs:  make([]ToolQueryArg, len(ep.QueryParams)),
		ScalarArgs: make([]ToolScalarArg, len(ep.ScalarArgs)),
	}
	method := ep.Name
	if marker := ep.BehaviorOperation(); marker != nil {
		method = marker.Operation
	}
	out.Description = ToolDescription(ep.SDKDescription(), tsutil.ToCamelCase(method), ep.Docs, ep.RequiresAuth, ep.InputChecks, ep.Page, ep.Filter)
	for i, p := range ep.PathParams {
		out.PathParams[i] = ToolPathParam{Name: p.Name, TSName: tsutil.ToCamelCase(p.Name), Type: p.Type, Reference: p.Reference, Description: p.Description, In: p.ValidateIn}
	}
	for i, arg := range ep.ScalarArgs {
		out.ScalarArgs[i] = NewToolScalarArg(arg)
	}
	for i, arg := range ep.QueryParams {
		out.QueryArgs[i] = ToolQueryArg{
			Name: arg.Name, TSName: tsutil.ToCamelCase(arg.Name), Type: arg.Type,
			Required: arg.Required, IsArray: arg.IsArray, IsMap: arg.IsMap,
			ValueRules: arg.ValueRules, Reference: arg.Reference, Search: arg.Search, Sort: arg.Sort,
			Description: arg.Description,
		}
	}
	out.Parameters = BuildParametersSchema(
		out.PathParams, out.QueryArgs, ep.HasInput, ep.InputType, fields, api.TypeUnions, api.TypeEnums, out.ScalarArgs, ep.Encrypted, api.Scalars,
		func(name, tsName string) string {
			if tsName != "" {
				return tsName
			}
			return tsutil.ToCamelCase(name)
		}, api.ToolKeys, ep.Page, ep.Filter, ep.Idempotent,
	)
	out.Returns = BuildEndpointReturnSchema(ep.OutputType, ep.OutputArrayDepth(), ep.Page, api.Scalars)
	out.ToolOperation = NewToolOperation(ep.Title, ep.Docs, ep.MCP, ep.RequiredPerms, ep.HasFileUpload, out.Parameters, api.ToolKeys)
	if err := ValidateReplayContract(out.Parameters, out.ReplayMode, out.IdempotencyKeyPointers, out.ExpectedRevisionPointers); err != nil {
		return EndpointTool{}, fmt.Errorf("operation %s replay contract: %w", ep.HandlerName, err)
	}
	if err := out.SetEntryKeys(api, out.Name, ep.HandlerName, namespace, out.Description, out.Parameters); err != nil {
		return EndpointTool{}, err
	}
	return out, nil
}
