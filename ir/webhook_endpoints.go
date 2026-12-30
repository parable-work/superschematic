package ir

// Webhook endpoints over REST (#821). Another system that speaks no MCP
// registers a URL for one of an API's events, keeps it with no renewal,
// rotates its signing secret, and reads what was sent to it. An endpoint is a
// row of the database's webhook subscriptions, which the declaration opts in
// to:
//
//	@mcpEvents("subscriptions", { endpoints: true })
//	export abstract class McpEventSubscription {}
//
// so the fan-out, the deliveries queue, the worker that signs and sends, and
// the target policy are the ones an MCP client's subscription uses. An API
// serves the routes from a class with no members, from @superschematic/api:
//
//	@webhookEndpointOperations(McpEventSubscription, { managePermission: "webhooks.manage" })
//	@requirePermission(["webhooks.use"])
//	export abstract class Webhooks {}
//
// The reader records the decorator as OperationSet.WebhookEndpointOperations
// and the class's @auth and @requirePermission as the set's Auth and
// Permissions. The loader reads the API's database and fills the set with
// WebhookEndpointOperationNames, each with Origin OriginWebhookEndpoints and
// FieldDef.WebhookEndpointOperation set, and adds the types they take and
// answer with the same Origin.
//
// Who may call one is the server's to decide per row: an endpoint is its
// owner's, the principal that registered it, and a caller who holds
// managePermission may read, disable and delete another's
// (WebhookEndpointManaged). Anyone else hears of no such endpoint.

// OriginWebhookEndpoints is the Origin of the operations and types the loader
// adds for a @webhookEndpointOperations set, so the schema writer writes the
// decorator in their place.
const OriginWebhookEndpoints = "webhookEndpoints"

// The operations of a @webhookEndpointOperations set, which are the methods
// of each runtime's WebhookEndpoints too.
const (
	WebhookEndpointOpListEvents     = "listWebhookEvents"
	WebhookEndpointOpCreate         = "createWebhookEndpoint"
	WebhookEndpointOpList           = "listWebhookEndpoints"
	WebhookEndpointOpGet            = "getWebhookEndpoint"
	WebhookEndpointOpUpdate         = "updateWebhookEndpoint"
	WebhookEndpointOpDelete         = "deleteWebhookEndpoint"
	WebhookEndpointOpRotateSecret   = "rotateWebhookEndpointSecret"
	WebhookEndpointOpEnable         = "enableWebhookEndpoint"
	WebhookEndpointOpDisable        = "disableWebhookEndpoint"
	WebhookEndpointOpTest           = "testWebhookEndpoint"
	WebhookEndpointOpListDeliveries = "listWebhookDeliveries"
	WebhookEndpointOpGetDelivery    = "getWebhookDelivery"
	WebhookEndpointOpRedeliver      = "redeliverWebhookDelivery"
)

// WebhookEndpointOperationNames are the set's operations, in the order the
// loader adds them.
var WebhookEndpointOperationNames = []string{
	WebhookEndpointOpListEvents,
	WebhookEndpointOpCreate,
	WebhookEndpointOpList,
	WebhookEndpointOpGet,
	WebhookEndpointOpUpdate,
	WebhookEndpointOpDelete,
	WebhookEndpointOpRotateSecret,
	WebhookEndpointOpEnable,
	WebhookEndpointOpDisable,
	WebhookEndpointOpTest,
	WebhookEndpointOpListDeliveries,
	WebhookEndpointOpGetDelivery,
	WebhookEndpointOpRedeliver,
}

// The routes' path segments and parameters. The notifier serves
// /webhooks/{slot} for inbound channels, so no route here is under webhooks/.
const (
	WebhookEventsPath    = "webhook-events"
	WebhookEndpointsPath = "webhook-endpoints"
	WebhookEndpointParam = "endpointId"
	WebhookDeliveryParam = "deliveryId"
)

// The query arguments of the two lists.
const (
	// WebhookEndpointAllArgument lists every endpoint of the tenant, for a
	// caller who holds the manage permission.
	WebhookEndpointAllArgument = "all"
	// WebhookDeliveryStateArgument keeps the deliveries in one state.
	WebhookDeliveryStateArgument = "state"
)

// WebhookEndpointInputArgument is the argument that carries an operation's
// request body.
const WebhookEndpointInputArgument = "input"

// The types and enums the loader adds for a @webhookEndpointOperations set.
const (
	WebhookEventType                  = "WebhookEvent"
	WebhookEndpointType               = "WebhookEndpoint"
	WebhookEndpointSecretType         = "WebhookEndpointSecret"
	WebhookDeliveryType               = "WebhookDelivery"
	CreateWebhookEndpointInputType    = "CreateWebhookEndpointInput"
	UpdateWebhookEndpointInputType    = "UpdateWebhookEndpointInput"
	RotateWebhookEndpointSecretType   = "RotateWebhookEndpointSecretInput"
	WebhookEndpointStatusEnum         = "WebhookEndpointStatus"
	WebhookEndpointDisabledReasonEnum = "WebhookEndpointDisabledReason"
	WebhookDeliveryStateEnum          = "WebhookDeliveryState"
)

// The states a WebhookDelivery answers, one per QueueStates value a delivery
// can hold, in the words of someone who waits for it.
const (
	WebhookDeliveryWaiting   = "waiting"   // QueueStateReady
	WebhookDeliverySending   = "sending"   // QueueStateClaimed
	WebhookDeliveryDelivered = "delivered" // QueueStateDone
	WebhookDeliveryDead      = "dead"      // QueueStateDead
)

// Whether an endpoint receives its events (WebhookEndpoint.status).
const (
	WebhookEndpointActive   = "active"
	WebhookEndpointDisabled = "disabled"
)

// Who or what disabled an endpoint (the row's disabledReason).
const (
	WebhookEndpointDisabledByOwner    = "owner"
	WebhookEndpointDisabledByManager  = "manager"
	WebhookEndpointDisabledByFailures = "failures"
)

// WebhookTestEvent is the event name of the delivery testWebhookEndpoint
// queues. A delivery of it never counts toward disabling its endpoint, so no
// @mcpEvent of an API that serves the operations may take the name.
const WebhookTestEvent = "webhook.test"

// The limits the operations hold a request to.
const (
	// WebhookEndpointDefaultLimit and WebhookEndpointMaxLimit are the pages
	// of both lists.
	WebhookEndpointDefaultLimit = 50
	WebhookEndpointMaxLimit     = 200
	// WebhookSecretDefaultOverlapSeconds is how long a rotated secret still
	// signs beside the new one when the request does not say: a day.
	WebhookSecretDefaultOverlapSeconds = 86400
	// WebhookSecretMaxOverlapSeconds is the longest a request may ask for: a
	// week.
	WebhookSecretMaxOverlapSeconds = 604800
)

// WebhookEndpointMCPHiddenReason is why no operation of the set is an MCP
// tool.
const WebhookEndpointMCPHiddenReason = "An MCP client subscribes with events/subscribe; this operation's answer or effect is a webhook of another system (#821)."

// WebhookEndpointOperationsConfig is @webhookEndpointOperations on an API
// operation set (#821).
type WebhookEndpointOperationsConfig struct {
	// Table is the class of the API's database marked
	// @mcpEvents("subscriptions", { endpoints: true }).
	Table string `json:"table" yaml:"table"`

	// ManagePermission is the permission whose holder lists every endpoint
	// of the tenant, reads one with its delivery log, and disables or
	// deletes it. Empty is no such caller: an endpoint is its owner's alone.
	ManagePermission string `json:"managePermission,omitempty" yaml:"managePermission,omitempty"`
}

// WebhookEndpointOperation marks an operation the loader added for a
// @webhookEndpointOperations set.
type WebhookEndpointOperation struct {
	// Op is one of WebhookEndpointOperationNames.
	Op string `json:"op" yaml:"op"`

	// Database is the DB service whose subscriptions hold the endpoints, the
	// API's database.
	Database string `json:"database" yaml:"database"`

	// Table is the type name of its @mcpEvents("subscriptions") class.
	Table string `json:"table" yaml:"table"`
}

// IsWebhookEndpointOperations reports whether the set is
// @webhookEndpointOperations, whose operations the loader adds.
func (s *OperationSet) IsWebhookEndpointOperations() bool {
	return s != nil && s.WebhookEndpointOperations != nil
}

// WebhookEndpointSet is the API's @webhookEndpointOperations set, or nil.
func (s *Schema) WebhookEndpointSet() *OperationSet {
	if s == nil {
		return nil
	}
	for _, set := range s.OperationSets {
		if set.IsWebhookEndpointOperations() {
			return set
		}
	}
	return nil
}

// WebhookEndpointManaged reports whether a holder of the manage permission
// may run op on an endpoint of someone else's. The rest are the owner's
// alone: they use the endpoint, where a manager only stops it.
func WebhookEndpointManaged(op string) bool {
	switch op {
	case WebhookEndpointOpList, WebhookEndpointOpGet, WebhookEndpointOpDelete, WebhookEndpointOpDisable, WebhookEndpointOpListDeliveries, WebhookEndpointOpGetDelivery:
		return true
	}
	return false
}

// KeepsWebhookEndpoints reports whether the class is the webhook
// subscriptions of a database that takes endpoints over REST:
// @mcpEvents("subscriptions", { endpoints: true }).
func (td *TypeDef) KeepsWebhookEndpoints() bool {
	return td != nil && td.MCPEvents != nil && td.MCPEvents.Part == MCPEventsPartSubscriptions && td.MCPEvents.Endpoints
}
