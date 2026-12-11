// Package console is the console's API over a running environment of a
// stack (#700): what the environment places, read from its resolved
// environment (environment.json), and what each database it places holds,
// through the schemas' own types. The console reads before it writes; this
// package only reads.
//
// Describe turns a resolved environment and the DB services its databases
// host into the Environment the API answers with: its deployables, each
// database and the tables of each DB service on it, each queue, and each
// job. Handler serves it as JSON, with each database's migration status,
// which a Live source reads from the running databases with the migration
// runner (`superschematic-migrate status --json`), since the compiler holds
// no database driver (D27).
package console

import (
	"cmp"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	ir "github.com/parable-work/superschematic/ir"
)

// Version is the version of the API's documents.
const Version = 1

// Environment is what the console shows of an environment: everything
// the API answers that the build decides, as against what the databases
// hold now (Handler).
type Environment struct {
	Version     int    `json:"version"`
	Stack       string `json:"stack"`
	Environment string `json:"environment"`
	Target      string `json:"target"`

	// Production is an environment whose values set production, where
	// the console changes nothing (Writes) unless the stack says so.
	Production bool `json:"production,omitempty"`

	// Writes is true when the console may change what the command line
	// may: retry or drop a queue's dead messages, and run a job. It is
	// false in a production environment.
	Writes bool `json:"writes"`

	// TraceLink is, in an environment that exports its traces to Cloud
	// Trace, the URL of a trace there, with {traceId} for the trace's ID;
	// empty elsewhere.
	TraceLink string `json:"traceLink,omitempty"`

	// Deployables are every deployable the environment places, by name.
	Deployables []Deployable `json:"deployables"`

	// Databases are the database deployables, by name, each with the DB
	// services it hosts.
	Databases []Database `json:"databases"`

	// Queues are the @queue classes of the DB services the databases
	// host, by service and queue.
	Queues []Queue `json:"queues"`

	// Jobs are the job deployables, by name.
	Jobs []Job `json:"jobs"`
}

// Deployable is one deployable as the environment places it.
type Deployable struct {
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Platform string `json:"platform"`

	// Services are the DB services a database hosts, or the API services
	// a server, a job or a worker serves.
	Services []string `json:"services"`

	// Calls are the API services a server calls.
	Calls []string `json:"calls,omitempty"`

	// Language is the language of a deployable that runs code; Dialect is
	// the SQL dialect of a database.
	Language string `json:"language,omitempty"`
	Dialect  string `json:"dialect,omitempty"`

	// Exposed is true for a deployable reached from outside the
	// environment.
	Exposed bool `json:"exposed,omitempty"`

	// Process is the process whose output holds the deployable's lines
	// when it runs inside another rather than as a process of its own:
	// BinaryProcess for a server or a worker of an environment that builds
	// as one binary (D116), WorkerdProcess for one that stack dev runs
	// under workerd. Empty for one whose process is named for it.
	Process string `json:"process,omitempty"`
}

// BinaryProcess names the process of an environment that builds as one
// binary (D116), whose output holds the lines of every server and worker
// that runs inside it.
const BinaryProcess = "binary"

// WorkerdProcess names the one workerd process stack dev runs an
// environment on the workerd target in, whose output holds the lines of
// every server, worker, job and site of it.
const WorkerdProcess = "workerd"

// workerdTarget is the target whose environment stack dev runs as one
// workerd process.
const workerdTarget = "workerd"

// Database is a database deployable and the DB services it hosts.
type Database struct {
	Name     string            `json:"name"`
	Platform string            `json:"platform"`
	Dialect  string            `json:"dialect"`
	Services []DatabaseService `json:"services"`
}

// DatabaseService is one DB service a database hosts.
type DatabaseService struct {
	Name string `json:"name"`

	// Model is the hash of the model the build migrates the service's
	// database to, which its migration status compares the applied model
	// with.
	Model string `json:"model"`

	// Tables are the service's tables in the database's dialect, by name,
	// each with its columns in the order the table declares them.
	Tables []Table `json:"tables"`
}

// TableKind says what declared a table.
type TableKind string

const (
	// TableEntity is a table of a DB type.
	TableEntity TableKind = "entity"
	// TableJoin is a @manyToMany join table.
	TableJoin TableKind = "join"
	// TableHistory is a @versioned table's history table.
	TableHistory TableKind = "history"
	// TableQueue is a @queue class's table of messages.
	TableQueue TableKind = "queue"
)

// Table is one table of a DB service.
type Table struct {
	Name string    `json:"name"`
	Kind TableKind `json:"kind"`

	// Origin is the schema element the table comes from: the type, or
	// the field of a join table.
	Origin string `json:"origin,omitempty"`

	Columns []Column `json:"columns"`
}

// Column is one column of a table.
type Column struct {
	Name string `json:"name"`

	// Field is the schema field the column stores ("Order.total"); empty
	// for a column the generator adds on its own.
	Field string `json:"field,omitempty"`

	// Type is the column's type in the database's dialect.
	Type       string `json:"type"`
	Nullable   bool   `json:"nullable,omitempty"`
	PrimaryKey bool   `json:"primaryKey,omitempty"`

	// FieldType is the type of the schema field the column stores, as the
	// schema names it ("Identity.UUID", "string[]"); empty for a column the
	// generator adds.
	FieldType string `json:"fieldType,omitempty"`

	// Masked is true for a column the console shows masked: a field
	// declared Encrypted<T>, whose column holds ciphertext, or @secret.
	// Encrypted is true for the first.
	Masked    bool `json:"masked,omitempty"`
	Encrypted bool `json:"encrypted,omitempty"`

	// MaskedKeys are the keys of a JSON column's object that the console
	// shows masked: a history table's row image holds each column of the
	// row, so its masked columns are masked there too.
	MaskedKeys []string `json:"maskedKeys,omitempty"`

	// Filters are the operations a read of the table's rows may filter
	// the column by (Filter): a field's are its repository filter's
	// (sqlutil.FilterOps) that compare one value, and another column's
	// follow from its type. A masked column is filtered by isNull alone,
	// so no filter tells its value.
	Filters []string `json:"filters,omitempty"`

	// Sortable is a column a read may order the rows by.
	Sortable bool `json:"sortable,omitempty"`
}

// Queue is one @queue class of a DB service.
type Queue struct {
	Service string `json:"service"`
	Queue   string `json:"queue"`

	// Database is the database deployable that hosts the service, and
	// Table the queue's table there.
	Database string `json:"database"`
	Table    string `json:"table"`

	// Workers are the worker deployables that claim the queue's messages,
	// by name.
	Workers []string `json:"workers,omitempty"`
}

// Job is one job deployable and when it runs.
type Job struct {
	Name string `json:"name"`

	// API is the API service that declares the job, and Job its @job
	// class.
	API string `json:"api"`
	Job string `json:"job"`

	// Schedule is the five-field cron the job runs on, in TimeZone; empty
	// runs it only on demand.
	Schedule string `json:"schedule,omitempty"`
	TimeZone string `json:"timeZone,omitempty"`

	TimeoutSeconds int  `json:"timeoutSeconds"`
	Retries        int  `json:"retries,omitempty"`
	OnDeploy       bool `json:"onDeploy,omitempty"`
}

// Service is a DB service a database of the environment hosts: its schema
// and the model the build migrates its database to, in the database's
// dialect.
type Service struct {
	Schema *ir.Schema
	Model  *sqlmigrate.Model
}

// Describe returns what the console shows of env, whose databases host
// the DB services of services, by name: each hosted service needs its
// schema and its model.
func Describe(env *ir.ResolvedEnvironment, services map[string]Service) (*Environment, error) {
	if env == nil {
		return nil, fmt.Errorf("console: no environment")
	}
	production := env.Values["production"] == true
	out := &Environment{
		Version:     Version,
		Stack:       env.Stack,
		Environment: env.Environment,
		Target:      env.Target,
		Production:  production,
		Writes:      !production,
		TraceLink:   traceLink(env),
		Deployables: []Deployable{},
		Databases:   []Database{},
		Queues:      []Queue{},
		Jobs:        []Job{},
	}
	deployables := slices.Clone(env.Deployables)
	slices.SortFunc(deployables, func(a, b *ir.ResolvedDeployable) int { return cmp.Compare(a.Name, b.Name) })
	for _, d := range deployables {
		if d == nil {
			continue
		}
		deployable := Deployable{
			Name:     d.Name,
			Kind:     string(d.Kind),
			Platform: d.Platform,
			Services: refNames(d.Services),
			Calls:    nonEmpty(refNames(d.Calls)),
			Language: d.Language,
			Dialect:  d.Dialect,
			Exposed:  d.Exposed,
		}
		switch {
		case d.InBinary():
			deployable.Process = BinaryProcess
		case env.Target == workerdTarget && slices.Contains(workerdKinds, d.Kind):
			deployable.Process = WorkerdProcess
		}
		out.Deployables = append(out.Deployables, deployable)
		switch d.Kind {
		case ir.DeployableDatabase:
			db, queues, err := describeDatabase(env, d, services)
			if err != nil {
				return nil, err
			}
			out.Databases = append(out.Databases, db)
			out.Queues = append(out.Queues, queues...)
		case ir.DeployableJob:
			if d.Job == nil {
				return nil, fmt.Errorf("console: job %s of environment %s has no run", d.Name, env.Environment)
			}
			out.Jobs = append(out.Jobs, Job{
				Name:           d.Name,
				API:            d.Job.API,
				Job:            d.Job.Name,
				Schedule:       d.Job.Schedule,
				TimeZone:       d.Job.TimeZone,
				TimeoutSeconds: d.Job.TimeoutSeconds,
				Retries:        d.Job.Retries,
				OnDeploy:       d.Job.OnDeploy,
			})
		}
	}
	slices.SortFunc(out.Queues, func(a, b Queue) int {
		return cmp.Or(cmp.Compare(a.Service, b.Service), cmp.Compare(a.Queue, b.Queue))
	})
	return out, nil
}

// workerdKinds are the kinds of deployable that run inside the workerd
// process.
var workerdKinds = []ir.DeployableKind{ir.DeployableServer, ir.DeployableWorker, ir.DeployableDeriver, ir.DeployableJob, ir.DeployableSite}

// describeDatabase describes database d and the queues of the DB services
// it hosts.
func describeDatabase(env *ir.ResolvedEnvironment, d *ir.ResolvedDeployable, services map[string]Service) (Database, []Queue, error) {
	db := Database{Name: d.Name, Platform: d.Platform, Dialect: d.Dialect, Services: []DatabaseService{}}
	var queues []Queue
	for _, name := range refNames(d.Services) {
		svc, ok := services[name]
		if !ok || svc.Schema == nil || svc.Model == nil {
			return Database{}, nil, fmt.Errorf("console: database %s of environment %s hosts %s, whose schema and model the console was not given", d.Name, env.Environment, name)
		}
		if svc.Model.Service != name {
			return Database{}, nil, fmt.Errorf("console: the model given for %s is of %s", name, svc.Model.Service)
		}
		hash, err := svc.Model.Hash()
		if err != nil {
			return Database{}, nil, fmt.Errorf("console: the model of %s: %w", name, err)
		}
		queueTables := map[string]bool{}
		for _, td := range svc.Schema.Queues() {
			table := sqlutil.QueueTableName(td)
			queueTables[table] = true
			queues = append(queues, Queue{
				Service:  name,
				Queue:    td.Name,
				Database: d.Name,
				Table:    table,
				Workers:  workersOf(env, name, td.Name),
			})
		}
		// The repositories' tables, whose columns' filters a read offers;
		// a table the ORMs cannot model is read with the filters its
		// columns' types give.
		models, _ := sqlutil.TablesModelled(svc.Schema, nil)
		repositories := map[string]*sqlutil.TableModel{}
		for i := range models {
			repositories[models[i].Name] = &models[i]
		}
		service := DatabaseService{Name: name, Model: hash, Tables: []Table{}}
		for _, t := range svc.Model.Tables {
			if t == nil {
				continue
			}
			service.Tables = append(service.Tables, describeTable(svc.Schema, t, queueTables[t.Name], repositories[t.Name]))
		}
		slices.SortFunc(service.Tables, func(a, b Table) int { return cmp.Compare(a.Name, b.Name) })
		db.Services = append(db.Services, service)
	}
	return db, queues, nil
}

// describeTable describes table t of schema; queue is true for the table
// of a @queue class, and repository is the table as the repositories read
// it, nil for a table they do not.
func describeTable(schema *ir.Schema, t *sqlmigrate.Table, queue bool, repository *sqlutil.TableModel) Table {
	kind := TableKind(t.Kind)
	if queue {
		kind = TableQueue
	}
	var key []string
	if t.PrimaryKey != nil {
		key = t.PrimaryKey.Columns
	}
	out := Table{Name: t.Name, Kind: kind, Origin: t.Origin, Columns: []Column{}}
	for _, c := range t.Columns {
		if c == nil {
			continue
		}
		column := Column{
			Name:       c.Name,
			Field:      c.Origin,
			Type:       c.Type,
			Nullable:   c.Nullable,
			PrimaryKey: slices.Contains(key, c.Name),
		}
		if f := fieldOf(schema, c.Origin); f != nil {
			column.Encrypted = f.EncryptedAtRest
			column.Masked = f.EncryptedAtRest || f.Secret
			column.FieldType = fieldType(f.TypeRef)
		}
		// A history table's row image holds every column of the row it
		// keeps the history of, a masked one among them.
		if t.Kind == sqlmigrate.TableHistory && c.Name == historyRowColumn {
			column.MaskedKeys = maskedColumns(schema, t.Origin)
		}
		column.Filters = columnFilters(column, repository)
		column.Sortable = column.PrimaryKey || (!column.Masked && slices.Contains(column.Filters, sqlutil.FilterGt))
		out.Columns = append(out.Columns, column)
	}
	return out
}

// fieldOf is the field origin names ("Order.total") in schema, or nil.
func fieldOf(schema *ir.Schema, origin string) *ir.FieldDef {
	typeName, fieldName, ok := strings.Cut(origin, ".")
	if !ok || schema == nil {
		return nil
	}
	td := schema.Types[typeName]
	if td == nil {
		return nil
	}
	for _, f := range td.Fields {
		if f != nil && f.Name == fieldName {
			return f
		}
	}
	return nil
}

// historyRowColumn is the column of a history table that holds the row's
// image, a JSON object of its columns (sqlgen.HistoryTable).
const historyRowColumn = "data"

// maskedColumns names the columns of typeName's table that hold a masked
// field, in the order the type declares them, or none.
func maskedColumns(schema *ir.Schema, typeName string) []string {
	if schema == nil || schema.Types[typeName] == nil {
		return nil
	}
	var out []string
	for _, f := range schema.Types[typeName].Fields {
		if f != nil && (f.EncryptedAtRest || f.Secret) {
			out = append(out, sqlutil.ColumnName(f))
		}
	}
	return out
}

// workersOf names the worker deployables of env that claim queue of the DB
// service, sorted.
func workersOf(env *ir.ResolvedEnvironment, service, queue string) []string {
	var out []string
	for _, d := range env.Deployables {
		if d == nil || d.Kind != ir.DeployableWorker || d.Worker == nil || d.Worker.Database != service {
			continue
		}
		if d.Worker.Queue == queue || slices.Contains(d.Worker.Queues, queue) {
			out = append(out, d.Name)
		}
	}
	slices.Sort(out)
	return out
}

// traceLink is the URL of a trace in Cloud Trace, {traceId} for its ID, of
// an environment on gcp whose telemetry exports to Cloud Trace: `telemetry`
// in its values with no endpoint of a collector of its own. Empty for any
// other.
func traceLink(env *ir.ResolvedEnvironment) string {
	if env.Target != "gcp" {
		return ""
	}
	telemetry, ok := env.Values["telemetry"].(map[string]any)
	project, _ := env.Values["project"].(string)
	if !ok || project == "" {
		return ""
	}
	if endpoint, _ := telemetry["endpoint"].(string); endpoint != "" {
		return ""
	}
	return "https://console.cloud.google.com/traces/list?project=" + url.QueryEscape(project) + "&tid={traceId}"
}

// refNames returns the names of refs, sorted, and an empty list for none.
func refNames(refs []ir.ServiceRef) []string {
	out := make([]string, 0, len(refs))
	for _, ref := range refs {
		out = append(out, ref.Name)
	}
	slices.Sort(out)
	return out
}

func nonEmpty(names []string) []string {
	if len(names) == 0 {
		return nil
	}
	return names
}
