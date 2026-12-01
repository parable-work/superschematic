package gosdkgen

import "testing"

// TestWireRulesCrossTheGoSDKAndRouter runs wireRulesServerTest in the
// generated API module of apigen's wire-rules-api, with its Go SDK
// (runAgainstRoutes). The SDK and the router read and write an input type
// and a result with the wire rules through the types package: the SDK
// leaves the input's empty @omitEmpty list and map out, and they reach the
// implementation empty; the router writes a @writeNull field with no value
// as null, leaves the empty list and map out and writes a map's keys in
// order; and the SDK reads the result back equal.
func TestWireRulesCrossTheGoSDKAndRouter(t *testing.T) {
	runAgainstRoutes(t, "wire-rules-api", map[string][]byte{"wire_rules_test.go": []byte(wireRulesServerTest)})
}

// wireRulesServerTest runs in the generated API module of wire-rules-api.
const wireRulesServerTest = `package wirerulesapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	api "example.com/schemas/api/wire-rules-api"
	sdk "example.com/schemas/sdk/go/wire-rules-api"
	types "example.com/schemas/types/go/wire-rules-api"
)

// manifests records the dispatch it sealed.
type manifests struct {
	sealed *types.DispatchInput
}

func (m *manifests) SealManifest(_ context.Context, input *types.DispatchInput) (*types.Manifest, error) {
	m.sealed = input
	return &types.Manifest{Label: input.Dock, Names: input.Names, Labels: input.Labels, Digests: map[string]string{"z": "1", "a": "2"}}, nil
}

func (m *manifests) StampManifest(_ context.Context, input *types.Manifest) (*types.Manifest, error) {
	return input, nil
}

// serve serves the generated routes, and records each request's body.
func serve(t *testing.T) (*httptest.Server, *manifests, *[]string) {
	t.Helper()
	impl := &manifests{}
	router := chi.NewRouter()
	if err := api.RegisterRoutes(router, api.Config{
		Logger:          zap.NewNop(),
		Implementations: api.Implementations{Manifest: impl},
	}); err != nil {
		t.Fatal(err)
	}
	bodies := &[]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		*bodies = append(*bodies, string(raw))
		r.Body = io.NopCloser(bytes.NewReader(raw))
		router.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	return server, impl, bodies
}

func wire(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func TestTheSDKAndTheRouterKeepTheWireRules(t *testing.T) {
	server, impl, bodies := serve(t)
	client, err := sdk.New(sdk.SDKConfig{BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// The SDK leaves the empty list and map out, and they arrive empty.
	sealed, err := client.ManifestNamespace.SealManifest(ctx, types.DispatchInput{Dock: "d", Names: []string{}, Labels: map[string]string{}})
	if err != nil {
		t.Fatalf("SealManifest: %v", err)
	}
	if got, want := (*bodies)[len(*bodies)-1], ` + "`" + `{"dock":"d"}` + "`" + `; got != want {
		t.Errorf("the SDK sent %s, want %s", got, want)
	}
	if impl.sealed == nil || impl.sealed.Names == nil || len(impl.sealed.Names) != 0 || impl.sealed.Labels == nil || len(impl.sealed.Labels) != 0 {
		t.Errorf("the implementation received %+v, want an empty list and map", impl.sealed)
	}
	if got, want := wire(t, sealed), ` + "`" + `{"label":"d","note":null,"tags":null,"digests":{"a":"2","z":"1"}}` + "`" + `; got != want {
		t.Errorf("the SDK read %s, want %s", got, want)
	}
	if sealed.Note != nil || sealed.Tags != nil || sealed.Names == nil || sealed.Labels == nil {
		t.Errorf("the SDK read %+v, want no note, no tags and an empty list and map", sealed)
	}

	sealed, err = client.ManifestNamespace.SealManifest(ctx, types.DispatchInput{Dock: "d", Names: []string{"n"}, Labels: map[string]string{"b": "1", "a": "2"}})
	if err != nil {
		t.Fatalf("SealManifest: %v", err)
	}
	if got, want := (*bodies)[len(*bodies)-1], ` + "`" + `{"dock":"d","names":["n"],"labels":{"a":"2","b":"1"}}` + "`" + `; got != want {
		t.Errorf("the SDK sent %s, want %s", got, want)
	}
	if got, want := wire(t, sealed), ` + "`" + `{"label":"d","note":null,"tags":null,"names":["n"],"labels":{"a":"2","b":"1"},"digests":{"a":"2","z":"1"}}` + "`" + `; got != want {
		t.Errorf("the SDK read %s, want %s", got, want)
	}

	// A manifest goes out and comes back the same, with no value and with
	// the values a rule could lose: "" and an empty list.
	note := ""
	for _, manifest := range []types.Manifest{
		{Label: "m", Digests: map[string]string{}},
		{Label: "m", Note: &note, Tags: []string{}, Names: []string{"x"}, Labels: map[string]string{"k": "v"}, Digests: map[string]string{"d": "1"}},
	} {
		want := wire(t, &manifest)
		stamped, err := client.ManifestNamespace.StampManifest(ctx, manifest)
		if err != nil {
			t.Fatalf("StampManifest: %v", err)
		}
		if got := (*bodies)[len(*bodies)-1]; got != want {
			t.Errorf("the SDK sent %s, want %s", got, want)
		}
		if got := wire(t, stamped); got != want {
			t.Errorf("the SDK read %s, want %s", got, want)
		}
	}
}

func TestTheSDKsServerWritesTheRules(t *testing.T) {
	server, _, _ := serve(t)
	req, err := http.NewRequest(http.MethodPut, server.URL+"/api/manifests/stamp", strings.NewReader(` + "`" + `{"label":"m","digests":{"z":"1","a":"2"}}` + "`" + `))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	manifest := ` + "`" + `{"label":"m","note":null,"tags":null,"digests":{"a":"2","z":"1"}}` + "`" + `
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), manifest) {
		t.Fatalf("status %d, body %s; want one that holds %s", resp.StatusCode, raw, manifest)
	}
}
`
