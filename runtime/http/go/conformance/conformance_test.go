package conformance_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/runtime/http/go/conformance"
)

func TestSeamGuardEmitsImplBugOnEarlyExitAndPanic(t *testing.T) {
	sink := conformance.NewMemorySink()
	ctx := conformance.WithRequest(context.Background(), sink, "test-api", "req-bug-1")

	// Early return without calling guard.Record -> must emit ImplBug.
	func() {
		g := conformance.Arm(ctx, "auth_gate")
		defer g.Close()
		// Deliberate early return without recording.
	}()

	steps := sink.Steps()
	if len(steps) != 1 {
		t.Fatalf("expected 1 step, got %d", len(steps))
	}
	bug, ok := steps[0].Action.(conformance.ImplBugAction)
	if !ok {
		t.Fatalf("expected ImplBugAction, got %T", steps[0].Action)
	}
	if bug.Seam != "auth_gate" {
		t.Errorf("expected seam auth_gate, got %q", bug.Seam)
	}

	// Panic without calling guard.Record -> must emit ImplBug.
	func() {
		defer func() { _ = recover() }()
		g := conformance.Arm(ctx, "tenant_resolve")
		defer g.Close()
		panic("unexpected failure")
	}()

	steps = sink.Steps()
	if len(steps) != 2 {
		t.Fatalf("expected 2 steps after panic, got %d", len(steps))
	}
	bug2, ok := steps[1].Action.(conformance.ImplBugAction)
	if !ok || bug2.Seam != "tenant_resolve" {
		t.Fatalf("expected ImplBugAction for tenant_resolve, got %#v", steps[1].Action)
	}
}

func TestDisabledModeZeroAllocsAndNoIO(t *testing.T) {
	t.Setenv(conformance.EnvVar, "")
	sink, err := conformance.SinkFromEnv()
	if err != nil {
		t.Fatalf("SinkFromEnv unexpected error: %v", err)
	}
	if sink != nil {
		t.Fatalf("expected nil sink when env var is unset")
	}

	ctx := context.Background()
	allocs := testing.AllocsPerRun(100, func() {
		g := conformance.Arm(ctx, "auth_gate")
		g.Close()
	})
	if allocs != 0 {
		t.Errorf("expected 0 allocations when disabled, got %v", allocs)
	}
}

func TestFileSinkFromEnvAndMiddleware(t *testing.T) {
	tracePath := filepath.Join(t.TempDir(), "trace.ndjson")
	t.Setenv(conformance.EnvVar, tracePath)

	sink, err := conformance.SinkFromEnv()
	if err != nil {
		t.Fatalf("SinkFromEnv: %v", err)
	}
	if sink == nil {
		t.Fatal("expected non-nil FileSink")
	}
	defer func() { _ = sink.Close() }()

	mw := conformance.Middleware("orders-api", sink)
	handler := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conformance.SetActor(r.Context(), "alice@example.com", conformance.ActorKindUser, "")
		conformance.SetResolvedTenant(r.Context(), "tenant-1")
		conformance.SetAuthVerdict(r.Context(), conformance.AuthVerdictAllow)
		g := conformance.Arm(r.Context(), "auth_gate")
		defer g.Close()
		g.Record(conformance.AuthCheckAction{
			Type:                "AuthCheck",
			Route:               "GET /api/orders",
			RequiredPermissions: []string{"orders.read"},
			GrantedPermissions:  []string{"orders.read"},
			Verdict:             conformance.VerdictAllow,
		})
		conformance.ObserveErrorWriter(w, http.StatusForbidden, "forbidden")
		w.WriteHeader(http.StatusForbidden)
	}))

	req := httptest.NewRequest(http.MethodGet, "/api/orders", nil)
	req.Header.Set("Authorization", "Bearer super-secret-token-xyz")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	_ = sink.Close()
	raw, err := os.ReadFile(tracePath)
	if err != nil {
		t.Fatalf("reading trace file: %v", err)
	}
	text := string(raw)
	if strings.Contains(text, "alice@example.com") || strings.Contains(text, "super-secret-token-xyz") {
		t.Fatalf("trace leaked raw principal or bearer token:\n%s", text)
	}
	if !strings.Contains(text, `"type":"AuthCheck"`) || !strings.Contains(text, `"type":"ErrorEmit"`) {
		t.Fatalf("expected AuthCheck and ErrorEmit in trace:\n%s", text)
	}
}
