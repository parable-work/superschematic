// Package mcptools builds the tool table of an API's MCP endpoint
// (outputs.api.mcp, D81): each visible @mcp tool as tools/list answers it,
// with the operation whose route a tools/call runs through and where each
// argument goes in that route's request. The TypeScript router's mcp.ts and
// the Rust router's src/router/mcp.rs hold the one table (D116), written
// from what tools/schema.json is written from, so a tool is described once
// for both servers and for the SDKs' tool documents. A standalone
// package's mcp-manifest.json is that table too, with what a host needs to
// list and run its tools without the router (Endpoint.Manifest, #1098).
package mcptools

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sdkgen"
	"github.com/parable-work/superschematic/internal/generator/toolsutil"
	ir "github.com/parable-work/superschematic/ir"
)

const (
	// Path is where a router serves the MCP endpoint, the runtimes'
	// MCP_PATH.
	Path = "/api/mcp"
	// ConfirmationArgument is the tools/call argument a confirmation token
	// comes back in (D93), the runtimes' confirmation argument, so a tool
	// that asks takes no argument of its name.
	ConfirmationArgument = "confirmationToken"
	// MetaLimitsKey is the MCP _meta key carrying schema-derived execution
	// limits (rate limits, timeouts, body limits, task TTLs) when declared.
	MetaLimitsKey = "superschematic/limits"
	// MetaBoundariesKey is the MCP _meta key carrying schema-derived
	// boundary rationale (autonomy class, human confirmation, ownership,
	// required permissions) when declared.
	MetaBoundariesKey = "superschematic/boundaries"
)

// ToolLimits describes backend execution limits derived from an operation's
// schema decorators (@rateLimit, @timeout, @bodyLimit, @mcp({ task })).
type ToolLimits struct {
	RateLimitPerMinute int    `json:"rateLimitPerMinute,omitempty"`
	RateLimitKey       string `json:"rateLimitKey,omitempty"`
	TimeoutSeconds     int    `json:"timeoutSeconds,omitempty"`
	MaxBodyBytes       int    `json:"maxBodyBytes,omitempty"`
	TaskTTLSeconds     int    `json:"taskTtlSeconds,omitempty"`
	TaskPollIntervalMs int    `json:"taskPollIntervalMs,omitempty"`
}

// ToolBoundaries describes why a narrow MCP tool enforces a hard boundary
// (autonomy class, human confirmation, ownership check, or permissions).
type ToolBoundaries struct {
	AutonomyClass        string   `json:"autonomyClass,omitempty"`
	AutonomyMode         string   `json:"autonomyMode,omitempty"`
	ConfirmationRequired bool     `json:"confirmationRequired,omitempty"`
	RequireOwnership     bool     `json:"requireOwnership,omitempty"`
	RequiredPermissions  []string `json:"requiredPermissions,omitempty"`
}

// Endpoint is an API's MCP endpoint (D81): the router serves its visible
// @mcp tools at POST /api/mcp, and runs each call through the route of the
// tool's operation.
type Endpoint struct {
	// Tools are the tools the endpoint serves, in the order of the tool
	// documents: each visible @mcp tool whose arguments a JSON call can
	// carry.
	Tools []Tool
	// Left are the visible tools it leaves out, by handle, with why: a file
	// upload, which tool arguments cannot carry, and an encrypted payload,
	// which only the SDK seals.
	Left []string
	// RequiresAuth reports whether the endpoint needs a caller: the
	// identity runtime authenticates the API, or a route of it needs one.
	RequiresAuth bool
	// Confirming are the handles of the tools it runs only once the person
	// confirms the call (D93), whose confirmations it signs with the
	// secret outputs.api.mcpConfirmationKey names.
	Confirming []string
	// Instructions is outputs.api.mcpInstructions: domain guidance returned
	// to MCP clients on initialize unless overridden at runtime.
	Instructions string
	// Events are the SEP-3415 MCP event definitions declared via
	// @mcpEvents/@mcpEvent or @subscribable({ mcpEvent }).
	Events []Event
}

// Event is one SEP-3415 MCP event definition matching the TypeScript, Go,
// and Rust HTTP runtimes' EventDefinition wire format.
type Event struct {
	Name          string          `json:"name"`
	Description   string          `json:"description,omitempty"`
	InputSchema   json.RawMessage `json:"inputSchema"`
	PayloadSchema json.RawMessage `json:"payloadSchema"`
	DeliveryModes []string        `json:"deliveryModes"`
}

// Tool is one tool as a router's table declares it, the runtimes' route
// tool: what tools/list answers, as the engine lists its tools (the handle
// as the name, the @docs title and description, tools/schema.json's
// parameters as the input schema, the annotations its record in
// tools/schema.json resolves, and its _meta with the invocation policy),
// and the operation whose route
// a call runs through, by its key in the router's operation table
// (Route.Key), with where each argument goes in that route's request,
// whether a call runs only once the person confirms it: its policy is one
// the build's policy confirms (D93), and what the operation is to an agent
// run's autonomy policy, its @autonomy (D158, D183), which the runtime's
// mcpGate reads.
type Tool struct {
	Name        string          `json:"name"`
	Title       string          `json:"title"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	Annotations ToolAnnotations `json:"annotations"`
	Meta        map[string]any  `json:"_meta"`
	Operation   string          `json:"operation"`
	Arguments   []ToolArgument  `json:"arguments"`
	// EmptyBody reports whether the route requires a body none of whose
	// members is required, as Tree's subtree does: a call that gives none of
	// them sends {}, not no body, which the route refuses (#1360).
	EmptyBody bool `json:"emptyBody,omitempty"`
	Confirm   bool `json:"confirm,omitempty"`
	// Autonomy is the operation's @autonomy: its class and its mode when no
	// policy row names it; nil for an operation that declares none, which
	// an agent run's gate holds as an internal write.
	Autonomy *ir.OperationAutonomy `json:"autonomy,omitempty"`
	// Task is the operation's @mcp({ task }) durable task configuration (SEP-2663).
	Task *ir.MCPTaskConfig `json:"task,omitempty"`

	// source is what the manifest says of the tool beyond the table
	// (Endpoint.Manifest); nil for a tool Build did not make. The table
	// does not encode it.
	source *toolSource
}

// ToolAnnotations are a tool's MCP annotations: the resolved record of
// its @mcp (ir.ResolveMCPToolAnnotations), from its @docs replay mode and
// its @mcp additive (D123).
type ToolAnnotations struct {
	ReadOnlyHint    bool `json:"readOnlyHint"`
	DestructiveHint bool `json:"destructiveHint"`
	IdempotentHint  bool `json:"idempotentHint"`
}

// annotationsOf are a visible tool's annotations, as its record in
// tools/schema.json holds them; a record the api generator did not resolve
// reads them from the replay mode alone, as resolution would with no
// additive.
func annotationsOf(tool sdkgen.ToolDefinition) ToolAnnotations {
	resolved := tool.MCP.Annotations
	if resolved == nil {
		resolved = ir.ResolveMCPToolAnnotations(ir.DocsReplayMode(tool.ReplayMode), tool.MCP.Additive)
	}
	return ToolAnnotations{
		ReadOnlyHint:    resolved.ReadOnlyHint,
		DestructiveHint: resolved.DestructiveHint,
		IdempotentHint:  resolved.IdempotentHint,
	}
}

// ToolArgument is where one tool argument goes: in the path, the query
// string or the JSON body object, under its wire name. An operation's
// filter (D106) goes in "filter": the argument is an object, a member per
// field, which the runtime writes to the query string as the bracket form
// under Name, the parameter the brackets follow.
type ToolArgument struct {
	Key  string `json:"key"`
	In   string `json:"in"`
	Name string `json:"name"`
}

// Route is the route of one operation as a server's router mounts it: what
// a tool's call needs of it.
type Route struct {
	// Key is the operation's key in the router's operation table, which
	// the tool names its operation by.
	Key string
	// Method and Path are the route's, the path with a {name} for each
	// path parameter.
	Method string
	Path   string
	// FilterArgument is the operation's FilterBy argument (D106), by its
	// name in the schema; empty without one.
	FilterArgument string
}

// ToolsLiteral is the tool table as JSON, indented by two spaces, which is
// a TypeScript expression, and what the Rust runtime reads.
func (e *Endpoint) ToolsLiteral() (string, error) {
	// An endpoint with no visible tool serves an empty list, not null.
	tools := e.Tools
	if tools == nil {
		tools = []Tool{}
	}
	return JSONLiteral(tools, true)
}

// EventsLiteral is the SEP-3415 event table as JSON, indented by two spaces.
func (e *Endpoint) EventsLiteral() (string, error) {
	events := e.Events
	if events == nil {
		events = []Event{}
	}
	return JSONLiteral(events, true)
}

// JSONLiteral encodes value as JSON without HTML escapes, indented by two
// spaces when indent is set.
func JSONLiteral(value any, indent bool) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if indent {
		enc.SetIndent("", "  ")
	}
	if err := enc.Encode(value); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

// Build is the MCP endpoint of the API schema, as generator, the package
// that writes its router, serves it. Its tools come from the tool documents
// the SDK generators write (sdkgen.GenerateTools, tools/schema.json's
// source), so a tool's arguments are those documents' parameters, and from
// the router's own routes, so each argument goes where the route reads it:
// tools/mcp-binding.json's path and query arguments to the path and the
// query string, an input type's fields and a body argument to the JSON body
// object, and a GET operation's scalar arguments to the query string, as
// apigen's ArgumentsInBody places them. An operation's filter (D106), which
// the binding lists among its query arguments, goes to the query string as
// the bracket form the route's reader reads.
//
// routeOf answers the route of the operation whose OpenAPI operation id is
// operationID, apigen's HandlerName; false for one the router does not
// mount. requiresAuth reports whether the endpoint needs a caller. Build
// refuses an operation routed at the endpoint's path, a tool whose
// operation the router does not mount, and a tool that asks and takes an
// argument named ConfirmationArgument.
func Build(generator, schema string, api *apigen.APIOutput, routeOf func(operationID string) (Route, bool), requiresAuth bool, clock codegen.Clock) (*Endpoint, error) {
	info := &Endpoint{RequiresAuth: requiresAuth}
	for _, ep := range api.Endpoints {
		if ep.Path == Path {
			return nil, fmt.Errorf("%s: operation %s.%s is routed at %s %s, where outputs.api.mcp serves the MCP endpoint (D81); give it another @rest path, or turn mcp off", generator, ep.Namespace, ep.Name, strings.ToUpper(ep.Method), Path)
		}
	}
	sdkOutput, err := sdkgen.Generate(api, nil, clock)
	if err != nil {
		return nil, fmt.Errorf("%s: the MCP tools of %s: %w", generator, schema, err)
	}
	tools, err := sdkgen.GenerateTools(sdkOutput, api, clock)
	if err != nil {
		return nil, fmt.Errorf("%s: the MCP tools of %s: %w", generator, schema, err)
	}
	for _, ev := range api.MCPEvents {
		info.Events = append(info.Events, Event{
			Name:          ev.Name,
			Description:   ev.Description,
			InputSchema:   ev.InputSchema,
			PayloadSchema: ev.PayloadSchema,
			DeliveryModes: ev.DeliveryModes,
		})
	}
	if tools == nil {
		return info, nil
	}
	for _, tool := range tools.VisibleTools {
		switch {
		case tool.BindingStatus != "ready":
			info.Left = append(info.Left, tool.MCP.Handle+": it uploads a file, which tool arguments cannot carry")
			continue
		case tool.Encrypted:
			info.Left = append(info.Left, tool.MCP.Handle+": its payload is encrypted, which only the SDK seals")
			continue
		}
		route, ok := routeOf(tool.OperationID)
		if !ok {
			return nil, fmt.Errorf("%s: MCP tool %s names operation %s, which the router of %s does not mount", generator, tool.MCP.Handle, tool.OperationID, schema)
		}
		routed, parameters, err := routeTool(tool, route)
		if err != nil {
			return nil, fmt.Errorf("%s: MCP tool %s of %s: %w", generator, tool.MCP.Handle, schema, err)
		}
		routed.EmptyBody = emptyBodyOf(api, tool.OperationID, routed.Arguments, parameters.Required)
		routed.Autonomy = autonomyOf(api, tool.OperationID)
		routed.Task = taskOf(api, tool.OperationID)
		// A tool whose policy the build's policy confirms runs once the
		// person confirms the call, whose token comes back in an argument
		// of its own (D93).
		if api.ToolInvocation.OrDefault().Confirms(tool.MCP.Invocation.Value) {
			if slices.ContainsFunc(routed.Arguments, func(a ToolArgument) bool { return a.Key == ConfirmationArgument }) {
				return nil, fmt.Errorf("%s: MCP tool %s of %s asks the person before it runs (%s %q), and takes an argument %s, which carries the call's confirmation token (D93); rename the argument", generator, tool.MCP.Handle, schema, tool.MCP.Invocation.Key, tool.MCP.Invocation.Value, ConfirmationArgument)
			}
			routed.Confirm = true
			info.Confirming = append(info.Confirming, routed.Name)
		}
		limits := limitsOf(api, tool.OperationID, routed.Task)
		if limits != nil {
			if _, exists := routed.Meta[MetaLimitsKey]; !exists {
				routed.Meta[MetaLimitsKey] = limits
			}
		}
		boundaries := boundariesOf(api, tool.OperationID, routed.Confirm)
		if boundaries != nil {
			if _, exists := routed.Meta[MetaBoundariesKey]; !exists {
				routed.Meta[MetaBoundariesKey] = boundaries
			}
		}
		routed.source = &toolSource{
			definition: tool,
			route:      route,
			parameters: parameters,
			idempotent: idempotentOf(api, tool.OperationID),
			limits:     limits,
			boundaries: boundaries,
			budget:     tools.Keys.ModelInputSchemaBudget,
		}
		info.Tools = append(info.Tools, routed)
	}
	return info, nil
}

// emptyBodyOf is Tool.EmptyBody of the operation whose OpenAPI operation id
// is operationID, given its tool's arguments and which are required.
func emptyBodyOf(api *apigen.APIOutput, operationID string, arguments []ToolArgument, required []string) bool {
	inBody := false
	for _, argument := range arguments {
		if argument.In == "body" {
			if slices.Contains(required, argument.Key) {
				return false
			}
			inBody = true
		}
	}
	return inBody && slices.ContainsFunc(api.Endpoints, func(ep apigen.EndpointInfo) bool {
		return ep.HandlerName == operationID && ep.InputRequired
	})
}

// autonomyOf is the @autonomy of the operation whose OpenAPI operation id
// is operationID (D158), a copy, or nil.
func autonomyOf(api *apigen.APIOutput, operationID string) *ir.OperationAutonomy {
	for _, ep := range api.Endpoints {
		if ep.HandlerName == operationID && ep.Operation != nil && ep.Operation.Autonomy != nil {
			copied := *ep.Operation.Autonomy
			return &copied
		}
	}
	return nil
}

// idempotentOf is the @idempotent of the operation whose OpenAPI operation
// id is operationID (D140), a copy, or nil.
func idempotentOf(api *apigen.APIOutput, operationID string) *ir.IdempotentConfig {
	for _, ep := range api.Endpoints {
		if ep.HandlerName == operationID && ep.Operation != nil && ep.Operation.Idempotent != nil {
			copied := *ep.Operation.Idempotent
			return &copied
		}
	}
	return nil
}

// taskOf is the @mcp({ task }) configuration of the operation whose OpenAPI
// operation id is operationID (SEP-2663), normalized with EffectiveMode, or nil.
func taskOf(api *apigen.APIOutput, operationID string) *ir.MCPTaskConfig {
	for _, ep := range api.Endpoints {
		if ep.HandlerName == operationID && ep.Operation != nil && ep.Operation.MCP != nil && ep.Operation.MCP.Task != nil {
			copied := *ep.Operation.MCP.Task
			copied.Mode = copied.EffectiveMode()
			return &copied
		}
	}
	return nil
}

// limitsOf extracts declared execution limits for operationID, or nil when none are declared.
func limitsOf(api *apigen.APIOutput, operationID string, task *ir.MCPTaskConfig) *ToolLimits {
	var out ToolLimits
	hasAny := false
	for _, ep := range api.Endpoints {
		if ep.HandlerName != operationID {
			continue
		}
		if ep.RateLimit != nil && *ep.RateLimit > 0 {
			out.RateLimitPerMinute = *ep.RateLimit
			if ep.RateLimitKey != "" {
				out.RateLimitKey = ep.RateLimitKey
			}
			hasAny = true
		}
		if ep.Timeout != nil && *ep.Timeout > 0 {
			out.TimeoutSeconds = *ep.Timeout
			hasAny = true
		}
		if ep.BodyLimit != nil && *ep.BodyLimit > 0 {
			out.MaxBodyBytes = *ep.BodyLimit
			hasAny = true
		}
		break
	}
	if task != nil {
		if task.TTLSeconds != nil && *task.TTLSeconds > 0 {
			out.TaskTTLSeconds = *task.TTLSeconds
			hasAny = true
		}
		if task.PollIntervalMs != nil && *task.PollIntervalMs > 0 {
			out.TaskPollIntervalMs = *task.PollIntervalMs
			hasAny = true
		}
	}
	if !hasAny {
		return nil
	}
	return &out
}

// boundariesOf extracts declared security/confirmation/autonomy boundaries for operationID,
// or nil when none are declared.
func boundariesOf(api *apigen.APIOutput, operationID string, confirm bool) *ToolBoundaries {
	var out ToolBoundaries
	hasAny := false
	if confirm {
		out.ConfirmationRequired = true
		hasAny = true
	}
	for _, ep := range api.Endpoints {
		if ep.HandlerName != operationID {
			continue
		}
		if ep.Operation != nil && ep.Operation.Autonomy != nil {
			out.AutonomyClass = ep.Operation.Autonomy.Class
			out.AutonomyMode = ep.Operation.Autonomy.Mode
			hasAny = true
		}
		if ep.RequireOwnership {
			out.RequireOwnership = true
			hasAny = true
		}
		if len(ep.RequiredPerms) > 0 {
			out.RequiredPermissions = append([]string{}, ep.RequiredPerms...)
			hasAny = true
		}
		break
	}
	if !hasAny {
		return nil
	}
	return &out
}

// RouteTool is tool as a router serves it, through route.
func RouteTool(tool sdkgen.ToolDefinition, route Route) (Tool, error) {
	routed, _, err := routeTool(tool, route)
	return routed, err
}

// routeTool is RouteTool with the argument schema the tool's InputSchema
// encodes: the tool documents' parameters without the key option of an
// @idempotent operation, which the endpoint adds when it lists the tool.
func routeTool(tool sdkgen.ToolDefinition, route Route) (Tool, toolsutil.JSONSchemaObject, error) {
	meta := maps.Clone(tool.MCP.Meta)
	if meta == nil {
		meta = map[string]any{}
	}
	meta[tool.MCP.Invocation.Key] = tool.MCP.Invocation.Value
	out := Tool{
		Name:        tool.MCP.Handle,
		Title:       tool.MCP.Name,
		Description: tool.MCP.Description,
		Annotations: annotationsOf(tool),
		Meta:        meta,
		Operation:   route.Key,
		Arguments:   []ToolArgument{},
	}
	idempotencyOption := ""
	for _, argument := range tool.MCPBinding.Arguments {
		if argument.Kind == "option" && argument.Target == "options.idempotencyKey" {
			// Handled at runtime by the MCP endpoint's @idempotent header
			// forwarding and listed schema; do not duplicate in route arguments
			// or InputSchema (#594).
			idempotencyOption = argument.ToolParameter
			continue
		}
		place, name, ok := strings.Cut(argument.Target, ".")
		if !ok {
			return out, toolsutil.JSONSchemaObject{}, fmt.Errorf("argument %s has target %q", argument.ToolParameter, argument.Target)
		}
		var in string
		switch {
		case argument.Kind == "path" && place == "path":
			in = "path"
		case argument.Kind == "query" && place == "query" && route.FilterArgument != "" && name == route.FilterArgument:
			// The filter is no query parameter of one value: its members
			// travel as filter[field] and filter[field][op], whatever the
			// argument is named.
			in, name = "filter", ir.FilterParam
		case argument.Kind == "query" && place == "query":
			in = "query"
		case argument.Kind == "input" && place == "input":
			in = "body"
		case argument.Kind == "scalar" && place == "input" && strings.EqualFold(route.Method, "GET"):
			in = "query"
		case argument.Kind == "scalar" && place == "input":
			in = "body"
		default:
			return out, toolsutil.JSONSchemaObject{}, fmt.Errorf("argument %s is a %s argument for %s, which a JSON call cannot carry", argument.ToolParameter, argument.Kind, argument.Target)
		}
		out.Arguments = append(out.Arguments, ToolArgument{Key: argument.ToolParameter, In: in, Name: name})
	}
	schema := tool.Parameters
	if idempotencyOption != "" {
		props := maps.Clone(schema.Properties)
		delete(props, idempotencyOption)
		var req []string
		for _, r := range schema.Required {
			if r != idempotencyOption {
				req = append(req, r)
			}
		}
		schema.Properties = props
		schema.Required = req
	}
	parameters, err := json.Marshal(schema)
	if err != nil {
		return Tool{}, toolsutil.JSONSchemaObject{}, err
	}
	out.InputSchema = parameters
	// Every argument the schema lists reaches the route, and no other.
	keys := make([]string, 0, len(out.Arguments))
	for _, argument := range out.Arguments {
		keys = append(keys, argument.Key)
	}
	for _, property := range slices.Sorted(maps.Keys(schema.Properties)) {
		if !slices.Contains(keys, property) {
			return out, toolsutil.JSONSchemaObject{}, fmt.Errorf("its argument %s reaches no parameter of %s %s", property, strings.ToUpper(route.Method), route.Path)
		}
	}
	return out, schema, nil
}
