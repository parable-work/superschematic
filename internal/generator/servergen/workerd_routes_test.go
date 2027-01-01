package servergen

import (
	"cmp"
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
// server but on the site's origin. An API's discovery documents are at the
// root, with its path after the document's name, a redirect within a server's
// routes has the server's prefix, and the bundle is ready when each of its
// servers is.
func TestWorkerdRoutesRequests(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: it runs Bun and workerd")
	}
	page := func(name string) string { return "<p>" + name + "</p>" }
	files := map[string]string{"index.html": page("home"), "about/index.html": page("about"), "app.js": "app()", "200.html": page("fallback"), ".well-known/oauth-client": "client()"}
	body := strings.Repeat("x", 1<<20)
	const nothing = "404 no route"
	// What the OAuth routes of a server at the root answer for a document it
	// does not have, which is no problem.
	const undocumented = "404 "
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

		{name: "discovery of a server", request: "GET /.well-known/oauth-protected-resource/api/mcp", site: "200 notes-api oauth-protected-resource https"},
		{name: "discovery of a server under a prefix", request: "GET /.well-known/oauth-protected-resource/shelf/api/mcp", site: "200 memos-api oauth-protected-resource https /shelf"},
		{name: "discovery of the issuer under a prefix", request: "GET /.well-known/oauth-authorization-server/shelf", site: "200 memos-api oauth-authorization-server https /shelf"},
		{name: "discovery with OpenID Connect under a prefix", request: "GET /.well-known/openid-configuration/shelf", site: "200 memos-api openid-configuration https /shelf"},
		{name: "discovery with OpenID Connect after the prefix", request: "GET /shelf/.well-known/openid-configuration", site: "200 memos-api openid-configuration https /shelf"},
		{name: "discovery of a server under a prefix, its head alone", request: "HEAD /.well-known/oauth-authorization-server/shelf", site: "200 "},
		{name: "discovery of a server with the longer prefix, which has none", request: "GET /.well-known/oauth-authorization-server/shelf/old", site: nothing},
		{name: "discovery of an API on the site's origin", request: "GET /.well-known/oauth-protected-resource/api/ledger-api/api/mcp", site: "200 ledger-api oauth-protected-resource https /api/ledger-api", alone: undocumented},
		{name: "discovery of an issuer on the site's origin", request: "GET /.well-known/oauth-authorization-server/api/ledger-api", site: "200 ledger-api oauth-authorization-server https /api/ledger-api", alone: nothing},
		{name: "discovery of an API on the site's origin that runs elsewhere", request: "GET /.well-known/oauth-authorization-server/api/far-api", site: "404 not found", alone: nothing},
		{name: "discovery of a server that is not exposed, under its prefix", request: "GET /.well-known/oauth-authorization-server/ledger", site: nothing},
		{name: "discovery of no server", request: "GET /.well-known/oauth-authorization-server/api/no-api", site: nothing},
		{name: "discovery without a path, of the server at the root", request: "GET /.well-known/oauth-protected-resource", site: "200 notes-api oauth-protected-resource https"},
		{name: "discovery without a path, which the server at the root has none of", request: "GET /.well-known/oauth-authorization-server", site: "200 ledger-api oauth-authorization-server https /api/ledger-api", alone: "200 memos-api oauth-authorization-server https /shelf"},
		{name: "discovery without a path, which one server alone has", request: "GET /.well-known/openid-configuration", site: "200 memos-api openid-configuration https /shelf"},
		{name: "a discovery path that is a file of the site", request: "GET /.well-known/oauth-client", site: "200 client()", alone: undocumented},
		{name: "a path that only starts as a discovery path does", request: "POST /.well-known/openid-configurations/shelf", site: nothing},

		{name: "a redirect of a server at the root", request: "GET /api/notes?to=/login", site: "302 /login a=1 b=2 notes-api"},
		{name: "a redirect of a server under a prefix", request: "GET /shelf/api/memos?to=/login%3Fnext=/a%2520b%23top", site: "302 /shelf/login?next=/a%20b#top a=1 b=2 memos-api"},
		{name: "a redirect to the server's own root", request: "GET /shelf/api/memos?to=/", site: "302 /shelf/ a=1 b=2 memos-api"},
		{name: "a redirect, its head alone", request: "HEAD /shelf/api/memos?to=/login", site: "302 /shelf/login a=1 b=2 "},
		{name: "a redirect under the longer prefix", request: "GET /shelf/old/api/archive?to=/login", site: "302 /shelf/old/login a=1 b=2 archive-api"},
		{name: "a redirect that has the prefix", request: "GET /shelf/api/memos?to=/shelf/login", site: "302 /shelf/login a=1 b=2 memos-api"},
		{name: "a redirect to the prefix itself", request: "GET /shelf/api/memos?to=/shelf%3Fpage=2", site: "302 /shelf?page=2 a=1 b=2 memos-api"},
		{name: "a redirect to a path that only starts as the prefix does", request: "GET /shelf/api/memos?to=/shelfish", site: "302 /shelf/shelfish a=1 b=2 memos-api"},
		{name: "a redirect to a URL on the bundle's own host", request: "GET /shelf/api/memos?to=https://HOST/login", site: "302 https://HOST/login a=1 b=2 memos-api"},
		{name: "a redirect to a URL on another host", request: "GET /shelf/api/memos?to=https://issuer.example/authorize", site: "302 https://issuer.example/authorize a=1 b=2 memos-api"},
		{name: "a redirect to another host without a scheme", request: "GET /shelf/api/memos?to=//issuer.example/authorize", site: "302 //issuer.example/authorize a=1 b=2 memos-api"},
		{name: "a redirect to a path beside the request's", request: "GET /shelf/api/memos?to=login", site: "302 login a=1 b=2 memos-api"},
		{name: "the location of a row made under a prefix", request: "POST /shelf/api/memos?to=/api/memos/7", site: "201 /shelf/api/memos/7 a=1 b=2 memos-api"},
		{name: "a location on a socket under a prefix", request: "SOCKET /shelf/api/memos?to=/login", site: "101 /login"},
		{name: "a redirect of an API on the site's origin", request: "GET /api/ledger-api/api/ledger?to=/login", site: "302 /api/ledger-api/login a=1 b=2 ledger-api", alone: nothing},
		{name: "a redirect of an API on the site's origin that has its path", request: "GET /api/ledger-api/api/ledger?to=/api/ledger-api/login", site: "302 /api/ledger-api/login a=1 b=2 ledger-api", alone: nothing},
		{name: "a redirect of an API on the site's origin to a page of the site", request: "GET /api/ledger-api/api/ledger?to=https://HOST/about", site: "302 https://HOST/about a=1 b=2 ledger-api", alone: nothing},
		{name: "a redirect of discovery at the root", request: "GET /.well-known/oauth-protected-resource?to=/login", site: "302 /login a=1 b=2 notes-api"},
		{name: "a redirect of discovery under a prefix", request: "GET /.well-known/oauth-authorization-server/shelf?to=/login", site: "302 /shelf/login a=1 b=2 memos-api"},
		{name: "a redirect of discovery under a prefix that has it", request: "GET /.well-known/oauth-authorization-server/shelf?to=/shelf/login", site: "302 /shelf/login a=1 b=2 memos-api"},
		{name: "a redirect of discovery on the site's origin", request: "GET /.well-known/oauth-authorization-server/api/ledger-api?to=/login", site: "302 /api/ledger-api/login a=1 b=2 ledger-api", alone: nothing},
		{name: "a redirect of discovery without a path", request: "GET /.well-known/openid-configuration?to=/login", site: "302 /shelf/login a=1 b=2 memos-api"},

		{name: "the process", request: "GET /healthz", site: `200 {"status":"ok"}`},
		{name: "every server ready", request: "GET /readyz", site: `200 {"status":"ready"}`},
		{name: "the second server, no longer ready", request: "POST /api/notes/unready", site: "200 unready"},
		{name: "a server not ready", request: "GET /readyz", site: `503 {"status":"unavailable","unavailable":["notes-api"]}`},
		{name: "a server under a prefix, which now throws", request: "POST /shelf/api/memos/broken", site: "200 broken"},
		{name: "a server not ready and one that throws", request: "GET /readyz", site: `503 {"status":"unavailable","unavailable":["memos-api","notes-api"]}`},
		{name: "the process, its servers not ready", request: "GET /healthz", site: `200 {"status":"ok"}`},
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

// workerdRoutesDiscovery are the discovery documents each workerdRoutesServer
// has: notes-api names another authorization server than itself, and
// orders-api and archive-api take no tokens.
var workerdRoutesDiscovery = map[string]string{
	"ledger-api": `['oauth-protected-resource', 'oauth-authorization-server']`,
	"memos-api":  `['oauth-protected-resource', 'oauth-authorization-server', 'openid-configuration']`,
	"notes-api":  `['oauth-protected-resource']`,
}

// workerdRoutesServer stands in for the generated fetch.ts of the server
// $name, whose one route is /api/$row and which answers what it was sent. A
// path it has no route for gets the 404 problem the runtime's
// notFoundHandler writes. It answers a discovery document of $documents at the
// paths the runtime's OAuth routes do (discoveryPaths in oauth-protocol.ts),
// and those routes' own 404 at any other, and it is ready until a request to
// /api/$row/unready or /api/$row/broken. A route of it asked with ?to=
// answers that location, HOST in it the request's own, as the runtime's
// sign-in routes do: with two cookies.
const workerdRoutesServer = `declare const WebSocketPair: new () => { 0: WebSocket; 1: WebSocket & { accept(): void } };
const problem = (detail: string) =>
  new Response(JSON.stringify({ type: 'about:blank', title: 'Not Found', status: 404, detail, code: 'not_found' }), {
    status: 404,
    headers: { 'content-type': 'application/problem+json' },
  });

const documents: readonly string[] = $documents;
let state = 'ready';

export default {
  async fetch(request: Request): Promise<Response> {
    const { host, pathname, search, searchParams } = new URL(request.url);
    const to = searchParams.get('to');
    const located: [string, string][] = to === null ? [] : [['location', to.replace('HOST', host)], ['set-cookie', 'a=1'], ['set-cookie', 'b=2']];
    const answer = (said: string) =>
      to === null ? new Response(said) : new Response('$name', { status: request.method === 'POST' ? 201 : 302, headers: located });
    const prefix = request.headers.get('x-forwarded-prefix');
    if (pathname === '/healthz') return Response.json({ status: 'ok' });
    if (pathname === '/readyz') {
      if (state === 'broken') throw new Error('$name is broken');
      return Response.json({ status: state }, { status: state === 'ready' ? 200 : 503 });
    }
    if (pathname === '/api/$row/unready' || pathname === '/api/$row/broken') {
      state = pathname.slice('/api/$row/'.length);
      return new Response(state);
    }
    const [, document = '', path = ''] = /^\/\.well-known\/(oauth-[^/]+|openid-configuration)(\/.*)?$/u.exec(pathname) ?? [];
    if (documents.includes(document) || (document === 'oauth-client' && documents.length > 0)) {
      const own = (prefix ?? '') + (document === 'oauth-protected-resource' ? '/api/mcp' : '');
      if (!documents.includes(document) || (path !== '' && path !== own)) return Response.json({ error: 'not_found' }, { status: 404 });
      return answer(['$name', document, request.headers.get('x-forwarded-proto'), prefix ?? ''].join(' '));
    }
    if (pathname === '/api/$row/missing') return problem('$name has no such row');
    if (pathname !== '/api/$row') return problem('Not Found');
    if (request.headers.get('upgrade') === 'websocket') {
      const pair = new WebSocketPair();
      pair[1].accept();
      return new Response(null, { status: 101, webSocket: pair[0], headers: located } as ResponseInit);
    }
    const sent = await request.text();
    const mounted = prefix === null ? '' : ' ' + request.headers.get('x-forwarded-proto') + ' ' + prefix;
    return answer('$name ' + request.method + ' ' + pathname + search + ' ' + sent.length + mounted);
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
		write(filepath.Join(in.Dir, filepath.FromSlash(server.ModuleRel)), strings.NewReplacer("$name", server.Deployable, "$row", row, "$documents", cmp.Or(workerdRoutesDiscovery[server.Deployable], "[]")).Replace(workerdRoutesServer))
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
// as a proxy that ended the client's TLS does, and returns the status, the
// location with the cookies beside it when there is one, and the body, or
// what a 404 problem says.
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
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		return err.Error()
	}
	defer func() { _ = response.Body.Close() }()
	location := strings.ReplaceAll(response.Header.Get("Location"), address, "HOST")
	if response.StatusCode == http.StatusSwitchingProtocols {
		return "101 " + location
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
	if location != "" {
		text = strings.Join(append([]string{location}, append(response.Header.Values("Set-Cookie"), text)...), " ")
	}
	return fmt.Sprintf("%d %s", response.StatusCode, text)
}
