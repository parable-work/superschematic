package ruleshandler

// The JSON the handler reads and writes, as
// runtime/rules-handler/typescript/src/contract.ts mirrors it
// (runtime/engine/rust/rules-handler/src/store.rs and handler.rs hold each
// type's serde form). Every value of the handler's own (a row's fields, a
// document, a payload, a change) is a json.RawMessage, so a number keeps its
// text and an object its members' order, as the handler, which reads JSON
// with the engine's features (D58), writes them.

import "encoding/json"

// Caller is who makes a request: a subject and the permissions it holds;
// whether it is a service's own principal standing in for no end user; and
// the subject it acts for (D77), which Provenance records.
type Caller struct {
	Subject     string   `json:"subject"`
	Permissions []string `json:"permissions,omitempty"`
	StandsIn    bool     `json:"standsIn,omitempty"`
	ActingFor   string   `json:"actingFor,omitempty"`
	// Kind is what the caller is (D156): user, party, agent or extension;
	// empty reads as user.
	Kind          string `json:"kind,omitempty"`
	ActingForKind string `json:"actingForKind,omitempty"`
	// Agent is the Agent whose run the caller is (D158, D200).
	Agent string `json:"agent,omitempty"`
	// Teams are the ids of the teams the caller belongs to (#735), which an
	// audience may name (D156).
	Teams []string `json:"teams,omitempty"`
	// Assurance is how the host verified the caller for this call (D200).
	Assurance *Assurance `json:"assurance,omitempty"`
	// Channel is the channel kind the call came over (D157, #606).
	Channel string `json:"channel,omitempty"`
}

// Assurance is how a host verified a caller (D200), which an Approvals
// requirement's proof reads.
type Assurance struct {
	SignedInAt   *int64 `json:"signedInAt,omitempty"`
	UserVerified bool   `json:"userVerified,omitempty"`
}

// SystemCaller is the caller a runner runs the queues as, the TypeScript
// library's SYSTEM_CALLER.
func SystemCaller() Caller {
	return Caller{Subject: "system", Permissions: []string{"*"}}
}

// Context is what a request runs with beside itself: its caller, the time
// in epoch milliseconds, the host's id for it (kept for every run of it), a
// fresh version 4 UUID, hyphenated, the key of a create that names none,
// and its namespace ("default" when empty).
type Context struct {
	Caller    Caller `json:"caller"`
	Now       int64  `json:"now"`
	Request   string `json:"request"`
	ID        string `json:"id"`
	Namespace string `json:"namespace,omitempty"`
}

// Refusal is a refused request, shaped as the engine's errors are (D58).
type Refusal struct {
	// Code is what a client branches on: not_found, forbidden, conflict,
	// busy, ...
	Code    string          `json:"code"`
	Status  int             `json:"status"`
	Class   string          `json:"class"`
	Message string          `json:"message"`
	Details json.RawMessage `json:"details,omitempty"`
}

// StoreRead is what the handler asks a store to read. Kind is live, draft,
// row, rows, subRows, tableSubRows, sharedRow or armed; each kind names the
// members it reads by.
type StoreRead struct {
	Kind  string `json:"kind"`
	Type  string `json:"type,omitempty"`
	ID    string `json:"id,omitempty"`
	UseID string `json:"useId,omitempty"`
	Table string `json:"table,omitempty"`
	Key   string `json:"key,omitempty"`
	Name  string `json:"name,omitempty"`
}

// StoreWrite is one write of a unit, of the kind Write names: putDraft,
// putVersion, insert, update, rewrite, delete, gone, subRow, sharedRow,
// dropUse, arm, clear, clearUse, spend, release, event, change or dequeue.
// Each kind carries the members contract.ts lists for it. Change is a
// subRow's or a sharedRow's RowChange, or the row change a change write
// queues.
type StoreWrite struct {
	Write    string          `json:"write"`
	Type     string          `json:"type,omitempty"`
	ID       string          `json:"id,omitempty"`
	Version  int64           `json:"version,omitempty"`
	Document json.RawMessage `json:"document,omitempty"`
	Data     json.RawMessage `json:"data,omitempty"`
	Owned    json.RawMessage `json:"owned,omitempty"`
	By       string          `json:"by,omitempty"`
	Expected *int64          `json:"expected,omitempty"`
	Behavior string          `json:"behavior,omitempty"`
	UseID    string          `json:"useId,omitempty"`
	Table    string          `json:"table,omitempty"`
	Key      string          `json:"key,omitempty"`
	Name     string          `json:"name,omitempty"`
	Change   json.RawMessage `json:"change,omitempty"`
	At       int64           `json:"at,omitempty"`
	Due      int64           `json:"due,omitempty"`
	Kind     string          `json:"kind,omitempty"`
	Payload  json.RawMessage `json:"payload,omitempty"`
	Seq      int64           `json:"seq,omitempty"`
}

// RowChange is what happens to a sub-table row or a shared table's row:
// insert or update its values (a null clearing one), or delete it. A shared
// row's update and delete are held to the version read (D147).
type RowChange struct {
	Kind            string          `json:"kind"`
	Values          json.RawMessage `json:"values,omitempty"`
	ExpectedVersion int64           `json:"expectedVersion,omitempty"`
}

// Unit is the writes a store applies as one, in order, all of them or none.
type Unit struct {
	Writes []StoreWrite `json:"writes"`
}

// HTTPResponse is an HTTP response as the handler writes it: its status,
// its headers (lowercase names) and its body.
type HTTPResponse struct {
	Status  int         `json:"status"`
	Headers [][2]string `json:"headers"`
	Body    string      `json:"body"`
}

// DueDeadline is a deadline that fell due, as a runner reads it.
type DueDeadline struct {
	Type    string          `json:"type"`
	ID      string          `json:"id"`
	UseID   string          `json:"useId"`
	Name    string          `json:"name"`
	At      int64           `json:"at"`
	Payload json.RawMessage `json:"payload"`
}

// QueuedChange is a message of the change queue (D103), as a runner reads
// it.
type QueuedChange struct {
	Seq    int64           `json:"seq"`
	Type   string          `json:"type"`
	ID     string          `json:"id"`
	Change json.RawMessage `json:"change"`
}

// QueuedEvent is an event of the event queue (D104), as a store reads it.
type QueuedEvent struct {
	Seq     int64           `json:"seq"`
	Type    string          `json:"type"`
	ID      string          `json:"id"`
	UseID   string          `json:"useId"`
	Kind    string          `json:"kind"`
	At      int64           `json:"at"`
	Payload json.RawMessage `json:"payload"`
}

// step is one step of a run: the reads to answer before the request runs
// again, or its answer and unit.
type step struct {
	Read []json.RawMessage `json:"read"`
	Done *struct {
		Response json.RawMessage `json:"response"`
		Refused  *Refusal        `json:"refused"`
		Unit     Unit            `json:"unit"`
		HTTP     *HTTPResponse   `json:"http"`
	} `json:"done"`
}
