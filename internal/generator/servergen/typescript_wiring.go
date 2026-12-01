package servergen

import (
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
)

// The runtime pieces a TypeScript entrypoint wires itself (#702; D159, D153,
// D157, D152, D155, D156, D158), which the API package's providers.ts and
// runtime.ts build (tsrestgen/runtime.go). Every entrypoint of the API, a
// server's main.ts and fetch.ts, a job's and a worker's main.ts and
// drain.ts, builds Deps the same way (ts-deps): the providers its config
// names, then Deps but its runtime pieces as DepsBase, the
// implementation's runtime options and agent options over it, and Deps
// with withRuntime. A server mounts the pieces' routes beside the router
// (runtimeRoutes), serves their MCP tools on the API's endpoint, wraps the
// implementation's authenticator in grantAuthenticator and gives the
// router the access log (ts-runtime-routes, RouterOptions). A worker of a
// piece's queue hands each message to the piece's handler.

// planRuntime sets what api wires of o's runtime pieces. background is a
// job's, a worker's or a deriver's entrypoint, which mounts no routes.
func (api *TypeScriptAPI) planRuntime(o *tsrestgen.APIOutput, stem string, taken names, background bool) {
	api.Providers = o.HasProviders() && api.Config != ""
	if o.HasAgents() {
		api.Agents = true
		api.AgentOptions = taken.take(stem + "AgentOptions")
	}
	if o.HasRuntime() {
		api.Runtime = true
		api.DepsBase = taken.take(stem + "DepsBase")
		api.RuntimeOptions = taken.take(stem + "RuntimeOptions")
		if !background {
			api.RuntimeRoutes = taken.take(stem + "Routes")
			api.RuntimeMCP = o.HasRuntimeMCP() && api.MCP
			if api.Agents && api.MCP {
				api.Router = taken.take(stem + "Router")
			}
		}
	}
	if !background {
		hasAuth := api.Authenticate != "" || api.Identity != ""
		api.Grants = o.Deps.Routes.Grants && hasAuth
		api.Teams = o.Deps.Routes.Teams && hasAuth
		api.AccessLog = o.Deps.Routes.AccessLog
		// A provider that calls the app with its key runs as itself on
		// the routes the API authenticates, whether through a custom
		// authenticator or the identity service (#744, #605).
		api.CallerKeys = api.Providers && o.Deps.Providers.CallerKeys && hasAuth
		if api.Identity != "" && (api.Grants || api.Teams || api.CallerKeys) {
			api.WrapAuthenticate = taken.take(stem + "WrapAuthenticate")
		}
	}
}

// planRuntimeHandler sets the handler of a worker of w, a @worker of o,
// whose queue a runtime piece drains.
func (w *TypeScriptWorker) planRuntimeHandler(o *tsrestgen.APIOutput, info tsrestgen.WorkerInfo) {
	switch info.Runtime {
	case tsrestgen.WorkerAgents:
		w.Handler = "dispatchAgentMessage"
		w.Transcripts = o.Deps.Agents != nil && info.Queue == o.Deps.Agents.Requests
	case tsrestgen.WorkerNotifier:
		w.Handler = "notifyMessage"
		w.Upkeep = true
	case tsrestgen.WorkerSearch:
		w.Handler = "indexSearchMessage"
		w.HandlerOptions = true
	case tsrestgen.WorkerAudience:
		w.Handler = "resolveAudienceMessage"
	}
}

// HandlerPiece names the runtime piece whose handler a worker's messages
// go to, for its main's comment.
func (w *TypeScriptWorker) HandlerPiece() string {
	switch w.Handler {
	case "dispatchAgentMessage":
		return "the agent dispatcher (D183)"
	case "notifyMessage":
		return "the notifier (D153)"
	case "indexSearchMessage":
		return "search's indexing (D155)"
	case "resolveAudienceMessage":
		return "the audience's resolving (D156)"
	}
	return ""
}

// RouteAuthenticator is the expression a server's runtime routes
// authenticate their caller with, from the request: the router's
// authenticator, the identity service's, or none, which answers 401 to a
// route that needs a caller.
func (a *TypeScriptAPI) RouteAuthenticator() string {
	switch {
	case a.Authenticate != "":
		return "requestAuthenticator(" + a.Authenticate + ")"
	case a.WrapAuthenticate != "":
		return "requestAuthenticator(" + a.WrapAuthenticate + "(identityAuthenticator(" + a.Identity + ")))"
	case a.Identity != "":
		return "requestAuthenticator(identityAuthenticator(" + a.Identity + "))"
	}
	return "async () => null"
}

// WrapIdentityExpr is the expression a server's wrapAuthenticate callback
// returns around the identity service's authenticator (#605, #702): inside
// grantAuthenticator for a database with grants (D156), which hands a
// run's token on to it (D194), inside teamAuthenticator for a database
// with teams (#735), and inside the API package's callerAuthenticator,
// outermost, when a provider its config lists calls the app (#744).
func (a *TypeScriptAPI) WrapIdentityExpr() string {
	inner := "inner"
	if a.Grants {
		inner = "grantAuthenticator({ orm: " + a.Deps + ".orm, inner: " + inner + ", runTokens: 'inner' })"
	}
	if a.Teams {
		inner = "teamAuthenticator({ orm: " + a.Deps + ".orm, inner: " + inner + " })"
	}
	if a.CallerKeys {
		inner = a.Module + ".callerAuthenticator(" + a.Config + ", " + inner + ")"
	}
	return inner
}

// AuthenticatorFactory is the expression a server builds the router's
// authenticator with: the implementation's authenticate over Deps, inside
// grantAuthenticator for a database with grants (D156), which hands a run's
// token on to it (D194), inside teamAuthenticator for a database with
// teams, which puts the caller's teams on its principal (#735), and inside
// the API package's callerAuthenticator, outermost, when a provider its
// config lists calls the app (#744).
func (a *TypeScriptAPI) AuthenticatorFactory() string {
	inner := "await " + a.Impl + ".authenticate(" + a.Deps + ")"
	if a.Grants {
		inner = "grantAuthenticator({ orm: " + a.Deps + ".orm, inner: " + inner + ", runTokens: 'inner' })"
	}
	if a.Teams {
		inner = "teamAuthenticator({ orm: " + a.Deps + ".orm, inner: " + inner + " })"
	}
	if a.CallerKeys {
		// Outermost: a provider's key runs as the provider, with its role
		// alone, and any other token goes on to the teams', the grants' or
		// the implementation's authenticator (#744).
		return "async () => " + a.Module + ".callerAuthenticator(" + a.Config + ", " + inner + ")"
	}
	if a.Grants || a.Teams {
		return "async () => " + inner
	}
	return "() => " + a.Impl + ".authenticate(" + a.Deps + ")"
}

// runtimeRouterOptions are the router options of the runtime pieces: the
// access log (D156).
func (a *TypeScriptAPI) runtimeRouterOptions() []string {
	if a.AccessLog {
		return []string{"accessLog: accessLogOf(" + a.Deps + ".orm)"}
	}
	return nil
}

// runtimeMCPOptions are the MCP endpoint's options of the runtime pieces:
// their tools, served beside the routes' (D152, D155).
func (a *TypeScriptAPI) runtimeMCPOptions() []string {
	if a.RuntimeMCP {
		if a.EnvironmentSearch != nil {
			return []string{"tools: " + a.Module + ".runtimeMcpTools(" + a.Deps + ", " + a.RuntimeOptions + ", " + a.EnvironmentSearch.Var + ")"}
		}
		return []string{"tools: " + a.Module + ".runtimeMcpTools(" + a.Deps + ", " + a.RuntimeOptions + ")"}
	}
	return nil
}

// AccessEntry is the entry of the HTTP runtime an entrypoint imports its
// APIs' grants and access log from: ./postgres beside a pool, and ./d1,
// which imports no driver, for a server whose databases list sqlite first
// (#702).
func (s *TypeScriptServer) AccessEntry() string {
	if len(s.PostgresDatabases()) > 0 {
		return "/postgres"
	}
	return "/d1"
}

// AccessImports are the names an entrypoint imports from the HTTP
// runtime's AccessEntry for its APIs' grants and access log (D156).
func (s *TypeScriptServer) AccessImports() []string {
	var grants, log, teams bool
	for _, a := range s.APIs {
		grants = grants || a.Grants
		teams = teams || a.Teams
		log = log || a.AccessLog
	}
	var out []string
	if log {
		out = append(out, "accessLogOf")
	}
	if grants {
		out = append(out, "grantAuthenticator")
	}
	if teams {
		out = append(out, "teamAuthenticator")
	}
	return out
}

// routesAuthenticate reports whether an API's runtime routes authenticate
// through requestAuthenticator, which the entrypoint imports, and
// identityAuthenticator, for one whose identity service establishes its
// callers.
func (s *TypeScriptServer) routesAuthenticate() (request, identity bool) {
	for _, a := range s.APIs {
		if a.RuntimeRoutes == "" {
			continue
		}
		request = request || a.Authenticate != "" || a.Identity != ""
		identity = identity || (a.Authenticate == "" && a.Identity != "")
	}
	return request, identity
}
