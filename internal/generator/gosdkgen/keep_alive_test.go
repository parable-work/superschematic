package gosdkgen

import "testing"

// TestTheSDKFollowsTheIdleTimeoutTheServerStates runs keepAliveSDKTest in
// the generated SDK. A server closes a connection that was idle for its idle
// timeout, and a request the client writes to the connection at that moment
// fails. The SDK's shared transport keeps an idle connection for half of the
// time the server states in "Keep-Alive: timeout=N", 30 seconds at most, and
// only lowers that time; the clients of the package share it; a caller's own
// Transport is left as it is; and no request fails on a connection a server
// closes after the second it states.
func TestTheSDKFollowsTheIdleTimeoutTheServerStates(t *testing.T) {
	runInNestedArraysSDK(t, "keep_alive_test.go", keepAliveSDKTest)
}

// keepAliveSDKTest runs in the generated SDK module, in the SDK's own
// package, where it reaches the pool. The tests on the shared pool run in
// the order the file has them: the pool is one per package and its idle time
// only goes down.
const keepAliveSDKTest = `package sdk

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"example.com/schemas/sdk/go/fixture-nested-arrays-api/namespaces"
)

const keepAliveGridID = "0b9a4e1c-6f2d-4c1a-9b7e-2d5f8a3c1e40"

const keepAliveGrid = "{\"data\":{\"id\":\"" + keepAliveGridID + "\",\"labels\":[[\"a\"]],\"shades\":[],\"polygons\":[]},\"meta\":{\"requestId\":\"req-1\"}}"

// keepAliveServer answers each request with a grid and counts the
// connections clients open. With seconds above 0 it closes a connection
// that was idle for that long and states the time in Keep-Alive.
func keepAliveServer(t *testing.T, seconds int) (string, *atomic.Int32) {
	t.Helper()
	connections := &atomic.Int32{}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if seconds > 0 {
			w.Header().Set("Keep-Alive", fmt.Sprintf("timeout=%d", seconds))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, keepAliveGrid)
	}))
	if seconds > 0 {
		server.Config.IdleTimeout = time.Duration(seconds) * time.Second
	}
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	server.Start()
	t.Cleanup(server.Close)
	return server.URL, connections
}

func keepAliveClient(t *testing.T, config SDKConfig) *FixtureNestedArraysApiSDK {
	t.Helper()
	client, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// replaceLabels sends a PUT with a body, a request net/http does not send
// again by itself when its connection fails.
func replaceLabels(client *FixtureNestedArraysApiSDK) error {
	_, err := client.GridNamespace.ReplaceLabels(context.Background(), keepAliveGridID, namespaces.GridReplaceLabelsInput{
		Labels: [][]string{{"a"}},
	})
	return err
}

func mustReplaceLabels(t *testing.T, client *FixtureNestedArraysApiSDK) {
	t.Helper()
	if err := replaceLabels(client); err != nil {
		t.Fatal(err)
	}
}

// stating is a response of the given HTTP version with the given Keep-Alive
// header lines.
func stating(protoMajor int, lines ...string) *http.Response {
	header := http.Header{}
	for _, line := range lines {
		header.Add("Keep-Alive", line)
	}
	return &http.Response{ProtoMajor: protoMajor, Header: header}
}

// idleOf is how long the pool keeps an idle connection now.
func idleOf(pool *keepAlivePool) time.Duration {
	return time.Duration(pool.idle.Load())
}

func TestKeepAliveTimeoutReadsTheTimeoutParameter(t *testing.T) {
	for _, tc := range []struct {
		lines []string
		want  time.Duration
		ok    bool
	}{
		{[]string{"timeout=60"}, 60 * time.Second, true},
		{[]string{"timeout=60, max=100"}, 60 * time.Second, true},
		{[]string{"max=100, timeout=5"}, 5 * time.Second, true},
		{[]string{"timeout=\"60\""}, 60 * time.Second, true},
		{[]string{" Timeout = 60 "}, 60 * time.Second, true},
		{[]string{"max=100", "timeout=7"}, 7 * time.Second, true},
		{[]string{"timeout=1"}, time.Second, true},
		// A time no server means is read as an hour.
		{[]string{"timeout=99999999"}, time.Hour, true},
		{nil, 0, false},
		{[]string{""}, 0, false},
		{[]string{"max=100"}, 0, false},
		{[]string{"timeout=0"}, 0, false},
		{[]string{"timeout=-5"}, 0, false},
		{[]string{"timeout=soon"}, 0, false},
		{[]string{"timeout=1.5"}, 0, false},
		{[]string{"timeout"}, 0, false},
		{[]string{"timeout="}, 0, false},
	} {
		got, ok := keepAliveTimeout(stating(1, tc.lines...).Header)
		if got != tc.want || ok != tc.ok {
			t.Errorf("keepAliveTimeout(%q) = %v, %v, want %v, %v", tc.lines, got, ok, tc.want, tc.ok)
		}
	}
}

func TestThePoolKeepsHalfOfTheStatedTimeAndThirtySecondsAtMost(t *testing.T) {
	if DefaultIdleConnTimeout != 30*time.Second {
		t.Fatalf("DefaultIdleConnTimeout = %v, want 30s", DefaultIdleConnTimeout)
	}
	for _, tc := range []struct {
		stated string
		want   time.Duration
	}{
		{"timeout=1", 500 * time.Millisecond},
		{"timeout=5", 2500 * time.Millisecond},
		{"timeout=10", 5 * time.Second},
		{"timeout=59", 29500 * time.Millisecond},
		{"timeout=60", 30 * time.Second},
		{"timeout=61", 30 * time.Second},
		{"timeout=620", 30 * time.Second},
		{"timeout=99999999", 30 * time.Second},
	} {
		pool := newKeepAlivePool()
		first := pool.transport.Load()
		if idleOf(pool) != DefaultIdleConnTimeout || first.IdleConnTimeout != DefaultIdleConnTimeout {
			t.Fatalf("a new pool keeps an idle connection for %v, its transport for %v, want %v", idleOf(pool), first.IdleConnTimeout, DefaultIdleConnTimeout)
		}
		pool.follow(stating(1, tc.stated))
		if got := idleOf(pool); got != tc.want {
			t.Errorf("%s: the pool keeps an idle connection for %v, want %v", tc.stated, got, tc.want)
		}
		if got := pool.transport.Load().IdleConnTimeout; got != tc.want {
			t.Errorf("%s: the transport keeps an idle connection for %v, want %v", tc.stated, got, tc.want)
		}
		if tc.want == DefaultIdleConnTimeout && pool.transport.Load() != first {
			t.Errorf("%s: the pool replaced its transport for no lower time", tc.stated)
		}
	}
}

func TestThePoolOnlyLowersItsIdleTime(t *testing.T) {
	pool := newKeepAlivePool()
	for _, step := range []struct {
		lines []string
		want  time.Duration
	}{
		{[]string{"timeout=20"}, 10 * time.Second},
		{[]string{"timeout=40"}, 10 * time.Second},
		{[]string{"timeout=620"}, 10 * time.Second},
		{nil, 10 * time.Second},
		{[]string{"timeout=soon"}, 10 * time.Second},
		{[]string{"timeout=4"}, 2 * time.Second},
		{[]string{"timeout=20"}, 2 * time.Second},
	} {
		pool.follow(stating(1, step.lines...))
		if got := idleOf(pool); got != step.want {
			t.Fatalf("after %q the pool keeps an idle connection for %v, want %v", step.lines, got, step.want)
		}
		if got := pool.transport.Load().IdleConnTimeout; got != step.want {
			t.Fatalf("after %q the transport keeps an idle connection for %v, want %v", step.lines, got, step.want)
		}
	}
}

// HTTP/2 has no Keep-Alive header, and ends an idle connection with GOAWAY.
func TestThePoolFollowsNoHTTP2Response(t *testing.T) {
	pool := newKeepAlivePool()
	pool.follow(stating(2, "timeout=4"))
	if got := idleOf(pool); got != DefaultIdleConnTimeout {
		t.Errorf("after an HTTP/2 response the pool keeps an idle connection for %v, want %v", got, DefaultIdleConnTimeout)
	}
	pool.follow(stating(1, "timeout=4"))
	if got := idleOf(pool); got != 2*time.Second {
		t.Errorf("after the same header on HTTP/1 the pool keeps an idle connection for %v, want 2s", got)
	}
}

func TestClientsWithNoTransportShareThePool(t *testing.T) {
	first := keepAliveClient(t, SDKConfig{BaseURL: "http://api.invalid"})
	second := keepAliveClient(t, SDKConfig{BaseURL: "http://api.invalid"})
	wrapped := keepAliveClient(t, SDKConfig{BaseURL: "http://api.invalid", Transport: SharedTransport()})
	for name, transport := range map[string]http.RoundTripper{
		"the first client":            first.client.httpClient.Transport,
		"the first client's streams":  first.client.streamClient.Transport,
		"the second client":           second.client.httpClient.Transport,
		"a client of SharedTransport": wrapped.client.httpClient.Transport,
	} {
		if transport != http.RoundTripper(sharedPool()) {
			t.Errorf("%s sends through %T, want the shared pool", name, transport)
		}
	}
}

// A Transport in SDKConfig is the caller's: the SDK sends through it, and
// neither it nor the shared pool follows what the server states.
func TestACallersTransportIsLeftAlone(t *testing.T) {
	url, connections := keepAliveServer(t, 1)
	own := &http.Transport{IdleConnTimeout: 90 * time.Second}
	t.Cleanup(own.CloseIdleConnections)
	shared := idleOf(sharedPool())

	client := keepAliveClient(t, SDKConfig{BaseURL: url, Transport: own})
	if client.client.httpClient.Transport != http.RoundTripper(own) {
		t.Fatalf("the client sends through %T, want the caller's transport", client.client.httpClient.Transport)
	}
	mustReplaceLabels(t, client)
	mustReplaceLabels(t, client)
	if own.IdleConnTimeout != 90*time.Second {
		t.Errorf("the caller's transport keeps an idle connection for %v, want its own 90s", own.IdleConnTimeout)
	}
	if got := connections.Load(); got != 1 {
		t.Errorf("connections = %d, want the caller's one connection used again", got)
	}
	if got := idleOf(sharedPool()); got != shared {
		t.Errorf("the shared pool keeps an idle connection for %v after a call on a caller's transport, want %v as before", got, shared)
	}
}

// stubTransport answers every request itself, as a test's stub of
// http.DefaultTransport does.
type stubTransport struct{ requests atomic.Int32 }

func (s *stubTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	s.requests.Add(1)
	return &http.Response{
		StatusCode: http.StatusOK,
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     http.Header{"Content-Type": {"application/json"}, "Keep-Alive": {"timeout=2"}},
		Body:       io.NopCloser(strings.NewReader(keepAliveGrid)),
		Request:    req,
	}, nil
}

// A process that replaced http.DefaultTransport keeps it for a client with
// no Transport, as before the pool.
func TestAReplacedDefaultTransportStillSendsTheRequests(t *testing.T) {
	shared := idleOf(sharedPool())
	original := http.DefaultTransport
	stub := &stubTransport{}
	http.DefaultTransport = stub
	t.Cleanup(func() { http.DefaultTransport = original })

	mustReplaceLabels(t, keepAliveClient(t, SDKConfig{BaseURL: "http://api.invalid"}))
	if got := stub.requests.Load(); got != 1 {
		t.Errorf("the replaced default transport sent %d requests, want 1", got)
	}
	if got := idleOf(sharedPool()); got != shared {
		t.Errorf("the shared pool keeps an idle connection for %v, want %v: it follows nothing a replaced transport answers", got, shared)
	}
}

func TestTheSharedPoolFollowsTheServer(t *testing.T) {
	const wait = 700 * time.Millisecond

	// A server that states nothing: the pool keeps the connection for
	// DefaultIdleConnTimeout, so a later request uses it again.
	silentURL, silentConnections := keepAliveServer(t, 0)
	silent := keepAliveClient(t, SDKConfig{BaseURL: silentURL})
	mustReplaceLabels(t, silent)
	time.Sleep(wait)
	mustReplaceLabels(t, silent)
	if got := silentConnections.Load(); got != 1 {
		t.Fatalf("connections to the silent server = %d, want 1", got)
	}
	if got := idleOf(sharedPool()); got != DefaultIdleConnTimeout {
		t.Fatalf("the shared pool keeps an idle connection for %v, want %v", got, DefaultIdleConnTimeout)
	}

	// A server that states 1 second: the pool moves to 500 ms. Clients made
	// at different times share the pool.
	statedURL, statedConnections := keepAliveServer(t, 1)
	mustReplaceLabels(t, keepAliveClient(t, SDKConfig{BaseURL: statedURL}))
	mustReplaceLabels(t, keepAliveClient(t, SDKConfig{BaseURL: statedURL}))
	mustReplaceLabels(t, keepAliveClient(t, SDKConfig{BaseURL: statedURL}))
	if got := statedConnections.Load(); got != 2 {
		t.Fatalf("connections before the wait = %d, want 2: one before the pool followed the header, and one the next requests used again", got)
	}
	if got := idleOf(sharedPool()); got != 500*time.Millisecond {
		t.Fatalf("the shared pool keeps an idle connection for %v, want 500ms", got)
	}
	time.Sleep(wait)
	mustReplaceLabels(t, keepAliveClient(t, SDKConfig{BaseURL: statedURL}))
	if got := statedConnections.Load(); got != 3 {
		t.Fatalf("connections after the wait = %d, want 3: the pool dropped the idle connection before the server's 1 second", got)
	}

	// A server that states a longer time does not raise it.
	longerURL, _ := keepAliveServer(t, 20)
	mustReplaceLabels(t, keepAliveClient(t, SDKConfig{BaseURL: longerURL}))
	if got := idleOf(sharedPool()); got != 500*time.Millisecond {
		t.Fatalf("the shared pool keeps an idle connection for %v after a server stated 20 seconds, want 500ms still", got)
	}
}

// The failure the pool prevents. Each server closes a connection that was
// idle for 1 second, and says so. Each client sends its next request about
// 1 second after the last answer, from 1 ms before the second to 1 ms after
// it, so a client that kept its connection writes the request while the
// server closes it. The pool dropped the connection at 500 ms, so every
// request goes on a new one.
func TestNoRequestFailsOnAConnectionTheServerCloses(t *testing.T) {
	const servers, requests = 100, 4
	var failed atomic.Int32
	var first sync.Once
	var firstErr error
	var wg sync.WaitGroup
	for i := range servers {
		url, _ := keepAliveServer(t, 1)
		client := keepAliveClient(t, SDKConfig{BaseURL: url})
		wait := time.Second + time.Duration(i-servers/2)*20*time.Microsecond
		wg.Add(1)
		go func() {
			defer wg.Done()
			for sent := 0; sent < requests; sent++ {
				if sent > 0 {
					time.Sleep(wait)
				}
				if err := replaceLabels(client); err != nil {
					failed.Add(1)
					first.Do(func() {
						firstErr = err
						// A failure on the network holds its cause in Body.
						var network *NetworkError
						if errors.As(err, &network) {
							firstErr = fmt.Errorf("%w: %s", err, network.Body)
						}
					})
				}
			}
		}()
	}
	wg.Wait()
	if got := failed.Load(); got > 0 {
		t.Fatalf("%d of %d requests failed, the first with: %v", got, servers*requests, firstErr)
	}
}
`
