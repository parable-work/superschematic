package pysdkgen

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/pygen"
	ir "github.com/parable-work/superschematic/ir"
)

func subscribablePyOrderSchema() *ir.Schema {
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

func TestPythonSDKSubscribableGeneration(t *testing.T) {
	schema := subscribablePyOrderSchema()
	apiOutput, err := apigen.Generate(schema, apigen.Options{Provider: sessionauth.Provider{}, SchemaName: "shop-api", Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	sdkOutput, err := Generate(apiOutput, "", "", nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if !sdkOutput.HasSubscribableEndpoints {
		t.Fatal("expected HasSubscribableEndpoints == true")
	}

	dir := filepath.Join(t.TempDir(), "sdk")
	if err := WriteSDK(sdkOutput, dir); err != nil {
		t.Fatalf("WriteSDK: %v", err)
	}

	clientBytes, err := os.ReadFile(filepath.Join(dir, sdkOutput.PackageName, "client.py"))
	if err != nil {
		t.Fatalf("read client.py: %v", err)
	}
	clientSrc := string(clientBytes)
	for _, want := range []string{
		"class SubscribeOptions:",
		"def subscribe(",
		`"Accept"] = "text/event-stream, application/problem+json"`,
		`"Last-Event-ID"`,
	} {
		if !strings.Contains(clientSrc, want) {
			t.Errorf("client.py missing %q", want)
		}
	}

	nsBytes, err := os.ReadFile(filepath.Join(dir, sdkOutput.PackageName, "namespaces", "orders.py"))
	if err != nil {
		t.Fatalf("read namespaces/orders.py: %v", err)
	}
	nsSrc := string(nsBytes)
	for _, want := range []string{
		"def subscribe_get_order(",
		"subscribe_options: SubscribeOptions | None = None",
		"-> Iterator[OrderView]:",
		"for response in self._client.subscribe(",
		// A delta list yields its rows, not the list.
		"def subscribe_list_orders(",
		`yield self._coerce_response(response, "OrderView", False)`,
	} {
		if !strings.Contains(nsSrc, want) {
			t.Errorf("namespaces/orders.py missing %q:\n%s", want, nsSrc)
		}
	}
}

func TestPythonSDKSubscribableLiveSSE(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Python SSE probe in -short mode")
	}
	python, err := findCompatiblePython()
	if err != nil {
		t.Skipf("no compatible python: %v", err)
	}

	schema := subscribablePyOrderSchema()
	root := t.TempDir()
	typesDir := filepath.Join(root, "types")
	sdkDir := filepath.Join(root, "sdk")

	typesOut, err := pygen.Generate(schema, pygen.Options{SchemaName: "shop-api", Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("pygen.Generate: %v", err)
	}
	if err := pygen.WriteTypes(typesOut, typesDir); err != nil {
		t.Fatalf("pygen.WriteTypes: %v", err)
	}

	apiOutput, err := apigen.Generate(schema, apigen.Options{Provider: sessionauth.Provider{}, SchemaName: "shop-api", Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	sdkOutput, err := Generate(apiOutput, "", "", nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if err := WriteSDK(sdkOutput, sdkDir); err != nil {
		t.Fatalf("WriteSDK: %v", err)
	}

	probe := exec.Command(python, "-c", fmt.Sprintf(subscribablePyProbe, sdkDir, typesDir, sdkOutput.PackageName, sdkOutput.SDKClassName))
	if out, err := probe.CombinedOutput(); err != nil {
		t.Fatalf("Python subscribe SSE probe failed: %v\n%s", err, out)
	}
}

const subscribablePyProbe = `
import json
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

sys.path.insert(0, %[1]q)
sys.path.insert(0, %[2]q)

sdk_mod = __import__(%[3]q)
SDK = getattr(sdk_mod, %[4]q)
ClientConfig = sdk_mod.ClientConfig
SubscribeOptions = sdk_mod.SubscribeOptions
AuthorizationError = sdk_mod.AuthorizationError

state = {"calls": 0, "last_ids": [], "auths": []}
lock = threading.Lock()


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, format, *args):
        return

    def do_GET(self):
        with lock:
            state["calls"] += 1
            call = state["calls"]
            state["last_ids"].append(self.headers.get("Last-Event-ID", ""))
            state["auths"].append(self.headers.get("Authorization", ""))

        if call == 1:
            body = json.dumps({"status": 401, "code": "unauthorized", "detail": "expired"}).encode()
            self.send_response(401)
            self.send_header("Content-Type", "application/problem+json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return

        if call == 2:
            body = (
                'id: 1:aaaaaaaaaaaaaaaa\n'
                'event: data\n'
                'data: {"id":"ord-1","status":"pending"}\n\n'
                'event: reconnect\n'
                'data: {}\n\n'
            ).encode()
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream; charset=utf-8")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            self.wfile.flush()
            return

        body = (
            'id: 2:bbbbbbbbbbbbbbbb\n'
            'event: data\n'
            'data: {"id":"ord-1","status":"shipped"}\n\n'
            'event: error\n'
            'data: {"status":403,"code":"forbidden","message":"revoked"}\n\n'
        ).encode()
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream; charset=utf-8")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)
        self.wfile.flush()


server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
port = server.server_address[1]
thread = threading.Thread(target=server.serve_forever, daemon=True)
thread.start()

try:
    sdk = SDK(
        ClientConfig(
            base_url=f"http://127.0.0.1:{port}",
            auth_token="stale-tok",
            auth_token_refresher=lambda: "fresh-tok",
        )
    )
    statuses = []
    caught = None
    try:
        for order in sdk.orders.subscribe_get_order(
            "ord-1",
            subscribe_options=SubscribeOptions(retry_delay_seconds=0.01),
        ):
            # Coerced Pydantic model or dict-like with typed fields.
            status = order.status if hasattr(order, "status") else order["status"]
            statuses.append(status)
    except AuthorizationError as err:
        caught = err

    assert statuses == ["pending", "shipped"], f"unexpected statuses: {statuses}"
    assert caught is not None and caught.status_code == 403, f"expected 403 AuthorizationError, got {caught}"
    assert state["last_ids"][2] == "1:aaaaaaaaaaaaaaaa", f"missing Last-Event-ID on reconnect: {state['last_ids']}"
    assert state["auths"][1] == "Bearer fresh-tok", f"missing refreshed token: {state['auths']}"
finally:
    server.shutdown()
    server.server_close()
`

func TestPythonSDKMultiplexAndDeltaGeneration(t *testing.T) {
	schema := subscribablePyOrderSchema()
	apiOutput, err := apigen.Generate(schema, apigen.Options{
		Provider:   sessionauth.Provider{},
		SchemaName: "shop-api",
		Clock:      nestedArraysClock,
		Subscriptions: &apigen.SubscriptionsConfig{
			SSE:                  true,
			MultiplexWebSocket:   "/api/subscriptions",
			MaxSubsPerConnection: 20,
		},
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	sdkOutput, err := Generate(apiOutput, "", "", nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	dir := filepath.Join(t.TempDir(), "sdk")
	if err := WriteSDK(sdkOutput, dir); err != nil {
		t.Fatalf("WriteSDK: %v", err)
	}
	clientBytes, err := os.ReadFile(filepath.Join(dir, sdkOutput.PackageName, "client.py"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(clientBytes)
	for _, want := range []string{
		"class SubscriptionClient:",
		"class SubscriptionGoneEvent:",
		"class SubscriptionEoseEvent:",
		"class SubscriptionResetEvent:",
		"class SubscriptionClosedEvent:",
		"max_consecutive_failures",
		`path: str = "/api/subscriptions"`,
	} {
		if !strings.Contains(src, want) {
			t.Errorf("client.py missing %q", want)
		}
	}
}
