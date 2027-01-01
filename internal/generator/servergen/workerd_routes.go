package servergen

import (
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/stack/workerdconfig"
)

// What a request from outside a workerd bundle reaches, which its composed
// entrypoint (renderWorkerdEntrypoint) and its multi-isolate router
// (renderWorkerdCapnpRouter) both decide with the code here, so an
// environment answers alike in either isolateMode. Each hands it a function
// that gives a server by its name.

// workerdMount is the servers a request reaches under one path.
type workerdMount struct {
	prefix  string
	servers []string
}

// mounts are the servers a request from outside reaches by its path, which
// are the exposed ones, grouped by their routePrefix: the longest prefix
// first, so that /a/b is not taken for a path of the server at /a, and the
// servers without one last. Any other server is reached by the calls of the
// bundle's own deployables, and on the origin of a site that has its API
// there.
func (in WorkerdInput) mounts() []workerdMount {
	var out []workerdMount
	for _, s := range in.Servers {
		if !s.Exposed {
			continue
		}
		prefix := workerdconfig.RoutePrefix(s.RoutePrefix)
		at := slices.IndexFunc(out, func(m workerdMount) bool { return m.prefix == prefix })
		if at < 0 {
			at, out = len(out), append(out, workerdMount{prefix: prefix})
		}
		out[at].servers = append(out[at].servers, s.Deployable)
	}
	slices.SortStableFunc(out, func(a, b workerdMount) int { return len(b.prefix) - len(a.prefix) })
	return out
}

// workerFirst are the paths of an environment with a site that go to the
// bundle's own code before the site's files: the ones it answers itself, of
// which exact are single paths, and the ones of its servers. workerd refuses
// to start with a rule that another one covers, so a path under another has
// none.
func (in WorkerdInput) workerFirst(exact ...string) []string {
	trees := []string{"/__superschematic", "/.well-known"}
	for _, o := range in.Site.Origin {
		trees = append(trees, o.Path)
	}
	for _, m := range in.mounts() {
		if m.prefix != "" {
			trees = append(trees, m.prefix)
		}
	}
	covered := func(path string) bool {
		return slices.ContainsFunc(trees, func(tree string) bool { return strings.HasPrefix(path, tree+"/") })
	}
	var out []string
	for _, path := range exact {
		if !covered(path) && !slices.Contains(trees, path) {
			out = append(out, path)
		}
	}
	for i, tree := range trees {
		switch {
		case covered(tree) || slices.Contains(trees[:i], tree):
		case i < 2:
			// Nothing answers at the directory itself.
			out = append(out, tree+"/*")
		default:
			out = append(out, tree, tree+"/*")
		}
	}
	return out
}

// renderWorkerdRoute writes route, which answers a request from outside.
func renderWorkerdRoute(in WorkerdInput) string {
	var b strings.Builder
	b.WriteString(`/** Answers a request. */
type Fetch = (request: Request) => Response | Promise<Response>;

/**
 * The servers a request from outside reaches by its path, the exposed ones,
 * under the routePrefix each is mounted at: the longest first, and '' last.
 */
const MOUNTS: ReadonlyArray<{ readonly prefix: string; readonly servers: readonly string[] }> = [
`)
	for _, m := range in.mounts() {
		fmt.Fprintf(&b, "  { prefix: %s, servers: %s },\n", tsQuote(m.prefix), workerdModulesTS(m.servers))
	}
	b.WriteString("];\n")
	if in.Site != nil {
		b.WriteString(`
/**
 * The APIs the site has on its own origin, each at its path there, with the
 * server of it, exposed or not. One that runs elsewhere has no server here.
 */
const SITE_ORIGINS: ReadonlyArray<{ readonly path: string; readonly server?: string }> = [
`)
		for _, o := range in.Site.Origin {
			server := ""
			if slices.ContainsFunc(in.Servers, func(s WorkerdServerInput) bool { return s.Deployable == o.Deployable }) {
				server = ", server: " + tsQuote(o.Deployable)
			}
			fmt.Fprintf(&b, "  { path: %s%s },\n", tsQuote(o.Path), server)
		}
		b.WriteString("];\n")
	}
	b.WriteString(workerdRouteHelpersTS)
	if in.Site != nil {
		b.WriteString(workerdRouteSiteTS)
	} else {
		b.WriteString(workerdRouteTS)
	}
	return b.String()
}

const workerdRouteHelpersTS = `
function nothing(): Response {
  return new Response('not found\n', { status: 404 });
}

/** Whether pathname is prefix or a path under it. */
function under(pathname: string, prefix: string): boolean {
  return pathname === prefix || pathname.startsWith(prefix + '/');
}

/**
 * The request a server mounted at prefix takes: its path without the prefix,
 * which x-forwarded-prefix names. A proxy in front of the bundle has already
 * said whether the client's own request was https.
 */
function unmounted(request: Request, prefix: string): Request {
  const url = new URL(request.url);
  url.pathname = url.pathname.slice(prefix.length) || '/';
  const forwarded = new Request(url.toString(), request);
  forwarded.headers.set('x-forwarded-host', url.host);
  if (!forwarded.headers.has('x-forwarded-proto')) forwarded.headers.set('x-forwarded-proto', url.protocol.slice(0, -1));
  forwarded.headers.set('x-forwarded-prefix', prefix);
  return forwarded;
}

/**
 * Whether response is what a server answers when no route of it takes the
 * request: the runtime's 404 problem that says nothing more. Any other 404,
 * of a row that is not there, is the server's own answer.
 */
async function unrouted(response: Response): Promise<boolean> {
  if (response.status !== 404 || !response.headers.get('content-type')?.startsWith('application/problem+json')) return false;
  try {
    const problem = (await response.clone().json()) as { code?: unknown; detail?: unknown };
    return problem.code === 'not_found' && String(problem.detail).toLowerCase() === 'not found';
  } catch {
    // The answer to a HEAD has no body.
    return true;
  }
}

/**
 * The answer of the first of the servers that routes the request, or the
 * last one's when none does. Each but the last takes a copy, since a request
 * is sent once.
 */
async function ask(request: Request, servers: readonly string[], server: (name: string) => Fetch): Promise<Response> {
  for (const name of servers.slice(0, -1)) {
    const response = await server(name)(request.clone());
    if (!(await unrouted(response))) return response;
  }
  return server(servers.at(-1)!)(request);
}
`

const workerdRouteTS = `
/** Answers a request from outside: the servers mounted at its path do. */
async function route(request: Request, server: (name: string) => Fetch): Promise<Response> {
  const { pathname } = new URL(request.url);
  for (const mount of MOUNTS) {
    if (mount.prefix === '') return ask(request, mount.servers, server);
    if (under(pathname, mount.prefix)) return ask(unmounted(request, mount.prefix), mount.servers, server);
  }
  return nothing();
}
`

const workerdRouteSiteTS = `
/**
 * Answers a request from outside: the APIs on the site's origin and the
 * servers mounted at a prefix each by their path, then the site's files, the
 * servers mounted at none, and the site's fallback for a path that is
 * nobody's.
 */
async function route(request: Request, server: (name: string) => Fetch, env: Record<string, unknown>): Promise<Response> {
  const url = new URL(request.url);
  const reads = request.method === 'GET' || request.method === 'HEAD';
  for (const origin of SITE_ORIGINS) {
    if (!under(url.pathname, origin.path)) continue;
    return origin.server === undefined ? nothing() : server(origin.server)(unmounted(request, origin.path));
  }
  if (reads && url.pathname === '/__superschematic/config.json') {
    return new Response(request.method === 'HEAD' ? null : String(env.SITE_CONFIG ?? '{}'), {
      headers: { 'content-type': 'application/json', 'cache-control': 'no-store' },
    });
  }
  for (const mount of MOUNTS) {
    if (mount.prefix !== '' && under(url.pathname, mount.prefix)) return ask(unmounted(request, mount.prefix), mount.servers, server);
  }

  const assets = env.ASSETS as { fetch(request: Request): Promise<Response> } | undefined;
  const file = async (pathname: string): Promise<Response | undefined> => {
    if (!assets || !reads) return undefined;
    const at = new URL(url);
    at.pathname = pathname;
    at.search = '';
    const response = await assets.fetch(new Request(at.toString(), { method: request.method, headers: request.headers }));
    return response.status === 404 ? undefined : response;
  };
  const page = (await file(url.pathname)) ?? (await file(url.pathname.replace(/\/?$/u, '/index.html')));
  if (page) return page;

  const rest = MOUNTS.find(mount => mount.prefix === '');
  const answer = rest && (await ask(request, rest.servers, server));
  if (answer && !(await unrouted(answer))) return answer;
  const fallback = env.SITE_FALLBACK ? await file('/' + String(env.SITE_FALLBACK).replace(/^\/+/u, '')) : undefined;
  return fallback ?? answer ?? nothing();
}
`
