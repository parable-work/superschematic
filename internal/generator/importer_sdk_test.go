package generator

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// The programs that call each SDK of importerAPI: each writes one line a
// call, which importerSDKCalls gives for all four.
var (
	//go:embed testdata/importer_sdk/main.ts
	importerSDKTypeScript string
	//go:embed testdata/importer_sdk/main.go.txt
	importerSDKGo string
	//go:embed testdata/importer_sdk/main.py
	importerSDKPython string
	//go:embed testdata/importer_sdk/main.rs
	importerSDKRust string
)

// importerSDKCalls is what each program writes.
const importerSDKCalls = `started: queued people.csv, 0 lines: 0 0 0 0, ignores ["Phone"]
again: queued people.csv, 0 lines: 0 0 0 0
refused: 403 import_caller
read: done people.csv, 3 lines: 1 0 1 1
line: 3 refused 422 validation_failed {"name":[{"validator":"required"}]}
lines: 1 created, 2 skipped, 3 refused
cancelled: cancelled
`

// TestImporterThroughTheSDKs starts, reads and cancels an import (#820) of
// importerAPI with each generated SDK, against one server that answers as
// the generated ones do. Every start sends an Idempotency-Key: the one its
// caller names, or one the SDK makes.
func TestImporterThroughTheSDKs(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated SDKs' builds in -short mode")
	}
	every := map[string]any{}
	for _, language := range []string{"go", "typescript", "python", "rust"} {
		every[language] = map[string]any{"enabled": true}
	}
	root := testpaths.TempDir(t)
	buildFixtures(t, root, []string{importerFiles, importerDB, importerAPI}, func(_ map[string]*ir.Schema, configs map[string]*schemaconfig.SchemaConfig) {
		configs[importerDB].Outputs["types"], configs[importerAPI].Outputs["types"], configs[importerAPI].Outputs["sdk"] = every, every, every
	})
	sdkPrograms{
		db: importerDB, api: importerAPI, env: "IMPORTER_URL",
		typescript: importerSDKTypeScript, golang: importerSDKGo, python: importerSDKPython, rust: importerSDKRust,
	}.run(t, root, importerSDKServer, importerSDKCalls)
}

// importerSDKServer answers the routes of one importer.
func importerSDKServer(t *testing.T) http.Handler {
	// An SDK names the import by its UUID in either of superscalar's forms.
	const id, short = "018f0000-0000-7000-8000-000000000001", "2wLIRxqmq3AUo6vl2OW37"
	run := func(state, more string) string {
		return fmt.Sprintf(`{"id":%q,"state":%q,"existing":"skip","dryRun":true,"fileName":"people.csv","columns":{"Email":"handle"},"ignoredColumns":["Phone"],"startedBy":"018f0000-0000-7000-8000-00000000000a","createdAt":"2026-01-02T03:04:05Z",%s}`, id, state, more)
	}
	line := func(n int, more string) string {
		return fmt.Sprintf(`{"id":"018f0000-0000-7000-8000-00000000001%d","line":%d,%s}`, n, n, more)
	}
	refused := line(3, `"outcome":"refused","status":422,"code":"validation_failed","detail":"name: required","errors":{"name":[{"validator":"required"}]}`)
	answer := func(w http.ResponseWriter, data string) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"data":%s,"meta":{"requestId":"req-7"}}`, data)
	}
	starts := 0
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/contact-imports", func(w http.ResponseWriter, r *http.Request) {
		file, header, err := r.FormFile("file")
		if err != nil {
			t.Errorf("a start was sent without its file: %v", err)
			return
		}
		content, _ := io.ReadAll(file)
		if string(content) != "Email,name\nann@example.com,Aé\n" {
			t.Errorf("the file was sent as %q", content)
		}
		key, data := r.Header.Get("Idempotency-Key"), r.FormValue("data")
		starts++
		switch {
		case starts == 1 && (key != "file-7" || !sameJSON(data, `{"columns":{"Email":"handle","Notes":null},"existing":"skip","dryRun":true}`)):
			t.Errorf("the start was sent as %s with the key %q", data, key)
		case starts > 1 && (len(key) != 36 || !sameJSON(data, `{}`)):
			t.Errorf("start %d was sent as %s with the key %q", starts, data, key)
		}
		if header.Filename == "service.csv" {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"type":"about:blank","title":"Forbidden","status":403,"detail":"Only a person starts an import","code":"import_caller","requestId":"req-7"}`)
			return
		}
		answer(w, run("queued", `"lineCount":0,"created":0,"updated":0,"skipped":0,"refused":0`))
	})
	mux.HandleFunc("GET /api/contact-imports/{id}", func(w http.ResponseWriter, r *http.Request) {
		if got := r.PathValue("id"); got != id && got != short {
			t.Errorf("the import was read as %q", got)
		}
		answer(w, run("done", `"lineCount":3,"created":1,"updated":0,"skipped":1,"refused":1,"finishedAt":"2026-01-02T03:05:05Z"`))
	})
	mux.HandleFunc("GET /api/contact-imports/{id}/lines", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("filter[outcome]"); got != "refused" {
			t.Errorf("the lines were asked for with the outcome %q", got)
		}
		answer(w, `{"items":[`+refused+`],"next":null}`)
	})
	mux.HandleFunc("GET /api/contact-imports/{id}/lines/export-lines", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = io.WriteString(w, line(1, `"outcome":"created","rowId":"7"`)+"\n"+line(2, `"outcome":"skipped"`)+"\n"+refused+"\n"+`{"$end":{"rows":3}}`+"\n")
	})
	mux.HandleFunc("POST /api/contact-imports/{id}/cancel", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, run("cancelled", `"lineCount":0,"created":0,"updated":0,"skipped":0,"refused":0`))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("no route of an importer is %s %s", r.Method, r.URL)
		http.NotFound(w, r)
	})
	return mux
}

// sameJSON reports whether two documents hold the same value.
func sameJSON(a, b string) bool {
	var x, y any
	return json.Unmarshal([]byte(a), &x) == nil && json.Unmarshal([]byte(b), &y) == nil && reflect.DeepEqual(x, y)
}
