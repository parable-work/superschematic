package generator

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

const (
	webhookEndpointsDB  = "fixture-webhook-endpoints-db"
	webhookEndpointsAPI = "fixture-webhook-endpoints-api"
)

// webhookEndpointsLoad loads one of the fixtures, whose configs change may
// edit.
func webhookEndpointsLoad(t *testing.T, name string, change func(db, api *schemaconfig.SchemaConfig)) (*ir.Schema, *schemaconfig.SchemaConfig) {
	t.Helper()
	load := func(name string) (*ir.Schema, *schemaconfig.SchemaConfig) {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, name))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		return schema, cfg
	}
	db, dbConfig := load(webhookEndpointsDB)
	api, apiConfig := load(webhookEndpointsAPI)
	if change != nil {
		change(dbConfig, apiConfig)
	}
	if name == webhookEndpointsDB {
		return db, dbConfig
	}
	return api, apiConfig
}

// webhookEndpointsOptions are a run's over the fixtures as change leaves
// them, writing below root.
func webhookEndpointsOptions(t *testing.T, root string, change func(db, api *schemaconfig.SchemaConfig)) Options {
	return Options{
		OutputRoot: root,
		Paths:      testpaths.Local(t),
		Naming:     naming.Default(),
		Clock:      codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
		LoadDependency: func(name string) (*ir.Schema, error) {
			schema, _ := webhookEndpointsLoad(t, name, change)
			return schema, nil
		},
		DependencyConfig: func(name string) (*schemaconfig.SchemaConfig, bool) {
			_, cfg := webhookEndpointsLoad(t, name, change)
			return cfg, true
		},
	}
}

// webhookEndpointsBuild builds the database and then the API of the webhook
// endpoints (#821), with their configs as change leaves them, and answers
// the root.
func webhookEndpointsBuild(t *testing.T, change func(db, api *schemaconfig.SchemaConfig)) (string, error) {
	t.Helper()
	root := testpaths.TempDir(t)
	for _, service := range []string{webhookEndpointsDB, webhookEndpointsAPI} {
		schema, cfg := webhookEndpointsLoad(t, service, change)
		if _, err := Run(schema, cfg, webhookEndpointsOptions(t, root, change)); err != nil {
			return root, err
		}
	}
	return root, nil
}

// TestWebhookEndpointsServedOrRefused: a server of a language that runs no
// webhook endpoints yet is refused, and so is any whose MCP endpoint is off,
// which records no event to send. Without its server the API builds: its
// types and its SDKs say what the endpoints take.
func TestWebhookEndpointsServedOrRefused(t *testing.T) {
	for _, tc := range []struct {
		name string
		api  map[string]any
		want string
	}{
		{"mcp off", map[string]any{"enabled": true, "language": APILanguageGo}, "schema fixture-webhook-endpoints-api: Webhooks declares @webhookEndpointOperations (#821), whose endpoints are sent the API's MCP events, and outputs.api.mcp is off, so its server records none; set outputs.api.mcp to true, or remove the set"},
		{"go", map[string]any{"enabled": true, "mcp": true, "language": APILanguageGo}, ""},
		{"rust", map[string]any{"enabled": true, "mcp": true, "language": APILanguageRust}, ""},
		{"typescript", map[string]any{"enabled": true, "mcp": true, "language": APILanguageTypeScript}, ""},
		{"no server", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			language, _ := tc.api["language"].(string)
			if tc.want == "" && language != "" && !webhookEndpointServers[language] {
				tc.want = fmt.Sprintf("schema fixture-webhook-endpoints-api: Webhooks declares @webhookEndpointOperations (#821), and a %s server does not serve webhook endpoints yet; remove the set, or turn outputs.api off to build the types and the SDKs alone", language)
			}
			change := func(_, api *schemaconfig.SchemaConfig) {
				delete(api.Outputs, "api")
				if tc.api != nil {
					api.Outputs["api"] = tc.api
				}
			}
			_, err := webhookEndpointsBuild(t, change)
			schema, cfg := webhookEndpointsLoad(t, webhookEndpointsAPI, change)
			checked := CheckPreflight(schema, cfg, webhookEndpointsOptions(t, t.TempDir(), change))
			for does, err := range map[string]error{"the build": err, "the check": checked} {
				switch {
				case tc.want == "" && err != nil:
					t.Errorf("%s refuses it: %v", does, err)
				case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
					t.Errorf("%s says %v, want %q", does, err, tc.want)
				}
			}
		})
	}
}

// The programs that call the webhook endpoints of the fixture's API with
// each SDK; each writes webhookEndpointsSDKCalls.
var (
	//go:embed testdata/webhook_endpoints_sdk/main.ts
	webhookEndpointsSDKTypeScript string
	//go:embed testdata/webhook_endpoints_sdk/main.go.txt
	webhookEndpointsSDKGo string
	//go:embed testdata/webhook_endpoints_sdk/main.py
	webhookEndpointsSDKPython string
	//go:embed testdata/webhook_endpoints_sdk/main.rs
	webhookEndpointsSDKRust string
)

const webhookEndpointsSDKCalls = `events: ticket.changed ticket.opened
created: active true whsec_b25l
rotated: whsec_dHdv
dead: evt_1 3 dead next more
redelivered: evt_1 waiting
deleted: true
`

// TestWebhookEndpointsThroughTheSDKs: the four SDKs call the endpoints'
// operations as any other, each at its route with its body and query, and
// read what they answer, with no code of their own for them (#821).
func TestWebhookEndpointsThroughTheSDKs(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated SDKs' builds in -short mode")
	}
	every := map[string]any{}
	for _, language := range []string{"go", "typescript", "python", "rust"} {
		every[language] = map[string]any{"enabled": true}
	}
	root, err := webhookEndpointsBuild(t, func(db, api *schemaconfig.SchemaConfig) {
		db.Outputs["types"], api.Outputs["types"], api.Outputs["sdk"] = every, every, every
		delete(api.Outputs, "api")
	})
	if err != nil {
		t.Fatal(err)
	}
	sdkPrograms{
		db: webhookEndpointsDB, api: webhookEndpointsAPI, env: "WEBHOOK_ENDPOINTS_URL",
		typescript: webhookEndpointsSDKTypeScript, golang: webhookEndpointsSDKGo, python: webhookEndpointsSDKPython, rust: webhookEndpointsSDKRust,
	}.run(t, root, webhookEndpointsSDKServer, webhookEndpointsSDKCalls)
}

// webhookEndpointsSDKServer answers as the routes do, and holds each request
// to what its operation takes.
func webhookEndpointsSDKServer(t *testing.T) http.Handler {
	// The ids are in base62, the form a server answers and an SDK's typed
	// id writes.
	const (
		id       = "2wLIRxqmq3AUo6vl2OW37"
		delivery = "2wLIRxqmq3AUo6vl2OW3J"
		at       = "2026-01-02T03:04:05Z"
	)
	endpoint := map[string]any{
		"id": id, "event": "ticket.changed", "url": "https://hooks.example.com/tickets", "filter": map[string]any{"status": "open"},
		"owner": "user:u1", "mine": true, "status": "active", "createdAt": at, "updatedAt": at,
	}
	sent := func(state string) map[string]any {
		return map[string]any{
			"id": delivery, "endpointId": id, "event": "ticket.changed", "eventId": "evt_1", "state": state, "attempts": 3,
			"test": false, "createdAt": at, "updatedAt": at,
		}
	}
	mux := http.NewServeMux()
	route := func(pattern, query, body string, answer any) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			got, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			// Encode sorts the keys, which each SDK writes in its own order.
			if got := r.URL.Query().Encode(); got != query {
				t.Errorf("%s was asked with the query %q, want %q", pattern, got, query)
			}
			if body != "" {
				var have, want any
				if err := json.Unmarshal(got, &have); err != nil {
					t.Errorf("%s was sent %q: %v", pattern, got, err)
				}
				if err := json.Unmarshal([]byte(body), &want); err != nil {
					t.Error(err)
				}
				if !reflect.DeepEqual(have, want) {
					t.Errorf("%s was sent %s, want %s", pattern, got, body)
				}
			}
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]any{"data": answer, "meta": map[string]any{"requestId": "req-1"}}); err != nil {
				t.Error(err)
			}
		})
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("no route takes %s %s", r.Method, r.URL)
		http.NotFound(w, r)
	})
	payload := map[string]any{"type": "object"}
	route("GET /api/webhook-events", "", "", []any{
		map[string]any{"name": "ticket.changed", "description": "A ticket's status changed.", "filterSchema": payload, "payloadSchema": payload},
		map[string]any{"name": "ticket.opened", "payloadSchema": payload},
	})
	route("POST /api/webhook-endpoints", "", `{"event":"ticket.changed","url":"https://hooks.example.com/tickets","filter":{"status":"open"}}`, map[string]any{"endpoint": endpoint, "secret": "whsec_b25l"})
	route("POST /api/webhook-endpoints/"+id+"/rotate-secret", "", `{"overlapSeconds":60}`, map[string]any{"endpoint": endpoint, "secret": "whsec_dHdv"})
	route("GET /api/webhook-endpoints/"+id+"/deliveries", "limit=1&state=dead", "", map[string]any{"items": []any{sent("dead")}, "next": "more"})
	route("POST /api/webhook-endpoints/"+id+"/deliveries/"+delivery+"/redeliver", "", "", sent("waiting"))
	route("DELETE /api/webhook-endpoints/"+id, "", "", true)
	return mux
}
