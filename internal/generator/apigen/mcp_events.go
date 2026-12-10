package apigen

import (
	"encoding/json"
	"slices"
	"sort"

	ir "github.com/parable-work/superschematic/ir"
)

// MCPEventInfo describes one SEP-3415 MCP event declared in an API schema via
// @mcpEvents(Table) + @mcpEvent({...}) or @subscribable({ mcpEvent: ... }).
type MCPEventInfo struct {
	Name                 string
	Description          string
	Event                string
	Table                string
	DeliveryModes        []string
	RetentionSeconds     int
	WebhookMaxTTLSeconds int
	RequiresAuth         bool
	RequiredPerms        []string
	InputSchema          json.RawMessage
	PayloadSchema        json.RawMessage
	// View is the event's payload type, an object type of the API, which
	// a bridged occurrence's row is projected into (#1106); empty for
	// another payload.
	View string
	// Subscribable is true for an @subscribable({ mcpEvent }) operation's
	// event, false for an @mcpEvent of an @mcpEvents(Table) set, whose
	// Event is a database @event kind of Table.
	Subscribable bool
}

func extractMCPEvents(schema *ir.Schema) []MCPEventInfo {
	if schema == nil {
		return nil
	}
	var events []MCPEventInfo

	for _, set := range schema.OperationSets {
		if set.IsMCPEvents() {
			for _, op := range set.Operations {
				if op.MCPEvent == nil {
					continue
				}
				cfg := op.MCPEvent
				requiresAuth := (op.Auth || len(op.Permissions) > 0) && !op.Public
				events = append(events, MCPEventInfo{
					Name:                 cfg.Name,
					Description:          cfg.Description,
					Event:                cfg.Event,
					Table:                set.MCPEvents.Table,
					DeliveryModes:        cfg.EffectiveModes(),
					RetentionSeconds:     cfg.EffectiveRetentionSeconds(),
					WebhookMaxTTLSeconds: cfg.EffectiveWebhookMaxTTLSeconds(),
					RequiresAuth:         requiresAuth,
					RequiredPerms:        slices.Clone(op.Permissions),
					InputSchema:          jsonSchemaForArguments(op.Arguments, schema),
					PayloadSchema:        jsonSchemaForTypeRef(op.TypeRef, schema),
					View:                 viewOf(op.TypeRef, schema),
				})
			}
			continue
		}

		for _, op := range set.Operations {
			if op.Subscribable == nil || op.Subscribable.MCPEvent == nil {
				continue
			}
			cfg := op.Subscribable.MCPEvent
			requiresAuth := (op.Auth || len(op.Permissions) > 0) && !op.Public
			desc := cfg.Description
			if desc == "" {
				desc = op.Description
			}
			table := ""
			if len(op.Subscribable.Watches) > 0 {
				table = op.Subscribable.Watches[0]
			}
			retention := ir.DefaultMCPEventRetentionSeconds
			if op.Subscribable.RetentionWindowSeconds != nil {
				retention = *op.Subscribable.RetentionWindowSeconds
			}
			events = append(events, MCPEventInfo{
				Name:                 cfg.Name,
				Description:          desc,
				Event:                cfg.Name,
				Table:                table,
				DeliveryModes:        cfg.EffectiveModes(),
				RetentionSeconds:     retention,
				WebhookMaxTTLSeconds: ir.DefaultMCPEventWebhookMaxTTLSeconds,
				RequiresAuth:         requiresAuth,
				RequiredPerms:        slices.Clone(op.Permissions),
				InputSchema:          jsonSchemaForArguments(op.Arguments, schema),
				PayloadSchema:        jsonSchemaForTypeRef(op.TypeRef, schema),
				View:                 viewOf(op.TypeRef, schema),
				Subscribable:         true,
			})
		}
	}

	sort.Slice(events, func(i, j int) bool {
		return events[i].Name < events[j].Name
	})
	return events
}

// viewOf is ref's name when it is one object type of schema, not a list
// or a map; empty otherwise.
func viewOf(ref ir.TypeRef, schema *ir.Schema) string {
	if ref.IsArray || ref.IsMap {
		return ""
	}
	if td, ok := schema.Types[ref.Name]; ok && isObjectTypeDef(td) {
		return ref.Name
	}
	return ""
}

func isObjectTypeDef(td *ir.TypeDef) bool {
	if td == nil {
		return false
	}
	return td.Role == ir.RoleAPIInput || td.Role == ir.RoleAPIView || td.Role == ir.RoleEmbeddedStruct || td.Role == ir.RoleDBTable || len(td.Fields) > 0
}

func jsonSchemaForArguments(args []*ir.ArgumentDef, schema *ir.Schema) json.RawMessage {
	// If the event takes a single object input type (e.g. filter: TicketFilter),
	// flatten its fields directly as the SEP-3415 inputSchema properties.
	if len(args) == 1 && !args[0].TypeRef.IsArray && !args[0].TypeRef.IsMap {
		if td, ok := schema.Types[args[0].TypeRef.Name]; ok && isObjectTypeDef(td) {
			return jsonSchemaForTypeDef(td, schema)
		}
	}
	props := map[string]any{}
	var required []string
	for _, arg := range args {
		props[arg.Name] = jsonSchemaPropForTypeRef(arg.TypeRef, schema)
		if arg.Required {
			required = append(required, arg.Name)
		}
	}
	obj := map[string]any{
		"type":       "object",
		"properties": props,
	}
	if len(required) > 0 {
		obj["required"] = required
	}
	raw, _ := json.Marshal(obj)
	return raw
}

func jsonSchemaForTypeRef(ref ir.TypeRef, schema *ir.Schema) json.RawMessage {
	if !ref.IsArray && !ref.IsMap {
		if td, ok := schema.Types[ref.Name]; ok && isObjectTypeDef(td) {
			return jsonSchemaForTypeDef(td, schema)
		}
	}
	raw, _ := json.Marshal(jsonSchemaPropForTypeRef(ref, schema))
	return raw
}

func jsonSchemaForTypeDef(td *ir.TypeDef, schema *ir.Schema) json.RawMessage {
	props := map[string]any{}
	var required []string
	for _, f := range td.Fields {
		props[f.Name] = jsonSchemaPropForTypeRef(f.TypeRef, schema)
		if f.Required {
			required = append(required, f.Name)
		}
	}
	obj := map[string]any{
		"type":       "object",
		"properties": props,
	}
	if len(required) > 0 {
		obj["required"] = required
	}
	raw, _ := json.Marshal(obj)
	return raw
}

func jsonSchemaPropForTypeRef(ref ir.TypeRef, schema *ir.Schema) map[string]any {
	var base map[string]any
	switch ref.Name {
	case "string", "String", "DateTime", "Date", "Time", "UUID":
		base = map[string]any{"type": "string"}
	case "int", "Int", "integer", "Integer":
		base = map[string]any{"type": "integer"}
	case "float", "Float", "number", "Number":
		base = map[string]any{"type": "number"}
	case "bool", "boolean", "Boolean":
		base = map[string]any{"type": "boolean"}
	case "JSON", "json", "any", "unknown":
		base = map[string]any{}
	default:
		if enumDef, ok := schema.Enums[ref.Name]; ok && enumDef != nil {
			vals := make([]string, 0, len(enumDef.Values))
			for _, v := range enumDef.Values {
				vals = append(vals, v.Name)
			}
			base = map[string]any{"type": "string", "enum": vals}
		} else if td, ok := schema.Types[ref.Name]; ok && isObjectTypeDef(td) {
			props := map[string]any{}
			var req []string
			for _, f := range td.Fields {
				props[f.Name] = jsonSchemaPropForTypeRef(f.TypeRef, schema)
				if f.Required {
					req = append(req, f.Name)
				}
			}
			base = map[string]any{"type": "object", "properties": props}
			if len(req) > 0 {
				base["required"] = req
			}
		} else {
			base = map[string]any{"type": "string"}
		}
	}
	if ref.IsArray {
		base = map[string]any{"type": "array", "items": base}
	}
	if ref.IsArrayOfArrays {
		base = map[string]any{"type": "array", "items": base}
	}
	if ref.IsMap {
		base = map[string]any{"type": "object", "additionalProperties": base}
	}
	return base
}
