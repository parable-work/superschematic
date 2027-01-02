package providers

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// DefaultHTTPTimeout includes reading the response body.
const DefaultHTTPTimeout = 30 * time.Second

// NewHTTPClient supplies a deadline and leaves redirects to the provider.
// Explicit client policies are respected. The caller's client is never modified.
func NewHTTPClient(client *http.Client) *http.Client {
	var c http.Client
	if client != nil {
		c = *client
	}
	if c.Timeout <= 0 {
		c.Timeout = DefaultHTTPTimeout
	}
	if c.CheckRedirect == nil {
		c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	return &c
}

// HTTPClient uses a package's explicit override, then the registry's client.
// A manually constructed Context with neither gets the same bounded defaults.
func (pc Context) HTTPClient(override ...*http.Client) *http.Client {
	if len(override) > 0 && override[0] != nil {
		return NewHTTPClient(override[0])
	}
	return NewHTTPClient(pc.HTTP)
}

// DoJSON sends a request with an optional JSON body. The provider supplies
// authentication and protocol headers and closes the response body.
func DoJSON(ctx context.Context, client *http.Client, method, target string, body any, headers map[string]string) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return client.Do(req)
}

// HTTPStatusError identifies an unsuccessful response without retaining
// headers, request URLs or remote response bodies.
type HTTPStatusError struct {
	Service    string
	StatusCode int
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("%s answered %d", e.Service, e.StatusCode)
}

// CheckHTTPStatus accepts all 2xx statuses. A provider may handle a special
// response (for example a retired device token) before calling it.
func CheckHTTPStatus(service string, status int) error {
	if status >= 200 && status < 300 {
		return nil
	}
	return &HTTPStatusError{Service: service, StatusCode: status}
}

// HTTPHealth converts an HTTP probe into a channel health result.
func HTTPHealth(service string, res *http.Response) ChannelHealth {
	_ = res.Body.Close()
	if err := CheckHTTPStatus(service, res.StatusCode); err != nil {
		return ChannelHealth{Detail: err.Error()}
	}
	return ChannelHealth{OK: true}
}

// VerifyHMACSHA256Hex checks the exact callback bytes against a lowercase
// hex signature. Decode the payload only after this succeeds.
func VerifyHMACSHA256Hex(secret, body, signature string) bool {
	if secret == "" || len(signature) != sha256.Size*2 {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(body))
	return hmac.Equal([]byte(signature), []byte(hex.EncodeToString(mac.Sum(nil))))
}

// ParseRFC3339 reads a provider timestamp, including a numeric UTC offset.
func ParseRFC3339(value string) (time.Time, error) { return time.Parse(time.RFC3339Nano, value) }

// RecordedRequest holds one test call, including any fixture credentials.
type RecordedRequest struct {
	Method string
	URL    string
	Header http.Header
	Body   []byte
}

// RecordingTransport is a network-free http.RoundTripper for provider tests.
// Reply supplies the fixture status and body and may run concurrently.
type RecordingTransport struct {
	Reply func(RecordedRequest) (int, []byte)
	mu    sync.Mutex
	calls []RecordedRequest
}

func (r RecordedRequest) clone() RecordedRequest {
	r.Header = r.Header.Clone()
	r.Body = bytes.Clone(r.Body)
	return r
}

// Requests returns independent snapshots in arrival order.
func (t *RecordingTransport) Requests() []RecordedRequest {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]RecordedRequest, len(t.calls))
	for i, r := range t.calls {
		out[i] = r.clone()
	}
	return out
}

// RoundTrip consumes the body exactly once, without contacting a server.
func (t *RecordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	call := RecordedRequest{Method: req.Method, URL: req.URL.String(), Header: req.Header.Clone()}
	if req.Body != nil {
		defer func() { _ = req.Body.Close() }()
		data, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		call.Body = data
	}
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	t.mu.Lock()
	t.calls = append(t.calls, call.clone())
	t.mu.Unlock()
	if t.Reply == nil {
		return nil, fmt.Errorf("providers: recording transport has no reply")
	}
	status, body := t.Reply(call)
	return &http.Response{StatusCode: status, Status: fmt.Sprintf("%d %s", status, http.StatusText(status)), Header: make(http.Header), Request: req, Body: io.NopCloser(bytes.NewReader(body))}, nil
}
