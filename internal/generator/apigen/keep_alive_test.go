package apigen_test

// keepAliveAPIServerTest runs in the generated API module, beside
// nestedArraysAPIServerTest (TestNestedArraysAPIServesNestedJSON). The
// routes RegisterRoutes registers state the idle timeout of the http.Server
// that serves them in the Keep-Alive header of each HTTP/1 response, an
// error's among them, whatever main built the server; a server with no idle
// timeout states nothing.
const keepAliveAPIServerTest = `package fixturenestedarraysapi_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	api "example.com/schemas/api/fixture-nested-arrays-api"
	types "example.com/schemas/types/go/fixture-nested-arrays-api"
)

// keepAliveOf serves the generated routes on a server with the given idle
// timeout and returns the Keep-Alive header of the answer to a GET of path.
func keepAliveOf(t *testing.T, idleTimeout time.Duration, path string, status int) string {
	t.Helper()
	router := chi.NewRouter()
	if err := api.RegisterRoutes(router, api.Config{
		Logger:          zap.NewNop(),
		Implementations: api.Implementations{Grid: &grids{saved: &types.SaveGridInput{}}},
	}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(router)
	server.Config.IdleTimeout = idleTimeout
	server.Start()
	t.Cleanup(server.Close)

	resp, err := server.Client().Get(server.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != status {
		t.Fatalf("GET %s: status = %d, want %d", path, resp.StatusCode, status)
	}
	return resp.Header.Get("Keep-Alive")
}

func TestTheRoutesStateTheServersIdleTimeout(t *testing.T) {
	const labels = "/api/grids/" + gridID + "/labels"
	if got := keepAliveOf(t, 60*time.Second, labels, http.StatusOK); got != "timeout=60" {
		t.Errorf("Keep-Alive = %q on a server with a 60-second idle timeout, want timeout=60", got)
	}
	if got := keepAliveOf(t, 620*time.Second, labels, http.StatusOK); got != "timeout=620" {
		t.Errorf("Keep-Alive = %q on a server with a 620-second idle timeout, want timeout=620", got)
	}
	if got := keepAliveOf(t, 60*time.Second, "/api/nowhere", http.StatusNotFound); got != "timeout=60" {
		t.Errorf("Keep-Alive = %q on a 404, want timeout=60", got)
	}
	if got := keepAliveOf(t, 0, labels, http.StatusOK); got != "" {
		t.Errorf("Keep-Alive = %q on a server with no idle timeout, want none", got)
	}
}
`
