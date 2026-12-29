package namespaces

import (
	"context"
	"fmt"
	"iter"
	"net/url"

	"example.com/schemas/sdk/go/fixture-webhook-endpoints-api/runtime"
	types "example.com/schemas/types/go/fixture-webhook-endpoints-api"
)

// WebhooksNamespace contains API methods for the webhooks namespace.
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
type WebhooksNamespace struct {
	client jsonClient
}

// NewWebhooksNamespace creates a WebhooksNamespace.
func NewWebhooksNamespace(
	client jsonClient,
) *WebhooksNamespace {
	return &WebhooksNamespace{
		client: client,
	}
}

// CreateWebhookEndpoint Registers a URL that receives a signed POST each time an event happens. The endpoint is the caller's, and receives what the caller may read, until it is disabled or deleted. The answer holds the signing secret, which nothing can read again.
// Requires authentication.
func (n *WebhooksNamespace) CreateWebhookEndpoint(
	ctx context.Context,
	input types.CreateWebhookEndpointInput,
) (types.WebhookEndpointSecret, error) {
	path := "/api/webhook-endpoints"
	validationErrors := types.NewValidationErrors()
	appendInputValidationErrors(validationErrors, any(&input))
	if validationErrors.HasErrors() {
		var zero types.WebhookEndpointSecret
		return zero, NewValidationError(validationErrors)
	}

	var requestBody any
	requestBody = input
	var out types.WebhookEndpointSecret
	if err := n.client.DoJSON(
		ctx,
		"POST",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.WebhookEndpointSecret
		return zero, err
	}
	return out, nil
}

// DeleteWebhookEndpoint Deletes a webhook endpoint. What was still to be sent to it is not sent.
// Requires authentication.
func (n *WebhooksNamespace) DeleteWebhookEndpoint(
	ctx context.Context,
	EndpointId string,
) (bool, error) {
	path := fmt.Sprintf("/api/webhook-endpoints/%v", pathSegment(EndpointId))

	var requestBody any
	var out bool
	if err := n.client.DoJSON(
		ctx,
		"DELETE",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero bool
		return zero, err
	}
	return out, nil
}

// DisableWebhookEndpoint Stops sending to a webhook endpoint, and keeps it, until its owner enables it again.
// Requires authentication.
func (n *WebhooksNamespace) DisableWebhookEndpoint(
	ctx context.Context,
	EndpointId string,
) (types.WebhookEndpoint, error) {
	path := fmt.Sprintf("/api/webhook-endpoints/%v/disable", pathSegment(EndpointId))

	var requestBody any
	var out types.WebhookEndpoint
	if err := n.client.DoJSON(
		ctx,
		"POST",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.WebhookEndpoint
		return zero, err
	}
	return out, nil
}

// EnableWebhookEndpoint Enables the caller's endpoint again. It receives what happens from now on, and nothing of what happened while it was disabled.
// Requires authentication.
func (n *WebhooksNamespace) EnableWebhookEndpoint(
	ctx context.Context,
	EndpointId string,
) (types.WebhookEndpoint, error) {
	path := fmt.Sprintf("/api/webhook-endpoints/%v/enable", pathSegment(EndpointId))

	var requestBody any
	var out types.WebhookEndpoint
	if err := n.client.DoJSON(
		ctx,
		"POST",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.WebhookEndpoint
		return zero, err
	}
	return out, nil
}

// GetWebhookDelivery Reads one delivery of a webhook endpoint, with the body it sends when the endpoint is the caller's.
// Requires authentication.
func (n *WebhooksNamespace) GetWebhookDelivery(
	ctx context.Context,
	EndpointId string,
	DeliveryId string,
) (types.WebhookDelivery, error) {
	path := fmt.Sprintf("/api/webhook-endpoints/%v/deliveries/%v", pathSegment(EndpointId), pathSegment(DeliveryId))

	var requestBody any
	var out types.WebhookDelivery
	if err := n.client.DoJSON(
		ctx,
		"GET",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.WebhookDelivery
		return zero, err
	}
	return out, nil
}

// GetWebhookEndpoint Reads one webhook endpoint, with no secret: the caller's own, or anyone's for a caller who may manage them, who sees the origin of its URL alone.
// Requires authentication.
func (n *WebhooksNamespace) GetWebhookEndpoint(
	ctx context.Context,
	EndpointId string,
) (types.WebhookEndpoint, error) {
	path := fmt.Sprintf("/api/webhook-endpoints/%v", pathSegment(EndpointId))

	var requestBody any
	var out types.WebhookEndpoint
	if err := n.client.DoJSON(
		ctx,
		"GET",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.WebhookEndpoint
		return zero, err
	}
	return out, nil
}

type WebhooksListWebhookDeliveriesQueryParams struct {
	State *string `json:"state,omitempty"`
}

// ListWebhookDeliveries Lists what was sent to a webhook endpoint, and what is still to be, newest first, a page at a time. state keeps those in one state.
// Requires authentication.
//
// It returns one page of the list (D60): page.Cursor is the Next of the
// page before, "" for the first page, and page.Limit the most items the
// page holds, 1 to 200, or 0 for 50. ListWebhookDeliveriesAll yields every item.
func (n *WebhooksNamespace) ListWebhookDeliveries(
	ctx context.Context,
	EndpointId string,
	query *WebhooksListWebhookDeliveriesQueryParams,
	page runtime.PageRequest,
) (runtime.Page[types.WebhookDelivery], error) {
	path := fmt.Sprintf("/api/webhook-endpoints/%v/deliveries", pathSegment(EndpointId))
	if pageErrors := pageLimitErrors(page.Limit, 200); pageErrors.HasErrors() {
		var zero runtime.Page[types.WebhookDelivery]
		return zero, NewValidationError(pageErrors)
	}
	queryValues := url.Values{}
	if query != nil {
		if query.State != nil {
			runtime.AddQueryParam(queryValues, "state", *query.State)
		}
	}
	runtime.AddPageRequest(queryValues, page)

	var requestBody any
	var out runtime.Page[types.WebhookDelivery]
	if err := n.client.DoJSON(
		ctx,
		"GET",
		path,
		queryValues,
		requestBody,
		&out,
	); err != nil {
		var zero runtime.Page[types.WebhookDelivery]
		return zero, err
	}
	return out, nil
}

// ListWebhookDeliveriesAll yields the items of every page of ListWebhookDeliveries in turn (D60),
// asking for each page with the Next of the page before, from page.Cursor
// ("" for the first page) with page.Limit items a page. It asks for a page
// only when the loop has taken every item of the one before, and stops
// after the page whose Next is nil. An error ends the iteration: the one a
// page failed with, or one for a page whose Next is the cursor it was
// asked with.
func (n *WebhooksNamespace) ListWebhookDeliveriesAll(
	ctx context.Context,
	EndpointId string,
	query *WebhooksListWebhookDeliveriesQueryParams,
	page runtime.PageRequest,
) iter.Seq2[types.WebhookDelivery, error] {
	return runtime.AllItems("Webhooks.listWebhookDeliveries", page, func(page runtime.PageRequest) (runtime.Page[types.WebhookDelivery], error) {
		return n.ListWebhookDeliveries(ctx, EndpointId, query, page)
	})
}

type WebhooksListWebhookEndpointsQueryParams struct {
	All *bool `json:"all,omitempty"`
}

// ListWebhookEndpoints Lists the caller's webhook endpoints, newest first, a page at a time. all lists everyone's, for a caller who may manage them.
// Requires authentication.
//
// It returns one page of the list (D60): page.Cursor is the Next of the
// page before, "" for the first page, and page.Limit the most items the
// page holds, 1 to 200, or 0 for 50. ListWebhookEndpointsAll yields every item.
func (n *WebhooksNamespace) ListWebhookEndpoints(
	ctx context.Context,
	query *WebhooksListWebhookEndpointsQueryParams,
	page runtime.PageRequest,
) (runtime.Page[types.WebhookEndpoint], error) {
	path := "/api/webhook-endpoints"
	if pageErrors := pageLimitErrors(page.Limit, 200); pageErrors.HasErrors() {
		var zero runtime.Page[types.WebhookEndpoint]
		return zero, NewValidationError(pageErrors)
	}
	queryValues := url.Values{}
	if query != nil {
		if query.All != nil {
			runtime.AddQueryParam(queryValues, "all", *query.All)
		}
	}
	runtime.AddPageRequest(queryValues, page)

	var requestBody any
	var out runtime.Page[types.WebhookEndpoint]
	if err := n.client.DoJSON(
		ctx,
		"GET",
		path,
		queryValues,
		requestBody,
		&out,
	); err != nil {
		var zero runtime.Page[types.WebhookEndpoint]
		return zero, err
	}
	return out, nil
}

// ListWebhookEndpointsAll yields the items of every page of ListWebhookEndpoints in turn (D60),
// asking for each page with the Next of the page before, from page.Cursor
// ("" for the first page) with page.Limit items a page. It asks for a page
// only when the loop has taken every item of the one before, and stops
// after the page whose Next is nil. An error ends the iteration: the one a
// page failed with, or one for a page whose Next is the cursor it was
// asked with.
func (n *WebhooksNamespace) ListWebhookEndpointsAll(
	ctx context.Context,
	query *WebhooksListWebhookEndpointsQueryParams,
	page runtime.PageRequest,
) iter.Seq2[types.WebhookEndpoint, error] {
	return runtime.AllItems("Webhooks.listWebhookEndpoints", page, func(page runtime.PageRequest) (runtime.Page[types.WebhookEndpoint], error) {
		return n.ListWebhookEndpoints(ctx, query, page)
	})
}

// ListWebhookEvents Lists the events a webhook endpoint may receive, of those the caller may see: each one's name, the filter it takes and the shape of what it sends.
// Requires authentication.
func (n *WebhooksNamespace) ListWebhookEvents(
	ctx context.Context,
) ([]types.WebhookEvent, error) {
	path := "/api/webhook-events"

	var requestBody any
	var out []types.WebhookEvent
	if err := n.client.DoJSON(
		ctx,
		"GET",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero []types.WebhookEvent
		return zero, err
	}
	return out, nil
}

// RedeliverWebhookDelivery Sends a delivery of the caller's endpoint again, with the body and the webhook-id it had: a dead one is tried again at once, and a delivered one is sent once more as a new delivery.
// Requires authentication.
func (n *WebhooksNamespace) RedeliverWebhookDelivery(
	ctx context.Context,
	EndpointId string,
	DeliveryId string,
) (types.WebhookDelivery, error) {
	path := fmt.Sprintf("/api/webhook-endpoints/%v/deliveries/%v/redeliver", pathSegment(EndpointId), pathSegment(DeliveryId))

	var requestBody any
	var out types.WebhookDelivery
	if err := n.client.DoJSON(
		ctx,
		"POST",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.WebhookDelivery
		return zero, err
	}
	return out, nil
}

// RotateWebhookEndpointSecret Gives the caller's endpoint a new signing secret, answered once. The old one signs each delivery beside it for overlapSeconds, so a receiver can change over without missing one.
// Requires authentication.
func (n *WebhooksNamespace) RotateWebhookEndpointSecret(
	ctx context.Context,
	EndpointId string,
	input types.RotateWebhookEndpointSecretInput,
) (types.WebhookEndpointSecret, error) {
	path := fmt.Sprintf("/api/webhook-endpoints/%v/rotate-secret", pathSegment(EndpointId))
	validationErrors := types.NewValidationErrors()
	appendInputValidationErrors(validationErrors, any(&input))
	if validationErrors.HasErrors() {
		var zero types.WebhookEndpointSecret
		return zero, NewValidationError(validationErrors)
	}

	var requestBody any
	requestBody = input
	var out types.WebhookEndpointSecret
	if err := n.client.DoJSON(
		ctx,
		"POST",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.WebhookEndpointSecret
		return zero, err
	}
	return out, nil
}

// TestWebhookEndpoint Sends one delivery of the event webhook.test, with no data, to the caller's endpoint, signed as any other.
// Requires authentication.
func (n *WebhooksNamespace) TestWebhookEndpoint(
	ctx context.Context,
	EndpointId string,
) (types.WebhookDelivery, error) {
	path := fmt.Sprintf("/api/webhook-endpoints/%v/test", pathSegment(EndpointId))

	var requestBody any
	var out types.WebhookDelivery
	if err := n.client.DoJSON(
		ctx,
		"POST",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.WebhookDelivery
		return zero, err
	}
	return out, nil
}

// UpdateWebhookEndpoint Changes the URL, the filter or the description of the caller's endpoint. A null filter or description clears it, and one left out stays. The event does not change: register another endpoint for another event.
// Requires authentication.
func (n *WebhooksNamespace) UpdateWebhookEndpoint(
	ctx context.Context,
	EndpointId string,
	input types.UpdateWebhookEndpointInput,
) (types.WebhookEndpoint, error) {
	path := fmt.Sprintf("/api/webhook-endpoints/%v", pathSegment(EndpointId))
	validationErrors := types.NewValidationErrors()
	appendInputValidationErrors(validationErrors, any(&input))
	if validationErrors.HasErrors() {
		var zero types.WebhookEndpoint
		return zero, NewValidationError(validationErrors)
	}

	var requestBody any
	requestBody = input
	var out types.WebhookEndpoint
	if err := n.client.DoJSON(
		ctx,
		"PATCH",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.WebhookEndpoint
		return zero, err
	}
	return out, nil
}
