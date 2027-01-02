package registry

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

func TestAPIDecoratorArgsAreCurrent(t *testing.T) {
	bun, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, "bun not installed")
	}
	pkg := filepath.Join(testpaths.RepoRoot(t), "packages", "schema-config")
	if _, err := os.Stat(filepath.Join(pkg, "node_modules")); err != nil {
		testpaths.RequireOrSkipTS(t, "packages/schema-config dependencies not installed (run bun install in packages/)")
	}

	out := filepath.Join(t.TempDir(), "api-decorator-args.json")
	cmd := exec.Command(bun, "run", "gen-decorator-args", out)
	cmd.Dir = pkg
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("regenerating API decorator Args: %v\n%s", err, output)
	}
	generated, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(generated, apiDecoratorArgsJSON) {
		t.Error("registry/api-decorator-args.json is stale; run cd packages/schema-config && bun run gen-decorator-args")
	}
}

// Set every field that Go decodes. Adding even an optional field to TS
// must require a corresponding decoder update after regeneration.
func TestAPIDecoratorArgsMatchDecoders(t *testing.T) {
	key, ttl := "principal", "2h"
	configs := map[string]any{
		"rateLimit":        rateLimitOptions{RequestsPerMinute: 20, Key: &key},
		"bodyLimit":        bodyLimitOptions{Megabytes: 3},
		"timeout":          timeoutOptions{Seconds: 10},
		"hmacVerified":     hmacVerifiedOptions{Provider: "signer"},
		"httpBinaryStream": ir.HTTPBinaryStreamDef{ContentType: "image/png", ResponseHeaders: []string{"X-Count"}},
		"idempotent":       idempotentOptions{TTL: &ttl, Required: true},
		"paginated":        ir.OperationPage{DefaultLimit: 2, MaxLimit: 12, DefaultSort: "-id"},
	}
	if len(configs) != len(apiDecoratorArgs) {
		t.Fatal("exercise all generated API decorator Args")
	}
	reg := New(naming.Naming{})
	for name, cfg := range configs {
		spec, ok := reg.Decorator(name, TargetOperation)
		if !ok || spec.compiledArgs == nil || !bytes.Equal(spec.Args, apiDecoratorArgs[name].Args) {
			t.Fatalf("@%s missing generated Args", name)
		}
		if name == "rateLimit" || name == "bodyLimit" || name == "timeout" {
			set, ok := reg.Decorator(name, TargetOperationSet)
			if !ok || !bytes.Equal(spec.Args, set.Args) {
				t.Fatalf("@%s missing generated Args on the operation set", name)
			}
		}
		raw, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatal(err)
		}
		schema := spec.compiledArgs
		if schema.Ref != nil {
			schema = schema.Ref
		}
		if len(schema.Properties) != len(obj) {
			t.Errorf("@%s declares %d options but decoder supplies %s", name, len(schema.Properties), raw)
		}
		args := []any{obj}
		if err := spec.ValidateArgs(args); err != nil {
			t.Fatalf("@%s(%s): %v", name, raw, err)
		}
		if err := spec.Apply(Node{Field: &ir.FieldDef{}}, args, Site{}); err != nil {
			t.Errorf("@%s(%s): %v", name, raw, err)
		}
		obj["typo"] = true
		if err := spec.ValidateArgs(args); err == nil {
			t.Errorf("@%s accepted unknown option", name)
		}
	}
}

func TestAPIDecoratorArgsDiagnostics(t *testing.T) {
	reg := New(naming.Naming{})
	for _, tc := range []struct {
		name string
		args []any
		want string
	}{
		{"rateLimit", nil, "@rateLimit takes exactly one config object"},
		{"rateLimit", []any{map[string]any{"requestsPerMinute": "many"}}, "@rateLimit requires a literal requestsPerMinute"},
		{"rateLimit", []any{map[string]any{"requestsPerMinute": 2, "key": false}}, `@rateLimit key must be "ip", "principal" or a key an extension registers, not false`},
		{"bodyLimit", []any{map[string]any{}}, "@bodyLimit requires a literal megabytes"},
		{"timeout", []any{3}, "@timeout config must be an object literal"},
		{"hmacVerified", []any{map[string]any{"provider": nil}}, "@hmacVerified requires a literal provider"},
		{"httpBinaryStream", []any{map[string]any{}}, `@httpBinaryStream requires a contentType, such as "application/vnd.apache.arrow.stream"`},
		{"httpBinaryStream", []any{map[string]any{"contentType": 42}}, `@httpBinaryStream contentType must be a string literal, such as "application/vnd.apache.arrow.stream"`},
		{"httpBinaryStream", []any{map[string]any{"contentType": "image/png", "responseHeaders": []any{false}}}, "@httpBinaryStream responseHeaders must be a non-empty list of header names"},
		{"httpBinaryStream", []any{map[string]any{"headers": []any{}}}, `@httpBinaryStream has no option "headers"; it takes contentType and responseHeaders`},
	} {
		spec, _ := reg.Decorator(tc.name, TargetOperation)
		if err := spec.ValidateArgs(tc.args); err == nil || err.Error() != tc.want {
			t.Errorf("@%s(%v): got %v, want %s", tc.name, tc.args, err, tc.want)
		}
	}
}
