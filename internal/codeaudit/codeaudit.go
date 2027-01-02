// Package codeaudit reads a project's hand-written code beside its schemas
// and reports what the schemas' generated surfaces already do, or what a
// build of the code cannot hold: an import that leaves an implementation's
// package, SQL and callers written by hand where the generated repositories
// have them, requests a page writes where a generated SDK has the method,
// and declarations nothing uses.
//
// It reads syntax alone. Every rule but EscapedImport is a warning, since a
// project may have its reason, which an ignore comment records.
package codeaudit

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/behaviorconfig"
	"github.com/parable-work/superschematic/internal/generator/behaviorlayout"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/loader/tsreader"
	"github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// Rule names one rule, as an ignore comment and a finding name it.
type Rule string

// The rules.
const (
	// EscapedImport is a relative import that leaves the implementation's
	// package for a directory its server's image does not hold.
	EscapedImport Rule = "escaped-import"
	// RawSQL is a query a handler sends through its database client on a
	// table the schema models.
	RawSQL Rule = "raw-sql"
	// ManualCaller is a behavior caller a handler writes from its request
	// in place of behaviorCaller(ctx).
	ManualCaller Rule = "manual-behavior-caller"
	// RawFetch is a request written by hand to an API whose TypeScript
	// SDK is generated.
	RawFetch Rule = "raw-fetch"
	// UnusedWorkflow is a table's workflow that no route serves, no
	// implementation runs and no other declaration moves.
	UnusedWorkflow Rule = "unused-workflow"
	// UnusedImportPermission is outputs.sql.importPermission with no write
	// that names a row's own times.
	UnusedImportPermission Rule = "unused-import-permission"
	// EmptyIgnore is an ignore comment without a reason or a known rule.
	EmptyIgnore Rule = "ignore"
)

// Rules lists the rules an ignore comment may name, in the order the CLI
// documents them.
func Rules() []Rule {
	return []Rule{EscapedImport, RawSQL, ManualCaller, RawFetch, UnusedWorkflow, UnusedImportPermission}
}

// IgnoreComment is what a comment that ignores a finding starts with, on
// the finding's line or the one above it:
//
//	// superschematic-audit-ignore raw-sql: a vector scan no @query states
const IgnoreComment = "superschematic-audit-ignore"

// Finding is one thing the audit reports.
type Finding struct {
	Service string
	File    string
	Line    int
	Column  int
	Rule    Rule
	Error   bool
	Message string
}

// Service is one schema service the audit reads.
type Service struct {
	// Dir is the service's directory, which holds its schema files.
	Dir     string
	Schema  *ir.Schema
	Outputs *registry.Outputs
}

// Project is what the audit reads.
type Project struct {
	// RepoRoot is the schemas root's parent, which the naming file's
	// [implementation_paths] templates are relative to.
	RepoRoot string
	// OutputRoot is where the schemas build to, which an image holds.
	OutputRoot string
	Naming     naming.Naming
	Services   map[string]Service
	// ClientDirs are further directories whose code calls the project's
	// APIs, such as a single-page application no Site service declares.
	ClientDirs []string
}

// Run audits the project. Findings are sorted by file and position.
func Run(p Project) ([]Finding, error) {
	a := &audit{project: p, sources: map[string]*source{}}
	names := make([]string, 0, len(p.Services))
	for name := range p.Services {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		service := p.Services[name]
		switch service.Schema.Kind {
		case ir.SchemaKindAPI:
			if err := a.api(name, service); err != nil {
				return nil, err
			}
		case ir.SchemaKindSite:
			if err := a.clients(name, p.Naming.SiteImplementationDir(p.RepoRoot, name)); err != nil {
				return nil, err
			}
		}
	}
	for _, pattern := range p.Naming.TypeScriptPackageGlobs() {
		dirs, err := filepath.Glob(filepath.Join(p.RepoRoot, filepath.FromSlash(pattern)))
		if err != nil {
			return nil, err
		}
		for _, dir := range dirs {
			if err := a.clients("", dir); err != nil {
				return nil, err
			}
		}
	}
	for _, dir := range p.ClientDirs {
		if _, err := os.Stat(dir); err != nil {
			return nil, err
		}
		if err := a.clients("", dir); err != nil {
			return nil, err
		}
	}
	for _, name := range names {
		if service := p.Services[name]; service.Schema.Kind == ir.SchemaKindDB {
			if err := a.database(name, service); err != nil {
				return nil, err
			}
		}
	}
	sort.SliceStable(a.findings, func(i, j int) bool {
		x, y := a.findings[i], a.findings[j]
		if x.File != y.File {
			return x.File < y.File
		}
		if x.Line != y.Line {
			return x.Line < y.Line
		}
		return x.Column < y.Column
	})
	return slices.Compact(a.findings), nil
}

type audit struct {
	project  Project
	findings []Finding
	// sources are the files read, by path: a package two rules reach is
	// parsed once.
	sources map[string]*source
}

// source is one hand-written file.
type source struct {
	path  string
	lines []string
	// scan is nil for a file that is not TypeScript or JavaScript.
	scan *tsreader.ModuleScan
	// folded is the text a declaration's use is looked for in (fold).
	folded string
}

// report adds a finding unless an ignore comment names its rule.
func (a *audit) report(src *source, f Finding) {
	f.File = src.path
	for _, n := range []int{f.Line, f.Line - 1} {
		if n < 1 || n > len(src.lines) {
			continue
		}
		rule, reason, ok := ignored(src.lines[n-1])
		if ok && Rule(rule) == f.Rule && reason != "" {
			return
		}
	}
	a.findings = append(a.findings, f)
}

var ignorePattern = regexp.MustCompile(regexp.QuoteMeta(IgnoreComment) + `\s+([a-z-]+)\s*(?::\s*(.*?))?\s*(?:\*/.*)?$`)

// ignored reads an ignore comment's rule and reason.
func ignored(line string) (rule, reason string, ok bool) {
	m := ignorePattern.FindStringSubmatch(line)
	if m == nil {
		return "", "", false
	}
	return m[1], strings.TrimSpace(m[2]), true
}

// checkIgnores reports an ignore comment that ignores nothing because it
// names no rule or gives no reason.
func (a *audit) checkIgnores(service string, src *source) {
	for i, line := range src.lines {
		at := strings.Index(line, IgnoreComment)
		if at < 0 {
			continue
		}
		rule, reason, ok := ignored(line)
		if ok && slices.Contains(Rules(), Rule(rule)) && reason != "" {
			continue
		}
		a.findings = append(a.findings, Finding{
			Service: service, File: src.path, Line: i + 1, Column: at + 1, Rule: EmptyIgnore,
			Message: fmt.Sprintf("this comment ignores nothing: write `%s <rule>: <reason>`, where the rule is one of %s", IgnoreComment, ruleList()),
		})
	}
}

func ruleList() string {
	names := make([]string, 0, len(Rules()))
	for _, rule := range Rules() {
		names = append(names, string(rule))
	}
	return strings.Join(names, ", ")
}

// api audits an API's implementation and the packages of its apps.
func (a *audit) api(name string, service Service) error {
	if service.Outputs == nil || !service.Outputs.APIEnabled() || service.Outputs.API.Language != registry.APILanguageTypeScript {
		return nil
	}
	tables := a.tablesOf(service.Schema)
	for _, dir := range a.implementationDirs(name, service) {
		allowed := []string{a.project.OutputRoot}
		for _, provider := range service.Schema.Providers {
			if provider.Dir != "" {
				allowed = append(allowed, provider.Dir)
			}
		}
		sources, err := a.read(dir)
		if err != nil {
			return err
		}
		for _, src := range sources {
			a.checkIgnores(name, src)
			for _, imp := range Escapes(src.path, src.scan, dir, allowed) {
				a.report(src, Finding{
					Service: name, Line: imp.Line, Column: imp.Column, Rule: EscapedImport, Error: true,
					Message: fmt.Sprintf("%s lies outside the implementation's package %s, and the server's image holds that package, the generated packages and what its dependencies install; move the code into the package, or publish it as a package it depends on", imp.Specifier, a.rel(dir)),
				})
			}
			a.queries(name, src, tables)
			a.callers(name, src)
		}
	}
	return nil
}

// implementationDirs are the directories of the API's hand-written code in
// its language: its implementation, then its apps.
func (a *audit) implementationDirs(name string, service Service) []string {
	n, root := a.project.Naming, a.project.RepoRoot
	var impl string
	var app func(string, string, string) string
	switch service.Outputs.API.Language {
	case registry.APILanguageTypeScript:
		impl, app = n.TypeScriptImplementationDir(root, name), n.TypeScriptAppDir
	case registry.APILanguageGo:
		impl, app = n.GoImplementationDir(root, name), n.GoAppDir
	case registry.APILanguageRust:
		impl, app = n.RustImplementationDir(root, name), n.RustAppDir
	default:
		return nil
	}
	dirs := []string{impl}
	for _, declared := range service.Schema.Apps {
		dirs = append(dirs, app(root, name, declared.Name))
	}
	return dirs
}

func (a *audit) rel(path string) string {
	if rel, err := filepath.Rel(a.project.RepoRoot, path); err == nil {
		return filepath.ToSlash(rel)
	}
	return path
}

// Escapes lists the relative imports of the file at path that resolve
// outside dir and every directory of allowed. A type-only import is none,
// since no runtime resolves it.
func Escapes(path string, scan *tsreader.ModuleScan, dir string, allowed []string) []tsreader.ModuleImport {
	if scan == nil {
		return nil
	}
	var out []tsreader.ModuleImport
	for _, imp := range scan.Imports {
		if imp.TypeOnly || !strings.HasPrefix(imp.Specifier, ".") {
			continue
		}
		target := filepath.Join(filepath.Dir(path), filepath.FromSlash(imp.Specifier))
		if Within(target, dir) || slices.ContainsFunc(allowed, func(root string) bool { return Within(target, root) }) {
			continue
		}
		out = append(out, imp)
	}
	return out
}

// Within reports whether path is root or lies under it.
func Within(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// tablesOf names the tables of the API's database by their SQL name, each
// with its type.
func (a *audit) tablesOf(schema *ir.Schema) map[string]string {
	name, _, ok := schema.Database()
	if !ok {
		return nil
	}
	db, ok := a.project.Services[name]
	if !ok {
		return nil
	}
	tables := map[string]string{}
	for typeName, td := range db.Schema.Types {
		if td.Role == ir.RoleDBTable && td.Origin == "" {
			tables[sqlutil.TableName(td)] = typeName
		}
	}
	return tables
}

var (
	// clientQuery is a call on a database client: deps.db.query,
	// pool.query. The repositories' own orm.query is none, since it runs
	// in the ORM's tenant and transaction.
	clientQuery = regexp.MustCompile(`(?i)(?:^|\.)(?:db|pool|client|database)\??\.(?:query|execute|unsafe)$`)
	statement   = regexp.MustCompile(`(?i)\b(?:from|join|into|update)\s+(?:only\s+)?"?([a-z_][a-z0-9_]*)"?`)
)

func (a *audit) queries(service string, src *source, tables map[string]string) {
	for _, call := range src.scan.Calls {
		if !clientQuery.MatchString(call.Callee) || len(call.Args) == 0 || call.Args[0].Kind != tsreader.ArgumentText {
			continue
		}
		for _, m := range statement.FindAllStringSubmatch(call.Args[0].Text, -1) {
			typeName, ok := tables[strings.ToLower(m[1])]
			if !ok {
				continue
			}
			a.report(src, Finding{
				Service: service, Line: call.Line, Column: call.Column, Rule: RawSQL,
				Message: fmt.Sprintf("%s reads or writes %s (%s) past its repository, so the acting user, the tenant, the row rules and the decoding of its columns are the handler's to repeat; use deps.orm.%s, declare the statement as an @query in the DB service, or run it with deps.orm.query(sql, values, { decode })", call.Callee, m[1], typeName, lowerFirst(typeName)),
			})
			break
		}
	}
}

// callers finds a behavior caller written out of the request, which
// behaviorCaller(ctx) reads with the API's permission catalog and matcher.
// A caller a script or a system write names is none.
func (a *audit) callers(service string, src *source) {
	for _, call := range src.scan.Calls {
		if !strings.HasSuffix(call.Callee, ".withBehaviorCaller") || strings.Contains(call.Callee, "asSystem()") {
			continue
		}
		if len(call.Args) == 0 || call.Args[0].Kind != tsreader.ArgumentObject || !readsRequest.MatchString(call.Args[0].Text) {
			continue
		}
		a.report(src, Finding{
			Service: service, Line: call.Line, Column: call.Column, Rule: ManualCaller,
			Message: "this caller is written from the request by hand, so it leaves out what the router's permissionMatcher grants and who the principal acts for; use withBehaviorCaller(behaviorCaller(ctx)), from @superschematic/http-runtime",
		})
	}
}

var readsRequest = regexp.MustCompile(`\b(?:ctx|context|req|request|principal)\b`)

// apiPath is a path of an API on a page's own origin or on a base the code
// computes. An absolute URL written out names another party's API.
var apiPath = regexp.MustCompile(`^(?:\$\{\})?/api/([^?#]*)`)

// clients audits code that calls the project's APIs from outside a server.
func (a *audit) clients(service, dir string) error {
	var sdks []string
	for name, s := range a.project.Services {
		if s.Schema.Kind == ir.SchemaKindAPI && s.Outputs != nil && s.Outputs.SDKEnabled(registry.LangTypeScript) {
			sdks = append(sdks, name)
		}
	}
	if len(sdks) == 0 {
		return nil
	}
	sort.Strings(sdks)
	packages := make([]string, 0, len(sdks))
	for _, name := range sdks {
		packages = append(packages, a.project.Naming.NpmSDKPackage(name))
	}
	sources, err := a.read(dir)
	if err != nil {
		return err
	}
	for _, src := range sources {
		a.checkIgnores(service, src)
		for _, call := range src.scan.Calls {
			if !isFetch(call.Callee) || len(call.Args) == 0 || call.Args[0].Kind != tsreader.ArgumentText {
				continue
			}
			m := apiPath.FindStringSubmatch(call.Args[0].Text)
			// A session's routes under /api/auth are the runtime's, which
			// a page may call before it has a client.
			if m == nil || m[1] == "auth" || strings.HasPrefix(m[1], "auth/") {
				continue
			}
			a.report(src, Finding{
				Service: service, Line: call.Line, Column: call.Column, Rule: RawFetch,
				Message: fmt.Sprintf("this request to /api/%s is written by hand, so its input, its answer and its errors are unchecked; call the operation on the generated client (%s)", m[1], strings.Join(packages, ", ")),
			})
		}
	}
	return nil
}

func isFetch(callee string) bool {
	return callee == "fetch" || callee == "window.fetch" || callee == "globalThis.fetch"
}

// database finds what a DB service declares and nothing uses.
func (a *audit) database(name string, service Service) error {
	var apis []Service
	var code []*source
	var text strings.Builder
	for _, apiName := range sortedKeys(a.project.Services) {
		api := a.project.Services[apiName]
		if db, _, ok := api.Schema.Database(); !ok || db != name {
			continue
		}
		apis = append(apis, api)
		if api.Outputs == nil || !api.Outputs.APIEnabled() {
			continue
		}
		for _, dir := range a.implementationDirs(apiName, api) {
			sources, err := a.read(dir)
			if err != nil {
				return err
			}
			for _, src := range sources {
				code = append(code, src)
				text.WriteString(src.folded)
				text.WriteByte('\n')
			}
		}
	}
	if len(apis) == 0 || len(code) == 0 {
		// With no implementation to read, nothing says what is unused.
		return nil
	}
	folded := text.String()
	for _, typeName := range sortedKeys(service.Schema.Types) {
		td := service.Schema.Types[typeName]
		for _, use := range td.TableBehaviors() {
			if use.Name != "Workflow" || servesBehaviors(apis, typeName) || declaredDriver(service.Schema, td, use) {
				continue
			}
			member := strings.ToLower(behaviorlayout.UseMember(use))
			if strings.Contains(folded, "."+member+".") && strings.Contains(folded, strings.ToLower(typeName)) {
				continue
			}
			src, line, err := a.declaration(service.Dir, regexp.MustCompile(`\bclass\s+`+regexp.QuoteMeta(typeName)+`\b`))
			if err != nil {
				return err
			}
			if src == nil {
				continue
			}
			a.report(src, Finding{
				Service: name, Line: line, Column: 1, Rule: UnusedWorkflow,
				Message: fmt.Sprintf("%s declares the workflow %s, and no API of its database serves it with @behaviorOperations(%s) or runs its operations in an implementation, so no row leaves its initial state; serve the operations, run one, or declare the field a plain enum", typeName, behaviorlayout.UseMember(use), typeName),
			})
		}
	}
	return a.importPermission(name, service, code)
}

// servesBehaviors reports whether one of the APIs serves the operations of
// the table's behaviors.
func servesBehaviors(apis []Service, typeName string) bool {
	for _, api := range apis {
		for _, set := range api.Schema.OperationSets {
			if set.IsBehaviorOperations() && set.BehaviorOperations.Type == typeName {
				return true
			}
		}
	}
	return false
}

// declaredDriver reports whether the schema itself moves the workflow: the
// agents runtime runs the table's rows, or another use names one of its
// states, as a Timers deadline or a Reactions rule names the state it
// moves the row, or a row it links to, into.
func declaredDriver(schema *ir.Schema, td *ir.TypeDef, workflow ir.BehaviorRef) bool {
	if td.Agents != nil {
		return true
	}
	config, ok := behaviorconfig.Read[behaviorconfig.Workflow](workflow)
	if !ok || len(config.States) == 0 {
		return true
	}
	for _, other := range schema.Types {
		for _, use := range other.TableBehaviors() {
			if use.Name == "Workflow" {
				continue
			}
			for _, state := range config.States {
				if quoted, err := json.Marshal(state); err == nil && bytes.Contains(use.Config, quoted) {
					return true
				}
			}
		}
	}
	return false
}

// importPermission reports a declared import permission no write needs. A
// version graph's writes name times in each language's own form, so a
// database that holds one is left alone.
func (a *audit) importPermission(name string, service Service, code []*source) error {
	permission := ""
	if service.Outputs != nil {
		permission = service.Outputs.ImportPermission()
	}
	if permission == "" {
		return nil
	}
	for _, td := range service.Schema.Types {
		if td.VersionGraph != nil {
			return nil
		}
	}
	for _, dir := range a.project.ClientDirs {
		sources, err := a.read(dir)
		if err != nil {
			return err
		}
		code = append(code, sources...)
	}
	for _, src := range code {
		if src.scan == nil {
			continue
		}
		for _, call := range src.scan.Calls {
			for _, arg := range call.Args {
				if slices.Contains(arg.Keys, "import") {
					return nil
				}
			}
		}
	}
	src, line, err := a.declaration(service.Dir, regexp.MustCompile(`\bimportPermission\b`))
	if err != nil || src == nil {
		return err
	}
	a.report(src, Finding{
		Service: name, Line: line, Column: 1, Rule: UnusedImportPermission,
		Message: fmt.Sprintf("outputs.sql.importPermission names %q, and no code the audit reads creates a row with { import: { createdAt, updatedAt } }; import the rows' times, name the import script's directory with --client, or remove the permission", permission),
	})
	return nil
}

// declaration finds the first line of a service's own files that matches.
func (a *audit) declaration(dir string, pattern *regexp.Regexp) (*source, int, error) {
	var found *source
	var line int
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if skipDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.Contains(d.Name(), ".generated.") || !slices.Contains([]string{".ts", ".json", ".yaml", ".yml"}, filepath.Ext(path)) {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		lines := strings.Split(string(data), "\n")
		for i, text := range lines {
			if pattern.MatchString(text) {
				found, line = &source{path: path, lines: lines}, i+1
				return filepath.SkipAll
			}
		}
		return nil
	})
	return found, line, err
}

// read reads the hand-written sources under dir, or none when it is
// missing: an implementation the build has yet to scaffold. A test is no
// part of what runs, so the audit leaves it out.
func (a *audit) read(dir string) ([]*source, error) {
	paths, err := Sources(dir)
	if err != nil {
		return nil, err
	}
	out := make([]*source, 0, len(paths))
	for _, path := range paths {
		if src := a.sources[path]; src != nil {
			out = append(out, src)
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		text := string(data)
		src := &source{path: path, lines: strings.Split(text, "\n"), folded: fold(text)}
		if isScript(path) {
			if src.scan, err = tsreader.ScanModule(path, text); err != nil {
				return nil, err
			}
		}
		a.sources[path] = src
		out = append(out, src)
	}
	return out, nil
}

// fold is a source without whitespace, underscores, call parentheses and
// case, so orm.ticket.status.transition, db.Ticket.Status().Transition and
// orm.ticket.status().transition read alike.
func fold(text string) string {
	text = strings.Join(strings.Fields(text), "")
	return strings.ToLower(strings.NewReplacer("()", "", "_", "", "?.", ".").Replace(text))
}

var scriptExtensions = []string{".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs"}

func isScript(path string) bool { return slices.Contains(scriptExtensions, filepath.Ext(path)) }

// Sources lists the hand-written source files under dir, sorted: none when
// dir is missing. It leaves out tests, declarations, generated files and
// what a build or an install writes.
func Sources(dir string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if path != dir && skipDir(name) {
				return filepath.SkipDir
			}
			return nil
		}
		ext := filepath.Ext(name)
		switch {
		case ext != ".go" && ext != ".rs" && !isScript(name):
		case strings.HasSuffix(name, ".d.ts"), strings.Contains(name, ".generated."),
			strings.Contains(name, ".test."), strings.Contains(name, ".spec."), strings.HasSuffix(name, "_test.go"):
		default:
			out = append(out, path)
		}
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	sort.Strings(out)
	return out, err
}

func skipDir(name string) bool {
	switch name {
	case "node_modules", "dist", "build", "target", "test", "tests", "__tests__", "testdata":
		return true
	}
	return strings.HasPrefix(name, ".")
}

func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToLower(s[:1]) + s[1:]
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
