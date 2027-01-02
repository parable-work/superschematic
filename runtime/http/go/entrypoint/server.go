package entrypoint

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/parable-work/superschematic/runtime/http/go/middleware"
	"go.uber.org/zap"
)

// ShutdownTimeout is the grace period shared by requests and stream drains.
const ShutdownTimeout = 10 * time.Second

// Address is the listen address for a server or an app.
func Address() string {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	return net.JoinHostPort("", port)
}

// Dependency is one of the services checked by /readyz.
type Dependency struct {
	Name  string
	Check func(context.Context) error
}

// Server owns readiness and shutdown for one generated HTTP server.
type Server struct {
	Logger       *zap.Logger
	Dependencies []Dependency
	draining     atomic.Bool
}

// Handler installs request IDs and panic recovery around both probes and
// API calls. The caller can still wrap the combined handler in middleware.
func (s *Server) Handler(route http.Handler) http.Handler {
	return chimiddleware.RequestID(chimiddleware.Recoverer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
		case "/readyz":
			if s.draining.Load() {
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "draining"})
				return
			}
			if failed := s.unavailable(r.Context()); len(failed) > 0 {
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "unavailable", "unavailable": failed})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"status": "ready"})
		default:
			route.ServeHTTP(w, r)
		}
	})))
}

// Give all probes one deadline and preserve declaration order in the response.
func (s *Server) unavailable(parent context.Context) []string {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	results := make([]error, len(s.Dependencies))
	var checks sync.WaitGroup
	for i, dep := range s.Dependencies {
		checks.Go(func() { results[i] = dep.Check(ctx) })
	}
	checks.Wait()
	var failed []string
	for i, err := range results {
		if err != nil {
			name := s.Dependencies[i].Name
			s.Logger.Warn("not ready", zap.String("dependency", name), zap.Error(err))
			failed = append(failed, name)
		}
	}
	return failed
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// Serve listens until ctx ends and gives in-flight requests time to finish.
// An idle connection may stay open until the client closes it.
func (s *Server) Serve(ctx context.Context, handler http.Handler) error {
	server := &http.Server{
		Addr:              Address(),
		Handler:           middleware.KeepAliveHint(handler),
		ReadHeaderTimeout: 10 * time.Second,
	}
	listener, err := net.Listen("tcp", server.Addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", server.Addr, err)
	}
	return s.serve(ctx, server, listener, ShutdownTimeout)
}

func (s *Server) serve(ctx context.Context, server *http.Server, listener net.Listener, grace time.Duration) error {
	errc := make(chan error, 1)
	s.Logger.Info("listening", zap.String("addr", server.Addr))
	go func() { errc <- server.Serve(listener) }()
	select {
	case err := <-errc:
		return fmt.Errorf("listen on %s: %w", server.Addr, err)
	case <-ctx.Done():
	}
	s.draining.Store(true)
	s.Logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		// Closing active connections cancels their request contexts before
		// generated defers start waiting for database leases to return.
		return fmt.Errorf("shut down: %w", errors.Join(err, server.Close()))
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	s.Logger.Info("stopped")
	return nil
}
