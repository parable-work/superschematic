package servergen_test

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/testpaths"
)

// TestGoWiredCORSMethodsMerged verifies that Plan merges browser-facing wired
// route HTTP methods into CORSMethods (deduplicated and sorted) after wiring
// is planned, and leaves non-CORS and background entrypoints untouched.
func TestGoWiredCORSMethodsMerged(t *testing.T) {
	cases := []struct {
		name      string
		endpoints []apigen.EndpointInfo
		wiring    *apigen.DepsWiring
		cors      bool
		worker    bool
		want      []string
	}{
		{
			name:      "GET endpoint plus search",
			endpoints: []apigen.EndpointInfo{{Method: "GET", Path: "/api/items"}},
			wiring:    &apigen.DepsWiring{Search: true, SearchQueues: []string{"SearchIndexing"}},
			cors:      true,
			want:      []string{"GET"},
		},
		{
			name:      "POST endpoint plus search adds GET",
			endpoints: []apigen.EndpointInfo{{Method: "POST", Path: "/api/items"}},
			wiring:    &apigen.DepsWiring{Search: true, SearchQueues: []string{"SearchIndexing"}},
			cors:      true,
			want:      []string{"GET", "POST"},
		},
		{
			name:      "GET endpoint plus notifier inbox adds POST",
			endpoints: []apigen.EndpointInfo{{Method: "GET", Path: "/api/items"}},
			wiring:    &apigen.DepsWiring{Notifier: "NoticeWork"},
			cors:      true,
			want:      []string{"GET", "POST"},
		},
		{
			name:      "GET endpoint plus notifier and agents adds POST",
			endpoints: []apigen.EndpointInfo{{Method: "GET", Path: "/api/items"}},
			wiring:    &apigen.DepsWiring{Notifier: "NoticeWork", Agents: "AgentRunRequest"},
			cors:      true,
			want:      []string{"GET", "POST"},
		},
		{
			name:      "GET endpoint plus calendar adds DELETE and POST",
			endpoints: []apigen.EndpointInfo{{Method: "GET", Path: "/api/items"}},
			wiring:    &apigen.DepsWiring{Calendar: true},
			cors:      true,
			want:      []string{"DELETE", "GET", "POST"},
		},
		{
			name:      "grants only adds no wired methods",
			endpoints: []apigen.EndpointInfo{{Method: "PUT", Path: "/api/items"}},
			wiring:    &apigen.DepsWiring{Grants: true},
			cors:      true,
			want:      []string{"PUT"},
		},
		{
			name:      "CORS disabled keeps CORSMethods empty",
			endpoints: []apigen.EndpointInfo{{Method: "GET", Path: "/api/items"}},
			wiring:    &apigen.DepsWiring{Notifier: "NoticeWork", Calendar: true, Search: true},
			cors:      false,
			want:      nil,
		},
		{
			name:      "worker entrypoint keeps CORS disabled",
			endpoints: []apigen.EndpointInfo{{Method: "GET", Path: "/api/items"}},
			wiring:    &apigen.DepsWiring{Notifier: "NoticeWork", Calendar: true, Search: true},
			cors:      true,
			worker:    true,
			want:      nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repoRoot := testpaths.TempDir(t)
			in := goWiringInput(repoRoot)
			in.APIs[0].CORS = tc.cors
			in.APIs[0].Output.Endpoints = tc.endpoints
			in.APIs[0].Output.Deps.Wiring = tc.wiring
			if tc.worker {
				in.Server = "workflow-notify"
				in.Dir = filepath.Join(filepath.Dir(in.Dir), in.Server)
				in.Worker = &servergen.WorkerInput{Name: "Notify"}
			}
			s, err := servergen.Plan(in)
			if err != nil {
				t.Fatalf("Plan: %v", err)
			}
			got := s.APIs[0].CORSMethods
			if !slices.Equal(got, tc.want) {
				t.Errorf("CORSMethods = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestGoServerWiredCORSAndIdentityGeneration checks main.go and cors.go for
// servers with wired routes across site CORS, Identity trustedOrigins, and
// both together.
func TestGoServerWiredCORSAndIdentityGeneration(t *testing.T) {
	t.Run("wired plus site CORS without identity", func(t *testing.T) {
		repoRoot := testpaths.TempDir(t)
		in := goWiringInput(repoRoot)
		in.APIs[0].CORS = true
		in.APIs[0].Output.Endpoints = []apigen.EndpointInfo{{Method: "GET", Path: "/api/tasks/{id}"}}

		s, err := servergen.Plan(in)
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		if err := servergen.Write(s, in.Dir); err != nil {
			t.Fatalf("Write: %v", err)
		}
		mainSrc := mustParseGoFile(t, filepath.Join(in.Dir, servergen.MainFile))
		corsSrc := mustParseGoFile(t, filepath.Join(in.Dir, servergen.CORSFile))

		for _, want := range []string{
			"fixtureWorkflowApiWiredCORS := fixtureworkflowapi.CORSRoutes(fixtureWorkflowApiDeps, fixtureWorkflowApiWiring)",
			"{Policy: fixtureWorkflowApiCORS, Match: corsRoutes(fixtureWorkflowApiRouter, fixtureWorkflowApiWiredCORS)}",
		} {
			if !strings.Contains(mainSrc, want) {
				t.Errorf("main.go missing %q:\n%s", want, mainSrc)
			}
		}
		if strings.Contains(mainSrc, "wiredIdentityCORS") {
			t.Errorf("main.go unexpectedly emitted wiredIdentityCORS for non-identity API:\n%s", mainSrc)
		}
		for _, want := range []string{
			`methods: []string{"DELETE", "GET", "POST"}`,
			`func corsRoutes(router *chi.Mux, extra ...func(method, path string) bool) func(method, path string) bool`,
		} {
			if !strings.Contains(corsSrc, want) {
				t.Errorf("cors.go missing %q:\n%s", want, corsSrc)
			}
		}
	})

	t.Run("wired plus identity without site CORS", func(t *testing.T) {
		repoRoot := testpaths.TempDir(t)
		in := goWiringInput(repoRoot)
		in.APIs[0].CORS = false
		in.APIs[0].Output.Auth.Identity = true

		s, err := servergen.Plan(in)
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		if err := servergen.Write(s, in.Dir); err != nil {
			t.Fatalf("Write: %v", err)
		}
		mainSrc := mustParseGoFile(t, filepath.Join(in.Dir, servergen.MainFile))
		if _, err := os.Stat(filepath.Join(in.Dir, servergen.CORSFile)); !os.IsNotExist(err) {
			t.Errorf("expected no cors.go when no site calls API, stat err = %v", err)
		}
		for _, want := range []string{
			"fixtureWorkflowApiWiredCORS := fixtureworkflowapi.CORSRoutes(fixtureWorkflowApiDeps, fixtureWorkflowApiWiring)",
			"fixtureWorkflowApiWired = wiredIdentityCORS(fixtureWorkflowApiWired, fixtureWorkflowApiWiredCORS, fixtureWorkflowApiIdentity.CORS())",
			"func wiredIdentityCORS(routes *chi.Mux, browser func(method, path string) bool, corsMiddleware func(http.Handler) http.Handler) *chi.Mux",
		} {
			if !strings.Contains(mainSrc, want) {
				t.Errorf("main.go missing %q:\n%s", want, mainSrc)
			}
		}
	})

	t.Run("wired plus identity plus site CORS", func(t *testing.T) {
		repoRoot := testpaths.TempDir(t)
		in := goWiringInput(repoRoot)
		in.APIs[0].CORS = true
		in.APIs[0].Output.Auth.Identity = true
		in.APIs[0].Output.Endpoints = []apigen.EndpointInfo{{Method: "GET", Path: "/api/tasks/{id}"}}

		s, err := servergen.Plan(in)
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		if err := servergen.Write(s, in.Dir); err != nil {
			t.Fatalf("Write: %v", err)
		}
		mainSrc := mustParseGoFile(t, filepath.Join(in.Dir, servergen.MainFile))
		corsSrc := mustParseGoFile(t, filepath.Join(in.Dir, servergen.CORSFile))
		for _, want := range []string{
			"fixtureWorkflowApiWiredCORS := fixtureworkflowapi.CORSRoutes(fixtureWorkflowApiDeps, fixtureWorkflowApiWiring)",
			"fixtureWorkflowApiWired = wiredIdentityCORS(fixtureWorkflowApiWired, fixtureWorkflowApiWiredCORS, fixtureWorkflowApiIdentity.CORS())",
			"{Policy: fixtureWorkflowApiCORS, Match: corsRoutes(fixtureWorkflowApiRouter, fixtureWorkflowApiWiredCORS)}",
			"func wiredIdentityCORS(",
		} {
			if !strings.Contains(mainSrc, want) {
				t.Errorf("main.go missing %q:\n%s", want, mainSrc)
			}
		}
		if strings.Count(mainSrc, "fixtureworkflowapi.CORSRoutes(") != 1 {
			t.Errorf("expected CORSRoutes to be built once and shared, got:\n%s", mainSrc)
		}
		if !strings.Contains(corsSrc, `methods: []string{"DELETE", "GET", "POST"}`) {
			t.Errorf("cors.go missing merged methods:\n%s", corsSrc)
		}
	})
}

func mustParseGoFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if _, err := parser.ParseFile(token.NewFileSet(), filepath.Base(path), raw, parser.AllErrors); err != nil {
		t.Fatalf("parse %s: %v\n%s", path, err, raw)
	}
	return string(raw)
}
