package sdk

import (
	"context"
	"net/http"

	"example.com/schemas/sdk/go/fixture-webhook-endpoints-api/runtime"
)

type TokenProvider func(ctx context.Context) (string, error)

// RequestSigner signs an outgoing HTTP request and returns headers (such as
// Authorization: KeySig and optional X-Identity-Voucher) to attach (#929).
type RequestSigner func(ctx context.Context, method, rawURL string, body []byte) (http.Header, error)

type TokenStorage interface {
	GetToken(ctx context.Context) string
	SetToken(ctx context.Context, token string)
	ClearToken(ctx context.Context)
}

type RequestInterceptor func(ctx context.Context, req *http.Request) error

type ResponseInterceptor func(ctx context.Context, response *http.Response, body []byte) ([]byte, error)

type SDKConfig struct {
	BaseURL string
	// Timeout is how long an attempt of a call may take, in milliseconds:
	// until the last byte of its answer, or, for a stream or an export, until
	// the response headers. Zero is 30 seconds, and five seconds more than the
	// operation's @timeout when that is longer.
	Timeout           int
	MaxResponseSize   int64
	Auth              *AuthConfig
	ServiceCredential *ServiceCredentialConfig
	// Client is the client this SDK runs in (D143): every call then sends
	// `X-Client-Version: <name>/<version>`, and an API that lists the
	// client answers a version under its minimum with a
	// *ClientTooOldError. Nil sends no such header.
	Client              *ClientIdentity
	Encryption          *EncryptionConfig
	RequestInterceptor  RequestInterceptor
	ResponseInterceptor ResponseInterceptor
	// Transport sends each request in place of the package's shared
	// transport (SharedTransport), which keeps an idle connection for less
	// than the idle timeout the server states. A Transport set here is the
	// caller's own: the SDK never changes its idle timeout.
	Transport           http.RoundTripper
	MaxRateLimitRetries *int
}

// ClientIdentity is the application an SDK runs in, as it names itself to
// the API (D143): a command-line client, a desktop app. Name is letters,
// digits, `.`, `_` and `-`, starting with a letter or a digit, 64
// characters at most. Version is the application's own version, a
// semantic version such as 0.5.0 for the API to compare it; any other
// version is sent and never refused.
type ClientIdentity struct {
	Name    string
	Version string
}

// AuthConfig configures authentication for the SDK client.
//
// Token resolution precedence (first non-empty wins):
//  1. Token — the static token, from construction, SetToken or a refresh
//  2. GetToken — dynamic token provider called on every request
//  3. Storage — token retrieved from a TokenStorage implementation
//
// A server that forwards its end user on each call sets GetToken to read
// the token of the request on the call's context (serviceauth.ForwardedToken
// in the Go HTTP runtime) and sets no Token or RefreshToken (D37).
//
// Only one of GetToken or TokenProvider should be set. If both are provided,
// NewHTTPClient returns an error. TokenProvider is deprecated; use GetToken instead.
type AuthConfig struct {
	Token string

	// Deprecated: Use GetToken instead. Setting both GetToken and TokenProvider
	// will cause NewHTTPClient to return a configuration error.
	TokenProvider TokenProvider

	// GetToken is called on every request, with the request's context, to
	// dynamically resolve an auth token when no static Token is set. It takes
	// precedence over Storage.
	GetToken TokenProvider

	// RefreshToken is called when a request receives a 401 Unauthorized response.
	// The returned token replaces the current token for subsequent requests.
	RefreshToken TokenProvider

	Storage    TokenStorage
	HeaderName string

	// SignRequest is an optional provider-neutral request signer called on every
	// outgoing request with its method, full URL, and raw body bytes (#929).
	SignRequest RequestSigner
}

// ServiceCredentialConfig configures the calling service's own credential,
// beside the end user's (D37). The client sends "Bearer <token>" in each
// header on every request. A 401 whose problem code is service_unauthorized
// asks Token for a fresh token once and retries, without the end-user
// refresh; any other 401 never asks Token.
type ServiceCredentialConfig struct {
	// Token returns the credential; fresh asks for a new token rather than a
	// cached one. A serviceauth.TokenSource of the Go HTTP runtime is one.
	Token func(ctx context.Context, fresh bool) (string, error)

	// Headers carry the token; empty means Service-Authorization alone.
	Headers []string
}

type PublicEncryptionKey = runtime.PublicEncryptionKey

type EncryptionConfig struct {
	PublicEncryptionKey *PublicEncryptionKey
}

type EncryptedRequestOptions = runtime.EncryptedRequestOptions

type EncryptedPayloadEnvelope = runtime.EncryptedPayloadEnvelope

type UploadFile = runtime.UploadFile

type MultipartBody = runtime.MultipartBody
