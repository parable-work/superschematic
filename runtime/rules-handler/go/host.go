package ruleshandler

// The host loop over a store, as superschematic-rules-handler's serve and
// run_due run it in Rust (runtime/engine/rust/rules-handler/src/serve.rs)
// and the TypeScript library's serve and runDue
// (runtime/rules-handler/typescript/src/host.ts): each request in one
// transaction, its reads answered, its unit applied whole, run again from
// fresh state when a fence did not hold, up to the layout's MaxAttempts
// times, then refused as busy. The runner runs what the change queue holds
// and the deadlines due, each a request of its own. A batch (#1317) runs an
// item at a time in the one transaction, each item's unit applied before
// the next reads, and an item refused rolls back the ones before it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// status is the HTTP status each refusal code answers with, the engine's.
var status = map[string]int{
	"invalid_argument":    400,
	"forbidden":           403,
	"not_found":           404,
	"conflict":            409,
	"incompatible_change": 409,
	"vetoed":              409,
	"precondition_failed": 412,
	"invalid_schema":      422,
	"invalid_instance":    422,
	"behavior_error":      500,
	"internal":            500,
	"busy":                503,
}

// RefusalOf is a refusal of a code, as the core's Refusal::new makes it (an
// internal one of the class Error).
func RefusalOf(code, message string) Refusal {
	s, ok := status[code]
	if !ok {
		s = 500
	}
	class := "EngineError"
	if code == "internal" {
		class = "Error"
	}
	return Refusal{Code: code, Status: s, Class: class, Message: message}
}

// RefusalError is a refusal a store or the host loop returns: a unit that
// cannot apply as it stands, or a store that failed. Serve answers a
// request with it.
type RefusalError struct {
	Refusal Refusal
}

func (e *RefusalError) Error() string {
	return "rules-handler: " + e.Refusal.Code + ": " + e.Refusal.Message
}

// Store is what a store does for a host that drives the handler in one
// process, the handler's Store trait: each request in one transaction,
// which holds the store's one writer from its start. A failure is a
// *RefusalError: busy for a writer it waited on too long, internal for any
// other.
type Store interface {
	// Namespace is the active namespace the store reads and writes.
	Namespace() string
	// SetNamespace selects the active namespace ("" for "default").
	SetNamespace(namespace string)
	// Due is the deadlines due at a time, earliest first: what the runner
	// runs.
	Due(ctx context.Context, now int64) ([]DueDeadline, error)
	// Queued is the change queue's messages, first in first out.
	Queued(ctx context.Context) ([]QueuedChange, error)
	// Events is the event queue's messages after a number, in the order
	// written.
	Events(ctx context.Context, after int64) ([]QueuedEvent, error)
	// Begin begins the request's transaction.
	Begin(ctx context.Context) error
	// Commit commits it.
	Commit(ctx context.Context) error
	// Rollback rolls it back; nothing when none is open.
	Rollback(ctx context.Context) error
	// Read answers one read in the transaction with the answer's JSON
	// text, a StoreAnswer of the variant the read asks for.
	Read(ctx context.Context, read StoreRead) (json.RawMessage, error)
	// Apply applies a unit in the transaction: true when every write
	// applied, false, with none applied, when a fence did not hold (a row
	// moved), and a *RefusalError, with none applied, when the unit cannot
	// apply as it stands (a row of the id exists).
	Apply(ctx context.Context, unit Unit) (bool, error)
}

// Outcome is what a request came to: its answer (Response) or its refusal
// (Refused), and, when asked for, the HTTP response the handler wrote it
// as.
type Outcome struct {
	Response json.RawMessage
	Refused  *Refusal
	HTTP     *HTTPResponse
}

// OK says whether the request was answered, not refused.
func (o Outcome) OK() bool {
	return o.Refused == nil
}

// Respond is a routed request's answer and id, for the HTTP response the
// handler writes.
type Respond struct {
	Answer    any    `json:"answer"`
	RequestID string `json:"requestId"`
}

// ServeOptions is what a run of a request takes beside it.
type ServeOptions struct {
	// Policy is the access policy the handler asks (D58's JSON); "allowAll"
	// when nil.
	Policy any
	// Respond asks for the HTTP response the answer is written as.
	Respond *Respond
	// Formulas is the host's formula evaluator (#1314). With it a define
	// takes a Formulas field that gives its source, and a request that
	// leaves a row with a stale formula settles the row's sources in its own
	// transaction. Without it the handler refuses such a define. Recalculate
	// computes a type's rows again after a publish.
	Formulas *FormulaSettling
}

// errMoved is a run whose unit's fence did not hold.
var errMoved = errors.New("moved")

// requestRun is one request as Serve runs it: what every run made for it
// shares.
type requestRun struct {
	store         Store
	context       Context
	options       ServeOptions
	policy        []byte
	maxReadRounds int
}

// Serve runs one request to its outcome over a store, in a transaction of
// its own: committed when its unit applies (a refused request's unit, a
// deadline's spend, among them), rolled back otherwise. request is any
// value that encodes as the handler's Request: a struct, a map or a
// json.RawMessage. A store's *RefusalError is the request's refusal; any
// other error, the handler's among them, is returned.
func Serve(ctx context.Context, store Store, request any, rc Context, options ServeOptions) (Outcome, error) {
	layout, err := LayoutOf("")
	if err != nil {
		return Outcome{}, err
	}
	namespace := rc.Namespace
	if namespace == "" {
		namespace = "default"
	}
	store.SetNamespace(namespace)
	policy := options.Policy
	if policy == nil {
		policy = "allowAll"
	}
	policyText, err := encode(policy)
	if err != nil {
		return Outcome{}, err
	}
	requestText, err := encode(request)
	if err != nil {
		return Outcome{}, err
	}
	r := &requestRun{store: store, context: rc, options: options, policy: policyText, maxReadRounds: layout.MaxReadRounds}
	kind := kindOf(requestText)
	items := r.batchItems(requestText)
	head, err := r.head(requestText, rc, options.Respond)
	if err != nil {
		return Outcome{}, err
	}
	for attempt := 0; attempt < layout.MaxAttempts; attempt++ {
		var outcome Outcome
		var err error
		if items != nil {
			outcome, err = r.attemptBatch(ctx, items)
		} else {
			outcome, err = r.attemptOnce(ctx, requestText, kind, head)
		}
		if errors.Is(err, errMoved) {
			continue
		}
		var refused *RefusalError
		if errors.As(err, &refused) {
			// A store's refusal (a row of the id exists, a busy writer, a
			// failed statement) is the request's.
			return Outcome{Refused: &refused.Refusal}, nil
		}
		return outcome, err
	}
	busy := RefusalOf("busy", fmt.Sprintf("%s: the rows kept moving while the request ran; it ran %d times and nothing was written, so it may be tried again", kind, layout.MaxAttempts))
	return Outcome{Refused: &busy}, nil
}

// head is the handler's input for a request, up to its answers. A host with
// an evaluator says so with "sources" (#1314): the sources of a define's
// document its evaluator refuses, and none for any other request.
func (r *requestRun) head(request []byte, rc Context, respond *Respond) (string, error) {
	contextText, err := encode(rc)
	if err != nil {
		return "", err
	}
	head := `{"request":` + string(request) + `,"context":` + string(contextText) + `,"policy":` + string(r.policy)
	if r.options.Formulas != nil {
		sources, err := encode(refusedSources(r.options.Formulas.Evaluator, request))
		if err != nil {
			return "", err
		}
		head += `,"sources":` + string(sources)
	}
	if respond != nil {
		respondText, err := encode(respond)
		if err != nil {
			return "", err
		}
		head += `,"respond":` + string(respondText)
	}
	return head, nil
}

// batchItems is the items of a batch (#1317) a host runs one at a time: a
// batch of two items or more that is not itself one item of another's run,
// and with a formula evaluator a batch of one too, whose row is read again
// once it is settled. Nil for any other request.
func (r *requestRun) batchItems(request []byte) []json.RawMessage {
	var head struct {
		Kind   string            `json:"kind"`
		Items  []json.RawMessage `json:"items"`
		Offset int               `json:"offset"`
		Total  *int              `json:"total"`
	}
	fewest := 2
	if r.options.Formulas != nil {
		fewest = 1
	}
	if err := json.Unmarshal(request, &head); err != nil || head.Kind != "batch" || len(head.Items) < fewest || head.Offset != 0 || head.Total != nil {
		return nil
	}
	return head.Items
}

// errUndone is a batch an item refused: what the items before it wrote goes
// with the rollback, and the refusal is the batch's.
var errUndone = errors.New("undone")

// attemptBatch runs a batch's items once in the store's own transaction,
// one at a time, each a batch of one that says where it stands, its unit
// applied before the next item reads, so an item reads what the ones before
// it wrote: each item's result in order, committed, when every item's unit
// applied; the first refusal, rolled back; errMoved, rolled back, when a
// fence did not hold. The formulas the items left stale settle once, after
// the last.
func (r *requestRun) attemptBatch(ctx context.Context, items []json.RawMessage) (outcome Outcome, err error) {
	if err := r.store.Begin(ctx); err != nil {
		return Outcome{}, err
	}
	defer func() {
		if errors.Is(err, errUndone) {
			if err = r.store.Rollback(ctx); err == nil {
				outcome, err = written(outcome, r.options.Respond)
			}
			return
		}
		if err = r.end(ctx, err); err == nil {
			outcome, err = written(outcome, r.options.Respond)
		}
	}()
	results := make([]json.RawMessage, 0, len(items))
	rows := make([]any, 0, len(items))
	var unit Unit
	for offset, item := range items {
		head, err := r.head(fmt.Appendf(nil, `{"kind":"batch","items":[%s],"offset":%d,"total":%d}`, item, offset, len(items)), r.context, nil)
		if err != nil {
			return Outcome{}, err
		}
		one, wrote, err := r.runOnce(ctx, "batch", head)
		if err != nil {
			return Outcome{}, err
		}
		if one.Refused != nil {
			return Outcome{Refused: one.Refused}, errUndone
		}
		var answered struct {
			Results []json.RawMessage `json:"results"`
		}
		if err := json.Unmarshal(one.Response, &answered); err != nil {
			return Outcome{}, fmt.Errorf("rules-handler: decode a batch item's answer: %w", err)
		}
		results = append(results, answered.Results...)
		if r.options.Formulas != nil {
			rows = append(rows, answeredRow(item, wrote))
			unit.Writes = append(unit.Writes, wrote.Writes...)
		}
	}
	if r.options.Formulas != nil {
		settled, err := r.settle(ctx, unit)
		if err != nil {
			return Outcome{}, err
		}
		for at, row := range rows {
			if !settled || row == nil {
				continue
			}
			again, err := r.again(ctx, row, nil)
			if err != nil {
				return Outcome{}, err
			}
			if again.OK() {
				results[at] = again.Response
			}
		}
	}
	response, err := json.Marshal(map[string][]json.RawMessage{"results": results})
	if err != nil {
		return Outcome{}, err
	}
	return Outcome{Response: response}, nil
}

// written is an outcome with the HTTP response the handler writes it as,
// when one is asked for.
func written(outcome Outcome, respond *Respond) (Outcome, error) {
	if respond == nil {
		return outcome, nil
	}
	input := map[string]any{"answer": respond.Answer, "requestId": respond.RequestID}
	if outcome.Refused != nil {
		input["refused"] = outcome.Refused
	} else {
		input["response"] = outcome.Response
	}
	text, err := encode(input)
	if err != nil {
		return Outcome{}, err
	}
	out, err := Call(OpRespond, text)
	if err != nil {
		return Outcome{}, err
	}
	var http HTTPResponse
	if err := json.Unmarshal(out, &http); err != nil {
		return Outcome{}, fmt.Errorf("rules-handler: decode the handler's response: %w", err)
	}
	outcome.HTTP = &http
	return outcome, nil
}

// end ends an attempt's transaction: committed when it came to no error,
// and otherwise rolled back, with its error.
func (r *requestRun) end(ctx context.Context, err error) error {
	if err == nil {
		return r.store.Commit(ctx)
	}
	undo := r.store.Rollback(ctx)
	switch {
	case undo == nil:
		return err
	case errors.Is(err, errMoved):
		return undo
	}
	return errors.Join(err, undo)
}

// attemptOnce runs a request once in the store's own transaction: its
// outcome, committed, when its unit applied, errMoved, rolled back, when a
// fence did not hold. With an evaluator the formulas its unit left stale
// settle in the transaction (#1314), and a create, an update or an upsert
// then answers with the row as the settle left it.
func (r *requestRun) attemptOnce(ctx context.Context, request []byte, kind, head string) (outcome Outcome, err error) {
	if err := r.store.Begin(ctx); err != nil {
		return Outcome{}, err
	}
	defer func() { err = r.end(ctx, err) }()
	outcome, unit, err := r.runOnce(ctx, kind, head)
	if err != nil || r.options.Formulas == nil || !outcome.OK() {
		return outcome, err
	}
	settled, err := r.settle(ctx, unit)
	if err != nil {
		return Outcome{}, err
	}
	if row := answeredRow(request, unit); settled && row != nil {
		again, err := r.again(ctx, row, r.options.Respond)
		if err != nil {
			return Outcome{}, err
		}
		if again.OK() {
			return again, nil
		}
	}
	return outcome, nil
}

// again reads a settled row as the request's own caller, in the request's
// transaction.
func (r *requestRun) again(ctx context.Context, request any, respond *Respond) (Outcome, error) {
	return r.runMore(ctx, request, r.context, respond)
}

// ask runs a request the host makes for a request's stale row, in its
// transaction and as a caller of its own: the time and the namespace are
// the request's, and its id names what it is asked for.
func (r *requestRun) ask(ctx context.Context, request any, caller Caller, what string) (Outcome, error) {
	rc := r.context
	rc.Caller = caller
	rc.Request += what
	return r.runMore(ctx, request, rc, nil)
}

func (r *requestRun) runMore(ctx context.Context, request any, rc Context, respond *Respond) (Outcome, error) {
	text, err := encode(request)
	if err != nil {
		return Outcome{}, err
	}
	head, err := r.head(text, rc, respond)
	if err != nil {
		return Outcome{}, err
	}
	outcome, _, err := r.runOnce(ctx, kindOf(text), head)
	return outcome, err
}

// runOnce runs a request once in the transaction the store has open: its
// outcome and its unit when the unit applied, errMoved when a fence did not
// hold.
func (r *requestRun) runOnce(ctx context.Context, kind, head string) (Outcome, Unit, error) {
	var answers []string
	for round := 0; round < r.maxReadRounds; round++ {
		out, err := Call(OpRun, []byte(head+`,"answers":{"reads":[`+strings.Join(answers, ",")+`]}}`))
		if err != nil {
			return Outcome{}, Unit{}, err
		}
		var next step
		if err := json.Unmarshal(out, &next); err != nil {
			return Outcome{}, Unit{}, fmt.Errorf("rules-handler: decode the handler's step: %w", err)
		}
		if next.Done == nil {
			for _, raw := range next.Read {
				var read StoreRead
				if err := json.Unmarshal(raw, &read); err != nil {
					return Outcome{}, Unit{}, fmt.Errorf("rules-handler: decode a read: %w", err)
				}
				answer, err := r.store.Read(ctx, read)
				if err != nil {
					return Outcome{}, Unit{}, err
				}
				answers = append(answers, "["+string(raw)+","+string(answer)+"]")
			}
			continue
		}
		done := next.Done
		if len(done.Unit.Writes) > 0 {
			applied, err := r.store.Apply(ctx, done.Unit)
			if err != nil {
				return Outcome{}, Unit{}, err
			}
			if !applied {
				return Outcome{}, Unit{}, errMoved
			}
		}
		if done.Refused != nil {
			return Outcome{Refused: done.Refused, HTTP: done.HTTP}, done.Unit, nil
		}
		return Outcome{Response: done.Response, HTTP: done.HTTP}, done.Unit, nil
	}
	return Outcome{}, Unit{}, &RefusalError{RefusalOf("internal", fmt.Sprintf("%s: the request still asked for reads after %d rounds", kind, r.maxReadRounds))}
}

// kindOf is a request's kind, for a refusal's message.
func kindOf(request []byte) string {
	var head struct {
		Kind string `json:"kind"`
	}
	_ = json.Unmarshal(request, &head)
	return head.Kind
}

// Ran is one change or deadline the runner ran, and what it came to.
type Ran struct {
	Request json.RawMessage
	Outcome Outcome
}

// Fresh gives each request the runner runs its id and a fresh version 4
// UUID.
type Fresh func() (request, id string)

// changeRequest and deadlineRequest are the requests the runner runs.
type changeRequest struct {
	Kind   string          `json:"kind"`
	Type   string          `json:"type"`
	ID     string          `json:"id"`
	Change json.RawMessage `json:"change"`
	Seq    int64           `json:"seq"`
}

type deadlineRequest struct {
	Kind    string          `json:"kind"`
	Type    string          `json:"type"`
	ID      string          `json:"id"`
	Use     string          `json:"use"`
	Name    string          `json:"name"`
	At      int64           `json:"at"`
	Payload json.RawMessage `json:"payload"`
}

// RunDue runs what the change queue holds, first in first out and at most
// the layout's ChangesInTurn at a time, then the deadlines due at now,
// earliest first, then the changes still there and the ones those queued,
// and on, until neither holds any or the layout's MaxRuns have run: each a
// request of its own as caller, at now, in the store's active namespace.
func RunDue(ctx context.Context, store Store, now int64, caller Caller, fresh Fresh, options ServeOptions) ([]Ran, error) {
	layout, err := LayoutOf("")
	if err != nil {
		return nil, err
	}
	var ran []Ran
	namespace := store.Namespace()
	run := func(request any) error {
		text, err := encode(request)
		if err != nil {
			return err
		}
		id, uuid := fresh()
		outcome, err := Serve(ctx, store, json.RawMessage(text), Context{Caller: caller, Now: now, Request: id, ID: uuid, Namespace: namespace}, options)
		if err != nil {
			return err
		}
		ran = append(ran, Ran{Request: text, Outcome: outcome})
		return nil
	}
	for {
		progressed := false
		for changes := 0; ; changes++ {
			queued, err := store.Queued(ctx)
			if err != nil {
				return ran, err
			}
			if len(queued) == 0 {
				break
			}
			if len(ran) >= layout.MaxRuns {
				return ran, nil
			}
			if changes == layout.ChangesInTurn {
				break
			}
			first := queued[0]
			if err := run(changeRequest{Kind: "change", Type: first.Type, ID: first.ID, Change: first.Change, Seq: first.Seq}); err != nil {
				return ran, err
			}
			progressed = true
		}
		due, err := store.Due(ctx, now)
		if err != nil {
			return ran, err
		}
		for _, deadline := range due {
			if len(ran) >= layout.MaxRuns {
				return ran, nil
			}
			payload := deadline.Payload
			if len(payload) == 0 {
				payload = json.RawMessage("null")
			}
			if err := run(deadlineRequest{Kind: "deadline", Type: deadline.Type, ID: deadline.ID, Use: deadline.UseID, Name: deadline.Name, At: deadline.At, Payload: payload}); err != nil {
				return ran, err
			}
			progressed = true
		}
		if !progressed {
			return ran, nil
		}
		queued, err := store.Queued(ctx)
		if err != nil {
			return ran, err
		}
		if len(queued) == 0 {
			return ran, nil
		}
	}
}
