package pysdkgen

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/codegen"
)

// TestRequestSignerHookEmittedAndSigns verifies the generated Python SDK
// exposes RequestSigner and ClientConfig.request_signer, and works end-to-end
// with superschematic_schema_runtime.keysig.with_keypair_signer.
func TestRequestSignerHookEmittedAndSigns(t *testing.T) {
	apiOutput := loadFixtureAPI(t)
	sdkOutput, err := Generate(apiOutput, "", "", codegen.DefaultClock())
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	outDir := t.TempDir()
	if err := WriteSDK(sdkOutput, outDir); err != nil {
		t.Fatalf("WriteSDK: %v", err)
	}

	clientSrc, err := os.ReadFile(filepath.Join(outDir, sdkOutput.PackageName, "client.py"))
	if err != nil {
		t.Fatalf("read client.py: %v", err)
	}
	for _, want := range []string{
		"RequestSigner =",
		"request_signer: RequestSigner | None = None",
		"self._request_signer",
	} {
		if !strings.Contains(string(clientSrc), want) {
			t.Errorf("client.py missing %q", want)
		}
	}

	initSrc, err := os.ReadFile(filepath.Join(outDir, sdkOutput.PackageName, "__init__.py"))
	if err != nil {
		t.Fatalf("read __init__.py: %v", err)
	}
	if !strings.Contains(string(initSrc), "RequestSigner") {
		t.Errorf("__init__.py does not export RequestSigner")
	}

	python, err := findCompatiblePython()
	if err != nil {
		t.Skipf("no compatible python: %v", err)
	}
	keysigFile, err := filepath.Abs(filepath.Join("..", "..", "..", "runtime", "schema", "python", "superschematic_schema_runtime", "keysig.py"))
	if err != nil {
		t.Fatalf("resolve keysig.py: %v", err)
	}

	pkg := sdkOutput.PackageName
	script := fmt.Sprintf(requestSignerPythonProbe,
		keysigFile,
		pkg,
		filepath.Join(outDir, pkg),
		pkg,
	)
	cmd := exec.Command(python, "-c", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generated Python SDK request_signer probe failed: %v\n%s", err, out)
	}
}

const requestSignerPythonProbe = `
import hashlib
import importlib.util
import json
import sys
import types
from unittest.mock import patch

spec = importlib.util.spec_from_file_location("keysig_probe", %q)
keysig = importlib.util.module_from_spec(spec)
sys.modules[spec.name] = keysig
spec.loader.exec_module(keysig)

package = types.ModuleType(%q)
package.__path__ = [%q]
sys.modules[package.__name__] = package

from %s.client import ClientConfig, SyncHTTPClient

seed = bytes(range(1, 33))
signer = keysig.with_keypair_signer(
    seed,
    algorithm="ed25519",
    voucher=lambda: "voucher.jws.token",
)

client = SyncHTTPClient(ClientConfig(
    base_url="https://api.example.com",
    request_signer=signer,
))

captured = {}
def fake_execute(req, *args, **kwargs):
    captured["method"] = req.get_method()
    captured["url"] = req.full_url
    captured["headers"] = {k.lower(): v for k, v in req.header_items()}
    captured["body"] = req.data or b""
    return {"ok": True}

with patch.object(client, "_execute", side_effect=fake_execute):
    result = client.request("POST", "/api/items", query_params={"limit": "10"}, body={"title": "hello"})

assert result == {"ok": True}
auth = captured["headers"].get("authorization")
assert auth and auth.startswith("KeySig v1,"), auth
assert captured["headers"].get("x-identity-voucher") == "voucher.jws.token"
parsed = keysig.parse_header(auth)
expected_hash = hashlib.sha256(captured["body"]).hexdigest()
assert parsed.body_sha256 == expected_hash, (parsed.body_sha256, expected_hash)
canonical = keysig.canonical_string("POST", "api.example.com", "/api/items?limit=10", expected_hash, parsed.ts, parsed.nonce)
assert keysig.verify_signature(parsed.alg, parsed.pub, parsed.sig, canonical)
`
