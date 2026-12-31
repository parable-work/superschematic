// Package mcptasks expands a DB schema's @mcpTasks("<part>") declarations
// (SEP-2663, io.modelcontextprotocol/tasks) into ordinary table and queue
// fields before verification, sqlgen, and ormgen run.
package mcptasks

import (
	"maps"
	"slices"

	"github.com/parable-work/superschematic/internal/loader/fielddef"
	ir "github.com/parable-work/superschematic/ir"
)

const (
	uuidScalar     = "Identity.UUID"
	dateTimeScalar = "Temporal.DateTime"
	int64Scalar    = "Generic.Int64"
	jsonScalar     = "Generic.JSON"
)

// Expand adds the fields and indexes of every @mcpTasks class's part that the
// class does not declare itself. Returns the scalar names used so the loader
// can hydrate them.
func Expand(schema *ir.Schema) []string {
	used := false
	for _, name := range slices.Sorted(maps.Keys(schema.Types)) {
		td := schema.Types[name]
		if td == nil || td.MCPTasks == nil {
			continue
		}
		fields, indexes := PartFields(td.MCPTasks.Part)
		if fields == nil {
			continue
		}
		fill(td, fields, indexes)
		used = true
	}
	if !used {
		return nil
	}
	scalars := []string{uuidScalar, dateTimeScalar, int64Scalar, jsonScalar}
	for _, name := range scalars {
		if schema.Scalars[name] == nil {
			schema.Scalars[name] = &ir.ScalarDef{Name: name}
		}
	}
	return scalars
}

// ExpandExternal fills the @mcpTasks classes of another service's types map.
func ExpandExternal(types map[string]*ir.TypeDef) {
	for _, name := range slices.Sorted(maps.Keys(types)) {
		td := types[name]
		if td == nil || td.MCPTasks == nil {
			continue
		}
		if fields, indexes := PartFields(td.MCPTasks.Part); fields != nil {
			fill(td, fields, indexes)
		}
	}
}

func fill(td *ir.TypeDef, fields []*ir.FieldDef, indexes []ir.IndexDef) {
	declared := map[string]bool{}
	hasKey := false
	for _, fd := range td.Fields {
		if fd == nil {
			continue
		}
		declared[fd.Name] = true
		hasKey = hasKey || fd.Key
	}
	var added []*ir.FieldDef
	for _, fd := range fields {
		if declared[fd.Name] || (fd.Key && hasKey) {
			continue
		}
		fd.Origin = ir.OriginMCPTasks
		added = append(added, fd)
	}
	if len(added) > 0 && added[0].Key {
		td.Fields = append([]*ir.FieldDef{added[0]}, append(td.Fields, added[1:]...)...)
	} else {
		td.Fields = append(td.Fields, added...)
	}
	names := map[string]bool{}
	for _, idx := range td.Indexes {
		names[idx.Name] = true
	}
	for _, idx := range indexes {
		if names[idx.Name] {
			continue
		}
		idx.Origin = ir.OriginMCPTasks
		td.Indexes = append(td.Indexes, idx)
	}
}

// PartFields returns the fields and indexes for an @mcpTasks part.
func PartFields(part string) ([]*ir.FieldDef, []ir.IndexDef) {
	switch part {
	case ir.MCPTasksPartTasks:
		return taskFields()
	case ir.MCPTasksPartWork:
		return workFields(), nil
	}
	return nil, nil
}

func taskFields() ([]*ir.FieldDef, []ir.IndexDef) {
	status := fielddef.Required("status", "string", "Task lifecycle status: working, input_required, completed, failed, or cancelled.")
	status.ValidatePattern = `^(working|input_required|completed|failed|cancelled)$`
	pollDefault := "2000"
	fields := []*ir.FieldDef{
		fielddef.Key(),
		fielddef.Required("callerSubject", "string", "Authenticated principal subject owning this MCP task."),
		fielddef.Optional("callerJson", jsonScalar, "The creating caller's principal: subject, deployable and the permissions it was granted, narrowed as the call was."),
		fielddef.Required("toolName", "string", "MCP tool handle that created this task."),
		fielddef.Required("operationKey", "string", "Router operation key (<namespace>.<name>) backing this task."),
		fielddef.Optional("idempotencyKey", "string", "Optional caller idempotency key deduplicating task creation."),
		fielddef.Required("argumentsJson", jsonScalar, "Canonical JSON arguments passed to tools/call."),
		status,
		fielddef.Optional("statusMessage", "string", "Human-readable progress or status message."),
		fielddef.Optional("inputRequestsJson", jsonScalar, "Pending server-to-client inputRequests when status is input_required."),
		fielddef.Optional("inputResponsesJson", jsonScalar, "Submitted client inputResponses from tasks/update."),
		fielddef.Optional("resultJson", jsonScalar, "Terminal MCP tool result payload when status is completed."),
		fielddef.Optional("errorJson", jsonScalar, "Terminal JSON-RPC error payload when status is failed."),
		fielddef.WithDefault(fielddef.Required("pollIntervalMs", int64Scalar, "Suggested client polling interval in milliseconds."), &pollDefault),
		fielddef.Required("expiresAt", dateTimeScalar, "Timestamp when this task expires and may be pruned."),
		fielddef.Optional("traceparent", "string", "W3C traceparent captured when tools/call created this task."),
		fielddef.WithDefault(fielddef.Required("createdAt", dateTimeScalar, "Timestamp when this task was created."), fielddef.Now()),
		fielddef.WithDefault(fielddef.Required("updatedAt", dateTimeScalar, "Timestamp when this task was last updated."), fielddef.Now()),
	}
	indexes := []ir.IndexDef{
		{Name: "caller_id", Keys: ir.IndexKeys("callerSubject", "id")},
		{Name: "expires_at", Keys: ir.IndexKeys("expiresAt")},
	}
	return fields, indexes
}

func workFields() []*ir.FieldDef {
	action := fielddef.Required("action", "string", "Task work step: start, resume, cancel, or prune.")
	action.ValidatePattern = `^(start|resume|cancel|prune)$`
	return []*ir.FieldDef{
		fielddef.Required("taskId", uuidScalar, "Target McpTask row identifier."),
		action,
	}
}
