package middleware_test

import (
	"bufio"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// keepAliveOf serves one request through KeepAliveHint on a real server with
// the given timeouts, and returns the Keep-Alive header of the response.
func keepAliveOf(t *testing.T, idle, read time.Duration) string {
	t.Helper()
	server := httptest.NewUnstartedServer(middleware.KeepAliveHint(okHandler()))
	server.Config.IdleTimeout = idle
	server.Config.ReadTimeout = read
	server.Start()
	defer server.Close()

	response, err := server.Client().Get(server.URL)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Equal(t, 1, response.ProtoMajor)
	return response.Header.Get(middleware.KeepAliveHeader)
}

func TestKeepAliveHintStatesTheServerIdleTimeout(t *testing.T) {
	assert.Equal(t, "timeout=60", keepAliveOf(t, 60*time.Second, 0))
	assert.Equal(t, "timeout=300", keepAliveOf(t, 300*time.Second, 5*time.Second))
}

func TestKeepAliveHintRoundsDownToWholeSeconds(t *testing.T) {
	assert.Equal(t, "timeout=2", keepAliveOf(t, 2900*time.Millisecond, 0))
}

// net/http closes an idle connection after ReadTimeout when IdleTimeout is
// zero, so that is the value a caller must stay below.
func TestKeepAliveHintUsesTheReadTimeoutWhenNoIdleTimeoutIsSet(t *testing.T) {
	assert.Equal(t, "timeout=15", keepAliveOf(t, 0, 15*time.Second))
}

func TestKeepAliveHintAddsNoHeaderWhenTheServerHasNoIdleTimeout(t *testing.T) {
	assert.Empty(t, keepAliveOf(t, 0, 0))
	assert.Empty(t, keepAliveOf(t, -1, 15*time.Second))
	assert.Empty(t, keepAliveOf(t, 900*time.Millisecond, 0))
}

// A handler that no http.Server runs, as a test's recorder runs one, has no
// idle timeout to state.
func TestKeepAliveHintAddsNoHeaderOutsideAServer(t *testing.T) {
	recorder := httptest.NewRecorder()
	middleware.KeepAliveHint(okHandler()).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/", nil))
	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.Empty(t, recorder.Header().Get(middleware.KeepAliveHeader))
}

// HTTP/2 forbids the header (RFC 9113 section 8.2.2).
func TestKeepAliveHintAddsNoHeaderOnHTTP2(t *testing.T) {
	server := httptest.NewUnstartedServer(middleware.KeepAliveHint(okHandler()))
	server.Config.IdleTimeout = 60 * time.Second
	server.EnableHTTP2 = true
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS12}
	server.StartTLS()
	defer server.Close()

	response, err := server.Client().Get(server.URL)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, 2, response.ProtoMajor)
	assert.Empty(t, response.Header.Get(middleware.KeepAliveHeader))
}

// Go's HTTP/2 server removes the header itself, so the test above passes
// without the protocol check in KeepAliveHint. This test gives the handler
// an HTTP/2 request directly, as a server that does not remove the header
// would.
func TestKeepAliveHintSetsNoHeaderForAnHTTP2Request(t *testing.T) {
	server := &http.Server{IdleTimeout: 60 * time.Second, ReadHeaderTimeout: time.Second}
	keepAlive := func(protoMajor int) string {
		request := httptest.NewRequest(http.MethodGet, "/", nil)
		request.ProtoMajor = protoMajor
		request = request.WithContext(context.WithValue(request.Context(), http.ServerContextKey, server))
		recorder := httptest.NewRecorder()
		middleware.KeepAliveHint(okHandler()).ServeHTTP(recorder, request)
		return recorder.Header().Get(middleware.KeepAliveHeader)
	}

	assert.Equal(t, "timeout=60", keepAlive(1))
	assert.Empty(t, keepAlive(2))
}

// The header is true: the server keeps an idle connection for the time it
// states, and closes it soon after. The test reads one response on a
// connection of its own and waits for the server to close it.
func TestTheServerClosesAnIdleConnectionAtTheTimeTheHeaderStates(t *testing.T) {
	for name, timeouts := range map[string]struct{ idle, read time.Duration }{
		"idle timeout": {idle: time.Second},
		"read timeout": {read: time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewUnstartedServer(middleware.KeepAliveHint(okHandler()))
			server.Config.IdleTimeout = timeouts.idle
			server.Config.ReadTimeout = timeouts.read
			server.Start()
			defer server.Close()

			conn, err := net.Dial("tcp", server.Listener.Addr().String())
			require.NoError(t, err)
			defer conn.Close()
			_, err = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: test\r\n\r\n")
			require.NoError(t, err)
			reader := bufio.NewReader(conn)
			response, err := http.ReadResponse(reader, nil)
			require.NoError(t, err)
			_, err = io.Copy(io.Discard, response.Body)
			require.NoError(t, err)
			require.Equal(t, "timeout=1", response.Header.Get(middleware.KeepAliveHeader))

			answered := time.Now()
			require.NoError(t, conn.SetReadDeadline(answered.Add(10*time.Second)))
			_, err = reader.ReadByte()
			require.ErrorIs(t, err, io.EOF, "the server closes the idle connection")
			idle := time.Since(answered)
			assert.GreaterOrEqual(t, idle, 900*time.Millisecond, "the connection stays open for the stated second")
			assert.Less(t, idle, 5*time.Second)
		})
	}
}
