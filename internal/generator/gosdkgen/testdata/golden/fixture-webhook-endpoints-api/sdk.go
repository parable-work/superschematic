package sdk

import (
	"example.com/schemas/sdk/go/fixture-webhook-endpoints-api/namespaces"
	"fmt"
)

// FixtureWebhookEndpointsApiSDK is the root client for fixture-webhook-endpoints-api endpoints.
type FixtureWebhookEndpointsApiSDK struct {
	client *HTTPClient
	// TicketsNamespace exposes tickets namespace operations.
	//
	// Endpoints:
	// - CreateTicket: Opens a ticket. Requires authentication.
	// - UpdateTicket: Changes a ticket. Requires authentication.
	TicketsNamespace *namespaces.TicketsNamespace
	// WebhooksNamespace exposes webhooks namespace operations.
	//
	// Endpoints:
	// - CreateWebhookEndpoint: Registers a URL that receives a signed POST each time an event happens. The endpoint is the caller's, and receives what the caller may read, until it is disabled or deleted. The answer holds the signing secret, which nothing can read again. Requires authentication.
	// - DeleteWebhookEndpoint: Deletes a webhook endpoint. What was still to be sent to it is not sent. Requires authentication.
	// - DisableWebhookEndpoint: Stops sending to a webhook endpoint, and keeps it, until its owner enables it again. Requires authentication.
	// - EnableWebhookEndpoint: Enables the caller's endpoint again. It receives what happens from now on, and nothing of what happened while it was disabled. Requires authentication.
	// - GetWebhookDelivery: Reads one delivery of a webhook endpoint, with the body it sends when the endpoint is the caller's. Requires authentication.
	// - GetWebhookEndpoint: Reads one webhook endpoint, with no secret: the caller's own, or anyone's for a caller who may manage them, who sees the origin of its URL alone. Requires authentication.
	// - ListWebhookDeliveries: Lists what was sent to a webhook endpoint, and what is still to be, newest first, a page at a time. state keeps those in one state. Requires authentication.
	// - ListWebhookEndpoints: Lists the caller's webhook endpoints, newest first, a page at a time. all lists everyone's, for a caller who may manage them. Requires authentication.
	// - ListWebhookEvents: Lists the events a webhook endpoint may receive, of those the caller may see: each one's name, the filter it takes and the shape of what it sends. Requires authentication.
	// - RedeliverWebhookDelivery: Sends a delivery of the caller's endpoint again, with the body and the webhook-id it had: a dead one is tried again at once, and a delivered one is sent once more as a new delivery. Requires authentication.
	// - RotateWebhookEndpointSecret: Gives the caller's endpoint a new signing secret, answered once. The old one signs each delivery beside it for overlapSeconds, so a receiver can change over without missing one. Requires authentication.
	// - TestWebhookEndpoint: Sends one delivery of the event webhook.test, with no data, to the caller's endpoint, signed as any other. Requires authentication.
	// - UpdateWebhookEndpoint: Changes the URL, the filter or the description of the caller's endpoint. A null filter or description clears it, and one left out stays. The event does not change: register another endpoint for another event. Requires authentication.
	WebhooksNamespace *namespaces.WebhooksNamespace
}

// New creates a new FixtureWebhookEndpointsApiSDK.
func New(config SDKConfig) (*FixtureWebhookEndpointsApiSDK, error) {
	if config.BaseURL == "" {
		return nil, fmt.Errorf("base URL is required")
	}

	client, err := NewHTTPClient(config)
	if err != nil {
		return nil, fmt.Errorf("create HTTP client: %w", err)
	}
	sdk := &FixtureWebhookEndpointsApiSDK{
		client:            client,
		TicketsNamespace:  namespaces.NewTicketsNamespace(client),
		WebhooksNamespace: namespaces.NewWebhooksNamespace(client),
	}
	return sdk, nil
}

// SetToken sets the static auth token used by the SDK client.
func (s *FixtureWebhookEndpointsApiSDK) SetToken(token string) {
	s.client.SetToken(token)
}

// ClearToken removes the static auth token used by the SDK client.
func (s *FixtureWebhookEndpointsApiSDK) ClearToken() {
	s.client.ClearToken()
}

// SetPublicEncryptionKey sets the default key for encrypted requests.
func (s *FixtureWebhookEndpointsApiSDK) SetPublicEncryptionKey(key *PublicEncryptionKey) {
	s.client.SetPublicEncryptionKey(key)
}
