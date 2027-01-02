package cli

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/parable-work/superschematic/internal/buildplan"
	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/imports"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/loader/tsreader"
	"github.com/parable-work/superschematic/internal/loader/verify"
	"github.com/parable-work/superschematic/internal/queryverify"
	"github.com/parable-work/superschematic/internal/sentinel"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// checkFlags holds one check command's flag values.
type checkFlags struct {
	json       bool
	watch      bool
	strict     bool
	interval   time.Duration
	namingPath string
}

// newCheckCmd is the fast half of the build loop (D72): it loads and
// verifies schema services as a build does and runs no generator, so an
// edit's verdict lands in tens of milliseconds.
func newCheckCmd(a *app) *cobra.Command {
	flags := &checkFlags{}
	cmd := &cobra.Command{
		Use:   "check [<service-dir>|<services-root>]",
		Short: "Load and verify schema services without generating code",
		Long: `Check loads schema services through the loader every build command uses
and reports what it finds, without running a generator: the TypeScript
compiler's diagnostics, the data forms' schema checks, the config rules,
the registry's decorator and kind checks, the verification pass
(including MCP tool and handler collisions, worker queues and deriver
tables against the API's database), the cross-service output-language
checks, the keys of Encrypted<T> fields (a DB's outputs.sql.encryption.key
and the @envVars secret each API on it holds) and behaviors a generator
does not render, with the file, line, column and severity of each. It writes
nothing under the output root. Like a build, it writes each service's
sentinel (src/service.generated.ts), the handle other services' configs
import, and the declarations of the tables a DB schema's version graphs
generate (src/tables.generated.ts).

Given a service directory, it checks that service and every service it
depends on; given a services root, or a schemas root holding services/,
every service under it. Without an argument it checks the working
directory when it is a service, else ./schemas/services when there is one,
else the working directory as a services root.

A service whose load fails only because a service it reads failed is
reported as blocked by that service, not with its errors again.

Check resolves the [imports.<alias>] the services read as a build does, and
writes their handles and declarations under .superschematic/imports/ as it
does. One that does not resolve is an error on the naming file, and blocks
the services that read it, as imports.<alias>; the others are checked. A
service of an import whose client a build refuses to generate, such as one
with the name of a service here, is an error on the config that names it.

--json writes one JSON document: its version, ok, the services checked,
each service's status (ok, error or blocked) and every diagnostic with its
service, file, line, column, severity and message. json-schema
--check-report prints its JSON Schema. A version gains fields and loses
none. The command exits 1 when any diagnostic is an error, and also, with a
message and no document, when it cannot check at all.

--strict exits 1 on a warning too, but for one the project has accepted:
accepted-warnings.json at the schemas root names each by its service and a
part of its message, with the reason it stays.

  {"accepted": [{"service": "shop-api", "message": "publishes 31 MCP tools",
    "reason": "the back office agent needs them all"}]}

An accepted warning is still printed, with its reason, and an entry that
names no warning is a warning itself. Generated CI runs check --strict.

--watch checks once, then polls the schema tree and the files its path
imports read and, on each edit, re-checks the services the edited files
belong to and every service that depends on them, and prints each result as
it lands; with --json, one document per line. It runs until interrupted and
never exits on errors.

Check covers schema verification, query and projection locks,
cross-service output-language switches, encryption keys, a Stack
service's environments, each resolved as a build resolves it (a runtime
provider for each feature its APIs use among the checks), and existing
scaffold manifests (site and API package.json, Cargo.toml and go.mod, as
warnings) without writing under dist/. Checks that inspect stack-level
implementation files, and those that read a generator's built output
(such as an MCP endpoint's confirmation key), still surface in build.

Examples:
  superschematic check
  superschematic check ./schemas/services/shop-api --json
  superschematic check --strict
  superschematic check --watch ./schemas/services`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			path := ""
			if len(args) == 1 {
				path = args[0]
			}
			return runCheck(cmd, a, flags, path)
		},
	}
	cmd.Flags().BoolVar(&flags.json, "json", false, "write the result as one JSON document (with --watch, one per line)")
	cmd.Flags().BoolVar(&flags.watch, "watch", false, "check, then re-check the services each edit affects until interrupted")
	cmd.Flags().BoolVar(&flags.strict, "strict", false, "exit 1 on a warning "+acceptedWarningsFile+" does not accept, as on an error")
	cmd.Flags().DurationVar(&flags.interval, "interval", 200*time.Millisecond, "with --watch, how often to look for edits")
	addNamingFlag(cmd, &flags.namingPath, "(default <services-root>/../superschematic.toml)")
	return cmd
}

func runCheck(cmd *cobra.Command, a *app, flags *checkFlags, path string) error {
	if flags.watch && flags.interval <= 0 {
		return fmt.Errorf("--interval %s: look for edits at some interval", flags.interval)
	}
	c, err := newChecker(a, flags.namingPath, path)
	if err != nil {
		return err
	}
	c.ctx = cmd.Context()
	c.strict = flags.strict
	if flags.watch {
		return c.watch(cmd, flags)
	}
	report := c.runSettled(nil)
	if err := writeCheckReport(cmd.OutOrStdout(), report, flags.json, false); err != nil {
		return err
	}
	if !report.OK {
		found := countNoun(report.Errors, "error")
		if report.Errors == 0 {
			found = countNoun(report.Warnings-report.Accepted, "warning")
			if report.Accepted > 0 {
				found += " " + acceptedWarningsFile + " does not accept"
			}
			found += ", which --strict refuses"
		}
		return &ExitError{Code: 1, Err: fmt.Errorf("check found %s", found)}
	}
	return nil
}

// resolveCheckTarget returns the services root path names and, when path
// is a service directory, that service's directory. An empty path is the
// working directory, or ./schemas/services when the working directory is
// neither a service nor a schemas root and that directory exists.
func resolveCheckTarget(path string) (servicesRoot, service string, err error) {
	if path == "" {
		path = "."
		if !isServiceDir(path) && !isDir("services") && isDir(filepath.Join("schemas", "services")) {
			path = filepath.Join("schemas", "services")
		}
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", "", fmt.Errorf("resolving %s: %w", path, err)
	}
	switch {
	case !isDir(abs):
		return "", "", fmt.Errorf("directory not found: %s", path)
	case isServiceDir(abs):
		return filepath.Dir(abs), abs, nil
	case isDir(filepath.Join(abs, "services")):
		return filepath.Join(abs, "services"), "", nil
	}
	return abs, "", nil
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// isServiceDir reports whether dir holds a schema.config in any form. A
// directory Locate refuses (two forms) is one, so its load reports why.
func isServiceDir(dir string) bool {
	_, _, ok, err := schemaconfig.Locate(dir)
	return ok || err != nil
}

// checkDiagnostic is one finding of a check. File is absolute until a
// report writes it, relative to the working directory when it is under it.
type checkDiagnostic struct {
	Service  string `json:"service,omitempty"`
	File     string `json:"file,omitempty"`
	Line     int    `json:"line,omitempty"`
	Column   int    `json:"column,omitempty"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
	// Accepted is the reason accepted-warnings.json gives for a warning
	// the project keeps, else empty.
	Accepted string `json:"accepted,omitempty"`
}

func (d checkDiagnostic) key() string {
	return d.File + "\x00" + strconv.Itoa(d.Line) + "\x00" + strconv.Itoa(d.Column) + "\x00" + d.Severity + "\x00" + d.Message
}

// String formats the diagnostic as compilers do, file:line:col: severity:
// message, with the service in place of a file the finding has none of.
func (d checkDiagnostic) String() string {
	var where string
	switch {
	case d.File != "" && d.Line > 0:
		where = fmt.Sprintf("%s:%d:%d", d.File, d.Line, d.Column)
	case d.File != "":
		where = d.File
	case d.Service != "":
		where = d.Service
	}
	severity := d.Severity
	if d.Accepted != "" {
		severity += " (accepted: " + d.Accepted + ")"
	}
	if where == "" {
		return severity + ": " + d.Message
	}
	return where + ": " + severity + ": " + d.Message
}

// dependencyFailedError is what a check's dependency loader returns for a
// service whose own check failed: the load that asked for it is blocked,
// and the dependency's diagnostics say why.
type dependencyFailedError struct {
	name string
}

func (e *dependencyFailedError) Error() string {
	return fmt.Sprintf("schema service %s has errors", e.name)
}

// locatedMessage matches an error message that starts with a schema file's
// path, as the data-form readers and wrapped compiler errors write it:
// "src/x.schema.json: ..." or "/abs/src/x.schema.ts:4:16: ...".
var locatedMessage = regexp.MustCompile(`(?s)^(.+?\.(?:ts|json|yaml|yml))(?::(\d+):(\d+))?: (.*)$`)

// diagnosticsOf splits a load's error into its findings. The located errors
// the loader forms (tsreader.SchemaError and verify.Diagnostic) keep their
// location, a dependency's failure is recorded in blockedBy instead, and
// any other error is one finding, located when its message starts with a
// schema file's path. A relative path is relative to serviceDir, the
// directory of the service whose load failed.
func diagnosticsOf(err error, serviceDir string, blockedBy map[string]bool) []checkDiagnostic {
	var out []checkDiagnostic
	add := func(file string, line, col int, msg string) {
		if file != "" && !filepath.IsAbs(file) {
			file = filepath.Join(serviceDir, filepath.FromSlash(file))
		}
		out = append(out, checkDiagnostic{File: file, Line: line, Column: col, Severity: string(verify.SeverityError), Message: msg})
	}
	var walk func(error)
	walk = func(err error) {
		switch e := err.(type) {
		case nil:
			return
		case *dependencyFailedError:
			blockedBy[e.name] = true
			return
		case *tsreader.SchemaError:
			add(e.File, e.Line, e.Col, e.Msg)
			return
		case tsreader.SchemaErrorList:
			for _, item := range e {
				walk(item)
			}
			return
		case *verify.Diagnostic:
			add(e.File, e.Line, e.Col, e.Msg)
			return
		case interface{ Unwrap() []error }:
			for _, item := range e.Unwrap() {
				walk(item)
			}
			return
		}
		// A wrapping error adds context to a finding that has its own
		// location, which is what an editor needs; one that wraps none
		// keeps its whole message.
		if inner := errors.Unwrap(err); inner != nil && carriesLocation(inner) {
			walk(inner)
			return
		}
		msg := err.Error()
		if m := locatedMessage.FindStringSubmatch(msg); m != nil {
			line, _ := strconv.Atoi(m[2])
			col, _ := strconv.Atoi(m[3])
			add(m[1], line, col, m[4])
			return
		}
		add("", 0, 0, msg)
	}
	walk(err)
	return out
}

// carriesLocation reports whether err holds a finding diagnosticsOf
// reads a location or a blocking dependency from.
func carriesLocation(err error) bool {
	var schemaErr *tsreader.SchemaError
	var schemaErrs tsreader.SchemaErrorList
	var diagnostic *verify.Diagnostic
	var dependency *dependencyFailedError
	return errors.As(err, &schemaErr) || errors.As(err, &schemaErrs) || errors.As(err, &diagnostic) || errors.As(err, &dependency)
}

// serviceCheck is what the last check of one service found.
type serviceCheck struct {
	// failed is set when the service's load failed.
	failed      bool
	blockedBy   map[string]bool
	diagnostics []checkDiagnostic
	seen        map[string]bool
}

func newServiceCheck() *serviceCheck {
	return &serviceCheck{blockedBy: map[string]bool{}, seen: map[string]bool{}}
}

func (s *serviceCheck) add(d checkDiagnostic) {
	if s.seen[d.key()] {
		return
	}
	s.seen[d.key()] = true
	s.diagnostics = append(s.diagnostics, d)
}

func (s *serviceCheck) errors() int {
	n := 0
	for _, d := range s.diagnostics {
		if d.Severity == string(verify.SeverityError) {
			n++
		}
	}
	return n
}

// checker checks the services of one services root and keeps what each
// check found, so a watch re-checks only the services an edit can change.
type checker struct {
	app *app
	// ctx, when set, ends what a run reads over the network for an import.
	ctx          context.Context
	namingPath   string
	servicesRoot string
	schemasRoot  string
	// target is the directory of the one service the command names, else
	// empty: the whole services root.
	target string
	// strict fails a report with a warning the project has not accepted.
	strict bool
	// ofStack is set for the check of a stack's build, which takes the
	// services the stack reaches and not every one the check does: what the
	// imported clients of two services have against each other is left to it.
	ofStack bool

	names naming.Naming
	reg   *registry.Registry
	// imports are the imports the services read, nil for none, and unread
	// the ones each service whose config does not read for want of them
	// needs, by its directory.
	imports  *checkImports
	unread   map[string][]string
	services []buildplan.Service
	// schemas holds each service whose last load succeeded, and references
	// the services the last load of each that succeeded named
	// (referencesOf).
	schemas    map[string]*ir.Schema
	references map[string][]string
	results    map[string]*serviceCheck
	// general holds the findings no service owns: the naming file's,
	// discovery's.
	general []checkDiagnostic
	// rewrote lists the services whose sentinel the last run rewrote.
	rewrote []string
}

func newChecker(a *app, namingPath, path string) (*checker, error) {
	servicesRoot, target, err := resolveCheckTarget(path)
	if err != nil {
		return nil, err
	}
	return &checker{
		app:          a,
		namingPath:   namingPath,
		servicesRoot: servicesRoot,
		schemasRoot:  filepath.Dir(servicesRoot),
		target:       target,
		schemas:      map[string]*ir.Schema{},
		references:   map[string][]string{},
		results:      map[string]*serviceCheck{},
	}, nil
}

// checkReportVersion is the version of the document --json writes. A
// version gains fields; taking one away, or changing what one means, raises
// it. check-report.schema.json describes it.
const checkReportVersion = 1

//go:embed check-report.schema.json
var checkReportSchema []byte

// checkReport is one check's result, as --json writes it.
type checkReport struct {
	Version      int    `json:"version"`
	OK           bool   `json:"ok"`
	ServicesRoot string `json:"servicesRoot"`
	// Changed lists the files whose edit started a watch's re-check.
	Changed []string `json:"changed,omitempty"`
	// Checked names the services this run loaded; a watch keeps the other
	// services' last results.
	Checked  []string `json:"checked"`
	Errors   int      `json:"errors"`
	Warnings int      `json:"warnings"`
	// Accepted counts the warnings accepted-warnings.json accepts, which
	// Warnings counts too.
	Accepted    int                  `json:"accepted,omitempty"`
	DurationMS  int64                `json:"durationMs"`
	Services    []checkServiceReport `json:"services"`
	Diagnostics []checkDiagnostic    `json:"diagnostics"`
}

// checkServiceReport is one service's status in a report.
type checkServiceReport struct {
	Name      string   `json:"name"`
	Kind      string   `json:"kind"`
	Dir       string   `json:"dir"`
	Status    string   `json:"status"`
	BlockedBy []string `json:"blockedBy,omitempty"`
}

// run checks the services in scope that changed names and every service
// that depends on one of them, or every service in scope when changed is
// nil, and reports all of scope: the services it did not check keep their
// last result. A run of every service reads the naming file, resolves what
// changed of the imports and discovers the services again; a run of some
// reuses what the last one discovered, since a watch asks for some only when
// no config, naming file or import changed.
func (c *checker) run(changed []string) checkReport {
	start := time.Now()
	c.general = nil
	c.rewrote = nil
	report := checkReport{Version: checkReportVersion, ServicesRoot: diagnosticPath(c.servicesRoot), Checked: []string{}, Services: []checkServiceReport{}, Diagnostics: []checkDiagnostic{}}
	finish := func(scope []buildplan.Service) checkReport {
		report.DurationMS = time.Since(start).Milliseconds()
		c.fill(&report, scope)
		return report
	}

	if changed == nil || c.services == nil || c.readsNewImport(changed) {
		changed = nil
		if err := c.discover(); err != nil {
			c.general = append(c.imports.findings(c.namingFile()), diagnosticsOf(err, c.schemasRoot, map[string]bool{})...)
			c.services = nil
			c.schemas = map[string]*ir.Schema{}
			c.results = map[string]*serviceCheck{}
			return finish(nil)
		}
	}
	scope := c.services
	if c.target != "" {
		root := ""
		for _, service := range c.services {
			if filepath.Clean(service.Dir) == c.target {
				root = service.Name
			}
		}
		closure, err := buildplan.Closure(c.services, root)
		if err != nil {
			c.general = append(c.imports.findings(c.namingFile()), diagnosticsOf(err, c.target, map[string]bool{})...)
			return finish(nil)
		}
		scope = closure
	}
	c.general = c.imports.findings(c.namingFile(), scope...)
	toCheck := scope
	if changed != nil {
		inScope := make(map[string]bool, len(scope))
		for _, service := range scope {
			inScope[service.Name] = true
		}
		toCheck = nil
		for _, service := range buildplan.Dependents(c.services, changed, c.referencesOf) {
			if inScope[service.Name] {
				toCheck = append(toCheck, service)
			}
		}
	}

	discovered := make(map[string]bool, len(c.services))
	for _, service := range c.services {
		discovered[service.Name] = true
	}
	for name := range c.results {
		if !discovered[name] {
			delete(c.results, name)
			delete(c.schemas, name)
			delete(c.references, name)
		}
	}
	for _, service := range toCheck {
		delete(c.schemas, service.Name)
		c.results[service.Name] = newServiceCheck()
	}

	var programs *tsreader.ProgramCache
	if dirs, err := tsServiceDirectories(toCheck); err != nil {
		c.general = append(c.general, diagnosticsOf(err, c.servicesRoot, map[string]bool{})...)
	} else if len(dirs) > 0 {
		programs = tsreader.NewProgramCache(dirs)
		defer programs.Close()
	}
	configs := make(map[string]*schemaconfig.SchemaConfig, len(c.services))
	for _, service := range c.services {
		configs[service.Name] = service.Config
	}
	// The catalog is build-all's: a reference to another service resolves
	// against every discovered one and every one of an import.
	loadOpts := serviceLoadOptions(c.services, c.names, c.reg, c.imports.catalog())
	load := &checkLoad{checker: c, loadOpts: loadOpts, configs: configs, programs: programs, loading: map[string]bool{}, done: map[string]bool{}}
	if !c.ofStack {
		load.built = scope
	}
	for _, service := range toCheck {
		load.check(service)
	}
	report.Checked = append(report.Checked, load.checked...)
	return finish(scope)
}

// discover reads the naming file, the imports the services read and the
// registry, writes every sentinel a config may import (D34), and discovers
// the services, as build-all does before it loads any.
func (c *checker) discover() error {
	named := map[string]fileStamp{}
	stampNaming(named, c.schemasRoot, c.namingPath)
	names, err := resolveNaming(c.namingPath, c.schemasRoot)
	if err != nil {
		return err
	}
	c.resolveImports(names, named)
	if services := c.imports.catalog(); services != nil {
		if err := imports.ApplyTaskSections(&names, services.resolved); err != nil {
			return err
		}
		naming.SetActive(names)
	}
	reg, err := c.app.resolveRegistry(names)
	if err != nil {
		return err
	}
	c.names, c.reg, c.unread = names, reg, map[string][]string{}
	if err := buildplan.EnsureSentinels(c.servicesRoot, reg, nil); err != nil {
		return err
	}
	services, err := buildplan.DiscoverReading(c.servicesRoot, filepath.Join(c.schemasRoot, "dist"), reg, c.readConfig)
	if err != nil {
		return err
	}
	if len(services) == 0 {
		return fmt.Errorf("no schema services found under %s", c.servicesRoot)
	}
	c.services = services
	return nil
}

// referencesOf lists the services the last clean load of service found
// named by its decorator arguments (D41), such as the servers of a stack:
// edges no config states, which a watch follows as it follows the
// config's. A service that no longer loads keeps them: what put it wrong may
// be one of the services it names.
func (c *checker) referencesOf(service buildplan.Service) []string {
	return c.references[service.Name]
}

// ownerOf returns the service whose directory holds file, or "".
func (c *checker) ownerOf(file string) string {
	for _, service := range c.services {
		if strings.HasPrefix(file, service.Dir+string(filepath.Separator)) {
			return service.Name
		}
	}
	return ""
}

// fill writes the status of every service in scope and every finding into
// report, in build order.
func (c *checker) fill(report *checkReport, scope []buildplan.Service) {
	add := func(d checkDiagnostic) {
		d.File = diagnosticPath(d.File)
		if d.Severity == string(verify.SeverityError) {
			report.Errors++
		} else {
			report.Warnings++
		}
		report.Diagnostics = append(report.Diagnostics, d)
	}
	for _, d := range c.general {
		add(d)
	}
	for _, service := range scope {
		entry := checkServiceReport{Name: service.Name, Kind: string(service.Config.Kind), Dir: diagnosticPath(service.Dir), Status: "ok"}
		result := c.results[service.Name]
		if result == nil {
			result = newServiceCheck()
		}
		switch {
		case result.errors() > 0:
			entry.Status = "error"
		case result.failed:
			entry.Status = "blocked"
			for _, dep := range slices.Sorted(maps.Keys(result.blockedBy)) {
				if dep != service.Name {
					entry.BlockedBy = append(entry.BlockedBy, dep)
				}
			}
		}
		report.Services = append(report.Services, entry)
		for _, d := range result.diagnostics {
			add(d)
		}
	}
	c.acceptWarnings(report)
	report.OK = report.Errors == 0 && (!c.strict || report.Warnings == report.Accepted)
}

// checkLoad is one run's loads: each service in it loads once, its
// dependencies first, through the run's shared TypeScript program.
type checkLoad struct {
	checker  *checker
	loadOpts []loader.Option
	configs  map[string]*schemaconfig.SchemaConfig
	programs *tsreader.ProgramCache
	loading  map[string]bool
	done     map[string]bool
	checked  []string

	// built are the services one build takes, which generates the clients of
	// the imported services they name side by side, and refused the ones it
	// refuses for it, nil before a check asks.
	built   []buildplan.Service
	refused map[string]*importRefusal
}

// check loads service and records what the load found under the service
// each finding's file belongs to: a finding in a dependency's file is the
// dependency's, and the load that met it is blocked by that dependency.
func (l *checkLoad) check(service buildplan.Service) {
	c := l.checker
	if l.done[service.Name] || l.loading[service.Name] {
		return
	}
	l.loading[service.Name] = true
	defer func() {
		l.loading[service.Name] = false
		l.done[service.Name] = true
	}()
	l.checked = append(l.checked, service.Name)
	result := c.results[service.Name]
	if result == nil {
		result = newServiceCheck()
		c.results[service.Name] = result
	}

	// What a service reads of an import that did not resolve is not there
	// to check it with.
	block := func(blockers []string) {
		result.failed = true
		for _, blocker := range blockers {
			result.blockedBy[blocker] = true
		}
	}
	if blockers := c.blockingImports(service); len(blockers) > 0 {
		block(blockers)
		return
	}

	var warnings []checkDiagnostic
	opts := append(slices.Clone(l.loadOpts),
		loader.WithDependencyLoader(l.dependency),
		loader.WithWarnings(func(d *verify.Diagnostic) {
			file := d.File
			if file != "" && !filepath.IsAbs(file) {
				file = filepath.Join(service.Dir, filepath.FromSlash(file))
			}
			warnings = append(warnings, checkDiagnostic{File: file, Line: d.Line, Column: d.Col, Severity: string(verify.SeverityWarning), Message: d.Msg})
		}),
	)
	if l.programs != nil {
		opts = append(opts, loader.WithTSProgramCache(l.programs))
	}
	schema, cfg, err := loader.LoadServiceWithConfig(service.Dir, opts...)

	findings := warnings
	if err != nil {
		result.failed = true
		findings = append(findings, diagnosticsOf(err, service.Dir, result.blockedBy)...)
	} else {
		c.schemas[service.Name] = schema
		c.references[service.Name] = nil
		for _, ref := range schema.References {
			c.references[service.Name] = append(c.references[service.Name], ref.Name)
		}
		// A DB service's queries are the ones its queries.lock verified
		// (D86).
		if err := queryverify.CheckLock(service.Dir, schema); err != nil {
			findings = append(findings, checkDiagnostic{File: filepath.Join(service.Dir, queryverify.LockFile), Severity: string(verify.SeverityError), Message: err.Error()})
		}
		// A projection's built migration is never rewritten (D102): the
		// pairs a build would write are held to projections.lock, as the
		// build holds them before it writes.
		if err := c.checkProjectionStamps(service.Dir, schema, cfg); err != nil {
			findings = append(findings, checkDiagnostic{File: filepath.Join(service.Dir, generator.ProjectionsLockFile), Severity: string(verify.SeverityError), Message: err.Error()})
		}
		// Existing scaffold manifests (sites, API implementations and Rust
		// apps) whose dependencies or go.mod replaces lag behind the schema,
		// checked read-only without writing any files (D100, D101).
		for _, w := range l.checkScaffoldDependencies(schema, cfg) {
			findings = append(findings, checkDiagnostic{File: w.File, Severity: string(verify.SeverityWarning), Message: w.Message})
		}
		// What a build refuses before or while its generators run:
		// cross-service output-language switches (outputs.types and
		// outputs.sdk), the keys of Encrypted<T> fields, behaviors a
		// generator does not render (#649) and a Stack's environments
		// that do not resolve (#1130), checked without writing any files
		// under dist/.
		if err := l.checkPreflight(schema, cfg); err != nil {
			result.failed = true
			for _, d := range diagnosticsOf(err, service.Dir, result.blockedBy) {
				if d.File == "" && service.ConfigPath != "" {
					d.File = service.ConfigPath
				}
				findings = append(findings, d)
			}
		}
		// Two environments of a stack that could not be deployed beside
		// each other, which the build warns of too.
		for _, d := range l.checkStackConflicts(schema, cfg) {
			file := d.File
			if file != "" && !filepath.IsAbs(file) {
				file = filepath.Join(service.Dir, filepath.FromSlash(file))
			}
			if file == "" {
				file = service.ConfigPath
			}
			findings = append(findings, checkDiagnostic{File: file, Severity: string(verify.SeverityWarning), Message: d.Msg})
		}
		if hasServiceSentinel(service.Dir, cfg, c.reg) {
			changed, err := sentinel.EmitHandle(service.Dir, cfg, c.reg, sentinel.HandleTypesOf(schema))
			if err != nil {
				findings = append(findings, checkDiagnostic{File: filepath.Join(service.Dir, filepath.FromSlash(sentinel.GeneratedFile)), Severity: string(verify.SeverityError), Message: "writing the service sentinel: " + err.Error()})
			} else if changed {
				c.rewrote = append(c.rewrote, service.Name)
			}
			if changed, err := emitGeneratedTables(service.Dir, schema, c.reg); err != nil {
				findings = append(findings, checkDiagnostic{File: filepath.Join(service.Dir, filepath.FromSlash(sentinel.TablesFile)), Severity: string(verify.SeverityError), Message: err.Error()})
			} else if changed && !slices.Contains(c.rewrote, service.Name) {
				c.rewrote = append(c.rewrote, service.Name)
			}
		}
	}
	if result.failed {
		// Its schema, or a stack's environments, may be what reads one, or
		// what its config depends on may be a service whose config did not
		// read.
		blockers := c.imports.unresolved(detectReferencedImportAliases(c.names, []string{service.Dir}))
		for i, alias := range blockers {
			blockers[i] = importBlocker(alias)
		}
		for _, other := range c.services {
			if len(c.unread[filepath.Clean(other.Dir)]) > 0 && service.Names(other.Name) {
				blockers = append(blockers, other.Name)
			}
		}
		if len(blockers) > 0 {
			block(blockers)
			findings = warnings
		}
	}
	for _, d := range findings {
		owner := service.Name
		if d.File != "" {
			if o := c.ownerOf(d.File); o != "" {
				owner = o
			}
		}
		if owner != service.Name {
			result.blockedBy[owner] = true
			if c.results[owner] == nil {
				c.results[owner] = newServiceCheck()
			}
		}
		d.Service = owner
		c.results[owner].add(d)
	}
}

// checkScaffoldDependencies inspects existing scaffold manifests for schema
// under the repository root without writing any files, returning warnings for
// missing dependencies, unchecked site builds, or missing Go module replaces.
func (l *checkLoad) checkScaffoldDependencies(schema *ir.Schema, cfg *schemaconfig.SchemaConfig) []generator.ScaffoldWarning {
	c := l.checker
	opts := l.preflightOptions()
	opts.OutputRoot = filepath.Join(c.schemasRoot, "dist")
	opts.RepositoryRoot = filepath.Dir(c.schemasRoot)
	opts.Paths = c.names.LocalPaths(opts.RepositoryRoot)
	opts.LoadDependencyConfig = func(name string) (*schemaconfig.SchemaConfig, error) {
		depCfg, ok := opts.DependencyConfig(name)
		if !ok {
			return nil, fmt.Errorf("schema service %s not found", name)
		}
		return depCfg, nil
	}
	return generator.CheckScaffoldDependencies(schema, cfg, opts)
}

// checkPreflight runs a build's preflight checks (those of an import's
// clients and generator.CheckPreflight) against the discovered services'
// configs and loaded schemas without generating or writing any files under
// dist/.
func (l *checkLoad) checkPreflight(schema *ir.Schema, cfg *schemaconfig.SchemaConfig) error {
	if err := l.checkImportedClients(cfg.Name); err != nil {
		return err
	}
	return generator.CheckPreflight(schema, cfg, l.preflightOptions())
}

// checkStackConflicts returns a stack's environments that could not be
// deployed beside each other (generator.CheckStackConflicts).
func (l *checkLoad) checkStackConflicts(schema *ir.Schema, cfg *schemaconfig.SchemaConfig) []*verify.Diagnostic {
	return generator.CheckStackConflicts(schema, cfg, l.preflightOptions())
}

// preflightOptions are a build's options over the discovered services'
// configs and loaded schemas, and those of the imports.
func (l *checkLoad) preflightOptions() generator.Options {
	c := l.checker
	imported := c.imports.catalog()
	return generator.Options{
		SchemasRoot:    c.schemasRoot,
		Naming:         c.names,
		Registry:       c.reg,
		LoadDependency: l.dependency,
		DependencyConfig: imported.wrapDependencyConfig(func(name string) (*schemaconfig.SchemaConfig, bool) {
			depCfg, ok := l.configs[name]
			return depCfg, ok
		}),
		DependencyFieldNames: imported.fieldNamesFunc(),
		DependencyArtifacts:  imported.artifactsFunc(),
	}
}

// checkProjectionStamps renders the projection migrations a build of the
// DB service at dir would write and holds them to its projections.lock
// (generator.CheckProjectionStamps), with no database.
func (c *checker) checkProjectionStamps(dir string, schema *ir.Schema, cfg *schemaconfig.SchemaConfig) error {
	if schema.Kind != ir.SchemaKindDB || len(schema.Projections()) == 0 {
		return nil
	}
	outputs, err := registry.ParseOutputs(cfg.Outputs, c.reg)
	if err != nil {
		return nil
	}
	deps := map[string]*ir.Schema{}
	for _, dep := range cfg.Dependencies {
		deps[dep.Name] = c.schemas[dep.Name]
		if deps[dep.Name] == nil {
			if _, imported, err := c.imports.catalog().lookup(dep.Name); err == nil && imported != nil {
				deps[dep.Name] = imported.Schema
			}
		}
	}
	return generator.CheckProjectionStamps(dir, schema, cfg, outputs, deps, c.names)
}

// dependency is the run's dependency loader: a service already loaded
// clean is reused, one whose check failed blocks the load that reads it,
// any other is checked first, and one of an import is as the import
// exports it.
func (l *checkLoad) dependency(name string) (*ir.Schema, error) {
	c := l.checker
	if !l.done[name] && !l.loading[name] {
		if _, ok := c.schemas[name]; !ok {
			for _, service := range c.services {
				if service.Name == name {
					if result := c.results[name]; result == nil || !result.failed {
						l.check(service)
					}
				}
			}
		}
	}
	if schema, ok := c.schemas[name]; ok {
		return schema, nil
	}
	if result := c.results[name]; result != nil && result.failed {
		return nil, &dependencyFailedError{name: name}
	}
	if l.loading[name] {
		return nil, fmt.Errorf("schema service %s is read while it loads", name)
	}
	if _, imported, err := c.imports.catalog().lookup(name); err != nil {
		return nil, err
	} else if imported != nil {
		return imported.Schema, nil
	}
	return nil, fmt.Errorf("schema service %s not found", name)
}

// diagnosticPath writes path relative to the working directory when it is
// under it, else as it is.
func diagnosticPath(path string) string {
	if path == "" || !filepath.IsAbs(path) {
		return path
	}
	cwd, err := os.Getwd()
	if err != nil {
		return path
	}
	rel, err := filepath.Rel(cwd, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return path
	}
	return filepath.ToSlash(rel)
}

// writeCheckReport writes report as text, a line per finding and a
// summary, or as JSON: indented, or on one line for a watch, so each
// result is a line a reader can take as it lands.
func writeCheckReport(w io.Writer, report checkReport, asJSON, watching bool) error {
	if asJSON {
		var data []byte
		var err error
		if watching {
			data, err = json.Marshal(report)
		} else {
			data, err = json.MarshalIndent(report, "", "  ")
		}
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(w, string(data))
		return err
	}
	for _, d := range report.Diagnostics {
		if _, err := fmt.Fprintln(w, d.String()); err != nil {
			return err
		}
	}
	var blocked, failed []string
	for _, service := range report.Services {
		switch service.Status {
		case "error":
			failed = append(failed, service.Name)
		case "blocked":
			blocked = append(blocked, fmt.Sprintf("%s (by %s)", service.Name, strings.Join(service.BlockedBy, ", ")))
		}
	}
	summary := fmt.Sprintf("Checked %s in %dms", countNoun(len(report.Checked), "schema service"), report.DurationMS)
	if len(report.Checked) != len(report.Services) {
		summary = fmt.Sprintf("Checked %d of %s in %dms", len(report.Checked), countNoun(len(report.Services), "schema service"), report.DurationMS)
	}
	switch {
	case report.Errors == 0 && report.Warnings == 0:
		summary += ": ok"
	case report.OK:
		summary += ": ok, " + countNoun(report.Warnings, "warning")
	case report.Errors == 0:
		summary += ": " + countNoun(report.Warnings, "warning")
	default:
		summary += ": " + countNoun(report.Errors, "error")
		if report.Warnings > 0 {
			summary += ", " + countNoun(report.Warnings, "warning")
		}
	}
	if report.Accepted > 0 {
		summary += fmt.Sprintf(" (%d accepted)", report.Accepted)
	}
	if len(failed) > 0 {
		summary += "; failed: " + strings.Join(failed, ", ")
	}
	if len(blocked) > 0 {
		summary += "; blocked: " + strings.Join(blocked, ", ")
	}
	_, err := fmt.Fprintln(w, summary)
	return err
}
