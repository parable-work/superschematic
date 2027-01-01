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
	"github.com/parable-work/superschematic/internal/loader/mcpevents"
	"github.com/parable-work/superschematic/internal/loader/mcptasks"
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
	p := sqlutil.RuntimeParts(db)
	// The TypeScript dispatcher can run independently of the notifier
	// and takes the runs queue even when inbound isn't installed.
	if p.Requests != nil {
		deps.Agents = &tsrestgen.DepsAgents{Requests: p.Requests.Name}
		if p.RunRequests != nil {
			deps.Agents.RunRequests = p.RunRequests.Name
		}
	}
	if p.Dispatch != nil {
		deps.Notifier = &tsrestgen.DepsNotifier{Dispatch: p.Dispatch.Name, PushDevices: p.PushDevices}
		// TypeScript requires conversations and the queue for inbound.
		if p.RunRequests != nil && p.Conversations {
			deps.Inbound = &tsrestgen.DepsInbound{Runs: p.RunRequests.Name}
		}
	}
	deps.Routes.Search = p.Search
	deps.Routes.SearchQueues = p.SearchQueues
	deps.Routes.SearchEnvironment = p.SearchEnvironment
	deps.Routes.AudienceQueues = p.AudienceQueues
	// Keep the declarations even without a notifier. Only a server with
	// one installs mention handlers (tsrestgen.runtimeOf).
	deps.Routes.MentionQueues = p.MentionQueues
	deps.Routes.Calendar = p.Calendar
	deps.Routes.Files = p.Files
	if p.ImportWork != nil {
		deps.Routes.ImportQueue = p.ImportWork.Name
	}
	deps.Routes.Grants = p.Grants
	deps.Routes.AccessLog = p.AccessLog
	deps.Routes.Teams = p.Teams
	deps.Routes.ShareLinks = p.ShareLinks
	deps.Routes.Moderation = p.Restrictions != nil
	// Durable tasks require a work queue. Event delivery can be wired
	// independently of the subscriptions table.
	if p.Tasks != nil && p.Work != nil && p.Work.Queue != nil {
		deps.MCPTasks = &tsrestgen.DepsMCPTasks{Tasks: mcpScopedTableOf(db, p.Tasks), Work: p.Work.Name}
	}
	if p.Log != nil {
		deps.MCPEvents = &tsrestgen.DepsMCPEvents{Log: mcpScopedTableOf(db, p.Log)}
		if p.Subscriptions != nil {
			table := mcpScopedTableOf(db, p.Subscriptions)
			deps.MCPEvents.Subscriptions = &table
		}
		if p.Deliveries != nil && p.Deliveries.Queue != nil {
			deps.MCPEvents.Deliveries = p.Deliveries.Name
		}
	}
}

// mcpScopedTableOf uses the same members in the same order as the loader,
// including optional webhook endpoint fields. Resolve declared overrides
// against the actual schema and keep the default column for a missing
// member. The store scopes each statement to the table's tenant (#1269).
func mcpScopedTableOf(db *ir.Schema, td *ir.TypeDef) tsrestgen.MCPTable {
	var fields []*ir.FieldDef
	if td.MCPTasks != nil {
		fields, _ = mcptasks.PartFields(td.MCPTasks.Part)
	} else {
		fields, _ = mcpevents.PartFields(td.MCPEvents)
	}
	out := tsrestgen.MCPTable{Type: td.Name, Table: sqlutil.TableName(td)}
	for _, field := range fields {
		out.Columns = append(out.Columns, tsrestgen.MCPColumn{
			Member: field.Name, Column: sqlutil.KeyColumnIn(db, td, field.Name),
		})
	}
	if td.TenantScoped && !td.TenantGlobal {
		out.Tenant = ir.TenantIDColumn
	}
	return out
}
