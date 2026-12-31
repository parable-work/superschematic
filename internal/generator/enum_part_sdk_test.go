package generator

import (
	_ "embed"
	"fmt"
	"net/http"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/checktest"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// The programs that call each SDK of fixture-enum-part-api.
var (
	//go:embed testdata/enum_part_sdk/main.ts
	enumPartSDKTypeScript string
	//go:embed testdata/enum_part_sdk/main.go.txt
	enumPartSDKGo string
	//go:embed testdata/enum_part_sdk/main.py
	enumPartSDKPython string
	//go:embed testdata/enum_part_sdk/main.rs
	enumPartSDKRust string
)

// TestEnumPartThroughTheSDKs calls an operation whose query values may each
// hold a part of an enum, with each generated SDK: one that a value's in
// leaves out never leaves the client, which names the ones that are allowed.
func TestEnumPartThroughTheSDKs(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated SDKs' builds in -short mode")
	}
	root := testpaths.TempDir(t)
	buildFixtures(t, root, []string{checktest.PartFixture}, func(map[string]*ir.Schema, map[string]*schemaconfig.SchemaConfig) {})
	refused := func(name, members string) string {
		return fmt.Sprintf("refused: {\"%s\":[{\"validator\":\"in\",\"message\":\"must be one of: %s\"}]}\n", name, members)
	}
	calls := "sent: push\n" + refused("must", "push, email") + refused("again", "push")
	programs := sdkPrograms{
		api: checktest.PartFixture, env: "PART_URL",
		typescript: enumPartSDKTypeScript, golang: enumPartSDKGo, python: enumPartSDKPython, rust: enumPartSDKRust,
		// The Rust SDK says what is wrong with a request in one text.
		said: map[string]string{"rust": "sent: push\nrefused: must must be one of: push, email\nrefused: again must be one of: push\n"},
	}
	programs.run(t, root, func(t *testing.T) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got := r.Method + " " + r.URL.RequestURI(); got != "GET /api/notices/by/push?must=push" {
				t.Errorf("an SDK sent %s", got)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"data":{"channel":"push","again":null},"meta":{"requestId":"req-7"}}`)
		})
	}, calls)
}
