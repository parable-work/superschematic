package rustgen

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/queueplan"
	"github.com/parable-work/superschematic/internal/generator/rustutil"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// The queues of a DB schema in Rust (D53, D65; docs/stack-model.md,
// section 8.8). The types crate carries each queue as data, in
// src/queues.rs, as the TypeScript types carry it in queues.ts: a constant
// per queue holding its descriptor as JSON, with its table, its arguments,
// the column each field of its message writes, and its statements on
// Postgres, which sqlutil.PostgresQueueStatements writes for the Go ORM
// and the TypeScript queue client too. The HTTP runtime's queue module
// parses it (QueueDefinition::parse) and runs it: an enqueue in the
// caller's transaction, and the claims a worker makes. The descriptor's
// members are those of the TypeScript QueueDefinition, so one parser's
// keys are the other's, and the crate depends on no runtime.

// QueuesFile is the file of a types crate that holds its queues.
const QueuesFile = "queues.rs"

// QueueInfo is a queue as queues.rs writes it.
type QueueInfo struct {
	// Name is the @queue class, the message's type, Fn its snake_case stem,
	// and Const the name of the constant queues.rs holds its descriptor in
	// (ORDER_PLACED_QUEUE).
	Name  string
	Fn    string
	Const string

	// DocLines are the lines of the class's comment.
	DocLines []string

	// Descriptor is the queue's descriptor as queues.rs holds it, in
	// JSON. Its members are the TypeScript QueueDefinition's.
	Descriptor QueueDescriptor

	// Literal is Descriptor as the Rust raw string literal the constant
	// holds. Empty for a queue queues.rs leaves out.
	Literal string

	// Unsupported says why queues.rs leaves the queue out: a field whose
	// value the Rust queue client cannot write and read back yet. Empty
	// for a queue it writes.
	Unsupported string

	// SQLiteUnsupported says why the descriptor has no statements on
	// SQLite in a database that lists the sqlite dialect, as queues.ts
	// says it. Empty otherwise.
	SQLiteUnsupported string

	// EnqueueFields are the fields of <Name>Enqueue when the message has
	// one or more Default<T, "now"> fields (D88), making those fields
	// Option<T> so a caller can leave them None for the database's clock.
	// Nil when no field declares Default<T, "now">.
	EnqueueFields []QueueEnqueueField
}

// QueueEnqueueField is one field of a queue's <Name>Enqueue struct.
type QueueEnqueueField struct {
	RustName    string
	RustType    string
	SerdeRename string
	SkipIf      string
	Doc         string
	UsesHashMap bool
	UsesBTree   bool
}

// QueueDescriptor is a queue's descriptor (D65): the members of the
// TypeScript QueueDefinition that tsgen's queues.ts writes, with their
// names, so the Rust queue client reads what the TypeScript one reads.
type QueueDescriptor struct {
	// Name is the @queue class.
	Name string `json:"name"`

	// Database is the DB service name (schema.Name), carried on the queue
	// descriptor so wakes key QUEUE_WAKES by "<database>/<queue>" (D145).
	Database string `json:"database,omitempty"`

	// Table is the queue's table, quoted for SQL where it must be.
	Table string `json:"table"`

	// TenantScoped reports whether the queue is @tenantScoped (#923).
	TenantScoped bool `json:"tenantScoped,omitempty"`

	// Retries, BackoffSeconds, MaxBackoffSeconds, LeaseSeconds and
	// RetainSeconds are the queue's arguments with their defaults
	// (registry.QueueSettingsOf).
	Retries           int `json:"retries"`
	BackoffSeconds    int `json:"backoffSeconds"`
	MaxBackoffSeconds int `json:"maxBackoffSeconds"`
	LeaseSeconds      int `json:"leaseSeconds"`
	RetainSeconds     int `json:"retainSeconds"`

	// Fields are the message's fields, in declaration order, the order a
	// claim returns their columns in.
	Fields []QueueField `json:"fields"`

	// Statements are the queue's statements on Postgres, the Go ORM's.
	Statements QueueStatements `json:"statements"`

	// SQLiteStatements are its statements on SQLite, for a database whose
	// DB service lists the sqlite dialect, as queues.ts carries them.
	SQLiteStatements *QueueStatements `json:"sqliteStatements,omitempty"`

	// SQLiteAtStatements are its statements on SQLite at a time each
	// takes (sqlutil.SQLiteQueueStatementsAt), which a Rust worker's drain
	// runs at the time its host gave it (D116), and no other client reads.
	SQLiteAtStatements *QueueStatements `json:"sqliteAtStatements,omitempty"`
}

// QueueField is a field of a queue's message and its column, as the
// shared plan classifies it for every language (queueplan.Field), whose
// JSON members are the TypeScript QueueDefinition's.
type QueueField = queueplan.Field

// QueueStatements are a queue's statements on Postgres
// (sqlutil.QueueStatements), by the names queues.ts gives them.
type QueueStatements struct {
	Insert string `json:"insert"`
	// DueIn is the due time of a message enqueued with a delay (D80): the
	// database's clock plus the seconds of its parameter, $1.
	DueIn string `json:"dueIn"`
	// Conflict ends an enqueue on a queue that keeps one ready message per
	// key (D80); other queues have none.
	Conflict string `json:"conflict,omitempty"`
	Expire   string `json:"expire"`
	Claim    string `json:"claim"`
	Complete string `json:"complete"`
	Fail     string `json:"fail"`
	Extend   string `json:"extend"`
	Release  string `json:"release"`
	Prune    string `json:"prune"`
	// Slot takes slot $1 of the locks a worker in drain mode holds while
	// it runs (D145), on Postgres alone.
	Slot string `json:"slot,omitempty"`
	// NextDue reads the seconds until the first ready message that waits
	// falls due (D145), on both Postgres and SQLite.
	NextDue string `json:"nextDue,omitempty"`
	// Due is SQLite's read of whether a message is due, which a claim
	// runs before it takes the write lock; Postgres has none.
	Due string `json:"due,omitempty"`
}

// queueStatements are s by the names queues.ts gives them.
func queueStatements(s sqlutil.QueueStatements) QueueStatements {
	return QueueStatements{
		Insert:   s.Insert,
		DueIn:    s.DueIn,
		Conflict: s.Conflict,
		Expire:   s.Expire,
		Claim:    s.Claim,
		Complete: s.Complete,
		Fail:     s.Fail,
		Extend:   s.Extend,
		Release:  s.Release,
		Prune:    s.Prune,
		Slot:     s.Slot,
		NextDue:  s.NextDue,
		Due:      s.Due,
	}
}

// JSON is the descriptor as queues.rs writes it: indented, with no HTML
// escapes, since its statements compare with `<=`.
func (d QueueDescriptor) JSON() ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(d); err != nil {
		return nil, fmt.Errorf("rustgen: encode the descriptor of queue %s: %w", d.Name, err)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// QueueConst is the name of the constant queues.rs holds the descriptor of
// the queue whose class is name in: ORDER_PLACED_QUEUE.
func QueueConst(name string) string {
	return strings.ToUpper(codegen.ToSnakeCase(name)) + "_QUEUE"
}

// RustQueues reads the queues of schema, sorted by name, each with what
// queues.rs writes or why it leaves the queue out. sqlite is whether the DB
// service lists the sqlite dialect, whose statements each descriptor then
// carries beside Postgres's (D53, amended).
func RustQueues(schema *ir.Schema, sqlite bool) ([]QueueInfo, error) {
	plans, err := queueplan.Plan(schema, sqlite)
	if err != nil {
		return nil, err
	}
	queues := make([]QueueInfo, 0, len(plans))
	for _, p := range plans {
		q := QueueInfo{
			Name:              p.Name,
			Fn:                codegen.ToSnakeCase(p.Name),
			Const:             QueueConst(p.Name),
			DocLines:          queueDocLines(p.Doc),
			Unsupported:       p.Unsupported,
			SQLiteUnsupported: p.SQLiteUnsupported,
			Descriptor: QueueDescriptor{
				Name:              p.Name,
				Database:          schema.Name,
				Table:             p.Table,
				TenantScoped:      p.TenantScoped,
				Retries:           p.Settings.Retries,
				BackoffSeconds:    p.Settings.BackoffSeconds,
				MaxBackoffSeconds: p.Settings.MaxBackoffSeconds,
				LeaseSeconds:      p.Settings.LeaseSeconds,
				RetainSeconds:     p.Settings.RetainSeconds,
				Fields:            p.Fields,
				Statements:        queueStatements(p.Statements),
			},
		}
		if p.SQLiteStatements != nil {
			statements := queueStatements(*p.SQLiteStatements)
			q.Descriptor.SQLiteStatements = &statements
			at := queueStatements(sqlutil.SQLiteQueueStatementsAt(p.Spec))
			q.Descriptor.SQLiteAtStatements = &at
		}
		if q.Unsupported == "" {
			text, err := q.Descriptor.JSON()
			if err != nil {
				return nil, err
			}
			q.Literal = rustutil.RawString(string(text))
		}
		queues = append(queues, q)
	}
	return queues, nil
}

// attachQueueEnqueueFields populates EnqueueFields on each written queue
// whose message has one or more Default<T, "now"> fields, deriving the
// Rust field types from the already-built types of the crate.
func attachQueueEnqueueFields(queues []QueueInfo, types []TypeInfo) {
	byName := make(map[string]TypeInfo, len(types))
	for _, t := range types {
		byName[t.Name] = t
	}
	for i := range queues {
		q := &queues[i]
		if q.Unsupported != "" {
			continue
		}
		defaultNow := map[string]bool{}
		for _, f := range q.Descriptor.Fields {
			if f.DefaultNow {
				defaultNow[f.Name] = true
			}
		}
		if len(defaultNow) == 0 {
			continue
		}
		ti, ok := byName[q.Name]
		if !ok {
			continue
		}
		fields := make([]QueueEnqueueField, 0, len(ti.Fields))
		for _, tf := range ti.Fields {
			ef := QueueEnqueueField{
				RustName:    tf.RustName,
				RustType:    tf.RustType,
				SerdeRename: tf.SerdeRename,
				Doc:         tf.Doc,
				UsesHashMap: tf.IsMap && !tf.OrderedKeys,
				UsesBTree:   tf.IsMap && tf.OrderedKeys,
			}
			switch {
			case defaultNow[tf.Name]:
				ef.RustType = "Option<" + tf.RustType + ">"
				ef.SkipIf = "Option::is_none"
			case !tf.Required && !tf.WriteNull:
				ef.SkipIf = "Option::is_none"
			case tf.SkipIfEmpty != "":
				ef.SkipIf = tf.SkipIfEmpty
			}
			fields = append(fields, ef)
		}
		q.EnqueueFields = fields
	}
}

// queueDocLines splits a comment into lines, or returns none for an empty
// one.
func queueDocLines(doc string) []string {
	doc = strings.TrimSpace(rustutil.DocText(doc))
	if doc == "" {
		return nil
	}
	var lines []string
	for _, line := range strings.Split(doc, "\n") {
		lines = append(lines, strings.TrimSpace(line))
	}
	return lines
}

// WrittenQueues are the queues queues.rs writes.
func (o *ModuleOutput) WrittenQueues() []QueueInfo {
	var out []QueueInfo
	for _, q := range o.Queues {
		if q.Unsupported == "" {
			out = append(out, q)
		}
	}
	return out
}

// QueuesOnSQLite reports whether a descriptor queues.rs writes carries
// its statements on SQLite.
func (o *ModuleOutput) QueuesOnSQLite() bool {
	for _, q := range o.WrittenQueues() {
		if q.Descriptor.SQLiteStatements != nil {
			return true
		}
	}
	return false
}

// LeftOutQueues are the queues queues.rs leaves out, each with why.
func (o *ModuleOutput) LeftOutQueues() []QueueInfo {
	var out []QueueInfo
	for _, q := range o.Queues {
		if q.Unsupported != "" {
			out = append(out, q)
		}
	}
	return out
}

// HasEnqueueTypes reports whether any written queue emits a <Name>Enqueue struct.
func (o *ModuleOutput) HasEnqueueTypes() bool {
	for _, q := range o.WrittenQueues() {
		if len(q.EnqueueFields) > 0 {
			return true
		}
	}
	return false
}

// QueuesUseHashMap reports whether any generated <Name>Enqueue struct holds a HashMap.
func (o *ModuleOutput) QueuesUseHashMap() bool {
	for _, q := range o.WrittenQueues() {
		for _, f := range q.EnqueueFields {
			if f.UsesHashMap {
				return true
			}
		}
	}
	return false
}

// QueuesUseBTreeMap reports whether any generated <Name>Enqueue struct holds a BTreeMap.
func (o *ModuleOutput) QueuesUseBTreeMap() bool {
	for _, q := range o.WrittenQueues() {
		for _, f := range q.EnqueueFields {
			if f.UsesBTree {
				return true
			}
		}
	}
	return false
}
