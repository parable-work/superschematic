// Command superschematic-migrate applies a migration plan that
// `superschematic migrate plan` wrote, and reads and records the state of a
// database's schema. runtime/migrate/README.md describes its commands.
//
//	superschematic-migrate apply --plan plan.json|- [--phase expand|contract|all] [--record record.json] [--schema NAME [--extension-schema NAME]...] [--widen-only [--allow-compensating-reverse]] [--database-url URL]
//	superschematic-migrate status --service NAME [--model | --json] [--schema NAME [--extension-schema NAME]...] [--database-url URL]
//	superschematic-migrate adopt --model model.json [--diff] [--schema NAME [--extension-schema NAME]...] [--database-url URL]
//	superschematic-migrate job --job job.json|gs://bucket/job.json
//	superschematic-migrate queue --queue queue.json|gs://bucket/queue.json [--database-url URL | --cloud-sql INSTANCE --cloud-sql-user USER --database NAME] [--result gs://bucket/result.json|result.json]
//	superschematic-migrate scale --worker-pool projects/P/locations/R/workerPools/NAME
//	superschematic-migrate describe --statements statements.json [--database-url URL]
//	superschematic-migrate inspect [--schema NAME [--extension-schema NAME]...] [--database-url URL]
//	superschematic-migrate read --read read.json [--database-url URL]
//	superschematic-migrate record [--model] [--schema NAME [--extension-schema NAME]...] [--database-url URL]
//	superschematic-migrate version
//
// A d1:// database URL reads the API token from CLOUDFLARE_API_TOKEN. A job
// document runs a phase of several plans and gives the servers that
// connect their privileges, on Cloud SQL through the Cloud SQL Go
// connector. A queue document lists, retries or drops a queue's dead
// messages on Postgres, at a URL or on Cloud SQL, and its result goes to
// stdout or, with --result, to an object no log reads. scale moves a Cloud
// Run worker pool's instance count with its queues' depth.
// Exit codes: 0 done, 1 refused or failed, 2 usage.
package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	migrate "github.com/parable-work/superschematic/runtime/migrate/go"
	"github.com/parable-work/superschematic/runtime/migrate/go/d1"
	"github.com/parable-work/superschematic/runtime/migrate/go/postgres"
	"github.com/parable-work/superschematic/runtime/migrate/go/sqlite"
)

const (
	exitOK      = 0
	exitFailed  = 1
	exitUsage   = 2
	programName = "superschematic-migrate"
)

const usage = `usage:
  superschematic-migrate apply --plan plan.json|- [--phase expand|contract|all] [--record record.json]
      [--schema NAME [--extension-schema NAME]...] [--widen-only [--allow-compensating-reverse]]
      [--database-url URL]
  superschematic-migrate status --service NAME [--model | --json]
      [--schema NAME [--extension-schema NAME]...] [--database-url URL]
  superschematic-migrate adopt --model model.json [--diff]
      [--schema NAME [--extension-schema NAME]...] [--database-url URL]
  superschematic-migrate job --job job.json|gs://bucket/job.json
  superschematic-migrate queue --queue queue.json [--database-url URL | --cloud-sql INSTANCE
      --cloud-sql-user USER --database NAME] [--result result.json|gs://bucket/result.json]
  superschematic-migrate scale --worker-pool projects/P/locations/R/workerPools/NAME
  superschematic-migrate describe --statements statements.json [--database-url URL]
  superschematic-migrate inspect [--schema NAME [--extension-schema NAME]...] [--database-url URL]
  superschematic-migrate read --read read.json [--database-url URL]
  superschematic-migrate record [--model] [--schema NAME [--extension-schema NAME]...] [--database-url URL]
  superschematic-migrate version

--database-url defaults to $DATABASE_URL. A postgres:// or postgresql://
URL selects Postgres; a sqlite: URL, a file: URI or a path selects SQLite;
a d1://<account id>/<database id> URL selects a Cloudflare D1 database,
reached with the API token in $CLOUDFLARE_API_TOKEN. SQLite and D1 run
sqlite plans. apply --plan - reads the plan from stdin, as a runtime
environment's publish hands it over. apply --record writes runtime mode's
record of the publish (D117) in the transaction that finishes the plan, so
a server never reads the plan's model before the layout it serves.

--schema names the target schema of a Postgres database: the one schema
the command works in. The connection's search_path is that schema and
the extension schemas alone, with no public behind them unless
--extension-schema names it, so the state tables and every unqualified name
of a plan's statements are its, and the advisory lock is the schema's and
the service's, so runs in two schemas of one database do not wait for
each other. A name is lowercase letters, digits and _, starting with a
letter or _, at most 63 bytes, not pg_... and not information_schema; any
other, the empty one included, is refused before the database is opened,
and so is a schema the database does not hold, since the runner creates
none. SQLite and D1 have no schemas, and refuse the flag. Without it the
connection's search_path stays as it is. The runner names its own tables
in the target schema, whatever the search_path holds.

--extension-schema, repeatable, puts a schema on the search_path after
the target schema, in the order given, so that the types and functions of
extensions installed there resolve: --schema app --extension-schema
extensions is SET search_path TO "app", "extensions". Each name follows
--schema's rule, none may be given twice or be the target schema, and the
flag needs --schema: a usage error otherwise. The database must hold each
schema, and each must hold extensions' objects alone: one with a table,
view or sequence no extension owns is refused before anything runs, since
a plan's name the target schema lacks would reach it there. public is on
the path only when it is given.

apply --widen-only refuses a plan, before anything runs, unless every
step of the plan is an expand step that carries no hazard but blocking,
whatever --phase asks for. With it, --allow-compensating-reverse lets
one such plan through: a planned reverse, from the applied model back to
an earlier one, which a plan from an empty database is not.

adopt records a model as a database's state, which the database must
already hold. With --diff it records nothing: it prints each way the
database differs from the model, one line each, and fails when there is
one.

job runs a job document: one phase of the plans it names, each on its
database, then the read and write privileges of the roles it lists. A
database with a runtime record writes it, and gives the roles their
privileges, in the transaction that finishes its plan. Its
databases are on one Cloud SQL instance, reached through the Cloud SQL Go
connector with IAM database authentication, or each at its URL. A gs://
document is read with application default credentials, or from
$STORAGE_EMULATOR_HOST when it is set.

queue runs a queue document, which superschematic stack queue writes: it
lists a queue's dead messages, makes them ready again or deletes them, on
a Postgres database, and prints what it did as JSON. With --cloud-sql the
database is one on a Cloud SQL instance, reached as a job's are. With
--result it writes what it did to that object or file, which must not
exist yet, in place of stdout, and prints only where it went: a listing
holds the messages' bodies, which stay out of logs.

scale runs one decision of the worker scaler for a Cloud Run worker pool
whose worker has a range of instances: it reads the scale document the
deploy wrote in the pool's superschematic.dev/scale annotation, counts the
ready and due and the claimed messages of the worker's queues on the
Cloud SQL database the document names, as the document's IAM database
user, and sets the pool's instance count to ceil(depth / concurrency)
within the range: up at once, down one instance at a time once the queues
have needed fewer for five minutes. It keeps each pool's last decision in
the database's superschematic_scaler table, which it creates. A Cloud
Scheduler job runs it every minute as an execution of the migration job.

describe runs a describe document, which superschematic queries verify
writes: it creates a database of its own on the Postgres the URL names,
applies the document's create.sql there, prepares each statement and
prints what Postgres described of its parameters and result columns as
JSON, then drops the database. The role must be able to create one.

inspect prints what the catalog of a SQLite file holds as JSON: its
tables with their columns, indexes and foreign keys, its views and its
triggers. It opens the file to read it alone and refuses one that does
not exist. superschematic migrate plan --from-database reads a file
built by hand through it.

read runs a read document, which the console of superschematic stack dev
writes: it reads a page of a table's rows or a queue's messages, each row
the text of a JSON value, on a Postgres database in a READ ONLY
transaction or on a SQLite file it opens to read alone, and prints them
as JSON. It refuses a D1 database.

record prints a runtime database's record (D117), the document apply
--record writes: the schema documents of its last publish, their layout,
each type's version and the model they belong to. With --model it prints
that model, as status --model prints it. It refuses a database no publish
of runtime mode has reached, and one whose service has a plan in progress
or is at another model. superschematic migrate export reads a runtime
database through it.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := runWith(ctx, os.Args[1:], options{stdin: os.Stdin, stdout: os.Stdout, stderr: os.Stderr, getenv: os.Getenv})
	stop()
	os.Exit(code)
}

// options carry what every command shares.
type options struct {
	// stdin is what apply --plan - reads; nil reads nothing.
	stdin          io.Reader
	stdout, stderr io.Writer
	getenv         func(string) string
	// waits and sleep replace the runner's retry pauses in tests.
	waits []time.Duration
	sleep func(context.Context, time.Duration) error
	// d1 are the D1 driver's options but the token, which comes from
	// CLOUDFLARE_API_TOKEN. Tests point them at a fake server.
	d1 d1.Options
	// cloudSQL dials a job's Cloud SQL instance; nil is the Cloud SQL Go
	// connector's. Tests dial a local server.
	cloudSQL func(ctx context.Context, instance string) (sqlDialer, error)
	// results writes a queue operation's result where --result names it;
	// nil is storageWriter. Tests fake it.
	results resultWriter
	// run is the Cloud Run Admin API scale reads and sets a worker pool
	// through, and now its clock; nil is the real one. Tests fake them.
	run *runAPI
	now func() time.Time
}

func runWith(ctx context.Context, args []string, o options) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(o.stderr, usage)
		return exitUsage
	}
	var err error
	switch args[0] {
	case "apply":
		err = apply(ctx, args[1:], o)
	case "status":
		err = status(ctx, args[1:], o)
	case "adopt":
		err = adopt(ctx, args[1:], o)
	case "job":
		err = job(ctx, args[1:], o)
	case "queue":
		err = queue(ctx, args[1:], o)
	case "scale":
		err = scale(ctx, args[1:], o)
	case "describe":
		err = describe(ctx, args[1:], o)
	case "inspect":
		err = inspect(ctx, args[1:], o)
	case "read":
		err = read(ctx, args[1:], o)
	case "record":
		err = record(ctx, args[1:], o)
	case "help", "-h", "-help", "--help":
		_, _ = fmt.Fprint(o.stdout, usage)
		return exitOK
	case "version", "-version", "--version":
		info, _ := debug.ReadBuildInfo()
		_, _ = fmt.Fprintf(o.stdout, "%s %s\n", programName, binaryVersion(version, info))
		return exitOK
	default:
		err = usageErrorf("unknown command %q", args[0])
	}
	var usageErr usageError
	switch {
	case err == nil:
		return exitOK
	case errors.Is(err, flag.ErrHelp):
		return exitOK
	case errors.As(err, &usageErr):
		_, _ = fmt.Fprintf(o.stderr, "%s: %v\n\n%s", programName, err, usage)
		return exitUsage
	default:
		_, _ = fmt.Fprintf(o.stderr, "%s: %v\n", programName, err)
		return exitFailed
	}
}

// version is the release version. A release build stamps it with
// -ldflags "-X main.version=X.Y.Z".
var version string

// binaryVersion returns the version the binary reports: the stamped one,
// else the module version go install recorded, else (devel).
func binaryVersion(stamped string, info *debug.BuildInfo) string {
	if stamped != "" {
		return stamped
	}
	if info != nil && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return strings.TrimPrefix(info.Main.Version, "v")
	}
	return "(devel)"
}

type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

func usageErrorf(format string, args ...any) error {
	return usageError{msg: fmt.Sprintf(format, args...)}
}

// flags returns a flag set for command whose errors are usage errors.
func flags(command string, o options) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet(programName+" "+command, flag.ContinueOnError)
	fs.SetOutput(o.stderr)
	databaseURL := fs.String("database-url", "", "the database `URL`; defaults to $DATABASE_URL")
	return fs, databaseURL
}

// schemaFlag is --schema: the target schema of a Postgres database, with
// the extension schemas --extension-schema lists after it. The flag set
// checks each name as it reads it, so a name migrate.CheckSchema refuses,
// the empty one included, is a usage error before any database is opened,
// and check refuses the extension schemas the target does not take. A
// command line without the flag has no target schema.
type schemaFlag struct {
	set        bool
	name       string
	extensions extensionSchemas
}

// extensionSchemas is --extension-schema, which a command line repeats.
type extensionSchemas []string

func (e *extensionSchemas) String() string { return strings.Join(*e, ",") }

func (e *extensionSchemas) Set(value string) error {
	if err := migrate.CheckSchema(value); err != nil {
		return err
	}
	*e = append(*e, value)
	return nil
}

// check refuses, as a usage error, extension schemas without a target
// schema, listed twice or naming the target schema.
func (f *schemaFlag) check() error {
	if err := migrate.CheckExtensionSchemas(f.name, f.extensions); err != nil {
		return usageErrorf("--extension-schema: %v", err)
	}
	return nil
}

// target is the schemas a command's driver works in.
func (f *schemaFlag) target() target {
	return target{schema: f.name, extensions: f.extensions}
}

// target is a Postgres database's target schema and its extension schemas;
// the zero target is none.
type target struct {
	schema     string
	extensions []string
}

func (f *schemaFlag) String() string { return f.name }

func (f *schemaFlag) Set(value string) error {
	if err := migrate.CheckSchema(value); err != nil {
		return err
	}
	f.set, f.name = true, value
	return nil
}

// schemaOf adds --schema and --extension-schema to fs.
func schemaOf(fs *flag.FlagSet) *schemaFlag {
	f := &schemaFlag{}
	fs.Var(f, "schema", "the target schema `name` of a Postgres database: the one schema the command works in")
	fs.Var(&f.extensions, "extension-schema", "with --schema, a schema `name` the search_path holds after it, for the extensions installed there; repeatable")
	return f
}

// postgresAlone refuses a target schema for a database that is not
// Postgres: SQLite and D1 have no schemas, and a caller that asked for one
// is not given the whole database instead.
func postgresAlone(schema, url string) error {
	if schema == "" || (!d1.IsURL(url) && migrate.URLDialect(url) == migrate.Postgres) {
		return nil
	}
	what := "SQLite"
	if d1.IsURL(url) {
		what = "D1"
	}
	return fmt.Errorf("--schema %s names a Postgres schema, and the database URL selects %s, which has none", schema, what)
}

func parse(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return usageErrorf("%v", err)
	}
	if fs.NArg() > 0 {
		return usageErrorf("%s takes no arguments; got %q", fs.Name(), fs.Args())
	}
	return nil
}

func databaseURL(flagValue string, o options) (string, error) {
	if flagValue != "" {
		return flagValue, nil
	}
	if url := o.getenv("DATABASE_URL"); url != "" {
		return url, nil
	}
	return "", usageErrorf("no database: pass --database-url or set DATABASE_URL")
}

// openDriver connects to the database url names, in the target schema
// and its extension schemas when one is given, which only Postgres takes.
func openDriver(ctx context.Context, url string, t target, o options) (migrate.Driver, func(), error) {
	if err := postgresAlone(t.schema, url); err != nil {
		return nil, nil, err
	}
	switch {
	case d1.IsURL(url):
		opts := o.d1
		opts.Token = o.getenv(d1.TokenEnv)
		if opts.Token == "" {
			return nil, nil, usageErrorf("a d1:// database needs a Cloudflare API token: set %s", d1.TokenEnv)
		}
		d, err := d1.Open(ctx, url, opts)
		if err != nil {
			return nil, nil, err
		}
		return d, func() { _ = d.Close(context.WithoutCancel(ctx)) }, nil
	case migrate.URLDialect(url) == migrate.Postgres:
		d, err := postgres.Open(ctx, url, postgres.Options{Schema: t.schema, ExtensionSchemas: t.extensions})
		if err != nil {
			return nil, nil, err
		}
		return d, func() { _ = d.Close(context.WithoutCancel(ctx)) }, nil
	default:
		d, err := sqlite.Open(ctx, url, sqlite.Options{})
		if err != nil {
			return nil, nil, err
		}
		return d, func() { _ = d.Close(context.WithoutCancel(ctx)) }, nil
	}
}

func (o options) runner(driver migrate.Driver) *migrate.Runner {
	return &migrate.Runner{Driver: driver, Log: o.stdout, Waits: o.waits, Sleep: o.sleep}
}

const maxGunzipBytes = 128 << 20

// maybeGunzip transparently decompresses gzip-encoded documents (magic bytes
// 0x1f 0x8b) so callers such as Kubernetes ConfigMaps with binaryData can
// deliver large plans within object size limits. Plain JSON passes through.
func maybeGunzip(data []byte) ([]byte, error) {
	if len(data) < 2 || data[0] != 0x1f || data[1] != 0x8b {
		return data, nil
	}
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("gunzip document: %w", err)
	}
	defer func() { _ = zr.Close() }()
	out, err := io.ReadAll(io.LimitReader(zr, maxGunzipBytes+1))
	if err != nil {
		return nil, fmt.Errorf("gunzip document: %w", err)
	}
	if int64(len(out)) > maxGunzipBytes {
		return nil, fmt.Errorf("gunzip document: decompressed size exceeds %d bytes", maxGunzipBytes)
	}
	return out, nil
}

// readPlanDocument reads the plan at path, or the whole of stdin for -.
func readPlanDocument(path string, o options) ([]byte, error) {
	var raw []byte
	var err error
	if path != "-" {
		raw, err = os.ReadFile(path)
	} else {
		if o.stdin == nil {
			return nil, errors.New("--plan -: no stdin to read the plan from")
		}
		raw, err = io.ReadAll(o.stdin)
	}
	if err != nil {
		return nil, err
	}
	return maybeGunzip(raw)
}

func apply(ctx context.Context, args []string, o options) error {
	fs, urlFlag := flags("apply", o)
	planPath := fs.String("plan", "", "the plan `file` superschematic migrate plan wrote, or - for stdin")
	phase := fs.String("phase", "all", "the steps to run: expand, contract or all")
	recordPath := fs.String("record", "", "runtime mode's record `file` (D117), written in the transaction that finishes the plan")
	schema := schemaOf(fs)
	widenOnly := fs.Bool("widen-only", false, "refuse the plan, in any phase, unless every step of it is an expand step with no hazard but blocking")
	allowReverse := fs.Bool("allow-compensating-reverse", false, "with --widen-only, let a planned reverse through: a plan from the applied model back to an earlier one")
	if err := parse(fs, args); err != nil {
		return err
	}
	if err := schema.check(); err != nil {
		return err
	}
	if *planPath == "" {
		return usageErrorf("apply needs --plan")
	}
	if *allowReverse && !*widenOnly {
		return usageErrorf("--allow-compensating-reverse is the exception to --widen-only; pass both")
	}
	if *recordPath == "-" {
		return usageErrorf("--record takes a file; stdin is the plan's")
	}
	switch migrate.Phase(*phase) {
	case migrate.Expand, migrate.Contract, migrate.All:
	default:
		return usageErrorf("--phase is expand, contract or all; got %q", *phase)
	}
	url, err := databaseURL(*urlFlag, o)
	if err != nil {
		return err
	}
	doc, err := readPlanDocument(*planPath, o)
	if err != nil {
		return err
	}
	plan, err := migrate.ReadPlan(doc)
	if err != nil {
		return fmt.Errorf("%s: %w", *planPath, err)
	}
	if dialect := migrate.URLDialect(url); dialect != plan.Dialect {
		return fmt.Errorf("%s: the plan is for %s and the database URL selects %s", *planPath, plan.Dialect, dialect)
	}
	var record *migrate.Record
	if *recordPath != "" {
		if record, err = readRecord(*recordPath, plan); err != nil {
			return err
		}
	}
	driver, closeDriver, err := openDriver(ctx, url, schema.target(), o)
	if err != nil {
		return err
	}
	defer closeDriver()
	runner := o.runner(driver)
	runner.WidenOnly, runner.AllowCompensatingReverse = *widenOnly, *allowReverse
	runner.Record = record
	_, err = runner.Apply(ctx, plan, migrate.Phase(*phase))
	return err
}

// readRecord reads runtime mode's record document at path and checks it
// against the plan whose finish writes it.
func readRecord(path string, plan *migrate.Plan) (*migrate.Record, error) {
	doc, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseRecord(path, doc, plan)
}

func parseRecord(ref string, doc []byte, plan *migrate.Plan) (*migrate.Record, error) {
	record, err := migrate.ReadRecord(doc)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", ref, err)
	}
	if err := migrate.CheckRecord(plan, record); err != nil {
		return nil, fmt.Errorf("%s: %w", ref, err)
	}
	return record, nil
}

func status(ctx context.Context, args []string, o options) error {
	fs, urlFlag := flags("status", o)
	service := fs.String("service", "", "the DB service `name`")
	printModel := fs.Bool("model", false, "print only the applied model's canonical JSON")
	printJSON := fs.Bool("json", false, "print the status as one JSON object")
	schema := schemaOf(fs)
	if err := parse(fs, args); err != nil {
		return err
	}
	if err := schema.check(); err != nil {
		return err
	}
	if *service == "" {
		return usageErrorf("status needs --service")
	}
	if *printModel && *printJSON {
		return usageErrorf("status takes --model or --json, not both")
	}
	url, err := databaseURL(*urlFlag, o)
	if err != nil {
		return err
	}
	driver, closeDriver, err := openDriver(ctx, url, schema.target(), o)
	if err != nil {
		return err
	}
	defer closeDriver()
	st, err := o.runner(driver).Status(ctx, *service)
	if err != nil {
		return err
	}
	if *printModel {
		if st.ModelHash == "" || st.Model == nil {
			return fmt.Errorf("service %s has no applied model", *service)
		}
		_, err := fmt.Fprintf(o.stdout, "%s\n", st.Model)
		return err
	}
	if *printJSON {
		return writeStatusJSON(o.stdout, st)
	}
	w := o.stdout
	if !st.Recorded {
		_, err := fmt.Fprintf(w, "service %s: no state recorded: no model applied and no plan in progress\n", *service)
		return err
	}
	model, plan := "none", "none"
	if st.ModelHash != "" {
		model = st.ModelHash
	}
	if st.PlanHash != "" {
		switch st.PlanPhase {
		case migrate.PlanPhaseExpanded:
			plan = st.PlanHash + " (expand done; contract pending; the applied model is the plan's expanded model, and a plan from it supersedes the contract)"
		case migrate.PlanPhaseExpand:
			plan = st.PlanHash + " (expand done; contract pending)"
		default:
			plan = st.PlanHash + " (expand steps not all done)"
		}
	}
	_, _ = fmt.Fprintf(w, "service:          %s\n", st.Service)
	_, _ = fmt.Fprintf(w, "dialect:          %s\n", st.Dialect)
	_, _ = fmt.Fprintf(w, "applied model:    %s\n", model)
	_, _ = fmt.Fprintf(w, "plan in progress: %s\n", plan)
	_, _ = fmt.Fprintf(w, "updated at:       %s\n", st.UpdatedAt)
	if st.PlanHash != "" {
		_, _ = fmt.Fprintf(w, "steps logged:     %d\n", len(st.Steps))
		for _, step := range st.Steps {
			finished := "not finished"
			if step.FinishedAt != "" {
				finished = "finished " + step.FinishedAt
			}
			_, _ = fmt.Fprintf(w, "  %d %s %s: started %s, %s\n", step.Step, step.Phase, step.Subject, step.StartedAt, finished)
		}
	}
	return nil
}

func adopt(ctx context.Context, args []string, o options) error {
	fs, urlFlag := flags("adopt", o)
	modelPath := fs.String("model", "", "the model `file` superschematic migrate plan --print-model wrote")
	diff := fs.Bool("diff", false, "print how the database differs from the model, and record nothing")
	schema := schemaOf(fs)
	if err := parse(fs, args); err != nil {
		return err
	}
	if err := schema.check(); err != nil {
		return err
	}
	if *modelPath == "" {
		return usageErrorf("adopt needs --model")
	}
	url, err := databaseURL(*urlFlag, o)
	if err != nil {
		return err
	}
	doc, err := os.ReadFile(*modelPath)
	if err != nil {
		return err
	}
	model, err := migrate.ReadModel(doc)
	if err != nil {
		return fmt.Errorf("%s: %w", *modelPath, err)
	}
	if dialect := migrate.URLDialect(url); dialect != model.Dialect {
		return fmt.Errorf("%s: the model is for %s and the database URL selects %s", *modelPath, model.Dialect, dialect)
	}
	driver, closeDriver, err := openDriver(ctx, url, schema.target(), o)
	if err != nil {
		return err
	}
	defer closeDriver()
	if *diff {
		lines, err := o.runner(driver).Drift(ctx, model)
		if err != nil {
			return err
		}
		for _, line := range lines {
			if _, err := fmt.Fprintln(o.stdout, line); err != nil {
				return err
			}
		}
		if len(lines) > 0 {
			return fmt.Errorf("the database differs from model %s of service %s in %d ways; change it, or the schema, before adopting", model.Hash, model.Service, len(lines))
		}
		_, err = fmt.Fprintf(o.stdout, "the database holds model %s of service %s\n", model.Hash, model.Service)
		return err
	}
	replaced, err := o.runner(driver).Adopt(ctx, model)
	if err != nil {
		return err
	}
	if replaced == "" {
		replaced = "none"
	}
	_, err = fmt.Fprintf(o.stdout, "adopted model %s for service %s; it replaces %s\n", model.Hash, model.Service, replaced)
	return err
}
