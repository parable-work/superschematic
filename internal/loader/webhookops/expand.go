// Package webhookops adds webhook endpoints to an API as routes (#821). An
// API marks a class with no members @webhookEndpointOperations(Table,
// { managePermission? }), from @superschematic/api, naming the class of its
// database that keeps them:
//
//	@webhookEndpointOperations(McpEventSubscription, { managePermission: "webhooks.manage" })
//	@requirePermission(["webhooks.use"])
//	export abstract class Webhooks {}
//
// Once the set passes its checks (verify.CheckWebhookEndpointOperations), and
// before the rest of the verification pass, the loader fills it here with
// ir.WebhookEndpointOperationNames, in that order: the events another system
// may ask for; the routes that create, list, read, update and delete an
// endpoint, rotate its secret, enable, disable and test it; and its delivery
// log, one delivery of it, and sending one again. Each needs a caller (Auth),
// takes the class's @requirePermission as its own, and carries the marker
// ir.FieldDef.WebhookEndpointOperation, by which a server routes it to its
// runtime's webhook endpoints. None is an MCP tool: an MCP client subscribes
// with events/subscribe. So every check the pass makes of an authored
// operation holds for these, and the OpenAPI document, the SDKs and the
// permission catalog read them as any other.
package webhookops

import (
	"fmt"
	"maps"
	"slices"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// The scalars the added types name beside the primitives.
const (
	uuidScalar     = "Identity.UUID"
	int64Scalar    = "Generic.Int64"
	dateTimeScalar = "Temporal.DateTime"
	jsonScalar     = "Generic.JSON"
)

// spec is one operation of the set: where it is routed, its @docs title and
// capability, and what it does.
type spec struct {
	method, path, title, capability, description string
}

const (
	endpointPath   = ir.WebhookEndpointsPath + "/{" + ir.WebhookEndpointParam + "}"
	deliveriesPath = endpointPath + "/deliveries"
	deliveryPath   = deliveriesPath + "/{" + ir.WebhookDeliveryParam + "}"
)

var specs = map[string]spec{
	ir.WebhookEndpointOpListEvents: {"GET", ir.WebhookEventsPath, "Webhook events", "webhook.events.list",
		"Lists the events a webhook endpoint may receive, of those the caller may see: each one's name, the filter it takes and the shape of what it sends."},
	ir.WebhookEndpointOpCreate: {"POST", ir.WebhookEndpointsPath, "Create webhook endpoint", "webhook.endpoints.create",
		"Registers a URL that receives a signed POST each time an event happens. The endpoint is the caller's, and receives what the caller may read, until it is disabled or deleted. The answer holds the signing secret, which nothing can read again."},
	ir.WebhookEndpointOpList: {"GET", ir.WebhookEndpointsPath, "Webhook endpoints", "webhook.endpoints.list",
		"Lists the caller's webhook endpoints, newest first, a page at a time. all lists everyone's, for a caller who may manage them."},
	ir.WebhookEndpointOpGet: {"GET", endpointPath, "Webhook endpoint", "webhook.endpoints.read",
		"Reads one webhook endpoint, with no secret: the caller's own, or anyone's for a caller who may manage them, who sees the origin of its URL alone."},
	ir.WebhookEndpointOpUpdate: {"PATCH", endpointPath, "Update webhook endpoint", "webhook.endpoints.update",
		"Changes the URL, the filter or the description of the caller's endpoint. A null filter or description clears it, and one left out stays. The event does not change: register another endpoint for another event."},
	ir.WebhookEndpointOpDelete: {"DELETE", endpointPath, "Delete webhook endpoint", "webhook.endpoints.delete",
		"Deletes a webhook endpoint. What was still to be sent to it is not sent."},
	ir.WebhookEndpointOpRotateSecret: {"POST", endpointPath + "/rotate-secret", "Rotate webhook secret", "webhook.endpoints.rotate-secret",
		"Gives the caller's endpoint a new signing secret, answered once. The old one signs each delivery beside it for overlapSeconds, so a receiver can change over without missing one."},
	ir.WebhookEndpointOpEnable: {"POST", endpointPath + "/enable", "Enable webhook endpoint", "webhook.endpoints.enable",
		"Enables the caller's endpoint again. It receives what happens from now on, and nothing of what happened while it was disabled."},
	ir.WebhookEndpointOpDisable: {"POST", endpointPath + "/disable", "Disable webhook endpoint", "webhook.endpoints.disable",
		"Stops sending to a webhook endpoint, and keeps it, until its owner enables it again."},
	ir.WebhookEndpointOpTest: {"POST", endpointPath + "/test", "Test webhook endpoint", "webhook.endpoints.test",
		"Sends one delivery of the event " + ir.WebhookTestEvent + ", with no data, to the caller's endpoint, signed as any other."},
	ir.WebhookEndpointOpListDeliveries: {"GET", deliveriesPath, "Webhook deliveries", "webhook.deliveries.list",
		"Lists what was sent to a webhook endpoint, and what is still to be, newest first, a page at a time. state keeps those in one state."},
	ir.WebhookEndpointOpGetDelivery: {"GET", deliveryPath, "Webhook delivery", "webhook.deliveries.read",
		"Reads one delivery of a webhook endpoint, with the body it sends when the endpoint is the caller's."},
	ir.WebhookEndpointOpRedeliver: {"POST", deliveryPath + "/redeliver", "Redeliver", "webhook.deliveries.redeliver",
		"Sends a delivery of the caller's endpoint again, with the body and the webhook-id it had: a dead one is tried again at once, and a delivered one is sent once more as a new delivery."},
}

// RestPath is the route of the operation op, below the API's prefix.
func RestPath(op string) string { return specs[op].path }

// Method is the HTTP method of the operation op.
func Method(op string) string { return specs[op].method }

// Added is a type or an enum the expansion adds: its kind ("type" or "enum")
// and its name.
type Added struct {
	Kind string
	Name string
}

// Plan is what the expansion adds for the API's @webhookEndpointOperations
// set.
type Plan struct {
	Operations []*ir.FieldDef
	Types      []*ir.TypeDef
	Enums      []*ir.EnumDef
	// Added lists every type and enum, in the order they are first named.
	Added []Added
	// Scalars are the scalar names the operations and types name.
	Scalars []string
}

type builder struct {
	plan  *Plan
	named map[string]bool
}

// PlanSet works out what the expansion adds for set, given db, the API's
// database. It assumes the set passed verify.CheckWebhookEndpointOperations:
// db keeps the endpoints in the class the set names.
func PlanSet(set *ir.OperationSet, db *ir.Schema) *Plan {
	b := &builder{plan: &Plan{}, named: map[string]bool{}}
	for _, name := range ir.WebhookEndpointOperationNames {
		s := specs[name]
		op := &ir.FieldDef{
			Name: name, Comment: s.description, Required: true, HTTPMethod: s.method, RestPath: s.path,
			Auth: true, Permissions: slices.Clone(set.Permissions), Origin: ir.OriginWebhookEndpoints,
			WebhookEndpointOperation: &ir.WebhookEndpointOperation{Op: name, Database: db.Name, Table: set.WebhookEndpointOperations.Table},
			Docs: &ir.OperationDocs{
				Title: s.title, Description: s.description, Capability: s.capability,
				Lifecycle: ir.DocsLifecycleActive, Visibility: ir.DocsVisibilityPublic, MappingStatus: ir.DocsMappingStatusMapped,
			},
			MCP: &ir.OperationMCP{Hidden: true, HiddenReason: ir.WebhookEndpointMCPHiddenReason},
		}
		if s.method == "GET" {
			op.Docs.ReplayMode = ir.DocsReplayModeReadOnly
		}
		b.signature(op)
		b.plan.Operations = append(b.plan.Operations, op)
	}
	return b.plan
}

// signature gives op its arguments and its result.
func (b *builder) signature(op *ir.FieldDef) {
	switch op.Name {
	case ir.WebhookEndpointOpListEvents, ir.WebhookEndpointOpCreate, ir.WebhookEndpointOpList:
	default:
		b.argument(op, ir.WebhookEndpointParam, "The id of the webhook endpoint.")
	}
	page := &ir.OperationPage{DefaultLimit: ir.WebhookEndpointDefaultLimit, MaxLimit: ir.WebhookEndpointMaxLimit}
	switch op.Name {
	case ir.WebhookEndpointOpListEvents:
		op.TypeRef = b.event()
		op.TypeRef.IsArray = true
	case ir.WebhookEndpointOpCreate:
		b.input(op, b.createInput())
		op.TypeRef = b.endpointSecret()
	case ir.WebhookEndpointOpList:
		op.Arguments = append(op.Arguments, &ir.ArgumentDef{
			Name:    ir.WebhookEndpointAllArgument,
			Comment: "Lists every endpoint of the tenant, not the caller's alone. Only a caller who may manage them may ask.",
			TypeRef: ir.TypeRef{Name: "boolean"},
			IsQuery: true,
		})
		op.Page = page
		op.TypeRef = b.endpoint()
		op.TypeRef.IsArray = true
	case ir.WebhookEndpointOpGet, ir.WebhookEndpointOpEnable, ir.WebhookEndpointOpDisable:
		op.TypeRef = b.endpoint()
	case ir.WebhookEndpointOpUpdate:
		b.input(op, b.updateInput())
		op.TypeRef = b.endpoint()
	case ir.WebhookEndpointOpDelete:
		// As a table operation's delete and a file's removal answer.
		op.TypeRef = ir.TypeRef{Name: "boolean"}
	case ir.WebhookEndpointOpRotateSecret:
		b.input(op, b.rotateInput())
		op.TypeRef = b.endpointSecret()
	case ir.WebhookEndpointOpTest:
		op.TypeRef = b.delivery()
	case ir.WebhookEndpointOpListDeliveries:
		op.Arguments = append(op.Arguments, &ir.ArgumentDef{
			Name:    ir.WebhookDeliveryStateArgument,
			Comment: "Keeps the deliveries in this state.",
			TypeRef: b.deliveryState(),
			IsQuery: true,
		})
		op.Page = page
		op.TypeRef = b.delivery()
		op.TypeRef.IsArray = true
	case ir.WebhookEndpointOpGetDelivery, ir.WebhookEndpointOpRedeliver:
		b.argument(op, ir.WebhookDeliveryParam, "The id of the delivery, one of the endpoint's.")
		op.TypeRef = b.delivery()
	}
}

func (b *builder) event() ir.TypeRef {
	return b.addType(ir.WebhookEventType, "An event a webhook endpoint may receive.", ir.RoleEmbeddedStruct,
		b.field("name", "string", true, "The event's name, which an endpoint is registered for."),
		b.field("description", "string", false, "What happened when it is sent."),
		b.field("filterSchema", jsonScalar, false, "The JSON Schema of the filter an endpoint may give, whose properties are the filter's keys; absent for an event that takes none."),
		b.field("payloadSchema", jsonScalar, true, "The JSON Schema of the data each delivery holds."),
	)
}

func (b *builder) createInput() ir.TypeRef {
	return b.addType(ir.CreateWebhookEndpointInputType, "The webhook endpoint to register.", ir.RoleAPIInput,
		b.field("event", "string", true, "The event it receives: one name of listWebhookEvents."),
		b.field("url", "string", true, "Where its deliveries are sent, an https URL that no private address answers."),
		b.field("filter", jsonScalar, false, "Keeps the events whose data holds these values, by the event's filterSchema; every one the caller may see unless given."),
		b.field("description", "string", false, "What the endpoint is for."),
		b.secret(false, "The signing secret, whsec_ and base64, or text of 16 characters or more; one is made unless given."),
	)
}

func (b *builder) updateInput() ir.TypeRef {
	return b.addType(ir.UpdateWebhookEndpointInputType, "What to change of a webhook endpoint; a member left out stays.", ir.RoleAPIInput,
		b.field("url", "string", false, "Where its deliveries are sent."),
		b.field("filter", jsonScalar, false, "The filter; null for every event the owner may see."),
		b.field("description", "string", false, "What the endpoint is for; null for none."),
	)
}

func (b *builder) rotateInput() ir.TypeRef {
	overlap := b.field("overlapSeconds", int64Scalar, false, fmt.Sprintf("How long the old secret still signs beside the new one, in seconds; %d unless given, and 0 for no time.", ir.WebhookSecretDefaultOverlapSeconds))
	least, most := 0.0, float64(ir.WebhookSecretMaxOverlapSeconds)
	overlap.ValidateMin, overlap.ValidateMax = &least, &most
	return b.addType(ir.RotateWebhookEndpointSecretType, "The rotation of a webhook endpoint's signing secret.", ir.RoleAPIInput,
		b.secret(false, "The new secret; one is made unless given."),
		overlap,
	)
}

func (b *builder) endpoint() ir.TypeRef {
	return b.addType(ir.WebhookEndpointType, "A URL that receives an event of the API.", ir.RoleEmbeddedStruct,
		b.field("id", uuidScalar, true, "The endpoint's id."),
		b.field("event", "string", true, "The event it receives."),
		b.field("url", "string", true, "Where its deliveries are sent; its origin alone for a caller who does not own it."),
		b.field("filter", jsonScalar, false, "The filter its events pass; absent for none."),
		b.field("description", "string", false, "What it is for."),
		b.field("owner", "string", true, "Who registered it, as <kind>:<subject>: what it receives is what they may read."),
		b.field("mine", "boolean", true, "Whether the caller is its owner."),
		b.fieldOf("status", b.addEnum(ir.WebhookEndpointStatusEnum, "Whether a webhook endpoint receives its events.", ir.WebhookEndpointActive, ir.WebhookEndpointDisabled), true, "Whether it receives its events."),
		b.field("disabledAt", dateTimeScalar, false, "When it was disabled."),
		b.fieldOf("disabledReason", b.addEnum(ir.WebhookEndpointDisabledReasonEnum, "Who or what disabled a webhook endpoint.", ir.WebhookEndpointDisabledByOwner, ir.WebhookEndpointDisabledByManager, ir.WebhookEndpointDisabledByFailures), false, "Who or what disabled it: its owner, a manager, or deliveries that failed on every try."),
		b.field("previousSecretUntil", dateTimeScalar, false, "Until when the secret it had before the last rotation still signs its deliveries."),
		b.field("createdAt", dateTimeScalar, true, "When it was registered."),
		b.field("updatedAt", dateTimeScalar, true, "When it last changed."),
	)
}

func (b *builder) endpointSecret() ir.TypeRef {
	return b.addType(ir.WebhookEndpointSecretType, "A webhook endpoint and its signing secret.", ir.RoleEmbeddedStruct,
		b.fieldOf("endpoint", b.endpoint(), true, "The endpoint."),
		b.secret(true, "The secret that signs its deliveries. It is answered once; the database keeps it encrypted, and no other route reads it."),
	)
}

func (b *builder) deliveryState() ir.TypeRef {
	return b.addEnum(ir.WebhookDeliveryStateEnum, "Where a delivery is: waiting for its next try, being sent, answered by its receiver, or given up.",
		ir.WebhookDeliveryWaiting, ir.WebhookDeliverySending, ir.WebhookDeliveryDelivered, ir.WebhookDeliveryDead)
}

func (b *builder) delivery() ir.TypeRef {
	return b.addType(ir.WebhookDeliveryType, "One event sent, or to be sent, to a webhook endpoint.", ir.RoleEmbeddedStruct,
		b.field("id", uuidScalar, true, "The delivery's id."),
		b.field("endpointId", uuidScalar, true, "The endpoint it is sent to."),
		b.field("event", "string", true, "The event's name; "+ir.WebhookTestEvent+" for a test."),
		b.field("eventId", "string", true, "The event's id, an opaque string: the same in the webhook-id header and in the body, each time the event is sent."),
		b.fieldOf("state", b.deliveryState(), true, "Where it is."),
		b.field("attempts", int64Scalar, true, "How many times it was tried."),
		b.field("nextAttemptAt", dateTimeScalar, false, "When a waiting one is tried next."),
		b.field("lastError", "string", false, "Why the last try failed."),
		b.field("test", "boolean", true, "Whether testWebhookEndpoint sent it."),
		b.field("createdAt", dateTimeScalar, true, "When it was queued."),
		b.field("updatedAt", dateTimeScalar, true, "When it last changed."),
		b.field("payload", jsonScalar, false, "The body it sends. Only getWebhookDelivery answers it, to the endpoint's owner."),
	)
}

func (b *builder) argument(op *ir.FieldDef, name, comment string) {
	b.useScalar(uuidScalar)
	op.Arguments = append(op.Arguments, &ir.ArgumentDef{Name: name, Comment: comment, TypeRef: ir.TypeRef{Name: uuidScalar}, Required: true})
}

func (b *builder) input(op *ir.FieldDef, ref ir.TypeRef) {
	op.Arguments = append(op.Arguments, &ir.ArgumentDef{Name: ir.WebhookEndpointInputArgument, TypeRef: ref, Required: true})
}

// claim reports whether name is one the expansion has not added yet, and
// records it.
func (b *builder) claim(kind, name string) bool {
	if b.named[name] {
		return false
	}
	b.named[name] = true
	b.plan.Added = append(b.plan.Added, Added{Kind: kind, Name: name})
	return true
}

func (b *builder) useScalar(name string) {
	switch name {
	case "string", "boolean":
		return
	}
	if !slices.Contains(b.plan.Scalars, name) {
		b.plan.Scalars = append(b.plan.Scalars, name)
	}
}

func (b *builder) field(name, typeName string, required bool, comment string) *ir.FieldDef {
	b.useScalar(typeName)
	return b.fieldOf(name, ir.TypeRef{Name: typeName}, required, comment)
}

// secret is the member that carries a signing secret, marked as an API key's
// token is: the answer holds it, and what a language prints or masks of its
// type does not.
func (b *builder) secret(required bool, comment string) *ir.FieldDef {
	fd := b.field("secret", "string", required, comment)
	fd.Secret = true
	return fd
}

func (b *builder) fieldOf(name string, ref ir.TypeRef, required bool, comment string) *ir.FieldDef {
	return &ir.FieldDef{Name: name, Comment: comment, TypeRef: ref, Required: required, Origin: ir.OriginWebhookEndpoints}
}

func (b *builder) addType(name, comment string, role ir.Role, fields ...*ir.FieldDef) ir.TypeRef {
	if b.claim("type", name) {
		b.plan.Types = append(b.plan.Types, &ir.TypeDef{Name: name, Comment: comment, Role: role, Origin: ir.OriginWebhookEndpoints, Fields: fields})
	}
	return ir.TypeRef{Name: name}
}

func (b *builder) addEnum(name, comment string, values ...string) ir.TypeRef {
	if b.claim("enum", name) {
		def := &ir.EnumDef{Name: name, Comment: comment, Origin: ir.OriginWebhookEndpoints}
		for _, value := range values {
			def.Values = append(def.Values, ir.EnumValueDef{Name: codegen.ToPascalCase(value), SerializedAs: value})
		}
		b.plan.Enums = append(b.plan.Enums, def)
	}
	return ir.TypeRef{Name: name}
}

// Expand fills the @webhookEndpointOperations set of api with its operations,
// and adds the types they take and answer. db is the API's database. It
// assumes the set passed verify.CheckWebhookEndpointOperations, and does
// nothing for an API without one. It returns the scalar names the added types
// use, so the caller can hydrate any api did not hold; one only db declares
// is copied from it. It may run again on its own output.
func Expand(api, db *ir.Schema) []string {
	set := api.WebhookEndpointSet()
	if set == nil || db == nil {
		return nil
	}
	plan := PlanSet(set, db)
	set.Operations = plan.Operations
	if api.Types == nil {
		api.Types = map[string]*ir.TypeDef{}
	}
	if api.Enums == nil {
		api.Enums = map[string]*ir.EnumDef{}
	}
	if api.Scalars == nil {
		api.Scalars = map[string]*ir.ScalarDef{}
	}
	for _, td := range plan.Types {
		td.Owner = api.Name
		api.Types[td.Name] = td
	}
	for _, ed := range plan.Enums {
		ed.Owner = api.Name
		api.Enums[ed.Name] = ed
	}
	for _, name := range plan.Scalars {
		if api.Scalars[name] != nil {
			continue
		}
		def := &ir.ScalarDef{Name: name}
		if declared := db.Scalars[name]; declared != nil {
			copied := *declared
			copied.TypeMappings = maps.Clone(declared.TypeMappings)
			copied.ReservedWords = slices.Clone(declared.ReservedWords)
			def = &copied
		}
		api.Scalars[name] = def
	}
	return plan.Scalars
}
