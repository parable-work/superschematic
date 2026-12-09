package console_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/console"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// TestSiteScriptParses checks the pages' script parses, with Node.js: the
// binary carries it as it is, with no build that would catch a slip.
func TestSiteScriptParses(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		testpaths.RequireOrSkipTS(t, "node not available")
		return
	}
	script, err := filepath.Abs(filepath.Join("site", "app.js"))
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(node, "--check", script).CombinedOutput(); err != nil {
		t.Fatalf("node --check %s: %v\n%s", script, err, out)
	}
}

// trace is a trace ID the shop's lines below carry.
const trace = "4bf92f3577b34da6a3ce929d0e0e4736"

// writeLines writes stack dev's output, as its provisioner writes it, a
// piece at a time, to the log's tee, and returns what reached the
// terminal.
func writeLines(t *testing.T, log *console.OutputLog, pieces ...string) string {
	t.Helper()
	var terminal bytes.Buffer
	w := log.Tee(&terminal)
	for _, p := range pieces {
		if _, err := io.WriteString(w, p); err != nil {
			t.Fatal(err)
		}
	}
	return terminal.String()
}

// TestOutputLog keeps each process's lines by the name in front of each,
// stack dev's own under its name, a line written in pieces once it ends,
// and each JSON line's trace and request; it keeps the last lines alone,
// pages them after a line, and gathers a trace's lines across processes.
func TestOutputLog(t *testing.T) {
	log := console.NewOutputLog(3)
	pieces := []string{
		"Running stack shop-stack environment Dev\n",
		"[shop-api] {\"level\":\"info\",\"msg\":\"request\",\"trace_id\":\"" + trace + "\",\"request_id\":\"r1\"}\n",
		"[shop-orders-fulfil-orders] {\"msg\":\"handled\",\"trace_id\":\"" + trace + "\"}\n[shop-api] liste",
		"ning on :8080\n",
		"[shop-api] {\"msg\":\"no trace\",\"trace_id\":\"not-hex\"}\n",
		"[shop-api] plain\n",
	}
	if terminal := writeLines(t, log, pieces...); terminal != strings.Join(pieces, "") {
		t.Errorf("the terminal got %q", terminal)
	}
	processes := log.Processes("shop-db-worker")
	if got := fmt.Sprint(processes); !strings.Contains(got, "{shop-api 4 ") || !strings.Contains(got, "{shop-db-worker 0 }") ||
		!strings.Contains(got, "{shop-orders-fulfil-orders 1 ") || !strings.Contains(got, "{stack dev 1 ") {
		t.Errorf("Processes = %s", got)
	}
	lines := log.Lines("shop-api", 0, 10)
	if len(lines) != 3 || lines[0].Text != "listening on :8080" || lines[2].Text != "plain" || lines[1].TraceID != "" {
		t.Fatalf("shop-api keeps %+v; want its last three lines", lines)
	}
	if after := log.Lines("shop-api", lines[0].Seq, 1); len(after) != 1 || after[0].Seq != lines[1].Seq {
		t.Errorf("the line after %d: %+v", lines[0].Seq, after)
	}
	if after := log.Lines("shop-api", lines[2].Seq, 10); len(after) != 0 {
		t.Errorf("after the last line: %+v", after)
	}
	if none := log.Lines("shop-web", 0, 10); len(none) != 0 {
		t.Errorf("a process with no line: %+v", none)
	}
	// shop-api's first line, which carried the trace, is no longer kept.
	got := log.Trace(trace)
	if len(got) != 1 || got[0].Process != "shop-orders-fulfil-orders" {
		t.Errorf("Trace = %+v", got)
	}
	traces := log.Traces(10)
	if len(traces) != 1 || traces[0].TraceID != trace || traces[0].Lines != 1 || strings.Join(traces[0].Processes, ",") != "shop-orders-fulfil-orders" {
		t.Errorf("Traces = %+v", traces)
	}

	whole := console.NewOutputLog(0)
	writeLines(t, whole, pieces...)
	got = whole.Trace(trace)
	if len(got) != 2 || got[0].Process != "shop-api" || got[0].RequestID != "r1" || got[1].Process != "shop-orders-fulfil-orders" {
		t.Errorf("Trace across processes = %+v", got)
	}
}

// TestOutputHandler serves the processes, a process's lines after a line,
// a trace's lines, with a link to Cloud Trace on gcp, and refuses what is
// no trace ID.
func TestOutputHandler(t *testing.T) {
	log := console.NewOutputLog(0)
	writeLines(t, log,
		"[shop-api] {\"msg\":\"request\",\"trace_id\":\""+trace+"\"}\n",
		"[shop-api] second\n",
		"[shop-orders-fulfil-orders] {\"msg\":\"handled\",\"trace_id\":\""+trace+"\"}\n")
	env := describeShop(t)
	h := console.Serve(console.Config{Environment: env, Output: log})

	code, body := get(t, h, http.MethodGet, "127.0.0.1", "/api/processes")
	if code != http.StatusOK || !strings.Contains(body, `"process": "shop-orders-ship-orders"`) || !strings.Contains(body, `"process": "stack dev"`) ||
		strings.Contains(body, `"process": "shop-db"`) {
		t.Errorf("processes: %d %s", code, body)
	}
	code, body = get(t, h, http.MethodGet, "127.0.0.1", "/api/processes/shop-api/output?after=1")
	var page console.ProcessLines
	if err := json.Unmarshal([]byte(body), &page); err != nil || code != http.StatusOK || len(page.Lines) != 1 || page.Lines[0].Text != "second" || page.Next != 2 {
		t.Errorf("output after 1: %d %s", code, body)
	}
	code, body = get(t, h, http.MethodGet, "127.0.0.1", "/api/processes/shop-api/output?after=9")
	if err := json.Unmarshal([]byte(body), &page); err != nil || code != http.StatusOK || len(page.Lines) != 0 || page.Next != 9 {
		t.Errorf("output after the last: %d %s", code, body)
	}
	for _, path := range []string{"/api/processes/shop-api/output?after=x", "/api/processes/shop-api/output?limit=0", "/api/traces/" + strings.ToUpper(trace)} {
		if code, body := get(t, h, http.MethodGet, "127.0.0.1", path); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", path, code, body)
		}
	}
	code, body = get(t, h, http.MethodGet, "127.0.0.1", "/api/traces/"+trace)
	var tr console.Trace
	if err := json.Unmarshal([]byte(body), &tr); err != nil || code != http.StatusOK || len(tr.Lines) != 2 || tr.Link != "" {
		t.Errorf("trace: %d %s", code, body)
	}
	if code, body := get(t, h, http.MethodGet, "127.0.0.1", "/api/traces"); code != http.StatusOK || !strings.Contains(body, trace) {
		t.Errorf("traces: %d %s", code, body)
	}

	env.TraceLink = "https://console.cloud.google.com/traces/list?project=acme-prod&tid={traceId}"
	_, body = get(t, console.Serve(console.Config{Environment: env, Output: log}), http.MethodGet, "127.0.0.1", "/api/traces/"+trace)
	if !strings.Contains(body, `"link": "https://console.cloud.google.com/traces/list?project=acme-prod&tid=`+trace+`"`) {
		t.Errorf("a trace on gcp: %s", body)
	}

	if code, body := get(t, console.Handler(env, nil), http.MethodGet, "127.0.0.1", "/api/processes"); code != http.StatusServiceUnavailable {
		t.Errorf("a console that keeps no output: %d %s", code, body)
	}
}

// TestTraceLink links a trace to Cloud Trace in an environment on gcp
// whose telemetry goes there, and in no other.
func TestTraceLink(t *testing.T) {
	for _, c := range []struct {
		target    string
		telemetry any
		want      string
	}{
		{"gcp", map[string]any{}, "https://console.cloud.google.com/traces/list?project=acme-prod&tid={traceId}"},
		{"gcp", map[string]any{"sampleRatio": 0.25}, "https://console.cloud.google.com/traces/list?project=acme-prod&tid={traceId}"},
		{"gcp", map[string]any{"endpoint": "http://otel-collector.internal:4318"}, ""},
		{"gcp", nil, ""},
		{"local", map[string]any{}, ""},
	} {
		env := shopEnvironment(t)
		env.Target = c.target
		env.Values = map[string]any{"project": "acme-prod"}
		if c.telemetry != nil {
			env.Values["telemetry"] = c.telemetry
		}
		described, err := console.Describe(env, shopServices(t, sqlmigrate.Postgres))
		if err != nil {
			t.Fatal(err)
		}
		if described.TraceLink != c.want {
			t.Errorf("%s with telemetry %v: %q; want %q", c.target, c.telemetry, described.TraceLink, c.want)
		}
	}
}

// TestSite serves the pages: the page at /, its script and its style, each
// with its type and a policy that lets them load their own files and call
// their own API alone; and its script writes no markup it builds from a
// string.
func TestSite(t *testing.T) {
	h := console.Handler(describeShop(t), nil)
	for path, typ := range map[string]string{
		"/":        "text/html; charset=utf-8",
		"/app.js":  "text/javascript; charset=utf-8",
		"/app.css": "text/css; charset=utf-8",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Host = "localhost:7400"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		csp := rec.Header().Get("Content-Security-Policy")
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != typ || !strings.Contains(csp, "script-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") {
			t.Errorf("GET %s: %d %s %q", path, rec.Code, rec.Header().Get("Content-Type"), csp)
		}
		if path == "/app.js" {
			script := rec.Body.String()
			for _, markup := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval("} {
				if strings.Contains(script, markup) {
					t.Errorf("the script uses %s", markup)
				}
			}
			if !strings.Contains(script, "'"+console.WriteHeader+"'") {
				t.Errorf("the script sends no %s with a write", console.WriteHeader)
			}
		}
	}
	if code, body := get(t, h, http.MethodGet, "evil.example", "/"); code != http.StatusForbidden {
		t.Errorf("the page at another host: %d %s", code, body)
	}
}

// TestOutputOfOneBinary: in an environment that builds as one binary
// (D116), each server and worker inside it writes to the binary's output,
// which stack dev prints with no name in front. The console keeps those
// lines as the binary's process, whatever they begin with, names that
// process for each deployable inside it, and lists it in place of them.
func TestOutputOfOneBinary(t *testing.T) {
	env, err := console.Describe(&ir.ResolvedEnvironment{
		Version: ir.ResolvedEnvironmentVersion, Stack: "notes-stack", Environment: "Desktop", Target: "embedded",
		Deployables: []*ir.ResolvedDeployable{
			{Name: "notes-api", Kind: ir.DeployableServer, Platform: "embedded.server", Artifact: ir.ArtifactBinary},
			{Name: "notes-api-pin-notes", Kind: ir.DeployableWorker, Platform: "embedded.worker", Artifact: ir.ArtifactBinary},
		},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range env.Deployables {
		if d.Process != console.BinaryProcess {
			t.Errorf("%s's lines are in process %q; want %q", d.Name, d.Process, console.BinaryProcess)
		}
	}
	log := console.NewOutputLog(0)
	var terminal, errors bytes.Buffer
	stack := log.Tee(&terminal)
	binary := log.TeeProcess(&terminal, console.BinaryProcess)
	binaryErr := log.TeeProcess(&errors, console.BinaryProcess)
	// The order matters: the binary's first line must be the traced one.
	for _, write := range []struct {
		w    io.Writer
		line string
	}{
		{stack, "Stack notes-stack environment Desktop is one binary\n"},
		{binary, "{\"msg\":\"worker started\",\"trace_id\":\"" + trace + "\"}\n[notes-api] not a name\n"},
		{binaryErr, "warning\n"},
	} {
		if _, err := io.WriteString(write.w, write.line); err != nil {
			t.Fatal(err)
		}
	}
	if !strings.Contains(terminal.String(), "[notes-api] not a name\n") || errors.String() != "warning\n" {
		t.Errorf("the terminal got %q and %q", terminal.String(), errors.String())
	}
	lines := log.Lines(console.BinaryProcess, 0, 10)
	if len(lines) != 3 || lines[0].TraceID != trace {
		t.Fatalf("the binary's lines: %+v", lines)
	}
	if !slices.ContainsFunc(lines, func(l console.OutputLine) bool { return l.Text == "[notes-api] not a name" }) {
		t.Errorf("a line of the binary's that begins with a name: %+v", lines)
	}
	if got := log.Lines(console.StackProcess, 0, 10); len(got) != 1 {
		t.Errorf("stack dev's lines: %+v", got)
	}
	code, body := get(t, console.Serve(console.Config{Environment: env, Output: log}), http.MethodGet, "127.0.0.1", "/api/processes")
	if code != http.StatusOK || !strings.Contains(body, `"process": "binary"`) || strings.Contains(body, `"process": "notes-api"`) {
		t.Errorf("processes: %d %s", code, body)
	}
}
