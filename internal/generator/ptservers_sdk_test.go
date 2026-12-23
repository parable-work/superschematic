package generator

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
)

var (
	//go:embed testdata/pt_servers_sdk/main.ts
	ptServersSDKTypeScript string
	//go:embed testdata/pt_servers_sdk/main.go.txt
	ptServersSDKGo string
	//go:embed testdata/pt_servers_sdk/main.py
	ptServersSDKPython string
	//go:embed testdata/pt_servers_sdk/main.rs
	ptServersSDKRust string
)

// TestPtServersSDKsSendNullApartFromAbsent: each generated SDK sends the
// parent of a Tree's moveTo as absent, as null and as a value, which say
// three things (#1360). The server answers which it was sent.
func TestPtServersSDKsSendNullApartFromAbsent(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated SDKs' builds in -short mode")
	}
	const db, api = "fixture-pt-servers-db", "fixture-pt-servers-api"
	every := map[string]any{}
	for _, language := range []string{"go", "typescript", "python", "rust"} {
		every[language] = map[string]any{"enabled": true}
	}
	root := testpaths.TempDir(t)
	batchOpRun(t, db, api, root, func(db, api *schemaconfig.SchemaConfig) {
		db.Outputs["types"], api.Outputs["types"], api.Outputs["sdk"] = every, every, every
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var sent map[string]*string
		if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
			t.Error(err)
		}
		said := "absent"
		if parent, ok := sent["parent"]; ok && parent == nil {
			said = "null"
		} else if ok {
			said = *parent
		}
		if _, ok := sent["before"]; ok {
			said += " with a before"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"data":{"parent":null,"position":%q},"meta":{"requestId":"req-1"}}`, said)
	}))
	defer server.Close()
	for _, language := range []struct {
		name string
		run  func(batchOpSDK, *testing.T, string) string
		main string
	}{
		{"typescript", batchOpSDK.typeScript, ptServersSDKTypeScript},
		{"go", batchOpSDK.golang, ptServersSDKGo},
		{"python", batchOpSDK.python, ptServersSDKPython},
		{"rust", batchOpSDK.rust, ptServersSDKRust},
	} {
		t.Run(language.name, func(t *testing.T) {
			const want = "absent\nabsent\nnull\np1\n"
			if got := language.run(batchOpSDK{root, db, api, language.main}, t, server.URL); got != want {
				t.Errorf("the SDK sent\n%s\nwant\n%s", got, want)
			}
		})
	}
}
