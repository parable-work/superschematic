package generator

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
)

// The programs that call each SDK of batchOpAPI: each writes one line a
// call, which batchOpSDKCalls gives for all four.
var (
	//go:embed testdata/batch_op_sdk/main.ts
	batchOpSDKTypeScript string
	//go:embed testdata/batch_op_sdk/main.go.txt
	batchOpSDKGo string
	//go:embed testdata/batch_op_sdk/main.py
	batchOpSDKPython string
	//go:embed testdata/batch_op_sdk/main.rs
	batchOpSDKRust string
)

// batchOpSDKCalls is what each program writes. An export's line holds the
// titles its loop had, then how it ended: "." for a loop that ended without
// an error, else the problem's code or "cut".
const batchOpSDKCalls = `whole: Aé B C D E .
fails: Aé B internal_error 500 req-7
cut: Aé B cut
dropped: Aé B cut
refused: forbidden
left: Aé B, and the request ended
batch: ok Renamed, forbidden 403 "not yours"
aborted: forbidden {"batch":{"id":"018f0000-0000-7000-8000-000000000002","index":1}}
`

// TestBatchOpThroughTheSDKs calls a batch (#819) and an export (#820) of
// batchOpAPI with each generated SDK, against one server that answers as
// the generated ones do: an export is read row by row as an iterator, whose
// loop ends without an error only when the export said it was whole, and a
// loop left early ends the request.
func TestBatchOpThroughTheSDKs(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated SDKs' builds in -short mode")
	}
	every := map[string]any{}
	for _, language := range []string{"go", "typescript", "python", "rust"} {
		every[language] = map[string]any{"enabled": true}
	}
	root := testpaths.TempDir(t)
	batchOpRun(t, root, func(db, api *schemaconfig.SchemaConfig) {
		db.Outputs["types"], api.Outputs["types"], api.Outputs["sdk"] = every, every, every
	})
	sdkPrograms{
		db: batchOpDB, api: batchOpAPI, env: "BATCH_OP_URL",
		typescript: batchOpSDKTypeScript, golang: batchOpSDKGo, python: batchOpSDKPython, rust: batchOpSDKRust,
	}.run(t, root, batchOpSDKServer, batchOpSDKCalls)
}

// sdkPrograms are the programs that call the four SDKs of one API, each of
// which reads its server's URL from env.
type sdkPrograms struct {
	// db is the API's database, "" for none.
	db, api, env                     string
	typescript, golang, python, rust string
	// said is what a language's program writes where it is not what the
	// others do.
	said map[string]string
}

// run runs each program against its own server, and compares what it wrote
// with want. The SDKs, and the types of db and api, are built in root.
func (p sdkPrograms) run(t *testing.T, root string, server func(t *testing.T) http.Handler, want string) {
	for _, language := range []struct {
		name string
		run  func(t *testing.T, root, url string) string
	}{
		{"typescript", p.runTypeScript},
		{"go", p.runGo},
		{"python", p.runPython},
		{"rust", p.runRust},
	} {
		t.Run(language.name, func(t *testing.T) {
			server := httptest.NewServer(server(t))
			defer server.Close()
			want := want
			if own := p.said[language.name]; own != "" {
				want = own
			}
			if got := language.run(t, root, server.URL); got != want {
				t.Errorf("the SDK's calls went\n%s\nwant\n%s", got, want)
			}
		})
	}
}

// batchOpSDKServer answers an export by the title its filter names, and a
// batch by its onError.
func batchOpSDKServer(t *testing.T) http.Handler {
	row := func(title string) string {
		line, err := json.Marshal(map[string]any{
			"id": "018f0000-0000-7000-8000-000000000001", "boardId": "018f0000-0000-7000-8000-00000000000a",
			"title": title, "note": nil, "priority": 1, "status": "open", "createdAt": "2026-01-02T03:04:05Z",
		})
		if err != nil {
			t.Error(err)
		}
		return string(line) + "\n"
	}
	problem := func(status int, code, detail, more string) string {
		return fmt.Sprintf(`{"type":"about:blank","title":%q,"status":%d,"detail":%q,"code":%q,"requestId":"req-7"%s}`, http.StatusText(status), status, detail, code, more)
	}
	refuse := func(w http.ResponseWriter, body string) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(body))
	}
	left := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/boards/{boardId}/tasks/export-tasks", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("sort"); got != "-priority" {
			t.Errorf("the export was asked for with sort %q", got)
		}
		title := r.URL.Query().Get("filter[title]")
		if title == "refused" {
			refuse(w, problem(http.StatusForbidden, "forbidden", "not yours", ""))
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		send := func(text string) bool {
			_, err := w.Write([]byte(text))
			w.(http.Flusher).Flush()
			return err == nil
		}
		two := row("Aé") + row("B")
		// A chunk ends inside the é, and the next inside a line.
		at := strings.Index(two, "é") + 1
		send(two[:at])
		send(two[at : len(two)-9])
		send(two[len(two)-9:])
		switch title {
		case "whole":
			send(row("C") + row("D"))
			send(row("E") + `{"$end":{"rows":5}}` + "\n")
		case "fails":
			send(`{"$error":` + problem(http.StatusInternalServerError, "internal_error", "Something went wrong", "") + "}\n")
		case "cut":
		case "dropped":
			// A connection cut off errors the client's stream, and a stream
			// that errors drops what it took in and nobody read yet, so the
			// client has the time to read the rows before it.
			time.Sleep(500 * time.Millisecond)
			panic(http.ErrAbortHandler)
		case "left":
			for r.Context().Err() == nil && send(row("more")) {
				time.Sleep(time.Millisecond)
			}
			close(left)
		default:
			t.Errorf("the export was asked for with the title %q", title)
		}
	})
	mux.HandleFunc("GET /left", func(w http.ResponseWriter, _ *http.Request) {
		select {
		case <-left:
			_, _ = w.Write([]byte("ended"))
		case <-time.After(20 * time.Second):
			_, _ = w.Write([]byte("goes on"))
		}
	})
	mux.HandleFunc("POST /api/tasks/batch-update-task", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			IDs     []string
			Input   struct{ Title string }
			OnError string
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.IDs) != 2 || body.Input.Title != "Renamed" || r.Header.Get("Idempotency-Key") == "" {
			t.Errorf("the batch was sent as %+v (%v) with the key %q", body, err, r.Header.Get("Idempotency-Key"))
			return
		}
		if body.OnError != "continue" {
			refuse(w, problem(http.StatusForbidden, "forbidden", "not yours", `,"details":{"batch":{"id":"018f0000-0000-7000-8000-000000000002","index":1}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"data":{"results":[{"id":%q,"ok":true,"value":%s},{"id":%q,"ok":false,"problem":%s}]},"meta":{"requestId":"req-8"}}`,
			body.IDs[0], strings.TrimSpace(row("Renamed")), body.IDs[1], problem(http.StatusForbidden, "forbidden", "not yours", ""))
	})
	return mux
}

// batchOpSDKCommand runs a command in dir and returns what it wrote.
func batchOpSDKCommand(t *testing.T, dir string, env []string, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), env...)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("%s %s: %v\n%s%s", name, strings.Join(args, " "), err, stdout.String(), stderr.String())
	}
	return stdout.String()
}

// batchOpSDKFile writes one file, and the directories above it.
func batchOpSDKFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (p sdkPrograms) runTypeScript(t *testing.T, root, url string) string {
	bun, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun not available: %v", err))
	}
	// The generated ORM's imports resolve to this checkout's HTTP runtime,
	// which a consumer reads from its dist/.
	testpaths.BuildHTTPRuntime(t, bun, testpaths.Local(t))
	install := exec.Command(bun, "install")
	install.Dir = root
	if out, err := install.CombinedOutput(); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun install failed (likely offline): %v\n%s", err, out))
	}
	for _, service := range []string{p.db, p.api} {
		if service == "" {
			continue
		}
		batchOpSDKCommand(t, filepath.Join(root, "types", "typescript", service), nil, bun, "x", "tsc")
	}
	sdk := SDKDir(root, "typescript", p.api)
	batchOpSDKFile(t, filepath.Join(sdk, "calls.ts"), p.typescript)
	batchOpSDKCommand(t, sdk, nil, bun, "x", "tsc", "--noEmit")
	return batchOpSDKCommand(t, sdk, []string{p.env + "=" + url}, bun, "run", "calls.ts")
}

func (p sdkPrograms) runGo(t *testing.T, root, url string) string {
	sdk := SDKDir(root, "go", p.api)
	batchOpSDKFile(t, filepath.Join(sdk, "calls", "main.go"), p.golang)
	env := []string{"CGO_LDFLAGS=" + archiveLDFlags(t), p.env + "=" + url}
	batchOpSDKCommand(t, sdk, env, "go", "mod", "tidy")
	batchOpSDKCommand(t, sdk, env, "go", "vet", "./...")
	return batchOpSDKCommand(t, sdk, env, "go", "run", "./calls")
}

func (p sdkPrograms) runPython(t *testing.T, root, url string) string {
	python := pythonWithPydantic(t)
	program := filepath.Join(t.TempDir(), "calls.py")
	batchOpSDKFile(t, program, p.python)
	path := strings.Join([]string{
		SDKDir(root, "python", p.api), TypesDir(root, "python", p.api), TypesDir(root, "python", p.db),
	}, string(os.PathListSeparator))
	return batchOpSDKCommand(t, root, []string{p.env + "=" + url, "PYTHONPATH=" + path, "PYTHONIOENCODING=utf-8"}, python, program)
}

func (p sdkPrograms) runRust(t *testing.T, root, url string) string {
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the Rust SDK's calls")
	}
	sdk := SDKDir(root, "rust", p.api)
	manifest, err := os.ReadFile(filepath.Join(sdk, "Cargo.toml"))
	if err != nil {
		t.Fatal(err)
	}
	// A second run over the same root finds the manifest the first one left.
	if !strings.Contains(string(manifest), "[dev-dependencies]") {
		batchOpSDKFile(t, filepath.Join(sdk, "Cargo.toml"), string(manifest)+`
[dev-dependencies]
tokio = { version = "1", features = ["macros", "rt"] }

`+testpaths.RustPatch(testpaths.Local(t), naming.Default()))
	}
	batchOpSDKFile(t, filepath.Join(sdk, "examples", "calls.rs"), p.rust)
	batchOpSDKCommand(t, sdk, nil, cargo, "clippy", "--all-targets", "--", "-D", "warnings")
	return batchOpSDKCommand(t, sdk, []string{p.env + "=" + url}, cargo, "run", "--quiet", "--example", "calls")
}
