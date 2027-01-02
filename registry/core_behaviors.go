package registry

import (
	"bytes"
	"embed"
	"encoding/json"
	"maps"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/parable-work/superschematic/internal/behaviorconfig"
	ir "github.com/parable-work/superschematic/ir"
)

// coreBehaviorFiles holds the declarations of the behaviors the core
// declares, one JSON file each (D16), under bare names: the ones a General
// schema composes with @behavior (ComposablePackage), the work queue's and the
// commerce behaviors (D70) among them, and the ones the behaviors' core
// alone implements, on a table (RulesPackage, D104). The behaviors' core
// runs every one (D103). Its crate
// (runtime/engine/rust/rules-behaviors/declarations) carries a copy of
// every one, which `superschematic behaviors --out` writes and CI checks
// (docs/extension-model.md section 3.16), and reads the copies of those it
// implements in place. The engine's crates carried their packages' copies
// until the engine went (D103, #587), and Links, Search, Queue and
// Branches, which D103 folds into schema features, went with it: the
// loader still refuses each by name (verify.FoldedBehaviors).
//
//go:embed behaviors/*.behavior.json
var coreBehaviorFiles embed.FS

// The packages a core behavior's registration names.
const (
	// ComposablePackage is the package of the core's behaviors that a General
	// schema may compose with @behavior, as a table may. Its value keeps the
	// name of the engine's npm package (D58), which ran them, beside the work
	// queue's and commerce's, until the engine went (D103, #587): the
	// registry and the behaviors command's --package write it, so it stays.
	// The behaviors' core runs them, development mode's among them (D117).
	ComposablePackage = "@superschematic/engine"
	// RulesPackage is @superschematic/rules, the npm package that ships the
	// behaviors' core (runtime/rules/typescript): the package of a behavior
	// the core alone implements, which only a table composes (D104).
	RulesPackage = "@superschematic/rules"
)

// coreBehaviors are the core's behavior declarations, by file name, with
// the package each names, in the order New registers them.
var coreBehaviors = []struct{ file, pkg string }{
	{"workflow", ComposablePackage},
	{"comments", ComposablePackage},
	{"revisions", ComposablePackage},
	{"dependencies", ComposablePackage},
	{"rollups", ComposablePackage},
	{"reactions", ComposablePackage},
	{"constants", ComposablePackage},
	{"staterules", ComposablePackage},
	{"approvals", ComposablePackage},
	{"numbering", ComposablePackage},
	{"timers", ComposablePackage},
	{"derived", ComposablePackage},
	{"provenance", ComposablePackage},
	{"lease", ComposablePackage},
	{"assignment", ComposablePackage},
	{"presence", ComposablePackage},
	{"blueprint", ComposablePackage},
	{"budget", ComposablePackage},
	{"retries", ComposablePackage},
	{"stock", ComposablePackage},
	{"calendar", ComposablePackage},
	{"holds", ComposablePackage},
	{"payments", ComposablePackage},
	{"formulas", ComposablePackage},
	{"ordered", ComposablePackage},
	{"seats", RulesPackage},
	{"reconcile", RulesPackage},
	{"schedules", RulesPackage},
	{"pool", RulesPackage},
	{"recurrence", RulesPackage},
	{"aliased", RulesPackage},
	{"moderation", RulesPackage},
	{"collaborative", RulesPackage},
	{"serviceclock", RulesPackage},
	{"checklist", RulesPackage},
	{"evidence", RulesPackage},
	{"waitlist", RulesPackage},
	{"effectivedates", RulesPackage},
	{"externalaction", RulesPackage},
	{"tree", RulesPackage},
}

// GeneralSchemaComposes reports whether a General schema's @behavior may
// compose the behavior: every behavior but one whose package is
// RulesPackage, which only a table composes (D104). The behaviors' core
// runs both kinds (D103, #587).
func GeneralSchemaComposes(b Behavior) bool {
	return b.Package != RulesPackage
}

// coreBehaviorSpecs returns the core's BehaviorSpecs. A declaration that
// does not read is a defect of the build, as a core decorator that does not
// register is.
func coreBehaviorSpecs() []BehaviorSpec {
	specs := make([]BehaviorSpec, 0, len(coreBehaviors))
	for _, behavior := range coreBehaviors {
		data, err := coreBehaviorFiles.ReadFile(path.Join("behaviors", behavior.file+".behavior.json"))
		if err != nil {
			panic("registry: core behavior " + behavior.file + ": " + err.Error())
		}
		specs = append(specs, BehaviorSpec{Package: behavior.pkg, Declaration: data})
	}
	return specs
}

// EmitsSignals reports whether the core's behavior name declares signals
// (D77's primitive 2): a command of a use of it may send one about its row,
// which a host publishes to the streams open on the row once the command's
// transaction has committed (#697, #1169). Only the behaviors' core sends a
// signal, so a behavior the core does not declare emits none.
func EmitsSignals(name string) bool {
	return coreSignalBehaviors()[name]
}

// coreSignalBehaviors are the names of the core's behaviors whose
// declarations list signals, read once from coreBehaviorFiles.
var coreSignalBehaviors = sync.OnceValue(func() map[string]bool {
	out := map[string]bool{}
	for _, behavior := range coreBehaviors {
		data, err := coreBehaviorFiles.ReadFile(path.Join("behaviors", behavior.file+".behavior.json"))
		if err != nil {
			panic("registry: core behavior " + behavior.file + ": " + err.Error())
		}
		var declaration struct {
			Name    string            `json:"name"`
			Signals []json.RawMessage `json:"signals"`
		}
		if err := json.Unmarshal(data, &declaration); err != nil {
			panic("registry: core behavior " + behavior.file + ": " + err.Error())
		}
		if len(declaration.Signals) > 0 {
			out[declaration.Name] = true
		}
	}
	return out
})

// RulesBehaviors are the behaviors the behaviors' core runs (D103): those
// superschematic-rules-behaviors registers (its NAMES), in its order, the
// engine's order of the first six, then the work queue's order of the
// four D104's step 2 ported in its second batch (Lease, Presence, Budget,
// Retries), then Seats and Reconcile, which D104's step 3 built on the core
// alone (RulesPackage), so a build-time table may compose them, then
// Schedules, D104's step 3's second part, then Pool, the rest of its step
// 3, then Rollups and Dependencies, the first of D103's step 4's waves
// after D104's, then Numbering and Revisions, its next, then Comments, the
// wave after, then Derived and Provenance (D73), the wave after that, then
// Stock and Holds (D70), the commerce wave's first, which meet through the
// contract Supply, then Calendar, its timed supply, then Recurrence
// (D152), which the core alone implements, as Schedules is. Of these, a table
// implements one that names no value field (implements Timers<T, C>, and
// Constants, StateRules and Approvals since D104's step 2, Lease,
// Presence, Budget and Retries since its second batch, Seats since its
// step 3, Schedules since its second part, and Pool since the rest of it)
// and carries one that does on a field (status:
// Workflow<C>, and observed: Reconcile<C> beside it since D104's step 3,
// and number: Numbering<C> since D103's step 4, which ports the engine's
// remaining behaviors in waves after them, and implements Rollups,
// Dependencies, Revisions, Comments, Derived, Provenance, Stock, Holds,
// Calendar and Payments<T, C> since that step too). A test holds the
// list to the behaviors each transcript of runtime/engine/testdata/rules
// records.
var RulesBehaviors = []string{"Workflow", "Reactions", "Constants", "StateRules", "Approvals", "Timers", "Lease", "Presence", "Budget", "Retries", "Seats", "Reconcile", "Schedules", "Pool",
	// D103's step 4, its later waves, in the order they were ported.
	"Rollups", "Dependencies", "Numbering", "Revisions", "Comments", "Derived", "Provenance",
	"Stock", "Holds", "Calendar", "Payments",
	// D152: dated occurrences of a recurrence, the core's alone.
	"Recurrence",
	// Blueprint (D149), the one behavior ported with no state of its own:
	// a create stamps the template's rows in another table.
	"Blueprint",
	// D147's Aliased, the core's alone.
	"Aliased",
	// #931's Moderation, the core's alone.
	"Moderation",
	// #697's Collaborative, the core's alone.
	"Collaborative",
	"ServiceClock", "Checklist", "Evidence",
	"Waitlist", "EffectiveDates", "ExternalAction",
	// #1312's Formulas: own fields a host's function computes, kept stale
	// by their inputs' hash and in dependency order (#1313).
	"Formulas",
	// #1316's Ordered: a table's rows in an order a person sets, a
	// position each on a field.
	"Ordered",
	// #1360's Tree: a table's rows as a tree, by a relation of the table to
	// itself.
	"Tree",
}

// tableCreatesRows are the behaviors a table's create of a row runs that
// create rows of another table in the create's change set, each with why:
// Blueprint's children (D149). Such a create is no upsert's insert, so a
// table that implements one has no upserts in any ORM. Per-behavior code,
// as tableLeavesOut is, until step 5 derives it from the behavior's class
// (D103).
var tableCreatesRows = map[string]string{
	"Blueprint": "a create of the row stamps a row of the child table per step of its template, in the create's change set (D149)",
}

// TableCreatesRows reports whether a table's use of the behavior name
// creates rows of another table when a row is created (tableCreatesRows).
func TableCreatesRows(name string) bool {
	return tableCreatesRows[name] != ""
}

// tableOperationRows are the operations of a table as a whole whose answer
// names one of the table's rows, by behavior and operation: the member of
// the answer that holds it, an object whose key is the row's key in its
// wire form, or null for none. The behaviors' core reads every row, so it
// is each ORM that keeps such an answer to its caller under per-record
// access (D156): it answers null there to a caller who may not read the
// row, as for one no row answers. Aliased's resolve answers the row a name
// names (D147), and Pool's pick the member it picks (D104), which is then
// no member: pick does not choose again among the members the caller
// sees. An answer that lists rows (Calendar's findAvailability, Derived's
// pulls, Payments' listPaymentActions, Lease's expireHolder) is none of
// these. Per-behavior code, as tableCreatesRows is, until step 5 derives
// it from the behavior's class (D103).
var tableOperationRows = map[string]map[string]string{
	"Aliased": {"resolve": "row"},
	"Pool":    {"pick": "member"},
}

// TableOperationRow is the member of the answer of the behavior name's
// table operation that names one of the table's rows
// (tableOperationRows), "" for an operation whose answer names none.
func TableOperationRow(name, operation string) string {
	return tableOperationRows[name][operation]
}

// tableLeavesOut are the operations of a behavior's declaration that a
// table's use of it leaves out, by behavior and operation, each with why:
// one the engine serves and the behaviors' core declares none of (D104's
// step 4). Per-behavior code, as BehaviorListens is, until step 5 derives
// it from the behavior's class (D103).
var tableLeavesOut = map[string]map[string]string{
	"Dependencies": {
		"listDependents": "the rows a row blocks are a query over every table's blockers, which the behaviors' core cannot enumerate, so the engine serves it alone",
	},
	// What a table's Comments leaves out in a build: streamed replies wait
	// for a table's API to serve signals, which development mode's server
	// does on the core; and code anchors, which the core's comments module
	// leaves out too (LEFT_OUT_OPERATIONS; D77, D103's step 4). Read state
	// and follows are a table's since #713: markRead and follow are
	// operations, and a reader's unread is the use's view.
	"Comments": {
		"begin":       commentsStreamed,
		"appendDraft": commentsStreamed,
		"finish":      commentsStreamed,
		"interrupt":   commentsStreamed,
		"moveAnchor":  commentsAnchors,
	},
}

// Why a table's Comments leaves out each part a build cannot serve yet
// (D103's step 4): the core runs streamed replies, which a table's
// generated API does not serve; and the core's own words for what it runs
// no command for yet.
const (
	commentsStreamed   = "a streamed reply (begin, appendDraft, finish, interrupt and the config's composeTimeoutMs and maxDrafts) waits for a table's generated API to serve the core's signals (D77's primitive 2), which development mode's event stream does"
	commentsDeliveries = "claiming and settling deliveries (claimDeliveries, settleDeliveries and the config's deliverPermission, maxAttempts, retryBackoffMs and deliveryRetentionMs) and searchMessages each run across a namespace, which waits for Comments' operations of the namespace on the core (D77's primitive 3); a table's Comments hands its deliveries to the notifier as events instead, with events: true (#713), and the inbox is the notifier's (D153)"
	commentsAnchors    = "moving a code block's anchor (moveAnchor and anchorPermission) waits for code anchors on the core (D77's step 5, D103's step 4)"
)

// readComputes are the fields of the core's behaviors that a use's view
// serves from the core's read of a row (the core's read command, D104's
// step 4), beside each per-reader field, which a read computes by
// definition (BehaviorField.PerReader: Comments' unread): the ones it
// computes through reads (Behavior::read_view): Rollups' values over the
// rows that point at the row, Dependencies' blocked over its blockers'
// statuses, and Blueprint's children; and the ones it computes from the
// row and its own sub-tables (Behavior::read_fields_at, #587): Revisions'
// pendingProposals and Derived's fields and stale; and the volatile ones it
// computes from the row and its sub-tables at the read's time, which no
// column holds (#587): Lease's active, Comments' messages, beside each
// reader's unread, and Budget's meters. Per-behavior code, as
// tableLeavesOut is, until step 5 derives it from the behavior's class
// (D103).
var readComputes = map[string][]string{
	"Rollups":      {"values"},
	"Dependencies": {"blocked"},
	"Blueprint":    {"children"},
	"Revisions":    {"pendingProposals"},
	"Derived":      {"fields", "stale"},
	"Formulas":     {"stale", "errors", "overridden"},
	"Lease":        {"active"},
	"Comments":     {"messages"},
	"Budget":       {"meters"},
}

// ComputedAtRead reports whether the core's read of a row (the core's read
// command, as the caller, #713, #812) computes field of a use of the
// behavior name: a per-reader field, or one readComputes lists. The
// repositories' view of a use reads these fields, and a @computed field of
// a @source view names one.
func ComputedAtRead(name string, field BehaviorField) bool {
	return field.PerReader || slices.Contains(readComputes[name], field.Name)
}

// tableArmsNoDeadlines are the behaviors whose declarations arm deadlines
// and whose use on a table arms none, each with why: Comments arms a
// composing message's idle deadline from a streamed reply, which a table
// leaves out (commentsStreamed), so a table's Comments keeps no deadline
// queue for a worker to run. Per-behavior code, as tableLeavesOut is, until
// step 5 derives it from the behavior's class (D103).
var tableArmsNoDeadlines = map[string]string{
	"Comments": commentsStreamed,
}

// TableArmsDeadlines reports whether a table's use of the behavior name,
// with its config, arms deadlines: its declaration says so
// (armsDeadlines), a table leaves out none of the operations that arm them
// (tableArmsNoDeadlines), and the config holds what arms one where a
// behavior's deadline is its config's (tableArmsByConfig).
func TableArmsDeadlines(name string, armsDeadlines bool, config json.RawMessage) bool {
	return TableArmsDeadlinesFor(ir.BehaviorRef{Name: name, Config: config}, armsDeadlines)
}

// TableArmsDeadlinesFor is TableArmsDeadlines for a use in the IR.
func TableArmsDeadlinesFor(ref ir.BehaviorRef, armsDeadlines bool) bool {
	if !armsDeadlines || tableArmsNoDeadlines[ref.Name] != "" {
		return false
	}
	if arms, ok := tableArmsByConfig[ref.Name]; ok {
		return arms(ref)
	}
	return true
}

// tableArmsByConfig are the behaviors whose use arms a deadline only when
// its config says what it is for, each with the check of a config:
// Reactions arms one to go on with the rows of a rule's then.each (#818),
// so a table whose rules have none keeps no deadline queue, Tree arms its
// purge when it has a trash, whose purgeAfterDays a delete arms it with, and
// Revisions its expire when it keeps a revision for some days (#1360).
var tableArmsByConfig = map[string]func(ir.BehaviorRef) bool{
	"Reactions": reactionsArmsDeadlines,
	"Revisions": armsWithMember("keep"),
	"Tree":      armsWithMember("trash"),
}

// armsWithMember reports whether a config holds a member.
func armsWithMember(member string) func(ir.BehaviorRef) bool {
	return func(ref ir.BehaviorRef) bool {
		return behaviorconfig.Object(ref)[member] != nil
	}
}

// reactionsArmsDeadlines reports whether a Reactions config has a rule
// whose then names each. Like keep and trash, only its presence matters.
func reactionsArmsDeadlines(ref ir.BehaviorRef) bool {
	for _, each := range ConfigValues(behaviorconfig.Object(ref), "rules[].then.each") {
		if each.Value != nil {
			return true
		}
	}
	return false
}

// RefusedMember is a member of a behavior's config that a table's use of it
// refuses, and why.
type RefusedMember struct {
	Member string
	Why    string
}

// tableRefusesMembers are the members of a behavior's config that a table's
// use of it refuses, by behavior, in the core's order, each with why: what
// the behaviors' core cannot run yet (D103's step 4). Per-behavior code, as
// tableLeavesOut is, until step 5 derives it from the behavior's class.
var tableRefusesMembers = map[string][]RefusedMember{
	"Comments": {
		{"composeTimeoutMs", commentsStreamed},
		{"maxDrafts", commentsStreamed},
		{"deliverPermission", commentsDeliveries},
		{"maxAttempts", commentsDeliveries},
		{"retryBackoffMs", commentsDeliveries},
		{"deliveryRetentionMs", commentsDeliveries},
		{"anchorPermission", commentsAnchors},
	},
}

// TableRefusesMembers are the members of the behavior name's config a
// table's use of it refuses, in the core's order, each with why; none for
// a behavior whose every member a table takes.
func TableRefusesMembers(name string) []RefusedMember {
	return tableRefusesMembers[name]
}

// TableLeavesOut is why a table's use of the behavior name leaves its
// operation out, or "" for one the behaviors' core runs: the layout lists
// no such operation, so neither ORM binds it, and @behaviorOperations
// serves none of it, of which the build warns (D104's step 4).
func TableLeavesOut(name, operation string) string {
	return tableLeavesOut[name][operation]
}

// RunsOnTheCore reports whether the behaviors' core runs the behavior name
// (RulesBehaviors).
func RunsOnTheCore(name string) bool {
	return slices.Contains(RulesBehaviors, name)
}

// RunsOnTheCore reports whether a core runs the behavior: the stock core,
// one of RulesBehaviors; a project's, the core's behaviors and the crates
// of the behaviors a class or an extension declares with a Rust crate that
// implements the core's hooks (D103's step 5), which the project's rules
// crate assembles; or any core, a declarative behavior, whose declaration
// states its rules in the vocabulary the core interprets and which a host
// hands its core whole (D103's step 5).
func (b Behavior) RunsOnTheCore() bool {
	return RunsOnTheCore(b.Name) || b.Rules.Declared() || b.Declarative()
}

// BehaviorReads are the tables a use of the behavior name with config
// reads beside its own row's, which a table that composes no behavior may
// be (D152): Recurrence's holiday table (holidays.table) and its relative
// anchor's target (relative.type), in that order, each once; none for any
// other behavior or a config that does not read. Evidence names its source tables in schemas. The behaviors' layout
// carries each, read-only, so an adapter answers the core's reads of it.
// Per-behavior code, as BehaviorListens is, until step 5 derives it from
// the behavior's class (D103).
func BehaviorReads(name string, config json.RawMessage) []string {
	return BehaviorReadsFor(ir.BehaviorRef{Name: name, Config: config})
}

// BehaviorReadsFor is BehaviorReads for a use in the IR.
func BehaviorReadsFor(ref ir.BehaviorRef) []string {
	if ref.Name == "Evidence" {
		pins, _ := behaviorconfig.Read[behaviorconfig.Evidence](ref)
		// A caller may modify the result. Never expose the cached slice.
		return slices.Clone(pins.Schemas)
	}
	if ref.Name != "Recurrence" || len(ref.Config) == 0 {
		return nil
	}
	parsed, ok := behaviorconfig.Read[behaviorconfig.Recurrence](ref)
	if !ok {
		return nil
	}
	var out []string
	if parsed.Holidays != nil && parsed.Holidays.Table != "" {
		out = append(out, parsed.Holidays.Table)
	}
	if parsed.Relative != nil && parsed.Relative.Type != "" && !slices.Contains(out, parsed.Relative.Type) {
		out = append(out, parsed.Relative.Type)
	}
	return out
}

// BehaviorListen is a table whose writes a use of another table hears
// through a relation of that table (D103): Reactions' allTerminal over
// Task's project hears Task through task.project.
type BehaviorListen struct {
	Type string // the table whose writes are heard: Task
	Link string // its to-one relation to the listening table: project
}

// BehaviorHears are the tables whose writes a use of the behavior name on
// the table named table hears on the rows of its own they concern, which no
// relation leads to (superschematic_rules::Behavior::hears): the tables of a
// Formulas' lookups (#1315), and the table itself when the config reads the
// row before, each once, the table itself first and then in the config's
// order. None for a behavior that is not registered, or a config that does
// not read. Per-behavior code, as RowOrders is.
func (r *Registry) BehaviorHears(table, name string, config json.RawMessage) []string {
	return r.BehaviorHearsFor(table, ir.BehaviorRef{Name: name, Config: config})
}

// BehaviorHearsFor is BehaviorHears for a use in the IR.
func (r *Registry) BehaviorHearsFor(table string, ref ir.BehaviorRef) []string {
	if _, ok := r.Behavior(ref.Name); !ok || ref.Name != "Formulas" || len(ref.Config) == 0 {
		return nil
	}
	parsed, ok := behaviorconfig.Read[behaviorconfig.Formulas](ref)
	if !ok {
		// A malformed lookups member used to leave the before read intact.
		if len(formulaBeforeOnError(ref)) > 0 {
			return []string{table}
		}
		return nil
	}
	var out []string
	if len(parsed.Before) > 0 {
		out = append(out, table)
	}
	if len(parsed.Lookups) == 0 {
		return out
	}
	for _, lookup := range orderedLookupNames(ref.Config) {
		if schema := parsed.Lookups[lookup].Schema; schema != "" && !slices.Contains(out, schema) {
			out = append(out, schema)
		}
	}
	return out
}

// The decoded lookups map loses source order. Read only the member names
// in wire order, even for hand-built IR whose JSON is not canonical.
func orderedLookupNames(config json.RawMessage) []string {
	dec := json.NewDecoder(bytes.NewReader(config))
	if _, err := dec.Token(); err != nil {
		return nil
	}
	var names []string
	var skipped json.RawMessage
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil
		}
		member, _ := key.(string)
		if !strings.EqualFold(member, "lookups") {
			if dec.Decode(&skipped) != nil {
				return nil
			}
			continue
		}
		if open, err := dec.Token(); err != nil || open != json.Delim('{') {
			return nil
		}
		names = names[:0]
		for dec.More() {
			key, err := dec.Token()
			if err != nil || dec.Decode(&skipped) != nil {
				return nil
			}
			if name, ok := key.(string); ok {
				names = append(names, name)
			}
		}
		if _, err := dec.Token(); err != nil {
			return nil
		}
	}
	return names
}

// RowOrders are the Ordered fields of a table in whose order a use of the
// behavior name reads the row before (#1315), by name, sorted: those of a
// Formulas' before. The build keeps an index of each on the group and the
// position, so a read of the row before passes no row of another group.
func RowOrders(name string, config json.RawMessage) []string {
	return RowOrdersFor(ir.BehaviorRef{Name: name, Config: config})
}

// RowOrdersFor is RowOrders for a use in the IR.
func RowOrdersFor(ref ir.BehaviorRef) []string {
	if ref.Name != "Formulas" || len(ref.Config) == 0 {
		return nil
	}
	parsed, ok := behaviorconfig.Read[behaviorconfig.Formulas](ref)
	before := parsed.Before
	if !ok {
		before = formulaBeforeOnError(ref)
	}
	var out []string
	for _, field := range before {
		if !slices.Contains(out, field) {
			out = append(out, field)
		}
	}
	slices.Sort(out)
	return out
}

// On malformed configs preserve an independently readable before member.
func formulaBeforeOnError(ref ir.BehaviorRef) map[string]string {
	before, _ := behaviorconfig.Object(ref)["before"].(map[string]any)
	fields := make(map[string]string, len(before))
	for _, key := range slices.Sorted(maps.Keys(before)) {
		raw := before[key]
		field, ok := raw.(string)
		if !ok && raw != nil {
			return nil
		}
		fields[key] = field
	}
	return fields
}

// LookupKeys are, for each lookup of a use of the behavior name, the
// table's own fields it takes the other table's key from (#1315), sorted:
// those of a Formulas' lookups, each set of fields once. The build keeps an
// index of each, by which a write of the row looked up finds the rows that
// hold its key.
func LookupKeys(name string, config json.RawMessage) [][]string {
	return LookupKeysFor(ir.BehaviorRef{Name: name, Config: config})
}

// LookupKeysFor is LookupKeys for a use in the IR.
func LookupKeysFor(ref ir.BehaviorRef) [][]string {
	if ref.Name != "Formulas" || len(ref.Config) == 0 {
		return nil
	}
	parsed, ok := behaviorconfig.Read[behaviorconfig.Formulas](ref)
	if !ok {
		return nil
	}
	var out [][]string
	for _, lookup := range parsed.Lookups {
		var keys []string
		for _, field := range lookup.Key {
			if !slices.Contains(keys, field) {
				keys = append(keys, field)
			}
		}
		slices.Sort(keys)
		if len(keys) > 0 && !slices.ContainsFunc(out, func(kept []string) bool { return slices.Equal(kept, keys) }) {
			out = append(out, keys)
		}
	}
	slices.SortFunc(out, slices.Compare)
	return out
}

// BehaviorListens are the tables a use of the behavior name with config
// listens to, each once, in the config's order: the objects its
// declaration's listen references reach (ReferenceListen), each one's
// schema and link, which D103's step 5 derives from the declaration where
// per-behavior code read Reactions' config before. Reactions' are its
// allTerminal and anyTerminal rules ({ schema, link }), rule by rule, and
// Formulas' its sets (#1315), by name. None
// for a behavior that is not registered or names no listen, or a config
// that does not read.
func (r *Registry) BehaviorListens(name string, config json.RawMessage) []BehaviorListen {
	return r.BehaviorListensFor(ir.BehaviorRef{Name: name, Config: config})
}

// BehaviorListensFor is BehaviorListens for a use in the IR.
func (r *Registry) BehaviorListensFor(ref ir.BehaviorRef) []BehaviorListen {
	behavior, ok := r.Behavior(ref.Name)
	if !ok || len(ref.Config) == 0 {
		return nil
	}
	listens := behavior.ReferencesOf(ReferenceListen)
	if len(listens) == 0 {
		return nil
	}
	decoded, err := behaviorconfig.Value(ref)
	if err != nil {
		return nil
	}
	// Each reference's values, in the config's order: a list's item by
	// item, with every reference's values within one item before the
	// next, as a rule's allTerminal then its anyTerminal.
	var heard []orderedValue
	for _, ref := range listens {
		heard = append(heard, configValuesOrdered(decoded, ref.Path)...)
	}
	slices.SortStableFunc(heard, func(a, b orderedValue) int { return slices.Compare(a.order, b.order) })
	var out []BehaviorListen
	for _, h := range heard {
		object, _ := h.value.(map[string]any)
		schema, _ := object["schema"].(string)
		link, _ := object["link"].(string)
		if schema == "" || link == "" {
			continue
		}
		listen := BehaviorListen{Type: schema, Link: link}
		if !slices.Contains(out, listen) {
			out = append(out, listen)
		}
	}
	return out
}
