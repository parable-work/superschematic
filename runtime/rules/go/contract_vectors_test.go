package rules_test

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	rules "github.com/parable-work/superschematic/runtime/rules/go"
)

// The behaviors' core's JSON contract (D103) as superschematic-rules
// (runtime/engine/rust/rules) writes it: one value of each type, every
// optional member present and every variant of each enum, by the name of
// its TypeScript copy (`UPDATE_RULES_CONTRACT=1 cargo test -p
// superschematic-rules --test contract_vectors` in runtime/engine/rust
// writes it). The Go mirrors in contract.go are held to it here as the
// TypeScript ones are in runtime/http/typescript/src/rules-contract.test.ts:
// each value read into its Go type and written back is the value, so a
// member the Rust contract gains that Go does not copy is lost and fails.
func TestContractVectors(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "http", "testdata", "rules_contract.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Values map[string][]json.RawMessage `json:"values"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}

	// The Go type of each fixture type, by its TypeScript name.
	goTypes := map[string]func() any{
		"CoreAnchor":          func() any { return new(rules.Anchor) },
		"CoreUseSpec":         func() any { return new(rules.UseSpec) },
		"CoreFieldSpec":       func() any { return new(rules.FieldSpec) },
		"CoreRelationSpec":    func() any { return new(rules.RelationSpec) },
		"CoreTypeSpec":        func() any { return new(rules.TypeSpec) },
		"CoreCaller":          func() any { return new(rules.Caller) },
		"CoreAction":          func() any { return new(rules.Action) },
		"CoreWriteKind":       func() any { return new(string) },
		"CoreRowImage":        func() any { return new(rules.RowImage) },
		"CoreRowChange":       func() any { return new(rules.RowChange) },
		"CoreCommand":         func() any { return new(rules.Command) },
		"CoreReadRequest":     func() any { return new(rules.ReadRequest) },
		"CoreCursor":          func() any { return new(rules.Cursor) },
		"CoreTableRef":        func() any { return new(rules.TableRef) },
		"CoreRow":             func() any { return new(rules.Row) },
		"CoreSubRow":          func() any { return new(rules.SubRow) },
		"CoreKeyedRow":        func() any { return new(rules.KeyedRow) },
		"CoreLinkedRows":      func() any { return new(rules.LinkedRows) },
		"CoreSharedRow":       func() any { return new(rules.SharedRow) },
		"CoreAnswer":          func() any { return new(rules.Answer) },
		"CoreAnswered":        func() any { return new(rules.Answered) },
		"CoreAnswers":         func() any { return new(rules.Answers) },
		"CoreStep":            func() any { return new(rules.Step) },
		"CoreOutcome":         func() any { return new(rules.Outcome) },
		"CoreCode":            func() any { return new(rules.Code) },
		"CoreRefusal":         func() any { return new(rules.Refusal) },
		"CoreRowRef":          func() any { return new(rules.RowRef) },
		"CoreDeadlineRef":     func() any { return new(rules.DeadlineRef) },
		"CoreRowWrite":        func() any { return new(rules.RowWrite) },
		"CoreSubRowWrite":     func() any { return new(rules.SubRowWrite) },
		"CoreSharedRowWrite":  func() any { return new(rules.SharedRowWrite) },
		"CoreOutboxEvent":     func() any { return new(rules.OutboxEvent) },
		"CoreDeadlineChange":  func() any { return new(rules.DeadlineChange) },
		"CoreSignal":          func() any { return new(rules.Signal) },
		"CoreDecisionReceipt": func() any { return new(rules.DecisionReceiptRecord) },
		"CoreChangeSet":       func() any { return new(rules.ChangeSet) },
	}
	if got, want := slices.Sorted(maps.Keys(goTypes)), slices.Sorted(maps.Keys(fixture.Values)); !slices.Equal(got, want) {
		t.Fatalf("the fixture names types %v; this test maps %v", want, got)
	}

	for _, name := range slices.Sorted(maps.Keys(fixture.Values)) {
		for i, raw := range fixture.Values[name] {
			value := goTypes[name]()
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(value); err != nil {
				t.Errorf("%s[%d]: decoding %s: %v", name, i, raw, err)
				continue
			}
			written, err := json.Marshal(value)
			if err != nil {
				t.Errorf("%s[%d]: encoding: %v", name, i, err)
				continue
			}
			var want, got any
			if err := json.Unmarshal(raw, &want); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(written, &got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("%s[%d]: the Go type writes\n  %s\nwhere the Rust contract writes\n  %s", name, i, written, raw)
			}
		}
	}
}
