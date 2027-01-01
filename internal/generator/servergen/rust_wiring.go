package servergen

import (
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
)

// The runtime parts of an API's database in a Rust entrypoint (#620, #622,
// #617, #610): main.rs asks the implementation's create_wiring for its
// Wire, builds the API crate's Wired over the database's pool, its config
// and its providers, and fills Deps with the notifier, the dispatcher and
// the inbound path Wired holds. A server's then wraps the implementation's
// authenticator in the grants' and the access log (Wired::handlers),
// merges the parts' routes beside the API's router (Wired::routes) and
// holds its MCP endpoint's calls to an agent run's autonomy
// (Wired::mcp_gate); a worker of a queue a part handles runs it through
// Wired (rustrestgen's RuntimeWorkers), with no create_workers.

// RustWiring is how main.rs builds an API's runtime parts.
type RustWiring struct {
	// Wired is the variable of the API crate's Wired, Wire the
	// implementation's Wire, and Deps the WiringDeps both are built over.
	Wired string
	Wire  string
	Deps  string

	// Providers is the variable of the API's runtime providers, which
	// WiringDeps and Deps share, empty for an API with none.
	Providers string

	// Parts are the fields of Deps Wired fills: notifier, agents and
	// inbound, those the database has.
	Parts []string

	// Handlers is whether a server wraps the implementation's
	// authenticator (Wired::handlers), Routes the variable of the parts'
	// routes it merges, Gate whether its MCP endpoint takes the
	// dispatcher's call gate, RouteGate whether its HTTP routes take the
	// dispatcher's route gate (#622), and Tools whether it serves the
	// calendar's and the search's tools (#617). All are a server's alone.
	Handlers  bool
	Routes    string
	Gate      bool
	RouteGate bool
	Tools     bool

	// McpTasks and McpEvents are whether a server's MCP endpoint keeps its
	// tasks and its events in the database (#1106), and McpEventsHub the
	// SubscriptionHub whose change notices wake its streams on Postgres.
	McpTasks     bool
	McpEvents    bool
	McpEventsHub string
	// WebhookEndpoints is whether a server's router runs its webhook
	// endpoints' operations through Wired::webhook_endpoints (#821).
	WebhookEndpoints bool
	// McpTasksRun is the task that runs the endpoint's tasks in the
	// server's process (Wired::run_mcp_tasks), when the API declares no
	// @worker of their work queue (#1106); empty otherwise.
	McpTasksRun string
	// McpWebhooksRun is the task that delivers the endpoint's events to
	// their webhooks in the server's process
	// (Wired::run_mcp_webhook_deliveries), when the API declares no @worker
	// of the deliveries' queue (#1106); empty otherwise.
	McpWebhooksRun string

	// EnvironmentSearch holds stack-level environment search wiring when the
	// stack names a search database (@stack({ search }), #740).
	EnvironmentSearch *RustEnvironmentSearch
}

// planRustWiring plans the runtime parts of a's API, o, when its crate
// builds them: a job's, a worker's and a deriver's Deps hold them too, and
// a server mounts their routes.
func planRustWiring(o *rustrestgen.APIOutput, a *RustAPI, taken *codegen.NameAllocator, stem string, background, runsWired bool) {
	w := o.Wiring()
	if w == nil || a.Database == nil {
		return
	}
	if background && !runsWired && !w.Notifier() && !w.Agents() && !w.Inbound && !a.Providers {
		// A job, a deriver or a worker of the implementation's own
		// queue takes none of the parts into its Deps and runs no queue
		// through Wired, so it builds none: a database whose parts are
		// the MCP endpoint's, say (#1106).
		return
	}
	wiring := &RustWiring{
		Wired: taken.Take(stem + "_wired"),
		Wire:  taken.Take(stem + "_wire"),
		Deps:  taken.Take(stem + "_wiring_deps"),
	}
	if a.Providers {
		wiring.Providers = taken.Take(stem + "_providers")
	}
	if w.Notifier() {
		wiring.Parts = append(wiring.Parts, "notifier")
	}
	if w.Agents() {
		wiring.Parts = append(wiring.Parts, "agents")
	}
	if w.Inbound {
		wiring.Parts = append(wiring.Parts, "inbound")
	}
	if !background {
		wiring.Handlers = o.WiringAuthenticates()
		wiring.Routes = taken.Take(stem + "_wired_routes")
		wiring.Gate = w.Agents() && o.MCP != nil
		wiring.RouteGate = w.Agents()
		wiring.Tools = (len(w.Search) > 0 || w.Calendar) && o.MCP != nil
		wiring.McpTasks = w.McpTasks != "" && o.MCP != nil
		wiring.McpEvents = o.WiresMcpEvents()
		wiring.WebhookEndpoints = o.HasWebhookEndpointService()
		if wiring.McpTasks && o.ServerRunsMcpTasks() {
			wiring.McpTasksRun = taken.Take(stem + "_mcp_tasks")
		}
		if wiring.McpEvents && o.ServerRunsMcpWebhooks() {
			wiring.McpWebhooksRun = taken.Take(stem + "_mcp_webhooks")
		}
	}
	a.Wiring = wiring
}

// rustAPIWiring selects the bindings that differ between an HTTP server,
// an app and an API in an embedded binary. The latter builds another copy
// of its dependencies for its workers.
type rustAPIWiring struct {
	*RustAPI
	DepsVar  string
	Loopback *Loopback
	App      bool
	Embedded *EmbeddedAPI
}

// APIWiring is the context for rs-api-deps and rs-api-implementations.
func (s *RustServer) APIWiring(api *RustAPI) rustAPIWiring {
	return rustAPIWiring{RustAPI: api, DepsVar: api.Deps, Loopback: s.Loopback, App: s.App != nil}
}

// ProvidersInit is the expression Deps.providers is filled with: the
// providers WiringDeps shares, or those the API's config configures.
func (a *RustAPI) ProvidersInit() string {
	if a.Wiring != nil && a.Wiring.Providers != "" {
		return "Arc::clone(&" + a.Wiring.Providers + ")"
	}
	return "std::sync::Arc::new(configure(" + rustString(a.Service) + ", " + a.Alias + "::providers::from_config(&" + a.Config + "))?)"
}

// WiringLets are main.rs's statements that build the API's runtime parts,
// before its Deps: its providers, when it has them, the WiringDeps, the
// implementation's Wire, and Wired. shared says whether the config is
// cloned into WiringDeps: on a server, which reads it again, and in a
// background entrypoint, whose Deps takes it after.
func (a *RustAPI) WiringLets() string {
	w := a.Wiring
	const indent = "    "
	var b strings.Builder
	b.WriteString(indent + "// Its database's runtime parts (#620, #622, #617, #610), which its\n")
	b.WriteString(indent + "// implementation's create_wiring shapes.\n")
	if w.Providers != "" {
		b.WriteString(a.providersLet() + "\n")
	}
	b.WriteString(indent + "let " + w.Deps + " = " + a.Alias + "::WiringDeps {\n")
	b.WriteString(indent + indent + "db: " + a.Database.Var + ".clone(),\n")
	if a.Config != "" {
		b.WriteString(indent + indent + "config: " + a.Config + ".clone(),\n")
	}
	if w.Providers != "" {
		b.WriteString(indent + indent + "providers: Arc::clone(&" + w.Providers + "),\n")
	}
	b.WriteString(indent + "};\n")
	b.WriteString(rustLet(w.Wire, a.ImplAlias+"::"+rustrestgen.WiringFunc+"(&"+w.Deps+")", ".await", "map_err(|err| format!(\"wiring of "+a.Service+": {err}\"))?") + "\n")
	b.WriteString(rustLet(w.Wired, a.Alias+"::Wired::new(&"+w.Deps+", "+w.Wire+")", "map_err(|err| format!(\"runtime parts of "+a.Service+": {err}\"))?"))
	if w.EnvironmentSearch != nil {
		b.WriteString("\n" + a.environmentSearchLet())
	}
	return b.String()
}

// environmentSearchLet attaches stack-level environment search wiring (#740)
// to Wired, formatted to match rustfmt.
func (a *RustAPI) environmentSearchLet() string {
	w := a.Wiring
	env := w.EnvironmentSearch
	const indent = "    "
	var b strings.Builder
	call := w.Wired + ".with_environment_search(" + a.Alias + "::EnvironmentSearchWiring {"
	head := indent + "let " + w.Wired + " = " + call
	inner := indent + indent
	closeLine := indent + "});"
	if len(head) > rustWidth {
		rhs := indent + indent + call
		if len(rhs) <= rustWidth {
			head = indent + "let " + w.Wired + " =\n" + rhs
			inner = indent + indent + indent
			closeLine = indent + indent + "});"
		} else {
			head = indent + "let " + w.Wired + " = " + w.Wired + ".with_environment_search(\n" +
				indent + indent + a.Alias + "::EnvironmentSearchWiring {"
			inner = indent + indent + indent
			closeLine = indent + indent + "},\n" + indent + ");"
		}
	}
	b.WriteString(head + "\n")
	b.WriteString(inner + "database: " + rustString(a.Database.Service) + ".to_owned(),\n")
	indexLine := inner + "index: " + env.IndexAlias + "::orm::postgres::tables(" + env.Database.Var + ".clone()),"
	if len(indexLine) <= rustWidth {
		b.WriteString(indexLine + "\n")
	} else {
		b.WriteString(inner + "index: " + env.IndexAlias + "::orm::postgres::tables(\n" + inner + indent + env.Database.Var + ".clone(),\n" + inner + "),\n")
	}
	if len(env.Sources) == 0 {
		b.WriteString(inner + "sources: std::collections::BTreeMap::new(),\n")
	} else {
		b.WriteString(inner + "sources: std::collections::BTreeMap::from([\n")
		for _, src := range env.Sources {
			tuple := "(" + rustString(src.Service) + ".to_owned(), " + src.Alias + "::orm::postgres_definition()?),"
			if len(tuple) <= 60 && len(inner+indent+tuple) <= rustWidth {
				b.WriteString(inner + indent + tuple + "\n")
			} else {
				b.WriteString(inner + indent + "(\n" + inner + indent + indent + rustString(src.Service) + ".to_owned(),\n" + inner + indent + indent + src.Alias + "::orm::postgres_definition()?,\n" + inner + indent + "),\n")
			}
		}
		b.WriteString(inner + "]),\n")
	}
	b.WriteString(closeLine)
	return b.String()
}

// WiredFields are the fields of the API's Deps literal that Wired fills,
// indented as the literal's.
func (a *RustAPI) WiredFields() []string {
	if a.Wiring == nil {
		return nil
	}
	fields := make([]string, len(a.Wiring.Parts))
	for i, part := range a.Wiring.Parts {
		fields[i] = "        " + part + ": " + a.Wiring.Wired + "." + part + ".clone(),"
	}
	return fields
}

// WiredHandlersLet is a server's statement that wraps the handlers'
// authenticator as Wired says (#610).
func (a *RustAPI) WiredHandlersLet() string {
	return rustLetChain(a.Handlers, a.Wiring.Wired, "handlers("+a.Handlers+")", "map_err(|err| format!(\"authenticator of "+a.Service+": {err}\"))?")
}

// WiredRoutesLet is a server's statement that builds the parts' routes,
// whose callers the API's Implementations establish.
func (a *RustAPI) WiredRoutesLet() string {
	if a.HasTenancy {
		return rustLetChain(
			a.Wiring.Routes,
			a.Wiring.Wired+".routes(&"+a.Implementations+")",
			"layer(tenancy::tenant_layer("+a.Implementations+".tenancy.clone()))",
		)
	}
	return rustLet(a.Wiring.Routes, a.Wiring.Wired+".routes(&"+a.Implementations+")")
}

// McpOptions is the router options' mcp field's value: the endpoint's
// options with the confirmation key (D93), shared confirmation store when
// a memory store is configured (#668), the dispatcher's call gate
// (D183, #622) and the calendar's and the search's tools (#617), as
// rustfmt lays the chain out from indent.
func (a *RustAPI) McpOptions(indent string) string {
	root := "EndpointOptions::default()"
	var calls []string
	if a.MCPConfirmationKey != "" {
		calls = append(calls, ".with_confirmation_key("+a.MCPConfirmationKey+".as_str())")
	}
	if a.MCPConfirmationStore != nil {
		service := rustString(a.Service)
		store := "Arc::clone(&" + a.MCPConfirmationStore.Var + ")"
		oneLine := ".with_confirmation_store(Arc::new(MemoryStoreConfirmationStore::new(" + service + ", " + store + ")))"
		if len(indent)+4+len(oneLine) <= rustWidth {
			calls = append(calls, oneLine)
		} else {
			calls = append(calls, ".with_confirmation_store(Arc::new(MemoryStoreConfirmationStore::new(\n"+
				indent+"        "+service+",\n"+
				indent+"        "+store+",\n"+
				indent+"    )))")
		}
	}
	if a.Wiring != nil && a.Wiring.Gate {
		calls = append(calls, ".with_call_gate("+a.Wiring.Wired+".mcp_gate())")
	}
	if a.Wiring != nil && a.Wiring.Tools {
		calls = append(calls, ".with_tools("+a.Wiring.Wired+".mcp_tools())")
	}
	if a.Wiring != nil && a.Wiring.McpTasks {
		// The endpoint, once mounted, is what the generated runner runs
		// each task's call through, as its caller (#1106).
		calls = append(calls, ".with_tasks("+a.Wiring.Wired+".mcp_tasks())", ".with_task_runner("+a.Wiring.Wired+".mcp_route_runner())")
	}
	if a.Wiring != nil && a.Wiring.McpEvents {
		if a.Wiring.McpEventsHub != "" {
			calls = append(calls, ".with_events("+a.Wiring.Wired+".mcp_events_on(&"+a.Wiring.McpEventsHub+"))")
		} else {
			calls = append(calls, ".with_events("+a.Wiring.Wired+".mcp_events())")
		}
	}
	field := indent + "mcp: " + root + strings.Join(calls, "") + ","
	if len(calls) == 1 && !strings.Contains(calls[0], "\n") && len(field) <= rustWidth {
		return field
	}
	return indent + "mcp: " + root + "\n" + indent + "    " + strings.Join(calls, "\n"+indent+"    ") + ","
}

// McpTaskPermissionsLet is the statement that narrows the API's tasks to
// the roles their users hold now, from the identity runtime's store
// (#1106); empty for an API without both.
func (a *RustAPI) McpTaskPermissionsLet() string {
	if a.Wiring == nil || !a.Wiring.McpTasks || a.Identity == "" || a.Database == nil || a.Database.Store == "" {
		return ""
	}
	const indent = "    "
	w, store := a.Wiring.Wired, a.Database.Store
	let := indent + "let " + w + " = " + w + ".with_mcp_task_permissions(Arc::new(IdentityTaskPermissions::new(Arc::clone(&" + store + "))));"
	if len(let) > rustWidth {
		// As rustfmt breaks the call.
		let = indent + "let " + w + " = " + w + ".with_mcp_task_permissions(Arc::new(\n" +
			indent + indent + "IdentityTaskPermissions::new(Arc::clone(&" + store + ")),\n" +
			indent + "));"
	}
	return indent + "// A task runs with no permission its caller had when it made it and\n" +
		indent + "// does not hold now: the roles its user holds in the identity store.\n" + let
}

// RunsMcpTasks reports whether the server runs an API's MCP tasks, or
// delivers its MCP events to their webhooks, in its process (#1106).
func (s *RustServer) RunsMcpTasks() bool {
	return slices.ContainsFunc(s.APIs, func(a *RustAPI) bool {
		return a.Wiring != nil && (a.Wiring.McpTasksRun != "" || a.Wiring.McpWebhooksRun != "")
	})
}

// McpTaskPermissions reports whether an API narrows its MCP tasks with the
// identity runtime's store (#1106).
func (s *RustServer) McpTaskPermissions() bool {
	return slices.ContainsFunc(s.APIs, func(a *RustAPI) bool { return a.McpTaskPermissionsLet() != "" })
}

// WiresMcp reports whether the API's MCP endpoint takes options of its
// runtime parts: the dispatcher's call gate, the calendar's and the
// search's tools, or its durable tasks and events (#1106).
func (a *RustAPI) WiresMcp() bool {
	return a.Wiring != nil && (a.Wiring.Gate || a.Wiring.Tools || a.Wiring.McpTasks || a.Wiring.McpEvents)
}

// WiresRouteGate reports whether the API's HTTP router takes the dispatcher's
// route-level @autonomy gate (#622).
func (a *RustAPI) WiresRouteGate() bool {
	return a.Wiring != nil && a.Wiring.RouteGate
}

// RuntimeRun is a worker's statement that runs a queue a part of the API's
// database handles through Wired, or its importers' through Imports
// (#820), keeping its outcome in worked when the
// worker closes anything after.
func (s *RustServer) RuntimeRun() string {
	wired, run := s.APIs[0].Imports, "run(options, shutdown)"
	if s.Worker.RunFunc != "" {
		wired, run = s.APIs[0].Wiring.Wired, s.Worker.RunFunc+"(options, shutdown)"
	}
	if s.Closes() {
		return rustLetChain("worked", wired, run, "await")
	}
	const indent = "    "
	if chain := wired + "." + run + ".await?"; len(chain) <= rustChainWidth {
		return indent + chain + ";"
	}
	return indent + wired + "\n" + indent + indent + "." + run + "\n" + indent + indent + ".await?;"
}

// providersLet is the statement that configures the API's providers once,
// for WiringDeps and Deps, as rustfmt lays it out: on one line when it
// fits, and else the configure call's arguments a line each inside the
// Arc::new it overflows into.
func (a *RustAPI) providersLet() string {
	const indent = "    "
	service, config := rustString(a.Service), a.Alias+"::providers::from_config(&"+a.Config+")"
	if line := indent + "let " + a.Wiring.Providers + " = Arc::new(configure(" + service + ", " + config + ")?);"; len(line) <= rustWidth {
		return line
	}
	return indent + "let " + a.Wiring.Providers + " = Arc::new(configure(\n" + indent + indent + service + ",\n" + indent + indent + config + ",\n" + indent + ")?);"
}

// CallerProvidersLet is a server's statement that keeps Deps' providers
// before the implementation's create takes Deps (#744).
func (a *RustAPI) CallerProvidersLet() string {
	return rustLet(a.CallerProviders, "Arc::clone(&"+a.Deps+".providers)")
}

// CallerHandlersLet is a server's statement that wraps the handlers'
// authenticator, the wired one or the implementation's, in the API crate's
// providers::caller_authenticator, outermost (#744).
func (a *RustAPI) CallerHandlersLet() string {
	const indent = "    "
	var b strings.Builder
	b.WriteString(indent + "let " + a.Handlers + " = " + a.Alias + "::Handlers {\n")
	b.WriteString(indent + indent + "authenticator: " + a.Alias + "::providers::caller_authenticator(\n")
	b.WriteString(indent + indent + indent + "&" + a.CallerProviders + ",\n")
	b.WriteString(indent + indent + indent + a.Handlers + ".authenticator,\n")
	b.WriteString(indent + indent + "),\n")
	if a.HandlersRest {
		b.WriteString(indent + indent + ".." + a.Handlers + "\n")
	}
	b.WriteString(indent + "};")
	return b.String()
}

// WrapsIdentity reports whether a server wraps the API's
// IdentityAuthenticator in wired authenticators (grants, teams, access
// log) and/or provider caller keys (#610, #614).
func (a *RustAPI) WrapsIdentity() bool {
	return a.Identity != "" && ((a.Wiring != nil && a.Wiring.Handlers) || a.CallerProviders != "")
}

// IdentityAuthenticatorLets are a server's statements that wrap the API's
// IdentityAuthenticator inside its wired authenticators (grants, teams,
// access log) and/or provider caller keys, then wrap the chain back into
// an IdentityAuthenticator so identity routes keep their Service
// (#610, #614).
func (a *RustAPI) IdentityAuthenticatorLets() string {
	const indent = "    "
	var b strings.Builder
	b.WriteString(rustLet(a.Identity, "Arc::new("+a.Identity+")") + "\n")
	init := "Arc::new(IdentityAuthenticator::new(Arc::clone(&" + a.Identity + ")))"
	typed := indent + "let " + a.IdentityAuthenticator + ": Arc<dyn Authenticator> = " + init + ";"
	if len(typed) <= rustWidth {
		b.WriteString(typed + "\n")
	} else {
		b.WriteString(indent + "let " + a.IdentityAuthenticator + ": Arc<dyn Authenticator> =\n" + indent + indent + init + ";\n")
	}
	if a.Wiring != nil && a.Wiring.Handlers {
		b.WriteString(indent + "// Its routes establish their callers in the grants' authenticator\n")
		b.WriteString(indent + "// around the identity service, and its access log records each call (#610).\n")
		b.WriteString(rustLetChain(a.IdentityAuthenticator, a.Wiring.Wired, "wrap_authenticator("+a.IdentityAuthenticator+")", "map_err(|err| format!(\"authenticator of "+a.Service+": {err}\"))?") + "\n")
	}
	if a.CallerProviders != "" {
		b.WriteString(indent + "// A provider that calls the app with its key, its slot's CALLER_KEY,\n")
		b.WriteString(indent + "// runs as the provider with its role alone, before any other\n")
		b.WriteString(indent + "// authenticator (#744, #614).\n")
		b.WriteString(rustLetCall(a.IdentityAuthenticator, a.Alias+"::providers::caller_authenticator", "", "&"+a.CallerProviders, a.IdentityAuthenticator) + "\n")
	}
	wrapOne := indent + "let " + a.IdentityAuthenticator + " = Arc::new(IdentityAuthenticator::wrap(" + a.Identity + ", " + a.IdentityAuthenticator + "));"
	if len(wrapOne) <= rustWidth {
		b.WriteString(wrapOne)
	} else {
		b.WriteString(indent + "let " + a.IdentityAuthenticator + " = Arc::new(IdentityAuthenticator::wrap(\n")
		b.WriteString(indent + indent + a.Identity + ",\n")
		b.WriteString(indent + indent + a.IdentityAuthenticator + ",\n")
		b.WriteString(indent + "));")
	}
	return b.String()
}
