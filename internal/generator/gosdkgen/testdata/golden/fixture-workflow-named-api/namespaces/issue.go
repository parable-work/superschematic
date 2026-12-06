package namespaces

import (
	"context"
	"fmt"

	types "example.com/schemas/types/go/fixture-workflow-named-api"
)

// IssueNamespace contains API methods for the issue namespace.
type IssueNamespace struct {
	client jsonClient
	// Status holds the operations of Issue's status, a Workflow (D103).
	Status *IssueStatusOperations
}

// NewIssueNamespace creates a IssueNamespace.
func NewIssueNamespace(
	client jsonClient,
) *IssueNamespace {
	return &IssueNamespace{
		client: client,
		Status: &IssueStatusOperations{client: client},
	}
}

// IssueStatusOperations holds the operations of Issue's status, a Workflow (D103).
//
// Endpoints:
// - Transition: Moves the instance to another state along a transition the config lists. A transition that names a permission needs a caller who holds it. Requires authentication.
type IssueStatusOperations struct {
	client jsonClient
}

// Transition Moves the instance to another state along a transition the config lists. A transition that names a permission needs a caller who holds it.
// Requires authentication.
func (n *IssueStatusOperations) Transition(
	ctx context.Context,
	Id string,
	input types.IssueStatusTransitionInput,
) (types.IssueStatusTransitionResult, error) {
	path := fmt.Sprintf("/api/issue/%v/status/transition", pathSegment(Id))
	validationErrors := types.NewValidationErrors()
	appendInputValidationErrors(validationErrors, any(&input))
	if validationErrors.HasErrors() {
		var zero types.IssueStatusTransitionResult
		return zero, NewValidationError(validationErrors)
	}

	var requestBody any
	requestBody = input
	var out types.IssueStatusTransitionResult
	if err := n.client.DoJSON(
		ctx,
		"POST",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.IssueStatusTransitionResult
		return zero, err
	}
	return out, nil
}
