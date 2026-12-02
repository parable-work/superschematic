package gosdkgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/typegen"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

func subscribableOrderSchema() *ir.Schema {
	schema := ir.NewSchema("shop-api", ir.SchemaKindAPI)
	schema.Types["OrderView"] = &ir.TypeDef{
		Name: "OrderView",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "status", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	schema.OperationSets = []*ir.OperationSet{
		{
			Name: "Orders",
			Operations: []*ir.FieldDef{
				{
					Name:       "getOrder",
					HTTPMethod: "GET",
					RestPath:   "orders/{id}",
					Required:   true,
					TypeRef:    ir.TypeRef{Name: "OrderView"},
					Arguments: []*ir.ArgumentDef{
						{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
					},
					Subscribable: &ir.SubscribableConfig{
						Watches: []string{"Order"},
						ResolvedWatches: []ir.SubscriptionWatch{
							{Table: "Order", SQLTable: "order", Key: "id"},
						},
					},
				},
			},
		},
	}
	return schema
}

func TestGoSDKSubscribableGeneration(t *testing.T) {
	schema := subscribableOrderSchema()
	typesModule := "example.com/schemas/types/go/shop-api"
	sdkModule := "example.com/schemas/sdk/go/shop-api"

	root := t.TempDir()
	typesDir := filepath.Join(root, "types", "go", "shop-api")
	sdkDir := filepath.Join(root, "sdk", "go", "shop-api")

	typesOutput, err := typegen.Generate(schema, typegen.Options{SchemaName: "shop-api", ModulePath: typesModule, Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("typegen.Generate: %v", err)
	}
	if err := typegen.WriteTypes(typesOutput, typesDir); err != nil {
		t.Fatalf("typegen.WriteTypes: %v", err)
	}
	apiOutput, err := apigen.Generate(schema, apigen.Options{
		Provider:    sessionauth.Provider{},
		SchemaName:  "shop-api",
		ModulePath:  "example.com/schemas/api/shop-api",
		TypesModule: typesModule,
		Clock:       nestedArraysClock,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	sdkOutput, err := Generate(apiOutput, sdkModule, "sdk", nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if !sdkOutput.HasSubscribableEndpoints {
		t.Fatal("expected HasSubscribableEndpoints == true")
	}
	if err := WriteSDK(sdkOutput, sdkDir, typesDir, nestedArraysClock); err != nil {
		t.Fatalf("WriteSDK: %v", err)
	}

	subBytes, err := os.ReadFile(filepath.Join(sdkDir, "subscribe.go"))
	if err != nil {
		t.Fatalf("read subscribe.go: %v", err)
	}
	if !strings.Contains(string(subBytes), "func (c *HTTPClient) DoSubscribe(") {
		t.Fatalf("subscribe.go missing DoSubscribe:\n%s", string(subBytes))
	}

	nsBytes, err := os.ReadFile(filepath.Join(sdkDir, "namespaces", "orders.go"))
	if err != nil {
		t.Fatalf("read namespaces/orders.go: %v", err)
	}
	nsSrc := string(nsBytes)
	for _, want := range []string{
		"func (n *OrdersNamespace) SubscribeGetOrder(",
		"iter.Seq2[types.OrderView, error]",
		"n.client.DoSubscribe(",
	} {
		if !strings.Contains(nsSrc, want) {
			t.Errorf("namespaces/orders.go missing %q:\n%s", want, nsSrc)
		}
	}
}

func TestGoSDKSubscribableLiveSSE(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}

	schema := subscribableOrderSchema()
	paths := testpaths.Local(t)
	typesModule := "example.com/schemas/types/go/shop-api"
	sdkModule := "example.com/schemas/sdk/go/shop-api"

	root := t.TempDir()
	typesDir := filepath.Join(root, "types", "go", "shop-api")
	sdkDir := filepath.Join(root, "sdk", "go", "shop-api")

	typesOutput, err := typegen.Generate(schema, typegen.Options{SchemaName: "shop-api", ModulePath: typesModule, Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("typegen.Generate: %v", err)
	}
	if err := typegen.SetReplacePaths(typesOutput, paths, typesDir); err != nil {
		t.Fatalf("typegen.SetReplacePaths: %v", err)
	}
	if err := typegen.WriteTypes(typesOutput, typesDir); err != nil {
		t.Fatalf("typegen.WriteTypes: %v", err)
	}
	apiOutput, err := apigen.Generate(schema, apigen.Options{
		Provider:    sessionauth.Provider{},
		SchemaName:  "shop-api",
		ModulePath:  "example.com/schemas/api/shop-api",
		TypesModule: typesModule,
		Clock:       nestedArraysClock,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	sdkOutput, err := Generate(apiOutput, sdkModule, "sdk", nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if err := WriteSDK(sdkOutput, sdkDir, typesDir, nestedArraysClock); err != nil {
		t.Fatalf("WriteSDK: %v", err)
	}

	const liveTest = `package sdk

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestSubscribeGetOrderLiveSSE(t *testing.T) {
	var mu sync.Mutex
	var calls int
	var seenLastIDs []string
	var seenAuths []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		call := calls
		seenLastIDs = append(seenLastIDs, r.Header.Get("Last-Event-ID"))
		seenAuths = append(seenAuths, r.Header.Get("Authorization"))
		mu.Unlock()

		// 1st call: 401 -> triggers token refresh.
		if call == 1 {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(` + "`" + `{"status":401,"code":"unauthorized","detail":"expired"}` + "`" + `))
			return
		}

		// 2nd call: initial event + event: reconnect.
		if call == 2 {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			flusher := w.(http.Flusher)
			_, _ = fmt.Fprint(w, "id: 1:aaaaaaaaaaaaaaaa\nevent: data\ndata: {\"id\":\"ord-1\",\"status\":\"pending\"}\n\n")
			flusher.Flush()
			_, _ = fmt.Fprint(w, "event: reconnect\ndata: {}\n\n")
			flusher.Flush()
			return
		}

		// 3rd call: must carry Last-Event-ID: 1:aaaaaaaaaaaaaaaa, send update + terminal error.
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		_, _ = fmt.Fprint(w, "id: 2:bbbbbbbbbbbbbbbb\nevent: data\ndata: {\"id\":\"ord-1\",\"status\":\"shipped\"}\n\n")
		flusher.Flush()
		_, _ = fmt.Fprint(w, "event: error\ndata: {\"status\":403,\"code\":\"forbidden\",\"message\":\"revoked\"}\n\n")
		flusher.Flush()
	}))
	defer srv.Close()

	client, err := New(SDKConfig{
		BaseURL: srv.URL,
		Auth: &AuthConfig{
			Token: "stale-tok",
			RefreshToken: func(context.Context) (string, error) {
				return "fresh-tok", nil
			},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var statuses []string
	var finalErr error
	for order, err := range client.OrdersNamespace.SubscribeGetOrder(ctx, "ord-1", &SubscribeOptions{RetryDelay: 10 * time.Millisecond}) {
		if err != nil {
			finalErr = err
			break
		}
		statuses = append(statuses, order.Status)
	}

	if len(statuses) != 2 || statuses[0] != "pending" || statuses[1] != "shipped" {
		t.Fatalf("statuses = %v, want [pending shipped]", statuses)
	}
	var authzErr *AuthorizationError
	if !errors.As(finalErr, &authzErr) {
		t.Fatalf("finalErr = %T (%v), want *AuthorizationError", finalErr, finalErr)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenLastIDs) < 3 || seenLastIDs[2] != "1:aaaaaaaaaaaaaaaa" {
		t.Fatalf("seenLastIDs = %v, want 3rd call to carry Last-Event-ID", seenLastIDs)
	}
	if seenAuths[1] != "Bearer fresh-tok" {
		t.Fatalf("seenAuths = %v, want refreshed token on 2nd call", seenAuths)
	}
}
`
	if err := os.WriteFile(filepath.Join(sdkDir, "subscribe_live_test.go"), []byte(liveTest), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"mod", "tidy"},
		{"vet", "./..."},
		{"test", "-race", "-count=1", "-v", "./..."},
	} {
		cmd := exec.Command("go", args...)
		cmd.Dir = sdkDir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %s in generated Go SDK: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
}
