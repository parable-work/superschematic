package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/parable-work/superschematic/runtime/http/go/requestctx"
)

// TestMountLogsAnInternalErrorOnceWithItsRequest (#1170): a tool's
// unexpected failure is answered as -32603 with nothing of it on the
// wire, and written once on the request's logger at error level, as the
// runtime writes the error behind a 500, with the request id, the MCP
// method and the tool, as the endpoint's other runtimes log it, though
// the server sets no Log of its own.
func TestMountLogsAnInternalErrorOnceWithItsRequest(t *testing.T) {
	handler, err := Mount{API: "items-api", Version: "1.0.0", Routes: http.NotFoundHandler()}.Handler(EndpointOptions{Tools: []ServedTool{{
		Tool: Tool{Name: "explode", InputSchema: json.RawMessage(`{"type":"object"}`)},
		Call: func(context.Context, map[string]any) (any, *ServedProblem, error) {
			return nil, nil, errors.New("the pool is closed")
		},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	core, logs := observer.New(zapcore.DebugLevel)
	req := httptest.NewRequest(http.MethodPost, Path, strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"explode","arguments":{}}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req = req.WithContext(requestctx.ContextWithLogger(req.Context(), zap.New(core)))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	body := w.Body.String()
	if !strings.Contains(body, `"code":-32603`) || strings.Contains(body, "pool is closed") {
		t.Fatalf("answered %s, want -32603 with no cause", body)
	}
	entries := logs.All()
	if len(entries) != 1 {
		t.Fatalf("logged %d entries, want 1: %+v", len(entries), entries)
	}
	entry := entries[0]
	if entry.Level != zapcore.ErrorLevel || entry.Message != "internal error" {
		t.Fatalf("logged %s %q, want error %q", entry.Level, entry.Message, "internal error")
	}
	fields := entry.ContextMap()
	if fields["requestId"] == "" || fields["requestId"] == nil {
		t.Errorf("logged no requestId: %v", fields)
	}
	if fields["mcpMethod"] != "tools/call" || fields["tool"] != "explode" || fields["error"] != "the pool is closed" {
		t.Errorf("logged %v", fields)
	}
	raw, _ := json.Marshal(fields)
	t.Logf("logged %s", raw)
}
