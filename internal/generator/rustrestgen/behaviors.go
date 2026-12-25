package rustrestgen

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/behaviortypes"
	"github.com/parable-work/superschematic/internal/generator/rustutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// The behavior operations of a Rust API (D103): the operations the loader
// adds for its @behaviorOperations sets, one per operation of each behavior
// a table of its database composes, on a field or by implements. The
// router mounts each as it mounts an authored operation, behind its route's
// controls and with its arguments decoded into its Args struct, and its
// handler runs it through the behaviors' core: src/behaviors.rs hands it to
// superschematic-rules-adapter, with the core of
// superschematic-rules-behaviors and the database's layout document, in a
// transaction of the database's pool. An operation of the table as a whole
// (D104: Pool's pick, Lease's expireHolder), routed with no key, runs as a
// command without a row through the adapter's run_table_operation. The
// namespace traits have no method for it, and the scaffold none. Rust has
// no ORM: the crate calls the adapter itself.
//
// Its behavior workers (@behaviorWorker, D103) run a table's behavior
// queues the same way: src/behaviors.rs opens each queue on a pool of the
// database, as a queue that its handler completes itself, and its handler
// runs each claimed message through the adapter on a transaction of the
// pool, as the worker, with the claim spent in the same commit: a deadline
// of the table's deadline queue through run_deadline, a write of its
// change queue through run_change. The worker's main hands each queue and
// its handler to the HTTP runtime's claim loop; the Workers trait and the
// scaffold have no method for it.

// The crates src/behaviors.rs runs the operations with, which the API
// crate depends on by path: they are unpublished, so a Rust server with
// behavior operations builds only in a checkout ([paths]
// rules_adapter_rust and rules_behaviors_rust).
const (
	RulesAdapterCrate   = "superschematic-rules-adapter"
	RulesBehaviorsCrate = "superschematic-rules-behaviors"
)

// RulesSerdeVersion is the serde crate src/behaviors.rs bounds its
// generic arguments with, the version the adapter takes.
const RulesSerdeVersion = "1.0.228"

// BehaviorInfo is the behavior operation an endpoint runs (D103):
// ir.BehaviorOperation as the router's handler names it.
type BehaviorInfo struct {
	// Database is the DB service whose table the operation runs on, the
	// API's database, and Type the table's type name.
	Database string
	Type     string

	// Use is the use's id, the field the behavior is on; Behavior the
	// use's registered behavior name; Operation the operation's name in
	// the behavior's declaration.
	Use       string
	Behavior  string
	Operation string

	// KeyField is the Args field of the row's key, the route's path
	// parameter; empty for an operation of the table as a whole.
	KeyField string

	// Table is true for an operation of the table as a whole (D104), a
	// declaration's scope schema: its route names no row, and its handler
	// runs it as a command without a row (behaviors::run_table_operation).
	Table bool

	// View is true for a use's view, what its behavior computes at a read
	// (#713, #1008): its route takes the row's key alone and its handler
	// runs behaviors::run_view.
	View bool

	// Writes is the declaration's writes: the operation changes stored
	// state.
	Writes bool

	// Permissions are the permissions the use's config names, which the
	// core checks for the moves that name them.
	Permissions []string

	// Preconditions reports whether the operation's input carries the
	// caller's preconditions (D16, D104): on a table one of whose uses'
	// behaviors takes one, the loader gives every behavior operation's
	// input the member PreconditionsMember, of the table's
	// <Table>Preconditions type, each use's entry by its use id. The
	// handler takes it out of the input's JSON and hands it to the core
	// with the command, as the adapter's run_operation_with takes it.
	Preconditions bool

	// TellsMentions is an operation that writes the documents of a table
	// with @mentions (#1348): its answer has, beside what the behavior
	// declares, whom it added to the people they mention who may not read
	// the row (mentionsUnread), read in its transaction. AddsMentions is
	// one whose output type does not declare the member, which the handler
	// then answers around it (MentionsTold).
	TellsMentions bool
	AddsMentions  bool
}

// mentionsUnread is the member of such an answer that names them.
const mentionsUnread = "mentionsUnread"

// tellsMentions reports whether op, on the table td, writes documents that
// tell the people they mention (#1348).
func tellsMentions(td *ir.TypeDef, op *BehaviorInfo) bool {
	return td != nil && td.Mentions != nil && op.Behavior == "Collaborative" && (op.Operation == "applyUpdate" || op.Operation == "editDocument")
}

func databaseType(databases map[string]*ir.Schema, op *BehaviorInfo) *ir.TypeDef {
	if db := databases[op.Database]; db != nil {
		return db.Types[op.Type]
	}
	return nil
}

// AnswerType is the Rust type the handler of a behavior operation reads its
// answer as: its output's, or that and whom it mentioned.
func (e EndpointInfo) AnswerType() string {
	if e.Behavior != nil && e.Behavior.AddsMentions {
		return "crate::runtime::share::MentionsTold<" + e.OutputRustType + ">"
	}
	return e.OutputRustType
}

// MentionOperations are the mounted operations whose answers tell whom they
// mentioned (#1348), each once.
func (o *APIOutput) MentionOperations() []BehaviorInfo {
	var out []BehaviorInfo
	for _, endpoint := range o.Endpoints {
		b := endpoint.Behavior
		if b != nil && b.TellsMentions && !slices.ContainsFunc(out, func(s BehaviorInfo) bool {
			return s.Type == b.Type && s.Use == b.Use && s.Operation == b.Operation
		}) {
			out = append(out, *b)
		}
	}
	return out
}

// PreconditionsMember is the member of a behavior operation's input that
// carries the caller's preconditions (D16, D104), a body member rather
// than a header, as every server and SDK reads it: the loader adds it to
// every behavior operation's input on a table one of whose uses' behaviors
// takes a precondition, typed <Table>Preconditions, and refuses a
// parameter of the name there.
const PreconditionsMember = "preconditions"

// DepsBehaviors is what the API crate runs its behavior operations with,
// which the dispatch layer sets in its Deps (D103): the layout document
// of its database's tables whose fields are behaviors
// (internal/generator/behaviorlayout, indented as the Go ORM's RulesLayout
// holds it), which src/behaviors.rs embeds, and the directories, relative
// to the API crate's, of superschematic-rules-adapter and
// superschematic-rules-behaviors, which its Cargo.toml depends on. When
// the database's tables compose a behavior a class or an extension
// declares with the Rust crate that runs it (D103's step 5), ProjectCrate
// names the project's rules crate the build writes for the database
// (internal/generator/rulescore) and ProjectCratePath its directory,
// relative to the API crate's: the crate depends on it, and its core is
// that crate's core().
type DepsBehaviors struct {
	Layout           string
	AdapterPath      string
	BehaviorsPath    string
	ProjectCrate     string
	ProjectCratePath string
}

// behaviorInfo is the behavior operation endpoint runs, nil for an
// authored one. info must hold its path arguments (builder.params): the
// key is one of them.
func behaviorInfo(endpoint apigen.EndpointInfo, info EndpointInfo) (*BehaviorInfo, error) {
	op := endpoint.BehaviorOperation()
	if op == nil {
		return nil, nil
	}
	b := &BehaviorInfo{
		Database:    op.Database,
		Type:        op.Type,
		Use:         op.Use,
		Behavior:    op.Behavior,
		Operation:   op.Operation,
		Writes:      op.Writes,
		Table:       op.Table,
		View:        op.View,
		Permissions: op.Permissions,
	}
	if op.Table {
		// A command without a row (D104): its route names none, and its
		// input presents no preconditions, a row's.
		if len(info.PathArgs) > 0 || len(info.BodyArgs) > 0 || len(info.QueryArgs) > 0 || info.Page != nil {
			return nil, fmt.Errorf("rustrestgen: operation %s.%s runs %s's %s %s on the table as a whole (D104), whose argument is its input alone", endpoint.Namespace, endpoint.Name, op.Type, op.Use, op.Operation)
		}
		return b, nil
	}
	for _, arg := range info.PathArgs {
		if arg.Name == op.Key {
			b.KeyField = arg.Field
		}
	}
	for _, field := range endpoint.InputTypeFields {
		if field.Name == PreconditionsMember && field.Type == op.Type+"Preconditions" {
			b.Preconditions = true
		}
	}
	if b.KeyField == "" {
		return nil, fmt.Errorf("rustrestgen: operation %s.%s runs %s's %s %s (D103), and its route has no path parameter %s, the key of %s", endpoint.Namespace, endpoint.Name, op.Type, op.Use, op.Operation, op.Key, op.Type)
	}
	if len(info.BodyArgs) > 0 || len(info.QueryArgs) > 0 || info.Page != nil {
		return nil, fmt.Errorf("rustrestgen: operation %s.%s runs %s's %s %s (D103), whose arguments are its key and its input alone", endpoint.Namespace, endpoint.Name, op.Type, op.Use, op.Operation)
	}
	return b, nil
}

// HasBehaviorOperations reports whether the router mounts a behavior
// operation (D103): the crate then has src/behaviors.rs, Implementations
// holds the Behaviors its handlers run on, and the crate depends on the
// adapter and the behaviors' crate.
func (o *APIOutput) HasBehaviorOperations() bool {
	for _, endpoint := range o.Endpoints {
		if endpoint.Behavior != nil {
			return true
		}
	}
	return false
}

// HasTableBehaviorOperations reports whether the router mounts a behavior
// operation of a table as a whole (D104): src/behaviors.rs then has
// run_table_operation, which that operation's handler calls.
func (o *APIOutput) HasTableBehaviorOperations() bool {
	for _, endpoint := range o.Endpoints {
		if endpoint.Behavior != nil && endpoint.Behavior.Table {
			return true
		}
	}
	return false
}

// HasViewBehaviorOperations reports whether the router mounts a use's
// view, what its behavior computes at a read (#713, #1008):
// src/behaviors.rs then has run_view, which that operation's handler calls.
func (o *APIOutput) HasViewBehaviorOperations() bool {
	for _, endpoint := range o.Endpoints {
		if endpoint.Behavior != nil && endpoint.Behavior.View {
			return true
		}
	}
	return false
}

// HasBehaviorPreconditions reports whether a behavior operation the router
// mounts takes the caller's preconditions in its input (D16, D104):
// src/behaviors.rs then has run_operation_with_preconditions, which that
// operation's handler calls.
func (o *APIOutput) HasBehaviorPreconditions() bool {
	for _, endpoint := range o.Endpoints {
		if endpoint.Behavior != nil && endpoint.Behavior.Preconditions {
			return true
		}
	}
	return false
}

// HasBehaviors reports whether the crate runs anything through the
// behaviors' core (D103), a behavior operation or a behavior worker: it
// then has src/behaviors.rs and depends on the adapter and the behaviors'
// crate.
func (o *APIOutput) HasBehaviors() bool {
	return o.HasBehaviorOperations() || len(o.BehaviorWorkers) > 0
}

// ImplementedEndpoints are the mounted operations an implementation
// serves: every one but the behavior operations, which the router hands to
// the behaviors' core (D103).
func (o *APIOutput) ImplementedEndpoints() []EndpointInfo {
	return implemented(o.Endpoints)
}

// implemented is endpoints without the behavior operations and the table
// operations (D106), which the router serves itself.
func implemented(endpoints []EndpointInfo) []EndpointInfo {
	var out []EndpointInfo
	for _, endpoint := range endpoints {
		if !endpoint.RouterServed() {
			out = append(out, endpoint)
		}
	}
	return out
}

// BehaviorsHeld reports whether the behavior operations run on a database
// whose rows keep to a caller (D156, D181), one with an @audience table or
// grants: each then checks, before the core runs, that the request's caller
// may write the row, or for an operation that writes nothing see it, through
// the repositories of the database's Rust types, as their update_one and
// operation do, and answers a row out of reach as the core's not_found of a
// row no live row holds. The crate then depends on those types'
// repositories (HasDatabaseTypes).
func (o *APIOutput) BehaviorsHeld() bool {
	return o.HasBehaviorOperations() && o.heldDatabases[o.BehaviorDatabase()]
}

// BehaviorLevels reports whether a table whose behavior operations the
// router mounts has an @audience that says more of a write than who may
// write the row: levels (#1324), of which each operation needs one, or a
// parent it inherits from, which a change Revisions proposes may move it
// under. Each operation is then held to its level, and a proposal to what an
// update of its fields would ask.
func (o *APIOutput) BehaviorLevels() bool {
	if !o.BehaviorsHeld() {
		return false
	}
	db := o.databases[o.BehaviorDatabase()]
	if db == nil {
		return false
	}
	for _, name := range o.BehaviorTypes() {
		td := db.Types[name]
		if td == nil || td.Audience == nil {
			continue
		}
		if len(td.Audience.Levels) > 0 {
			return true
		}
		if td.Audience.InheritFrom != "" && slices.ContainsFunc(td.TableBehaviors(), func(ref ir.BehaviorRef) bool { return ref.Name == "Revisions" }) {
			return true
		}
	}
	return false
}

// BehaviorSignals reports whether the behavior operations publish the
// signals their units send (D77's primitive 2) to the API's subscription
// hub once their transaction commits (#1169), as a TypeScript server's
// repositories hand theirs to behaviorSignalHook: they run on a database a
// table of which composes a behavior that declares signals
// (registry.EmitsSignals), and the API serves streams, whose hub
// the router hands its Behaviors (publishing_to), on a Postgres pool or a
// SQLite file alike.
func (o *APIOutput) BehaviorSignals() bool {
	if !o.HasBehaviorOperations() || !o.HasSubscribableEndpoints() {
		return false
	}
	db := o.databases[o.BehaviorDatabase()]
	if db == nil {
		return false
	}
	for _, td := range db.Types {
		for _, ref := range td.TableBehaviors() {
			if registry.EmitsSignals(ref.Name) {
				return true
			}
		}
	}
	return false
}

// BehaviorDatabase is the DB service the behavior operations and the
// behavior workers run on, the API's database; empty without one.
func (o *APIOutput) BehaviorDatabase() string {
	for _, endpoint := range o.Endpoints {
		if endpoint.Behavior != nil {
			return endpoint.Behavior.Database
		}
	}
	if len(o.BehaviorWorkers) > 0 && o.Deps != nil {
		return o.Deps.Database
	}
	return ""
}

// BehaviorTypes are the tables whose behavior operations the router
// mounts, in the order it mounts them, each once.
func (o *APIOutput) BehaviorTypes() []string {
	var types []string
	for _, endpoint := range o.Endpoints {
		if endpoint.Behavior != nil && !slices.Contains(types, endpoint.Behavior.Type) {
			types = append(types, endpoint.Behavior.Type)
		}
	}
	return types
}

// behaviorUse names the first use whose operations the router mounts, as
// a refusal names it: the table, the field or the behavior it implements,
// and the behavior (Order's status, a Workflow; Ticket's Timers, which it
// implements), among others when there are more. Without operations it
// names the first behavior worker and its table.
func (o *APIOutput) behaviorUse() string {
	var first *BehaviorInfo
	more := false
	for _, endpoint := range o.Endpoints {
		b := endpoint.Behavior
		switch {
		case b == nil:
		case first == nil:
			first = b
		case b.Type != first.Type || b.Use != first.Use:
			more = true
		}
	}
	if first == nil {
		if len(o.BehaviorWorkers) == 0 {
			return ""
		}
		w := o.BehaviorWorkers[0]
		return w.Behavior.Table + "'s behaviors, which its @behaviorWorker " + w.Name + " runs"
	}
	use := first.Type + "'s " + first.Use + ", " + behaviortypes.An(first.Behavior)
	if first.Use == first.Behavior {
		// A use the table implements is the behavior's own (D103).
		use = first.Type + "'s " + first.Behavior + ", which it implements"
	}
	if more {
		use += ", among others"
	}
	return use
}

// behaviorWork says what the crate runs through the behaviors' core, as a
// refusal says it: the behavior operations of a use, or a behavior
// worker's table.
func (o *APIOutput) behaviorWork() string {
	if o.HasBehaviorOperations() {
		return "serves the behavior operations of " + o.behaviorUse()
	}
	return "runs " + o.behaviorUse()
}

// RulesCore is the Rust expression src/behaviors.rs builds its core with,
// once per process (D103's step 5): the stock core,
// superschematic_rules_behaviors::core, or the project's rules crate's
// core() when the Deps name one; and, when the layout holds the
// declarations of declarative behaviors the tables compose, that core with
// them, the stock one's through superschematic_rules_behaviors::
// core_declaring. A declaration the core refuses is a defect of the build,
// which wrote the layout.
func (o *APIOutput) RulesCore() string {
	base := "superschematic_rules_behaviors::core"
	if b := o.behaviorsDeps(); b != nil && b.ProjectCrate != "" {
		base = strings.ReplaceAll(b.ProjectCrate, "-", "_") + "::core"
	}
	if !o.LayoutDeclares() {
		return base
	}
	const refused = `panic!("the behaviors' layout, RULES_LAYOUT, declares a behavior the core refuses: {reason}")`
	if base == "superschematic_rules_behaviors::core" {
		return "|| {\n        superschematic_rules_behaviors::core_declaring(&layout().declarations)\n            .unwrap_or_else(|reason| " + refused + ")\n    }"
	}
	return "|| {\n        let mut core = " + base + "();\n        let declared = superschematic_rules_behaviors::declaratives(&layout().declarations)\n            .unwrap_or_else(|reason| " + refused + ");\n        for behavior in declared {\n            core.push(behavior);\n        }\n        core\n    }"
}

// RulesCoreCrate is the crate RulesCore's core comes from, as
// src/behaviors.rs's docs name it.
func (o *APIOutput) RulesCoreCrate() string {
	if b := o.behaviorsDeps(); b != nil && b.ProjectCrate != "" {
		return b.ProjectCrate + ", the project's rules crate,"
	}
	return RulesBehaviorsCrate
}

// LayoutDeclares reports whether the layout holds the declarations of
// declarative behaviors (D103's step 5), which the core is built with.
func (o *APIOutput) LayoutDeclares() bool {
	b := o.behaviorsDeps()
	if b == nil || b.Layout == "" {
		return false
	}
	var layout struct {
		Declarations []json.RawMessage `json:"declarations"`
	}
	return json.Unmarshal([]byte(b.Layout), &layout) == nil && len(layout.Declarations) > 0
}

func (o *APIOutput) behaviorsDeps() *DepsBehaviors {
	if o.Deps == nil {
		return nil
	}
	return o.Deps.Behaviors
}

// RulesLayout is the layout document as the Rust raw string literal
// src/behaviors.rs's RULES_LAYOUT is.
func (o *APIOutput) RulesLayout() string {
	if o.Deps == nil || o.Deps.Behaviors == nil {
		return `""`
	}
	return rustutil.RawString(strings.TrimSuffix(o.Deps.Behaviors.Layout, "\n"))
}

// BehaviorUses are src/behaviors.rs's use declarations of the adapter's
// items, the HTTP runtime's and, for its behavior workers, the database's
// Rust types', in the order rustfmt sorts them: what its behavior
// operations name, and what its behavior workers name.
func (o *APIOutput) BehaviorUses() []string {
	adapter := []string{"postgres", "Core", "Host", "Layout"}
	if o.HasBehaviorCaller() {
		adapter = append(adapter, "Caller")
	}
	// The host's wake of the behavior workers' queues (D145, D151).
	runtime := []string{"wake"}
	var types []string
	if o.HasBehaviorOperations() {
		// The caller carries its authenticator's assurance (D200).
		adapter = append(adapter, "Assurance", "Error", "Refusal")
		runtime = append(runtime, "ApiError", "RequestContext")
	}
	if o.BehaviorMatcher() {
		// The caller holds what the authenticator's own rule grants (D103).
		runtime = append(runtime, "matched_permissions", "Authenticator")
	}
	if o.HasBehaviorPreconditions() || o.HasTableBehaviorOperations() || o.HasBehaviorBatches() || len(o.BehaviorStamps()) > 0 || o.BehaviorsHeld() && o.BehaviorCreates() || o.HasWorkerStamps() {
		adapter = append(adapter, "ExecuteOptions")
	}
	if len(o.BehaviorWorkers) > 0 {
		adapter = append(adapter, "Claim")
		if o.HasDeadlineQueues() {
			adapter = append(adapter, "Deadline", "DeadlineRun")
		}
		if o.HasChangeQueues() {
			adapter = append(adapter, "TableChange")
		}
		// EventRun's operation answers the adapter's Error (D104).
		if o.HasUserEvents() && !o.HasBehaviorOperations() {
			adapter = append(adapter, "Error", "Refusal")
		}
		runtime = append(runtime, "BoxError")
		for _, w := range o.BehaviorWorkers {
			for _, q := range w.BehaviorQueues {
				types = append(types, q.Queue, q.Const)
			}
		}
	}
	postgresItems := []string{"Pool"}
	if o.EmitsEvents() {
		// EventRun or event dispatch holds a transaction of the pool (D104).
		postgresItems = append(postgresItems, "tokio_postgres")
	}
	if o.HasBehaviorBatches() && !o.BehaviorsHeld() {
		postgresItems = append(postgresItems, "deadpool_postgres")
	}
	if o.BehaviorsHeld() {
		// reach opens the database's repositories on the operation's
		// transaction of the pool (D156, D181).
		postgresItems = append(postgresItems, "deadpool_postgres")
		runtime = append(runtime, "orm")
	} else if o.HasTenancy && (o.HasBehaviorOperations() || len(o.BehaviorWorkers) > 0) || len(o.BehaviorStamps()) > 0 {
		// apply_tenant_local sets Postgres transaction-local tenant
		// settings (#923); audit_user is the user an operation stamps
		// (D103).
		runtime = append(runtime, "orm")
	}
	pool := rustutil.UseLine(o.RuntimeCrateIdent+"::postgres", postgresItems)
	uses := []string{
		rustutil.UseLine(strings.ReplaceAll(RulesAdapterCrate, "-", "_"), adapter),
		pool,
	}
	if o.HasNotifierEvents() {
		uses = append(uses, "use "+o.RuntimeCrateIdent+"::orm::notify::Notifier;")
	}
	if len(o.BehaviorWorkers) > 0 {
		uses = append(uses,
			"use "+o.RuntimeCrateIdent+"::queue::{PostgresQueue, QueueDefinition};",
			"use "+o.RuntimeCrateIdent+"::worker::{Claimed, SelfCompleting};",
		)
	}
	if o.HasBehaviorBatches() {
		uses = append(uses, rustutil.UseLine(o.RuntimeCrateIdent+"::batch", []string{"database_busy", "ended", "run_on_pool", "Batch", "BatchResult", "BatchRows"}))
	}
	if o.BehaviorSignals() {
		// The signals a committed operation sent go to the API's hub
		// (#1169).
		uses = append(uses, rustutil.UseLine(o.RuntimeCrateIdent+"::subscribe", []string{"publish_behavior_signals", "BehaviorSignal", "SubscriptionHub"}))
	}
	if len(runtime) > 0 {
		uses = append(uses, rustutil.UseLine(o.RuntimeCrateIdent, runtime))
	}
	slices.SortFunc(uses, compareUses)
	if len(types) > 0 {
		// The crate's own, in a group of their own after the crates', the
		// types before the constants, as rustfmt orders them.
		slices.SortFunc(types, func(a, b string) int {
			if ca, cb := a == strings.ToUpper(a), b == strings.ToUpper(b); ca != cb {
				if ca {
					return 1
				}
				return -1
			}
			return strings.Compare(a, b)
		})
		uses = append(uses, "\n"+bracedUse("crate::"+DatabaseTypesModule, types))
	}
	return uses
}

// bracedUse is the use declaration of items of path in their order, as
// rustfmt lays it out: one item bare; a braced list on the use's line up to
// 98 columns; else, on lines of their own and indented, every item on one
// row when that row fits in 100 columns, or rows of items up to 99 columns
// (rustfmt keeps a column for the separator of a row that is not the list's
// only one).
func bracedUse(path string, items []string) string {
	if len(items) == 1 {
		return "use " + path + "::" + items[0] + ";"
	}
	if line := "use " + path + "::{" + strings.Join(items, ", ") + "};"; len(line) <= 98 {
		return line
	}
	var b strings.Builder
	b.WriteString("use " + path + "::{\n")
	if one := strings.Join(items, ", ") + ","; 4+len(one) <= 100 {
		b.WriteString("    " + one + "\n};")
		return b.String()
	}
	row := ""
	for _, item := range items {
		next := item + ","
		if row != "" && 4+len(row)+1+len(next) > 99 {
			b.WriteString("    " + row + "\n")
			row = ""
		}
		if row != "" {
			row += " "
		}
		row += next
	}
	b.WriteString("    " + row + "\n};")
	return b.String()
}

// BehaviorWorkerCaller is the body of a behavior worker's caller function:
// the worker's subject and the permissions its decorator grants (D103).
func (w WorkerInfo) BehaviorWorkerCaller() string {
	permissions := "Vec::<String>::new()"
	if len(w.Behavior.Permissions) > 0 {
		quoted := make([]string, len(w.Behavior.Permissions))
		for i, p := range w.Behavior.Permissions {
			quoted[i] = rustString(p)
		}
		permissions = "[" + strings.Join(quoted, ", ") + "]"
	}
	return rustCall("    ", "Caller::new", []string{rustString(w.Behavior.Subject), permissions}, "")
}

// RunDeadlineCall is the handler's call of the adapter's run_deadline for
// the worker's table, as rustfmt lays it out.
// With now, the table's updatedAt column (APIOutput.WorkerNowColumn), it
// calls run_deadline_with, the row's write stamped from the database's
// clock.
func (w WorkerInfo) RunDeadlineCall(now string) string {
	fn, args := stampedRun("postgres::run_deadline", []string{"&host", "&*tx", rustString(w.Behavior.Table), "&deadline", w.CallerFunc() + "()", "Some(&claim)"}, now)
	return rustCall("    ", "let run = "+fn, args, ".await?;")
}

// stampedRun is the adapter's run fn with args, or, with now, a column
// the run stamps from the database's clock, its _with twin handed
// `now_stamped(now)`.
func stampedRun(fn string, args []string, now string) (string, []string) {
	if now == "" {
		return fn, args
	}
	return fn + "_with", append(args, "&now_stamped("+rustString(now)+")")
}

// RunChangeCall is the handler's call of the adapter's run_change for the
// worker's table, as rustfmt lays it out.
// With now it calls run_change_with, as RunDeadlineCall says.
func (w WorkerInfo) RunChangeCall(now string) string {
	fn, args := stampedRun("postgres::run_change", []string{"&host", "&*tx", rustString(w.Behavior.Table), "&change", w.CallerFunc() + "()", "Some(&claim)"}, now)
	return rustCall("    ", "let run = "+fn, args, ".await?;")
}

// ModuleDoc is the paragraph of src/behaviors.rs's module doc that says
// what the behavior worker runs and how (D103), its lines of "//! " text
// wrapped at 80 columns: the table's deadlines and the writes of its rows
// its behaviors hear, each queue's function and handler, which its main
// hands to the HTTP runtime's claim loop.
func (w WorkerInfo) ModuleDoc(schemaName, database string) string {
	var runs, queues, handlers []string
	for _, q := range w.BehaviorQueues {
		queues = append(queues, q.Queue)
		handlers = append(handlers, "`"+q.Func+"` with `"+q.Handler+"`")
		switch {
		case q.Changes():
			runs = append(runs, "the writes of its rows "+w.hearers()+" hear")
		case q.Events():
			runs = append(runs, "the events "+w.emitters()+" about its rows")
		default:
			runs = append(runs, "its deadlines")
		}
	}
	queue := "queue " + queues[0]
	if len(queues) > 1 {
		queue = "queues " + andList(queues)
	}
	handler := "the handler"
	if len(handlers) > 1 {
		handler = "the handlers"
	}
	if w.Behavior.EventQueue != "" {
		// An emitting table's events reach the project's Workers (D104).
		text := fmt.Sprintf("The behavior worker %s of %s (D103, D104): %s's behavior queues, %s, each message claimed from %s's %s as it falls due and run on a transaction of the pool, as the worker, its message completed in the same commit: a deadline or a change through the behaviors' core by superschematic-rules-adapter, and an event handed to the Workers method of its use and kind, %s, which the implementation writes. Its main runs %s as %s in the HTTP runtime's claim loop.",
			w.Name, schemaName, w.Behavior.Table, andList(runs), database, queue, andList(w.eventMethods()), andList(handlers), handler)
		return docLines("//!", text, 80)
	}
	text := fmt.Sprintf("The behavior worker %s of %s (D103): %s's behavior queues, %s, each message claimed from %s's %s as it falls due and run through the behaviors' core by superschematic-rules-adapter on a transaction of the pool, as the worker, its message completed in the same commit. Its main runs %s as %s in the HTTP runtime's claim loop; no implementation method serves it.",
		w.Name, schemaName, w.Behavior.Table, andList(runs), database, queue, andList(handlers), handler)
	return docLines("//!", text, 80)
}

// eventMethods are the Workers methods the worker's events go to, each in
// backticks (D104).
func (w WorkerInfo) eventMethods() []string {
	var methods []string
	for _, h := range w.EventHandlers() {
		methods = append(methods, "`"+h.Fn+"`")
	}
	return methods
}

// emitters names whose behaviors emit the events of the worker's table,
// with the verb (D104): its uses' behaviors that declare events, each once
// ("Schedules emits", "Schedules and Pool emit").
func (w WorkerInfo) emitters() string {
	var behaviors []string
	if w.Behavior != nil {
		for _, event := range w.Behavior.Events {
			if !slices.Contains(behaviors, event.Behavior) {
				behaviors = append(behaviors, event.Behavior)
			}
		}
	}
	switch len(behaviors) {
	case 0:
		return "its behaviors emit"
	case 1:
		return behaviors[0] + " emits"
	}
	return andList(behaviors) + " emit"
}

// hearers names whose behaviors hear the writes of the worker's table:
// its own ("its behaviors"), the tables' that listen through a relation of
// it ("Project's behaviors"), or both ("its behaviors and Project's").
func (w WorkerInfo) hearers() string {
	var listening []string
	for _, table := range w.Behavior.HeardBy {
		listening = append(listening, table+"'s")
	}
	switch {
	case len(listening) == 0:
		return "its behaviors"
	case len(w.Behavior.Hearing) == 0:
		return andList(listening) + " behaviors"
	}
	return "its behaviors and " + andList(listening)
}

// andList joins words as a sentence lists them: "a", "a and b", "a, b and
// c".
func andList(words []string) string {
	if len(words) < 2 {
		return strings.Join(words, "")
	}
	return strings.Join(words[:len(words)-1], ", ") + " and " + words[len(words)-1]
}

// docLines wraps text into lines of prefix and words, each at most width
// columns unless one word is longer.
func docLines(prefix, text string, width int) string {
	var lines []string
	line := prefix
	for _, word := range strings.Fields(text) {
		if len(line)+1+len(word) > width && line != prefix {
			lines = append(lines, line)
			line = prefix
		}
		line += " " + word
	}
	return strings.Join(append(lines, line), "\n")
}

// HasDeadlineQueues reports whether a behavior worker runs a table's
// deadline queue, whose messages src/behaviors.rs reads with deadline_of.
func (o *APIOutput) HasDeadlineQueues() bool {
	return o.hasQueueOfKind(ir.BehaviorQueueDeadlines)
}

// HasChangeQueues reports whether a behavior worker runs a table's change
// queue, whose messages src/behaviors.rs reads with change_of (D103).
func (o *APIOutput) HasChangeQueues() bool {
	return o.hasQueueOfKind(ir.BehaviorQueueChanges)
}

// FuncSignature is the signature of the function that opens the queue,
// through its opening brace.
func (q BehaviorQueue) FuncSignature() string {
	return rustFn("", "pub fn "+q.Func, []string{"pool: &Pool"}, "Result<SelfCompleting<PostgresQueue<"+q.Queue+">>, BoxError>")
}

// HandlerSignature is the signature of the function that runs a message
// claimed from the queue, through its opening brace.
func (q BehaviorQueue) HandlerSignature() string {
	return rustFn("", "pub async fn "+q.Handler, []string{"pool: &Pool", "claimed: Claimed<" + q.Queue + ">"}, "Result<(), BoxError>")
}

// rustCall is a call of fn with args, indented by indent, as rustfmt lays
// it out: on one line when its arguments take 60 columns at most
// (fn_call_width) and the line 100, each argument on a line of its own
// otherwise. A tail that is a method call (".await?;") follows on a line
// of its own after a call laid out so, and on the call's line after one
// that fits; any other tail follows the call.
func rustCall(indent, fn string, args []string, tail string) string {
	joined := strings.Join(args, ", ")
	line := indent + fn + "(" + joined + ")" + tail
	if len(joined) <= 60 && len(line) <= 100 {
		return line
	}
	var b strings.Builder
	b.WriteString(indent + fn + "(\n")
	for _, arg := range args {
		b.WriteString(indent + "    " + arg + ",\n")
	}
	b.WriteString(indent + ")")
	if strings.HasPrefix(tail, ".") {
		b.WriteString("\n" + indent + tail)
	} else {
		b.WriteString(tail)
	}
	return b.String()
}

// BehaviorCall is the handler's call of the behavior operation the
// endpoint runs, as rustfmt lays it out: behaviors::run_operation with the
// router's Behaviors, the request's context, the table, the row's key from
// its Args, the use, the operation and its input, or, for an operation
// whose parameters declare no property, the empty object the Go and
// TypeScript servers send. An operation whose input carries the caller's
// preconditions calls behaviors::run_operation_with_preconditions, which
// takes them out of it (D16, D104); one of the table as a whole calls
// behaviors::run_table_operation, with no key (D104).
func (e EndpointInfo) BehaviorCall() string {
	b := e.Behavior
	const indent = "    "
	if b.View {
		args := []string{
			"&state.implementations.behaviors",
			"&ctx",
			rustString(b.Type),
			"&args." + b.KeyField,
			rustString(b.Use),
		}
		head := indent + "let result: Result<" + e.OutputRustType + ", ApiError> = behaviors::run_view("
		return head + "\n" + indent + indent + strings.Join(args, ",\n"+indent+indent) + ",\n" + indent + ")\n" + indent + ".await;"
	}
	params := "&Value::Object(Default::default())"
	if e.Input != nil {
		params = "&args.input"
	}
	run := "run_operation"
	if b.Preconditions {
		run = "run_operation_with_preconditions"
	}
	args := []string{
		"&state.implementations.behaviors",
		"&ctx",
		rustString(b.Type),
		"&args." + b.KeyField,
		rustString(b.Use),
		rustString(b.Operation),
		params,
	}
	if b.Table {
		run = "run_table_operation"
		args = slices.Delete(args, 3, 4)
	}
	head := indent + "let result: Result<" + e.AnswerType() + ", ApiError> = behaviors::" + run + "("
	return head + "\n" + indent + indent + strings.Join(args, ",\n"+indent+indent) + ",\n" + indent + ")\n" + indent + ".await;"
}

// checkBehaviorDeps refuses Deps that cannot run the crate's behavior
// operations or its behavior workers: none, or none naming the database's
// layout and the crates.
func (o *APIOutput) checkBehaviorDeps(deps *DepsInfo) error {
	if !o.HasBehaviors() {
		return nil
	}
	db := o.BehaviorDatabase()
	if db == "" && deps != nil {
		db = deps.Database
	}
	if deps == nil || deps.Behaviors == nil {
		return fmt.Errorf("rustrestgen: %s %s (D103), which run through %s and %s on the layout of %s's tables, and its Deps names neither", o.SchemaName, o.behaviorWork(), RulesAdapterCrate, RulesBehaviorsCrate, db)
	}
	if deps.Database != db {
		return fmt.Errorf("rustrestgen: %s %s (D103), on tables of %s, which run on its Deps' pool, and its Deps holds a pool of %q", o.SchemaName, o.behaviorWork(), db, deps.Database)
	}
	if deps.Behaviors.Layout == "" || deps.Behaviors.AdapterPath == "" || deps.Behaviors.BehaviorsPath == "" {
		return fmt.Errorf("rustrestgen: %s %s (D103), and its Deps lacks the layout of %s's tables or the paths of %s and %s", o.SchemaName, o.behaviorWork(), db, RulesAdapterCrate, RulesBehaviorsCrate)
	}
	if o.BehaviorsHeld() && deps.DatabaseTypesCrate == "" {
		// The reach of a row is checked through the database's
		// repositories, which a crate that names none would leave unchecked.
		return fmt.Errorf("rustrestgen: %s %s (D103) on rows of %s that keep to a caller (D156), whose reach each operation checks through the repositories of %s's Rust types, and its Deps names no Rust types of %s (D181)", o.SchemaName, o.behaviorWork(), db, db, db)
	}
	return nil
}

// The behaviors of a Rust API on a SQLite file (D116): Deps.db is the
// file, so src/behaviors.rs is written from a template of its own. Its
// behavior operations run through the adapter's sqlite module in a
// transaction of the file's writing connection. It holds each
// @behaviorWorker as a worker a host drains, the HTTP runtime's
// SqliteWorker, which <stem>_worker builds from the table's behavior
// queues, deadlines first, each with the handler that runs a claimed
// message through the adapter's sqlite module in the unit the drain runs
// it in, at the time the drain was given, the message spent in that unit.
// The worker's main runs the runtime's loop over its drain, and a host
// with no runtime calls the drain itself.

// BehaviorsTemplate is the template src/behaviors.rs is written from: the
// behaviors on a Postgres pool, or, for a database on a SQLite file, on
// its writing connection and as workers a host drains (D116).
func (o *APIOutput) BehaviorsTemplate() string {
	if o.Deps != nil && o.Deps.SQLite {
		return "behaviors-sqlite.tmpl"
	}
	return "behaviors.tmpl"
}

// SQLiteBehaviorUses are src/behaviors.rs's use declarations on a SQLite
// file (D116), in the order rustfmt sorts them: the adapter's items, the
// HTTP runtime's, and the queues' messages and descriptors from the
// database's Rust types.
func (o *APIOutput) SQLiteBehaviorUses() []string {
	adapter := []string{"sqlite", "Core", "Host", "Layout"}
	if o.HasBehaviorCaller() {
		adapter = append(adapter, "Caller")
	}
	var root, types, uses []string
	if o.HasBehaviorOperations() {
		// The operations run on the file's writing connection, and answer
		// its failure beside the core's; the caller carries its
		// authenticator's assurance (D200).
		adapter = append(adapter, "Assurance", "Error", "Refusal")
		root = append(root, "ApiError", "RequestContext")
		uses = append(uses,
			"use "+o.RuntimeCrateIdent+"::orm;",
			"use "+o.RuntimeCrateIdent+"::orm::sqlite::Database;",
		)
	}
	if o.BehaviorMatcher() {
		// The caller holds what the authenticator's own rule grants (D103).
		root = append(root, "matched_permissions", "Authenticator")
	}
	if o.HasBehaviorPreconditions() || o.HasTableBehaviorOperations() || o.HasBehaviorBatches() || len(o.BehaviorStamps()) > 0 || o.BehaviorsHeld() && o.BehaviorCreates() || o.HasWorkerStamps() {
		adapter = append(adapter, "ExecuteOptions")
	}
	if len(o.BehaviorWorkers) > 0 {
		adapter = append(adapter, "Claim")
		root = append(root, "BoxError")
		uses = append(uses,
			"use "+o.RuntimeCrateIdent+"::queue::QueueDefinition;",
			"use "+o.RuntimeCrateIdent+"::worker::{Claimed, SqliteWorker, Unit};",
		)
	}
	if o.HasDeadlineQueues() {
		adapter = append(adapter, "Deadline", "DeadlineRun")
	}
	if o.HasChangeQueues() {
		adapter = append(adapter, "TableChange")
	}
	if o.HasUserEvents() {
		// EventRun's operation answers the adapter's Error, its `with`
		// lends the unit's connection, and an event's method is awaited
		// where the drain runs (D104).
		if !o.HasBehaviorOperations() {
			adapter = append(adapter, "Error", "Refusal")
		}
		root = append(root, "block_on")
	}
	if o.HasUserEvents() || o.BehaviorsHeld() {
		uses = append(uses, "use "+o.RuntimeCrateIdent+"::orm::sqlite::rusqlite::Connection;")
	}
	if o.BehaviorsHeld() && o.HasTenancy {
		uses = append(uses, "use "+o.RuntimeCrateIdent+"::tenancy::TenantContext;")
	}
	if o.HasNotifierEvents() {
		uses = append(uses, "use "+o.RuntimeCrateIdent+"::orm::notify::Notifier;")
	}
	if o.HasBehaviorBatches() {
		uses = append(uses, rustutil.UseLine(o.RuntimeCrateIdent+"::batch", []string{"run_on_file", "Batch", "BatchResult"}))
	}
	if o.BehaviorSignals() {
		// The signals a committed operation sent go to the API's hub
		// (#1169).
		uses = append(uses, rustutil.UseLine(o.RuntimeCrateIdent+"::subscribe", []string{"publish_behavior_signals", "BehaviorSignal", "SubscriptionHub"}))
	}
	for _, w := range o.BehaviorWorkers {
		for _, q := range w.BehaviorQueues {
			types = append(types, q.Queue, q.Const)
		}
	}
	uses = append(uses,
		rustutil.UseLine(strings.ReplaceAll(RulesAdapterCrate, "-", "_"), adapter),
		rustutil.UseLine(o.RuntimeCrateIdent, root),
	)
	slices.SortFunc(uses, compareUses)
	if len(types) > 0 {
		slices.SortFunc(types, func(a, b string) int {
			if ca, cb := a == strings.ToUpper(a), b == strings.ToUpper(b); ca != cb {
				if ca {
					return 1
				}
				return -1
			}
			return strings.Compare(a, b)
		})
		uses = append(uses, "\n"+bracedUse("crate::"+DatabaseTypesModule, types))
	}
	return uses
}

// compareUses orders two use declarations as rustfmt does: by their
// paths, a module before a type of the same parent, and a braced list
// after both.
func compareUses(a, b string) int {
	key := func(use string) []string {
		path := strings.TrimSuffix(strings.TrimPrefix(use, "use "), ";")
		return strings.Split(path, "::")
	}
	rank := func(segment string) int {
		switch {
		case strings.HasPrefix(segment, "{"):
			return 2
		case segment != "" && strings.ToLower(segment[:1]) != segment[:1]:
			return 1
		}
		return 0
	}
	ka, kb := key(a), key(b)
	for i := 0; i < len(ka) && i < len(kb); i++ {
		if ka[i] == kb[i] {
			continue
		}
		if ra, rb := rank(ka[i]), rank(kb[i]); ra != rb {
			return ra - rb
		}
		return strings.Compare(ka[i], kb[i])
	}
	return len(ka) - len(kb)
}

// WorkerFunc is the function of src/behaviors.rs that builds a behavior
// worker on a SQLite file as a worker a host drains (D116):
// ticket_timers_worker.
func (w WorkerInfo) WorkerFunc() string {
	return rustutil.ToSnakeCase(w.Name) + "_worker"
}

// SQLiteWorkerSignature is the signature of the function that builds the
// behavior worker on a SQLite file, through its opening brace: it takes
// the API's Workers and/or Notifier when the table's behaviors emit events
// (D104, #713).
func (w WorkerInfo) SQLiteWorkerSignature() string {
	var params []string
	if w.NeedsWorkers() {
		params = append(params, "workers: Arc<dyn crate::Workers>")
	}
	if w.Notifies() {
		params = append(params, "notifier: Notifier")
	}
	return rustFn("", "pub fn "+w.WorkerFunc(), params, "Result<SqliteWorker, BoxError>")
}

// SQLiteEventDispatchCall formats the call to the worker's event dispatcher
// inside a SQLite event handler, matching rustfmt's fn_call_width (60).
func (w WorkerInfo) SQLiteEventDispatchCall() string {
	var args []string
	if w.NeedsWorkers() {
		args = append(args, "workers")
	}
	if w.Notifies() {
		args = append(args, "notifier")
	}
	if w.NeedsWorkers() {
		args = append(args, "&run", "&claimed.message")
	} else {
		args = append(args, "unit", "&claimed.message")
	}
	fn := w.EventDispatchFunc()
	joined := strings.Join(args, ", ")
	call := fn + "(" + joined + ")"
	if w.NeedsWorkers() {
		if len(call) <= 60 && len("    block_on("+call+")") <= 100 {
			return "    block_on(" + call + ")"
		}
		var b strings.Builder
		b.WriteString("    block_on(" + fn + "(\n")
		for _, arg := range args {
			b.WriteString("        " + arg + ",\n")
		}
		b.WriteString("    ))")
		return b.String()
	}
	if len(call) <= 60 && len("    "+call) <= 100 {
		return "    " + call
	}
	return rustCall("    ", fn, args, "")
}

// SQLiteQueueVar is the variable the worker's function holds a behavior
// queue's descriptor in, named after what the queue holds: deadlines.
func (w WorkerInfo) SQLiteQueueVar(q BehaviorQueue) string {
	return strings.TrimPrefix(q.Func, rustutil.ToSnakeCase(w.Name)+"_")
}

// SQLiteHandlerSignature is the signature of the function that runs a
// message claimed from the queue on a SQLite file, through its opening
// brace: it takes the unit the drain runs the message in and the time the
// drain was given, and an event queue's takes the API's Workers and/or
// Notifier too (D104, #713).
func (w WorkerInfo) SQLiteHandlerSignature(q BehaviorQueue) string {
	params := []string{"unit: &Unit<'_>"}
	if q.Events() {
		if w.NeedsWorkers() {
			params = append(params, "workers: &dyn crate::Workers")
		}
		if w.Notifies() {
			params = append(params, "notifier: &Notifier")
		}
	}
	params = append(params, "claimed: Claimed<"+q.Queue+">", "now: SystemTime")
	return rustFn("", "pub fn "+q.Handler, params, "Result<(), BoxError>")
}

// sqliteUnitCall is a handler's statement `let name = unit.with(|connection|
// fn(args))?;`, as rustfmt lays it out: on one line when its arguments take
// 60 columns at most and the line 100; the call on the line below the `=`
// when that fits; and in the closure's block, an argument to a line,
// otherwise.
func sqliteUnitCall(name, fn string, args []string) string {
	const indent = "    "
	head := indent + "let " + name + " ="
	call := "unit.with(|connection| " + fn + "(" + strings.Join(args, ", ") + "))?;"
	if len(strings.Join(args, ", ")) <= 60 {
		if line := head + " " + call; len(line) <= 100 {
			return line
		}
		if line := indent + indent + call; len(line) <= 100 {
			return head + "\n" + line
		}
	}
	return head + " unit.with(|connection| {\n" + rustCall(indent+indent, fn, args, "") + "\n" + indent + "})?;"
}

// SQLiteRunDeadlineCall is the handler's call of the adapter's
// sqlite::run_deadline for the worker's table, as rustfmt lays it out.
// With now it calls run_deadline_with, as RunDeadlineCall says.
func (w WorkerInfo) SQLiteRunDeadlineCall(now string) string {
	fn, args := stampedRun("sqlite::run_deadline", []string{"&host", "connection", rustString(w.Behavior.Table), "&deadline", w.CallerFunc() + "()", "Some(&claim)"}, now)
	return sqliteUnitCall("run", fn, args)
}

// SQLiteRunChangeCall is the handler's call of the adapter's
// sqlite::run_change for the worker's table, as rustfmt lays it out.
// With now it calls run_change_with, as RunDeadlineCall says.
func (w WorkerInfo) SQLiteRunChangeCall(now string) string {
	fn, args := stampedRun("sqlite::run_change", []string{"&host", "connection", rustString(w.Behavior.Table), "&change", w.CallerFunc() + "()", "Some(&claim)"}, now)
	return sqliteUnitCall("run", fn, args)
}

// SQLiteSpendEventCall is the event handler's call of the adapter's
// sqlite::spend_event for the worker's table, as rustfmt lays it out.
func (w WorkerInfo) SQLiteSpendEventCall() string {
	return sqliteUnitCall("spent", "sqlite::spend_event", []string{"&host", "connection", rustString(w.Behavior.Table), "Some(&claim)"})
}

// SQLiteModuleDoc is the paragraph of src/behaviors.rs's module doc that
// says what the behavior worker runs on a SQLite file and how (D116), its
// lines of "//! " text wrapped at 80 columns.
func (w WorkerInfo) SQLiteModuleDoc(schemaName, database string) string {
	var runs, queues, handlers []string
	for _, q := range w.BehaviorQueues {
		queues = append(queues, q.Queue)
		handlers = append(handlers, "`"+q.Handler+"`")
		switch {
		case q.Changes():
			runs = append(runs, "the writes of its rows "+w.hearers()+" hear")
		case q.Events():
			runs = append(runs, "the events "+w.emitters()+" about its rows")
		default:
			runs = append(runs, "its deadlines")
		}
	}
	queue := "queue " + queues[0]
	if len(queues) > 1 {
		queue = "queues " + andList(queues)
	}
	decisions, how, served := "D103, D116", "run through the behaviors' core by superschematic-rules-adapter's sqlite module", " No implementation method serves it."
	if w.Behavior.EventQueue != "" {
		// An emitting table's events reach the project's Workers (D104).
		decisions = "D103, D104, D116"
		how = "run as the worker: a deadline or a change through the behaviors' core by superschematic-rules-adapter's sqlite module, and an event handed to the Workers method of its use and kind, " + andList(w.eventMethods()) + ", which the implementation writes"
		served = ""
	}
	text := fmt.Sprintf("The behavior worker %s of %s on %s's SQLite file (%s): %s's behavior queues, %s, as a worker its host drains, `%s`, the HTTP runtime's `SqliteWorker`. A drain takes a connection, the time and a limit, claims what is due of %s's %s, in that order, and answers how many messages it ran and when the next falls due. Each message is %s, in a transaction of the connection its message is spent in, at the time the drain was given (%s).%s Its main runs the HTTP runtime's loop over the drain on tokio, and a host with no async runtime calls the drain on a thread of its own.",
		w.Name, schemaName, database, decisions, w.Behavior.Table, andList(runs), w.WorkerFunc(), database, queue, how, andList(handlers), served)
	return docLines("//!", text, 80)
}

// SQLiteWorkerDoc is the doc comment of the function that builds the
// behavior worker on a SQLite file, its lines of "/// " text wrapped at 80
// columns.
func (w WorkerInfo) SQLiteWorkerDoc(database string) string {
	takes := ""
	if w.Behavior.Emits() {
		takes = " `workers` are the API's Workers, whose methods its events go to (D104)."
	}
	text := fmt.Sprintf("The behavior worker %s as a worker a host drains (D116): %s's behavior queues on %s's SQLite file, deadlines first, each with the handler that completes its messages itself. Its `drain` takes a connection of the worker's own, the time and a limit, and answers how many messages it ran and when the next falls due.%s",
		w.Name, w.Behavior.Table, database, takes)
	return docLines("///", text, 80)
}
