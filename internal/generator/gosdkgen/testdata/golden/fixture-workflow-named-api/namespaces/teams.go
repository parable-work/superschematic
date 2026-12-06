package namespaces

import (
	"context"
	"fmt"

	types "example.com/schemas/types/go/fixture-workflow-named-api"
)

// TeamsNamespace contains API methods for the teams namespace.
//
// Endpoints:
// - CreateTeam: A new team. Requires authentication.
// - CreateTeamState: A new named state of the team the path names. Requires authentication.
type TeamsNamespace struct {
	client jsonClient
}

// NewTeamsNamespace creates a TeamsNamespace.
func NewTeamsNamespace(
	client jsonClient,
) *TeamsNamespace {
	return &TeamsNamespace{
		client: client,
	}
}

// CreateTeam A new team.
// Requires authentication.
func (n *TeamsNamespace) CreateTeam(
	ctx context.Context,
	input types.CreateTeamInput,
) (types.TeamView, error) {
	path := "/api/teams"
	validationErrors := types.NewValidationErrors()
	appendInputValidationErrors(validationErrors, any(&input))
	if validationErrors.HasErrors() {
		var zero types.TeamView
		return zero, NewValidationError(validationErrors)
	}

	var requestBody any
	requestBody = input
	var out types.TeamView
	if err := n.client.DoJSON(
		ctx,
		"POST",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.TeamView
		return zero, err
	}
	return out, nil
}

// CreateTeamState A new named state of the team the path names.
// Requires authentication.
func (n *TeamsNamespace) CreateTeamState(
	ctx context.Context,
	TeamId string,
	input types.CreateTeamStateInput,
) (types.TeamStateView, error) {
	path := fmt.Sprintf("/api/teams/%v/states", pathSegment(TeamId))
	validationErrors := types.NewValidationErrors()
	appendInputValidationErrors(validationErrors, any(&input))
	if validationErrors.HasErrors() {
		var zero types.TeamStateView
		return zero, NewValidationError(validationErrors)
	}

	var requestBody any
	requestBody = input
	var out types.TeamStateView
	if err := n.client.DoJSON(
		ctx,
		"POST",
		path,
		nil,
		requestBody,
		&out,
	); err != nil {
		var zero types.TeamStateView
		return zero, err
	}
	return out, nil
}
