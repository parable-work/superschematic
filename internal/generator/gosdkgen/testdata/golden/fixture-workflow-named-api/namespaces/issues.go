package namespaces

import (
	"context"
	"fmt"

	types "example.com/schemas/types/go/fixture-workflow-named-api"
)

// IssuesNamespace contains API methods for the issues namespace.
//
// Endpoints:
// - CreateIssue: A new issue of the team the path names. A body that names a state reaches the behaviors' core as it is: the issue starts in a named state of the initial state's category, and any other is refused (#817). Requires authentication.
// - GetIssue: One issue. Requires authentication.
type IssuesNamespace struct {
	client jsonClient
}

// NewIssuesNamespace creates a IssuesNamespace.
func NewIssuesNamespace(
	client jsonClient,
) *IssuesNamespace {
	return &IssuesNamespace{
		client: client,
	}
}

// CreateIssue A new issue of the team the path names. A body that names a state reaches the behaviors' core as it is: the issue starts in a named state of the initial state's category, and any other is refused (#817).
// Requires authentication.
func (n *IssuesNamespace) CreateIssue(
	ctx context.Context,
	TeamId string,
	input types.CreateIssueInput,
) (types.IssueView, error) {
	path := fmt.Sprintf("/api/teams/%v/issues", pathSegment(TeamId))
	validationErrors := types.NewValidationErrors()
	appendInputValidationErrors(validationErrors, any(&input))
	if validationErrors.HasErrors() {
		var zero types.IssueView
		return zero, NewValidationError(validationErrors)
	}

	var requestBody any
	requestBody = input
	var out types.IssueView
	if err := n.client.DoJSON(
		ctx,
		"POST",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.IssueView
		return zero, err
	}
	return out, nil
}

// GetIssue One issue.
// Requires authentication.
func (n *IssuesNamespace) GetIssue(
	ctx context.Context,
	Id string,
) (types.IssueView, error) {
	path := fmt.Sprintf("/api/issues/%v", pathSegment(Id))

	var requestBody any
	var out types.IssueView
	if err := n.client.DoJSON(
		ctx,
		"GET",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.IssueView
		return zero, err
	}
	return out, nil
}
