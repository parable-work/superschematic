package ruleshandler

// What a host with a formula evaluator does for Formulas (#1314), as the
// Rust handler's settle.rs and the TypeScript library's formulas.ts do. The
// handler runs no function: a row's pending lists its stale formula fields
// with their inputs, and settle takes the values back. A field that gives
// its source, one JavaScript function of an object of its inputs, is
// computed by the host's evaluator, which this file drives: the sources of
// a define's document it refuses, the rows a request's unit left with a
// stale formula, settled in the request's own transaction, and a type's
// rows computed again after a publish.
//
// The evaluator is an interface here, so a host with none builds no
// WebAssembly runtime. runtime/formulas/go's Evaluator is one.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
)

// formulasUse is the behavior whose fields a host with an evaluator
// computes. A type composes it once and on no field, so its use's id is its
// name.
const formulasUse = "Formulas"

// FormulaRunner checks and runs a formula's source. runtime/formulas/go's
// Evaluator is one. Both calls answer at once, since a host makes them
// inside the transaction of the write that left a row stale.
type FormulaRunner interface {
	// Check is nil for a source a row can be computed with, and why not
	// otherwise. A define refuses a schema with a source it refuses.
	Check(source string) error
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

// FormulaSettling is what a run settles formulas with: the evaluator, and
// the caller a settle runs as beside the permission the type's Formulas
// config names, so who writes a row needs none.
type FormulaSettling struct {
	Evaluator FormulaRunner
	// Caller is SystemCaller, the runner's own, when it names no subject.
	Caller Caller
}

func (f *FormulaSettling) caller() Caller {
	if f.Caller.Subject == "" {
		return SystemCaller()
	}
	return f.Caller
}

// refusedSources are the Formulas sources of a define's document that the
// evaluator refuses, each with why: what the handler's run takes as
// "sources", and refuses the define with. A document names a type's
// behaviors at its top or, when it wraps its types, under types. Empty for
// any other request, and for a document the handler refuses itself.
func refusedSources(evaluator FormulaRunner, request []byte) map[string]string {
	refused := map[string]string{}
	var asked struct {
		Kind     string          `json:"kind"`
		Document json.RawMessage `json:"document"`
	}
	if json.Unmarshal(request, &asked) != nil || asked.Kind != "define" {
		return refused
	}
	var wrapped struct {
		Types map[string]json.RawMessage `json:"types"`
	}
	// A document whose types are no object holds none.
	_ = json.Unmarshal(asked.Document, &wrapped)
	documents := []json.RawMessage{asked.Document}
	for _, document := range wrapped.Types {
		documents = append(documents, document)
	}
	for _, document := range documents {
		for _, source := range sourcesOf(document) {
			if _, known := refused[source]; known {
				continue
			}
			err := evaluator.Check(source)
			var failure FormulaFailure
			switch {
			case err == nil:
			case errors.As(err, &failure):
				_, refused[source] = failure.FormulaFailure()
			default:
				refused[source] = "the host's evaluator did not run: " + err.Error()
			}
		}
	}
	return refused
}

// sourcesOf are the sources of a type's Formulas fields, and none for a
// document that reads as no type.
func sourcesOf(document json.RawMessage) []string {
	var read struct {
		Behaviors []json.RawMessage `json:"behaviors"`
	}
	_ = json.Unmarshal(document, &read)
	var sources []string
	for _, behavior := range read.Behaviors {
		var used struct {
			Name   string `json:"name"`
			Config struct {
				Fields map[string]json.RawMessage `json:"fields"`
			} `json:"config"`
		}
		// Another behavior's config may hold fields of another shape.
		if json.Unmarshal(behavior, &used) != nil || used.Name != formulasUse {
			continue
		}
		for _, text := range used.Config.Fields {
			var field struct {
				Source *string `json:"source"`
			}
			if json.Unmarshal(text, &field) == nil && field.Source != nil {
				sources = append(sources, *field.Source)
			}
		}
	}
	return sources
}

// heldRow names a row a unit wrote.
type heldRow struct {
	typeName, id string
}

// staleRows are the rows a unit wrote that hold a stale formula field, each
// once and in the order they were written last: an insert, an update or a
// rewrite whose Formulas use owns hasStale true.
func staleRows(unit Unit) []heldRow {
	var rows []heldRow
	for _, write := range unit.Writes {
		if write.Write != "insert" && write.Write != "update" && write.Write != "rewrite" {
			continue
		}
		row := heldRow{write.Type, write.ID}
		rows = slices.DeleteFunc(rows, func(held heldRow) bool { return held == row })
		var owned struct {
			Formulas struct {
				HasStale bool `json:"hasStale"`
			} `json:"Formulas"`
		}
		if json.Unmarshal(write.Owned, &owned) == nil && owned.Formulas.HasStale {
			rows = append(rows, row)
		}
	}
	return rows
}

// answeredRow is the request that reads again the row a create, an update or
// an upsert answers with: the row of the request's type its unit created,
// the row it names, or the one that holds its key. Nil for any other
// request.
func answeredRow(request []byte, unit Unit) any {
	var asked struct {
		Kind string          `json:"kind"`
		Type string          `json:"type"`
		ID   string          `json:"id"`
		Key  json.RawMessage `json:"key"`
	}
	if json.Unmarshal(request, &asked) != nil {
		return nil
	}
	get := func(id string) any {
		return map[string]string{"kind": "get", "type": asked.Type, "id": id}
	}
	switch asked.Kind {
	case "update":
		return get(asked.ID)
	case "upsert":
		return map[string]any{"kind": "lookup", "type": asked.Type, "key": asked.Key}
	case "create":
		for _, write := range unit.Writes {
			if write.Write == "insert" && write.Type == asked.Type {
				return get(write.ID)
			}
		}
	}
	return nil
}

// settle settles the sources of each row a request's unit left with a stale
// formula, in the request's transaction: the row's pending, read as the
// settling caller, its sources computed, and the settle of them. It says
// whether any row was settled. A pending or a settle the handler refuses
// leaves the row stale, as a host with no evaluator would: the write stands,
// and a later settle computes it. errMoved when a fence did not hold, which
// runs the request again.
func (r *requestRun) settle(ctx context.Context, unit Unit) (bool, error) {
	settling := r.options.Formulas
	// Who settles each type's rows, read from its describe once a request.
	callers := map[string]*Caller{}
	settled := false
	for at, row := range staleRows(unit) {
		ask := func(request any, caller Caller, what string) (Outcome, error) {
			return r.ask(ctx, request, caller, "#"+what+strconv.Itoa(at))
		}
		caller, known := callers[row.typeName]
		if !known {
			described, err := ask(describeOf(row.typeName), settling.caller(), "describe")
			if err != nil {
				return false, err
			}
			caller = settling.callerOf(described)
			callers[row.typeName] = caller
		}
		if caller == nil {
			continue
		}
		listed, err := ask(formulasOperation(row.typeName, row.id, "pending", json.RawMessage(`{}`)), *caller, "pending")
		if err != nil {
			return false, err
		}
		params, err := pendingOf(listed).settle(settling.Evaluator)
		if err != nil {
			return false, err
		}
		if params == nil {
			continue
		}
		outcome, err := ask(formulasOperation(row.typeName, row.id, "settle", params), *caller, "settle")
		if err != nil {
			return false, err
		}
		settled = settled || outcome.OK()
	}
	return settled, nil
}

// callerOf is who settles a type's rows, by the answer of its describe: the
// settling caller holding the permission the type's Formulas config names,
// which pending and settle ask for. Nil for a type that composes no
// Formulas, or whose describe was refused.
func (f *FormulaSettling) callerOf(described Outcome) *Caller {
	if !described.OK() {
		return nil
	}
	var read struct {
		Uses []struct {
			ID     string          `json:"id"`
			Config json.RawMessage `json:"config"`
		} `json:"uses"`
	}
	if json.Unmarshal(described.Response, &read) != nil {
		return nil
	}
	for _, used := range read.Uses {
		var config struct {
			Permission *string `json:"permission"`
		}
		if used.ID != formulasUse || json.Unmarshal(used.Config, &config) != nil || config.Permission == nil {
			continue
		}
		caller := f.caller()
		if !slices.Contains(caller.Permissions, *config.Permission) {
			caller.Permissions = append(slices.Clone(caller.Permissions), *config.Permission)
		}
		return &caller
	}
	return nil
}

func describeOf(typeName string) any {
	return map[string]string{"kind": "describe", "type": typeName}
}

func formulasOperation(typeName, id, operation string, params json.RawMessage) any {
	return map[string]any{"kind": "operation", "type": typeName, "id": id, "use": formulasUse, "operation": operation, "params": params}
}

// pendingFormulas is what an answer of pending lists, or one row of
// staleFormulas: the basis a settle gives back and the row's stale fields,
// in dependency order.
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

// pendingOf is an answer of pending, and nothing to settle for a refusal.
func pendingOf(outcome Outcome) pendingFormulas {
	var listed pendingFormulas
	if !outcome.OK() || json.Unmarshal(outcome.Response, &listed) != nil {
		return pendingFormulas{}
	}
	return listed
}

// settle computes the items in the order pending lists them and gives the
// params of the settle of what was computed, or nil when there is nothing
// to settle: each source is called with its inputs, and a value computed
// here is what a later field that awaits it reads. A field whose function is
// named and not given is left to the host's own code, and so is every field
// that awaits it, or awaits one this pass does not compute (a field of the
// row before). A field with an input that gave no value (a failed field, a
// set past its bound) is left to settle, which fails it with the input it
// read: the row is settled for it alone, with no value and no error given.
func (p pendingFormulas) settle(evaluator FormulaRunner) (json.RawMessage, error) {
	if p.Basis == nil {
		return nil, nil
	}
	values, failures := []member{}, []member{}
	computed := map[string]json.RawMessage{}
	// Whether a settle is owed for a field the core fails itself.
	owed := false
	for _, item := range p.Items {
		if len(item.Failed) > 0 {
			owed = owed || len(item.Awaits) == 0
			continue
		}
		if item.Source == nil || slices.ContainsFunc(item.Awaits, func(name string) bool { return computed[name] == nil }) {
			continue
		}
		inputs, err := members(item.Inputs)
		if err != nil {
			return nil, fmt.Errorf("rules-handler: the inputs of the formula %s: %w", item.Field, err)
		}
		awaited := make([]member, len(item.Awaits))
		for at, name := range item.Awaits {
			awaited[at] = member{name, computed[name]}
		}
		// A field that holds no value is no member of the inputs: merged
		// clears a null one.
		value, err := evaluator.Evaluate(*item.Source, json.RawMessage(object(merged(inputs, awaited))))
		var failure FormulaFailure
		switch {
		case err == nil:
			if len(bytes.TrimSpace(value)) == 0 {
				value = json.RawMessage(`null`)
			}
			computed[item.Field] = value
			values = append(values, member{item.Field, value})
		case errors.As(err, &failure):
			class, message := failure.FormulaFailure()
			text, err := encode(map[string]string{"class": class, "message": message})
			if err != nil {
				return nil, err
			}
			failures = append(failures, member{item.Field, text})
		}
	}
	if !owed && len(values) == 0 && len(failures) == 0 {
		return nil, nil
	}
	return json.RawMessage(object([]member{
		{"basis", json.RawMessage(quote(*p.Basis))},
		{"values", json.RawMessage(object(values))},
		{"errors", json.RawMessage(object(failures))},
	})), nil
}

// Recalculated is what a recalculation did: the rows it settled, and how
// many of their fields took a value and how many an error.
type Recalculated struct {
	Rows    int
	Settled int
	Failed  int
}

// recalculatePage is how many rows a recalculation reads at a time:
// staleFormulas' most.
const recalculatePage = 100

// Recalculate computes again every row of a type that holds a stale formula,
// at now and in the store's active namespace (#1314): what a host with an
// evaluator runs after it serves a publish, which may have changed a source.
// It reads the type's rows a page at a time, and settles each in a
// transaction of its own by the type as it is live then, so a row written
// between refuses the settle and stays as it is for the write that sees it.
// Nothing with no evaluator in options, or for a type that composes no
// Formulas. A type the store does not hold is a *RefusalError.
func Recalculate(ctx context.Context, store Store, typeName string, now int64, fresh Fresh, options ServeOptions) (Recalculated, error) {
	var done Recalculated
	settling := options.Formulas
	if settling == nil {
		return done, nil
	}
	options.Respond = nil
	namespace := store.Namespace()
	run := func(request any, caller Caller) (Outcome, error) {
		id, uuid := fresh()
		return Serve(ctx, store, request, Context{Caller: caller, Now: now, Request: id, ID: uuid, Namespace: namespace}, options)
	}
	described, err := run(describeOf(typeName), settling.caller())
	if err != nil {
		return done, err
	}
	if !described.OK() {
		return done, &RefusalError{*described.Refused}
	}
	caller := settling.callerOf(described)
	if caller == nil {
		return done, nil
	}
	cursor := ""
	for {
		params := map[string]any{"all": true, "limit": recalculatePage}
		if cursor != "" {
			params["cursor"] = cursor
		}
		listed, err := run(map[string]any{"kind": "tableOperation", "type": typeName, "use": formulasUse, "operation": "staleFormulas", "params": params}, *caller)
		if err != nil {
			return done, err
		}
		if !listed.OK() {
			return done, &RefusalError{*listed.Refused}
		}
		var page struct {
			Items []struct {
				ID string `json:"id"`
				pendingFormulas
			} `json:"items"`
			Next *string `json:"next"`
		}
		if err := json.Unmarshal(listed.Response, &page); err != nil {
			return done, fmt.Errorf("rules-handler: decode the stale formulas of %s: %w", typeName, err)
		}
		for _, row := range page.Items {
			params, err := row.settle(settling.Evaluator)
			if err != nil {
				return done, err
			}
			if params == nil {
				continue
			}
			settled, err := run(formulasOperation(typeName, row.ID, "settle", params), *caller)
			if err != nil {
				return done, err
			}
			if !settled.OK() {
				continue
			}
			var answer struct {
				Settled []json.RawMessage `json:"settled"`
				Failed  []json.RawMessage `json:"failed"`
			}
			if err := json.Unmarshal(settled.Response, &answer); err != nil {
				return done, fmt.Errorf("rules-handler: decode a settle of %s: %w", typeName, err)
			}
			done.Rows++
			done.Settled += len(answer.Settled)
			done.Failed += len(answer.Failed)
		}
		if page.Next == nil || *page.Next == "" {
			return done, nil
		}
		cursor = *page.Next
	}
}
