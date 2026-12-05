package pysdkgen

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/pygen"
	"github.com/parable-work/superschematic/internal/generator/sdkgen/sdktest"
)

// TestSDKResponseErrorsReader runs union-lists-api's SDK under
// python.sdk_response_errors = "reader": a response value its model cannot
// read raises pydantic's ValidationError, the reader's own error, where the
// default raises SDKError, while data that is not the list or map the
// operation answers still raises SDKError.
func TestSDKResponseErrorsReader(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	python, err := findCompatiblePython()
	if err != nil {
		t.Skipf("no compatible python: %v", err)
	}
	if err := exec.Command(python, "-c", "import pydantic").Run(); err != nil {
		t.Skip("pydantic not available; skipping the Python SDK probe")
	}
	for _, mode := range []string{naming.PythonSDKResponseErrorsSDK, naming.PythonSDKResponseErrorsReader} {
		t.Run(mode, func(t *testing.T) {
			schema, apiOutput := loadUnionListsAPI(t)
			apiOutput.Naming.Python.SDKResponseErrors = mode
			root := t.TempDir()
			typesDir := filepath.Join(root, "types")
			sdkDir := filepath.Join(root, "sdk")
			typesOutput, err := pygen.Generate(schema, pygen.Options{SchemaName: sdktest.UnionListsService, Clock: nestedArraysClock})
			if err != nil {
				t.Fatalf("pygen.Generate: %v", err)
			}
			if err := pygen.WriteTypes(typesOutput, typesDir); err != nil {
				t.Fatalf("pygen.WriteTypes: %v", err)
			}
			sdkOutput, err := Generate(apiOutput, "", "", nestedArraysClock)
			if err != nil {
				t.Fatalf("Generate: %v", err)
			}
			if got, want := sdkOutput.RaisesReaderErrors, mode == naming.PythonSDKResponseErrorsReader; got != want {
				t.Fatalf("RaisesReaderErrors = %v, want %v", got, want)
			}
			if err := WriteSDK(sdkOutput, sdkDir); err != nil {
				t.Fatalf("WriteSDK: %v", err)
			}
			probe := exec.Command(python, "-c", fmt.Sprintf(responseErrorsProbe, typesDir, sdkDir, sdkOutput.PackageName, sdkOutput.SDKClassName, mode))
			if out, err := probe.CombinedOutput(); err != nil {
				t.Fatalf("Python SDK probe failed: %v\n%s", err, out)
			}
		})
	}
}

// responseErrorsProbe is formatted with the types and SDK directories, the
// SDK package, the SDK class and the sdk_response_errors value.
const responseErrorsProbe = `
import json
import sys
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer

import pydantic

sys.path.insert(0, %[1]q)
sys.path.insert(0, %[2]q)
sdk_package = __import__(%[3]q)
SDK = getattr(sdk_package, %[4]q)
SDKError = sdk_package.SDKError
reader = %[5]q == "reader"

answers = {
    "/api/circle-search/c-1": {"radius": "wide", "color": "red"},
    "/api/circle-index": [{"radius": 1}],
}


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        body = json.dumps({"data": answers[self.path], "meta": {"requestId": "req-1"}}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


server = HTTPServer(("127.0.0.1", 0), Handler)
threading.Thread(target=server.serve_forever, daemon=True).start()
sdk = SDK(sdk_package.ClientConfig(base_url="http://127.0.0.1:%%d" %% server.server_address[1]))

try:
    sdk.shape.find_circle("c-1")
except pydantic.ValidationError as err:
    assert reader, f"sdk mode raised the reader's error: {err}"
    assert any(e["loc"] == ("radius",) for e in err.errors()), err.errors()
except SDKError as err:
    assert not reader, f"reader mode raised SDKError: {err}"
    assert "response data is not a valid Circle" in str(err), str(err)
    assert isinstance(err.__cause__, pydantic.ValidationError), repr(err.__cause__)
else:
    raise AssertionError("a Circle with a text radius was read")

try:
    sdk.shape.circles_by_name()
except SDKError as err:
    assert "expected response data to be a map of Circle" in str(err), str(err)
else:
    raise AssertionError("a list was read as a map")
`
