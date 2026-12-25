package pysdkgen

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sdkgen/sdktest"
)

// TestPlTsShareLinkOption writes the Python SDK of fixture-nested-arrays-api
// as an API whose operations a share link alone reaches (#1360), and runs
// plTsShareLinkProbe against a local HTTP server: share_link is sent on every
// call, with a credential and in place of one, and is in no repr. The SDK of
// an API with none has no option.
func TestPlTsShareLinkOption(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the Python run in -short mode")
	}
	python, err := findCompatiblePython()
	if err != nil {
		t.Skipf("no compatible python: %v", err)
	}
	for _, open := range []bool{true, false} {
		_, apiOutput := loadNestedArraysAPI(t, sdktest.AddCellOperation)
		for i := range apiOutput.Endpoints {
			if op := apiOutput.Endpoints[i].Operation; op != nil {
				op.OpenToLinks = open
			}
		}
		sdkDir := filepath.Join(t.TempDir(), "sdk")
		sdkOutput := writeNestedArraysSDK(t, apiOutput, sdkDir)
		if sdkOutput.HasShareLinks != open {
			t.Fatalf("HasShareLinks = %t, want %t", sdkOutput.HasShareLinks, open)
		}
		has := "True"
		if !open {
			has = "False"
		}
		probe := exec.Command(python, "-B", "-c", fmt.Sprintf(plTsShareLinkProbe, sdkDir, sdkOutput.PackageName, sdkOutput.SDKClassName, has))
		if out, err := probe.CombinedOutput(); err != nil {
			t.Fatalf("Python SDK probe failed: %v\n%s", err, out)
		}
	}
}

// plTsShareLinkProbe is formatted with the SDK directory, package and class,
// and whether its config takes a link.
const plTsShareLinkProbe = `
import dataclasses
import json
import sys
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer

sys.path.insert(0, %[1]q)
sdk_package = __import__(%[2]q)
SDK = getattr(sdk_package, %[3]q)
ClientConfig = sdk_package.ClientConfig
AuthenticationError = sdk_package.AuthenticationError

grid_id = "0b9a4e1c-6f2d-4c1a-9b7e-2d5f8a3c1e40"
link = "link_" + "a" * 43
seen = []


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        seen.append((self.headers.get("Share-Link"), self.headers.get("Authorization"), link in self.path))
        body = json.dumps({"data": "a", "meta": {"requestId": "req-1"}}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


assert ("share_link" in {f.name for f in dataclasses.fields(ClientConfig)}) is %[4]s
if not %[4]s:
    sys.exit(0)

server = HTTPServer(("127.0.0.1", 0), Handler)
threading.Thread(target=server.serve_forever, daemon=True).start()
base = f"http://127.0.0.1:{server.server_port}"


def call(**config):
    seen.clear()
    made = ClientConfig(base_url=base, **config)
    assert link not in repr(made)
    SDK(made).grid.cell(grid_id, "a")
    assert len(seen) == 1, seen
    return seen[0]


assert call(share_link=link, auth_token="t") == (link, "Bearer t", False)
assert call(auth_token="t") == (None, "Bearer t", False)
assert call(share_link=link) == (link, None, False)
server.shutdown()
`
