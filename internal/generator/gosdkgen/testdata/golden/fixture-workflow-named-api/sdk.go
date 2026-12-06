package sdk

import (
	"example.com/schemas/sdk/go/fixture-workflow-named-api/namespaces"
	"fmt"
)

// FixtureWorkflowNamedApiSDK is the root client for fixture-workflow-named-api endpoints.
type FixtureWorkflowNamedApiSDK struct {
	client *HTTPClient
	// IssueNamespace exposes issue namespace operations.
	//
	// Endpoints:
	// - Status.Transition: Moves the instance to another state along a transition the config lists. A transition that names a permission needs a caller who holds it. Requires authentication.
	IssueNamespace *namespaces.IssueNamespace
	// IssuesNamespace exposes issues namespace operations.
	//
	// Endpoints:
	// - CreateIssue: A new issue of the team the path names. A body that names a state reaches the behaviors' core as it is: the issue starts in a named state of the initial state's category, and any other is refused (#817). Requires authentication.
	// - GetIssue: One issue. Requires authentication.
	IssuesNamespace *namespaces.IssuesNamespace
	// TeamsNamespace exposes teams namespace operations.
	//
	// Endpoints:
	// - CreateTeam: A new team. Requires authentication.
	// - CreateTeamState: A new named state of the team the path names. Requires authentication.
	TeamsNamespace *namespaces.TeamsNamespace
}

// New creates a new FixtureWorkflowNamedApiSDK.
func New(config SDKConfig) (*FixtureWorkflowNamedApiSDK, error) {
	if config.BaseURL == "" {
		return nil, fmt.Errorf("base URL is required")
	}

	client, err := NewHTTPClient(config)
	if err != nil {
		return nil, fmt.Errorf("create HTTP client: %w", err)
	}
	sdk := &FixtureWorkflowNamedApiSDK{
		client:          client,
		IssueNamespace:  namespaces.NewIssueNamespace(client),
		IssuesNamespace: namespaces.NewIssuesNamespace(client),
		TeamsNamespace:  namespaces.NewTeamsNamespace(client),
	}
	return sdk, nil
}

// SetToken sets the static auth token used by the SDK client.
func (s *FixtureWorkflowNamedApiSDK) SetToken(token string) {
	s.client.SetToken(token)
}

// ClearToken removes the static auth token used by the SDK client.
func (s *FixtureWorkflowNamedApiSDK) ClearToken() {
	s.client.ClearToken()
}

// SetPublicEncryptionKey sets the default key for encrypted requests.
func (s *FixtureWorkflowNamedApiSDK) SetPublicEncryptionKey(key *PublicEncryptionKey) {
	s.client.SetPublicEncryptionKey(key)
}
