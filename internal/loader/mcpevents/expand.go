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

// The purposes of the indexes a database with webhook endpoints gains (#821).
const (
	// OwnerIndexName is the subscriptions' index a caller's endpoints are
	// listed by, newest first.
	OwnerIndexName = "owner_created"
	// DeliveryLogIndexName is the deliveries' index one endpoint's log is
	// read by, newest first.
	DeliveryLogIndexName = "subscription_created"
)

// Expand adds the fields and indexes of every @mcpEvents class's part that the
// class does not declare itself. Returns the scalar names used so the loader
// can hydrate them.
func Expand(schema *ir.Schema) []string {
	used := false
	endpoints := schema.MCPEventsPart(ir.MCPEventsPartSubscriptions).KeepsWebhookEndpoints()
	for _, name := range slices.Sorted(maps.Keys(schema.Types)) {
		td := schema.Types[name]
		if td == nil || td.MCPEvents == nil {
			continue
		}
		fields, indexes := PartFields(td.MCPEvents)
		if fields == nil {
			continue
		}
		if endpoints && td.MCPEvents.Part == ir.MCPEventsPartDeliveries {
			// createdAt is no field of the message: it is a column every
			// queue keeps (ir.QueueColumnCreatedAt), which sqlgen resolves.
			indexes = append(indexes, ir.IndexDef{Name: DeliveryLogIndexName, Keys: ir.IndexKeys("subscriptionId", "createdAt")})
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
		if fields, indexes := PartFields(td.MCPEvents); fields != nil {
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

// PartFields returns the fields and indexes for an @mcpEvents declaration.
func PartFields(def *ir.MCPEventsDef) ([]*ir.FieldDef, []ir.IndexDef) {
	switch def.Part {
	case ir.MCPEventsPartLog:
		return logFields()
	case ir.MCPEventsPartSubscriptions:
		fields, indexes := subscriptionFields()
		if def.Endpoints {
			added, addedIndexes := endpointFields()
			fields, indexes = append(fields, added...), append(indexes, addedIndexes...)
		}
		return fields, indexes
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
		{Name: "name_seq", Keys: ir.IndexKeys("name", "seq")},
		{Name: "created_at", Keys: ir.IndexKeys("createdAt")},
	}
	return fields, indexes
}

func subscriptionFields() ([]*ir.FieldDef, []ir.IndexDef) {
	zero := "0"
	secret := sealed(fielddef.Required("secret", "string", "Client Standard Webhooks signing secret, encrypted at rest."))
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
		{Name: "event_expires", Keys: ir.IndexKeys("eventName", "expiresAt")},
		{Name: "caller", Keys: ir.IndexKeys("callerSubject")},
	}
	return fields, indexes
}

// sealed marks fd Encrypted<string> (D85): the ORMs seal it with the
// database's field keys, which verification requires of a database with
// webhook subscriptions. Not Encrypted, a request body's envelope (D20).
func sealed(fd *ir.FieldDef) *ir.FieldDef {
	fd.EncryptedAtRest = true
	fd.Secret = true
	return fd
}

// endpointFields are what a subscriptions table that keeps webhook endpoints
// holds beside a subscription's fields (#821). Each is optional or has a
// default, so a database with subscriptions gains them with its rows kept.
func endpointFields() ([]*ir.FieldDef, []ir.IndexDef) {
	no := "false"
	fields := []*ir.FieldDef{
		fielddef.WithDefault(fielddef.Required("endpoint", "boolean", "Whether the row is a webhook endpoint registered over REST, not an MCP client's subscription."), &no),
		fielddef.Optional("owner", "string", "The principal that registered the endpoint, as <kind>:<subject>."),
		fielddef.Optional("description", "string", "What the endpoint is for, in its owner's words."),
		fielddef.Optional("disabledAt", dateTimeScalar, "When the endpoint was disabled; null for an active one."),
		fielddef.Optional("disabledReason", "string", "Who or what disabled the endpoint: owner, manager or failures."),
		sealed(fielddef.Optional("previousSecret", "string", "The signing secret the last rotation replaced, encrypted at rest.")),
		fielddef.Optional("previousSecretUntil", dateTimeScalar, "When a delivery stops being signed with the replaced secret too."),
	}
	return fields, []ir.IndexDef{{Name: OwnerIndexName, Keys: ir.IndexKeys("owner", "createdAt")}}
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
