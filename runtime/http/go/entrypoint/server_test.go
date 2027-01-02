package entrypoint

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.uber.org/zap"
)

func TestProbesRunConcurrentlyInDeclarationOrder(t *testing.T) {
	started := make(chan struct{})
	s := Server{Logger: zap.NewNop(), Dependencies: []Dependency{
		{Name: "a", Check: func(ctx context.Context) error {
			select {
			case <-started:
				return errors.New("offline")
			case <-ctx.Done():
				t.Error("second check did not run concurrently")
				return ctx.Err()
			}
		}},
		{Name: "b", Check: func(context.Context) error {
			close(started)
			return errors.New("offline")
		}},
	}}
	handler := s.Handler(http.NotFoundHandler())
	probe := func(path string, code int, body string) {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != code || rec.Body.String() != body+"\n" {
			t.Errorf("%s got %d %q", path, rec.Code, rec.Body.String())
		}
	}
	probe("/readyz", 503, "{\"status\":\"unavailable\",\"unavailable\":[\"a\",\"b\"]}")
	s.draining.Store(true)
	probe("/readyz", 503, "{\"status\":\"draining\"}")
	probe("/healthz", 200, "{\"status\":\"ok\"}")
	probe("/route", 404, "404 page not found")
}

func TestExpiredGraceReleasesBlockedRequest(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	released := make(chan struct{})
	server := &http.Server{
		ReadHeaderTimeout: time.Second,
		Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			cancel()
			<-r.Context().Done()
			close(released)
		}),
	}
	defer server.Close()
	s := Server{Logger: zap.NewNop()}
	stopped := make(chan error, 1)
	go func() { stopped <- s.serve(ctx, server, listener, 25*time.Millisecond) }()
	client := http.Client{Timeout: 5 * time.Second}
	if resp, err := client.Get("http://" + listener.Addr().String()); err == nil {
		_ = resp.Body.Close()
		t.Fatal("blocked request received a normal response")
	}
	select {
	case err := <-stopped:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected graceful shutdown to time out, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown did not return")
	}
	select {
	case <-released:
	case <-time.After(3 * time.Second):
		t.Fatal("handler retained request after shutdown")
	}
}
