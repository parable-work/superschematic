// Package mcpevents expands a DB schema's @mcpEvents("<part>") declarations
// (SEP-3415, io.modelcontextprotocol/events) into ordinary table and queue
// fields before verification, sqlgen, and ormgen run.
package mcpevents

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

// Expand adds the fields and indexes of every @mcpEvents class's part that the
// class does not declare itself. Returns the scalar names used so the loader
// can hydrate them.
func Expand(schema *ir.Schema) []string {
	used := false
	for _, name := range slices.Sorted(maps.Keys(schema.Types)) {
		td := schema.Types[name]
		if td == nil || td.MCPEvents == nil {
			continue
		}
		fields, indexes := PartFields(td.MCPEvents.Part)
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

// ExpandExternal fills the @mcpEvents classes of another service's types map.
func ExpandExternal(types map[string]*ir.TypeDef) {
	for _, name := range slices.Sorted(maps.Keys(types)) {
		td := types[name]
		if td == nil || td.MCPEvents == nil {
			continue
		}
		if fields, indexes := PartFields(td.MCPEvents.Part); fields != nil {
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
		fd.Origin = ir.OriginMCPEvents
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
		idx.Origin = ir.OriginMCPEvents
		td.Indexes = append(td.Indexes, idx)
	}
}

// PartFields returns the fields and indexes for an @mcpEvents part.
func PartFields(part string) ([]*ir.FieldDef, []ir.IndexDef) {
	switch part {
	case ir.MCPEventsPartLog:
		return logFields()
	case ir.MCPEventsPartSubscriptions:
		return subscriptionFields()
	case ir.MCPEventsPartDeliveries:
		return deliveryFields(), nil
	}
	return nil, nil
}

func logFields() ([]*ir.FieldDef, []ir.IndexDef) {
	seq := fielddef.Required("seq", int64Scalar, "Monotonic sequence cursor for events/poll and resumption.")
	fields := []*ir.FieldDef{
		fielddef.Key(),
		seq,
		fielddef.Required("eventId", uuidScalar, "Stable upstream event identifier for deduplication."),
		fielddef.Required("name", "string", "MCP event type name (e.g. ticket.assigned)."),
		fielddef.Required("subjectTable", "string", "Source DB table name for per-caller authorization re-checks."),
		fielddef.Required("subjectKey", "string", "Primary key of the subject row as text."),
		fielddef.Required("payloadJson", jsonScalar, "Event occurrence payload JSON."),
		fielddef.WithDefault(fielddef.Required("createdAt", dateTimeScalar, "ISO-8601 timestamp when the event occurred."), fielddef.Now()),
	}
	indexes := []ir.IndexDef{
		{Name: "name_seq", Keys: []string{"name", "seq"}},
		{Name: "created_at", Keys: []string{"createdAt"}},
	}
	return fields, indexes
}

func subscriptionFields() ([]*ir.FieldDef, []ir.IndexDef) {
	zero := "0"
	secret := fielddef.Required("secret", "string", "Client Standard Webhooks signing secret, encrypted at rest.")
	// Encrypted<string> (D85): the ORMs seal it with the database's field
	// keys, which verification requires of a database with webhook
	// subscriptions. Not Encrypted, a request body's envelope (D20).
	secret.EncryptedAtRest = true
	secret.Secret = true
	fields := []*ir.FieldDef{
		fielddef.Key(),
		fielddef.Required("callerSubject", "string", "Authenticated principal subject owning this webhook subscription."),
		fielddef.Required("eventName", "string", "MCP event type name this subscription listens to."),
		fielddef.Optional("filterJson", jsonScalar, "Validated subscription filter arguments (inputSchema)."),
		fielddef.Required("callbackUrl", "string", "Verified HTTPS webhook destination URL."),
		secret,
		fielddef.Required("expiresAt", dateTimeScalar, "Renewable TTL expiration timestamp."),
		fielddef.WithDefault(fielddef.Required("lastSeq", int64Scalar, "Last event sequence cursor dispatched to this subscription."), &zero),
		fielddef.WithDefault(fielddef.Required("createdAt", dateTimeScalar, "Timestamp when the subscription was created."), fielddef.Now()),
		fielddef.WithDefault(fielddef.Required("updatedAt", dateTimeScalar, "Timestamp when the subscription was last refreshed."), fielddef.Now()),
	}
	indexes := []ir.IndexDef{
		{Name: "event_expires", Keys: []string{"eventName", "expiresAt"}},
		{Name: "caller", Keys: []string{"callerSubject"}},
	}
	return fields, indexes
}

func deliveryFields() []*ir.FieldDef {
	return []*ir.FieldDef{
		fielddef.Required("subscriptionId", uuidScalar, "Target McpEventSubscription row identifier."),
		fielddef.Required("eventId", uuidScalar, "Event occurrence identifier (used for Standard Webhooks webhook-id)."),
		fielddef.Required("eventName", "string", "MCP event type name."),
		fielddef.Required("payloadJson", jsonScalar, "Serialized SEP-3415 event occurrence payload."),
		fielddef.Required("cursor", "string", "Opaque cursor included in the delivered event occurrence."),
	}
}
