package registry

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	validator "github.com/santhosh-tekuri/jsonschema/v6"

	ir "github.com/parable-work/superschematic/ir"
)

// BehaviorSpec registers one behavior: code that adds fields, operations,
// checks and storage to a type when an engine runs the schema (D16).
// The declaration is one JSON document that sits beside
// the Go package registering it, which embeds it; its shape is
// BehaviorDeclaration. See docs/extension-model.md section 3.16.
type BehaviorSpec struct {
	// Extension is the registering extension's Name(); "" for core. A core
	// behavior has a bare name ("Workflow"), an extension's is
	// "<extension>.<Name>".
	Extension string
	// Package is the npm package the behavior's registration names: for a
	// core behavior a General schema composes with @behavior, ComposablePackage,
	// the name of the engine that ran it before D103's step 7 deleted the
	// engine (D103, #587), and RulesPackage for one the behaviors' core
	// alone implements, which only a table composes (D104). The behaviors
	// command writes one package's declarations with --package. Optional;
	// when set it is an npm package name.
	Package string
	// Rules is the Rust crate whose implementation of the core's hooks runs
	// the behavior on the behaviors' core (D103's step 5): a crate whose
	// Register value implements superschematic_rules::Behavior, which a
	// project's rules crate (the rulescore generator's) depends on and adds
	// to the core's behaviors (Core::with), so a table may implement or
	// carry the behavior as it does the core's. Optional; the core's own
	// behaviors are the core's crate and name none.
	Rules BehaviorRust
	// Declaration is the behavior's JSON declaration.
	Declaration json.RawMessage
}

// BehaviorRust names the Rust crate that implements an extension's
// behavior on the behaviors' core and the value the project's rules crate
// adds to the core's behaviors.
type BehaviorRust struct {
	// Crate is the crate's Cargo package name, which the project's rules
	// crate depends on: a letter, then letters, digits, '-' and '_', at
	// most 64 characters.
	Crate string
	// Path is the crate's directory relative to the project, the parent of
	// the schemas root, which the [paths] keys of superschematic.toml are
	// relative to as well: slash-separated and clean, and not absolute.
	// The project's rules crate depends on the crate by this path.
	Path string
	// Register is the Rust expression of the behavior the project's rules
	// crate adds (Core::with): a path into the crate, as
	// acme_rules::Rating names a unit struct, or a call with no arguments,
	// as acme_rules::Rating::new() would be. It starts with the crate's
	// name as Rust spells it (Ident).
	Register string
}

// Declared reports whether the spec names a crate.
func (r BehaviorRust) Declared() bool {
	return r != BehaviorRust{}
}

// Ident is the crate's name as Rust source spells it: the Cargo name with
// '-' folded to '_'.
func (r BehaviorRust) Ident() string {
	return strings.ReplaceAll(r.Crate, "-", "_")
}

// BehaviorDeclaration is the shape of a behavior's declaration document.
type BehaviorDeclaration struct {
	// Name is the behavior's registered name, the one a type lists.
	Name string `json:"name"`
	// Description says what the behavior adds to a type.
	Description string `json:"description,omitempty"`
	// ConfigSchema is the JSON Schema of the config a type gives the
	// behavior. Absent means the behavior takes no config.
	ConfigSchema json.RawMessage `json:"configSchema,omitempty"`
	// References are the members of the config that name a part of the
	// table its use sits on (D103's step 5): a field, a Workflow use, a
	// state of it, or a table whose writes the use hears. The build holds
	// a use's config to them (verify's checkConfigReferences) and derives
	// what reads them (BehaviorListens) from them, as per-behavior code did
	// before. Only a behavior a table composes names them; an engine's
	// declaration parser shifts the member out.
	References []BehaviorReference `json:"references,omitempty"`
	// CreateParamsSchema is the JSON Schema of the parameters a create
	// gives the behavior for the new instance, which an engine passes to
	// its initialize: an object schema that sets "additionalProperties",
	// false or a schema, so no parameter goes unchecked. Absent means a
	// create gives it none.
	CreateParamsSchema json.RawMessage `json:"createParamsSchema,omitempty"`
	// Requires names behaviors a type must also list to list this one.
	Requires []string `json:"requires,omitempty"`
	// Conflicts names behaviors a type that lists this one may not list.
	Conflicts []string `json:"conflicts,omitempty"`
	// Fields are the fields the behavior adds to a type.
	Fields []BehaviorField `json:"fields,omitempty"`
	// Value names the field that holds the behavior's value when a type
	// carries it on a field (D103): one of Fields, which takes the anchor
	// field's name and column (Workflow's status, on `status:
	// Workflow<...>`). Absent, the behavior cannot be anchored on a field.
	Value string `json:"value,omitempty"`
	// Tables are the sub-tables the behavior keeps per row (D103): each a
	// child table of the row its uses run on, deleted with it, which only
	// its operations write.
	Tables []BehaviorTable `json:"tables,omitempty"`
	// ArmsDeadlines is true for a behavior that arms deadlines
	// (superschematic_rules::Cx::arm): a table that composes it gets a
	// deadline queue, which a @behaviorWorker runs (D103).
	ArmsDeadlines bool `json:"armsDeadlines,omitempty"`
	// HearsChanges is true for a behavior that hears the writes of its
	// table's rows, whoever makes them (superschematic_rules::Behavior::heard):
	// a table that composes it gets a change queue, which its change
	// trigger writes and a @behaviorWorker runs (D103).
	HearsChanges bool `json:"hearsChanges,omitempty"`
	// Purges names the deadlines the behavior arms that purge a
	// soft-deleted row (superschematic_rules::Declaration::purges, #1360):
	// the only ones a deleted row keeps, each of which deletes it for good
	// when it falls due. Only a behavior a Rust implementation runs, whose
	// declaration arms deadlines, names any.
	Purges []string `json:"purges,omitempty"`
	// Operations are the operations the behavior adds to a type, beside
	// the create, get, list, update and delete every schema has.
	Operations []BehaviorOperation `json:"operations,omitempty"`
	// Events are the events the behavior emits about a row
	// (superschematic_rules::Cx::emit, D104): a table one of whose uses
	// declares any gets an event queue, which a @behaviorWorker runs, handing
	// each event to a method of the API's Workers. A project can declare events for
	// either an interpreted or a Rust implementation on the rules core.
	Events []BehaviorEvent `json:"events,omitempty"`
	// Contracts name built-in interfaces or a provider's namespaced
	// interface. Rust implementations answer queries over a row and its
	// sub-tables. A consumer explicitly declares each interface it asks.
	Contracts []BehaviorContract `json:"contracts,omitempty"`
	// Signals are the messages about an instance an engine delivers to
	// the event streams open on it and keeps nowhere (D77): a client's
	// typing indicator, a draft being written.
	Signals []BehaviorSignal `json:"signals,omitempty"`
	// PreconditionSchema is the JSON Schema of the entry a caller sends
	// for the behavior in the preconditions of an update, a delete, a
	// restore or an operation: an object schema that sets "additionalProperties": false,
	// as a paramsSchema does. An engine checks a caller's entry against it
	// and hands it to the behavior's guard. Absent, the behavior takes
	// none.
	PreconditionSchema json.RawMessage `json:"preconditionSchema,omitempty"`
	// Vetoes are the codes the behavior's refusals carry. A client
	// branches on a veto's code, read beside the behavior's name; an
	// engine refuses a veto whose code its behavior does not list.
	Vetoes []BehaviorVeto `json:"vetoes,omitempty"`
	// Rules are a declarative behavior's rules (D103's step 5), in the
	// vocabulary the behaviors' core interprets: a behavior no Rust
	// implements, whose declaration a host hands the core whole
	// (superschematic_rules_behaviors::core_declaring, the bindings'
	// declare). The core checks them against the declaration when it is
	// handed it, and each use's config at define; the registry holds them
	// to an object. Absent for a behavior code implements.
	Rules json.RawMessage `json:"rules,omitempty"`
}

// Declarative reports whether the declaration states its rules (D103's
// step 5): a behavior the core runs from its declaration alone.
func (d BehaviorDeclaration) Declarative() bool {
	return len(d.Rules) > 0
}

// BehaviorTable is a sub-table a behavior keeps per row (D103): on a table
// that composes the behavior, a child table of the row with a foreign key
// to it, deleted with it, holding one row per key. One whose Scope is
// TableScopeSchema is kept for the table as a whole instead (D103's step
// 4): a table of the use's own with no relation to a row, one row per key
// across every row of the type, each held to a version of its own, which a
// delete of a row leaves where it was (Numbering's counts).
type BehaviorTable struct {
	// Name is camelCase, unique among the behavior's tables.
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Key names the field whose value keys a row within its row (or within
	// the table, for a shared one): the key a change set's sub-row or
	// shared-row write names. Its type is string.
	Key string `json:"key"`
	// Scope is TableScopeSchema for a table kept for the table as a whole;
	// empty or TableScopeInstance for one kept per row.
	Scope string `json:"scope,omitempty"`
	// Fields are the table's fields, each typed, the key among them.
	Fields []BehaviorField `json:"fields"`
}

// The scopes a behavior's table may name (BehaviorTable.Scope), as an
// operation's scope names them: one per row, or one for the table as a
// whole.
const (
	TableScopeInstance = "instance"
	TableScopeSchema   = "schema"
)

// Shared reports whether the table is kept for the table as a whole, its
// rows shared by every row of the type, rather than per row.
func (t BehaviorTable) Shared() bool {
	return t.Scope == TableScopeSchema
}

// Table returns the behavior's sub-table named name, or false.
func (d BehaviorDeclaration) Table(name string) (BehaviorTable, bool) {
	for _, table := range d.Tables {
		if table.Name == name {
			return table, true
		}
	}
	return BehaviorTable{}, false
}

// BehaviorVeto is one code a behavior's vetoes carry.
type BehaviorVeto struct {
	// Code is lowercase snake case, at most 64 characters, unique within
	// the behavior.
	Code        string `json:"code"`
	Description string `json:"description,omitempty"`
}

// BehaviorField is a field a behavior adds to a type. It carries a name, a
// description, whether it is volatile and per reader, and the type of the
// column it takes on a table. An instance of a General schema's type keeps
// a behavior's fields under the behavior's name, apart from the type's own
// and every other behavior's, so a field collides with nothing (D16,
// amended: a behavior's fields sit under its name); a string names one by
// BehaviorFieldPath. On a table a field-anchored use's fields are columns
// (D103), named by the layout rule internal/generator/behaviorlayout
// states.
type BehaviorField struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Type is the IR type of the column the field takes on a table that
	// carries the behavior on a field (D103): a builtin (string, number,
	// boolean) or a scalar of the registry's catalog, which the generators
	// map as they map an own field's. A date-time scalar (Temporal.DateTime)
	// is epoch milliseconds in the core, which the adapters convert. Absent
	// on a behavior no table carries yet; a field-anchored use needs every
	// field of its behavior typed.
	Type string `json:"type,omitempty"`
	// Volatile is true for a field that can move without an event of its
	// own instance: computed when the instance is read, from other
	// instances, the clock or the config. No event records such a move, so
	// a rule that hears a field's changes refuses one (D56).
	Volatile bool `json:"volatile,omitempty"`
	// PerReader is true for a volatile field whose value is the caller's,
	// not the instance's, as Comments.unread is (D77): a read computes it
	// for its caller, and no event patch, create event or reference move
	// records it. Only a volatile field is per reader.
	PerReader bool `json:"perReader,omitempty"`
	// Optional is true for a declaration's value field the behavior does
	// not set on every row (Reconcile's observed, D104, absent before the
	// first observation; Numbering's label, absent on a row made before the
	// table composed Numbering until assignNumber numbers it, D103's step
	// 4): on a table its field is optional, its column takes NULL. Only the
	// value field is: every other field a table takes is optional already.
	// An engine's declaration parser takes the key and shifts it out, as it
	// does a field's type, since step 4.
	Optional bool `json:"optional,omitempty"`
	// FromCreate is true for a value field a create gives (D147): on a
	// field anchor the create's member of the anchor's name is the value
	// the core hands the behavior, so a table's create input holds the
	// field, and its update input does not, since only the behavior's
	// operations change it (Aliased's name). Only the value field is.
	FromCreate bool `json:"fromCreate,omitempty"`
	// RowKey is true for a field of a shared table that holds the key of a
	// row of the table that composes the behavior (Aliased's holder,
	// D147): its declared type is string, which the core reads, and on a
	// table the build types its column by the table's key, so a merge's
	// statements repoint it as they repoint a foreign key. Only a shared
	// table's field other than its key is.
	RowKey bool `json:"rowKey,omitempty"`
}

// BehaviorFieldPath is a behavior field's qualified name: the behavior's
// name, a dot, the field's, as Workflow.status and acme.Rating.count name
// theirs. A display's summaryFields, a list's filter and a rollup's field
// name a behavior's field by it; an own field's name holds no dot.
func BehaviorFieldPath(behavior, field string) string {
	return behavior + "." + field
}

// BehaviorOperation is an operation a behavior adds to a type.
type BehaviorOperation struct {
	// Name is the operation name, camelCase.
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// ParamsSchema is the JSON Schema of the operation's parameters: an
	// object schema, as an MCP tool's parameters are, that sets
	// "additionalProperties": false, so the parameters are exactly the ones
	// it declares and none reaches an engine's handler without its guards
	// seeing it.
	ParamsSchema json.RawMessage `json:"paramsSchema"`
	// ResultSchema is the JSON Schema of the operation's result.
	ResultSchema json.RawMessage `json:"resultSchema"`
	// Writes is true for an operation that changes stored state.
	Writes bool `json:"writes,omitempty"`
	// Scope is what the operation runs on: "instance" (or empty, the
	// default), one instance, which an engine's call names by id;
	// "schema", the schema as a whole, with no instance; or "namespace"
	// (D77), the behavior's own tables across every schema of a namespace
	// that composes it, with no instance and no schema, which an engine
	// calls by the behavior's name. A namespace operation is never beside
	// an instance and appends no event, so it sets neither Beside nor Log.
	Scope string `json:"scope,omitempty"`
	// Beside is true for an instance operation that writes beside the
	// instance (D77): only its behavior's own tables and columns, so an
	// engine moves no sequence of the instance, runs no other behavior's
	// guard, and appends an operation event of no sequence. A behavior
	// that declares one declares every field volatile.
	Beside bool `json:"beside,omitempty"`
	// Creates is true for a beside operation that makes new rows (#1360),
	// each as a caller's create makes one, and writes nothing of a row that
	// was there, the one it runs on among them: Tree's copy.
	Creates bool `json:"creates,omitempty"`
	// Log, false, says a beside operation appends no event at all, for a
	// write only its writer reads back. Absent, it appends one.
	Log *bool `json:"log,omitempty"`
	// Asks, "read", says the access policy is asked read for the operation
	// though it writes (D77): a beside operation with "log": false that
	// writes only its caller's own state, a read marker, a follow or a copy
	// of the row, which a caller who may only read the instance may call.
	// Empty, a writing operation asks write.
	Asks string `json:"asks,omitempty"`
	// Level is the level of a table's @audience an operation on a row needs
	// when the table lists levels (#1324): read, comment for one that adds
	// beside the row, or edit. Empty, one that writes needs edit, and one
	// that reads, or asks read, needs read. A table without levels asks
	// what Writes says.
	Level string `json:"level,omitempty"`
	// InvocationPolicy is the MCP invocation policy of the operation's
	// tool: one of the values of the registry's ToolInvocationPolicy.
	// Empty means the policy's default.
	InvocationPolicy string `json:"invocationPolicy,omitempty"`
	// Permissions are the config's members whose permissions the
	// operation checks (D103's step 5), each a ConfigPath: Workflow's
	// transition checks transitions[].permission and overridePermission.
	// An entry of paths joined by | is a fallback, the first that reaches
	// a permission checked: Recurrence's setRecurrence checks
	// managePermission|permission. The permission catalog lists under the operation only the strings a
	// use's config holds at them. A declaration none of whose operations
	// lists any states none, and the catalog lists every permission its
	// config names under each operation of its use.
	Permissions []string `json:"permissions,omitempty"`
}

// BehaviorEvent is an event a behavior emits about a row (D104): its kind,
// which names it in its table's event queue and names the handler of the
// API's Workers that takes it, what it says, and the JSON Schema of its
// payload, an object schema that sets "additionalProperties": false.
type BehaviorEvent struct {
	Kind          string          `json:"kind"`
	Description   string          `json:"description,omitempty"`
	PayloadSchema json.RawMessage `json:"payloadSchema"`
}

// Event returns the behavior's event of kind, or false.
func (d BehaviorDeclaration) Event(kind string) (BehaviorEvent, bool) {
	for _, event := range d.Events {
		if event.Kind == kind {
			return event, true
		}
	}
	return BehaviorEvent{}, false
}

// BehaviorContract is a contract between behaviors the declaration names
// (D103, D104): its name, whether the behavior implements it or asks it of
// other uses, and what it means here.
type BehaviorContract struct {
	Name        string `json:"name"`
	Role        string `json:"role"`
	Description string `json:"description,omitempty"`
}

// The roles a declaration's contract takes (D104).
const (
	// ContractRoleImplements is the role of a behavior that answers the
	// contract's queries about a row: Budget's Capacity.
	ContractRoleImplements = "implements"
	// ContractRoleAsks is the role of a behavior that asks the contract's
	// queries of the other uses of its type that implement it: Pool's
	// Capacity.
	ContractRoleAsks = "asks"
)

// Contracts are the contracts the behaviors' core defines (D104): each a
// name a declaration's contracts may give. Capacity, whether a row has room
// now and when it will (superschematic_rules_behaviors::capacity), is the
// first; Supply, how a claim holds what a supply gives
// (superschematic_rules_behaviors::supply, D70), which Stock and Calendar
// implement and Holds asks, the second, and the first whose writes are
// operations of the supply's row; superschematic_rules_behaviors::CONTRACTS
// lists the same, which a test holds this list to.
var Contracts = []string{"Capacity", "Supply"}

// contractsEnginesMeet are the contracts an engine's behaviors meet by
// operation names, so a behavior an engine runs may ask one: the engine's
// Holds invokes holdFor, commitFor, releaseFor, returnFor and checkHold by
// name on the instance an item names (D70), which the core's Holds asks
// through Supply (D103).
var contractsEnginesMeet = []string{"Supply"}

// Contract returns the behavior's contract named name, or false.
func (d BehaviorDeclaration) Contract(name string) (BehaviorContract, bool) {
	for _, contract := range d.Contracts {
		if contract.Name == name {
			return contract, true
		}
	}
	return BehaviorContract{}, false
}

// The accesses a signal declares: who may send it.
const (
	// SignalAccessRead lets a caller who may read the schema send it.
	SignalAccessRead = "read"
	// SignalAccessWrite lets a caller who may write the schema send it.
	SignalAccessWrite = "write"
	// SignalAccessOperation lets only the behavior's own operations send
	// it, through their context.
	SignalAccessOperation = "operation"
)

// BehaviorSignal is a signal a behavior declares (D77). An engine checks a
// sender's data against ParamsSchema, at most 4096 bytes of JSON, asks a
// caller's of the access policy with the operation "signal:<name>", and
// delivers it to the event streams opened with signals, stored nowhere.
type BehaviorSignal struct {
	// Name is camelCase, unique among the behavior's signals.
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// ParamsSchema is the JSON Schema of the signal's data.
	ParamsSchema json.RawMessage `json:"paramsSchema"`
	// Access is who may send it: SignalAccessRead, SignalAccessWrite or
	// SignalAccessOperation.
	Access string `json:"access"`
}

// Behavior is a registered behavior: its declaration, the extension that
// registered it and its compiled config schema.
type Behavior struct {
	BehaviorDeclaration
	// Extension is the registering extension's Name(); "" for core.
	Extension string
	// Package is the npm package that implements it; "" when its spec
	// names none.
	Package string
	// Rules is the Rust crate that implements it on the behaviors' core
	// (D103's step 5); the zero value when its spec names none.
	Rules BehaviorRust

	config         *validator.Schema
	configRequired bool
}

// builtinOperations are the operations an engine serves on a schema's
// instance type itself (D16): every type has create, get, list, update and
// delete, and one with a unique field lookup. A behavior operation cannot
// take one of these names.
var builtinOperations = []string{"create", "get", "list", "update", "delete", "lookup"}

// The scopes an operation declares: an instance, the default, its schema
// as a whole, or a namespace (D77).
const (
	OperationScopeInstance  = "instance"
	OperationScopeSchema    = "schema"
	OperationScopeNamespace = "namespace"
)

// OperationAsksRead is the one value of an operation's Asks.
const OperationAsksRead = "read"

var (
	behaviorBareName      = regexp.MustCompile(`^[A-Z][A-Za-z0-9]*$`)
	behaviorOperationName = regexp.MustCompile(`^[a-z][A-Za-z0-9]*$`)
	behaviorFieldName     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	behaviorVetoCode      = regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z0-9]+)*$`)
	// npmPackageName is a lowercase npm package name, scoped or not.
	npmPackageName = regexp.MustCompile(`^(@[a-z0-9][a-z0-9._~-]*/)?[a-z0-9][a-z0-9._~-]*$`)
	// cargoPackageName is a Cargo package name: a letter, then letters,
	// digits, '-' and '_', at most 64 characters.
	cargoPackageName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,63}$`)
	// rustRegisterExpr is a Rust path of two segments or more, optionally
	// called with no arguments: a unit struct, a constant, or a function
	// or constructor that takes none.
	rustRegisterExpr = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(::[A-Za-z_][A-Za-z0-9_]*)+(\(\))?$`)
)

const behaviorNameDescriptor = "a letter A-Z followed by letters and digits"

// RegisterBehavior parses and checks one behavior declaration and adds it.
// It rejects a declaration that does not decode or has keys the shape does
// not have; a malformed name; a core name that is not bare or an extension
// name whose prefix is not the registering extension; a duplicate name; a
// config, params or result schema that does not compile; a params schema
// that is not an object schema or does not set "additionalProperties":
// false, the engine's rule, so no parameter reaches a handler without its
// guards seeing it; a create params schema that does not compile, is not
// an object schema or sets "additionalProperties" to neither false nor a
// schema; an operation name that is not camelCase, repeats, or is one an
// engine gives every schema (create, get, list, update, delete); a scope
// other than "instance" or "schema"; a signal whose name is not camelCase
// or repeats, whose paramsSchema is absent or does not compile, or whose
// access is not "read", "write" or "operation"; a field name that is not an
// identifier or repeats, a volatile field with a type, an optional field
// that is volatile, not the value field, or of a behavior an engine runs
// (any Package but RulesPackage, which an engine's declaration parser
// would refuse), and a value that names no field of the declaration; an
// event without a rules implementation,
// or whose kind is not camelCase or repeats, or whose payloadSchema is
// absent, does not compile, is not an object schema or does not set
// "additionalProperties": false (checkBehaviorEvents); a contract that is
// outside its provider's namespace, whose role is neither "implements"
// nor "asks", that repeats, or that an extension without a Rust crate
// names (checkBehaviorContracts, D104); a preconditionSchema that does not compile, is
// not an object schema or does not set "additionalProperties": false; a
// sub-table whose name is not camelCase or repeats, whose key names no
// string field of it, or whose field is untyped, volatile or named id
// (checkBehaviorTables); a veto code that is not lowercase snake case of at
// most 64 characters, or repeats; a deadline that purges on a behavior that
// arms none or whose rules are declarative, or one that is not an identifier
// or repeats (checkBehaviorPurges); a Package that is not an npm package
// name, or that is RulesPackage on an extension's behavior; a rules crate on a
// core behavior, or one whose crate is not a Cargo package name, whose
// path is empty, absolute or not clean, or whose register expression is
// not a path into the crate (checkBehaviorRust). Finalize checks what needs
// the whole registry: requires and conflicts name registered behaviors,
// each operation's invocation policy is a value of the registry's policy,
// behaviors that name one rules crate name it at one path, and each field's
// type is a builtin or a scalar of the catalog (checkBehaviorFieldTypes).
func (r *Registry) RegisterBehavior(spec BehaviorSpec) error {
	var decl BehaviorDeclaration
	dec := json.NewDecoder(bytes.NewReader(spec.Declaration))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&decl); err != nil {
		return fmt.Errorf("registry: behavior declaration of %s: %w", ownerName(spec.Extension), err)
	}
	if dec.More() {
		return fmt.Errorf("registry: behavior declaration of %s: trailing data after the JSON document", ownerName(spec.Extension))
	}
	if err := r.registrable("behavior " + decl.Name); err != nil {
		return err
	}
	if r.registering != "" && spec.Extension != r.registering {
		return fmt.Errorf("registry: behavior %q names extension %q, but extension %s is registering it", decl.Name, spec.Extension, r.registering)
	}
	if err := checkBehaviorName(decl.Name, spec.Extension); err != nil {
		return err
	}
	if spec.Package != "" && (len(spec.Package) > 214 || !npmPackageName.MatchString(spec.Package)) {
		return fmt.Errorf("registry: behavior %s package %q is not an npm package name", decl.Name, spec.Package)
	}
	if spec.Package == RulesPackage && spec.Extension != "" {
		return fmt.Errorf("registry: behavior %s of extension %s names package %s, the behaviors' core, which implements the core's behaviors alone: an extension's behavior runs in its engine (D58)", decl.Name, spec.Extension, RulesPackage)
	}
	if err := checkBehaviorRust(decl.Name, spec.Extension, spec.Rules); err != nil {
		return err
	}
	if _, dup := r.behaviors[decl.Name]; dup {
		return fmt.Errorf("registry: behavior %q is already registered", decl.Name)
	}
	b := Behavior{BehaviorDeclaration: decl, Extension: spec.Extension, Package: spec.Package, Rules: spec.Rules}
	if len(decl.ConfigSchema) > 0 {
		compiled, err := compileSchema(decl.ConfigSchema, "superschematic://behaviors/"+decl.Name+"/config.json")
		if err != nil {
			return fmt.Errorf("registry: behavior %s configSchema: %w", decl.Name, err)
		}
		b.config = compiled
		// A config the schema rejects when it is {} must be written out;
		// the data-form JSON Schema then requires the key.
		b.configRequired = compiled.Validate(map[string]any{}) != nil
	}
	if err := checkBehaviorCreateParams(decl); err != nil {
		return err
	}
	if err := checkBehaviorFields(decl); err != nil {
		return err
	}
	if spec.Package != RulesPackage && !decl.Declarative() && !spec.Rules.Declared() {
		if len(decl.Events) > 0 {
			kinds := make([]string, len(decl.Events))
			for i, event := range decl.Events {
				kinds[i] = event.Kind
			}
			return fmt.Errorf("registry: behavior %s declares events (%s), which require a rules implementation (package %s, a Rust crate or declarative rules)", decl.Name, strings.Join(kinds, ", "), RulesPackage)
		}
	}
	if err := checkBehaviorTables(decl); err != nil {
		return err
	}
	if err := checkBehaviorOperations(decl); err != nil {
		return err
	}
	if err := checkBehaviorEvents(decl); err != nil {
		return err
	}
	if err := checkBehaviorContracts(decl, spec); err != nil {
		return err
	}
	if err := checkBehaviorSignals(decl); err != nil {
		return err
	}
	if err := checkBehaviorPrecondition(decl); err != nil {
		return err
	}
	if err := checkBehaviorVetoes(decl); err != nil {
		return err
	}
	if err := checkBehaviorPurges(decl); err != nil {
		return err
	}
	if err := checkBehaviorPaths(decl); err != nil {
		return err
	}
	if err := checkBehaviorRules(decl); err != nil {
		return err
	}
	r.behaviors[decl.Name] = b
	r.noteExtension(spec.Extension)
	return nil
}

// checkBehaviorRules holds a declarative behavior's rules (D103's step 5)
// to an object: the behaviors' core reads the vocabulary and refuses what
// it does not read when a host hands it the declaration.
func checkBehaviorRules(decl BehaviorDeclaration) error {
	if !decl.Declarative() {
		return nil
	}
	var rules map[string]json.RawMessage
	if err := json.Unmarshal(decl.Rules, &rules); err != nil || rules == nil {
		return fmt.Errorf("registry: behavior %s rules is an object of the declarative vocabulary's rules (D103)", decl.Name)
	}
	return nil
}

func ownerName(extension string) string {
	if extension == "" {
		return "the core"
	}
	return "extension " + extension
}

// checkBehaviorName holds a core behavior to a bare name and an
// extension's to "<extension>.<Name>".
func checkBehaviorName(name, extension string) error {
	if name == "" {
		return fmt.Errorf("registry: behavior declaration of %s has no name", ownerName(extension))
	}
	if extension == "" {
		if !behaviorBareName.MatchString(name) {
			return fmt.Errorf("registry: core behavior name %q is malformed: a core behavior is named by %s", name, behaviorNameDescriptor)
		}
		return nil
	}
	prefix, bare, qualified := strings.Cut(name, ".")
	if !qualified || prefix != extension {
		return fmt.Errorf("registry: behavior name %q of extension %s must be %s.<Name>", name, extension, extension)
	}
	if !behaviorBareName.MatchString(bare) {
		return fmt.Errorf("registry: behavior name %q is malformed: after %s. comes %s", name, extension, behaviorNameDescriptor)
	}
	return nil
}

// checkBehaviorRust holds a behavior's rules crate to what the project's
// rules crate can depend on and add (D103's step 5): only an extension's
// behavior names one, since the core's are the core's crate; the crate is
// a Cargo package name; its path is relative to the project,
// slash-separated and clean; and the register expression is a Rust path
// into the crate, called with no arguments or not.
func checkBehaviorRust(name, extension string, rust BehaviorRust) error {
	if !rust.Declared() {
		return nil
	}
	if extension == "" {
		return fmt.Errorf("registry: core behavior %s names Rust crate %q: the core's behaviors are the core's own crate", name, rust.Crate)
	}
	if !cargoPackageName.MatchString(rust.Crate) {
		return fmt.Errorf("registry: behavior %s Rust crate %q is not a Cargo package name: a letter, then letters, digits, '-' and '_', at most 64 characters", name, rust.Crate)
	}
	switch {
	case rust.Path == "":
		return fmt.Errorf("registry: behavior %s Rust crate %s has no path: the crate's directory relative to the project, the parent of the schemas root", name, rust.Crate)
	case strings.HasPrefix(rust.Path, "/") || filepath.IsAbs(rust.Path):
		return fmt.Errorf("registry: behavior %s Rust crate %s path %q is an absolute path: it is relative to the project, the parent of the schemas root", name, rust.Crate, rust.Path)
	case strings.Contains(rust.Path, "\\") || path.Clean(rust.Path) != rust.Path:
		return fmt.Errorf("registry: behavior %s Rust crate %s path %q is not a clean slash-separated path (%s)", name, rust.Crate, rust.Path, path.Clean(strings.ReplaceAll(rust.Path, "\\", "/")))
	}
	head, _, _ := strings.Cut(rust.Register, "::")
	if !rustRegisterExpr.MatchString(rust.Register) || head != rust.Ident() {
		return fmt.Errorf("registry: behavior %s Rust register %q is not a path into crate %s: %s::<Name>, or a call of one with no arguments", name, rust.Register, rust.Crate, rust.Ident())
	}
	return nil
}

// checkBehaviorCreateParams holds a create params schema to an object
// schema whose "additionalProperties" is false or a schema. Unlike an
// operation's parameters, a create's may be keyed by names the config
// gives (a link's name), so the schema may admit further keys, but it
// checks each one's value.
func checkBehaviorCreateParams(decl BehaviorDeclaration) error {
	if len(decl.CreateParamsSchema) == 0 {
		return nil
	}
	if _, err := compileSchema(decl.CreateParamsSchema, "superschematic://behaviors/"+decl.Name+"/createParams.json"); err != nil {
		return fmt.Errorf("registry: behavior %s createParamsSchema: %w", decl.Name, err)
	}
	var params struct {
		Type                 any `json:"type"`
		AdditionalProperties any `json:"additionalProperties"`
	}
	if err := json.Unmarshal(decl.CreateParamsSchema, &params); err != nil || params.Type != "object" {
		return fmt.Errorf("registry: behavior %s createParamsSchema must be an object schema (\"type\": \"object\")", decl.Name)
	}
	if _, isSchema := params.AdditionalProperties.(map[string]any); params.AdditionalProperties != false && !isSchema {
		return fmt.Errorf("registry: behavior %s createParamsSchema must set \"additionalProperties\": false or a schema, so no create parameter goes unchecked", decl.Name)
	}
	return nil
}

// checkBehaviorPurges holds the deadlines that purge a soft-deleted row
// (#1360) to a camelCase name each, named once, on a behavior that arms
// deadlines and has a Rust implementation: no declarative rule runs on a
// delete, where one is armed.
func checkBehaviorPurges(decl BehaviorDeclaration) error {
	if len(decl.Purges) == 0 {
		return nil
	}
	if !decl.ArmsDeadlines {
		return fmt.Errorf("registry: behavior %s purges by a deadline (%s) and arms none: set \"armsDeadlines\": true", decl.Name, strings.Join(decl.Purges, ", "))
	}
	if decl.Declarative() {
		return fmt.Errorf("registry: behavior %s purges by a deadline (%s) and its rules are declarative, and none of them runs on a delete, which arms one", decl.Name, strings.Join(decl.Purges, ", "))
	}
	seen := map[string]bool{}
	for _, name := range decl.Purges {
		if !behaviorFieldName.MatchString(name) {
			return fmt.Errorf("registry: behavior %s purges deadline %q, which is not an identifier", decl.Name, name)
		}
		if seen[name] {
			return fmt.Errorf("registry: behavior %s purges deadline %q twice", decl.Name, name)
		}
		seen[name] = true
	}
	return nil
}

func checkBehaviorFields(decl BehaviorDeclaration) error {
	seen := map[string]bool{}
	for _, field := range decl.Fields {
		if !behaviorFieldName.MatchString(field.Name) {
			return fmt.Errorf("registry: behavior %s field name %q is not an identifier", decl.Name, field.Name)
		}
		if seen[field.Name] {
			return fmt.Errorf("registry: behavior %s declares field %q twice", decl.Name, field.Name)
		}
		seen[field.Name] = true
		if field.PerReader && !field.Volatile {
			return fmt.Errorf("registry: behavior %s field %s is perReader but not volatile: a value each reader reads its own of is computed at a read", decl.Name, field.Name)
		}
		if field.Type != "" && field.Volatile {
			return fmt.Errorf("registry: behavior %s field %s is volatile and has a type: a value computed at a read takes no column", decl.Name, field.Name)
		}
		if field.Optional && field.Volatile {
			return fmt.Errorf("registry: behavior %s field %s is optional and volatile: only a value field the behavior keeps is optional", decl.Name, field.Name)
		}
		if field.Optional && field.Name != decl.Value {
			return fmt.Errorf("registry: behavior %s field %s is optional, and only its value field may be: every other field a table takes is optional already", decl.Name, field.Name)
		}
		if field.FromCreate && field.Name != decl.Value {
			return fmt.Errorf("registry: behavior %s field %s is fromCreate, and only its value field may be: a create gives a field anchor's value alone", decl.Name, field.Name)
		}
		if field.RowKey {
			return fmt.Errorf("registry: behavior %s field %s is rowKey, and only a shared table's field may be: a row's own fields hold no other row's key", decl.Name, field.Name)
		}
	}
	if decl.Value != "" && !seen[decl.Value] {
		return fmt.Errorf("registry: behavior %s value %q is not one of its fields", decl.Name, decl.Value)
	}
	return nil
}

// checkBehaviorTables holds each sub-table a behavior declares to its rule
// (D103): a camelCase name declared once; a key that names one of its
// fields, typed string; fields that are identifiers, each declared once and
// typed, none volatile or per reader, since a sub-table's row is stored,
// and none named id, the surrogate key the build gives every sub-table.
func checkBehaviorTables(decl BehaviorDeclaration) error {
	seen := map[string]bool{}
	for _, table := range decl.Tables {
		if !behaviorOperationName.MatchString(table.Name) {
			return fmt.Errorf("registry: behavior %s table %q is not camelCase", decl.Name, table.Name)
		}
		if seen[table.Name] {
			return fmt.Errorf("registry: behavior %s table %s is declared twice", decl.Name, table.Name)
		}
		seen[table.Name] = true
		if table.Scope != "" && table.Scope != TableScopeInstance && table.Scope != TableScopeSchema {
			return fmt.Errorf("registry: behavior %s table %s scope %q is neither %s nor %s", decl.Name, table.Name, table.Scope, TableScopeInstance, TableScopeSchema)
		}
		fields := map[string]BehaviorField{}
		for _, field := range table.Fields {
			switch {
			case !behaviorFieldName.MatchString(field.Name):
				return fmt.Errorf("registry: behavior %s table %s field name %q is not an identifier", decl.Name, table.Name, field.Name)
			case field.Name == "id":
				return fmt.Errorf("registry: behavior %s table %s declares a field id, the surrogate key the build gives every sub-table: name it otherwise", decl.Name, table.Name)
			case fields[field.Name].Name != "":
				return fmt.Errorf("registry: behavior %s table %s declares field %q twice", decl.Name, table.Name, field.Name)
			case field.Type == "":
				return fmt.Errorf("registry: behavior %s table %s field %s has no type: a sub-table's field is a column", decl.Name, table.Name, field.Name)
			case field.Volatile || field.PerReader:
				return fmt.Errorf("registry: behavior %s table %s field %s is volatile: a sub-table's field is stored", decl.Name, table.Name, field.Name)
			case field.Optional || field.FromCreate:
				return fmt.Errorf("registry: behavior %s table %s field %s is optional or fromCreate, which only a value field is", decl.Name, table.Name, field.Name)
			case field.RowKey && (!table.Shared() || field.Name == table.Key || field.Type != "string"):
				return fmt.Errorf("registry: behavior %s table %s field %s is rowKey, which only a shared table's field other than its key is, typed string", decl.Name, table.Name, field.Name)
			}
			fields[field.Name] = field
		}
		key, ok := fields[table.Key]
		switch {
		case !ok:
			return fmt.Errorf("registry: behavior %s table %s key %q is not one of its fields", decl.Name, table.Name, table.Key)
		case key.Type != "string":
			return fmt.Errorf("registry: behavior %s table %s key %s is of type %s: a sub-table's key is a string", decl.Name, table.Name, table.Key, key.Type)
		}
	}
	return nil
}

// behaviorFieldBuiltins are the builtin types a behavior's field may take
// beside the catalog's scalars: those sqlutil.ScalarSQLTypes maps.
var behaviorFieldBuiltins = []string{"string", "number", "boolean"}

// checkBehaviorFieldTypes holds every declared field's type to a builtin
// or a scalar of the registry's catalog (D103). Finalize runs it, after an
// extension's catalog has registered.
func (r *Registry) checkBehaviorFieldTypes() error {
	catalog := r.Scalars()
	for _, b := range r.Behaviors() {
		for _, field := range b.Fields {
			if field.Type == "" || slices.Contains(behaviorFieldBuiltins, field.Type) {
				continue
			}
			if _, ok := catalog.Scalar(field.Type); !ok {
				return fmt.Errorf("registry: behavior %s field %s type %q is neither a builtin (%s) nor a scalar of the catalog", b.Name, field.Name, field.Type, strings.Join(behaviorFieldBuiltins, ", "))
			}
		}
		for _, table := range b.Tables {
			for _, field := range table.Fields {
				if slices.Contains(behaviorFieldBuiltins, field.Type) {
					continue
				}
				if _, ok := catalog.Scalar(field.Type); !ok {
					return fmt.Errorf("registry: behavior %s table %s field %s type %q is neither a builtin (%s) nor a scalar of the catalog", b.Name, table.Name, field.Name, field.Type, strings.Join(behaviorFieldBuiltins, ", "))
				}
			}
		}
	}
	return nil
}

func checkBehaviorOperations(decl BehaviorDeclaration) error {
	seen := map[string]bool{}
	for _, op := range decl.Operations {
		if !behaviorOperationName.MatchString(op.Name) {
			return fmt.Errorf("registry: behavior %s operation name %q is not camelCase", decl.Name, op.Name)
		}
		if slices.Contains(builtinOperations, op.Name) {
			return fmt.Errorf("registry: behavior %s operation %q has the name of an operation the engine serves on a schema (%s)", decl.Name, op.Name, strings.Join(builtinOperations, ", "))
		}
		if seen[op.Name] {
			return fmt.Errorf("registry: behavior %s declares operation %q twice", decl.Name, op.Name)
		}
		seen[op.Name] = true
		if op.Scope != "" && op.Scope != OperationScopeInstance && op.Scope != OperationScopeSchema && op.Scope != OperationScopeNamespace {
			return fmt.Errorf("registry: behavior %s operation %s scope %q is not %q, %q or %q", decl.Name, op.Name, op.Scope, OperationScopeInstance, OperationScopeSchema, OperationScopeNamespace)
		}
		if op.Scope == OperationScopeNamespace {
			if err := checkNamespaceOperation(decl, op); err != nil {
				return err
			}
		} else if err := checkBesideOperation(decl, op); err != nil {
			return err
		}
		if err := checkLevel(decl, op); err != nil {
			return err
		}
		if err := checkAsks(decl, op); err != nil {
			return err
		}
		for _, s := range []struct {
			key    string
			schema json.RawMessage
		}{{"paramsSchema", op.ParamsSchema}, {"resultSchema", op.ResultSchema}} {
			if len(s.schema) == 0 {
				return fmt.Errorf("registry: behavior %s operation %s has no %s", decl.Name, op.Name, s.key)
			}
			if _, err := compileSchema(s.schema, "superschematic://behaviors/"+decl.Name+"/operations/"+op.Name+"/"+s.key+".json"); err != nil {
				return fmt.Errorf("registry: behavior %s operation %s %s: %w", decl.Name, op.Name, s.key, err)
			}
		}
		object, closed := closedObjectSchema(op.ParamsSchema)
		if !object {
			return fmt.Errorf("registry: behavior %s operation %s paramsSchema must be an object schema (\"type\": \"object\")", decl.Name, op.Name)
		}
		if !closed {
			return fmt.Errorf("registry: behavior %s operation %s paramsSchema must set \"additionalProperties\": false, so its parameters are exactly the ones it declares", decl.Name, op.Name)
		}
	}
	return nil
}

// checkBehaviorEvents holds each event to its rule (D104): a camelCase
// kind, an operation name's, declared once, and a payloadSchema that
// compiles and is an object schema that sets "additionalProperties": false,
// as a paramsSchema is, so no member of a payload goes untyped.
func checkBehaviorEvents(decl BehaviorDeclaration) error {
	seen := map[string]bool{}
	for _, event := range decl.Events {
		if !behaviorOperationName.MatchString(event.Kind) {
			return fmt.Errorf("registry: behavior %s event kind %q is not camelCase: a letter a-z, then letters and digits", decl.Name, event.Kind)
		}
		if seen[event.Kind] {
			return fmt.Errorf("registry: behavior %s declares event %q twice", decl.Name, event.Kind)
		}
		seen[event.Kind] = true
		if len(event.PayloadSchema) == 0 {
			return fmt.Errorf("registry: behavior %s event %s has no payloadSchema", decl.Name, event.Kind)
		}
		if _, err := compileSchema(event.PayloadSchema, "superschematic://behaviors/"+decl.Name+"/events/"+event.Kind+".json"); err != nil {
			return fmt.Errorf("registry: behavior %s event %s payloadSchema: %w", decl.Name, event.Kind, err)
		}
		object, closed := closedObjectSchema(event.PayloadSchema)
		if !object {
			return fmt.Errorf("registry: behavior %s event %s payloadSchema must be an object schema (\"type\": \"object\")", decl.Name, event.Kind)
		}
		if !closed {
			return fmt.Errorf("registry: behavior %s event %s payloadSchema must set \"additionalProperties\": false, so no member of a payload goes untyped", decl.Name, event.Kind)
		}
	}
	return nil
}

// A compiled extension may use the built-in contracts and define its
// own in its namespace. An ask may cross namespaces. Finalize checks
// its provider once all the extensions have registered.
func checkBehaviorContracts(decl BehaviorDeclaration, spec BehaviorSpec) error {
	seen := map[string]bool{}
	for _, contract := range decl.Contracts {
		owner, name, qualified := strings.Cut(contract.Name, ".")
		if qualified {
			if owner == "" || !behaviorBareName.MatchString(name) || spec.Extension == "" || (contract.Role == ContractRoleImplements && owner != spec.Extension) {
				return fmt.Errorf("registry: behavior %s cannot declare contract %q: an extension defines contracts as <extension>.<Name> in its own namespace", decl.Name, contract.Name)
			}
		} else if !slices.Contains(Contracts, contract.Name) {
			return fmt.Errorf("registry: behavior %s names contract %q, which is not one the behaviors' core defines (%s)", decl.Name, contract.Name, strings.Join(Contracts, ", "))
		}
		if contract.Role != ContractRoleImplements && contract.Role != ContractRoleAsks {
			return fmt.Errorf("registry: behavior %s contract %s role %q is not \"implements\" or \"asks\"", decl.Name, contract.Name, contract.Role)
		}
		if seen[contract.Name] {
			return fmt.Errorf("registry: behavior %s names contract %s twice", decl.Name, contract.Name)
		}
		seen[contract.Name] = true
		if spec.Extension != "" {
			if !spec.Rules.Declared() || decl.Declarative() {
				return fmt.Errorf("registry: behavior %s needs a Rust rules crate to use contract %s", decl.Name, contract.Name)
			}
			if contract.Name == "Supply" && contract.Role == ContractRoleImplements {
				if err := checkSupplyOperations(decl); err != nil {
					return err
				}
			}
			continue
		}
		if contract.Role == ContractRoleAsks && spec.Package != RulesPackage && !slices.Contains(contractsEnginesMeet, contract.Name) {
			return fmt.Errorf("registry: behavior %s asks contract %s, which only a behavior the behaviors' core alone implements (package %s) asks: an engine asks no contract", decl.Name, contract.Name, RulesPackage)
		}
	}
	return nil
}

// Counted supplies additionally support returnFor. A time-based supply
// (Calendar, for example) has nothing to return after commitment.
func checkSupplyOperations(decl BehaviorDeclaration) error {
	for _, name := range []string{"holdFor", "commitFor", "releaseFor", "checkHold", "returnFor"} {
		i := slices.IndexFunc(decl.Operations, func(op BehaviorOperation) bool { return op.Name == name })
		if i < 0 && name == "returnFor" {
			continue
		}
		writes := name != "checkHold"
		if i >= 0 {
			op := decl.Operations[i]
			if (op.Scope == "" || op.Scope == "instance") && !op.Beside && op.Writes == writes {
				continue
			}
		}
		return fmt.Errorf("registry: behavior %s implements Supply and must expose row operation %s with writes=%t", decl.Name, name, writes)
	}
	return nil
}

// checkBehaviorSignals holds each signal to its rule (D77): a camelCase
// name declared once, a paramsSchema that compiles, and an access of read,
// write or operation.
func checkBehaviorSignals(decl BehaviorDeclaration) error {
	seen := map[string]bool{}
	for _, signal := range decl.Signals {
		if !behaviorOperationName.MatchString(signal.Name) {
			return fmt.Errorf("registry: behavior %s signal name %q is not camelCase", decl.Name, signal.Name)
		}
		if seen[signal.Name] {
			return fmt.Errorf("registry: behavior %s declares signal %q twice", decl.Name, signal.Name)
		}
		seen[signal.Name] = true
		if len(signal.ParamsSchema) == 0 {
			return fmt.Errorf("registry: behavior %s signal %s has no paramsSchema", decl.Name, signal.Name)
		}
		if _, err := compileSchema(signal.ParamsSchema, "superschematic://behaviors/"+decl.Name+"/signals/"+signal.Name+"/paramsSchema.json"); err != nil {
			return fmt.Errorf("registry: behavior %s signal %s paramsSchema: %w", decl.Name, signal.Name, err)
		}
		switch signal.Access {
		case SignalAccessRead, SignalAccessWrite, SignalAccessOperation:
		default:
			return fmt.Errorf("registry: behavior %s signal %s access %q is not %q, %q or %q", decl.Name, signal.Name, signal.Access, SignalAccessRead, SignalAccessWrite, SignalAccessOperation)
		}
	}
	return nil
}

// Logged reports whether the operation appends an event when it writes:
// every operation but a beside one that declares "log": false.
func (op BehaviorOperation) Logged() bool {
	return op.Log == nil || *op.Log
}

// checkNamespaceOperation holds a namespace operation to its rule (D77): it
// runs on no instance, so it is never beside one, and it appends no event,
// so it says nothing of one.
func checkNamespaceOperation(decl BehaviorDeclaration, op BehaviorOperation) error {
	if op.Beside {
		return fmt.Errorf("registry: behavior %s operation %s has scope %q and is beside the instance: a namespace operation runs on no instance", decl.Name, op.Name, OperationScopeNamespace)
	}
	if op.Log != nil {
		return fmt.Errorf("registry: behavior %s operation %s has scope %q and sets \"log\": a namespace operation appends no event", decl.Name, op.Name, OperationScopeNamespace)
	}
	return nil
}

// AsksRead reports whether the access policy is asked read for the
// operation though it writes (D77, "asks": "read").
func (op BehaviorOperation) AsksRead() bool {
	return op.Asks == OperationAsksRead
}

// checkAsks holds an operation's asks to its rule (D77): only "read", and
// only on a beside operation that appends no event, which writes nothing
// anyone but its caller reads.
func checkAsks(decl BehaviorDeclaration, op BehaviorOperation) error {
	if op.Asks == "" {
		return nil
	}
	if op.Asks != OperationAsksRead {
		return fmt.Errorf("registry: behavior %s operation %s asks %q: the only value is %q", decl.Name, op.Name, op.Asks, OperationAsksRead)
	}
	if !op.Beside || op.Logged() {
		return fmt.Errorf("registry: behavior %s operation %s asks %q and is not beside the instance with \"log\": false: only an operation that writes its caller's own state, and appends no event, asks read", decl.Name, op.Name, OperationAsksRead)
	}
	return nil
}

// AudienceLevel is the level of an @audience the operation needs on a row
// of a table that lists levels (#1324): the one it declares, else read for
// one that writes nothing or asks read, and edit for any other.
func (op BehaviorOperation) AudienceLevel() string {
	switch {
	case op.Level != "":
		return op.Level
	case !op.Writes || op.AsksRead():
		return ir.LevelRead
	}
	return ir.LevelEdit
}

// checkLevel holds an operation's level to its rule (#1324): a level of
// @audience, on an operation of a row; one that writes other than its
// caller's own state needs more than read.
func checkLevel(decl BehaviorDeclaration, op BehaviorOperation) error {
	switch {
	case op.Level == "":
		return nil
	case !slices.Contains(ir.AudienceLevels, op.Level):
		return fmt.Errorf("registry: behavior %s operation %s level %q is none of %v", decl.Name, op.Name, op.Level, ir.AudienceLevels)
	case op.Scope != "" && op.Scope != OperationScopeInstance:
		return fmt.Errorf("registry: behavior %s operation %s has the level %s and the scope %s: a level is what its caller needs on a row, so only an operation of one declares it", decl.Name, op.Name, op.Level, op.Scope)
	case op.Level == ir.LevelRead && op.Writes && !op.AsksRead():
		return fmt.Errorf("registry: behavior %s operation %s writes and has the level read: declare comment or edit, or \"asks\": \"read\" for one that writes its caller's own state", decl.Name, op.Name)
	}
	return nil
}

// checkBesideOperation holds a beside operation to its rule (D77): it
// writes, on an instance, and its behavior's fields are all volatile, since
// no event records their moves; only a beside operation appends no event,
// and only one creates rows (#1360). One that creates rows moves no field of
// a row that was there, so it asks nothing of its behavior's fields.
func checkBesideOperation(decl BehaviorDeclaration, op BehaviorOperation) error {
	if !op.Beside {
		if op.Creates {
			return fmt.Errorf("registry: behavior %s operation %s sets \"creates\" and is not beside the instance: an operation that writes its row may create others without saying so", decl.Name, op.Name)
		}
		if !op.Logged() {
			return fmt.Errorf("registry: behavior %s operation %s sets \"log\": false and is not beside the instance: only a beside operation appends no event", decl.Name, op.Name)
		}
		return nil
	}
	if !op.Writes {
		return fmt.Errorf("registry: behavior %s operation %s is beside the instance and does not write: a beside operation declares \"writes\": true", decl.Name, op.Name)
	}
	if op.Scope == OperationScopeSchema {
		return fmt.Errorf("registry: behavior %s operation %s is beside the instance and has scope %q: a beside operation runs on an instance", decl.Name, op.Name, OperationScopeSchema)
	}
	if op.Creates {
		return nil
	}
	for _, field := range decl.Fields {
		if !field.Volatile {
			return fmt.Errorf("registry: behavior %s field %s is not volatile, and operation %s is beside the instance: a behavior with a beside operation declares every field volatile, since no event records its moves", decl.Name, field.Name, op.Name)
		}
	}
	return nil
}

// closedObjectSchema reports whether a JSON Schema is an object schema
// ("type": "object") and whether it sets "additionalProperties": false.
func closedObjectSchema(raw json.RawMessage) (object, closed bool) {
	var schema struct {
		Type                 any `json:"type"`
		AdditionalProperties any `json:"additionalProperties"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil || schema.Type != "object" {
		return false, false
	}
	return true, schema.AdditionalProperties == false
}

// checkBehaviorPrecondition holds a preconditionSchema to the rule of a
// paramsSchema: it compiles, and it is a closed object schema, so a guard
// reads exactly the members it declares.
func checkBehaviorPrecondition(decl BehaviorDeclaration) error {
	if len(decl.PreconditionSchema) == 0 {
		return nil
	}
	if _, err := compileSchema(decl.PreconditionSchema, "superschematic://behaviors/"+decl.Name+"/precondition.json"); err != nil {
		return fmt.Errorf("registry: behavior %s preconditionSchema: %w", decl.Name, err)
	}
	object, closed := closedObjectSchema(decl.PreconditionSchema)
	if !object {
		return fmt.Errorf("registry: behavior %s preconditionSchema must be an object schema (\"type\": \"object\")", decl.Name)
	}
	if !closed {
		return fmt.Errorf("registry: behavior %s preconditionSchema must set \"additionalProperties\": false, so its members are exactly the ones it declares", decl.Name)
	}
	return nil
}

// checkBehaviorVetoes holds each veto code to lowercase snake case of at
// most 64 characters, listed once.
func checkBehaviorVetoes(decl BehaviorDeclaration) error {
	seen := map[string]bool{}
	for _, veto := range decl.Vetoes {
		if len(veto.Code) > 64 || !behaviorVetoCode.MatchString(veto.Code) {
			return fmt.Errorf("registry: behavior %s veto code %q is not lowercase snake case of at most 64 characters", decl.Name, veto.Code)
		}
		if seen[veto.Code] {
			return fmt.Errorf("registry: behavior %s declares veto code %q twice", decl.Name, veto.Code)
		}
		seen[veto.Code] = true
	}
	return nil
}

// checkBehaviorReferences is Finalize's pass over the behaviors: requires
// and conflicts name registered behaviors other than the declaring one, no
// behavior both requires and conflicts with another, every operation's
// invocation policy is a value of the policy in force, and behaviors that
// name one rules crate name it at one path, since the project's rules
// crate depends on each crate once.
func (r *Registry) checkBehaviorReferences() error {
	policy := r.ToolInvocationPolicy()
	crates := map[string]Behavior{}
	behaviors := r.Behaviors()
	providers := map[string]bool{}
	for _, b := range behaviors {
		for _, c := range b.Contracts {
			if c.Role == ContractRoleImplements {
				providers[c.Name] = true
			}
		}
	}
	for _, b := range behaviors {
		for _, c := range b.Contracts {
			if c.Role == ContractRoleAsks && strings.Contains(c.Name, ".") && !providers[c.Name] {
				return fmt.Errorf("registry: behavior %s asks contract %s, which no registered behavior implements", b.Name, c.Name)
			}
		}
		if b.Rules.Declared() {
			if first, seen := crates[b.Rules.Crate]; seen && first.Rules.Path != b.Rules.Path {
				return fmt.Errorf("registry: behaviors %s and %s name Rust crate %s at two paths, %q and %q", first.Name, b.Name, b.Rules.Crate, first.Rules.Path, b.Rules.Path)
			} else if !seen {
				crates[b.Rules.Crate] = b
			}
		}
		for _, list := range []struct {
			key   string
			names []string
		}{{"requires", b.Requires}, {"conflicts", b.Conflicts}} {
			for _, name := range list.names {
				if name == b.Name {
					return fmt.Errorf("registry: behavior %s %s itself", b.Name, list.key)
				}
				if _, ok := r.behaviors[name]; !ok {
					return fmt.Errorf("registry: behavior %s %s %q, which is not a registered behavior (registered: %s)", b.Name, list.key, name, strings.Join(r.BehaviorNames(), ", "))
				}
			}
		}
		for _, name := range b.Requires {
			if slices.Contains(b.Conflicts, name) {
				return fmt.Errorf("registry: behavior %s both requires and conflicts with %s", b.Name, name)
			}
		}
		for _, op := range b.Operations {
			if op.InvocationPolicy != "" && !slices.Contains(policy.Values, op.InvocationPolicy) {
				return fmt.Errorf("registry: behavior %s operation %s invocationPolicy %q is not a value of the %s policy (%s)", b.Name, op.Name, op.InvocationPolicy, policy.Key, strings.Join(policy.Values, ", "))
			}
		}
	}
	return nil
}

// Behavior returns the behavior registered under name.
func (r *Registry) Behavior(name string) (Behavior, bool) {
	b, ok := r.behaviors[name]
	return b, ok
}

// Behaviors returns every registered behavior, sorted by name: the order
// the data-form JSON Schema lists them in.
func (r *Registry) Behaviors() []Behavior {
	out := make([]Behavior, 0, len(r.behaviors))
	for _, b := range r.behaviors {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// BehaviorNames returns the registered behavior names, sorted.
func (r *Registry) BehaviorNames() []string {
	names := make([]string, 0, len(r.behaviors))
	for name := range r.behaviors {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// ConfigRequired reports whether a type that lists the behavior must give
// a config: the behavior has a config schema that rejects {}.
func (b Behavior) ConfigRequired() bool {
	return b.configRequired
}

// ValidateConfig checks a type's config of the behavior against its
// config schema. An absent config is checked as {}, the value a config of
// {} is stored as. A behavior without a config schema takes no config.
func (b Behavior) ValidateConfig(config json.RawMessage) error {
	return validateOptionalObject(b.config, config, "behavior "+b.Name, "config")
}

// validateOptionalObject checks raw, the config of a behavior or the
// settings of a bundle (what, owner's), against schema. Absent, raw is
// checked as {}; with no schema, only {} passes. owner and what name the
// value in each error.
func validateOptionalObject(schema *validator.Schema, raw json.RawMessage, owner, what string) error {
	instance := any(map[string]any{})
	if len(raw) > 0 {
		decoded, err := validator.UnmarshalJSON(bytes.NewReader(raw))
		if err != nil {
			return fmt.Errorf("%s %s: %w", owner, what, err)
		}
		instance = decoded
	}
	if schema == nil {
		if m, ok := instance.(map[string]any); ok && len(m) == 0 {
			return nil
		}
		return fmt.Errorf("%s takes no %s", owner, what)
	}
	if err := schema.Validate(instance); err != nil {
		return fmt.Errorf("%s %s: %w", owner, what, err)
	}
	return nil
}

// behaviorDecorator is @behavior(name, config?) from @superschematic/schema,
// the TypeScript authoring form of a type's behaviors. Each use appends one
// ir.BehaviorRef to the type, so several on one class apply in source
// order. The name must be a registered behavior and the config, canonical
// as the data forms store it, must pass its config schema; verify checks
// the list as a whole. lookup and names read the registry when Apply runs,
// after every extension has registered.
func behaviorDecorator(lookup func(string) (Behavior, bool), names func() []string) DecoratorSpec {
	return DecoratorSpec{
		Name: "behavior", Packages: []string{pkgSchema}, Target: TargetType,
		Apply: func(n Node, args []any, _ Site) error {
			if len(args) == 0 || len(args) > 2 {
				return fmt.Errorf("@behavior takes a behavior name and an optional config")
			}
			name, ok := args[0].(string)
			if !ok {
				return ArgErrorf(0, "@behavior takes the behavior's name as a string literal")
			}
			behavior, ok := lookup(name)
			if !ok {
				known := "none are registered"
				if registered := names(); len(registered) > 0 {
					known = "registered: " + strings.Join(registered, ", ")
				}
				return ArgErrorf(0, "type %s: behavior %q is not a registered behavior (%s)", n.Type.Name, name, known)
			}
			for _, listed := range n.Type.Behaviors {
				if listed.Name == name {
					return fmt.Errorf("type %s lists behavior %s twice", n.Type.Name, name)
				}
			}
			refs := []ir.BehaviorRef{{Name: name}}
			if len(args) == 2 {
				raw, err := json.Marshal(args[1])
				if err != nil {
					return ArgErrorf(1, "behavior %s config: %v", name, err)
				}
				refs[0].Config = raw
			}
			if err := ir.CanonicalizeBehaviors(refs); err != nil {
				return err
			}
			if err := behavior.ValidateConfig(refs[0].Config); err != nil {
				if len(args) == 2 {
					return ArgErrorf(1, "type %s: %s", n.Type.Name, err)
				}
				return fmt.Errorf("type %s: %w", n.Type.Name, err)
			}
			n.Type.Behaviors = append(n.Type.Behaviors, refs[0])
			return nil
		},
	}
}
