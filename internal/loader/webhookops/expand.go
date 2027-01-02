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
	"slices"

	"github.com/parable-work/superschematic/internal/loader/opsexpand"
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

// Plan is what the expansion adds for the API's @webhookEndpointOperations
// set.
type Plan = opsexpand.Plan

type builder struct {
	opsexpand.Builder
}

// PlanSet works out what the expansion adds for set, given db, the API's
// database. It assumes the set passed verify.CheckWebhookEndpointOperations:
// db keeps the endpoints in the class the set names.
func PlanSet(set *ir.OperationSet, db *ir.Schema) *Plan {
	b := &builder{Builder: opsexpand.NewBuilder(&Plan{}, ir.OriginWebhookEndpoints)}
	b.NumberScalar = true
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
		b.Plan.Operations = append(b.Plan.Operations, op)
	}
	return b.Plan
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
	return b.AddType(ir.WebhookEventType, "An event a webhook endpoint may receive.", ir.RoleEmbeddedStruct,
		b.Field("name", "string", true, "The event's name, which an endpoint is registered for."),
		b.Field("description", "string", false, "What happened when it is sent."),
		b.Field("filterSchema", jsonScalar, false, "The JSON Schema of the filter an endpoint may give, whose properties are the filter's keys; absent for an event that takes none."),
		b.Field("payloadSchema", jsonScalar, true, "The JSON Schema of the data each delivery holds."),
	)
}

func (b *builder) createInput() ir.TypeRef {
	return b.AddType(ir.CreateWebhookEndpointInputType, "The webhook endpoint to register.", ir.RoleAPIInput,
		b.Field("event", "string", true, "The event it receives: one name of listWebhookEvents."),
		b.Field("url", "string", true, "Where its deliveries are sent, an https URL that no private address answers."),
		b.Field("filter", jsonScalar, false, "Keeps the events whose data holds these values, by the event's filterSchema; every one the caller may see unless given."),
		b.Field("description", "string", false, "What the endpoint is for."),
		b.secret(false, "The signing secret, whsec_ and base64, or text of 16 characters or more; one is made unless given."),
	)
}

func (b *builder) updateInput() ir.TypeRef {
	description := b.Field("description", "string", false, "What the endpoint is for; null for none.")
	description.TakesNull = true
	return b.AddType(ir.UpdateWebhookEndpointInputType, "What to change of a webhook endpoint; a member left out stays.", ir.RoleAPIInput,
		b.Field("url", "string", false, "Where its deliveries are sent."),
		b.Field("filter", jsonScalar, false, "The filter; null for every event the owner may see."),
		description,
	)
}

func (b *builder) rotateInput() ir.TypeRef {
	overlap := b.Field("overlapSeconds", int64Scalar, false, fmt.Sprintf("How long the old secret still signs beside the new one, in seconds; %d unless given, and 0 for no time.", ir.WebhookSecretDefaultOverlapSeconds))
	least, most := 0.0, float64(ir.WebhookSecretMaxOverlapSeconds)
	overlap.ValidateMin, overlap.ValidateMax = &least, &most
	return b.AddType(ir.RotateWebhookEndpointSecretType, "The rotation of a webhook endpoint's signing secret.", ir.RoleAPIInput,
		b.secret(false, "The new secret; one is made unless given."),
		overlap,
	)
}

func (b *builder) endpoint() ir.TypeRef {
	return b.AddType(ir.WebhookEndpointType, "A URL that receives an event of the API.", ir.RoleEmbeddedStruct,
		b.Field("id", uuidScalar, true, "The endpoint's id."),
		b.Field("event", "string", true, "The event it receives."),
		b.Field("url", "string", true, "Where its deliveries are sent; its origin alone for a caller who does not own it."),
		b.Field("filter", jsonScalar, false, "The filter its events pass; absent for none."),
		b.Field("description", "string", false, "What it is for."),
		b.Field("owner", "string", true, "Who registered it, as <kind>:<subject>: what it receives is what they may read."),
		b.Field("mine", "boolean", true, "Whether the caller is its owner."),
		b.FieldOf("status", b.AddEnum(ir.WebhookEndpointStatusEnum, "Whether a webhook endpoint receives its events.", ir.WebhookEndpointActive, ir.WebhookEndpointDisabled), true, "Whether it receives its events."),
		b.Field("disabledAt", dateTimeScalar, false, "When it was disabled."),
		b.FieldOf("disabledReason", b.AddEnum(ir.WebhookEndpointDisabledReasonEnum, "Who or what disabled a webhook endpoint.", ir.WebhookEndpointDisabledByOwner, ir.WebhookEndpointDisabledByManager, ir.WebhookEndpointDisabledByFailures), false, "Who or what disabled it: its owner, a manager, or deliveries that failed on every try."),
		b.Field("previousSecretUntil", dateTimeScalar, false, "Until when the secret it had before the last rotation still signs its deliveries."),
		b.Field("createdAt", dateTimeScalar, true, "When it was registered."),
		b.Field("updatedAt", dateTimeScalar, true, "When it last changed."),
	)
}

func (b *builder) endpointSecret() ir.TypeRef {
	return b.AddType(ir.WebhookEndpointSecretType, "A webhook endpoint and its signing secret.", ir.RoleEmbeddedStruct,
		b.FieldOf("endpoint", b.endpoint(), true, "The endpoint."),
		b.secret(true, "The secret that signs its deliveries. It is answered once; the database keeps it encrypted, and no other route reads it."),
	)
}

func (b *builder) deliveryState() ir.TypeRef {
	return b.AddEnum(ir.WebhookDeliveryStateEnum, "Where a delivery is: waiting for its next try, being sent, answered by its receiver, or given up.",
		ir.WebhookDeliveryWaiting, ir.WebhookDeliverySending, ir.WebhookDeliveryDelivered, ir.WebhookDeliveryDead)
}

func (b *builder) delivery() ir.TypeRef {
	return b.AddType(ir.WebhookDeliveryType, "One event sent, or to be sent, to a webhook endpoint.", ir.RoleEmbeddedStruct,
		b.Field("id", uuidScalar, true, "The delivery's id."),
		b.Field("endpointId", uuidScalar, true, "The endpoint it is sent to."),
		b.Field("event", "string", true, "The event's name; "+ir.WebhookTestEvent+" for a test."),
		b.Field("eventId", "string", true, "The event's id, an opaque string: the same in the webhook-id header and in the body, each time the event is sent."),
		b.FieldOf("state", b.deliveryState(), true, "Where it is."),
		b.Field("attempts", int64Scalar, true, "How many times it was tried."),
		b.Field("nextAttemptAt", dateTimeScalar, false, "When a waiting one is tried next."),
		b.Field("lastError", "string", false, "Why the last try failed."),
		b.Field("test", "boolean", true, "Whether testWebhookEndpoint sent it."),
		b.Field("createdAt", dateTimeScalar, true, "When it was queued."),
		b.Field("updatedAt", dateTimeScalar, true, "When it last changed."),
		b.Field("payload", jsonScalar, false, "The body it sends. Only getWebhookDelivery answers it, to the endpoint's owner."),
	)
}

func (b *builder) argument(op *ir.FieldDef, name, comment string) {
	b.UseScalar(uuidScalar)
	op.Arguments = append(op.Arguments, &ir.ArgumentDef{Name: name, Comment: comment, TypeRef: ir.TypeRef{Name: uuidScalar}, Required: true})
}

func (b *builder) input(op *ir.FieldDef, ref ir.TypeRef) {
	op.Arguments = append(op.Arguments, &ir.ArgumentDef{Name: ir.WebhookEndpointInputArgument, TypeRef: ref, Required: true})
}

// secret is the member that carries a signing secret, marked as an API key's
// token is: the answer holds it, and what a language prints or masks of its
// type does not.
func (b *builder) secret(required bool, comment string) *ir.FieldDef {
	fd := b.Field("secret", "string", required, comment)
	fd.Secret = true
	return fd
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
	opsexpand.Merge(api, db, plan)
	return plan.Scalars
}
