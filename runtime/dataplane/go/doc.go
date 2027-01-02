// Package dataplane is the Go CGO binding for the Cranelift-powered
// superschematic data-plane JIT runtime (runtime/dataplane/rust).
//
// Enable live native linking by staging the Rust static archive with
// `scripts/dataplane-archive.sh` and building/testing with `-tags dataplane_cgo`.
// Without the `dataplane_cgo` build tag, NewEngine returns ErrNotBuilt so pure
// Go builds in environments without the Rust archive remain unaffected.
//
// Each handle owns native memory. Use it by pointer and do not copy it.
// Close releases that memory deterministically. Do not call Close or
// DetachPointers while any goroutine is using the handle or its pointers.
package dataplane

import "errors"

// ErrNotBuilt is returned when this package is built without `-tags dataplane_cgo`.
var ErrNotBuilt = errors.New("dataplane: built without dataplane_cgo tag; stage archive via scripts/dataplane-archive.sh and pass -tags dataplane_cgo")

// ValidationIssue is a single constraint violation reported by the Cranelift
// zero-DOM validator.
type ValidationIssue struct {
	Validator string `json:"validator"`
	Message   string `json:"message"`
}

// ValidationErrors maps dotted field paths (e.g. "actor.email", "items[0].qty")
// to their reported constraint violations.
type ValidationErrors map[string][]ValidationIssue

// BatchErrorEntry holds the validation errors for one invalid JSONL row.
type BatchErrorEntry struct {
	Row    int              `json:"row"`
	Errors ValidationErrors `json:"errors"`
}

// BatchSummary summarizes a single-crossing JSONL batch validation run.
type BatchSummary struct {
	TotalRows   int               `json:"totalRows"`
	ValidRows   int               `json:"validRows"`
	InvalidRows int               `json:"invalidRows"`
	Errors      []BatchErrorEntry `json:"errors"`
}

// ChildTableSpec mirrors runtime/dataplane/rust ChildTableSpec JSON for
// exploding array fields into normalized child Arrow tables in one pass.
type ChildTableSpec struct {
	FieldName         string  `json:"fieldName"`
	TableName         string  `json:"tableName"`
	ParentKeyField    string  `json:"parentKeyField"`
	ParentKeyColumn   string  `json:"parentKeyColumn,omitempty"`
	IndexColumn       *string `json:"indexColumn,omitempty"`
	ScalarValueColumn string  `json:"scalarValueColumn,omitempty"`
	DropFromParent    *bool   `json:"dropFromParent,omitempty"`
}

// ExplodedBatchInfo summarizes an exploded decode's row counts and validation errors.
type ExplodedBatchInfo struct {
	ParentRows int               `json:"parentRows"`
	Children   map[string]int    `json:"children"`
	Errors     []BatchErrorEntry `json:"errors"`
}
