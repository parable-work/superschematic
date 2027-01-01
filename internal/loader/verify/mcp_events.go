package verify

import (
	"strings"

	"github.com/parable-work/superschematic/internal/loader/mcpevents"
	ir "github.com/parable-work/superschematic/ir"
)

// checkMCPEvents validates DB @mcpEvents("<part>") backing tables and API
// @mcpEvents(Table) / @mcpEvent / @subscribable({ mcpEvent }) declarations
// (SEP-3415, io.modelcontextprotocol/events).
func checkMCPEvents(schema *ir.Schema, in Input, r *Result) {
	if schema.UsesMCPEvents() {
		checkMCPEventsDB(schema, in, r)
	}
	if schema.Kind == ir.SchemaKindAPI {
		checkMCPEventsAPI(schema, in, r)
	}
}

func checkMCPEventsDB(schema *ir.Schema, in Input, r *Result) {
	var first *ir.TypeDef
	for _, name := range sortedTypeNames(schema.Types) {
		if td := schema.Types[name]; td != nil && td.MCPEvents != nil {
			first = td
			break
		}
	}
	if schema.Kind != ir.SchemaKindDB {
		r.typeError(first, "%s: @mcpEvents backing tables belong in a DB service, and %s is a %s service", first.Name, schema.Name, schema.Kind)
		return
	}
	parts := map[string]*ir.TypeDef{}
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		if td == nil || td.MCPEvents == nil {
			continue
		}
		decorator := `@mcpEvents("` + td.MCPEvents.Part + `")`
		if other := parts[td.MCPEvents.Part]; other != nil {
			r.typeError(td, "%s marks %s and %s; a schema has one", decorator, other.Name, td.Name)
			continue
		}
		parts[td.MCPEvents.Part] = td
		if td.MCPEvents.Endpoints && td.MCPEvents.Part != ir.MCPEventsPartSubscriptions {
			// The registry refuses the decorator's; a data form writes the
			// key itself.
			r.typeError(td, "%s on %s: endpoints is an option of the %q part, whose table keeps the webhook endpoints (#821); move it there", decorator, td.Name, ir.MCPEventsPartSubscriptions)
		}
		isQueue := td.MCPEvents.Part == ir.MCPEventsPartDeliveries
		switch {
		case isQueue && td.Queue == nil:
			r.typeError(td, "%s on %s: the deliveries part is a transactional queue; mark the class @queue() too", decorator, td.Name)
		case !isQueue && (td.Role != ir.RoleDBTable || td.Queue != nil):
			r.typeError(td, "%s on %s: this part is a database table, not a queue", decorator, td.Name)
		}
		checkMCPEventsFields(td, decorator, r)
	}
	if parts[ir.MCPEventsPartLog] == nil {
		r.typeError(first, "%s uses MCP Events (SEP-3415) and declares no @mcpEvents(\"log\") table", schema.Name)
	}
	hasSubs := parts[ir.MCPEventsPartSubscriptions] != nil
	hasDeliv := parts[ir.MCPEventsPartDeliveries] != nil
	if hasSubs != hasDeliv {
		missing := `@mcpEvents("deliveries")`
		if !hasSubs {
			missing = `@mcpEvents("subscriptions")`
		}
		r.typeError(first, "%s declares opt-in MCP Events webhook backing but is missing %s: declare both @mcpEvents(\"subscriptions\") and @queue() @mcpEvents(\"deliveries\")", schema.Name, missing)
	}
	if (hasSubs || hasDeliv) && !in.SQLEncryption {
		r.typeError(first, "%s declares opt-in MCP Events webhook backing (@mcpEvents(\"subscriptions\")) without outputs.sql.encryption: webhook signing secrets must be encrypted at rest", schema.Name)
	}
}

func checkMCPEventsFields(td *ir.TypeDef, decorator string, r *Result) {
	expected := map[string]*ir.FieldDef{}
	fields, _ := mcpevents.PartFields(td.MCPEvents)
	for _, fd := range fields {
		expected[fd.Name] = fd
	}
	for _, fd := range td.Fields {
		if fd == nil || fd.Origin == ir.OriginMCPEvents || fd.Key {
			continue
		}
		want := expected[fd.Name]
		if want == nil {
			continue
		}
		if fd.TypeRef.Name != want.TypeRef.Name || fd.TypeRef.IsArray != want.TypeRef.IsArray {
			r.fieldError(td, fd.Name, "%s on %s: %s is an MCP Events field of type %s; declare it with that type or leave it to the build", decorator, td.Name, fd.Name, want.TypeRef.Name)
		}
	}
}

func checkMCPEventsAPI(schema *ir.Schema, in Input, r *Result) {
	seenNames := map[string]string{}
	needsLog := false
	needsWebhooks := false
	var webhookEvents []string
	var logEvents []string

	for _, set := range schema.OperationSets {
		if set == nil {
			continue
		}
		if set.IsMCPEvents() {
			if set.Public && (set.Auth || len(set.Permissions) > 0) {
				r.errorOn(set.Name, "", "%s: @publicRoute cannot be combined with @auth or @requirePermission on @mcpEvents", set.Name)
			}
			if len(set.Operations) == 0 {
				r.errorOn(set.Name, "", "%s: @mcpEvents(%s) must declare at least one @mcpEvent method", set.Name, set.MCPEvents.Table)
			}
		}
		for _, op := range set.Operations {
			if op == nil {
				continue
			}
			owner := set.Name + "." + op.Name
			if op.MCPEvent != nil {
				if !set.IsMCPEvents() {
					r.errorOn(owner, "", "%s: @mcpEvent is only allowed inside an @mcpEvents(Table) class", owner)
					continue
				}
				if op.HTTPMethod != "" || op.RestPath != "" {
					r.errorOn(owner, "", "%s: @mcpEvent declares an MCP event, not a REST route; remove @rest", owner)
				}
				if op.MCP != nil {
					r.errorOn(owner, "", "%s: @mcpEvent cannot be combined with @mcp", owner)
				}
				if err := ir.ValidateMCPEventConfig(op.MCPEvent); err != nil {
					r.errorOn(owner, "", "%s: invalid @mcpEvent config: %s", owner, err)
					continue
				}
				if prev, dup := seenNames[op.MCPEvent.Name]; dup {
					r.errorOn(owner, "", "MCP event name collision: %q is declared by both %s and %s", op.MCPEvent.Name, prev, owner)
				} else {
					seenNames[op.MCPEvent.Name] = owner
				}
				// Verify return type is a @source view of the target table.
				if td := schema.Types[op.TypeRef.Name]; td == nil || td.Source == nil {
					r.errorOn(owner, "", "%s: @mcpEvent return type %q must be a @source(%s) view so raw database columns are never leaked", owner, op.TypeRef.Name, set.MCPEvents.Table)
				} else if sourceTableName(td.Source.Target) != set.MCPEvents.Table {
					r.errorOn(owner, "", "%s: @mcpEvent return type %s projects %s, not %s", owner, td.Name, td.Source.Target, set.MCPEvents.Table)
				}
				if op.MCPEvent.HasMode(ir.MCPEventModePoll) || op.MCPEvent.HasMode(ir.MCPEventModeWebhook) {
					needsLog = true
					logEvents = append(logEvents, op.MCPEvent.Name)
				}
				if op.MCPEvent.HasMode(ir.MCPEventModeWebhook) {
					needsWebhooks = true
					webhookEvents = append(webhookEvents, op.MCPEvent.Name)
				}
				// Verify DB @event kind exists on the target table when DB dependencies are loaded.
				if dbs := resolvedDBSchemas(in); len(dbs) > 0 {
					checkMCPEventDBKind(dbs, set.MCPEvents.Table, op.MCPEvent.Event, owner, r)
				}
			} else if set.IsMCPEvents() {
				r.errorOn(owner, "", "%s: every method in an @mcpEvents class must carry @mcpEvent", owner)
			}

			if op.Subscribable != nil && op.Subscribable.MCPEvent != nil {
				ev := op.Subscribable.MCPEvent
				if prev, dup := seenNames[ev.Name]; dup {
					r.errorOn(owner, "", "MCP event name collision: %q is declared by both %s and %s", ev.Name, prev, owner)
				} else {
					seenNames[ev.Name] = owner
				}
			}
		}
	}

	dbs := resolvedDBSchemas(in)
	if len(dbs) == 0 || (!needsLog && !needsWebhooks) {
		return
	}
	hasLog := false
	hasWebhooks := false
	for _, db := range dbs {
		if db.MCPEventsPart(ir.MCPEventsPartLog) != nil {
			hasLog = true
		}
		if db.MCPEventsPart(ir.MCPEventsPartLog) != nil &&
			db.MCPEventsPart(ir.MCPEventsPartSubscriptions) != nil &&
			db.MCPEventsPart(ir.MCPEventsPartDeliveries) != nil {
			hasWebhooks = true
		}
	}
	if needsLog && !hasLog {
		r.errorf("", "%s declares MCP events (%s) requiring durable event logging; add @mcpEvents(\"log\") to a DB dependency", schema.Name, strings.Join(logEvents, ", "))
	}
	if needsWebhooks && !hasWebhooks {
		r.errorf("", "%s declares opt-in webhook MCP events (%s); add @mcpEvents(\"log\"), @mcpEvents(\"subscriptions\"), and @queue() @mcpEvents(\"deliveries\") (with outputs.sql.encryption) to a DB dependency", schema.Name, strings.Join(webhookEvents, ", "))
	}
}

func checkMCPEventDBKind(dbs []*ir.Schema, tableName, eventKind, owner string, r *Result) {
	for _, db := range dbs {
		td := db.Types[tableName]
		if td == nil {
			continue
		}
		for _, ev := range td.Events {
			if ev != nil && ev.Kind == eventKind {
				return
			}
		}
		r.errorOn(owner, "", "%s: @mcpEvent references event %q, which table %s in %s does not declare with @event", owner, eventKind, tableName, db.Name)
		return
	}
}

func sourceTableName(target string) string {
	if _, after, ok := strings.Cut(target, "."); ok {
		return after
	}
	return target
}
