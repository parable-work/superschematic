package rules

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
)

// What a host with a formula evaluator does for Formulas (#1314), as the
// TypeScript adapter's rules-formulas.ts and the Rust adapter's formulas.rs
// do. The core runs no function: a row's pending lists its stale formula
// fields with their inputs, and its settle takes the values back. A field
// that gives its source, one JavaScript function of an object of its
// inputs, is computed here by the host's evaluator, and the rows a
// command's change set left stale are settled in the transaction of its
// write.

// formulasBehavior is the behavior whose fields a host with an evaluator
// computes. A type composes it once and on no field, so its use's id is its
// name.
const formulasBehavior = "Formulas"

// FormulaRunner runs a formula's source: runtime/formulas/go's Evaluator,
// which this module does not require, so a server over no source builds no
// WebAssembly runtime. It answers at once, since a host runs it inside the
// transaction of the write that left a row stale, and it serves any number
// of goroutines.
type FormulaRunner interface {
	// Evaluate is the value the source's function gives for a JSON object
	// of its inputs, as JSON, null when it gives none. An error that is a
	// FormulaFailure is what the source did, which the row is settled with.
	// Any other error is what the host lacked: it says nothing of the
	// source, so the field stays stale.
	Evaluate(source string, inputs json.RawMessage) (json.RawMessage, error)
}

// FormulaFailure is an error a FormulaRunner gives for what a source did.
// The same source and inputs fail the same way again.
type FormulaFailure interface {
	error
	// FormulaFailure is the failure as settle takes it: its class, one of
	// compile, threw, timeout, memory and result, and its message.
	FormulaFailure() (class, message string)
}

// FormulaSettling is a host's evaluator and who it settles a row's formulas
// as. A settle holds the permission the type's Formulas config names beside
// the caller's own.
type FormulaSettling struct {
	Runner FormulaRunner
	Caller Caller
}

var processSettling atomic.Pointer[FormulaSettling]

// SettleFormulasWith gives every Host of the process that names no
// Formulas of its own an evaluator that runs the source of a Formulas field
// (#1314), settling as subject. A generated server, job or worker calls it
// once, before it serves, when a table of its database has such a field, so
// its repositories, its behavior operations and its behavior workers all
// settle with it. The first call holds: false for a later one, which
// changes nothing.
func SettleFormulasWith(runner FormulaRunner, subject string) bool {
	return processSettling.CompareAndSwap(nil, &FormulaSettling{Runner: runner, Caller: Caller{Subject: subject}})
}

// settling is the host's evaluator, else the process's; nil for a host that
// settles nothing.
func (h Host) settling() *FormulaSettling {
	switch {
	case h.settle:
		return nil
	case h.Formulas != nil:
		return h.Formulas
	}
	return processSettling.Load()
}

// formulasConfig is what the adapter reads of a type's Formulas config.
type formulasConfig struct {
	Permission *string `json:"permission"`
	Fields     map[string]struct {
		Source *string `json:"source"`
	} `json:"fields"`
}

// formulasConfigOf is a type's Formulas config, when it composes one and a
// formula of it gives its source; nil otherwise. A type whose formulas all
// name their functions is its implementation's to settle.
func formulasConfigOf(table *Table) *formulasConfig {
	at := slices.IndexFunc(table.Spec.Uses, func(use UseSpec) bool { return use.Behavior == formulasBehavior })
	if at < 0 {
		return nil
	}
	var config formulasConfig
	if json.Unmarshal(table.Spec.Uses[at].Config, &config) != nil {
		return nil
	}
	for _, field := range config.Fields {
		if field.Source != nil {
			return &config
		}
	}
	return nil
}

// staleRows are the rows a command's change set wrote that hold a stale
// formula, each once, of a type one of whose formulas gives its source. An
// update and a restore name the owned fields they set alone, so a row that
// was stale before and is stale still is known by the read the core made of
// it.
func staleRows(layout *Layout, command Command, changes *ChangeSet, reads []Answered) []rowID {
	var rows []rowID
	sourced := map[string]bool{}
	for _, write := range changes.Rows {
		if write.Kind != RowCreate && write.Kind != RowUpdate && write.Kind != RowRestore {
			continue
		}
		key := keyOfCommand(command)
		if write.Key != nil {
			key = *write.Key
		}
		table := layout.Types[write.Type]
		if key == "" || table == nil {
			continue
		}
		gives, known := sourced[write.Type]
		if !known {
			gives = formulasConfigOf(table) != nil
			sourced[write.Type] = gives
		}
		if !gives {
			continue
		}
		row := rowID{typeName: write.Type, key: key}
		rows = slices.DeleteFunc(rows, func(held rowID) bool { return held == row })
		stale, set := hasStale(write.Owned)
		if !set && write.Kind != RowCreate {
			stale = wasStale(reads, row)
		}
		if stale {
			rows = append(rows, row)
		}
	}
	return rows
}

// hasStale is the hasStale a row's owned fields hold, and whether they hold
// one.
func hasStale(owned map[string]map[string]json.RawMessage) (stale, set bool) {
	value, set := owned[formulasBehavior]["hasStale"]
	return string(bytes.TrimSpace(value)) == "true", set
}

// wasStale is whether the row the core read held a stale formula: read by
// its key, live or deleted, or by the walk that found a row a restore brings
// back beside the command's own (#1360).
func wasStale(reads []Answered, row rowID) bool {
	for _, read := range reads {
		if read.Request.Type != row.typeName {
			continue
		}
		var found *Row
		switch {
		case read.Request.Kind == ReadKindRow && read.Request.Key == row.key:
			found = read.Answer.Row
		case read.Request.Kind == ReadKindBelow && read.Answer.Linked != nil:
			linked := read.Answer.Linked.Rows
			if at := slices.IndexFunc(linked, func(keyed KeyedRow) bool { return keyed.Key == row.key }); at >= 0 {
				found = &linked[at].Row
			}
		}
		if found == nil {
			continue
		}
		if stale, _ := hasStale(found.Owned); stale {
			return true
		}
	}
	return false
}

// settleStale settles the sources of each row a command left stale, in the
// host's transaction and at the command's time, as the settling caller. The
// settle's write of the row stamps the table's updatedAt, as any write of it
// does, and leaves who updated it as the command wrote it. A pending or a
// settle the core refuses leaves the row stale, as a host with no evaluator
// would: the write stands, and a later write of the row settles it.
func settleStale(ctx context.Context, host Host, settling *FormulaSettling, rows []rowID, now int64) error {
	// A settle settles nothing more of its own.
	host.settle = true
	for _, row := range rows {
		table := host.Layout.Types[row.typeName]
		config := formulasConfigOf(table)
		if config == nil || config.Permission == nil {
			continue
		}
		caller := settling.Caller
		if !slices.Contains(caller.Permissions, *config.Permission) {
			caller.Permissions = append(slices.Clone(caller.Permissions), *config.Permission)
		}
		run := func(operation string, params json.RawMessage, opts *ExecuteOptions) (json.RawMessage, error) {
			result, err := Execute(ctx, host, row.typeName, Command{Caller: caller, Now: now, Request: host.request(), Action: Action{
				Kind: ActionOperation, Key: row.key, UseID: formulasBehavior, Operation: operation, Params: params,
			}}, opts)
			if err == nil {
				return result.Result, nil
			}
			// A refusal the database made leaves no transaction to go on in.
			if refusal, ok := AsRefusal(err); ok && !refusal.fromStore {
				return nil, nil
			}
			return nil, err
		}
		answer, err := run("pending", emptyObject, nil)
		if err != nil {
			return err
		}
		var listed pendingFormulas
		if answer == nil || json.Unmarshal(answer, &listed) != nil || listed.Basis == nil {
			continue
		}
		params, err := listed.settle(settling.Runner)
		if err != nil {
			return err
		}
		if params == nil {
			continue
		}
		stamped := &ExecuteOptions{}
		if table.UpdatedAt != "" {
			stamped.NowColumns = []string{table.UpdatedAt}
		}
		if _, err := run("settle", params, stamped); err != nil {
			return err
		}
	}
	return nil
}

// pendingFormulas is what an answer of pending lists: the basis a settle
// gives back and the row's stale fields, in dependency order.
type pendingFormulas struct {
	Basis *string          `json:"basis"`
	Items []pendingFormula `json:"items"`
}

type pendingFormula struct {
	Field  string          `json:"field"`
	Source *string         `json:"source"`
	Inputs json.RawMessage `json:"inputs"`
	// Awaits are the inputs whose fields are stale too, and Failed those
	// that gave no value.
	Awaits []string `json:"awaits"`
	Failed []string `json:"failed"`
}

// settle computes the items in the order pending lists them and gives the
// params of the settle of what was computed, or nil when there is nothing
// to settle: each source is called with its inputs, and a value computed
// here is what a later field that awaits it reads. A field whose function is
// named and not given is left to the implementation, and so is every field
// that awaits it, or awaits one this pass does not compute (a field of the
// row before). A field with an input that gave no value (a failed field, a
// set past its bound) is left to settle, which fails it with the input it
// read: the row is settled for it alone, with no value and no error given.
func (p pendingFormulas) settle(runner FormulaRunner) (json.RawMessage, error) {
	var values, errs jsonObject
	// Whether a settle is owed for a field the core fails itself.
	owed := false
	for _, item := range p.Items {
		if len(item.Failed) > 0 {
			owed = owed || len(item.Awaits) == 0
			continue
		}
		if item.Source == nil || slices.ContainsFunc(item.Awaits, func(name string) bool { return values.at(name) < 0 }) {
			continue
		}
		inputs, err := jsonObjectOf(item.Inputs)
		if err != nil {
			return nil, fmt.Errorf("rules: the inputs of the formula %s: %w", item.Field, err)
		}
		for _, name := range item.Awaits {
			// A field that holds no value is no member of the inputs.
			if value := values[values.at(name)].value; string(value) == "null" {
				inputs.remove(name)
			} else {
				inputs.set(name, value)
			}
		}
		value, err := runner.Evaluate(*item.Source, inputs.text())
		var failure FormulaFailure
		switch {
		case err == nil:
			if value = bytes.TrimSpace(value); len(value) == 0 {
				value = json.RawMessage(`null`)
			}
			values.set(item.Field, value)
		case errors.As(err, &failure):
			class, message := failure.FormulaFailure()
			encoded, err := json.Marshal(map[string]string{"class": class, "message": message})
			if err != nil {
				return nil, fmt.Errorf("rules: encode the failure of the formula %s: %w", item.Field, err)
			}
			errs.set(item.Field, encoded)
		}
	}
	if !owed && len(values) == 0 && len(errs) == 0 {
		return nil, nil
	}
	basis, err := json.Marshal(*p.Basis)
	if err != nil {
		return nil, fmt.Errorf("rules: encode the basis of a settle: %w", err)
	}
	return jsonObject{{"basis", basis}, {"values", values.text()}, {"errors", errs.text()}}.text(), nil
}

// jsonObject is a JSON object with its members in their order: the order a
// source meets its inputs in, and the values as the text they are.
type jsonObject []jsonMember

type jsonMember struct {
	name  string
	value json.RawMessage
}

// jsonObjectOf reads an object; nil text is an empty one.
func jsonObjectOf(text json.RawMessage) (jsonObject, error) {
	if len(text) == 0 {
		return nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(text))
	open, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	if open != json.Delim('{') {
		return nil, fmt.Errorf("%s is no object", text)
	}
	var object jsonObject
	for decoder.More() {
		name, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		object = append(object, jsonMember{name.(string), value})
	}
	return object, nil
}

func (o jsonObject) at(name string) int {
	return slices.IndexFunc(o, func(member jsonMember) bool { return member.name == name })
}

// set gives a member its value, in its place, or last when the object has
// none of its name.
func (o *jsonObject) set(name string, value json.RawMessage) {
	if at := o.at(name); at >= 0 {
		(*o)[at].value = value
		return
	}
	*o = append(*o, jsonMember{name, value})
}

func (o *jsonObject) remove(name string) {
	*o = slices.DeleteFunc(*o, func(member jsonMember) bool { return member.name == name })
}

func (o jsonObject) text() json.RawMessage {
	var text bytes.Buffer
	text.WriteByte('{')
	for i, member := range o {
		if i > 0 {
			text.WriteByte(',')
		}
		text.WriteString(jsonText(member.name))
		text.WriteByte(':')
		text.Write(member.value)
	}
	text.WriteByte('}')
	return text.Bytes()
}
