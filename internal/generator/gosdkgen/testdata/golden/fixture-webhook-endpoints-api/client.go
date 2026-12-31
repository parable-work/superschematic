package sdk

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"example.com/schemas/sdk/go/fixture-webhook-endpoints-api/runtime"
	types "example.com/schemas/types/go/fixture-webhook-endpoints-api"
)

type HTTPClient struct {
	// httpClient has no timeout. sendCall and sendStream give each attempt
	// its own.
	httpClient *http.Client
	config     SDKConfig
	baseURL    string
	// clientVersion is the X-Client-Version every call sends (D143), empty
	// without config.Client.
	clientVersion string

	tokenMu sync.RWMutex
	token   string

	refreshMu    sync.Mutex
	refreshState *tokenRefreshState
}

type tokenRefreshState struct {
	done  chan struct{}
	token string
	err   error
}

const maxRateLimitSleepSeconds = 300

// defaultTimeout is how long an attempt of a call may take when neither
// SDKConfig.Timeout nor the operation says it.
const defaultTimeout = 30 * time.Second

var (
	// ErrEnvelopeContract matches any strict success-envelope contract failure.
	ErrEnvelopeContract = errors.New("SDK contract error: invalid RFC 9457 envelope in success response")
	// ErrEnvelopeContractObject indicates the response body is not a JSON object envelope.
	ErrEnvelopeContractObject = errors.New("SDK contract error: expected RFC 9457 envelope object with data/meta.requestId in success response")
	// ErrEnvelopeContractFields indicates data/meta envelope fields are missing.
	ErrEnvelopeContractFields = errors.New("SDK contract error: expected RFC 9457 envelope fields data and meta in success response")
	// ErrEnvelopeContractMetaRequestID indicates meta.requestId is missing or malformed.
	ErrEnvelopeContractMetaRequestID = errors.New("SDK contract error: expected RFC 9457 envelope meta.requestId in success response")
	// ErrStreamContentType indicates a streamed success response is not the
	// media type the operation declares (D167).
	ErrStreamContentType = errors.New("SDK contract error: unexpected content type in streamed success response")
	// ErrResponseTooLarge indicates a response body is larger than the
	// client's MaxResponseSize. The client stops reading at that size, so a
	// caller can bound the memory that one answer takes.
	ErrResponseTooLarge = errors.New("response body exceeds the maximum allowed size")
)

// EnvelopeContractError describes strict success-envelope contract violations.
// Use errors.Is(err, ErrEnvelopeContract*) and errors.As(err, *EnvelopeContractError)
// to detect and inspect unwrap failures programmatically.
type EnvelopeContractError struct {
	Reason error
	Cause  error
}

func (e *EnvelopeContractError) Error() string {
	if e == nil {
		return ErrEnvelopeContract.Error()
	}
	message := ErrEnvelopeContract.Error()
	if e.Reason != nil {
		message = e.Reason.Error()
	}
	if e.Cause != nil {
		return fmt.Sprintf("%s: %v", message, e.Cause)
	}
	return message
}

func (e *EnvelopeContractError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func (e *EnvelopeContractError) Is(target error) bool {
	if e == nil || target == nil {
		return false
	}
	if target == ErrEnvelopeContract {
		return true
	}
	return e.Reason != nil && errors.Is(e.Reason, target)
}

func newEnvelopeContractError(reason error, cause error) error {
	return &EnvelopeContractError{
		Reason: reason,
		Cause:  cause,
	}
}

func NewHTTPClient(config SDKConfig) (*HTTPClient, error) {
	if config.Auth != nil && config.Auth.GetToken != nil && config.Auth.TokenProvider != nil {
		return nil, fmt.Errorf("AuthConfig: GetToken and TokenProvider are mutually exclusive; use GetToken (TokenProvider is deprecated)")
	}

	baseURL := strings.TrimRight(config.BaseURL, "/")
	token := ""
	if config.Auth != nil {
		token = strings.TrimSpace(config.Auth.Token)
	}

	httpClient := &http.Client{}
	if config.Transport != nil {
		httpClient.Transport = config.Transport
	} else {
		httpClient.Transport = sharedPool()
	}

	clientVersion, err := clientVersionHeader(config.Client)
	if err != nil {
		return nil, err
	}

	return &HTTPClient{
		httpClient:    httpClient,
		config:        config,
		baseURL:       baseURL,
		clientVersion: clientVersion,
		token:         token,
	}, nil
}

// DefaultIdleConnTimeout is how long the shared transport keeps an idle
// connection until a server states a shorter time. net/http keeps one for
// 90 seconds by default, longer than many servers do: a server closes a
// connection that was idle for its own idle timeout, and a request the
// client writes to the connection at that moment fails.
const DefaultIdleConnTimeout = 30 * time.Second

// maxKeepAliveSeconds bounds the timeout a Keep-Alive header can state. A
// larger value is read as this value.
const maxKeepAliveSeconds = 3600

// SharedTransport is the transport of every client of this package whose
// SDKConfig has no Transport. It keeps an idle connection for half of the
// time the server states in the "Keep-Alive: timeout=N" header of its
// HTTP/1 responses, and for DefaultIdleConnTimeout at most, so the client
// drops an idle connection before the server closes it. The time only goes
// down: two servers behind one name can state different times while a
// release rolls out, and the shorter one is safe for both.
//
// A caller that wraps a transport, to trace each call for one, wraps this
// one to keep the rule:
//
//	SDKConfig{Transport: traced(SharedTransport())}
//
// Any other Transport is the caller's own. The SDK sends through it as it
// is and never changes its idle timeout.
func SharedTransport() http.RoundTripper {
	return sharedPool()
}

// keepAlivePool is the connection pool SharedTransport returns. The
// clients of this package call one API, so they share one pool, as they
// shared http.DefaultTransport before.
type keepAlivePool struct {
	transport atomic.Pointer[http.Transport]
	// idle is the idle time of transport, in nanoseconds.
	idle atomic.Int64
	// mu guards the replacement of transport.
	mu sync.Mutex
}

var sharedPool = sync.OnceValue(newKeepAlivePool)

func newKeepAlivePool() *keepAlivePool {
	pool := &keepAlivePool{}
	pool.transport.Store(newPoolTransport(DefaultIdleConnTimeout))
	pool.idle.Store(int64(DefaultIdleConnTimeout))
	return pool
}

// newPoolTransport is a copy of http.DefaultTransport with its own
// connections and idle time.
func newPoolTransport(idle time.Duration) *http.Transport {
	transport := &http.Transport{Proxy: http.ProxyFromEnvironment}
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = base.Clone()
	}
	transport.IdleConnTimeout = idle
	return transport
}

// RoundTrip sends the request on the pool's transport and follows the idle
// timeout the response states. A process that replaced http.DefaultTransport
// with a type of its own, as a test's stub or a tracing library does, keeps
// it: the request goes through it, as it did before the pool, and the pool
// follows nothing.
func (p *keepAlivePool) RoundTrip(req *http.Request) (*http.Response, error) {
	if _, ok := http.DefaultTransport.(*http.Transport); !ok {
		return http.DefaultTransport.RoundTrip(req)
	}
	resp, err := p.transport.Load().RoundTrip(req)
	if err == nil {
		p.follow(resp)
	}
	return resp, err
}

// follow lowers the pool's idle time to half of the time the response
// states. A transport's settings must not change once it is in use, so a
// lower time is a new transport, and the idle connections of the old one
// are closed. A request in flight ends on the transport it started on.
// HTTP/2 has no such header.
func (p *keepAlivePool) follow(resp *http.Response) {
	if resp.ProtoMajor != 1 {
		return
	}
	stated, ok := keepAliveTimeout(resp.Header)
	if !ok {
		return
	}
	idle := stated / 2
	if int64(idle) >= p.idle.Load() {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if int64(idle) >= p.idle.Load() {
		return
	}
	previous := p.transport.Swap(newPoolTransport(idle))
	p.idle.Store(int64(idle))
	previous.CloseIdleConnections()
}

// keepAliveTimeout reads the timeout parameter of a Keep-Alive response
// header, such as "Keep-Alive: timeout=60, max=100". The second result is
// false when the header states no timeout of 1 second or more.
func keepAliveTimeout(header http.Header) (time.Duration, bool) {
	for _, value := range header.Values("Keep-Alive") {
		for _, parameter := range strings.Split(value, ",") {
			name, raw, found := strings.Cut(parameter, "=")
			if !found || !strings.EqualFold(strings.TrimSpace(name), "timeout") {
				continue
			}
			seconds, err := strconv.Atoi(strings.Trim(strings.TrimSpace(raw), `"`))
			if err != nil || seconds < 1 {
				return 0, false
			}
			return time.Duration(min(seconds, maxKeepAliveSeconds)) * time.Second, true
		}
	}
	return 0, false
}

var (
	clientNamePattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	clientVersionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.+_-]{0,127}$`)
)

// clientVersionHeader is the X-Client-Version header of a client (D143),
// `<name>/<version>`, or "" for none. A name or a version the header
// cannot carry is an error, so a typo is found where the SDK is built.
func clientVersionHeader(client *ClientIdentity) (string, error) {
	if client == nil {
		return "", nil
	}
	if !clientNamePattern.MatchString(client.Name) {
		return "", fmt.Errorf("SDKConfig: Client.Name %q must start with a letter or a digit and hold letters, digits, '.', '_' and '-', 64 characters at most", client.Name)
	}
	if !clientVersionPattern.MatchString(client.Version) {
		return "", fmt.Errorf("SDKConfig: Client.Version %q must start with a letter or a digit and hold letters, digits, '.', '+', '_' and '-', 128 characters at most", client.Version)
	}
	return client.Name + "/" + client.Version, nil
}

func (c *HTTPClient) SetPublicEncryptionKey(key *PublicEncryptionKey) {
	if c.config.Encryption == nil {
		c.config.Encryption = &EncryptionConfig{}
	}
	c.config.Encryption.PublicEncryptionKey = key
}

func (c *HTTPClient) SetToken(token string) {
	normalizedToken := strings.TrimSpace(token)
	c.setStaticToken(normalizedToken)
	if storage := c.tokenStorage(); storage != nil {
		if normalizedToken == "" {
			storage.ClearToken(context.Background())
			return
		}
		storage.SetToken(context.Background(), normalizedToken)
	}
}

func (c *HTTPClient) ClearToken() {
	c.setStaticToken("")
	if storage := c.tokenStorage(); storage != nil {
		storage.ClearToken(context.Background())
	}
}

func (c *HTTPClient) DoJSON(
	ctx context.Context,
	method string,
	path string,
	query url.Values,
	body any,
	out any,
) error {
	statusCode, responseBody, responseHeaders, err := c.do(ctx, method, path, query, body)
	if err != nil {
		return err
	}
	if statusCode >= 400 {
		return decodeError(statusCode, responseBody, responseHeaders)
	}
	if out == nil || len(responseBody) == 0 {
		return nil
	}
	responseBody, err = unwrapEnvelope(responseBody)
	if err != nil {
		return fmt.Errorf("unwrap response envelope: %w", err)
	}
	if err := json.Unmarshal(responseBody, out); err != nil {
		return fmt.Errorf("decode response body: %w", err)
	}
	return nil
}

// DoFile sends a request whose success body is a file, a FileDownload
// result (D81), not the envelope: it returns the bytes, the filename
// Content-Disposition offered and the Content-Type. A refusal is the error
// DoJSON would return.
func (c *HTTPClient) DoFile(
	ctx context.Context,
	method string,
	path string,
	query url.Values,
	body any,
) (*runtime.DownloadedFile, error) {
	statusCode, responseBody, responseHeaders, err := c.do(ctx, method, path, query, body)
	if err != nil {
		return nil, err
	}
	if statusCode >= 400 {
		return nil, decodeError(statusCode, responseBody, responseHeaders)
	}
	return &runtime.DownloadedFile{
		Body:        responseBody,
		Filename:    runtime.FilenameOf(responseHeaders.Get("Content-Disposition")),
		ContentType: responseHeaders.Get("Content-Type"),
	}, nil
}

// DoStream sends a request whose success body is a stream of contentType,
// an @httpBinaryStream operation's (D167), and returns that body unread:
// the caller reads it and must close it. A refusal is decoded into the
// errors DoJSON returns. A success answer of another media type is
// ErrStreamContentType, with the body closed. The timeout ends with the
// response headers: ctx and closing the body bound reading it.
// ResponseInterceptor is not applied, since it takes the whole body.
func (c *HTTPClient) DoStream(
	ctx context.Context,
	method string,
	path string,
	query url.Values,
	body any,
	contentType string,
) (*runtime.BinaryStream, error) {
	requestBody, requestContentType, err := c.buildRequestBody(body)
	if err != nil {
		return nil, err
	}
	resp, err := c.send(ctx, method, c.requestURL(path, query), requestBody, requestContentType, contentType+", application/problem+json", true)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		responseHeaders := resp.Header.Clone()
		responseBody, err := c.readResponseBody(resp)
		if err != nil {
			return nil, err
		}
		return nil, decodeError(resp.StatusCode, responseBody, responseHeaders)
	}
	got := resp.Header.Get("Content-Type")
	if mediaType, _, err := mime.ParseMediaType(got); err != nil || mediaType != contentType {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("%w: want %s, got %q (status %d)", ErrStreamContentType, contentType, got, resp.StatusCode)
	}
	return &runtime.BinaryStream{
		ContentType: contentType,
		Header:      resp.Header.Clone(),
		Body:        resp.Body,
	}, nil
}

// unwrapEnvelope enforces the success response contract and returns
// the inner data payload from {data, meta: {requestId}}.
// SYNC: keep strict envelope validation in sync with
// runtime/http/go/response/unwrap.go.
func unwrapEnvelope(body []byte) ([]byte, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, newEnvelopeContractError(ErrEnvelopeContractObject, err)
	}
	dataRaw, hasData := envelope["data"]
	metaRaw, hasMeta := envelope["meta"]
	if !hasData || !hasMeta {
		return nil, newEnvelopeContractError(ErrEnvelopeContractFields, nil)
	}
	var meta map[string]json.RawMessage
	if err := json.Unmarshal(metaRaw, &meta); err != nil {
		return nil, newEnvelopeContractError(ErrEnvelopeContractMetaRequestID, err)
	}
	if _, hasRequestID := meta["requestId"]; !hasRequestID {
		return nil, newEnvelopeContractError(ErrEnvelopeContractMetaRequestID, nil)
	}
	return dataRaw, nil
}

func (c *HTTPClient) maxRateLimitRetries() int {
	if c.config.MaxRateLimitRetries != nil {
		return *c.config.MaxRateLimitRetries
	}
	return 3
}

func (c *HTTPClient) do(
	ctx context.Context,
	method string,
	path string,
	query url.Values,
	body any,
) (int, []byte, http.Header, error) {
	requestBody, contentType, err := c.buildRequestBody(body)
	if err != nil {
		return 0, nil, nil, err
	}
	resp, err := c.send(ctx, method, c.requestURL(path, query), requestBody, contentType, "application/json", false)
	if err != nil {
		return 0, nil, nil, err
	}
	responseHeaders := resp.Header.Clone()
	responseBody, err := c.readResponseBody(resp)
	if err != nil {
		return 0, nil, nil, err
	}

	if interceptor := c.config.ResponseInterceptor; interceptor != nil && resp.StatusCode < http.StatusBadRequest {
		interceptedBody, err := interceptor(ctx, resp, responseBody)
		if err != nil {
			return 0, nil, nil, fmt.Errorf("response interceptor: %w", err)
		}
		if interceptedBody != nil {
			responseBody = interceptedBody
		}
	}

	return resp.StatusCode, responseBody, responseHeaders, nil
}

func (c *HTTPClient) requestURL(path string, query url.Values) string {
	requestURL := c.baseURL + path
	if len(query) > 0 {
		requestURL += "?" + query.Encode()
	}
	return requestURL
}

// send sends one request and returns the last response with its body
// unread. It retries once after refreshing an expired end-user token, once
// with a fresh service credential, and up to maxRateLimitRetries times
// after a 429. Each attempt has the whole timeout, and the wait before the
// next one counts in none.
func (c *HTTPClient) send(
	ctx context.Context,
	method string,
	requestURL string,
	requestBody []byte,
	contentType string,
	accept string,
	stream bool,
) (*http.Response, error) {
	// One call refreshes the end user at most once and asks for a fresh
	// service credential at most once.
	alreadyRetriedAuth := false
	serviceRetried := false
	freshServiceToken := false
	rateLimitAttempt := 0
	timeout := c.attemptTimeout(ctx)
	for {
		req, err := http.NewRequestWithContext(ctx, method, requestURL, bytes.NewReader(requestBody))
		if err != nil {
			return nil, fmt.Errorf("create request: %w", err)
		}
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Accept", accept)
		if c.clientVersion != "" {
			req.Header.Set("X-Client-Version", c.clientVersion)
		}
		if key, ok := runtime.CallIdempotencyKey(ctx); ok {
			// A call to an @idempotent operation: each send carries the
			// call's one key (D140).
			req.Header.Set("Idempotency-Key", key)
		}

		if err := c.applyAuth(ctx, req, requestBody); err != nil {
			return nil, err
		}
		if err := c.applyServiceCredential(ctx, req, freshServiceToken); err != nil {
			return nil, err
		}
		freshServiceToken = false
		if interceptor := c.config.RequestInterceptor; interceptor != nil {
			if err := interceptor(ctx, req); err != nil {
				return nil, fmt.Errorf("request interceptor: %w", err)
			}
		}

		var resp *http.Response
		if stream {
			resp, err = c.sendStream(req, timeout)
		} else {
			resp, err = c.sendCall(req, timeout)
		}
		if err != nil {
			failed := &APIError{Message: "request failed", Body: []byte(err.Error())}
			if errors.Is(err, context.DeadlineExceeded) {
				failed.Code = codeTimeout
			}
			return nil, &NetworkError{APIError: failed}
		}

		if resp.StatusCode == http.StatusUnauthorized {
			// A 401's body says which credential was refused. Read it here,
			// and hand it on unread to a caller that gets the response.
			responseBody, err := c.readResponseBody(resp)
			if err != nil {
				return nil, err
			}
			resp.Body = io.NopCloser(bytes.NewReader(responseBody))
			if problemCode(responseBody) == "service_unauthorized" {
				// The service credential was refused: ask its source for a
				// fresh token once. The end-user refresh cannot help, so it
				// does not run.
				if !serviceRetried && c.serviceTokenSource() != nil {
					serviceRetried = true
					freshServiceToken = true
					continue
				}
			} else if !alreadyRetriedAuth && c.refreshTokenProvider() != nil {
				if _, err := c.refreshAuthToken(ctx); err != nil {
					return nil, &AuthenticationError{APIError: &APIError{
						Message:    "authentication failed",
						StatusCode: http.StatusUnauthorized,
						Body:       []byte(err.Error()),
					}}
				}
				alreadyRetriedAuth = true
				continue
			}
		}

		if resp.StatusCode == http.StatusTooManyRequests && rateLimitAttempt < c.maxRateLimitRetries() {
			// A call that ran out of time is not sent again.
			if err := discardBody(resp); errors.Is(err, context.DeadlineExceeded) {
				return nil, fmt.Errorf("read response body: %w", err)
			}
			wait := 1 << rateLimitAttempt
			if retryAfter := parseRetryAfter(resp.Header); retryAfter != nil && *retryAfter > 0 {
				wait = *retryAfter
			}
			if wait > maxRateLimitSleepSeconds {
				wait = maxRateLimitSleepSeconds
			}
			select {
			case <-time.After(time.Duration(wait) * time.Second):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			rateLimitAttempt++
			continue
		}

		return resp, nil
	}
}

// attemptTimeout is how long an attempt of the call of ctx may take:
// SDKConfig.Timeout when it is set, else 30 seconds.
func (c *HTTPClient) attemptTimeout(ctx context.Context) time.Duration {
	if c.config.Timeout > 0 {
		return time.Duration(c.config.Timeout) * time.Millisecond
	}
	return defaultTimeout
}

// sendCall sends req and ends it when timeout is over before the last byte
// of the response is read. Closing the returned body ends it too.
func (c *HTTPClient) sendCall(req *http.Request, timeout time.Duration) (*http.Response, error) {
	ctx, cancel := context.WithTimeout(req.Context(), timeout)
	resp, err := c.httpClient.Do(req.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &cancelOnClose{ReadCloser: resp.Body, ctx: ctx, cancel: cancel}
	return resp, nil
}

// sendStream sends req and ends it when timeout is over before the response
// headers came. A refusal is no stream: it ends that one as sendCall does.
// Closing the returned body ends the request.
func (c *HTTPClient) sendStream(req *http.Request, timeout time.Duration) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(req.Context())
	timer := time.AfterFunc(timeout, func() { cancel(context.DeadlineExceeded) })
	resp, err := c.httpClient.Do(req.WithContext(ctx))
	refused := err == nil && resp.StatusCode >= http.StatusBadRequest
	if !refused && !timer.Stop() {
		if err == nil {
			_ = resp.Body.Close()
		}
		cancel(nil)
		return nil, fmt.Errorf("no response headers within %s: %w", timeout, context.DeadlineExceeded)
	}
	if err != nil {
		cancel(nil)
		return nil, err
	}
	resp.Body = &cancelOnClose{ReadCloser: resp.Body, ctx: ctx, cancel: func() {
		timer.Stop()
		cancel(nil)
	}}
	return resp, nil
}

// cancelOnClose is a response's body: closing it ends the request, whose
// context is ctx.
type cancelOnClose struct {
	io.ReadCloser
	ctx    context.Context
	cancel context.CancelFunc
}

// Read names the deadline that ended the request. The context of a stream is
// cancelled by its timer, and a transport may read that as a cancellation.
func (b *cancelOnClose) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF && errors.Is(context.Cause(b.ctx), context.DeadlineExceeded) {
		err = context.DeadlineExceeded
	}
	return n, err
}

func (b *cancelOnClose) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

// discardBody closes a response that is about to be retried, and returns what
// kept its body from being read.
func discardBody(resp *http.Response) error {
	_, err := io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	return err
}

func (c *HTTPClient) applyAuth(ctx context.Context, req *http.Request, body []byte) error {
	if c.config.Auth != nil && c.config.Auth.SignRequest != nil {
		signed, err := c.config.Auth.SignRequest(ctx, req.Method, req.URL.String(), body)
		if err != nil {
			return fmt.Errorf("sign request: %w", err)
		}
		for k, vals := range signed {
			req.Header.Del(k)
			for _, v := range vals {
				req.Header.Add(k, v)
			}
		}
		return nil
	}

	token, err := c.resolveAuthToken(ctx)
	if err != nil {
		return err
	}
	if token == "" {
		return nil
	}

	headerName := c.authHeaderName()

	if strings.EqualFold(headerName, "Authorization") {
		req.Header.Set(headerName, "Bearer "+token)
	} else {
		req.Header.Set(headerName, token)
	}
	return nil
}

// applyServiceCredential sends the service credential, "Bearer <token>", in
// each configured header. fresh asks the source for a new token.
func (c *HTTPClient) applyServiceCredential(ctx context.Context, req *http.Request, fresh bool) error {
	source := c.serviceTokenSource()
	if source == nil {
		return nil
	}
	token, err := source(ctx, fresh)
	if err != nil {
		return fmt.Errorf("resolve service credential: %w", err)
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return nil
	}
	headers := c.config.ServiceCredential.Headers
	if len(headers) == 0 {
		headers = []string{"Service-Authorization"}
	}
	for _, name := range headers {
		req.Header.Set(name, "Bearer "+token)
	}
	return nil
}

func (c *HTTPClient) serviceTokenSource() func(ctx context.Context, fresh bool) (string, error) {
	if c.config.ServiceCredential == nil {
		return nil
	}
	return c.config.ServiceCredential.Token
}

// quoteEscaper escapes a multipart part's name and filename as
// mime/multipart's CreateFormFile does.
var quoteEscaper = strings.NewReplacer("\\", "\\\\", `"`, "\\\"")

func (c *HTTPClient) buildRequestBody(body any) ([]byte, string, error) {
	contentType := "application/json"
	switch payload := body.(type) {
	case nil:
		return nil, contentType, nil
	case runtime.MultipartBody:
		buf := &bytes.Buffer{}
		writer := multipart.NewWriter(buf)
		if payload.JSONData != nil {
			jsonData, err := json.Marshal(payload.JSONData)
			if err != nil {
				return nil, "", fmt.Errorf("marshal multipart data: %w", err)
			}
			if err := writer.WriteField("data", string(jsonData)); err != nil {
				return nil, "", fmt.Errorf("write multipart data field: %w", err)
			}
		}
		for fieldName, file := range payload.Files {
			if len(file.Reader) == 0 {
				continue
			}
			// The part carries the file's media type, which a route checks
			// against its field (D81); application/octet-stream without one.
			partContentType := file.ContentType
			if partContentType == "" {
				partContentType = "application/octet-stream"
			}
			header := textproto.MIMEHeader{}
			header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="%s"`, quoteEscaper.Replace(fieldName), quoteEscaper.Replace(file.Filename)))
			header.Set("Content-Type", partContentType)
			part, err := writer.CreatePart(header)
			if err != nil {
				return nil, "", fmt.Errorf("create multipart file field %q: %w", fieldName, err)
			}
			if _, err := part.Write(file.Reader); err != nil {
				return nil, "", fmt.Errorf("write multipart file field %q: %w", fieldName, err)
			}
		}
		if err := writer.Close(); err != nil {
			return nil, "", fmt.Errorf("finalize multipart body: %w", err)
		}
		return buf.Bytes(), writer.FormDataContentType(), nil
	default:
		bodyBytes, err := json.Marshal(payload)
		if err != nil {
			return nil, "", fmt.Errorf("marshal request body: %w", err)
		}
		return bodyBytes, contentType, nil
	}
}

const defaultMaxResponseSize int64 = 100 << 20 // 100 MB

func (c *HTTPClient) maxResponseSize() int64 {
	if c.config.MaxResponseSize > 0 {
		return c.config.MaxResponseSize
	}
	return defaultMaxResponseSize
}

func (c *HTTPClient) readResponseBody(resp *http.Response) ([]byte, error) {
	limited := io.LimitReader(resp.Body, c.maxResponseSize()+1)
	respBody, err := io.ReadAll(limited)
	if err != nil {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("read response body: %w", err)
	}
	if err := resp.Body.Close(); err != nil {
		return nil, fmt.Errorf("close response body: %w", err)
	}
	if int64(len(respBody)) > c.maxResponseSize() {
		return nil, fmt.Errorf("%w of %d bytes", ErrResponseTooLarge, c.maxResponseSize())
	}
	return respBody, nil
}

func (c *HTTPClient) resolveAuthToken(ctx context.Context) (string, error) {
	token := c.staticToken()
	if token == "" {
		if provider := c.tokenProvider(); provider != nil {
			providedToken, err := provider(ctx)
			if err != nil {
				return "", fmt.Errorf("resolve auth token: %w", err)
			}
			token = strings.TrimSpace(providedToken)
		}
	}
	if token == "" {
		if storage := c.tokenStorage(); storage != nil {
			token = strings.TrimSpace(storage.GetToken(ctx))
		}
	}
	return token, nil
}

func (c *HTTPClient) refreshAuthToken(ctx context.Context) (string, error) {
	refreshProvider := c.refreshTokenProvider()
	if refreshProvider == nil {
		return "", fmt.Errorf("no token refresh callback configured")
	}

	c.refreshMu.Lock()
	if c.refreshState != nil {
		state := c.refreshState
		c.refreshMu.Unlock()
		select {
		case <-state.done:
			return state.token, state.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}

	state := &tokenRefreshState{
		done: make(chan struct{}),
	}
	c.refreshState = state
	c.refreshMu.Unlock()

	token, err := refreshProvider(ctx)
	token = strings.TrimSpace(token)
	if err == nil && token == "" {
		err = fmt.Errorf("refresh token callback returned empty token")
	}
	if err == nil {
		c.setStaticToken(token)
		if storage := c.tokenStorage(); storage != nil {
			storage.SetToken(ctx, token)
		}
	}

	c.refreshMu.Lock()
	state.token = token
	state.err = err
	close(state.done)
	c.refreshState = nil
	c.refreshMu.Unlock()

	return token, err
}

func (c *HTTPClient) tokenProvider() TokenProvider {
	if c.config.Auth == nil {
		return nil
	}
	if c.config.Auth.GetToken != nil {
		return c.config.Auth.GetToken
	}
	return c.config.Auth.TokenProvider
}

func (c *HTTPClient) refreshTokenProvider() TokenProvider {
	if c.config.Auth == nil {
		return nil
	}
	return c.config.Auth.RefreshToken
}

func (c *HTTPClient) tokenStorage() TokenStorage {
	if c.config.Auth == nil {
		return nil
	}
	return c.config.Auth.Storage
}

func (c *HTTPClient) authHeaderName() string {
	if c.config.Auth == nil {
		return "Authorization"
	}
	headerName := strings.TrimSpace(c.config.Auth.HeaderName)
	if headerName == "" {
		return "Authorization"
	}
	return headerName
}

func (c *HTTPClient) staticToken() string {
	c.tokenMu.RLock()
	defer c.tokenMu.RUnlock()
	return c.token
}

func (c *HTTPClient) setStaticToken(token string) {
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()
	c.token = strings.TrimSpace(token)
}

func (c *HTTPClient) EncryptRequestPayload(payload any, override *runtime.PublicEncryptionKey) (*runtime.EncryptedPayloadEnvelope, error) {
	key, err := c.resolvePublicEncryptionKey(override)
	if err != nil {
		return nil, err
	}

	plaintext, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal encrypted payload: %w", err)
	}

	normalizedAlgorithm := normalizeAlgorithm(key.Algorithm)
	canonicalAlgorithm := canonicalEncryptionAlgorithm(normalizedAlgorithm)
	if canonicalAlgorithm == "" {
		return nil, fmt.Errorf("unsupported encryption algorithm: %s", key.Algorithm)
	}

	envelope := &runtime.EncryptedPayloadEnvelope{
		Algorithm: canonicalAlgorithm,
		KeyID:     key.KeyID,
	}

	switch normalizedAlgorithm {
	case "NONE":
		// Pass-through payload encoded in base64.
		envelope.Payload = base64.StdEncoding.EncodeToString(plaintext)
	case "RSAOAEP256":
		publicKey, err := parseRSAPublicKey(key.PublicKey)
		if err != nil {
			return nil, err
		}
		encrypted, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, publicKey, plaintext, nil)
		if err != nil {
			return nil, fmt.Errorf("encrypt payload: %w", err)
		}
		envelope.Payload = base64.StdEncoding.EncodeToString(encrypted)
	case "AES256GCMRSAOAEP256":
		encryptedPayload, encryptedKey, iv, err := encryptHybridPayload(plaintext, key.PublicKey)
		if err != nil {
			return nil, err
		}
		envelope.Payload = base64.StdEncoding.EncodeToString(encryptedPayload)
		envelope.EncryptedKey = base64.StdEncoding.EncodeToString(encryptedKey)
		envelope.IV = base64.StdEncoding.EncodeToString(iv)
	default:
		return nil, fmt.Errorf("unsupported encryption algorithm: %s", key.Algorithm)
	}

	return envelope, nil
}

func (c *HTTPClient) resolvePublicEncryptionKey(override *runtime.PublicEncryptionKey) (*runtime.PublicEncryptionKey, error) {
	if override != nil {
		if err := validatePublicEncryptionKey(override); err != nil {
			return nil, err
		}
		return override, nil
	}
	if c.config.Encryption != nil && c.config.Encryption.PublicEncryptionKey != nil {
		if err := validatePublicEncryptionKey(c.config.Encryption.PublicEncryptionKey); err != nil {
			return nil, err
		}
		return c.config.Encryption.PublicEncryptionKey, nil
	}
	return nil, fmt.Errorf("no public encryption key configured")
}

func validatePublicEncryptionKey(key *runtime.PublicEncryptionKey) error {
	if key == nil {
		return fmt.Errorf("public encryption key is required")
	}
	if strings.TrimSpace(key.PublicKey) == "" {
		return fmt.Errorf("public encryption key value is required")
	}
	if strings.TrimSpace(key.Algorithm) == "" {
		return fmt.Errorf("public encryption key algorithm is required")
	}
	if strings.TrimSpace(key.KeyID) == "" {
		return fmt.Errorf("public encryption key keyId is required")
	}
	return nil
}

var nonAlnumRegex = regexp.MustCompile(`[^A-Z0-9]`)

func normalizeAlgorithm(algorithm string) string {
	cleaned := strings.ToUpper(strings.TrimSpace(algorithm))
	return nonAlnumRegex.ReplaceAllString(cleaned, "")
}

func canonicalEncryptionAlgorithm(normalizedAlgorithm string) string {
	switch normalizedAlgorithm {
	case "NONE":
		return "NONE"
	case "RSAOAEP256":
		return "RSA_OAEP_256"
	case "AES256GCMRSAOAEP256":
		return "AES_256_GCM_RSA_OAEP_256"
	default:
		return ""
	}
}

func encryptHybridPayload(plaintext []byte, publicKeyPEM string) ([]byte, []byte, []byte, error) {
	publicKey, err := parseRSAPublicKey(publicKeyPEM)
	if err != nil {
		return nil, nil, nil, err
	}

	aesKey := make([]byte, 32)
	defer clear(aesKey)
	if _, err := rand.Read(aesKey); err != nil {
		return nil, nil, nil, fmt.Errorf("generate AES key: %w", err)
	}

	iv := make([]byte, 12)
	if _, err := rand.Read(iv); err != nil {
		return nil, nil, nil, fmt.Errorf("generate AES-GCM iv: %w", err)
	}

	block, err := aes.NewCipher(aesKey)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("create AES cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("create AES-GCM cipher: %w", err)
	}
	encryptedPayload := gcm.Seal(nil, iv, plaintext, nil)

	wrappedKey, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, publicKey, aesKey, nil)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("encrypt AES key: %w", err)
	}

	return encryptedPayload, wrappedKey, iv, nil
}

func parseRSAPublicKey(publicKeyPEM string) (*rsa.PublicKey, error) {
	block, _ := pem.Decode([]byte(publicKeyPEM))
	if block == nil {
		return nil, fmt.Errorf("invalid PEM public key")
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse PKIX public key: %w", err)
	}
	rsaPub, ok := pub.(*rsa.PublicKey)
	if !ok {
		return nil, fmt.Errorf("public key is not RSA")
	}
	return rsaPub, nil
}

func decodeError(statusCode int, body []byte, headers http.Header) error {
	message := defaultErrorMessage(statusCode)
	code := ""
	var details map[string]any
	var payload map[string]any
	if len(body) > 0 && json.Unmarshal(body, &payload) == nil {
		// Generated servers answer with an RFC 9457 problem whose user-safe
		// message is `detail`; `error` and `message` are older body shapes.
		if parsedMessage := parsePayloadString(payload, "detail"); parsedMessage != "" {
			message = parsedMessage
		} else if parsedMessage := parsePayloadString(payload, "error"); parsedMessage != "" {
			message = parsedMessage
		} else if parsedMessage := parsePayloadString(payload, "message"); parsedMessage != "" {
			message = parsedMessage
		}
		code = parsePayloadString(payload, "code")
		details = parsePayloadMap(payload, "details")
	}

	apiErr := &APIError{
		Message:          message,
		StatusCode:       statusCode,
		Body:             body,
		Code:             code,
		Details:          details,
		ValidationErrors: parseValidationErrors(body),
		RequestID:        strings.TrimSpace(headers.Get("X-Request-ID")),
		ResponseHeaders:  cloneHeaders(headers),
	}

	if statusCode == http.StatusUpgradeRequired && code == "client_too_old" {
		detail := func(key string) string {
			text, _ := details[key].(string)
			return text
		}
		return &ClientTooOldError{APIError: apiErr, Client: detail("client"), Version: detail("version"), Minimum: detail("minimum")}
	}

	switch statusCode {
	case http.StatusUnauthorized:
		return &AuthenticationError{APIError: apiErr}
	case http.StatusForbidden:
		return &AuthorizationError{APIError: apiErr}
	case http.StatusTooManyRequests:
		return &RateLimitError{
			APIError:   apiErr,
			RetryAfter: parseRetryAfter(headers),
		}
	default:
		return apiErr
	}
}

// problemCode returns the code of an error body: code of an RFC 9457
// problem, or error.code of the legacy {"error": {...}} envelope.
func problemCode(body []byte) string {
	var payload map[string]any
	if len(body) == 0 || json.Unmarshal(body, &payload) != nil {
		return ""
	}
	if code := parsePayloadString(payload, "code"); code != "" {
		return code
	}
	if envelope := parsePayloadMap(payload, "error"); envelope != nil {
		return parsePayloadString(envelope, "code")
	}
	return ""
}

func defaultErrorMessage(statusCode int) string {
	switch statusCode {
	case http.StatusUnauthorized:
		return "authentication required"
	case http.StatusForbidden:
		return "access forbidden"
	case http.StatusTooManyRequests:
		return "rate limit exceeded"
	default:
		return "api request failed"
	}
}

func parsePayloadString(payload map[string]any, key string) string {
	rawValue, ok := payload[key]
	if !ok {
		return ""
	}
	value, ok := rawValue.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(value)
}

// parseValidationErrors reads the `errors` member of a problem body into the
// generated ValidationErrors type. It returns nil when the body has no field
// errors. A filter refusal is an example: its `errors` member is a list.
func parseValidationErrors(body []byte) types.ValidationErrors {
	var problem struct {
		Errors json.RawMessage `json:"errors"`
	}
	if len(body) == 0 || json.Unmarshal(body, &problem) != nil {
		return nil
	}
	return decodeValidationErrors(problem.Errors)
}

// decodeValidationErrors decodes one level of field errors. A list under a
// field name holds that field's failures. An object holds the errors of a
// nested field. A value of another shape is not a field error and is
// skipped.
func decodeValidationErrors(raw json.RawMessage) types.ValidationErrors {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return nil
	}
	validationErrors := types.NewValidationErrors()
	for field, value := range fields {
		var fieldErrors []types.ValidationError
		if json.Unmarshal(value, &fieldErrors) == nil {
			validationErrors.SetFieldErrors(field, fieldErrors)
		} else if nested := decodeValidationErrors(value); nested.HasErrors() {
			validationErrors.AddNestedError(field, nested)
		}
	}
	if !validationErrors.HasErrors() {
		return nil
	}
	return validationErrors
}

func parsePayloadMap(payload map[string]any, key string) map[string]any {
	rawValue, ok := payload[key]
	if !ok {
		return nil
	}
	value, ok := rawValue.(map[string]any)
	if !ok {
		return nil
	}
	return value
}

func parseRetryAfter(headers http.Header) *int {
	if headers == nil {
		return nil
	}

	retryAfterValue := strings.TrimSpace(headers.Get("Retry-After"))
	if retryAfterValue == "" {
		return nil
	}

	if seconds, err := strconv.Atoi(retryAfterValue); err == nil && seconds >= 0 {
		return &seconds
	}

	retryAfterTime, err := http.ParseTime(retryAfterValue)
	if err != nil {
		return nil
	}

	secondsUntilRetry := int(time.Until(retryAfterTime).Seconds())
	if secondsUntilRetry < 0 {
		secondsUntilRetry = 0
	}
	return &secondsUntilRetry
}

var safeResponseHeaders = map[string]struct{}{
	"Content-Type":          {},
	"Retry-After":           {},
	"X-Request-Id":          {},
	"X-Correlation-Id":      {},
	"X-Trace-Id":            {},
	"X-Ratelimit-Limit":     {},
	"X-Ratelimit-Remaining": {},
	"X-Ratelimit-Reset":     {},
}

func cloneHeaders(headers http.Header) http.Header {
	if headers == nil {
		return nil
	}
	safe := make(http.Header, len(safeResponseHeaders))
	for allowed := range safeResponseHeaders {
		if vals := headers.Values(allowed); len(vals) > 0 {
			safe[http.CanonicalHeaderKey(allowed)] = append([]string(nil), vals...)
		}
	}
	if len(safe) == 0 {
		return nil
	}
	return safe
}
