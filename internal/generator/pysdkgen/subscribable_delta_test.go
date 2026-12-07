package pysdkgen

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/pygen"
)

// TestPythonSDKDeltaAndMultiplexLive runs the generated SDK against a fake
// server that sends #927's delta frames and a fake multiplexed socket: a
// delta list yields its rows, a cursor resumes, a reset clears it, a 401 on
// an open stream refreshes once, and a multiplexed reset keeps its
// subscription without a second SUB.
func TestPythonSDKDeltaAndMultiplexLive(t *testing.T) {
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
	apiOutput, err := apigen.Generate(schema, apigen.Options{
		Provider:      sessionauth.Provider{},
		SchemaName:    "shop-api",
		Clock:         nestedArraysClock,
		Subscriptions: &apigen.SubscriptionsConfig{SSE: true, MultiplexWebSocket: "/api/subscriptions"},
	})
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

	probe := exec.Command(python, "-c", fmt.Sprintf(deltaMultiplexPyProbe, sdkDir, typesDir, sdkOutput.PackageName, sdkOutput.SDKClassName))
	if out, err := probe.CombinedOutput(); err != nil {
		t.Fatalf("Python delta and multiplex probe failed: %v\n%s", err, out)
	}
}

const deltaMultiplexPyProbe = `
import base64
import hashlib
import json
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlsplit

sys.path.insert(0, %[1]q)
sys.path.insert(0, %[2]q)

sdk_mod = __import__(%[3]q)
SDK = getattr(sdk_mod, %[4]q)
ClientConfig = sdk_mod.ClientConfig
SubscribeOptions = sdk_mod.SubscribeOptions
AuthenticationError = sdk_mod.AuthenticationError
AuthorizationError = sdk_mod.AuthorizationError

state = {"list_calls": [], "order_calls": 0, "subs": []}
lock = threading.Lock()


def frame(event, payload, ident=None):
    out = ""
    if ident:
        out += "id: " + ident + "\n"
    return out + "event: " + event + "\ndata: " + json.dumps(payload) + "\n\n"


def read_ws_text(rfile):
    while True:
        head = rfile.read(2)
        if len(head) < 2:
            return None
        opcode = head[0] & 0x0F
        length = head[1] & 0x7F
        if length == 126:
            length = int.from_bytes(rfile.read(2), "big")
        elif length == 127:
            length = int.from_bytes(rfile.read(8), "big")
        mask = rfile.read(4) if head[1] & 0x80 else b"\x00\x00\x00\x00"
        payload = bytearray(rfile.read(length))
        for i in range(len(payload)):
            payload[i] ^= mask[i %% 4]
        if opcode == 0x8:
            return None
        if opcode in (0x1, 0x2):
            return payload.decode()


def write_ws_text(wfile, text):
    data = text.encode()
    head = bytearray([0x81])
    if len(data) <= 125:
        head.append(len(data))
    else:
        head.append(126)
        head += len(data).to_bytes(2, "big")
    wfile.write(bytes(head) + data)
    wfile.flush()


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, format, *args):
        return

    def send_stream(self, body):
        data = body.encode()
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream; charset=utf-8")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)
        self.wfile.flush()

    def do_GET(self):
        url = urlsplit(self.path)
        if url.path == "/api/subscriptions":
            return self.serve_socket()
        if url.path == "/api/orders":
            cursor = parse_qs(url.query).get("cursor", [""])[0]
            with lock:
                state["list_calls"].append((cursor, self.headers.get("Last-Event-ID", "")))
                call = len(state["list_calls"])
            if call == 1:
                return self.send_stream(
                    frame("item", {"subId": "listOrders", "cursor": "01|ord-1", "data": {"id": "ord-1", "status": "open"}}, "01|ord-1")
                    + frame("item", {"subId": "listOrders", "cursor": "02|ord-2", "data": {"id": "ord-2", "status": "paid"}}, "02|ord-2")
                    + frame("eose", {"subId": "listOrders", "cursor": "02|ord-2"}, "02|ord-2")
                    + frame("gone", {"subId": "listOrders", "cursor": "03|ord-1", "id": "ord-1"}, "03|ord-1")
                    + frame("closed", {"subId": "listOrders", "code": "server_draining"})
                )
            if call == 2:
                return self.send_stream(frame("reset", {"subId": "listOrders", "reason": "cursor_expired"}))
            return self.send_stream(
                frame("item", {"subId": "listOrders", "cursor": "04|ord-3", "data": {"id": "ord-3", "status": "new"}}, "04|ord-3")
                + frame("error", {"status": 403, "code": "forbidden", "message": "revoked"})
            )
        if url.path.startswith("/api/orders/"):
            with lock:
                state["order_calls"] += 1
                call = state["order_calls"]
            closed = frame("closed", {"subId": "getOrder", "code": "unauthorized", "status": 401, "message": "expired"})
            if call == 1:
                return self.send_stream(frame("data", {"id": "ord-1", "status": "open"}, "1:a") + closed)
            return self.send_stream(closed)
        self.send_response(404)
        self.send_header("Content-Length", "0")
        self.end_headers()

    def serve_socket(self):
        key = self.headers.get("Sec-WebSocket-Key", "")
        accept = base64.b64encode(hashlib.sha1((key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11").encode()).digest()).decode()
        self.wfile.write(
            ("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n\r\n").encode()
        )
        self.wfile.flush()
        self.close_connection = True
        while True:
            text = read_ws_text(self.rfile)
            if text is None:
                return
            msg = json.loads(text)
            if msg[0] != "SUB":
                continue
            with lock:
                state["subs"].append(msg)
            sub_id = msg[1]
            for out in (
                {"type": "reset", "subId": sub_id, "reason": "cursor_expired"},
                {"type": "item", "subId": sub_id, "cursor": "c1", "data": {"id": "ord-1", "status": "open"}},
                {"type": "eose", "subId": sub_id, "cursor": "c1"},
            ):
                write_ws_text(self.wfile, json.dumps(out))


server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
port = server.server_address[1]
threading.Thread(target=server.serve_forever, daemon=True).start()

try:
    refreshes = []

    def refresher():
        refreshes.append(1)
        return "fresh-tok"

    sdk = SDK(ClientConfig(base_url=f"http://127.0.0.1:{port}", auth_token="tok", auth_token_refresher=refresher))

    # 1. A delta list yields rows; gone, eose, closed and reset reach their callbacks.
    seen = {"eose": [], "gone": [], "reset": [], "closed": []}
    rows = []
    caught = None
    try:
        for row in sdk.orders.subscribe_list_orders(
            subscribe_options=SubscribeOptions(
                retry_delay_seconds=0.01,
                max_retry_delay_seconds=0.02,
                on_eose=lambda ev: seen["eose"].append(ev.cursor),
                on_gone=lambda ev: seen["gone"].append(ev.id),
                on_reset=lambda ev: seen["reset"].append(ev.reason),
                on_closed=lambda ev: seen["closed"].append(ev.code),
            ),
        ):
            assert type(row).__name__ == "OrderView", f"row is {type(row).__name__}, want OrderView"
            rows.append(row.id + "=" + row.status)
    except AuthorizationError as err:
        caught = err
    assert rows == ["ord-1=open", "ord-2=paid", "ord-3=new"], rows
    assert caught is not None and caught.status_code == 403, caught
    assert seen == {"eose": ["02|ord-2"], "gone": ["ord-1"], "reset": ["cursor_expired"], "closed": ["server_draining"]}, seen
    calls = state["list_calls"]
    assert calls[0] == ("", ""), calls
    assert calls[1] == ("03|ord-1", "03|ord-1"), calls
    assert calls[2] == ("", ""), calls

    # 2. A 401 on an open stream refreshes once; a second 401 before a value ends it.
    values = []
    auth_err = None
    try:
        for order in sdk.orders.subscribe_get_order("ord-1", subscribe_options=SubscribeOptions(retry_delay_seconds=0.01)):
            values.append(order.status)
    except AuthenticationError as err:
        auth_err = err
    assert values == ["open"], values
    assert auth_err is not None and auth_err.status_code == 401, auth_err
    assert len(refreshes) == 1, refreshes
    assert state["order_calls"] == 2, state["order_calls"]

    # 3. A multiplexed reset keeps the subscription: the server resends its rows.
    client = sdk.subscriptions()
    types = []
    for ev in client.subscribe("listOrders", {}, cursor="stale"):
        types.append(ev.type)
        if ev.type == "eose":
            break
    client.close()
    assert types == ["reset", "item", "eose"], types
    with lock:
        subs = list(state["subs"])
    assert len(subs) == 1 and subs[0][4] == "stale", subs
finally:
    server.shutdown()
    server.server_close()
`
