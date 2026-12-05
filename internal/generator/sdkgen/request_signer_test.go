package sdkgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/codegen"
)

// TestRequestSignerHookEmittedAndSigns verifies the generated TypeScript SDK
// exposes SignedRequestInput, RequestSigner, and AuthConfig.signRequest, and
// signs outbound JSON requests with the exact serialized body bytes when paired
// with runtime/http/typescript's withKeypairSigner helper.
func TestRequestSignerHookEmittedAndSigns(t *testing.T) {
	_, apiOutput, parseable := loadFixtureAPI(t)
	clock := codegen.DefaultClock()

	sdkOutput, err := Generate(apiOutput, parseable, clock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	outDir := t.TempDir()
	if err := WriteSDKWithTools(sdkOutput, apiOutput, outDir, clock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}

	typesSrc, err := os.ReadFile(filepath.Join(outDir, "types.ts"))
	if err != nil {
		t.Fatalf("read types.ts: %v", err)
	}
	for _, want := range []string{
		"export interface SignedRequestInput",
		"export type RequestSigner =",
		"signRequest?: RequestSigner;",
	} {
		if !strings.Contains(string(typesSrc), want) {
			t.Errorf("types.ts missing %q", want)
		}
	}

	clientSrc, err := os.ReadFile(filepath.Join(outDir, "client.ts"))
	if err != nil {
		t.Fatalf("read client.ts: %v", err)
	}
	if !strings.Contains(string(clientSrc), "this.config.auth?.signRequest") {
		t.Errorf("client.ts missing this.config.auth?.signRequest invocation")
	}

	bunPath, err := exec.LookPath("bun")
	if err != nil {
		t.Skip("bun not in PATH; skipping runtime signRequest check")
	}

	keysigPath, err := filepath.Abs(filepath.Join("..", "..", "..", "runtime", "http", "typescript", "src", "keysig.ts"))
	if err != nil {
		t.Fatalf("resolve keysig.ts: %v", err)
	}

	probe := filepath.Join(outDir, "probe_signer.ts")
	script := `import { HttpClient } from './client.ts';
import { withKeypairSigner, verifySignature, parseKeySigHeader, bodySha256, canonicalString } from '` + filepath.ToSlash(keysigPath) + `';

const seed = new Uint8Array(32);
for (let i = 0; i < 32; i++) seed[i] = i + 1;

let captured: Request | undefined;
const mockFetch = async (input: RequestInfo | URL, init?: RequestInit): Promise<Response> => {
  captured = new Request(input, init);
  return new Response(JSON.stringify({ data: { ok: true }, meta: { requestId: 'req-1' } }), {
    status: 200,
    headers: { 'Content-Type': 'application/json' },
  });
};

const client = new HttpClient({
  baseUrl: 'https://api.example.com',
  fetch: mockFetch as typeof fetch,
  auth: withKeypairSigner(seed, {
    algorithm: 'ed25519',
    voucher: () => 'voucher.jws.token',
  }),
});

await client.post('/api/items', { title: 'hello' }, {
  params: { limit: 10 },
});

if (!captured) throw new Error('expected fetch to be called');
const authHeader = captured.headers.get('Authorization');
if (!authHeader) throw new Error('missing Authorization header');
const voucher = captured.headers.get('X-Identity-Voucher');
if (voucher !== 'voucher.jws.token') throw new Error('unexpected voucher: ' + voucher);
const rawBody = new Uint8Array(await captured.arrayBuffer());
const parsed = parseKeySigHeader(authHeader);
const expectedHash = bodySha256(rawBody);
if (parsed.bodySha256 !== expectedHash) {
  throw new Error('body_sha256 mismatch: ' + parsed.bodySha256 + ' != ' + expectedHash);
}
const canonical = canonicalString('POST', 'api.example.com', '/api/items?limit=10', expectedHash, parsed.ts, parsed.nonce);
const ok = await verifySignature(parsed.alg, parsed.pub, parsed.sig, canonical);
if (!ok) throw new Error('KeySig verification failed on generated TS SDK request');
`
	if err := os.WriteFile(probe, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bunPath, "run", probe)
	cmd.Dir = outDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("bun signRequest probe failed: %v\n%s", err, out)
	}
}
