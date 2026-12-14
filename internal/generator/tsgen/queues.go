package tsgen

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/queueplan"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// The queues of a DB schema in TypeScript (D53; docs/stack-model.md,
// section 8.8). There is no TypeScript ORM, so the database's types package
// carries each queue as data, in queues.ts, which package.json exports as
// "./queues", as it carries the identity descriptor (D50): its table, its
// arguments, the column each field of its message writes, and its
// statements on Postgres, which sqlutil.PostgresQueueStatements writes for
// the Go ORM too. The HTTP runtime's ./postgres entry runs them: enqueue in
// the caller's transaction, and the claims a worker makes. The file imports
// nothing but the message's type, so the package gains no dependency.

// QueuesFile is the file of a types package that holds its queues.
const QueuesFile = "queues.ts"

// QueueInfo is a queue as queues.ts writes it.
type QueueInfo struct {
	// Name is the @queue class, the message's type, and Const the name of
	// the definition queues.ts exports (orderPlacedQueue).
	Name  string
	Const string

	// Database is the DB service name (schema.Name), carried on the queue
	// definition so wakes key QUEUE_WAKES by "<database>/<queue>" (D145).
	Database string

	// DocLines are the lines of the class's comment.
	DocLines []string

	// Table is the queue's table, quoted for SQL where it must be.
	Table string

	// Retries, BackoffSeconds, MaxBackoffSeconds, LeaseSeconds and
	// RetainSeconds are the queue's arguments with their defaults
	// (registry.QueueSettingsOf).
	Retries           int
	BackoffSeconds    int
	MaxBackoffSeconds int
	LeaseSeconds      int
	RetainSeconds     int

	// Fields are the message's fields, in declaration order.
	Fields []QueueFieldInfo

	// Statements are the queue's statements on Postgres, the Go ORM's.
	Statements sqlutil.QueueStatements

	// SQLiteStatements are the queue's statements on SQLite
	// (sqlutil.SQLiteQueueStatements), for a database whose DB service
	// lists the sqlite dialect, or nil: one that does not, or a queue whose
	// message SQLiteUnsupported says the SQLite client cannot hold.
	SQLiteStatements *sqlutil.QueueStatements

	// SQLiteUnsupported says why the queue has no statements on SQLite in
	// a database that lists the sqlite dialect: a field the SQLite client
	// cannot hold. Empty otherwise.
	SQLiteUnsupported string

	// Unsupported says why queues.ts leaves the queue out: a field whose
	// value the TypeScript queue client cannot write and read back yet.
	// Empty for a queue it writes.
	Unsupported string

	// TenantScoped reports whether the queue is @tenantScoped (#923).
	TenantScoped bool
}

// QueueFieldInfo is a field of a queue's message and its column, as the
// shared plan classifies it for every language (queueplan.Field).
type QueueFieldInfo = queueplan.Field

// QueuesEntry is the entry of a types package that exports its queues, as
// an import names it after the package's name.
const QueuesEntry = "/queues"

// QueueConst is the name queues.ts exports the definition of the queue
// whose class is name as: orderPlacedQueue.
func QueueConst(name string) string { return codegen.LowerFirst(name) + "Queue" }

// TypeScriptQueues reads the queues of schema, sorted by name, each with
// what queues.ts writes or why it leaves the queue out. sqlite is whether
// the DB service lists the sqlite dialect, whose statements each queue then
// carries beside Postgres's (D53, amended).
func TypeScriptQueues(schema *ir.Schema, sqlite bool) ([]QueueInfo, error) {
	plans, err := queueplan.Plan(schema, sqlite)
	if err != nil {
		return nil, err
	}
	queues := make([]QueueInfo, 0, len(plans))
	for _, p := range plans {
		queues = append(queues, QueueInfo{
			Name:              p.Name,
			Const:             QueueConst(p.Name),
			Database:          schema.Name,
			DocLines:          queueDocLines(p.Doc),
			Table:             p.Table,
			Retries:           p.Settings.Retries,
			BackoffSeconds:    p.Settings.BackoffSeconds,
			MaxBackoffSeconds: p.Settings.MaxBackoffSeconds,
			LeaseSeconds:      p.Settings.LeaseSeconds,
			RetainSeconds:     p.Settings.RetainSeconds,
			Fields:            p.Fields,
			Statements:        p.Statements,
			SQLiteStatements:  p.SQLiteStatements,
			SQLiteUnsupported: p.SQLiteUnsupported,
			Unsupported:       p.Unsupported,
			TenantScoped:      p.TenantScoped,
		})
	}
	return queues, nil
}

// DefaultNowFields are the names of the message's fields that declare
// Default<T, "now"> (D88), in declaration order.
func (q QueueInfo) DefaultNowFields() []string {
	var out []string
	for _, f := range q.Fields {
		if f.DefaultNow {
			out = append(out, f.Name)
		}
	}
	return out
}

// queueDocLines splits a comment into lines, each with "*/" escaped so it
// cannot close the class's JSDoc early (codegen.JSDocEscape), or returns
// none for an empty one.
func queueDocLines(doc string) []string {
	doc = strings.TrimSpace(doc)
	if doc == "" {
		return nil
	}
	var lines []string
	for _, line := range strings.Split(doc, "\n") {
		lines = append(lines, codegen.JSDocEscape(strings.TrimSpace(line)))
	}
	return lines
}

// WrittenQueues are the queues queues.ts writes.
func (o *ModuleOutput) WrittenQueues() []QueueInfo {
	var out []QueueInfo
	for _, q := range o.Queues {
		if q.Unsupported == "" {
			out = append(out, q)
		}
	}
	return out
}

// QueuesOnSQLite reports whether a queue queues.ts writes carries its
// statements on SQLite.
func (o *ModuleOutput) QueuesOnSQLite() bool {
	for _, q := range o.WrittenQueues() {
		if q.SQLiteStatements != nil {
			return true
		}
	}
	return false
}

// HasTenantScopedQueues reports whether any queue queues.ts writes is
// @tenantScoped (#923).
func (o *ModuleOutput) HasTenantScopedQueues() bool {
	for _, q := range o.WrittenQueues() {
		if q.TenantScoped {
			return true
		}
	}
	return false
}

// LeftOutQueues are the queues queues.ts leaves out, each with why.
func (o *ModuleOutput) LeftOutQueues() []QueueInfo {
	var out []QueueInfo
	for _, q := range o.Queues {
		if q.Unsupported != "" {
			out = append(out, q)
		}
	}
	return out
}

// tsTemplateLiteral is s as a TypeScript template literal, which holds its
// newlines as they are. A queue's statement holds no backquote, backslash
// or `${`, since its identifiers are snake case; one that did is refused
// rather than written wrong.
func tsTemplateLiteral(s string) (string, error) {
	if strings.ContainsAny(s, "`\\") || strings.Contains(s, "${") {
		return "", fmt.Errorf("tsgen: the statement %q holds a character a template literal escapes", s)
	}
	return "`" + s + "`", nil
}
