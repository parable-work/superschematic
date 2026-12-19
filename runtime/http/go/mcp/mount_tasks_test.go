package mcp_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/parable-work/superschematic/runtime/http/go/mcp"
)

// TestMountAnswersATaskBesideAServedTool (#1268): an endpoint that serves
// tools beside its routes' (EndpointOptions.Tools) still answers a route's
// task tool's options itself, so a client that advertises the tasks
// extension is answered a task, a task-required tool is refused for one
// that does not, and the served tool runs at once either way.
func TestMountAnswersATaskBesideAServedTool(t *testing.T) {
	tools, err := mcp.ParseRouteTools(`[
		{"name":"export_run","title":"Export","description":"Exports.","inputSchema":{"type":"object"},"annotations":{},"_meta":{},"operation":"reports.export","method":"POST","path":"/api/export","arguments":[],"task":{"mode":"optional"}},
		{"name":"rebuild_index","title":"Rebuild","description":"Rebuilds.","inputSchema":{"type":"object"},"annotations":{},"_meta":{},"operation":"reports.rebuild","method":"POST","path":"/api/rebuild","arguments":[],"task":{"mode":"required"}}
	]`)
	if err != nil {
		t.Fatal(err)
	}
	d := sqliteDatabase(t)
	store := taskStore(t, d, d.open(t), mcp.SQLTaskStoreOptions{Tools: mcp.TaskConfigsOf(tools)})
	t.Cleanup(store.Close)
	routes := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ran": r.URL.Path})
	})
	handler, err := mcp.Mount{API: "reports", Version: "1.0.0", Tools: tools, Routes: routes}.Handler(mcp.EndpointOptions{
		Tasks: store,
		Tools: []mcp.ServedTool{{
			Tool: mcp.Tool{Name: "search", InputSchema: json.RawMessage(`{"type":"object"}`)},
			Call: func(context.Context, map[string]any) (any, *mcp.ServedProblem, error) {
				return map[string]any{"hits": 0}, nil, nil
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	call := func(tool string, withTasks bool) map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, modernMCPRequest(t, 1, "tools/call", map[string]any{"name": tool, "arguments": map[string]any{}}, withTasks))
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("tools/call of %s answered %d %s", tool, rec.Code, rec.Body.String())
		}
		result, _ := body["result"].(map[string]any)
		if result == nil {
			t.Fatalf("tools/call of %s answered %v", tool, body)
		}
		return result
	}
	for _, tool := range []string{"export_run", "rebuild_index"} {
		if result := call(tool, true); result["resultType"] != "task" || result["taskId"] == "" || result["status"] != mcp.TaskStatusWorking {
			t.Errorf("%s, for a client with the tasks extension, answered %v, want a task", tool, result)
		}
	}
	// Without the extension an optional task tool runs at once, and a
	// required one is refused.
	if result := call("export_run", false); result["resultType"] == "task" || result["isError"] == true {
		t.Errorf("export_run, for a client without the tasks extension, answered %v, want its result", result)
	} else if sc, _ := result["structuredContent"].(map[string]any); sc["ran"] != "/api/export" {
		t.Errorf("export_run's result = %v", result)
	}
	refused := call("rebuild_index", false)
	if sc, _ := refused["structuredContent"].(map[string]any); refused["isError"] != true || sc["code"] != "task_extension_required" {
		t.Errorf("rebuild_index, for a client without the tasks extension, answered %v, want task_extension_required", refused)
	}
	for _, withTasks := range []bool{true, false} {
		result := call("search", withTasks)
		if sc, _ := result["structuredContent"].(map[string]any); result["resultType"] == "task" || sc["hits"] != float64(0) {
			t.Errorf("the served tool (tasks extension: %v) answered %v, want its result at once", withTasks, result)
		}
	}
	if err := store.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
}
