package generator

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	ir "github.com/parable-work/superschematic/ir"
)

// typeScriptProviders is what a TypeScript API's Deps holds of its runtime
// providers (D159, #608, #702): the slots its @envVars class names, and the
// provider packages its config lists, each imported by its npm package name
// when listed by name or by its directory relative to the API package's
// when listed by directory. A provider of a Rust crate alone has no package
// a TypeScript server links, and providersFrom refuses a slot that names it
// at start. Nil for an API whose config names no slot.
func (r run) typeScriptProviders() (*tsrestgen.DepsProviders, error) {
	apps := tsrestgen.AppsOf(r.Schema)
	slots, err := r.Schema.ProviderSlotsOf()
	if err != nil {
		return nil, err
	}
	if len(slots) == 0 {
		if len(apps) == 0 {
			return nil, nil
		}
		return &tsrestgen.DepsProviders{Apps: apps}, nil
	}
	out := &tsrestgen.DepsProviders{Apps: apps}
	for _, slot := range slices.Sorted(maps.Keys(slots)) {
		out.Slots = append(out.Slots, tsrestgen.DepsProviderSlot{Slot: slot, Interface: slots[slot]})
	}
	providers := slices.Clone(r.Schema.Providers)
	slices.SortFunc(providers, func(a, b *ir.RuntimeProvider) int { return strings.Compare(a.Name, b.Name) })
	apiDir := APIDir(r.Options.OutputRoot, r.Config.Name)
	idents := map[string]bool{}
	for _, p := range providers {
		if p == nil || p.Package == "" {
			continue
		}
		ident := codegen.UniqueName(tsutil.ToCamelCase(p.Name)+"Provider", "", func(name string) bool { return idents[name] })
		idents[ident] = true
		if p.Npm != "" {
			spec, targetDir, err := resolveNpmProviderSpec(r.Config.Name, p, apiDir)
			if err != nil {
				return nil, err
			}
			out.Packages = append(out.Packages, tsrestgen.DepsProviderPackage{
				Name:    p.Name,
				Ident:   ident,
				Import:  p.Npm,
				Package: p.Npm,
				Spec:    spec,
				Dir:     targetDir,
			})
			out.CallerKeys = out.CallerKeys || p.CallsTheApp()
			continue
		}
		if p.Dir == "" {
			return nil, fmt.Errorf("generator: the TypeScript server of %s links runtime provider %s, whose directory the loader did not read", r.Config.Name, p.Name)
		}
		rel, err := naming.RelPath(apiDir, p.Dir)
		if err != nil {
			return nil, err
		}
		rel = filepath.ToSlash(rel)
		if !strings.HasPrefix(rel, ".") {
			rel = "./" + rel
		}
		out.Packages = append(out.Packages, tsrestgen.DepsProviderPackage{
			Name:   p.Name,
			Ident:  ident,
			Import: rel,
			Dir:    p.Dir,
		})
		out.CallerKeys = out.CallerKeys || p.CallsTheApp()
	}
	return out, nil
}

// resolveNpmProviderSpec returns the package.json dependency spec for an
// npm-listed provider p in the generated API package at apiDir, plus the
// local directory on disk when the spec refers to a local package (file: or
// workspace:). Relative file: specs are rewritten against apiDir; missing
// or unresolvable specs are refused (#608).
func resolveNpmProviderSpec(apiName string, p *ir.RuntimeProvider, apiDir string) (spec, targetDir string, err error) {
	rawSpec := strings.TrimSpace(p.NpmSpec)
	if rawSpec == "" {
		return "", "", fmt.Errorf("generator: the TypeScript server of %s links npm provider %s (%s), which no enclosing package.json declares in dependencies; add %q to package.json, or list its directory instead (#608)", apiName, p.Name, p.Npm, p.Npm)
	}
	for _, unsupported := range []string{"link:", "portal:", "catalog:"} {
		if strings.HasPrefix(rawSpec, unsupported) {
			return "", "", fmt.Errorf("generator: the TypeScript server of %s links npm provider %s (%s) with spec %q, which cannot be resolved in the generated API package's workspace; use a registry range, a file: path, or list its directory instead (#608)", apiName, p.Name, p.Npm, rawSpec)
		}
	}
	if strings.HasPrefix(rawSpec, "file:") || strings.HasPrefix(rawSpec, "./") || strings.HasPrefix(rawSpec, "../") {
		rawPath := strings.TrimPrefix(rawSpec, "file:")
		if rawPath == "" {
			return "", "", fmt.Errorf("generator: the TypeScript server of %s links npm provider %s (%s) with empty file: spec %q (#608)", apiName, p.Name, p.Npm, rawSpec)
		}
		native := filepath.FromSlash(rawPath)
		if filepath.IsAbs(native) {
			clean := filepath.Clean(native)
			if _, err := os.Stat(clean); err != nil {
				return "", "", fmt.Errorf("generator: the TypeScript server of %s links npm provider %s (%s) with spec %q, whose target %s cannot be read: %w (#608)", apiName, p.Name, p.Npm, rawSpec, clean, err)
			}
			return "file:" + filepath.ToSlash(clean), clean, nil
		}
		if p.NpmSpecDir == "" {
			return "", "", fmt.Errorf("generator: the TypeScript server of %s links npm provider %s (%s) with relative spec %q, whose enclosing package.json directory the loader did not record (#608)", apiName, p.Name, p.Npm, rawSpec)
		}
		target := filepath.Clean(filepath.Join(p.NpmSpecDir, native))
		if _, err := os.Stat(target); err != nil {
			return "", "", fmt.Errorf("generator: the TypeScript server of %s links npm provider %s (%s) with spec %q, whose target %s cannot be read: %w (#608)", apiName, p.Name, p.Npm, rawSpec, target, err)
		}
		rel, err := naming.RelPath(apiDir, target)
		if err != nil {
			return "", "", err
		}
		rel = filepath.ToSlash(rel)
		if !strings.HasPrefix(rel, ".") {
			rel = "./" + rel
		}
		return "file:" + rel, target, nil
	}
	if strings.HasPrefix(rawSpec, "workspace:") {
		if p.Dir != "" {
			if real, err := filepath.EvalSymlinks(p.Dir); err == nil && !isInsideNodeModules(real) {
				targetDir = real
			}
		}
		return rawSpec, targetDir, nil
	}
	return rawSpec, "", nil
}

// isInsideNodeModules reports whether path lies inside a node_modules directory.
func isInsideNodeModules(p string) bool {
	return slices.Contains(strings.Split(filepath.ToSlash(filepath.Clean(p)), "/"), "node_modules")
}

// typeScriptRuntime sets what deps holds of the runtime pieces db, the
// API's database, declares, which the generated server wires over its
// repositories, on Postgres or, from the runtime's ./d1 entry, on SQLite
// and D1 (D189, #702): the notifier of its @notifier("dispatch") queue
// (D153); the inbound path of its conversations and its @runRequests
// queue (D157); the calendar of its @calendarSource tables (D152); search
// across its @searchable tables and their indexing queues (D155); and its
// @accessGrants and @accessLog tables (D156).
func typeScriptRuntime(deps *tsrestgen.DepsInfo, db *ir.Schema) {
	if db == nil {
		return
	}
	if dispatch := db.NotifierTable(ir.NotifierDispatch); dispatch != nil {
		deps.Notifier = &tsrestgen.DepsNotifier{
			Dispatch:    dispatch.Name,
			PushDevices: db.NotifierTable(ir.NotifierPushDevices) != nil,
		}
		if runs := db.RunRequestsQueue(); runs != nil && db.ConversationsTable(ir.ConversationsPart) != nil {
			deps.Inbound = &tsrestgen.DepsInbound{Runs: runs.Name}
		}
	}
	for _, td := range db.SearchableTables() {
		deps.Routes.Search = true
		if q := td.Searchable.Queue; q != "" && !slices.Contains(deps.Routes.SearchQueues, q) {
			deps.Routes.SearchQueues = append(deps.Routes.SearchQueues, q)
		}
	}
	slices.Sort(deps.Routes.SearchQueues)
	deps.Routes.SearchEnvironment = deps.Routes.Search && db.SearchesEnvironment()
	for _, td := range db.AudienceTables() {
		if q := td.Audience.Queue; q != "" && !slices.Contains(deps.Routes.AudienceQueues, q) {
			deps.Routes.AudienceQueues = append(deps.Routes.AudienceQueues, q)
		}
	}
	slices.Sort(deps.Routes.AudienceQueues)
	for _, td := range db.MentionsTables() {
		if q := td.Mentions.Queue; q != "" && !slices.Contains(deps.Routes.MentionQueues, q) {
			deps.Routes.MentionQueues = append(deps.Routes.MentionQueues, q)
		}
	}
	slices.Sort(deps.Routes.MentionQueues)
	for _, td := range db.Types {
		if td != nil && len(td.CalendarSources) > 0 {
			deps.Routes.Calendar = true
		}
	}
	for _, td := range db.Types {
		if td != nil && td.Attachments != nil {
			deps.Routes.Files = true
		}
	}
	if work := db.ImportsPart(ir.ImportsPartWork); work != nil {
		deps.Routes.ImportQueue = work.Name
	}
	deps.Routes.Grants = db.AccessGrantsTable() != nil
	deps.Routes.AccessLog = db.AccessLogTable() != nil
	deps.Routes.Teams = db.TeamMembersTable() != nil
	deps.Routes.ShareLinks = db.ShareLinksTable() != nil
	deps.Routes.Moderation = db.ModerationTable(ir.ModerationRestrictions) != nil
	// The durable MCP task and event sets (#1106): the task table with
	// its work queue, and the event log with its subscriptions.
	if tasks, work := db.MCPTasksPart(ir.MCPTasksPartTasks), db.MCPTasksPart(ir.MCPTasksPartWork); tasks != nil && work != nil && work.Queue != nil {
		// A tasks table tenancy scopes names its tenant column (#1269), as
		// the event tables do; the work queue's scoping is its queue
		// definition's (tenantScoped), which stamps and restores the tenant.
		deps.MCPTasks = &tsrestgen.DepsMCPTasks{Tasks: mcpScopedTableOf(db, tasks, mcpTaskMembers), Work: work.Name}
	}
	if log := db.MCPEventsPart(ir.MCPEventsPartLog); log != nil {
		deps.MCPEvents = &tsrestgen.DepsMCPEvents{Log: mcpScopedTableOf(db, log, mcpEventLogMembers)}
		if subs := db.MCPEventsPart(ir.MCPEventsPartSubscriptions); subs != nil {
			members := mcpEventSubscriptionMembers
			if subs.KeepsWebhookEndpoints() {
				members = slices.Concat(members, webhookEndpointMembers)
			}
			table := mcpScopedTableOf(db, subs, members)
			deps.MCPEvents.Subscriptions = &table
		}
		if deliveries := db.MCPEventsPart(ir.MCPEventsPartDeliveries); deliveries != nil && deliveries.Queue != nil {
			deps.MCPEvents.Deliveries = deliveries.Name
		}
	}
}

// The fields of each expanded @mcpTasks and @mcpEvents table the runtime's
// durable sets read, each the member its table interface names it by
// (mcp-tasks-sql.ts, mcp-events-sql.ts).
var (
	mcpTaskMembers = []string{"id", "callerSubject", "callerJson", "toolName", "operationKey", "idempotencyKey", "argumentsJson", "status", "statusMessage",
		"inputRequestsJson", "inputResponsesJson", "resultJson", "errorJson", "pollIntervalMs", "expiresAt", "traceparent", "createdAt", "updatedAt"}
	mcpEventLogMembers          = []string{"id", "seq", "eventId", "name", "subjectTable", "subjectKey", "payloadJson", "createdAt"}
	mcpEventSubscriptionMembers = []string{"id", "callerSubject", "eventName", "filterJson", "callbackUrl", "secret", "expiresAt", "lastSeq", "createdAt", "updatedAt"}
	// webhookEndpointMembers are those { endpoints: true } adds (#821), and
	// webhookEndpointColumns reads.
	webhookEndpointMembers = []string{"endpoint", "owner", "description", "disabledAt", "disabledReason", "previousSecret", "previousSecretUntil"}
)

// mcpTableOf is td's names as the runtime reads them: its SQL table, and
// the column of each of members, the field of its name, which the loader
// adds unless the class declares it.
func mcpTableOf(db *ir.Schema, td *ir.TypeDef, members []string) tsrestgen.MCPTable {
	out := tsrestgen.MCPTable{Type: td.Name, Table: sqlutil.TableName(td)}
	for _, member := range members {
		column := sqlutil.ColumnNameOf(member)
		for _, f := range td.Fields {
			if f != nil && f.Name == member {
				column = sqlutil.ColumnNameIn(db, f)
				break
			}
		}
		out.Columns = append(out.Columns, tsrestgen.MCPColumn{Member: member, Column: column})
	}
	return out
}

// mcpScopedTableOf is an @mcpEvents or @mcpTasks table's names, as
// mcpTableOf's, and its tenant column when tenancy scopes it (#1166,
// #1269): the store names the tenant in every statement on it, as the
// idempotency store does (#1122). A @tenantGlobal table names none.
func mcpScopedTableOf(db *ir.Schema, td *ir.TypeDef, members []string) tsrestgen.MCPTable {
	out := mcpTableOf(db, td, members)
	if td.TenantScoped && !td.TenantGlobal {
		out.Tenant = ir.TenantIDColumn
	}
	return out
}

// typeScriptRuntimeQueues are the queues of db, schema, whose @worker a
// runtime piece runs in TypeScript beside the dispatcher's: the notifier's
// dispatch queue (D153), the @searchable declarations' queues (D155) and
// the @audience declarations' (D156, #734) and the @mentions' (#1348),
// whichever dialect the database's DB service lists first (#702).
// typeScriptRuntime sets the same for the API's own build.
func (r run) typeScriptRuntimeQueues(db string, schema *ir.Schema) []string {
	deps := tsrestgen.DepsInfo{}
	typeScriptRuntime(&deps, schema)
	var out []string
	if deps.Notifier != nil {
		out = append(out, deps.Notifier.Dispatch)
	}
	out = append(out, deps.Routes.SearchQueues...)
	if deps.MCPTasks != nil {
		out = append(out, deps.MCPTasks.Work)
	}
	if deps.MCPEvents != nil && deps.MCPEvents.Deliveries != "" {
		out = append(out, deps.MCPEvents.Deliveries)
	}
	out = append(out, deps.Routes.AudienceQueues...)
	return append(out, deps.Routes.MentionQueues...)
}
