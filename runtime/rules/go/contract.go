package rules

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// The JSON contract of the pure core (D103), as superschematic-rules reads
// and writes it, in serde's shape for each Rust type: Go mirrors of
// @superschematic/rules's contract.ts. Every value that is the core's JSON
// (a config, parameters, a result, an own or owned value, details) stays
// json.RawMessage, so a number keeps its text and an object its members'
// order, as the core's JSON features keep them. The enums the core's README
// calls open (ReadRequest's kinds, Step, Outcome, RowWrite) are read
// without refusing a kind the binding does not know; the adapter refuses
// the command as internal instead.

// Anchor is where a use is anchored: Field "" is the whole type, which
// writes as "type"; otherwise {"field": Field}. Always written.
type Anchor struct{ Field string }

// MarshalJSON writes the anchor as serde writes the core's: "type", or
// {"field": name}.
func (a Anchor) MarshalJSON() ([]byte, error) {
	if a.Field == "" {
		return []byte(`"type"`), nil
	}
	return json.Marshal(struct {
		Field string `json:"field"`
	}{a.Field})
}

// UnmarshalJSON reads the anchor as serde reads the core's; null is the
// whole type, as an absent anchor is.
func (a *Anchor) UnmarshalJSON(data []byte) error {
	if string(bytes.TrimSpace(data)) == "null" {
		a.Field = ""
		return nil
	}
	var whole string
	if json.Unmarshal(data, &whole) == nil {
		if whole != "type" {
			return fmt.Errorf("rules: anchor %q is not \"type\" or {\"field\": name}", whole)
		}
		a.Field = ""
		return nil
	}
	var field struct {
		Field string `json:"field"`
	}
	if err := json.Unmarshal(data, &field); err != nil || field.Field == "" {
		return fmt.Errorf("rules: anchor %s is not \"type\" or {\"field\": name}", data)
	}
	a.Field = field.Field
	return nil
}

// UseSpec is one behavior on a type: superschematic_rules::UseSpec.
type UseSpec struct {
	Behavior string `json:"behavior"`
	// Config is the config as the schema gives it: nil when it gives none,
	// which the core checks as {}; "null" is a config given.
	Config json.RawMessage `json:"config,omitempty"`
	Anchor Anchor          `json:"anchor"`
}

// TypeSpec is a type the core runs: its name, its uses in list order, and
// its own fields, which a config that names a field is held to (a Timers
// field start).
type TypeSpec struct {
	Name        string      `json:"name"`
	Uses        []UseSpec   `json:"uses,omitempty"`
	Fields      []FieldSpec `json:"fields,omitempty"`
	ValidatedBy []string    `json:"validatedBy,omitempty"`
	// HeardBy are the types whose behaviors hear a write of this type's rows
	// on the rows of their own it concerns.
	HeardBy []string `json:"heardBy,omitempty"`
}

// FieldSpec is one own field of a type: superschematic_rules::FieldSpec.
type FieldSpec struct {
	Name string `json:"name"`
	// Type is its IR type's name (string, Temporal.DateTime).
	Type string `json:"type"`
	// DateTime is true for a field whose values are instants: epoch
	// milliseconds from a table's adapter.
	DateTime bool `json:"dateTime,omitempty"`
	// Relation is the to-one relation whose target's key the field holds
	// (projectId, the relation project to Project); nil for any other
	// field (D103).
	Relation *RelationSpec `json:"relation,omitempty"`
	// Schema is the field's JSON Schema, which a host gives for a field a
	// behavior hands a model: the output a deriver asks for a field Derived
	// derives (D73); nil for none.
	Schema json.RawMessage `json:"schema,omitempty"`
	// Uncopied is true for a field a copy of a row leaves out (#1360).
	Uncopied bool `json:"uncopied,omitempty"`
	// Owner is true for a field that names the row's owner, of its own and
	// not a stamp (@audience's owner): in a copy of a row it holds the
	// command's caller (#1360).
	Owner bool `json:"owner,omitempty"`
	// Unrestored is true for a field a restore of an earlier version of the
	// row leaves as it is (Revisions' restoreRevision, #1360).
	Unrestored bool `json:"unrestored,omitempty"`
	// Required is true for a field that takes no null, given where
	// Unrestored is, for a type that composes Revisions (#1360).
	Required bool `json:"required,omitempty"`
	// Structured is true for a field whose every value is an object or a
	// list, which a store may keep, and its adapter give, as its JSON text;
	// given for the types of a schema with formulas (#1314) and for the
	// fields a Retries names (#1260).
	Structured bool `json:"structured,omitempty"`
	// Secret is true for a Secret<T> field, which no operation's result
	// holds: Revisions leaves its value out of a revision and a proposal.
	Secret bool `json:"secret,omitempty"`
}

// RelationSpec is a to-one relation an own field holds the key of, as the
// core's spec names it: the relation field's name and its target type.
type RelationSpec struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// Caller is who makes a call: a subject and the permissions it holds;
// StandsIn for a service standing in for an end user, which holds none;
// ActingFor the subject it acts for (D77), which Provenance records (D73);
// Kind and ActingForKind what each is (D156), "" for a user; Agent the
// Agent whose run it is (D158); Teams the ids of the teams it belongs to
// (#735), which an audience may name; Assurance how the host verified it for the
// call (D200), which an Approvals requirement's proof reads; and Channel
// the channel kind the call came over (D157, #606), a reply's or an inbound
// message's, which Comments records as a message's via, "" for a call over
// the API. ExactPermissions says Permissions are the answers of the host's
// own matcher (D103): each permission the host asked it about and was
// granted. The core then holds the caller to those names alone, by
// equality, so it admits nothing the host's matcher would refuse.
type Caller struct {
	Subject       string     `json:"subject"`
	Permissions   []string   `json:"permissions,omitempty"`
	StandsIn      bool       `json:"standsIn,omitempty"`
	ActingFor     string     `json:"actingFor,omitempty"`
	Kind          string     `json:"kind,omitempty"`
	ActingForKind string     `json:"actingForKind,omitempty"`
	Agent         string     `json:"agent,omitempty"`
	Teams         []string   `json:"teams,omitempty"`
	Assurance     *Assurance `json:"assurance,omitempty"`
	Channel       string     `json:"channel,omitempty"`

	ExactPermissions bool `json:"exactPermissions,omitempty"`
}

// Holds reports whether the caller holds permission, as the behaviors' core
// asks it (superschematic_rules::Caller::holds): a service standing in for
// an end user holds none; a caller whose permissions are its host's
// matcher's answers (ExactPermissions) holds the names it was granted and
// nothing nested under one; any other holds what a permission of its own
// covers, itself and every name nested under it ("a.b" is covered by "a").
func (c Caller) Holds(permission string) bool {
	if c.StandsIn {
		return false
	}
	return slices.ContainsFunc(c.Permissions, func(held string) bool {
		return held == permission || !c.ExactPermissions && strings.HasPrefix(permission, held+".")
	})
}

// Assurance is how a host verified a caller for one call (D200): when its
// session last signed in, in epoch milliseconds, and whether the call
// carried a passkey assertion with user verification.
type Assurance struct {
	SignedInAt   *int64 `json:"signedInAt,omitempty"`
	UserVerified bool   `json:"userVerified,omitempty"`
}

// ActionKind is what an Action does.
type ActionKind string

// The kinds of Action.
const (
	ActionDefine  ActionKind = "define"
	ActionPublish ActionKind = "publish"
	ActionCreate  ActionKind = "create"
	ActionUpdate  ActionKind = "update"
	ActionDelete  ActionKind = "delete"
	// ActionRestore brings a soft-deleted row back (#1360), with a patch of
	// its own fields that lands with it: not_found for a key that names no
	// deleted row, a live one's among them.
	ActionRestore ActionKind = "restore"
	// ActionRead reads a row through the core as the caller (D104's step
	// 4, #713): {"kind","key"}, each use's fields it computes through its
	// reads, by use id, as the result. It runs no guard and writes nothing.
	ActionRead      ActionKind = "read"
	ActionOperation ActionKind = "operation"
	ActionDeadline  ActionKind = "deadline"
	// ActionChange is a change command (D103): a write of a row, whoever
	// made it, that the table's change queue hands the core.
	ActionChange ActionKind = "change"
	// ActionTableOperation is an operation of a use on the table as a whole
	// (D104), a command without a row: one its declaration's scope schema
	// gives. It reads rows through the reads across a table and writes them
	// only through the rows' own operations, and presents no preconditions.
	ActionTableOperation ActionKind = "tableOperation"
	// ActionSignal is a caller's signal about a row (D77's primitive 2):
	// the use whose behavior declares it, its name and its data. The core
	// holds it to the declaration and the data's size and shape, and writes
	// nothing; the change set's Signals hold the one sent, which the host
	// publishes after its commit.
	ActionSignal ActionKind = "signal"
	// ActionNamespaceOperation is an operation of the namespace as a whole
	// (D77's primitive 3), by its behavior and name: it runs on no type and
	// no row, over the types that compose the behavior and that the caller
	// may read (ReadKindComposing).
	ActionNamespaceOperation ActionKind = "namespaceOperation"
)

// ListOp is a concurrent-safe list delta for one own list field on an
// update command (superschematic_rules::ListOp, #814): ids to add, ids to
// remove, and an optional ceiling on the resulting length.
type ListOp struct {
	Add    []string `json:"add,omitempty"`
	Remove []string `json:"remove,omitempty"`
	Max    *int     `json:"max,omitempty"`
}

// Action is what a command does. MarshalJSON writes exactly its kind's
// members; UnmarshalJSON reads them.
type Action struct {
	Kind ActionKind
	// From is a publish's published version: {"kind","from"}, from null
	// when nil, a first version.
	From *TypeSpec
	// ID is a create's key in its wire form: {"kind","id","own","params"},
	// id null when "", own and params {} when nil.
	ID  string
	Own map[string]json.RawMessage
	// Params are a create's parameters, an object by use id, or an
	// operation's parameters; {} when nil.
	Params json.RawMessage
	// Key is the row of an update {"kind","key","patch","listOps"?} (patch
	// {} when nil, listOps omitted when empty), a delete {"kind","key"}, a
	// restore {"kind","key","patch"}, an operation or a deadline.
	Key     string
	Patch   map[string]json.RawMessage
	ListOps map[string]ListOp
	// UseID and Operation name an operation:
	// {"kind","key","useId","operation","params"}, or an operation of the
	// table as a whole, which names no key:
	// {"kind","useId","operation","params"}. UseID names a deadline's use
	// too.
	UseID     string
	Operation string
	// Name, At and Payload are a deadline's:
	// {"kind","key","useId","name","at","payload"}, payload null when nil.
	Name    string
	At      int64
	Payload json.RawMessage
	// Change is a change command's write of the row Key names:
	// {"kind","key","change"}.
	Change *RowChange
	// Data is a signal's data: {"kind","key","useId","name","data"}, data
	// {} when nil (D77's primitive 2).
	Data json.RawMessage
	// Behavior names an operation of the namespace's behavior:
	// {"kind","behavior","operation","params"} (D77's primitive 3).
	Behavior string
}

// RowChange is a write of a row as the core takes it (D103): what it did
// (insert, update or delete), when, in epoch milliseconds by the database's
// clock, and the row before it (nil for an insert) and after it (nil for a
// delete).
type RowChange struct {
	Write  string    `json:"write"`
	At     int64     `json:"at"`
	Before *RowImage `json:"before,omitempty"`
	After  *RowImage `json:"after,omitempty"`
	// Resume is where a command that ran the write before left off, as its
	// result gave it ({"resume": ...}, resumeOf): a write that concerns more
	// rows than one command judges is run again with it, until a result
	// gives none. Absent for the first command.
	Resume json.RawMessage `json:"resume,omitempty"`
}

// resumeOf is where a change command's result says it left off, nil for one
// that ran the write whole.
func resumeOf(result json.RawMessage) json.RawMessage {
	var left struct {
		Resume json.RawMessage `json:"resume"`
	}
	if json.Unmarshal(result, &left) != nil || isNull(left.Resume) {
		return nil
	}
	return left.Resume
}

// RowImage is a row's fields as a write found or left them, by the core's
// logical names: its own fields by name and its uses' owned fields by use
// id and declared name, a field with no value absent.
type RowImage struct {
	Own   map[string]json.RawMessage            `json:"own"`
	Owned map[string]map[string]json.RawMessage `json:"owned"`
}

// MarshalJSON writes the image with its own and owned fields, {} when nil.
func (i RowImage) MarshalJSON() ([]byte, error) {
	owned := i.Owned
	if owned == nil {
		owned = map[string]map[string]json.RawMessage{}
	}
	return json.Marshal(struct {
		Own   map[string]json.RawMessage            `json:"own"`
		Owned map[string]map[string]json.RawMessage `json:"owned"`
	}{objectOf(i.Own), owned})
}

// name is what a refusal names as refused: the operation's name, a table
// operation's, a deadline's, else the kind (change for a change command).
func (a Action) name() string {
	switch a.Kind {
	case ActionOperation, ActionTableOperation, ActionNamespaceOperation:
		return a.Operation
	case ActionDeadline, ActionSignal:
		return a.Name
	default:
		return string(a.Kind)
	}
}

// emptyObject is {}, what a nil object member writes as.
var emptyObject = json.RawMessage(`{}`)

// rawOr is raw, or fallback when raw is nil or empty.
func rawOr(raw json.RawMessage, fallback json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return fallback
	}
	return raw
}

// objectOf is a map as a JSON object, {} when nil.
func objectOf(values map[string]json.RawMessage) map[string]json.RawMessage {
	if values == nil {
		return map[string]json.RawMessage{}
	}
	return values
}

// MarshalJSON writes the action's kind and exactly its kind's members.
func (a Action) MarshalJSON() ([]byte, error) {
	switch a.Kind {
	case ActionDefine:
		return json.Marshal(struct {
			Kind ActionKind `json:"kind"`
		}{a.Kind})
	case ActionPublish:
		return json.Marshal(struct {
			Kind ActionKind `json:"kind"`
			From *TypeSpec  `json:"from"`
		}{a.Kind, a.From})
	case ActionCreate:
		var id *string
		if a.ID != "" {
			id = &a.ID
		}
		return json.Marshal(struct {
			Kind   ActionKind                 `json:"kind"`
			ID     *string                    `json:"id"`
			Own    map[string]json.RawMessage `json:"own"`
			Params json.RawMessage            `json:"params"`
		}{a.Kind, id, objectOf(a.Own), rawOr(a.Params, emptyObject)})
	case ActionUpdate:
		return json.Marshal(struct {
			Kind    ActionKind                 `json:"kind"`
			Key     string                     `json:"key"`
			Patch   map[string]json.RawMessage `json:"patch"`
			ListOps map[string]ListOp          `json:"listOps,omitempty"`
		}{a.Kind, a.Key, objectOf(a.Patch), a.ListOps})
	case ActionRestore:
		return json.Marshal(struct {
			Kind  ActionKind                 `json:"kind"`
			Key   string                     `json:"key"`
			Patch map[string]json.RawMessage `json:"patch"`
		}{a.Kind, a.Key, objectOf(a.Patch)})
	case ActionDelete, ActionRead:
		return json.Marshal(struct {
			Kind ActionKind `json:"kind"`
			Key  string     `json:"key"`
		}{a.Kind, a.Key})
	case ActionOperation:
		return json.Marshal(struct {
			Kind      ActionKind      `json:"kind"`
			Key       string          `json:"key"`
			UseID     string          `json:"useId"`
			Operation string          `json:"operation"`
			Params    json.RawMessage `json:"params"`
		}{a.Kind, a.Key, a.UseID, a.Operation, rawOr(a.Params, emptyObject)})
	case ActionTableOperation:
		return json.Marshal(struct {
			Kind      ActionKind      `json:"kind"`
			UseID     string          `json:"useId"`
			Operation string          `json:"operation"`
			Params    json.RawMessage `json:"params"`
		}{a.Kind, a.UseID, a.Operation, rawOr(a.Params, emptyObject)})
	case ActionDeadline:
		return json.Marshal(struct {
			Kind    ActionKind      `json:"kind"`
			Key     string          `json:"key"`
			UseID   string          `json:"useId"`
			Name    string          `json:"name"`
			At      int64           `json:"at"`
			Payload json.RawMessage `json:"payload"`
		}{a.Kind, a.Key, a.UseID, a.Name, a.At, rawOr(a.Payload, json.RawMessage(`null`))})
	case ActionChange:
		if a.Change == nil {
			return nil, fmt.Errorf("rules: a change of %s holds no write", a.Key)
		}
		return json.Marshal(struct {
			Kind   ActionKind `json:"kind"`
			Key    string     `json:"key"`
			Change *RowChange `json:"change"`
		}{a.Kind, a.Key, a.Change})
	case ActionSignal:
		return json.Marshal(struct {
			Kind  ActionKind      `json:"kind"`
			Key   string          `json:"key"`
			UseID string          `json:"useId"`
			Name  string          `json:"name"`
			Data  json.RawMessage `json:"data"`
		}{a.Kind, a.Key, a.UseID, a.Name, rawOr(a.Data, emptyObject)})
	case ActionNamespaceOperation:
		return json.Marshal(struct {
			Kind      ActionKind      `json:"kind"`
			Behavior  string          `json:"behavior"`
			Operation string          `json:"operation"`
			Params    json.RawMessage `json:"params"`
		}{a.Kind, a.Behavior, a.Operation, rawOr(a.Params, emptyObject)})
	default:
		return nil, fmt.Errorf("rules: no action of kind %q", a.Kind)
	}
}

// UnmarshalJSON reads an action of any kind the binding knows.
func (a *Action) UnmarshalJSON(data []byte) error {
	var wire struct {
		Kind      ActionKind                 `json:"kind"`
		From      *TypeSpec                  `json:"from"`
		ID        *string                    `json:"id"`
		Own       map[string]json.RawMessage `json:"own"`
		Params    json.RawMessage            `json:"params"`
		Key       string                     `json:"key"`
		Patch     map[string]json.RawMessage `json:"patch"`
		ListOps   map[string]ListOp          `json:"listOps"`
		UseID     string                     `json:"useId"`
		Operation string                     `json:"operation"`
		Name      string                     `json:"name"`
		At        int64                      `json:"at"`
		Payload   json.RawMessage            `json:"payload"`
		Change    *RowChange                 `json:"change"`
		Data      json.RawMessage            `json:"data"`
		Behavior  string                     `json:"behavior"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	out := Action{Kind: wire.Kind}
	switch wire.Kind {
	case ActionDefine:
	case ActionPublish:
		out.From = wire.From
	case ActionCreate:
		if wire.ID != nil {
			out.ID = *wire.ID
		}
		out.Own, out.Params = wire.Own, wire.Params
	case ActionUpdate:
		out.Key, out.Patch, out.ListOps = wire.Key, wire.Patch, wire.ListOps
	case ActionRestore:
		out.Key, out.Patch = wire.Key, wire.Patch
	case ActionDelete, ActionRead:
		out.Key = wire.Key
	case ActionOperation:
		out.Key, out.UseID, out.Operation, out.Params = wire.Key, wire.UseID, wire.Operation, wire.Params
	case ActionTableOperation:
		out.UseID, out.Operation, out.Params = wire.UseID, wire.Operation, wire.Params
	case ActionDeadline:
		out.Key, out.UseID, out.Name, out.At, out.Payload = wire.Key, wire.UseID, wire.Name, wire.At, wire.Payload
	case ActionChange:
		if wire.Change == nil {
			return fmt.Errorf("rules: a change of %s holds no write", wire.Key)
		}
		out.Key, out.Change = wire.Key, wire.Change
	case ActionSignal:
		out.Key, out.UseID, out.Name, out.Data = wire.Key, wire.UseID, wire.Name, wire.Data
	case ActionNamespaceOperation:
		out.Behavior, out.Operation, out.Params = wire.Behavior, wire.Operation, wire.Params
	default:
		return fmt.Errorf("rules: no action of kind %q", wire.Kind)
	}
	*a = out
	return nil
}

// Command is one command: who calls, when (epoch milliseconds), what, the
// host's id for the request, the same for every run of the command, and
// the caller's preconditions.
type Command struct {
	Caller  Caller `json:"caller"`
	Now     int64  `json:"now"`
	Action  Action `json:"action"`
	Request string `json:"request,omitempty"`
	// Preconditions are what the caller asserts of the row (D16, D104),
	// each use's entry by its use id: an implements use's id is its
	// behavior's name, so Lease's fencing token is {"Lease": {"token": 3}}.
	// The core checks them against each use's behavior before it reads the
	// row of an update, a delete, a restore or an operation, hands each use's guard
	// its own entry, and refuses any other command that presents one.
	// Empty for none.
	Preconditions Preconditions `json:"preconditions,omitempty"`
	// Namespace is the namespace the command runs in; empty reads as
	// "default", as an absent one does.
	Namespace string `json:"namespace,omitempty"`
}

// Preconditions are a command's preconditions, each use's entry by its use
// id (D16, D104), as Command.Preconditions takes them: a value of any Go
// type encoding/json writes as the entry's JSON (a generated
// <Type><Member>Precondition, a map, a json.RawMessage). Read from JSON,
// each entry is the json.RawMessage of its value, so its text reaches the
// core as it was written.
type Preconditions map[string]any

// UnmarshalJSON reads each use's entry as its JSON text; null is none.
func (p *Preconditions) UnmarshalJSON(data []byte) error {
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(data, &entries); err != nil {
		return fmt.Errorf("rules: preconditions are an object of each use's entry by its use id: %w", err)
	}
	if entries == nil {
		*p = nil
		return nil
	}
	out := make(Preconditions, len(entries))
	for id, entry := range entries {
		out[id] = entry
	}
	*p = out
	return nil
}

// ReadKind is what a ReadRequest asks for. The list is open: a kind the
// adapter does not know refuses the command as internal.
type ReadKind string

// The kinds of ReadRequest the adapter answers.
const (
	ReadKindRow     ReadKind = "row"
	ReadKindHasRows ReadKind = "hasRows"
	ReadKindSpec    ReadKind = "spec"
	ReadKindSubRows ReadKind = "subRows"
	// ReadKindCount is how many rows of one sub-table of one use on one row
	// meet Where, or how many it holds without one (#587): what a rule that
	// needs the number of a sub-table's rows and none of their values reads
	// (Stock's ledger, for its next sequence). The core cannot apply Where
	// to a number, so the adapter counts the rows that meet all of it, and
	// refuses a test it cannot map as internal.
	ReadKindCount ReadKind = "count"
	// ReadKindLinked is the rows of a type whose own field holds a key
	// (D103): what a rule over the rows that link to a row reads.
	ReadKindLinked ReadKind = "linked"
	// ReadKindHolding is the rows of a type whose use's owned field holds a
	// value (D104), answered as a linked read is: what a rule over the rows
	// a principal holds reads.
	ReadKindHolding ReadKind = "holding"
	// ReadKindRows is the live rows of a type (D104), each own field Equal
	// names holding its value, each row with the sub-table rows Tables
	// names, answered as a linked read is: what a rule over a table's rows
	// reads (Ordered's arrange).
	ReadKindRows ReadKind = "rows"
	// ReadKindRowsAsCaller is the rows a ReadKindRows read of the same
	// members asks for, those the command's caller may read alone
	// (Host.RowsFilter, or Host.ReadFilter without one, #1260), kept before
	// the page is cut: what an operation of the table reads to answer its
	// caller one of its rows (Pool's pick). It is a kind of its own, so an
	// adapter that does not know it refuses the command and never answers
	// every row.
	ReadKindRowsAsCaller ReadKind = "rowsAsCaller"
	// ReadKindNeighbor is the live row of a type next before or after Value
	// in the order of use UseID's owned field Field (#1316), answered as a
	// linked read is, with one row or none: among the rows whose own fields
	// Equal names hold its values and whose key is none of Except, the one
	// whose field holds the nearest value strictly on Side, and of rows
	// that hold one value the first by key. What a rule that places a row
	// beside another reads in place of the group (Ordered's moveBefore and
	// moveAfter). The core cannot tell the nearest row from rows it was not
	// answered, so the adapter answers it whole or refuses it as internal.
	ReadKindNeighbor ReadKind = "neighbor"
	// ReadKindAbove is the live rows above a row by its own field Field,
	// which holds the key of a row of the same type (#1360): the row that
	// field of row Key names, then the one that row's names, at most Depth,
	// nearest first, answered as a linked read is with each row's Depth and
	// More false. Row Key may be live or deleted, and is not answered. With
	// AsCaller a row the caller may not read is left out, and the walk goes
	// on past it.
	ReadKindAbove ReadKind = "above"
	// ReadKindBelow is the rows below a row by such a field (#1360): the
	// live ones whose field holds Key, then those whose field holds one of
	// theirs, at most Depth levels, by level and then by key, after Cursor
	// when it is not nil, at most Limit; with Deleted, the soft-deleted ones
	// alone. AsCaller and Write keep the rows as a row read's do. A cycle
	// ends the walk.
	ReadKindBelow ReadKind = "below"
	// ReadKindSharedRow is the row of a key of a use's shared table (D103's
	// step 4), UseID, Table and Key naming it: what a rule over the state a
	// behavior keeps for the table as a whole reads (Numbering's counts).
	ReadKindSharedRow ReadKind = "sharedRow"
	// ReadKindComposing is the live versions of the types that compose a
	// behavior and that the command's caller may read, in name order (D77's
	// primitive 3): what an operation of the namespace runs over. The
	// adapter answers its layout's types that compose it, since a table's
	// API authorizes.
	ReadKindComposing ReadKind = "composing"
	// ReadKindPermissions is the permissions each of Subjects holds now
	// (D200): what an Approvals requirement with recheckPermission reads of
	// the subjects who signed earlier. The adapter answers it from the
	// layout's identity tables (Layout.Permissions), and leaves out a
	// subject it cannot answer for, which the core holds to none.
	ReadKindPermissions ReadKind = "permissions"
)

// The sides of a value a neighbor read reads on (#1316).
const (
	// SideBefore is the nearest value below.
	SideBefore = "before"
	// SideAfter is the nearest value above.
	SideAfter = "after"
)

// LinkedPage is how many rows a linked read asks for at a time, the core's
// LINKED_PAGE.
const LinkedPage = 500

// ReadRequest is what the core asks the host to read: a row of a type by
// its key, whether a type has rows, a type's spec, the rows of one
// sub-table of one use on one row (UseID and Table name it) or one page of
// them (After, Descending, Limit and Without, #1360), one page of the rows
// of a type whose own field Field holds Key, one page of the rows of a type
// whose use UseID's owned field Field holds Value, or one page of the live
// rows of a type whose own fields Equal names hold its values, each with
// the sub-table rows Tables names (D104); a page in key order, at most
// Limit, after the key After when it is not ""; or the one row next before
// or after Value in the order of use UseID's owned field Field (#1316). A
// request holds a map and a list, so two compare by sameRequest.
type ReadRequest struct {
	Kind  ReadKind `json:"kind"`
	Type  string   `json:"type"`
	Key   string   `json:"key,omitempty"`
	UseID string   `json:"useId,omitempty"`
	Table string   `json:"table,omitempty"`
	Field string   `json:"field,omitempty"`
	// Value is a holding read's value, or the value a neighbor read reads
	// beside (#1316), its JSON text, which the request writes as the JSON
	// it is; "" for every other kind.
	Value string `json:"-"`
	// Equal is a read across a table's own fields and the values each holds
	// (D104), a null for a field that holds none: the one rule over a
	// table's rows an adapter learns, equality, bound as a command's own
	// value of the field binds. Nil for every other kind.
	Equal map[string]json.RawMessage `json:"equal,omitempty"`
	// Tables are the sub-tables a read across a table takes with each row,
	// each by its use's id and declared name (D104); nil for every other
	// kind.
	Tables []TableRef `json:"tables,omitempty"`
	// Where is a sub-table read's condition (#588): the rows it asks for
	// are those that meet it, and the adapter may answer more, since the
	// core keeps those alone; a count read's (#587), which the adapter
	// applies whole; nil for every rows of the sub-table, and for every
	// other kind.
	Where Condition `json:"where,omitempty"`
	// After is the key a page comes after, "" for the first: of the rows of
	// a type, or of a sub-table read (#1360), whose After keeps the rows
	// past that key in the order asked.
	After string `json:"after,omitempty"`
	// Descending turns a sub-table read's key order round (#1360).
	Descending bool `json:"descending,omitempty"`
	// Limit is how many rows a page holds at most; 0 for a sub-table read
	// that asks for every row (#1360).
	Limit int `json:"limit,omitempty"`
	// Without are the declared fields a sub-table read neither reads nor
	// answers (#1360); nil for none, and for every other kind.
	Without  []string `json:"without,omitempty"`
	AsCaller bool     `json:"asCaller,omitempty"`
	// Write keeps a row read, or a walk below a row, of the command's
	// caller to the rows it may write (#1360); it comes with AsCaller.
	Write bool `json:"write,omitempty"`
	// Deleted asks a row read, or a walk below a row, for soft-deleted rows
	// and no live one (#1360).
	Deleted bool `json:"deleted,omitempty"`
	// Depth is how many levels a walk above or below a row goes at most
	// (#1360); 0 for every other kind.
	Depth int `json:"depth,omitempty"`
	// Cursor is where the last page of a walk below a row ended (#1360),
	// which the request writes as its after; nil for the first page and for
	// every other kind.
	Cursor *Cursor `json:"-"`
	// Behavior is a composing read's behavior (D77's primitive 3); "" for
	// every other kind.
	Behavior string `json:"behavior,omitempty"`
	// Subjects are a permissions read's subjects (D200); nil for every
	// other kind.
	Subjects []string `json:"subjects,omitempty"`
	// Agents are a permissions read's Agents (#625), each answered through
	// its agent role; nil for none.
	Agents []string `json:"agents,omitempty"`
	// Side is the side of Value a neighbor read reads on (#1316),
	// SideBefore or SideAfter; "" for every other kind.
	Side string `json:"side,omitempty"`
	// Except are the keys of the rows a neighbor read leaves out (#1316);
	// nil for none, and for every other kind.
	Except []string `json:"except,omitempty"`
}

// Cursor is where a page of a walk below a row ended (#1360): the last
// row's distance from the row the walk starts at, and its key.
type Cursor struct {
	Depth int    `json:"depth"`
	Key   string `json:"key"`
}

// TableRef is one sub-table of a use, as a read across a table names it:
// the use's id and the sub-table's declared name (D104).
type TableRef struct {
	UseID string `json:"useId"`
	Table string `json:"table"`
}

// MarshalJSON writes the request with its kind's members: a linked read's,
// a holding read's and a read across a table's limit always, a holding
// read's and a neighbor read's value as its JSON, any other kind's members
// as they are set.
func (r ReadRequest) MarshalJSON() ([]byte, error) {
	var after *string
	if r.After != "" {
		after = &r.After
	}
	switch r.Kind {
	case ReadKindLinked:
		return json.Marshal(struct {
			Kind     ReadKind `json:"kind"`
			Type     string   `json:"type"`
			Field    string   `json:"field"`
			Key      string   `json:"key"`
			After    *string  `json:"after,omitempty"`
			Limit    int      `json:"limit"`
			AsCaller bool     `json:"asCaller,omitempty"`
		}{r.Kind, r.Type, r.Field, r.Key, after, r.Limit, r.AsCaller})
	case ReadKindHolding:
		value := json.RawMessage(r.Value)
		if isNull(value) {
			value = json.RawMessage(`null`)
		}
		if !json.Valid(value) {
			return nil, fmt.Errorf("rules: a holding read's value %q is no JSON", r.Value)
		}
		return json.Marshal(struct {
			Kind  ReadKind        `json:"kind"`
			Type  string          `json:"type"`
			UseID string          `json:"useId"`
			Field string          `json:"field"`
			Value json.RawMessage `json:"value"`
			After *string         `json:"after,omitempty"`
			Limit int             `json:"limit"`
		}{r.Kind, r.Type, r.UseID, r.Field, value, after, r.Limit})
	case ReadKindRows, ReadKindRowsAsCaller:
		return json.Marshal(struct {
			Kind   ReadKind                   `json:"kind"`
			Type   string                     `json:"type"`
			Equal  map[string]json.RawMessage `json:"equal,omitempty"`
			Tables []TableRef                 `json:"tables,omitempty"`
			After  *string                    `json:"after,omitempty"`
			Limit  int                        `json:"limit"`
		}{r.Kind, r.Type, r.Equal, r.Tables, after, r.Limit})
	case ReadKindNeighbor:
		value := json.RawMessage(r.Value)
		if isNull(value) {
			value = json.RawMessage(`null`)
		}
		if !json.Valid(value) {
			return nil, fmt.Errorf("rules: a neighbor read's value %q is no JSON", r.Value)
		}
		return json.Marshal(struct {
			Kind   ReadKind                   `json:"kind"`
			Type   string                     `json:"type"`
			UseID  string                     `json:"useId"`
			Field  string                     `json:"field"`
			Equal  map[string]json.RawMessage `json:"equal,omitempty"`
			Value  json.RawMessage            `json:"value"`
			Side   string                     `json:"side"`
			Except []string                   `json:"except,omitempty"`
		}{r.Kind, r.Type, r.UseID, r.Field, r.Equal, value, r.Side, r.Except})
	case ReadKindAbove:
		return json.Marshal(struct {
			Kind     ReadKind `json:"kind"`
			Type     string   `json:"type"`
			Field    string   `json:"field"`
			Key      string   `json:"key"`
			Depth    int      `json:"depth"`
			AsCaller bool     `json:"asCaller,omitempty"`
		}{r.Kind, r.Type, r.Field, r.Key, r.Depth, r.AsCaller})
	case ReadKindBelow:
		return json.Marshal(struct {
			Kind     ReadKind `json:"kind"`
			Type     string   `json:"type"`
			Field    string   `json:"field"`
			Key      string   `json:"key"`
			Depth    int      `json:"depth"`
			After    *Cursor  `json:"after,omitempty"`
			Limit    int      `json:"limit"`
			AsCaller bool     `json:"asCaller,omitempty"`
			Write    bool     `json:"write,omitempty"`
			Deleted  bool     `json:"deleted,omitempty"`
		}{r.Kind, r.Type, r.Field, r.Key, r.Depth, r.Cursor, r.Limit, r.AsCaller, r.Write, r.Deleted})
	case ReadKindComposing:
		return json.Marshal(struct {
			Kind     ReadKind `json:"kind"`
			Behavior string   `json:"behavior"`
		}{r.Kind, r.Behavior})
	case ReadKindPermissions:
		subjects := r.Subjects
		if subjects == nil {
			subjects = []string{}
		}
		return json.Marshal(struct {
			Kind     ReadKind `json:"kind"`
			Subjects []string `json:"subjects"`
			Agents   []string `json:"agents,omitempty"`
		}{r.Kind, subjects, r.Agents})
	}
	type plain ReadRequest
	return json.Marshal(plain(r))
}

// UnmarshalJSON reads a request of any kind, a holding read's value as its
// compact JSON text, and what a page comes after as the key or, for a walk
// below a row, the cursor it is.
func (r *ReadRequest) UnmarshalJSON(data []byte) error {
	type plain ReadRequest
	var out struct {
		plain
		Value json.RawMessage `json:"value"`
		After json.RawMessage `json:"after"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return err
	}
	request := ReadRequest(out.plain)
	if len(out.After) > 0 {
		var after any = &request.After
		if request.Kind == ReadKindBelow {
			after = &request.Cursor
		}
		if err := json.Unmarshal(out.After, after); err != nil {
			return err
		}
	}
	*r = request
	if len(out.Value) > 0 {
		r.Value = compactText(out.Value)
	}
	return nil
}

// Row is one row as the host read it: its own fields, its owned fields by
// use id then declared name, and its version.
type Row struct {
	Own     map[string]json.RawMessage            `json:"own,omitempty"`
	Owned   map[string]map[string]json.RawMessage `json:"owned,omitempty"`
	Version int64                                 `json:"version"`
}

// SubRow is one sub-table row as the host read it: its key, and its values
// by the declared field's name, the key's field left out and a NULL column
// absent.
type SubRow struct {
	Key    string                     `json:"key"`
	Values map[string]json.RawMessage `json:"values"`
}

// MarshalJSON writes the row with its values, {} when nil.
func (r SubRow) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Key    string                     `json:"key"`
		Values map[string]json.RawMessage `json:"values"`
	}{r.Key, objectOf(r.Values)})
}

// LinkedRows are the rows a linked read asks for, each by its key, and
// whether more follow the page.
type LinkedRows struct {
	Rows []KeyedRow `json:"rows"`
	More bool       `json:"more"`
}

// KeyedRow is a row of a linked read: its key in the core's form and the
// row as a row read gives it.
type KeyedRow struct {
	Key string `json:"key"`
	Row Row    `json:"row"`
	// Tables are, with a read across a table (D104), the rows of each
	// sub-table it names, by use id and then the table's declared name,
	// each table's rows in key order, an empty list for a row that has
	// none; nil, and absent in JSON, for a linked or a holding read.
	Tables map[string]map[string][]SubRow `json:"tables,omitempty"`
	// Depth is, with a walk above or below a row (#1360), the row's distance
	// from it, 1 for the nearest; 0, and absent in JSON, for every other
	// read.
	Depth int `json:"depth,omitempty"`
}

// Answer is the host's answer to one request, of its kind:
// {"row": Row|null}, {"hasRows": bool}, {"spec": TypeSpec|null},
// {"subRows": [SubRow]}, {"count": n} or {"linked": LinkedRows}.
type Answer struct {
	Kind    ReadKind
	Row     *Row
	HasRows bool
	Spec    *TypeSpec
	SubRows []SubRow
	// Count is a count read's answer (#587): {"count": n}.
	Count  uint64
	Linked *LinkedRows
	// SharedRow is a shared-row read's answer (D103's step 4), nil for a
	// key the table holds no row of: {"sharedRow": SharedRow|null}.
	SharedRow *SharedRow
	// Specs is a composing read's answer (D77's primitive 3), in name
	// order: {"specs": [TypeSpec]}.
	Specs []TypeSpec
	// Permissions is a permissions read's answer (D200), by subject, a
	// subject the host cannot answer for absent: {"permissions": {...}}.
	Permissions map[string][]string
}

// MarshalJSON writes the answer as the variant its kind names.
func (a Answer) MarshalJSON() ([]byte, error) {
	switch a.Kind {
	case ReadKindRow:
		return json.Marshal(struct {
			Row *Row `json:"row"`
		}{a.Row})
	case ReadKindHasRows:
		return json.Marshal(struct {
			HasRows bool `json:"hasRows"`
		}{a.HasRows})
	case ReadKindSpec:
		return json.Marshal(struct {
			Spec *TypeSpec `json:"spec"`
		}{a.Spec})
	case ReadKindSubRows:
		rows := a.SubRows
		if rows == nil {
			rows = []SubRow{}
		}
		return json.Marshal(struct {
			SubRows []SubRow `json:"subRows"`
		}{rows})
	case ReadKindCount:
		return json.Marshal(struct {
			Count uint64 `json:"count"`
		}{a.Count})
	case ReadKindLinked:
		linked := LinkedRows{Rows: []KeyedRow{}}
		if a.Linked != nil {
			linked.More = a.Linked.More
			if a.Linked.Rows != nil {
				linked.Rows = a.Linked.Rows
			}
		}
		return json.Marshal(struct {
			Linked LinkedRows `json:"linked"`
		}{linked})
	case ReadKindSharedRow:
		return json.Marshal(struct {
			SharedRow *SharedRow `json:"sharedRow"`
		}{a.SharedRow})
	case ReadKindComposing:
		specs := a.Specs
		if specs == nil {
			specs = []TypeSpec{}
		}
		return json.Marshal(struct {
			Specs []TypeSpec `json:"specs"`
		}{specs})
	case ReadKindPermissions:
		held := a.Permissions
		if held == nil {
			held = map[string][]string{}
		}
		return json.Marshal(struct {
			Permissions map[string][]string `json:"permissions"`
		}{held})
	default:
		return nil, fmt.Errorf("rules: no answer of kind %q", a.Kind)
	}
}

// UnmarshalJSON reads an answer of any variant the binding knows.
func (a *Answer) UnmarshalJSON(data []byte) error {
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if len(wire) != 1 {
		return fmt.Errorf("rules: an answer is one variant, not %s", data)
	}
	out := Answer{}
	for variant, value := range wire {
		out.Kind = ReadKind(variant)
		var err error
		switch out.Kind {
		case ReadKindRow:
			err = json.Unmarshal(value, &out.Row)
		case ReadKindHasRows:
			err = json.Unmarshal(value, &out.HasRows)
		case ReadKindSpec:
			err = json.Unmarshal(value, &out.Spec)
		case ReadKindSubRows:
			err = json.Unmarshal(value, &out.SubRows)
		case ReadKindCount:
			err = json.Unmarshal(value, &out.Count)
		case ReadKindLinked:
			err = json.Unmarshal(value, &out.Linked)
		case ReadKindSharedRow:
			err = json.Unmarshal(value, &out.SharedRow)
		case "specs":
			out.Kind = ReadKindComposing
			err = json.Unmarshal(value, &out.Specs)
		case ReadKindPermissions:
			err = json.Unmarshal(value, &out.Permissions)
		default:
			err = fmt.Errorf("rules: no answer of kind %q", variant)
		}
		if err != nil {
			return err
		}
	}
	*a = out
	return nil
}

// Answered is one answered request, and how many locks the host held when
// it made the read.
type Answered struct {
	Request    ReadRequest `json:"request"`
	Answer     Answer      `json:"answer"`
	Held       int         `json:"held"`
	rawSubRows *rawSubRowsCapture
}

type rawSubRow struct {
	key    any
	fields []any
}

type rawSubRowKey struct {
	rowKey string
	useID  string
	table  string
}

type rawSubRowsCapture struct {
	subRows []rawSubRow
	page    map[rawSubRowKey][]rawSubRow
}

// Answers is what the host has answered so far for one command: each
// request with its answer, and the lock keys it holds in the order it took
// them.
type Answers struct {
	Reads []Answered `json:"reads,omitempty"`
	Locks []string   `json:"locks,omitempty"`
}

// Step is one run's answer: exactly one of Read, Lock and Done is set for a
// step the binding knows; none is set for another kind (the enum is open),
// whose JSON Raw holds.
type Step struct {
	Read []ReadRequest
	Lock []string
	Done *Outcome
	Raw  json.RawMessage
}

// MarshalJSON writes the step as the variant it is, or Raw for another kind.
func (s Step) MarshalJSON() ([]byte, error) {
	switch {
	case s.Done != nil:
		return json.Marshal(struct {
			Done *Outcome `json:"done"`
		}{s.Done})
	case s.Read != nil:
		return json.Marshal(struct {
			Read []ReadRequest `json:"read"`
		}{s.Read})
	case s.Lock != nil:
		return json.Marshal(struct {
			Lock []string `json:"lock"`
		}{s.Lock})
	case len(s.Raw) > 0:
		return s.Raw, nil
	default:
		return nil, fmt.Errorf("rules: a step of no kind")
	}
}

// UnmarshalJSON reads a step; one of another kind keeps its JSON in Raw.
func (s *Step) UnmarshalJSON(data []byte) error {
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	out := Step{}
	known := false
	if len(wire) == 1 {
		for variant, value := range wire {
			var err error
			switch variant {
			case "read":
				err, known = json.Unmarshal(value, &out.Read), true
				if out.Read == nil {
					out.Read = []ReadRequest{}
				}
			case "lock":
				err, known = json.Unmarshal(value, &out.Lock), true
				if out.Lock == nil {
					out.Lock = []string{}
				}
			case "done":
				out.Done = &Outcome{}
				err, known = json.Unmarshal(value, out.Done), true
			}
			if err != nil {
				return err
			}
		}
	}
	if !known {
		out = Step{Raw: append(json.RawMessage(nil), data...)}
	}
	*s = out
	return nil
}

// Outcome is a command's outcome: a refusal or a change set; neither set
// for another kind, whose JSON Raw holds.
type Outcome struct {
	Refused *Refusal
	Changed *ChangeSet
	Raw     json.RawMessage
}

// MarshalJSON writes the outcome as the variant it is, or Raw for another
// kind.
func (o Outcome) MarshalJSON() ([]byte, error) {
	switch {
	case o.Refused != nil:
		return json.Marshal(struct {
			Refused *Refusal `json:"refused"`
		}{o.Refused})
	case o.Changed != nil:
		return json.Marshal(struct {
			Changed *ChangeSet `json:"changed"`
		}{o.Changed})
	case len(o.Raw) > 0:
		return o.Raw, nil
	default:
		return nil, fmt.Errorf("rules: an outcome of no kind")
	}
}

// UnmarshalJSON reads an outcome; one of another kind keeps its JSON in
// Raw.
func (o *Outcome) UnmarshalJSON(data []byte) error {
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	out := Outcome{}
	known := false
	if len(wire) == 1 {
		for variant, value := range wire {
			var err error
			switch variant {
			case "refused":
				out.Refused = &Refusal{}
				err, known = json.Unmarshal(value, out.Refused), true
			case "changed":
				out.Changed = &ChangeSet{}
				err, known = json.Unmarshal(value, out.Changed), true
			}
			if err != nil {
				return err
			}
		}
	}
	if !known {
		out = Outcome{Raw: append(json.RawMessage(nil), data...)}
	}
	*o = out
	return nil
}

// RowWriteKind is what a RowWrite does. The list is open: a kind the
// adapter does not know refuses the command as internal.
type RowWriteKind string

// The kinds of RowWrite the adapter applies.
const (
	RowCreate RowWriteKind = "create"
	RowUpdate RowWriteKind = "update"
	RowDelete RowWriteKind = "delete"
	// RowRestore is a soft-deleted row live again (#1360), and RowPurge one
	// deleted for good, with its sub-table rows and its deadlines.
	RowRestore RowWriteKind = "restore"
	RowPurge   RowWriteKind = "purge"
	// RowGone is a row a change command found gone (D103): no write of the
	// row; its deadlines go, and its sub-table rows when no row of the key
	// is left at all.
	RowGone RowWriteKind = "gone"
)

// RowWrite is the write of one row a change set holds: a create of a key
// with its own and owned fields, an update of a row held to the version
// the host read it at, a delete held alike, a restore or a purge of a
// soft-deleted row held alike (#1360), or a row a change command found gone.
type RowWrite struct {
	Kind RowWriteKind `json:"kind"`
	Type string       `json:"type"`
	// Key is the row's key; nil only for a create without an id.
	Key             *string                    `json:"key"`
	ExpectedVersion int64                      `json:"expectedVersion,omitempty"`
	Own             map[string]json.RawMessage `json:"own,omitempty"`
	// Whole names the fields of an update's or a restore's Own whose value
	// is the field's own after the write and no patch of it (#1360); nil for
	// none. A store that sets a column's value needs nothing of it.
	Whole []string `json:"whole,omitempty"`
	// Owned are a delete's too: the owned fields a soft delete writes with
	// its stamp (#1360), which a hard delete ignores.
	Owned map[string]map[string]json.RawMessage `json:"owned,omitempty"`
	// Keeps names the deadlines a soft-deleted row a change command found
	// gone keeps, the ones that purge it (#1360); nil for none.
	Keeps []DeadlineRef `json:"keeps,omitempty"`
	// Raw is the write as the core wrote it, for an unknown kind's message.
	Raw json.RawMessage `json:"-"`
}

// UnmarshalJSON reads a row write of any kind, keeping its JSON in Raw.
func (w *RowWrite) UnmarshalJSON(data []byte) error {
	type plain RowWrite
	var out plain
	if err := json.Unmarshal(data, &out); err != nil {
		return err
	}
	out.Raw = append(json.RawMessage(nil), data...)
	*w = RowWrite(out)
	return nil
}

// DeadlineRef is a deadline of a row by its use and name (#1360).
type DeadlineRef struct {
	UseID string `json:"useId"`
	Name  string `json:"name"`
}

// RowRef is a row a change set names: its type and its key, nil only for
// the row a create without an id makes.
type RowRef struct {
	Type string  `json:"type"`
	Key  *string `json:"key"`
}

// SubRowChangeKind is what a SubRowChange does. The list is open: a kind
// the adapter does not know refuses the command as internal.
type SubRowChangeKind string

// The kinds of SubRowChange the adapter applies.
const (
	SubRowInsert SubRowChangeKind = "insert"
	SubRowUpdate SubRowChangeKind = "update"
	SubRowDelete SubRowChangeKind = "delete"
)

// SubRowChange is what happens to a sub-table row: an insert of its values,
// an update of the values it sets, or a delete. Values are by the declared
// field's name.
type SubRowChange struct {
	Kind   SubRowChangeKind           `json:"kind"`
	Values map[string]json.RawMessage `json:"values,omitempty"`
	// Raw is the change as the core wrote it, for an unknown kind's
	// message.
	Raw json.RawMessage `json:"-"`
}

// MarshalJSON writes the change as serde writes the core's: an insert's or
// an update's kind and values, a delete's kind, another kind's Raw.
func (c SubRowChange) MarshalJSON() ([]byte, error) {
	switch c.Kind {
	case SubRowInsert, SubRowUpdate:
		return json.Marshal(struct {
			Kind   SubRowChangeKind           `json:"kind"`
			Values map[string]json.RawMessage `json:"values"`
		}{c.Kind, objectOf(c.Values)})
	case SubRowDelete:
		return json.Marshal(struct {
			Kind SubRowChangeKind `json:"kind"`
		}{c.Kind})
	}
	if len(c.Raw) > 0 {
		return c.Raw, nil
	}
	return nil, fmt.Errorf("rules: no sub-row change of kind %q", c.Kind)
}

// UnmarshalJSON reads a sub-row change of any kind, keeping its JSON in
// Raw.
func (c *SubRowChange) UnmarshalJSON(data []byte) error {
	type plain SubRowChange
	var out plain
	if err := json.Unmarshal(data, &out); err != nil {
		return err
	}
	out.Raw = append(json.RawMessage(nil), data...)
	*c = SubRowChange(out)
	return nil
}

// SubRowWrite is one write of a sub-table row: the row that owns it, the
// use that owns the sub-table, the sub-table's declared name, the row's key
// in it, and the change.
type SubRowWrite struct {
	Row    RowRef       `json:"row"`
	UseID  string       `json:"useId"`
	Table  string       `json:"table"`
	Key    string       `json:"key"`
	Change SubRowChange `json:"change"`
}

// DeadlineChangeKind is what a DeadlineChange does. The list is open: a
// kind the adapter does not know refuses the command as internal.
type DeadlineChangeKind string

// The kinds of DeadlineChange the adapter applies.
const (
	DeadlineArm   DeadlineChangeKind = "arm"
	DeadlineClear DeadlineChangeKind = "clear"
)

// DeadlineChange is a deadline of a row a use arms or clears, named by its
// row, its use and its name: an arm falls due at At (epoch milliseconds),
// when the host runs the deadline command with the time and the payload.
type DeadlineChange struct {
	Kind    DeadlineChangeKind `json:"kind"`
	Row     RowRef             `json:"row"`
	UseID   string             `json:"useId"`
	Name    string             `json:"name"`
	At      int64              `json:"at"`
	Payload json.RawMessage    `json:"payload"`
	// Raw is the change as the core wrote it, for an unknown kind's
	// message.
	Raw json.RawMessage `json:"-"`
}

// MarshalJSON writes the change as serde writes the core's: an arm's kind,
// row, use, name, time and payload (null when nil), a clear's kind, row,
// use and name, another kind's Raw.
func (c DeadlineChange) MarshalJSON() ([]byte, error) {
	switch c.Kind {
	case DeadlineArm:
		return json.Marshal(struct {
			Kind    DeadlineChangeKind `json:"kind"`
			Row     RowRef             `json:"row"`
			UseID   string             `json:"useId"`
			Name    string             `json:"name"`
			At      int64              `json:"at"`
			Payload json.RawMessage    `json:"payload"`
		}{c.Kind, c.Row, c.UseID, c.Name, c.At, rawOr(c.Payload, json.RawMessage(`null`))})
	case DeadlineClear:
		return json.Marshal(struct {
			Kind  DeadlineChangeKind `json:"kind"`
			Row   RowRef             `json:"row"`
			UseID string             `json:"useId"`
			Name  string             `json:"name"`
		}{c.Kind, c.Row, c.UseID, c.Name})
	}
	if len(c.Raw) > 0 {
		return c.Raw, nil
	}
	return nil, fmt.Errorf("rules: no deadline change of kind %q", c.Kind)
}

// UnmarshalJSON reads a deadline change of any kind, keeping its JSON in
// Raw.
func (c *DeadlineChange) UnmarshalJSON(data []byte) error {
	type plain DeadlineChange
	var out plain
	if err := json.Unmarshal(data, &out); err != nil {
		return err
	}
	out.Raw = append(json.RawMessage(nil), data...)
	*c = DeadlineChange(out)
	return nil
}

// OutboxEvent is an event a behavior emits about a row (Cx::emit, D104):
// the row it is about, its kind, as the behavior's declaration lists it,
// the use that emitted it, and what it says. The adapter writes it as a
// message of the event queue of its row's table, in the command's unit.
type OutboxEvent struct {
	Row     RowRef          `json:"row"`
	Kind    string          `json:"kind"`
	UseID   string          `json:"useId"`
	Payload json.RawMessage `json:"payload"`
}

// MarshalJSON writes an event as the core does, a nil payload as null.
func (e OutboxEvent) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Row     RowRef          `json:"row"`
		Kind    string          `json:"kind"`
		UseID   string          `json:"useId"`
		Payload json.RawMessage `json:"payload"`
	}{e.Row, e.Kind, e.UseID, rawOr(e.Payload, json.RawMessage(`null`))})
}

// ChangeSet is everything one command changes: its row writes, its
// sub-table rows and deadlines, and the events its behaviors emit about
// its rows (D104), which the adapter applies by the layout: an event as a
// message of its row's table's event queue.
type ChangeSet struct {
	Rows    []RowWrite    `json:"rows"`
	SubRows []SubRowWrite `json:"subRows"`
	// SharedRows are the writes of the rows of the uses' shared tables
	// (D103's step 4), absent in JSON for none.
	SharedRows []SharedRowWrite `json:"sharedRows,omitempty"`
	Events     []OutboxEvent    `json:"events"`
	Deadlines  []DeadlineChange `json:"deadlines"`
	// Signals are what the command sends about its rows (D77's primitive
	// 2): stored nowhere, the caller publishes them to its event streams
	// once its transaction commits and drops them when it rolls back. Absent
	// in JSON for none.
	Signals []Signal `json:"signals,omitempty"`
	// Receipts are structured governance decision receipts emitted by behaviors
	// (such as Approvals on gated transitions, #925). Absent in JSON for none.
	Receipts []DecisionReceiptRecord `json:"receipts,omitempty"`
	Result   json.RawMessage         `json:"result"`
}

// DecisionReceiptRecord is a governance decision receipt emitted by a behavior
// (e.g. Approvals on gated transitions, #925) for host signing and persistence.
type DecisionReceiptRecord struct {
	Table            string          `json:"table"`
	SigningKeyEnv    string          `json:"signingKeyEnv,omitempty"`
	ScopeID          string          `json:"scopeId,omitempty"`
	TargetType       string          `json:"targetType"`
	TargetID         string          `json:"targetId"`
	Operation        string          `json:"operation"`
	Outcome          string          `json:"outcome"`
	RuleSnapshot     json.RawMessage `json:"ruleSnapshot"`
	EvidenceSnapshot json.RawMessage `json:"evidenceSnapshot"`
	ActorID          string          `json:"actorId"`
	ActingForID      *string         `json:"actingForId,omitempty"`
	CreatedAtMs      int64           `json:"createdAtMs"`
}

// ExtractRefusalReceipt extracts a decision receipt attached to a veto refusal
// when the gate configured receipts.recordRefusals (#925).
func ExtractRefusalReceipt(ref *Refusal) (*DecisionReceiptRecord, bool) {
	if ref == nil || len(ref.Details) == 0 {
		return nil, false
	}
	var wrapper struct {
		VetoDetails struct {
			DecisionReceipt *DecisionReceiptRecord `json:"decisionReceipt"`
		} `json:"vetoDetails"`
	}
	if err := json.Unmarshal(ref.Details, &wrapper); err != nil || wrapper.VetoDetails.DecisionReceipt == nil {
		return nil, false
	}
	return wrapper.VetoDetails.DecisionReceipt, true
}

// Signal is a signal a command sends about a row (D77's primitive 2): the
// row, the use whose behavior declares it, its name and its data, at most
// 4096 bytes of compact JSON.
type Signal struct {
	Row   RowRef          `json:"row"`
	UseID string          `json:"useId"`
	Name  string          `json:"name"`
	Data  json.RawMessage `json:"data"`
}
