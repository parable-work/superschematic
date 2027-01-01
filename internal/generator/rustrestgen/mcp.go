package rustrestgen

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/mcptools"
	"github.com/parable-work/superschematic/internal/generator/rustutil"
	ir "github.com/parable-work/superschematic/ir"
)

// MCPFile is the module of the crate that holds its MCP endpoint, under
// src, with outputs.api.mcp on (D81, D116): a child of the router's
// module, since its checks decode a request by the router's own functions.
const MCPFile = "router/mcp.rs"

// MCPInfo is the API's MCP endpoint (D81, D116): the router serves its
// visible @mcp tools at POST /api/mcp, as the TypeScript router does, and
// runs each call as a request to the route of the tool's operation. Its
// tools are the table the TypeScript router's mcp.ts holds (mcptools), each
// naming its operation as the crate's operation table does,
// <namespace>.<name> (OperationInfo).
type MCPInfo struct {
	*mcptools.Endpoint
	// ConfirmationKey is the field of the API's env config that holds the
	// key the endpoint signs confirmations with, which a server's
	// entrypoint builds the router with: the @envVars secret
	// outputs.api.mcpConfirmationKey names. Empty for an endpoint that
	// confirms no tool. The dispatch layer sets it.
	ConfirmationKey string
	// Idempotent is the @idempotent of each tool's operation that has one
	// (D140), by the operation's key: the tool takes the call's key in an
	// argument, which the runtime sends to the route as its
	// Idempotency-Key, as the TypeScript router reads it from its
	// operation table.
	Idempotent map[string]*ir.IdempotentConfig
	// EventAccess is what the runtime holds of each event beyond its
	// definition, by its name (#1106): the permissions a caller needs to
	// see it and how long a durable log keeps its occurrences.
	EventAccess map[string]rustEventAccess
	// Bridged are the events of the API's @mcpEvents(Table) sets (#1106),
	// each an occurrence of a database @event, which the notifier bridges
	// into the log, in the order the API declares them.
	Bridged []BridgedEvent
}

// BridgedEvent is an @mcpEvent of an @mcpEvents(Table) set (#1106): its
// name, its table's type and the table's @event kind, the API's object type
// its row is projected into, the runtime SecretMask of that type's secret
// fields as JSON (empty for none), whether its route needs a caller, and
// whether it offers webhook delivery.
type BridgedEvent struct {
	Name, Table, Event, View, Mask string
	RequiresAuth, Webhook          bool
}

// bridgedEventsOf is the @mcpEvent of each @mcpEvents(Table) set of
// schema, the API's, whose payload is one of its object types, as Go's
// are bridged: the row is projected into that type and its secret fields
// cleared, so the raw row never reaches the log. An @subscribable({
// mcpEvent }) row change is not bridged: its occurrence's id and its
// payload per caller are undecided.
func bridgedEventsOf(schema *ir.Schema) []BridgedEvent {
	var out []BridgedEvent
	for _, set := range schema.OperationSets {
		if !set.IsMCPEvents() {
			continue
		}
		for _, op := range set.Operations {
			if op.MCPEvent == nil || op.MCPEvent.Event == "" {
				continue
			}
			b := BridgedEvent{
				Name:         op.MCPEvent.Name,
				Table:        set.MCPEvents.Table,
				Event:        op.MCPEvent.Event,
				RequiresAuth: (op.Auth || len(op.Permissions) > 0) && !op.Public,
				Webhook:      slices.Contains(op.MCPEvent.EffectiveModes(), ir.MCPEventModeWebhook),
			}
			ref := op.TypeRef
			td := schema.Types[ref.Name]
			if ref.IsArray || ref.IsMap || !isAPIObjectType(td) {
				continue
			}
			b.View = ref.Name
			if mask := secretMaskOf(schema, td, map[string]bool{}); len(mask) > 0 {
				text, err := json.Marshal(mask)
				if err != nil {
					panic(err) // maps of strings, bools and nils always marshal
				}
				b.Mask = string(text)
			}
			out = append(out, b)
		}
	}
	return out
}

// isAPIObjectType reports whether td is an object type of the API's own,
// which its crate's types module declares.
func isAPIObjectType(td *ir.TypeDef) bool {
	if td == nil || td.Role == ir.RoleDBTable {
		return false
	}
	return td.Role == ir.RoleAPIView || td.Role == ir.RoleAPIInput || td.Role == ir.RoleEmbeddedStruct || len(td.Fields) > 0
}

// secretMaskOf is the runtime's SecretMask of td, by its fields' JSON
// names, as the Go and TypeScript mask helpers clear them: a Secret<T> or
// Encrypted<T> field becomes null when optional, [] when a list, {} when a
// map, and its type's zero otherwise; a field that holds an object type of
// schema with secret fields of its own is masked in turn. seen breaks a
// cycle.
func secretMaskOf(schema *ir.Schema, td *ir.TypeDef, seen map[string]bool) map[string]any {
	if td == nil || seen[td.Name] {
		return nil
	}
	seen[td.Name] = true
	defer delete(seen, td.Name)
	mask := map[string]any{}
	for _, fd := range td.Fields {
		if fd == nil {
			continue
		}
		ref := fd.TypeRef
		if fd.Secret || fd.EncryptedAtRest {
			mask[fd.Name] = map[string]any{"clear": secretZero(fd)}
			continue
		}
		nested := schema.Types[ref.Name]
		if !isAPIObjectType(nested) {
			continue
		}
		if inner := secretMaskOf(schema, nested, seen); len(inner) > 0 {
			mask[fd.Name] = map[string]any{"nested": map[string]any{"mask": inner, "map": ref.IsMap}}
		}
	}
	return mask
}

// secretZero is the value a secret field is cleared to.
func secretZero(fd *ir.FieldDef) any {
	ref := fd.TypeRef
	switch {
	case !fd.Required:
		return nil
	case ref.IsArray:
		return []any{}
	case ref.IsMap:
		return map[string]any{}
	}
	switch ref.Name {
	case "string":
		return ""
	case "boolean", "bool":
		return false
	case "int", "integer", "int32", "int64", "float", "float32", "float64", "number":
		return 0
	}
	return nil
}

// MaskRust is the mask as a Rust raw string literal.
func (b BridgedEvent) MaskRust() string {
	return rustutil.RawString(b.Mask)
}

// BridgesMasks reports whether a bridged event's view has a secret field.
func (m *MCPInfo) BridgesMasks() bool {
	return slices.ContainsFunc(m.Bridged, func(b BridgedEvent) bool { return b.Mask != "" })
}

// BridgedAuth is the names of the bridged events whose route needs a
// caller, as a Rust array's items.
func (m *MCPInfo) BridgedAuth() string {
	var names []string
	for _, b := range m.Bridged {
		if b.RequiresAuth {
			names = append(names, rustutil.Quote(b.Name))
		}
	}
	return strings.Join(names, ", ")
}

// BridgesWebhooks reports whether a bridged event offers webhook delivery.
func (m *MCPInfo) BridgesWebhooks() bool {
	return slices.ContainsFunc(m.Bridged, func(b BridgedEvent) bool { return b.Webhook })
}

// rustEventAccess is an event's required permissions and retention, which
// the runtime's EventDefinition reads and never sends.
type rustEventAccess struct {
	RequiredPermissions []string `json:"requiredPermissions,omitempty"`
	RetentionSeconds    int      `json:"retentionSeconds,omitempty"`
}

// rustEvent is an event as the runtime's EventDefinition reads it.
type rustEvent struct {
	mcptools.Event
	rustEventAccess
}

// rustRouteTool is a tool as the Rust runtime's RouteTool reads it: the
// table's, with its operation's @idempotent (D140).
type rustRouteTool struct {
	mcptools.Tool
	Idempotent *rustToolIdempotency `json:"idempotent,omitempty"`
}

// rustToolIdempotency is the runtime's ToolIdempotency.
type rustToolIdempotency struct {
	Required bool `json:"required,omitempty"`
}

// ToolsRust is the tool table as a Rust raw string literal of its JSON,
// which the runtime's Mount reads.
func (m *MCPInfo) ToolsRust() (string, error) {
	tools := make([]rustRouteTool, len(m.Tools))
	for i, tool := range m.Tools {
		tools[i] = rustRouteTool{Tool: tool}
		if idempotent := m.Idempotent[tool.Operation]; idempotent != nil {
			tools[i].Idempotent = &rustToolIdempotency{Required: idempotent.Required}
		}
	}
	literal, err := mcptools.JSONLiteral(tools, true)
	if err != nil {
		return "", err
	}
	return rustutil.RawString(literal), nil
}

// InstructionsRust is outputs.api.mcpInstructions as a Rust raw string
// literal.
func (m *MCPInfo) InstructionsRust() string {
	return rustutil.RawString(m.Instructions)
}

// EventsRust is the SEP-3415 event table as a Rust raw string literal of
// its JSON, each event with its required permissions and retention.
func (m *MCPInfo) EventsRust() (string, error) {
	events := make([]rustEvent, len(m.Events))
	for i, ev := range m.Events {
		events[i] = rustEvent{Event: ev, rustEventAccess: m.EventAccess[ev.Name]}
	}
	literal, err := mcptools.JSONLiteral(events, true)
	if err != nil {
		return "", err
	}
	return rustutil.RawString(literal), nil
}

// Checks reports whether the router holds its routes' checks (D98): a tool
// asks, so its call is checked through its route before the person is
// asked.
func (m *MCPInfo) Checks() bool {
	return len(m.Confirming) > 0
}

// ConfirmingList names the tools that ask, for a doc comment.
func (m *MCPInfo) ConfirmingList() string {
	return strings.Join(m.Confirming, ", ")
}

// OperationKey is the operation's key in the crate's operation table, by
// which an MCP tool names it: its OperationInfo's namespace and name.
func (e EndpointInfo) OperationKey() string {
	return e.Namespace + "." + e.Name
}

// CheckControlCalls are the RouteControls builder calls of the route's
// check (D98, #594): ControlCalls but the rate limit, which counts the runs
// alone, so a call that is checked, confirmed and run takes one token, as a
// request does, and with read-only idempotent_check in place of idempotent so
// cached replays short-circuit confirmation without inserting a running row.
func (e EndpointInfo) CheckControlCalls(authenticator, serviceAuthenticator string) []string {
	e.RateLimit = 0
	return e.controlCalls("", authenticator, serviceAuthenticator, true)
}

// IdentityCheckControlCalls are CheckControlCalls of a user model's route,
// whose permission the identity runtime's handler checks itself
// (IdentityControlCalls).
func (e EndpointInfo) IdentityCheckControlCalls(authenticator, serviceAuthenticator string) []string {
	e.RequiredPerms = nil
	return e.CheckControlCalls(authenticator, serviceAuthenticator)
}

// HasCheckControls reports whether the route's check has a control: any of
// the route's but its rate limit.
func (e EndpointInfo) HasCheckControls() bool {
	return e.ReadsCaller() || e.ServiceStep || e.BodyLimit > 0 || len(e.Uploads) > 0 || e.Idempotent != nil || e.Timeout > 0
}

// mcpInfo builds the MCP endpoint of output from the tool documents the
// SDK generators write, tools/schema.json's source, and the crate's own
// routes, mounted, manual and the user model's alike (mcptools.Build). The
// endpoint needs a caller when a route of the crate does.
func mcpInfo(output *APIOutput, api *apigen.APIOutput, clock codegen.Clock) (*MCPInfo, error) {
	byOperation := make(map[string]mcptools.Route)
	for _, endpoint := range output.AllEndpoints() {
		route := mcptools.Route{Key: endpoint.OperationKey(), Method: strings.ToUpper(endpoint.Method), Path: endpoint.Path}
		if endpoint.Filter != nil {
			route.FilterArgument = endpoint.Filter.Argument
		}
		byOperation[endpoint.OperationID] = route
	}
	routeOf := func(operationID string) (mcptools.Route, bool) {
		route, ok := byOperation[operationID]
		return route, ok
	}
	endpoint, err := mcptools.Build("rustrestgen", output.SchemaName, api, routeOf, output.HasAuth, clock)
	if err != nil {
		return nil, err
	}
	info := &MCPInfo{Endpoint: endpoint, Idempotent: map[string]*ir.IdempotentConfig{}, EventAccess: map[string]rustEventAccess{}}
	for _, ev := range api.MCPEvents {
		access := rustEventAccess{RequiredPermissions: ev.RequiredPerms}
		if ev.RetentionSeconds != ir.DefaultMCPEventRetentionSeconds {
			access.RetentionSeconds = ev.RetentionSeconds
		}
		info.EventAccess[ev.Name] = access
	}
	for _, endpoint := range output.AllEndpoints() {
		if endpoint.Idempotent != nil {
			info.Idempotent[endpoint.OperationKey()] = endpoint.Idempotent
		}
	}
	return info, nil
}

// writeMCP writes src/router/mcp.rs with outputs.api.mcp on; one an
// earlier build wrote goes when it is off, since the router declares no
// such module then.
func writeMCP(generateFile fileWriter, output *APIOutput, outputDir string) error {
	path := filepath.Join(outputDir, "src", filepath.FromSlash(MCPFile))
	if output.MCP == nil {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove stale %s: %w", MCPFile, err)
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}
	if err := generateFile("mcp.tmpl", path, output); err != nil {
		return fmt.Errorf("generate %s: %w", MCPFile, err)
	}
	return nil
}
