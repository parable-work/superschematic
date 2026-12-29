package namespaces

import (
	"context"
	"fmt"

	types "example.com/schemas/types/go/fixture-webhook-endpoints-api"
)

// TicketsNamespace contains API methods for the tickets namespace.
//
// Endpoints:
// - CreateTicket: Opens a ticket. Requires authentication.
// - UpdateTicket: Changes a ticket. Requires authentication.
type TicketsNamespace struct {
	client jsonClient
}

// NewTicketsNamespace creates a TicketsNamespace.
func NewTicketsNamespace(
	client jsonClient,
) *TicketsNamespace {
	return &TicketsNamespace{
		client: client,
	}
}

// CreateTicket Opens a ticket.
// Requires authentication.
func (n *TicketsNamespace) CreateTicket(
	ctx context.Context,
	input types.CreateTicketInput,
) (types.TicketView, error) {
	path := "/api/tickets"
	validationErrors := types.NewValidationErrors()
	appendInputValidationErrors(validationErrors, any(&input))
	if validationErrors.HasErrors() {
		var zero types.TicketView
		return zero, NewValidationError(validationErrors)
	}

	var requestBody any
	requestBody = input
	var out types.TicketView
	if err := n.client.DoJSON(
		ctx,
		"POST",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.TicketView
		return zero, err
	}
	return out, nil
}

// UpdateTicket Changes a ticket.
// Requires authentication.
func (n *TicketsNamespace) UpdateTicket(
	ctx context.Context,
	Id string,
	input types.UpdateTicketInput,
) (types.TicketView, error) {
	path := fmt.Sprintf("/api/tickets/%v", pathSegment(Id))
	validationErrors := types.NewValidationErrors()
	appendInputValidationErrors(validationErrors, any(&input))
	if validationErrors.HasErrors() {
		var zero types.TicketView
		return zero, NewValidationError(validationErrors)
	}

	var requestBody any
	requestBody = input
	var out types.TicketView
	if err := n.client.DoJSON(
		ctx,
		"PATCH",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.TicketView
		return zero, err
	}
	return out, nil
}
