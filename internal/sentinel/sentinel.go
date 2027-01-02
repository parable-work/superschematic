// Package sentinel emits the generated service sentinel files that let one
// schema service reference another as a value: src/service.generated.ts
// (export const WebDb = service({...})) plus the re-export line in the
// service's src/index.ts. Sentinels are the input to authDb-style config
// references and to any registered decorator that takes services as
// arguments. Kinds whose KindSpec sets NoSentinel are groupings, not
// members, and get none.
//
// It also writes, beside a DB service's sentinel, the declarations of the
// tables the schema's version graphs generate (EmitTables, #1031), which
// another schema names in @source.
//
// This is the only superschematic package that writes into the authoring tree; every
// write is idempotent (read-compare-write) so committed sentinels stay
// byte-stable across builds.
package sentinel

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// GeneratedFile is the sentinel path relative to the service directory.
const GeneratedFile = "src/service.generated.ts"

// IndexFile is the service's module index, relative to the service
// directory: the project's own, but for the re-exports EmitHandle and
// EmitTables maintain in it (OwnIndex).
const IndexFile = "src/index.ts"

// indexExportLine is the line EmitService maintains in src/index.ts, and
// indexExportHeader what heads an index it creates.
const (
	indexExportLine       = `export * from "./service.generated";`
	indexExportLineQuoted = `export * from './service.generated';`
	indexExportHeader     = "// The service.generated re-export is managed by superschematic; keep it in place."
)

// Options configures EnsureSiblings.
type Options struct {
	// ReadTSIdentity reads the name and kind of a TypeScript-form
	// schema.config.ts for a service directory. Wired to
	// tsreader.ReadServiceIdentity, which evaluates no other key, so a
	// config that imports a sibling's sentinel is read before that sentinel
	// exists (D34). Kept as a hook so this package does not depend on the
	// tsreader.
	ReadTSIdentity func(servicePath string) (*schemaconfig.SchemaConfig, error)

	// Registry supplies the kind set and the KindSpec.NoSentinel flag per
	// kind. nil means the core kinds, each of which gets a sentinel.
	Registry *registry.Registry

	// Log receives progress lines when set.
	Log io.Writer
}

// Skips reports whether services of kind get no sentinel: the registered
// KindSpec sets NoSentinel. A nil registry skips nothing.
func Skips(reg *registry.Registry, kind ir.SchemaKind) bool {
	if reg == nil {
		return false
	}
	spec, ok := reg.Kind(string(kind))
	return ok && spec.NoSentinel
}

// ConfigPackage is the authoring package that declares service and
// SchemaKind; the sentinel imports it through the specifier the naming's
// [package_aliases] table gives it.
const ConfigPackage = "@superschematic/schema-config"

// ConfigType is the type an API's handle carries as its config type: the
// service's @envVars class, which the sentinel imports as a type
// (docs/stack-model.md, section 4.3).
type ConfigType struct {
	// Name is the class name.
	Name string

	// Module is the class's module, relative to the sentinel
	// ("./config.schema").
	Module string
}

// ConfigTypeOf returns the config type an API schema's sentinel names: its
// config, the @envVars class no other extends (ir.Schema.EnvVarsType, D94),
// when a TypeScript schema file declares it. Only an API handle has a
// config type. An @envVars class from a data-form schema file has no
// TypeScript type to import, so its handle has none either, nor has a
// schema whose @envVars classes make no one config, which its load refuses.
func ConfigTypeOf(schema *ir.Schema) *ConfigType {
	if schema == nil || schema.Kind != ir.SchemaKindAPI {
		return nil
	}
	found, err := schema.EnvVarsType()
	if err != nil || found == nil || !strings.HasPrefix(found.Owner, "src/") || !strings.HasSuffix(found.Owner, ".ts") {
		return nil
	}
	return &ConfigType{Name: found.Name, Module: "./" + strings.TrimSuffix(strings.TrimPrefix(found.Owner, "src/"), ".ts")}
}

// JobsOf returns the names of an API schema's jobs, sorted, which its
// handle carries as its third type argument so that an environment's
// settings name only a job the API declares (docs/stack-model.md, section
// 4.3, D52). Only an API declares one.
func JobsOf(schema *ir.Schema) []string {
	if schema == nil || schema.Kind != ir.SchemaKindAPI {
		return nil
	}
	var jobs []string
	for _, job := range schema.Jobs {
		if job != nil && identifier.MatchString(job.Name) && !slices.Contains(jobs, job.Name) {
			jobs = append(jobs, job.Name)
		}
	}
	slices.Sort(jobs)
	return jobs
}

// WorkersOf returns the names of an API schema's workers, sorted, which its
// handle carries as its fourth type argument so that an environment's
// settings name only a worker the API declares (D53). Only an API declares
// one.
func WorkersOf(schema *ir.Schema) []string {
	if schema == nil || schema.Kind != ir.SchemaKindAPI {
		return nil
	}
	var workers []string
	for _, worker := range schema.Workers {
		if worker != nil && identifier.MatchString(worker.Name) && !slices.Contains(workers, worker.Name) {
			workers = append(workers, worker.Name)
		}
	}
	slices.Sort(workers)
	return workers
}

// DeriversOf returns the names of an API schema's derivers, sorted, which
// its handle carries as its fifth type argument so that an environment's
// settings name only a deriver the API declares (D74). Only an API
// declares one.
func DeriversOf(schema *ir.Schema) []string {
	if schema == nil || schema.Kind != ir.SchemaKindAPI {
		return nil
	}
	var derivers []string
	for _, deriver := range schema.Derivers {
		if deriver != nil && identifier.MatchString(deriver.Name) && !slices.Contains(derivers, deriver.Name) {
			derivers = append(derivers, deriver.Name)
		}
	}
	slices.Sort(derivers)
	return derivers
}

// AppsOf returns the names of an API schema's apps, sorted, which its
// handle carries as its sixth type argument so that an environment's
// settings and the stack's expose name only an app the API declares
// (D78). Only an API declares one.
func AppsOf(schema *ir.Schema) []string {
	if schema == nil || schema.Kind != ir.SchemaKindAPI {
		return nil
	}
	var apps []string
	for _, app := range schema.Apps {
		if app != nil && identifier.MatchString(app.Name) && !slices.Contains(apps, app.Name) {
			apps = append(apps, app.Name)
		}
	}
	slices.Sort(apps)
	return apps
}

// HandleTypes are what types an API's handle: its config type, the names
// of its jobs, the names of its workers, the names of its derivers and
// the names of its apps. Every other kind's handle has none.
type HandleTypes struct {
	Config   *ConfigType
	Jobs     []string
	Workers  []string
	Derivers []string
	Apps     []string
	// Import is the optional [imports.<alias>] alias for a materialized
	// imported service sentinel. Empty for local services.
	Import string
}

// HandleTypesOf reads what types a service's handle from its schema.
func HandleTypesOf(schema *ir.Schema) HandleTypes {
	return HandleTypes{Config: ConfigTypeOf(schema), Jobs: JobsOf(schema), Workers: WorkersOf(schema), Derivers: DeriversOf(schema), Apps: AppsOf(schema)}
}

// identifier is a TypeScript identifier a sentinel writes as a string
// literal type.
var identifier = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*$`)

// Content renders the sentinel file for a service. The SchemaKind enum in
// the schema-config package is closed over the core kinds (DB, API,
// General, Bucket, D54, and MemoryStore, D75; the ir constants), so those render as the enum
// member, which keeps committed sentinels byte-stable. Any other kind is an
// extension's
// and has no member: it renders as a string literal, which the kind slot's
// SchemaKindName type admits. Callers check the kind against their registry
// first (EmitService does).
//
// A non-nil configType makes the handle typed: the sentinel imports the
// class as a type and passes the kind and the class as service's type
// arguments, `service<"API", ShopApiConfig>({...})`. jobs, the names of
// the API's jobs, type it too, as the third argument, beside the config
// type or `unknown`: `service<"API", ShopApiConfig, "ExpireCarts">`.
// Without either, service infers the kind from the argument.
func Content(name string, kind ir.SchemaKind, n naming.Naming, configType *ConfigType, jobs ...string) string {
	return HandleContent(name, kind, n, HandleTypes{Config: configType, Jobs: jobs})
}

// HandleContent renders the sentinel file for a service as Content does,
// with the names of the API's workers, when it has any, as the fourth type
// argument, beside its jobs or `never` (D53):
// `service<"API", unknown, never, "FulfilOrders">`, and the names of its
// derivers, when it has any, as the fifth, beside its workers or `never`
// (D74): `service<"API", unknown, never, never, "TriageTickets">`, and the
// names of its apps, when it has any, as the sixth, beside its derivers
// or `never` (D78):
// `service<"API", unknown, never, never, never, "Backoffice">`.
func HandleContent(name string, kind ir.SchemaKind, n naming.Naming, types HandleTypes) string {
	configType, jobs := types.Config, types.Jobs
	handle := tsutil.ToClassName(name)
	specifier := n.OrDefault().Specifier(ConfigPackage)
	imports := "service"
	kindExpr := fmt.Sprintf("%q", string(kind))
	switch kind {
	case ir.SchemaKindDB, ir.SchemaKindAPI, ir.SchemaKindGeneral, ir.SchemaKindBucket, ir.SchemaKindMemoryStore:
		imports = "service, SchemaKind"
		kindExpr = "SchemaKind." + string(kind)
	case ir.SchemaKindSite:
		// A site is a core kind with an enum member (D55).
		imports = "service, SchemaKind"
		kindExpr = "SchemaKind." + string(kind)
	}
	typeImport, typeArgs := "", ""
	config := "unknown"
	if configType != nil {
		typeImport = fmt.Sprintf("import type { %s } from %q;\n", configType.Name, configType.Module)
		config = configType.Name
		typeArgs = fmt.Sprintf("<%q, %s>", string(kind), config)
	}
	if len(jobs) > 0 {
		names := make([]string, len(jobs))
		for i, job := range jobs {
			names[i] = fmt.Sprintf("%q", job)
		}
		typeArgs = fmt.Sprintf("<%q, %s, %s>", string(kind), config, strings.Join(names, " | "))
	}
	if len(types.Workers) > 0 {
		jobNames := "never"
		if len(jobs) > 0 {
			names := make([]string, len(jobs))
			for i, job := range jobs {
				names[i] = fmt.Sprintf("%q", job)
			}
			jobNames = strings.Join(names, " | ")
		}
		names := make([]string, len(types.Workers))
		for i, worker := range types.Workers {
			names[i] = fmt.Sprintf("%q", worker)
		}
		typeArgs = fmt.Sprintf("<%q, %s, %s, %s>", string(kind), config, jobNames, strings.Join(names, " | "))
	}
	union := func(list []string) string {
		if len(list) == 0 {
			return "never"
		}
		names := make([]string, len(list))
		for i, name := range list {
			names[i] = fmt.Sprintf("%q", name)
		}
		return strings.Join(names, " | ")
	}
	if len(types.Derivers) > 0 {
		typeArgs = fmt.Sprintf("<%q, %s, %s, %s, %s>", string(kind), config, union(jobs), union(types.Workers), union(types.Derivers))
	}
	if len(types.Apps) > 0 {
		typeArgs = fmt.Sprintf("<%q, %s, %s, %s, %s, %s>", string(kind), config, union(jobs), union(types.Workers), union(types.Derivers), union(types.Apps))
	}
	importField := ""
	if types.Import != "" {
		importField = fmt.Sprintf(", import: %q", types.Import)
	}
	return fmt.Sprintf(`// Code generated by superschematic sentinel. DO NOT EDIT.
import { %s } from %q;
%sexport const %s = service%s({ name: %q, kind: %s%s });
`, imports, specifier, typeImport, handle, typeArgs, name, kindExpr, importField)
}

// configTypeImport matches the type import Content writes for a typed
// handle; jobsTypeArg the jobs type argument it writes for an API with
// jobs, and workersTypeArg the jobs and the workers it writes for an API
// with workers, deriversTypeArg the jobs, the workers and the derivers
// it writes for an API with derivers, and appsTypeArg the jobs, the
// workers, the derivers and the apps it writes for an API with apps.
var (
	configTypeImport = regexp.MustCompile(`(?m)^import type \{ (\w+) \} from "([^"]+)";$`)
	jobsTypeArg      = regexp.MustCompile(`(?m)^export const \w+ = service<"[^"]+", [\w$]+, ((?:"[\w$]+"(?: \| )?)+)>\(`)
	workersTypeArg   = regexp.MustCompile(`(?m)^export const \w+ = service<"[^"]+", [\w$]+, (never|(?:"[\w$]+"(?: \| )?)+), ((?:"[\w$]+"(?: \| )?)+)>\(`)
	deriversTypeArg  = regexp.MustCompile(`(?m)^export const \w+ = service<"[^"]+", [\w$]+, (never|(?:"[\w$]+"(?: \| )?)+), (never|(?:"[\w$]+"(?: \| )?)+), ((?:"[\w$]+"(?: \| )?)+)>\(`)
	appsTypeArg      = regexp.MustCompile(`(?m)^export const \w+ = service<"[^"]+", [\w$]+, (never|(?:"[\w$]+"(?: \| )?)+), (never|(?:"[\w$]+"(?: \| )?)+), (never|(?:"[\w$]+"(?: \| )?)+), ((?:"[\w$]+"(?: \| )?)+)>\(`)
)

// writtenTypes returns the config type, the jobs, the workers, the
// derivers and the apps of the sentinel at path, as a build wrote them, or
// none.
func writtenTypes(path string) HandleTypes {
	data, err := os.ReadFile(path)
	if err != nil {
		return HandleTypes{}
	}
	var types HandleTypes
	if match := configTypeImport.FindStringSubmatch(string(data)); match != nil {
		types.Config = &ConfigType{Name: match[1], Module: match[2]}
	}
	names := func(list string) []string {
		var out []string
		for _, name := range strings.Split(list, " | ") {
			out = append(out, strings.Trim(name, `"`))
		}
		return out
	}
	if match := jobsTypeArg.FindStringSubmatch(string(data)); match != nil {
		types.Jobs = names(match[1])
	}
	if match := workersTypeArg.FindStringSubmatch(string(data)); match != nil {
		if match[1] != "never" {
			types.Jobs = names(match[1])
		}
		types.Workers = names(match[2])
	}
	if match := deriversTypeArg.FindStringSubmatch(string(data)); match != nil {
		if match[1] != "never" {
			types.Jobs = names(match[1])
		}
		if match[2] != "never" {
			types.Workers = names(match[2])
		}
		types.Derivers = names(match[3])
	}
	if match := appsTypeArg.FindStringSubmatch(string(data)); match != nil {
		for i, list := range []*[]string{&types.Jobs, &types.Workers, &types.Derivers} {
			if match[i+1] != "never" {
				*list = names(match[i+1])
			}
		}
		types.Apps = names(match[4])
	}
	return types
}

// EmitService writes the service's sentinel file and ensures the index
// re-export. It reports whether anything on disk changed. A kind the
// registry marks NoSentinel is an error: callers decide to skip those.
// configType and jobs type an API's handle (ConfigTypeOf, JobsOf); every
// other kind has neither.
func EmitService(servicePath string, cfg *schemaconfig.SchemaConfig, reg *registry.Registry, configType *ConfigType, jobs ...string) (bool, error) {
	return EmitHandle(servicePath, cfg, reg, HandleTypes{Config: configType, Jobs: jobs})
}

// EmitHandle writes the service's sentinel file as EmitService does, typed
// by types, which also name an API's workers (HandleTypesOf).
func EmitHandle(servicePath string, cfg *schemaconfig.SchemaConfig, reg *registry.Registry, types HandleTypes) (bool, error) {
	if reg != nil && !reg.KnowsKind(cfg.Kind) {
		return false, fmt.Errorf("unknown schema kind %q (registered kinds: %s)", cfg.Kind, strings.Join(reg.Kinds(), ", "))
	}
	if Skips(reg, cfg.Kind) {
		return false, fmt.Errorf("%s services do not get a sentinel", cfg.Kind)
	}
	path := filepath.Join(servicePath, filepath.FromSlash(GeneratedFile))
	var n naming.Naming
	if reg != nil {
		n = reg.Naming()
	}
	if cfg.Kind != ir.SchemaKindAPI {
		types = HandleTypes{}
	}
	sentinelChanged, err := writeIfChanged(path, HandleContent(cfg.Name, cfg.Kind, n, types))
	if err != nil {
		return false, err
	}
	indexChanged, err := ensureIndexExport(servicePath)
	if err != nil {
		return false, err
	}
	return sentinelChanged || indexChanged, nil
}

// EnsureSiblings emits sentinels for every service directory under
// servicesRoot, so a schema that imports its siblings' sentinels sees them
// on disk at program-construction time. Skipped silently: directories
// without a tsconfig.json (no TypeScript module surface to import), without
// a schema.config.*, and services of a NoSentinel kind. A directory with
// more than one config form is an error (schemaconfig.Locate). A sentinel
// newer than the service config is considered fresh; only the index
// re-export is re-checked for those.
//
// The sweep reads configs, not schemas, so it cannot find an API's @envVars
// class, its jobs, its workers, its derivers or its apps. It keeps the
// config type, the jobs, the workers, the derivers and the apps the
// service's own build wrote into the sentinel instead, so
// a sweep after a config edit does not strip the handle's types until that
// service builds again.
func EnsureSiblings(servicesRoot string, opts Options) error {
	entries, err := os.ReadDir(servicesRoot)
	if err != nil {
		return fmt.Errorf("scanning services root %s: %w", servicesRoot, err)
	}
	if opts.Registry == nil {
		opts.Registry = registry.New(naming.Naming{})
	}
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), "_") {
			continue
		}
		dir := filepath.Join(servicesRoot, entry.Name())
		if _, err := os.Stat(filepath.Join(dir, "tsconfig.json")); err != nil {
			continue
		}
		configPath, form, ok, err := schemaconfig.Locate(dir)
		if err != nil {
			return fmt.Errorf("service %s: %w", entry.Name(), err)
		}
		if !ok {
			continue
		}
		configInfo, err := os.Stat(configPath)
		if err != nil {
			return fmt.Errorf("service %s: %w", entry.Name(), err)
		}
		configTime := configInfo.ModTime()

		if info, err := os.Stat(filepath.Join(dir, filepath.FromSlash(GeneratedFile))); err == nil && info.ModTime().After(configTime) {
			if _, err := ensureIndexExport(dir); err != nil {
				return fmt.Errorf("service %s: %w", entry.Name(), err)
			}
			continue
		}

		var cfg *schemaconfig.SchemaConfig
		if form == schemaconfig.FormTS {
			if opts.ReadTSIdentity == nil {
				continue
			}
			cfg, err = opts.ReadTSIdentity(dir)
		} else {
			cfg, err = schemaconfig.ReadFile(dir, opts.Registry)
		}
		if err != nil {
			return fmt.Errorf("service %s: reading config: %w", entry.Name(), err)
		}
		if Skips(opts.Registry, cfg.Kind) {
			continue
		}
		changed, err := EmitHandle(dir, cfg, opts.Registry, writtenTypes(filepath.Join(dir, filepath.FromSlash(GeneratedFile))))
		if err != nil {
			return fmt.Errorf("service %s: %w", entry.Name(), err)
		}
		if changed && opts.Log != nil {
			_, _ = fmt.Fprintf(opts.Log, "  + sentinel written for %s\n", cfg.Name)
		}
	}
	return nil
}

// TablesFile is, relative to the service directory, the file that
// declares the tables a DB schema's version graphs generate (#1031), which
// the service's build writes beside its sentinel so another schema can
// name one in @source.
const TablesFile = "src/tables.generated.ts"

// tablesExportLine is the line EmitTables maintains in src/index.ts, and
// tablesExportHeader what heads an index it creates.
const (
	tablesExportLine       = `export * from "./tables.generated";`
	tablesExportLineQuoted = `export * from './tables.generated';`
	tablesExportHeader     = "// The tables.generated re-export is managed by superschematic; keep it in place."
)

// TablesMarker opens the file EmitTables writes: the line that says the
// build wrote it. EmitTables removes a file that opens with it alone, so
// a file of that name the project wrote itself stays.
const TablesMarker = "// Code generated by superschematic. DO NOT EDIT."

// EmitTables writes content, the declarations of the tables a schema's
// declarations generate (writer.GeneratedTables), to the service's
// TablesFile, and has src/index.ts re-export it. With no content it
// removes the file and the re-export it added, so a schema that loses its
// last version graph exports no stale table; a file there that does not
// open with TablesMarker is the project's own, and stays with its
// re-export. It reports whether anything on disk changed.
func EmitTables(servicePath string, content []byte) (bool, error) {
	path := filepath.Join(servicePath, filepath.FromSlash(TablesFile))
	index := filepath.Join(servicePath, "src", "index.ts")
	if len(content) == 0 {
		removed := false
		current, err := os.ReadFile(path)
		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			return false, err
		case !strings.HasPrefix(string(current), TablesMarker):
			return false, nil
		default:
			if err := os.Remove(path); err != nil {
				return false, err
			}
			removed = true
		}
		data, err := os.ReadFile(index)
		if errors.Is(err, os.ErrNotExist) {
			return removed, nil
		}
		if err != nil {
			return false, err
		}
		var kept []string
		for _, line := range strings.Split(string(data), "\n") {
			if trimmed := strings.TrimSpace(line); trimmed == tablesExportLine || trimmed == tablesExportLineQuoted {
				continue
			}
			kept = append(kept, line)
		}
		unlisted, err := writeIfChanged(index, strings.Join(kept, "\n"))
		return removed || unlisted, err
	}
	written, err := writeIfChanged(path, string(content))
	if err != nil {
		return false, err
	}
	listed, err := ensureIndexLine(servicePath, tablesExportLine, tablesExportLineQuoted, tablesExportHeader+"\n")
	if err != nil {
		return false, err
	}
	return written || listed, nil
}

// writeIfChanged writes content to path only when the current bytes differ,
// creating parent directories as needed.
func writeIfChanged(path, content string) (bool, error) {
	if current, err := os.ReadFile(path); err == nil && string(current) == content {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		return false, err
	}
	return true, nil
}

// ensureIndexExport makes sure src/index.ts re-exports the sentinel. A
// missing index is created holding just the re-export; an existing one gets
// the line appended unless an equivalent line (either quote style) is
// already present. Hand-written exports are never touched.
func ensureIndexExport(servicePath string) (bool, error) {
	return ensureIndexLine(servicePath, indexExportLine, indexExportLineQuoted, indexExportHeader+"\n")
}

// OwnIndex returns what the project wrote of an index file (IndexFile)
// whose content is content: its lines but the re-exports EmitHandle and
// EmitTables maintain and the comments they head a new index with. It is
// empty for an index they created, and the same before and after they write
// to one.
func OwnIndex(content []byte) []byte {
	var own []string
	for _, line := range strings.Split(string(content), "\n") {
		switch strings.TrimSpace(line) {
		case indexExportLine, indexExportLineQuoted, indexExportHeader, tablesExportLine, tablesExportLineQuoted, tablesExportHeader:
			continue
		}
		own = append(own, line)
	}
	return []byte(strings.TrimRight(strings.Join(own, "\n"), "\n"))
}

// Lists reports whether an index file whose content is index holds the
// re-export EmitHandle or EmitTables maintains there of file, GeneratedFile
// or TablesFile.
func Lists(index []byte, file string) bool {
	if file == TablesFile {
		return holdsLine(index, tablesExportLine, tablesExportLineQuoted)
	}
	return holdsLine(index, indexExportLine, indexExportLineQuoted)
}

// holdsLine reports whether content holds line, or its single-quoted form.
func holdsLine(content []byte, line, singleQuoted string) bool {
	return slices.ContainsFunc(strings.Split(string(content), "\n"), func(existing string) bool {
		trimmed := strings.TrimSpace(existing)
		return trimmed == line || trimmed == singleQuoted
	})
}

// ensureIndexLine makes sure src/index.ts holds line, or its single-quoted
// form: a missing index is created holding header and the line, and an
// existing one gets the line appended.
func ensureIndexLine(servicePath, line, singleQuoted, header string) (bool, error) {
	path := filepath.Join(servicePath, "src", "index.ts")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return writeIfChanged(path, header+line+"\n")
	}
	if err != nil {
		return false, err
	}
	if holdsLine(data, line, singleQuoted) {
		return false, nil
	}
	updated := string(data)
	if updated != "" && !strings.HasSuffix(updated, "\n") {
		updated += "\n"
	}
	updated += line + "\n"
	if err := os.WriteFile(path, []byte(updated), 0o644); err != nil {
		return false, err
	}
	return true, nil
}
