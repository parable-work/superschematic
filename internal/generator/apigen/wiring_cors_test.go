package apigen_test

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/naming"
)

// TestWiringCORSRoutesGeneration checks that wiring.go registers explicit
// HTTP methods and paths on Routes and generates CORSRoutes covering only
// browser-facing wired routes across every DepsWiring combination.
func TestWiringCORSRoutesGeneration(t *testing.T) {
	cases := []struct {
		name           string
		wiring         *apigen.DepsWiring
		wantRoutes     []string
		wantCORSRoutes []string
		forbidInCORS   []string
		expectNoRoutes bool
	}{
		{
			name: "full wiring",
			wiring: &apigen.DepsWiring{
				Notifier:     "NoticeWork",
				Agents:       "AgentRunRequest",
				Inbound:      true,
				RunRequests:  "RunRequest",
				Calendar:     true,
				Search:       true,
				SearchQueues: []string{"SearchIndexing"},
				Grants:       true,
			},
			wantRoutes: []string{
				`r.With(auth).Method(http.MethodGet, inbox, notifier)`,
				`r.With(auth).Method(http.MethodPost, inbox+"/{id}/read", notifier)`,
				`r.With(auth).Method(http.MethodPost, inbox+"/{id}/ack", notifier)`,
				`r.Method(http.MethodPost, relay+"/{slot}/inbound", notifier)`,
				`r.Method(http.MethodPost, relay+"/{slot}/status", notifier)`,
				`r.With(auth).Method(http.MethodPost, agentPath+"/approvals/{id}/approve", agentRoutes)`,
				`r.With(auth).Method(http.MethodPost, agentPath+"/approvals/{id}/deny", agentRoutes)`,
				`r.With(auth).Method(http.MethodPost, agentPath+"/runs/{id}/steer", agentRoutes)`,
				`r.With(auth).Method(http.MethodGet, agentPath+"/runs/{id}/activity", agentRoutes)`,
				`r.Method(http.MethodPost, agentPath+"/turn", agentRoutes)`,
				`r.Method(http.MethodGet, agentPath+"/task", agentRoutes)`,
				`r.With(auth).Method(http.MethodGet, calendarPath, calendarRoutes)`,
				`r.With(auth).Method(http.MethodPost, calendarPath+"/feeds", calendarRoutes)`,
				`r.With(auth).Method(http.MethodPost, calendarPath+"/feeds/{id}/rotate", calendarRoutes)`,
				`r.With(auth).Method(http.MethodDelete, calendarPath+"/feeds/{id}", calendarRoutes)`,
				`r.Method(http.MethodGet, calendarPath+"/feed/{token}", calendarRoutes)`,
				`r.With(auth).Method(http.MethodGet, pathOr(search.Base, "/api/search"), crosstable.SearchRoutes(search))`,
			},
			wantCORSRoutes: []string{
				`func CORSRoutes(deps Deps, wiring Wiring) func(method, path string) bool`,
				`r.Method(http.MethodGet, inbox, noop)`,
				`r.Method(http.MethodPost, inbox+"/{id}/read", noop)`,
				`r.Method(http.MethodPost, inbox+"/{id}/ack", noop)`,
				`r.Method(http.MethodPost, agentPath+"/approvals/{id}/approve", noop)`,
				`r.Method(http.MethodPost, agentPath+"/approvals/{id}/deny", noop)`,
				`r.Method(http.MethodPost, agentPath+"/runs/{id}/steer", noop)`,
				`r.Method(http.MethodGet, agentPath+"/runs/{id}/activity", noop)`,
				`r.Method(http.MethodGet, calendarPath, noop)`,
				`r.Method(http.MethodGet, calendarPath+"/feed/{token}", noop)`,
				`r.Method(http.MethodPost, calendarPath+"/feeds", noop)`,
				`r.Method(http.MethodPost, calendarPath+"/feeds/{id}/rotate", noop)`,
				`r.Method(http.MethodDelete, calendarPath+"/feeds/{id}", noop)`,
				`r.Method(http.MethodGet, pathOr(wiring.Search.Base, "/api/search"), noop)`,
			},
			forbidInCORS: []string{
				"DefaultRelayPath",
				"/inbound",
				"/status",
				"/turn",
				"/task",
				`"/steer"`,
				"/mcp",
				"/credential",
				"/finish",
				"/gate",
				"/suspend",
			},
		},
		{
			name:   "notifier only",
			wiring: &apigen.DepsWiring{Notifier: "NoticeWork"},
			wantCORSRoutes: []string{
				`r.Method(http.MethodGet, inbox, noop)`,
				`r.Method(http.MethodPost, inbox+"/{id}/read", noop)`,
				`r.Method(http.MethodPost, inbox+"/{id}/ack", noop)`,
			},
			forbidInCORS: []string{
				"DefaultRelayPath",
				"/inbound",
				"/status",
				"/approvals/",
				"/api/calendar",
				"/api/search",
			},
		},
		{
			name:   "calendar only",
			wiring: &apigen.DepsWiring{Calendar: true},
			wantCORSRoutes: []string{
				`r.Method(http.MethodGet, calendarPath, noop)`,
				`r.Method(http.MethodGet, calendarPath+"/feed/{token}", noop)`,
				`r.Method(http.MethodPost, calendarPath+"/feeds", noop)`,
				`r.Method(http.MethodPost, calendarPath+"/feeds/{id}/rotate", noop)`,
				`r.Method(http.MethodDelete, calendarPath+"/feeds/{id}", noop)`,
			},
			forbidInCORS: []string{
				"DefaultInboxPath",
				"/approvals/",
				"/api/search",
			},
		},
		{
			name:   "search only",
			wiring: &apigen.DepsWiring{Search: true, SearchQueues: []string{"SearchIndexing"}},
			wantCORSRoutes: []string{
				`r.Method(http.MethodGet, pathOr(wiring.Search.Base, "/api/search"), noop)`,
			},
			forbidInCORS: []string{
				"DefaultInboxPath",
				"/approvals/",
				"/api/calendar",
			},
		},
		{
			name:           "grants only serves no routes",
			wiring:         &apigen.DepsWiring{Grants: true},
			expectNoRoutes: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := generateFixtureAPI(t)
			if err := out.SetDeps(apigen.DepsInfo{
				Database:  "fixture-db",
				ORMModule: naming.Default().GoORMModule("fixture-db"),
				Wiring:    tc.wiring,
			}); err != nil {
				t.Fatalf("SetDeps: %v", err)
			}
			dir := t.TempDir()
			if err := apigen.WriteAPI(out, dir); err != nil {
				t.Fatalf("WriteAPI: %v", err)
			}
			raw, err := os.ReadFile(filepath.Join(dir, "wiring.go"))
			if err != nil {
				t.Fatalf("read wiring.go: %v", err)
			}
			src := string(raw)
			if _, err := parser.ParseFile(token.NewFileSet(), "wiring.go", raw, parser.AllErrors); err != nil {
				t.Fatalf("wiring.go failed to parse: %v\n%s", err, src)
			}
			if tc.expectNoRoutes {
				if strings.Contains(src, "func Routes(") || strings.Contains(src, "func CORSRoutes(") {
					t.Fatalf("grants-only wiring unexpectedly emitted Routes or CORSRoutes:\n%s", src)
				}
				return
			}
			if strings.Contains(src, ".Handle(") {
				t.Errorf("wiring.go still uses wildcard .Handle(:\n%s", src)
			}
			for _, want := range tc.wantRoutes {
				if !strings.Contains(src, want) {
					t.Errorf("wiring.go missing route registration %q:\n%s", want, src)
				}
			}
			idx := strings.Index(src, "func CORSRoutes(")
			if idx < 0 {
				t.Fatalf("wiring.go missing func CORSRoutes:\n%s", src)
			}
			corsBody := src[idx:]
			if end := strings.Index(corsBody, "\n// pathOr "); end > 0 {
				corsBody = corsBody[:end]
			}
			for _, want := range tc.wantCORSRoutes {
				if !strings.Contains(corsBody, want) {
					t.Errorf("CORSRoutes missing %q:\n%s", want, corsBody)
				}
			}
			for _, forbid := range tc.forbidInCORS {
				if strings.Contains(corsBody, forbid) {
					t.Errorf("CORSRoutes must not match %q:\n%s", forbid, corsBody)
				}
			}
		})
	}
}
