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
				{
					// A delta subscription of a list: each item frame carries
					// one row (#927).
					Name:       "listOrders",
					HTTPMethod: "GET",
					RestPath:   "orders",
					Required:   true,
					TypeRef:    ir.TypeRef{Name: "OrderView", IsArray: true},
					Subscribable: &ir.SubscribableConfig{
						Watches:     []string{"Order"},
						Mode:        ir.SubscribableModeDelta,
						CursorField: "updatedAt",
						ResolvedWatches: []ir.SubscriptionWatch{
							{Table: "Order", SQLTable: "order"},
						},
					},
				},
			},
		},
	}
	return schema
}

// subscribableMultiplex turns on the multiplexed subscription socket
// (outputs.api.subscriptions.multiplexWebSocket, #927).
var subscribableMultiplex = &apigen.SubscriptionsConfig{SSE: true, MultiplexWebSocket: "/api/subscriptions"}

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
		Provider:      sessionauth.Provider{},
		SchemaName:    "shop-api",
		ModulePath:    "example.com/schemas/api/shop-api",
		TypesModule:   typesModule,
		Clock:         nestedArraysClock,
		Subscriptions: subscribableMultiplex,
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
		// A delta list yields its rows, not the list.
		"func (n *OrdersNamespace) SubscribeListOrders(",
		") iter.Seq2[types.OrderView, error] {\n\treturn func(yield func(types.OrderView, error) bool) {\n\t\tvar subOpts",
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
		Provider:      sessionauth.Provider{},
		SchemaName:    "shop-api",
		ModulePath:    "example.com/schemas/api/shop-api",
		TypesModule:   typesModule,
		Clock:         nestedArraysClock,
		Subscriptions: subscribableMultiplex,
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
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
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

func TestSubscribeDeltaFramesAndPersistent401(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path == "/api/orders/persistent-401" {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(` + "`" + `{"status":401,"code":"unauthorized","detail":"revoked"}` + "`" + `))
			return
		}
		if r.URL.Query().Get("cursor") == "" {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, "id: c1\nevent: item\ndata: {\"subId\":\"s1\",\"cursor\":\"c1\",\"data\":{\"id\":\"ord-1\",\"status\":\"open\"}}\n\n")
			_, _ = fmt.Fprint(w, "id: c1\nevent: eose\ndata: {\"subId\":\"s1\",\"cursor\":\"c1\"}\n\n")
			_, _ = fmt.Fprint(w, "id: c2\nevent: gone\ndata: {\"subId\":\"s1\",\"cursor\":\"c2\",\"id\":\"ord-2\"}\n\n")
			_, _ = fmt.Fprint(w, "event: closed\ndata: {\"subId\":\"s1\",\"code\":\"server_draining\"}\n\n")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "event: reset\ndata: {\"subId\":\"s1\",\"reason\":\"cursor_expired\"}\n\n")
	}))
	defer srv.Close()

	refreshCount := 0
	client, err := New(SDKConfig{
		BaseURL: srv.URL,
		Auth: &AuthConfig{
			Token: "tok",
			RefreshToken: func(context.Context) (string, error) {
				refreshCount++
				return "still-bad", nil
			},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Persistent 401 must terminate after at most 1 refresh (never infinite loop).
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var authErr *AuthenticationError
	for _, err := range client.OrdersNamespace.SubscribeGetOrder(ctx, "persistent-401", &SubscribeOptions{RetryDelay: 10 * time.Millisecond}) {
		if err != nil {
			errors.As(err, &authErr)
			break
		}
	}
	if authErr == nil {
		t.Fatal("expected terminal AuthenticationError on persistent 401")
	}
	if refreshCount != 1 {
		t.Fatalf("refreshCount = %d, want 1", refreshCount)
	}

	// Delta framing: item, eose, gone, closed(server_draining), reset.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel2()
	var sawEose, sawGone, sawReset, sawClosed bool
	var got []string
	for order, err := range client.OrdersNamespace.SubscribeGetOrder(ctx2, "ord-1", &SubscribeOptions{
		RetryDelay:    10 * time.Millisecond,
		MaxRetryDelay: 25 * time.Millisecond,
		OnEose:        func(ev SubscriptionEoseEvent) { sawEose = ev.Cursor == "c1" },
		OnGone:        func(ev SubscriptionGoneEvent) { sawGone = ev.ID == "ord-2" && ev.Cursor == "c2" },
		OnClosed:      func(ev SubscriptionClosedEvent) { sawClosed = ev.Code == "server_draining" },
		OnReset: func(ev SubscriptionResetEvent) {
			sawReset = ev.Reason == "cursor_expired"
			cancel2()
		},
	}) {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		got = append(got, order.Status)
	}
	if len(got) != 1 || got[0] != "open" || !sawEose || !sawGone || !sawClosed || !sawReset {
		t.Fatalf("delta frames mismatch: got=%v eose=%v gone=%v closed=%v reset=%v", got, sawEose, sawGone, sawClosed, sawReset)
	}
}

// A delta list's item frames each carry one row, which the iterator yields
// as the row type; gone names a row that left (#927).
func TestSubscribeDeltaListYieldsRows(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/orders" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "id: 01|ord-1\nevent: item\ndata: {\"subId\":\"listOrders\",\"cursor\":\"01|ord-1\",\"data\":{\"id\":\"ord-1\",\"status\":\"open\"}}\n\n")
		_, _ = fmt.Fprint(w, "id: 02|ord-2\nevent: item\ndata: {\"subId\":\"listOrders\",\"cursor\":\"02|ord-2\",\"data\":{\"id\":\"ord-2\",\"status\":\"paid\"}}\n\n")
		_, _ = fmt.Fprint(w, "id: 02|ord-2\nevent: eose\ndata: {\"subId\":\"listOrders\",\"cursor\":\"02|ord-2\"}\n\n")
		_, _ = fmt.Fprint(w, "id: 03|ord-1\nevent: gone\ndata: {\"subId\":\"listOrders\",\"cursor\":\"03|ord-1\",\"id\":\"ord-1\"}\n\n")
		_, _ = fmt.Fprint(w, "event: error\ndata: {\"status\":403,\"code\":\"forbidden\",\"message\":\"done\"}\n\n")
	}))
	defer srv.Close()
	client, err := New(SDKConfig{BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var rows []string
	var eose, gone string
	for row, err := range client.OrdersNamespace.SubscribeListOrders(ctx, &SubscribeOptions{
		OnEose: func(ev SubscriptionEoseEvent) { eose = ev.Cursor },
		OnGone: func(ev SubscriptionGoneEvent) { gone = ev.ID },
	}) {
		if err != nil {
			var authz *AuthorizationError
			if !errors.As(err, &authz) {
				t.Fatalf("err = %T %v, want *AuthorizationError", err, err)
			}
			break
		}
		rows = append(rows, row.Id+"="+row.Status)
	}
	if strings.Join(rows, ",") != "ord-1=open,ord-2=paid" {
		t.Fatalf("rows = %v", rows)
	}
	if eose != "02|ord-2" || gone != "ord-1" {
		t.Fatalf("eose = %q, gone = %q", eose, gone)
	}
}

// fakeMultiplexServer answers the subscription socket's upgrade and hands
// each connection, in this package's own framing, to serve.
func fakeMultiplexServer(t *testing.T, serve func(conn *sdkWSConn)) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/subscriptions" {
			http.NotFound(w, r)
			return
		}
		sum := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		netConn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + base64.StdEncoding.EncodeToString(sum[:]) + "\r\n\r\n")
		_ = rw.Flush()
		conn := &sdkWSConn{conn: netConn, br: rw.Reader}
		defer conn.Close()
		serve(conn)
	}))
}

// After a reset the server sends the rows again on the same subscription,
// so the client keeps it and sends no second SUB, which the server would
// answer by replacing and closing it (#927).
func TestSubscriptionClientKeepsSubscriptionAfterReset(t *testing.T) {
	subs := make(chan []any, 4)
	srv := fakeMultiplexServer(t, func(conn *sdkWSConn) {
		for {
			raw, err := conn.ReadText()
			if err != nil {
				return
			}
			var frame []any
			if err := json.Unmarshal(raw, &frame); err != nil || len(frame) < 2 || frame[0] != "SUB" {
				continue
			}
			subs <- frame
			subID, _ := frame[1].(string)
			for _, out := range []string{
				"{\"type\":\"reset\",\"subId\":\"" + subID + "\",\"reason\":\"cursor_expired\"}",
				"{\"type\":\"item\",\"subId\":\"" + subID + "\",\"cursor\":\"c1\",\"data\":{\"id\":\"ord-1\",\"status\":\"open\"}}",
				"{\"type\":\"eose\",\"subId\":\"" + subID + "\",\"cursor\":\"c1\"}",
			} {
				_ = conn.WriteText([]byte(out))
			}
		}
	})
	defer srv.Close()

	client, err := New(SDKConfig{BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	sc := client.Subscriptions()
	defer sc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var seen []string
	err = sc.Subscribe(ctx, "listOrders", nil, "stale-cursor", func(ev SubscriptionEvent) bool {
		seen = append(seen, ev.Type)
		return ev.Type != "eose"
	})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	if strings.Join(seen, ",") != "reset,item,eose" {
		t.Fatalf("events = %v, want reset,item,eose", seen)
	}
	first := <-subs
	if len(first) != 5 || first[4] != "stale-cursor" {
		t.Fatalf("SUB = %v, want the cursor it was given", first)
	}
	select {
	case again := <-subs:
		t.Fatalf("client sent a second SUB after reset: %v", again)
	case <-time.After(100 * time.Millisecond):
	}
}

// A subscription whose onEvent is slower than the socket keeps every frame
// the socket brought, in order, and then its terminal error: the reader
// queues them without a bound, as the TypeScript SDK does, where it held
// 64 and dropped the rest (#696).
func TestSubscriptionClientKeepsEveryFrameForASlowConsumer(t *testing.T) {
	const burst = 300
	srv := fakeMultiplexServer(t, func(conn *sdkWSConn) {
		raw, err := conn.ReadText()
		if err != nil {
			return
		}
		var frame []any
		if err := json.Unmarshal(raw, &frame); err != nil || len(frame) < 2 {
			return
		}
		subID, _ := frame[1].(string)
		for i := range burst {
			_ = conn.WriteText([]byte(fmt.Sprintf("{\"type\":\"item\",\"subId\":%q,\"cursor\":\"c%03d\",\"data\":{\"id\":\"ord-%d\",\"status\":\"open\"}}", subID, i, i)))
		}
		_ = conn.WriteText([]byte(fmt.Sprintf("{\"type\":\"closed\",\"subId\":%q,\"code\":\"forbidden\",\"status\":403,\"message\":\"revoked\"}", subID)))
		// Hold the socket open until the client is done.
		_, _ = conn.ReadText()
	})
	defer srv.Close()

	client, err := New(SDKConfig{BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	sc := client.Subscriptions()
	defer sc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var cursors []string
	err = sc.Subscribe(ctx, "listOrders", nil, "", func(ev SubscriptionEvent) bool {
		if len(cursors) == 0 {
			// The first frame waits until the socket brought them all.
			time.Sleep(300 * time.Millisecond)
		}
		cursors = append(cursors, ev.Cursor)
		return true
	})
	if len(cursors) != burst {
		t.Fatalf("onEvent saw %d frames, want %d", len(cursors), burst)
	}
	for i, c := range cursors {
		if want := fmt.Sprintf("c%03d", i); c != want {
			t.Fatalf("frame %d cursor = %q, want %q", i, c, want)
		}
	}
	var forbidden *AuthorizationError
	if !errors.As(err, &forbidden) {
		t.Fatalf("Subscribe = %v (%T), want the closed frame's 403 after every item", err, err)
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
