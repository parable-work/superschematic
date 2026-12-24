// Package ruleshandler is development mode's request handler (D117, #590;
// D103's step 6, "a library in each language", #587) for a server written
// by hand in Go: superschematic-rules-handler over the core with every
// behavior ported onto it, reached through the JSON C ABI of
// superschematic-rules-handler-wasm's native build, the one
// @superschematic/rules-handler (runtime/rules-handler/typescript) loads as
// WebAssembly.
//
// The binding (Call, LayoutOf and Declare) sends one JSON document through
// the C ABI and reads one back; runtime/engine/rust/rules-handler-wasm/
// src/lib.rs states each operation's documents. The host loop (Serve and
// RunDue) answers a request's reads from a Store, applies the unit it
// returns in the request's transaction, and runs it again from fresh state
// when a fence did not hold, as the Rust handler's serve and run_due do.
// SqliteStore is the development layout over SQLite, the tables
// superschematic-rules-dev's SqliteStore and the TypeScript library's
// create, so a file any of the three hosts wrote, the others read.
//
// The package links libsuperschematic_rules_handler.a through cgo. Build it
// with scripts/rules-handler-archive.sh, which stages it under
// lib/<goos>_<goarch>; outside this checkout, put that directory in
// CGO_LDFLAGS as -L<dir>.
package ruleshandler

/*
#cgo CFLAGS: -I${SRCDIR}/include
#include "superschematic_rules_handler.h"
*/
import "C"

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"unsafe"
)

// Operation is an operation of the C ABI
// (runtime/engine/rust/rules-handler-wasm/src/ffi.rs).
type Operation string

// The operations of the C ABI, each handler_<op>.
const (
	OpRun     Operation = "run"
	OpRoute   Operation = "route"
	OpRespond Operation = "respond"
	OpEvents  Operation = "events"
	OpTool    Operation = "tool"
	OpBridge  Operation = "bridge"
	OpCore    Operation = "core"
	OpLayout  Operation = "layout"
	OpDeclare Operation = "declare"
)

// Error is an input the handler refused, an error document: code
// invalid_json, invalid_input or internal. A request the handler refuses
// is an answer ({done: {refused}}), never an Error.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string {
	return "rules-handler: " + e.Code + ": " + e.Message
}

// Call runs one operation of the handler on a JSON input and returns its
// output document, or the error document's *Error. The input is passed in
// place (a []byte holds no Go pointer, so cgo lets C read it for the
// call), and the output is copied into Go memory and released with
// handler_free before Call returns. The archive builds the handler once per
// process, the first time any operation runs, and every goroutine shares
// it, so Call is safe for concurrent use.
func Call(op Operation, in []byte) ([]byte, error) {
	var inPtr *C.uint8_t
	if len(in) > 0 {
		inPtr = (*C.uint8_t)(unsafe.Pointer(&in[0]))
	}
	inLen := C.size_t(len(in))
	var outPtr *C.uint8_t
	var outLen C.size_t
	var code C.int32_t
	switch op {
	case OpRun:
		code = C.handler_run(inPtr, inLen, &outPtr, &outLen)
	case OpRoute:
		code = C.handler_route(inPtr, inLen, &outPtr, &outLen)
	case OpRespond:
		code = C.handler_respond(inPtr, inLen, &outPtr, &outLen)
	case OpEvents:
		code = C.handler_events(inPtr, inLen, &outPtr, &outLen)
	case OpTool:
		code = C.handler_tool(inPtr, inLen, &outPtr, &outLen)
	case OpBridge:
		code = C.handler_bridge(inPtr, inLen, &outPtr, &outLen)
	case OpCore:
		code = C.handler_core(inPtr, inLen, &outPtr, &outLen)
	case OpLayout:
		code = C.handler_layout(inPtr, inLen, &outPtr, &outLen)
	case OpDeclare:
		code = C.handler_declare(inPtr, inLen, &outPtr, &outLen)
	default:
		return nil, fmt.Errorf("rules-handler: unknown operation %q", op)
	}
	if code == C.HANDLER_BAD_ARGUMENTS {
		return nil, errors.New("rules-handler: the handler refused its arguments")
	}
	defer C.handler_free(outPtr, outLen)
	out := C.GoBytes(unsafe.Pointer(outPtr), C.int(outLen))
	if code != C.HANDLER_OK {
		return nil, decodeError(out)
	}
	return out, nil
}

// decodeError reads an error document, {"error": {"code", "message"}}.
func decodeError(out []byte) error {
	var document struct {
		Error *Error `json:"error"`
	}
	if err := json.Unmarshal(out, &document); err != nil || document.Error == nil {
		return fmt.Errorf("rules-handler: unreadable error document: %q", out)
	}
	return document.Error
}

// LayoutBehavior is a behavior as a store's layout reads it: its
// sub-tables and its storage key.
type LayoutBehavior struct {
	Name string `json:"name"`
	// StorageKey is the behavior's name in snake case, which its shared
	// sub-table is named by (dev_sub_<key>).
	StorageKey string `json:"storageKey"`
	// RowTables says whether it keeps sub-table rows per row, in its
	// shared sub-table.
	RowTables     bool          `json:"rowTables"`
	Tables        []LayoutTable `json:"tables"`
	ArmsDeadlines bool          `json:"armsDeadlines"`
	HearsChanges  bool          `json:"hearsChanges"`
}

// LayoutTable is one sub-table a behavior declares, and whether it is
// shared by a type's rows.
type LayoutTable struct {
	Name   string `json:"name"`
	Shared bool   `json:"shared"`
}

// Layout is what a store's tables are made from, and the bounds of the
// host loop.
type Layout struct {
	Namespace     string           `json:"namespace"`
	Behaviors     []LayoutBehavior `json:"behaviors"`
	MaxAttempts   int              `json:"maxAttempts"`
	MaxReadRounds int              `json:"maxReadRounds"`
	MaxRuns       int              `json:"maxRuns"`
	// ChangesInTurn is how many changes a run of the queues takes before it
	// looks at the deadlines due.
	ChangesInTurn int             `json:"changesInTurn"`
	Heartbeat     json.RawMessage `json:"heartbeat"`
}

// layouts holds the default namespace's layout, read once and again after
// a Declare, which can add behaviors.
var layouts struct {
	mu     sync.Mutex
	layout *Layout
}

// LayoutOf is the layout of a namespace ("" for "default"): the behaviors
// the handler runs and the host loop's bounds. The default namespace's is
// read once and again after a Declare.
func LayoutOf(namespace string) (Layout, error) {
	if namespace == "" || namespace == "default" {
		layouts.mu.Lock()
		defer layouts.mu.Unlock()
		if layouts.layout != nil {
			return *layouts.layout, nil
		}
	}
	var in []byte
	if namespace != "" {
		var err error
		if in, err = encode(map[string]string{"namespace": namespace}); err != nil {
			return Layout{}, err
		}
	}
	out, err := Call(OpLayout, in)
	if err != nil {
		return Layout{}, err
	}
	var layout Layout
	if err := json.Unmarshal(out, &layout); err != nil {
		return Layout{}, fmt.Errorf("rules-handler: decode the layout: %w", err)
	}
	if namespace == "" || namespace == "default" {
		layouts.layout = &layout
	}
	return layout, nil
}

// InvocationPolicy is an extension's MCP invocation policy as the registry
// of the project's compiler holds it (D93): the _meta key the tools carry
// it under, its values, the default, and the values it confirms.
type InvocationPolicy struct {
	Extension string          `json:"extension,omitempty"`
	Key       string          `json:"key"`
	Values    json.RawMessage `json:"values"`
	Default   string          `json:"default"`
	Confirm   json.RawMessage `json:"confirm,omitempty"`
}

// Declare hands the handler the declaration files of declarative behaviors
// (D103's step 5), each whole: behaviors whose declarations state their
// rules, which no Rust implements. Every operation runs them from then on,
// after the core's own, and the layout lists them, so a store made after
// it keeps their sub-table rows. It returns the name of every declarative
// behavior the handler runs. With a policy, the tools are read by it from
// then on in place of the core's (D93); with nil, the policy is kept. A
// file the vocabulary does not read, one that names a behavior the core
// implements, a second file of a declared name that differs, and a policy
// the registry would refuse are an *Error of code invalid_input.
func Declare(files []json.RawMessage, policy *InvocationPolicy) ([]string, error) {
	if files == nil {
		files = []json.RawMessage{}
	}
	in, err := encode(struct {
		Declarations     []json.RawMessage `json:"declarations"`
		InvocationPolicy *InvocationPolicy `json:"invocationPolicy,omitempty"`
	}{files, policy})
	if err != nil {
		return nil, err
	}
	layouts.mu.Lock()
	defer layouts.mu.Unlock()
	out, err := Call(OpDeclare, in)
	layouts.layout = nil
	if err != nil {
		return nil, err
	}
	var answer struct {
		Declared []string `json:"declared"`
	}
	if err := json.Unmarshal(out, &answer); err != nil {
		return nil, fmt.Errorf("rules-handler: decode the handler's declare: %w", err)
	}
	return answer.Declared, nil
}
