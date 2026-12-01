package sdk

import (
	"example.com/schemas/sdk/go/fixture-user-routes-api/namespaces"
	"fmt"
)

// FixtureUserRoutesApiSDK is the root client for fixture-user-routes-api endpoints.
type FixtureUserRoutesApiSDK struct {
	client *HTTPClient
	// AccountNamespace exposes account namespace operations.
	//
	// Endpoints:
	// - Capabilities: For each operation of the API an end user may call, keyed by its OpenAPI operation id, whether its route admits the caller. Requires authentication.
	// - ChangePassword: Changes the caller's password, given their current one, and ends their other sessions. It answers true. Requires authentication.
	// - CreateApiKey: Makes an API key of the caller's: a named token a program calls as them with, sent as Authorization: Bearer. It answers the key and its token, this once. The caller is signed in with a session; a key makes no key. Requires authentication.
	// - ListApiKeys: Lists the caller's API keys that are not revoked, newest first, each without its token. Requires authentication.
	// - ListSessions: Lists the caller's active sessions, newest first, never a token or hash. Requires authentication.
	// - Login: Signs a user in with their login and password and starts a session. A bearer session answers its token; a cookie session sets the session cookie and answers none.
	// - Logout: Ends the caller's session and clears the session cookie. It answers true. Requires authentication.
	// - Me: The caller's user, the roles they hold and the permissions those roles grant. Requires authentication.
	// - Register: Creates a user with the login, name and password given, who waits for an administrator's approval: it answers 202 with pending true and starts no session. The first administrator, when the set names one, is signed in as login does.
	// - RevokeApiKey: Revokes an API key of the caller's, which authenticates no request after. It answers true. Requires authentication.
	// - RevokeSession: Revokes a session of the caller's, which authenticates no request after. It answers true. Requires authentication.
	// - RotateApiKey: Replaces a live API key's token in place and answers the new token, this once. The caller is signed in with a session; a key rotates no key. Requires authentication.
	AccountNamespace *namespaces.AccountNamespace
	// AccountAdminNamespace exposes account-admin namespace operations.
	//
	// Endpoints:
	// - ApproveUser: Approves a user who registered to wait for approval, who can then sign in with the roles register granted them. The caller's own permissions must cover those roles'. Requires authentication.
	// - CreateRole: Creates a role. The caller's own permissions must cover each permission it grants. Requires authentication.
	// - CreateUser: Creates a user with the login, name and password given. Requires authentication.
	// - DeleteRole: Deletes a role and every grant of it. It answers true. Requires authentication.
	// - DisableUser: Disables a user, who can no longer sign in, and ends their sessions. Requires authentication.
	// - EnableUser: Enables a disabled user. Requires authentication.
	// - GetUser: One user and the roles they hold. Requires authentication.
	// - GrantRole: Grants a user a role. The caller's own permissions must cover the role's. Requires authentication.
	// - ListRoles: Lists the roles and the permissions each grants. Requires authentication.
	// - ListUserApiKeys: Lists a user's API keys that are not revoked, newest first, each without its token. Requires authentication.
	// - ListUsers: Lists the users and the roles each holds. Requires authentication.
	// - RevokeRole: Revokes a role from a user. Requires authentication.
	// - RevokeUserApiKey: Revokes an API key of a user's, which authenticates no request after. It answers true. Requires authentication.
	// - SetUserPassword: Sets a user's password and ends their sessions. It answers true. Requires authentication.
	// - UpdateRole: Renames a role or replaces its permissions. The caller's own permissions must cover each permission given. Requires authentication.
	AccountAdminNamespace *namespaces.AccountAdminNamespace
	// GreetingNamespace exposes greeting namespace operations.
	//
	// Endpoints:
	// - Greet: Greet endpoint. Requires authentication.
	GreetingNamespace *namespaces.GreetingNamespace
}

// New creates a new FixtureUserRoutesApiSDK.
func New(config SDKConfig) (*FixtureUserRoutesApiSDK, error) {
	if config.BaseURL == "" {
		return nil, fmt.Errorf("base URL is required")
	}

	client, err := NewHTTPClient(config)
	if err != nil {
		return nil, fmt.Errorf("create HTTP client: %w", err)
	}
	sdk := &FixtureUserRoutesApiSDK{
		client:                client,
		AccountNamespace:      namespaces.NewAccountNamespace(client),
		AccountAdminNamespace: namespaces.NewAccountAdminNamespace(client),
		GreetingNamespace:     namespaces.NewGreetingNamespace(client),
	}
	return sdk, nil
}

// SetToken sets the static auth token used by the SDK client.
func (s *FixtureUserRoutesApiSDK) SetToken(token string) {
	s.client.SetToken(token)
}

// ClearToken removes the static auth token used by the SDK client.
func (s *FixtureUserRoutesApiSDK) ClearToken() {
	s.client.ClearToken()
}

// SetPublicEncryptionKey sets the default key for encrypted requests.
func (s *FixtureUserRoutesApiSDK) SetPublicEncryptionKey(key *PublicEncryptionKey) {
	s.client.SetPublicEncryptionKey(key)
}
