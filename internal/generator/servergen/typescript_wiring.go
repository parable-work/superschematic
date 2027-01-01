package servergen

import (
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	ir "github.com/parable-work/superschematic/ir"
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

// typeScriptAPIWiring describes one HTTP entrypoint or in-process worker
// router. A router may exist for sockets or durable tasks without agents.
type typeScriptAPIWiring struct {
	*TypeScriptAPI
	Mount, AttachMCP bool
	WorkerEnv        string
	Options          []string
}

// Wiring selects the environment and router options for ts-api-wiring.
// A background worker may call the API but never mounts its HTTP routes.
func (api *TypeScriptAPI) Wiring(worker *TypeScriptWorker) typeScriptAPIWiring {
	w := typeScriptAPIWiring{
		TypeScriptAPI: api, Mount: worker == nil,
		AttachMCP: api.Agents && api.MCP && (worker == nil || worker.MCP),
	}
	if !w.Mount && api.Router == "" {
		return w
	}
	if api.onWorkers {
		w.WorkerEnv = "values"
		w.Options = api.WorkersRouterOptions()
	} else {
		w.Options = api.RouterOptions()
	}
	return w
}

// planRuntime sets what api wires of o's runtime pieces. background is a
// job's, a worker's or a deriver's entrypoint, which mounts no routes.
func (api *TypeScriptAPI) planRuntime(o *tsrestgen.APIOutput, stem string, taken *codegen.NameAllocator, background bool) {
	api.Providers = o.HasProviders() && api.Config != ""
	if o.HasAgents() {
		api.Agents = true
		api.AgentOptions = taken.Take(stem + "AgentOptions")
	}
	if o.HasRuntime() {
		api.Runtime = true
		api.DepsBase = taken.Take(stem + "DepsBase")
		api.RuntimeOptions = taken.Take(stem + "RuntimeOptions")
		api.MCPEventBridge = o.MCPEventBridgeSubscribers()
		if !background {
			api.RuntimeRoutes = taken.Take(stem + "Routes")
			api.RuntimeMCP = o.HasRuntimeMCP() && api.MCP
			if api.Agents && api.MCP {
				api.Router = taken.Take(stem + "Router")
			}
		}
	}
	if !background {
		hasAuth := api.Authenticate != "" || api.Identity != ""
		api.Grants = o.Deps.Routes.Grants && hasAuth
		api.Teams = o.Deps.Routes.Teams && hasAuth
		api.Moderation = o.Deps.Routes.Moderation && hasAuth
		api.AccessLog = o.Deps.Routes.AccessLog
		// A provider that calls the app with its key runs as itself on
		// the routes the API authenticates, whether through a custom
		// authenticator or the identity service (#744, #605).
		api.CallerKeys = api.Providers && o.Deps.Providers.CallerKeys && hasAuth
		// A share link may come with every request, on an API of public
		// routes alone too (#1360).
		api.ShareLinks = o.Deps.Routes.ShareLinks
		if api.ShareLinks && !hasAuth {
			api.LinksAlone = true
			api.Authenticate = taken.Take(stem + "Authenticate")
		}
		if api.Identity != "" && api.wrapsAuthenticator() {
			api.WrapAuthenticate = taken.Take(stem + "WrapAuthenticate")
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
	case tsrestgen.WorkerMentions:
		w.Handler = "tellMentionedMessage"
		w.HandlerID = true
	case tsrestgen.WorkerMCPTasks:
		// The runner, which worker.ts builds over the API's router.
		w.MCPTasks = true
	case tsrestgen.WorkerImports:
		// The API's importers, which worker.ts builds over Deps.
		w.Imports = true
	case tsrestgen.WorkerMCPDeliveries:
		// The API's mcpEventDeliverer, which worker.ts builds over the
		// database.
		w.MCPDeliveries = true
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
	case "tellMentionedMessage":
		return "the notifier, for the people documents mention (#1348)"
	}
	if w.MCPTasks {
		return "the MCP endpoint's durable tasks (#1106)"
	}
	if w.Imports {
		return "the importers (#820)"
	}
	if w.MCPDeliveries {
		return "the MCP endpoint's webhook deliveries (#1106)"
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
// returns around the identity service's authenticator (#605, #702): what
// wrapAuthenticator puts around it.
func (a *TypeScriptAPI) WrapIdentityExpr() string { return a.wrapAuthenticator("inner") }

// AuthenticatorFactory is the expression a server builds the router's
// authenticator with: the implementation's authenticate over Deps, inside
// what wrapAuthenticator puts around it. An API whose routes establish no
// end user has share links alone to resolve (#1360).
func (a *TypeScriptAPI) AuthenticatorFactory() string {
	if a.LinksAlone {
		return "async () => shareLinkAuthenticator({ orm: " + a.Deps + ".orm })"
	}
	if !a.wrapsAuthenticator() {
		return "() => " + a.Impl + ".authenticate(" + a.Deps + ")"
	}
	return "async () => " + a.wrapAuthenticator("await "+a.Impl+".authenticate("+a.Deps+")")
}

// wrapsAuthenticator reports whether wrapAuthenticator adds anything.
func (a *TypeScriptAPI) wrapsAuthenticator() bool {
	return a.Grants || a.Teams || a.Moderation || a.CallerKeys || a.ShareLinks
}

// wrapAuthenticator is the authenticator inner is an expression of, inside
// grantAuthenticator for a database with grants (D156), which hands a run's
// token on to it (D194), inside teamAuthenticator for a database with
// teams, which puts the caller's teams on its principal (#735), inside
// moderationAuthenticator for one with restrictions (#931), inside the API
// package's callerAuthenticator when a provider its config lists calls the
// app (#744), whose key runs as the provider, with its role alone, and
// inside shareLinkAuthenticator, outermost, for one with share links: a link
// adds to whoever the credential beside it names (#1360).
func (a *TypeScriptAPI) wrapAuthenticator(inner string) string {
	if a.Grants {
		inner = "grantAuthenticator({ orm: " + a.Deps + ".orm, inner: " + inner + ", runTokens: 'inner' })"
	}
	if a.Teams {
		if a.SingleflightAuthCacheMs > 0 {
			inner = fmt.Sprintf("teamAuthenticator({ orm: %s.orm, inner: %s, singleflightCacheMs: %d })", a.Deps, inner, a.SingleflightAuthCacheMs)
		} else {
			inner = "teamAuthenticator({ orm: " + a.Deps + ".orm, inner: " + inner + " })"
		}
	}
	if a.Moderation {
		inner = "moderationAuthenticator({ orm: " + a.Deps + ".orm, inner: " + inner + " })"
	}
	if a.CallerKeys {
		inner = a.Module + ".callerAuthenticator(" + a.Config + ", " + inner + ")"
	}
	if a.ShareLinks {
		inner = "shareLinkAuthenticator({ orm: " + a.Deps + ".orm, inner: " + inner + " })"
	}
	return inner
}

// runtimeRouterOptions are the router options of the runtime pieces: the
// access log (D156) and the importers (#820).
func (a *TypeScriptAPI) runtimeRouterOptions() []string {
	var out []string
	if a.AccessLog {
		out = append(out, "accessLog: accessLogOf("+a.Deps+".orm)")
	}
	if a.Imports {
		out = append(out, "imports: "+a.ImportsExpr())
	}
	return out
}

// ImportsExpr builds the API's importers (#820) over Deps, for its router
// and for the worker that settles their lines: the implementation's
// importPerson looks up whom an import acts as, or the identity store does.
func (a *TypeScriptAPI) ImportsExpr() string {
	store := ""
	if a.Database != nil && a.Database.Store != "" {
		store = ", " + a.Database.Store
	}
	return "await " + a.Module + ".importersFor(" + a.Impl + ", " + a.Deps + store + ")"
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
// runtime's AccessEntry for its APIs' grants, access log, and DB-backed
// UUID tenant lookups (D156, #923).
func (s *TypeScriptServer) AccessImports() []string {
	var grants, log, teams, links, uuid bool
	for _, a := range s.APIs {
		grants = grants || a.Grants
		teams = teams || a.Teams
		log = log || a.AccessLog
		links = links || a.ShareLinks
		uuid = uuid || a.NeedsTenantUUIDToDb()
	}
	var out []string
	if log {
		out = append(out, "accessLogOf")
	}
	if grants {
		out = append(out, "grantAuthenticator")
	}
	if links {
		out = append(out, "shareLinkAuthenticator")
	}
	if teams {
		out = append(out, "teamAuthenticator")
	}
	if uuid {
		out = append(out, "uuidToDb")
	}
	return out
}

// planTenancy copies multi-tenancy configuration (#923) from the TypeScript
// API output and shared apigen routes onto api. Called after Identity,
// Database, ORM, and RuntimeRoutes are planned on api.
func (api *TypeScriptAPI) planTenancy(o *tsrestgen.APIOutput, r *apigen.APIOutput, stem string, taken *codegen.NameAllocator) {
	hasTenancy := (o != nil && o.HasTenancy) || (r != nil && r.HasTenancy)
	if !hasTenancy {
		return
	}
	api.HasTenancy = true
	api.TenancyMode = ir.TenancyResolveHost
	api.FailClosedOnUnknownHost = true
	if r != nil && r.HasTenancy {
		if r.TenancyMode != "" {
			api.TenancyMode = r.TenancyMode
		}
		api.FailClosedOnUnknownHost = r.FailClosedOnUnknownHost
		api.TenancyIssuerClaim = r.TenancyIssuerClaim
	}
	if o != nil && o.HasTenancy {
		api.RouterResolvesTenant = true
		if o.TenancyMode != "" {
			api.TenancyMode = o.TenancyMode
		}
		api.FailClosedOnUnknownHost = o.FailClosedOnUnknownHost
		if o.TenancyIssuerClaim != "" {
			api.TenancyIssuerClaim = o.TenancyIssuerClaim
		}
	}
	if api.TenancyMode == ir.TenancyResolveIssuerClaim && api.TenancyIssuerClaim == "" {
		api.TenancyIssuerClaim = "tenant_id"
	}
	if r != nil && r.TenantTable != "" {
		api.TenantTable = r.TenantTable
		api.TenantRepository = tsgen.RepositoryMember(r.TenantTable)
		api.TenantHostField = r.TenantHostField
		api.TenantHostColumn = r.TenantHostColumn
		api.TenantKeyField = r.TenantKeyField
		if api.TenantKeyField == "" {
			api.TenantKeyField = "id"
		}
		api.TenantKeyColumn = r.TenantKeyColumn
		if api.TenantKeyColumn == "" {
			api.TenantKeyColumn = "id"
		}
		api.TenantKeyIsUUID = r.TenantKeyIsUUID
	}
	if api.Identity == "" && api.ORM && api.TenantRepository != "" {
		switch api.TenancyMode {
		case "", ir.TenancyResolveHost:
			api.DefaultTenantLookupFromDB = api.TenantHostField != ""
		case ir.TenancyResolvePathPrefix:
			api.DefaultTenantLookupFromDB = api.TenantKeyField != ""
		}
	}
	if api.RuntimeRoutes != "" {
		api.TenancyOptionsVar = taken.Take(stem + "Tenancy")
	}
}

// NeedsTenantUUIDToDb reports whether main.ts / fetch.ts calls uuidToDb in
// its ORM-backed tenant lookup helper (#923).
func (a *TypeScriptAPI) NeedsTenantUUIDToDb() bool {
	return a.HasTenancy && a.Identity == "" && a.DefaultTenantLookupFromDB && a.TenantKeyIsUUID
}

// HasTenancyRuntimeRoutes reports whether any served API has both HasTenancy
// and wired runtime routes, so main.ts / fetch.ts imports tenantMiddleware
// and runs it ahead of runtimeRoutes (#923).
func (s *TypeScriptServer) HasTenancyRuntimeRoutes() bool {
	return slices.ContainsFunc(s.APIs, func(a *TypeScriptAPI) bool {
		return a.HasTenancy && a.RuntimeRoutes != ""
	})
}

// TenancyOptionsLiteral returns the TypeScript TenantMiddlewareOptions object
// literal for an API with HasTenancy enabled (#923).
func (a *TypeScriptAPI) TenancyOptionsLiteral() string {
	mode := a.TenancyMode
	if mode == "" {
		mode = ir.TenancyResolveHost
	}
	parts := []string{
		"mode: " + tsQuote(mode),
		fmt.Sprintf("failClosedOnUnknownHost: %t", a.FailClosedOnUnknownHost),
	}
	if a.TenancyIssuerClaim != "" {
		parts = append(parts, "issuerClaim: "+tsQuote(a.TenancyIssuerClaim))
	}
	parts = append(parts, "skipPaths: ['/healthz', '/readyz']")
	switch {
	case a.Identity != "" && a.Database != nil && a.Database.Store != "":
		parts = append(parts,
			fmt.Sprintf("lookupHost: host => %s.resolveTenantByHost(host)", a.Database.Store),
			fmt.Sprintf("lookupKey: key => %s.resolveTenantByKey(key)", a.Database.Store),
		)
	case a.DefaultTenantLookupFromDB && a.ORM && a.TenantRepository != "":
		keyExpr := fmt.Sprintf("String(row.%s)", a.TenantKeyField)
		if a.TenantKeyIsUUID {
			keyExpr = fmt.Sprintf("uuidToDb(row.%s)", a.TenantKeyField)
		}
		switch mode {
		case ir.TenancyResolveHost:
			if a.TenantHostField != "" {
				parts = append(parts, fmt.Sprintf(
					"lookupHost: async host => { const found = await %s.orm.asSystem().%s.findMany({ %s: { eq: host as never } }, { limit: 1, count: false }); const row = found.rows[0]; return row ? %s : null; }",
					a.Deps, a.TenantRepository, a.TenantHostField, keyExpr,
				))
			}
		case ir.TenancyResolvePathPrefix:
			if a.TenantKeyField != "" {
				if a.TenantKeyIsUUID {
					parts = append(parts, fmt.Sprintf(
						"lookupKey: async key => { let dbKey: string; try { dbKey = uuidToDb(key); } catch { return null; } const found = await %s.orm.asSystem().%s.findMany({ %s: { eq: dbKey as never } }, { limit: 1, count: false }); const row = found.rows[0]; return row ? %s : null; }",
						a.Deps, a.TenantRepository, a.TenantKeyField, keyExpr,
					))
				} else {
					parts = append(parts, fmt.Sprintf(
						"lookupKey: async key => { const found = await %s.orm.asSystem().%s.findMany({ %s: { eq: key as never } }, { limit: 1, count: false }); const row = found.rows[0]; return row ? %s : null; }",
						a.Deps, a.TenantRepository, a.TenantKeyField, keyExpr,
					))
				}
			}
		}
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

// tenancyRouterOption returns the RouterOptions.tenancy property for an API
// with HasTenancy enabled (#923), or empty when tenancy is off.
func (a *TypeScriptAPI) tenancyRouterOption() string {
	if !a.HasTenancy {
		return ""
	}
	if a.TenancyOptionsVar != "" {
		return "tenancy: " + a.TenancyOptionsVar
	}
	return "tenancy: " + a.TenancyOptionsLiteral()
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
