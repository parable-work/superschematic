package servergen

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/testpaths"
)

// TestWorkerdMounts: the servers a request from outside reaches by its path
// are the exposed ones, the longest routePrefix first, and those of one
// prefix together in the bundle's order.
func TestWorkerdMounts(t *testing.T) {
	in := WorkerdInput{Site: &WorkerdSiteInput{Origin: []WorkerdSiteOrigin{{Path: "/api/ledger-api"}}}, Servers: []WorkerdServerInput{
		{Deployable: "orders-api", Exposed: true},
		{Deployable: "ledger-api", RoutePrefix: "/ledger"},
		{Deployable: "memos-api", Exposed: true, RoutePrefix: "/shelf"},
		{Deployable: "notes-api", Exposed: true, RoutePrefix: "/"},
		{Deployable: "archive-api", Exposed: true, RoutePrefix: "/shelf/old/"},
		{Deployable: "scraps-api", Exposed: true, RoutePrefix: "/shelf/"},
	}}
	want := []workerdMount{
		{"/shelf/old", []string{"archive-api"}},
		{"/shelf", []string{"memos-api", "scraps-api"}},
		{"", []string{"orders-api", "notes-api"}},
	}
	if got := in.mounts(); !reflect.DeepEqual(got, want) {
		t.Errorf("mounts = %v, want %v", got, want)
	}
	// No file of the site hides a path of a server with a prefix, and no rule
	// covers another.
	first := []string{"/healthz", "/__superschematic/*", "/.well-known/*", "/api/ledger-api", "/api/ledger-api/*", "/shelf", "/shelf/*"}
	if got := in.workerFirst("/healthz"); !reflect.DeepEqual(got, first) {
		t.Errorf("workerFirst = %v, want %v", got, first)
	}
}

// TestWorkerdRoutesRequests sends the same requests to a bundle of each
// isolateMode under a real workerd, with a site and without one, and wants
// the same answers: each exposed server takes the requests of its routes,
// under its routePrefix when it has one, and no request reaches the other
// server but on the site's origin.
func TestWorkerdRoutesRequests(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: it runs Bun and workerd")
	}
	page := func(name string) string { return "<p>" + name + "</p>" }
	files := map[string]string{"index.html": page("home"), "about/index.html": page("about"), "app.js": "app()", "200.html": page("fallback")}
	body := strings.Repeat("x", 1<<20)
	const nothing = "404 no route"
	cases := []struct {
		name, request, body string
		// site is the answer of the environment with a site, and alone of
		// the one without, where it differs.
		site, alone string
	}{
		{name: "the first server", request: "GET /api/orders?page=2", site: "200 orders-api GET /api/orders?page=2 0"},
		{name: "the second server", request: "GET /api/notes", site: "200 notes-api GET /api/notes 0"},
		{name: "the second server, its head alone", request: "HEAD /api/notes", site: "200 "},
		{name: "a body for the second server", request: "POST /api/notes", body: body, site: fmt.Sprintf("200 notes-api POST /api/notes %d", len(body))},
		{name: "a socket of the second server", request: "SOCKET /api/notes", site: "101 "},
		{name: "a row the first server does not have", request: "GET /api/orders/missing", site: "404 orders-api has no such row"},
		{name: "a server under its prefix", request: "GET /shelf/api/memos?page=2", site: "200 memos-api GET /api/memos?page=2 0 https /shelf"},
		{name: "a body under a prefix", request: "POST /shelf/api/memos", body: body, site: fmt.Sprintf("200 memos-api POST /api/memos %d https /shelf", len(body))},
		{name: "a socket under a prefix", request: "SOCKET /shelf/api/memos", site: "101 "},
		{name: "the longer prefix", request: "GET /shelf/old/api/archive", site: "200 archive-api GET /api/archive 0 https /shelf/old"},
		{name: "another server's route under a prefix", request: "GET /shelf/api/notes", site: nothing},
		{name: "a server without its prefix", request: "POST /api/memos", site: nothing},
		{name: "a path that only starts as a prefix does", request: "POST /shelfish/api/memos", site: nothing},
		{name: "a server that is not exposed", request: "POST /api/ledger", site: nothing},
		{name: "a server that is not exposed, under its prefix", request: "POST /ledger/api/ledger", site: nothing},
		{name: "a server that is not exposed, read", request: "GET /api/ledger", site: "200 " + page("fallback"), alone: nothing},
		{name: "an API on the site's origin", request: "POST /api/ledger-api/api/ledger", body: "ab", site: "200 ledger-api POST /api/ledger 2 https /api/ledger-api", alone: nothing},
		{name: "an API on the site's origin that runs elsewhere", request: "GET /api/far-api/api/far", site: "404 not found", alone: nothing},
		{name: "the site", request: "GET /", site: "200 " + page("home"), alone: nothing},
		{name: "a page of the site", request: "GET /about", site: "200 " + page("about"), alone: nothing},
		{name: "a file of the site", request: "GET /app.js", site: "200 app()", alone: nothing},
		{name: "a page the site's own router shows", request: "GET /orders/42", site: "200 " + page("fallback"), alone: nothing},
		{name: "the site's config", request: "GET /__superschematic/config.json", site: `200 {"apis":{}}`, alone: nothing},
	}
	for _, mode := range []string{"composed", "multi-isolate"} {
		for _, site := range []bool{false, true} {
			name := mode
			if site {
				name += " with a site"
			}
			t.Run(name, func(t *testing.T) {
				in := WorkerdInput{IsolateMode: mode, Servers: []WorkerdServerInput{
					{Deployable: "orders-api", Exposed: true},
					{Deployable: "ledger-api", RoutePrefix: "/ledger"},
					{Deployable: "memos-api", Exposed: true, RoutePrefix: "/shelf"},
					{Deployable: "archive-api", Exposed: true, RoutePrefix: "/shelf/old/"},
					{Deployable: "notes-api", Exposed: true},
				}}
				if site {
					in.Site = &WorkerdSiteInput{Deployable: "shop-web", Fallback: "200.html", ConfigJSON: `{"apis":{}}`, Origin: []WorkerdSiteOrigin{
						{Service: "ledger-api", Path: "/api/ledger-api", Deployable: "ledger-api"},
						{Service: "far-api", Path: "/api/far-api", Deployable: "far-api"},
					}}
				}
				address := serveWorkerdRoutes(t, in, files)
				for _, tc := range cases {
					want := tc.site
					if !site && tc.alone != "" {
						want = tc.alone
					}
					if got := workerdAnswer(t, address, tc.request, tc.body); got != want {
						t.Errorf("%s: %s = %.200s, want %.200s", tc.name, tc.request, got, want)
					}
				}
			})
		}
	}
}

// workerdRoutesServer stands in for the generated fetch.ts of the server
// $name, whose one route is /api/$row and which answers what it was sent. A
// path it has no route for gets the 404 problem the runtime's
// notFoundHandler writes.
const workerdRoutesServer = `declare const WebSocketPair: new () => { 0: WebSocket; 1: WebSocket & { accept(): void } };
const problem = (detail: string) =>
  new Response(JSON.stringify({ type: 'about:blank', title: 'Not Found', status: 404, detail, code: 'not_found' }), {
    status: 404,
    headers: { 'content-type': 'application/problem+json' },
  });

export default {
  async fetch(request: Request): Promise<Response> {
    const { pathname, search } = new URL(request.url);
    if (pathname === '/readyz') return new Response('ready');
    if (pathname === '/api/$row/missing') return problem('$name has no such row');
    if (pathname !== '/api/$row') return problem('Not Found');
    if (request.headers.get('upgrade') === 'websocket') {
      const pair = new WebSocketPair();
      pair[1].accept();
      return new Response(null, { status: 101, webSocket: pair[0] } as ResponseInit);
    }
    const sent = await request.text();
    const prefix = request.headers.get('x-forwarded-prefix');
    const mounted = prefix === null ? '' : ' ' + request.headers.get('x-forwarded-proto') + ' ' + prefix;
    return new Response('$name ' + request.method + ' ' + pathname + search + ' ' + sent.length + mounted);
  },
};
`

// serveWorkerdRoutes runs the bundle of in, each of its servers a
// workerdRoutesServer and its site the files, under the runtime's pinned
// workerd, and returns its address.
func serveWorkerdRoutes(t *testing.T, in WorkerdInput, files map[string]string) string {
	t.Helper()
	bun, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun not available: %v", err))
	}
	workerd := findTestWorkerd(t)
	if workerd == "" {
		testpaths.RequireOrSkipTS(t, "workerd is not installed: run bun install --frozen-lockfile in runtime/http/typescript/test/workerd")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()

	root := t.TempDir()
	in.Stack, in.Environment = "shop", "Prod"
	in.Dir = WorkerdDir(root, in.Stack, in.Environment)
	write := func(path, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for i := range in.Servers {
		server := &in.Servers[i]
		server.ModuleRel = "../../../server/shop/" + server.Deployable + "/fetch.ts"
		row := strings.TrimSuffix(server.Deployable, "-api")
		write(filepath.Join(in.Dir, filepath.FromSlash(server.ModuleRel)), strings.NewReplacer("$name", server.Deployable, "$row", row).Replace(workerdRoutesServer))
	}
	bundle, err := PlanWorkerd(in)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteWorkerd(bundle, in.Dir); err != nil {
		t.Fatal(err)
	}
	if in.Site != nil {
		for name, data := range files {
			write(filepath.Join(in.Dir, "assets", filepath.FromSlash(name)), data)
		}
	}
	build := exec.Command(bun, "bundle.ts", "./dist")
	build.Dir = in.Dir
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("bun bundle.ts: %v\n%s", err, out)
	}

	args := []string{"serve", "--experimental", "--socket-addr", "http=" + address}
	if in.IsolateMode == "multi-isolate" {
		args = append(args, "workerd.capnp")
	} else {
		args = append(args, "--data-dir", filepath.Join(root, "data"), "wrangler.jsonc")
	}
	logPath := filepath.Join(root, "workerd.log")
	log, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	process := exec.Command(workerd, args...)
	process.Dir, process.Stdout, process.Stderr = in.Dir, log, log
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_ = process.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		_ = process.Process.Kill()
		<-done
		_ = log.Close()
		if t.Failed() {
			said, _ := os.ReadFile(logPath)
			t.Logf("workerd said:\n%s", said)
		}
	})
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		response, err := http.Get("http://" + address + "/readyz")
		if err == nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return address
			}
		}
		select {
		case <-done:
			t.Fatal("workerd stopped before it served")
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("workerd does not serve: %v", err)
		}
	}
}

// workerdAnswer sends "<method> <path>", SOCKET for a WebSocket's opening,
// as a proxy that ended the client's TLS does, and returns the status and
// the body, or what a 404 problem says.
func workerdAnswer(t *testing.T, address, line, body string) string {
	t.Helper()
	method, path, _ := strings.Cut(line, " ")
	socket := method == "SOCKET"
	if socket {
		method = http.MethodGet
	}
	request, err := http.NewRequest(method, "http://"+address+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("X-Forwarded-Proto", "https")
	if socket {
		for name, value := range map[string]string{"Connection": "Upgrade", "Upgrade": "websocket", "Sec-WebSocket-Version": "13", "Sec-WebSocket-Key": "dGhlIHNhbXBsZSBub25jZQ=="} {
			request.Header.Set(name, value)
		}
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return err.Error()
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusSwitchingProtocols {
		return "101 "
	}
	answer, err := io.ReadAll(response.Body)
	if err != nil {
		return err.Error()
	}
	text := strings.TrimSpace(string(answer))
	var problem struct{ Detail string }
	if response.StatusCode == http.StatusNotFound && json.Unmarshal(answer, &problem) == nil {
		if text = problem.Detail; text == "Not Found" {
			text = "no route"
		}
	}
	return fmt.Sprintf("%d %s", response.StatusCode, text)
}
