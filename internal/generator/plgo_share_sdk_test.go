package generator

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// TestPlGoShareLinkSDK runs plGoShareLinkSDKTest in the Go SDK of
// fixture-share-api (#1360), whose SDKConfig.ShareLink puts a link's token on
// every call, a stream among them. The SDK of an API no link opens has no
// such member, as the goldens of gosdkgen hold.
func TestPlGoShareLinkSDK(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated share SDK in -short mode")
	}
	root := testpaths.TempDir(t)
	load := func(name string) (*ir.Schema, *schemaconfig.SchemaConfig) {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, name))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		on := map[string]any{"go": map[string]any{"enabled": true}}
		cfg.Outputs = map[string]any{"types": on}
		if schema.Kind == ir.SchemaKindAPI {
			cfg.Outputs["sdk"] = on
		}
		second := 1
		for _, set := range schema.OperationSets {
			for _, op := range set.Operations {
				if op.Name == "getPage" {
					op.Subscribable = &ir.SubscribableConfig{Watches: []string{"Page"}, RerunIntervalSeconds: &second}
				}
			}
		}
		return schema, cfg
	}
	for _, name := range []string{"fixture-share-db", "fixture-share-api"} {
		schema, cfg := load(name)
		if _, err := Run(schema, cfg, Options{
			OutputRoot:       root,
			Paths:            testpaths.Local(t),
			Naming:           naming.Default(),
			Clock:            codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
			LoadDependency:   func(name string) (*ir.Schema, error) { schema, _ := load(name); return schema, nil },
			DependencyConfig: func(name string) (*schemaconfig.SchemaConfig, bool) { _, cfg := load(name); return cfg, true },
		}); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(root, "sdk", "go", "fixture-share-api")
	batchOpSDKFile(t, filepath.Join(dir, "plgo_share_link_test.go"), plGoShareLinkSDKTest)
	for _, args := range [][]string{{"mod", "tidy"}, {"vet", "./..."}, {"test", "-count=1", "."}} {
		batchOpSDKCommand(t, dir, nil, "go", args...)
	}
}

const plGoShareLinkSDKTest = `package sdk_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sdk "example.com/schemas/sdk/go/fixture-share-api"
)

func TestShareLinkHeader(t *testing.T) {
	const token = "link_0123456789012345678901234567890123456789012"
	seen := map[string][]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kind := "call"
		if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
			kind = "stream"
		}
		seen[kind] = append(seen[kind], strings.Join(r.Header.Values("Share-Link"), "|"))
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, "{\"type\":\"about:blank\",\"title\":\"Forbidden\",\"status\":403,\"code\":\"link_ended\",\"requestId\":\"req-1\"}")
	}))
	t.Cleanup(server.Close)
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	for _, link := range []string{token, ""} {
		client, err := sdk.New(sdk.SDKConfig{BaseURL: server.URL, ShareLink: link})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.PagesNamespace.GetPage(ctx, "2J1RzRIyZTT8Nn1Wm7pU4m"); err == nil || !strings.Contains(err.Error(), "403") && !strings.Contains(err.Error(), "Forbidden") {
			t.Errorf("a refused link answers %v", err)
		}
		for range client.PagesNamespace.SubscribeGetPage(ctx, "2J1RzRIyZTT8Nn1Wm7pU4m") {
			break
		}
	}
	for _, kind := range []string{"call", "stream"} {
		if got := seen[kind]; len(got) != 2 || got[0] != token || got[1] != "" {
			t.Errorf("Share-Link by %s: %q", kind, got)
		}
	}
	for _, bad := range []string{"link_abc\r\nX-Other: 1", "some-token", " " + token} {
		_, err := sdk.New(sdk.SDKConfig{BaseURL: server.URL, ShareLink: bad})
		if err == nil || strings.Contains(err.Error(), bad) {
			t.Errorf("a link of %q: %v", bad, err)
		}
	}
}
`
