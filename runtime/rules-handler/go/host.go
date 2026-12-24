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
}

// errMoved is a run whose unit's fence did not hold.
var errMoved = errors.New("moved")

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
	requestText, err := encode(request)
	if err != nil {
		return Outcome{}, err
	}
	contextText, err := encode(rc)
	if err != nil {
		return Outcome{}, err
	}
	policyText, err := encode(policy)
	if err != nil {
		return Outcome{}, err
	}
	head := `{"request":` + string(requestText) + `,"context":` + string(contextText) + `,"policy":` + string(policyText)
	if options.Respond != nil {
		respondText, err := encode(options.Respond)
		if err != nil {
			return Outcome{}, err
		}
		head += `,"respond":` + string(respondText)
	}
	kind := kindOf(requestText)
	items := batchItems(requestText)
	for attempt := 0; attempt < layout.MaxAttempts; attempt++ {
		var outcome Outcome
		var err error
		if items != nil {
			itemHead := func(offset int) string {
				return fmt.Sprintf(`{"request":{"kind":"batch","items":[%s],"offset":%d,"total":%d},"context":%s,"policy":%s`, items[offset], offset, len(items), contextText, policyText)
			}
			outcome, err = attemptBatch(ctx, store, len(items), itemHead, layout.MaxReadRounds, options.Respond)
		} else {
			outcome, err = attemptOnce(ctx, store, kind, head, layout.MaxReadRounds)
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

// batchItems is the items of a batch (#1317) a host runs one at a time: a
// batch of two items or more that is not itself one item of another's run.
// Nil for any other request.
func batchItems(request []byte) []json.RawMessage {
	var head struct {
		Kind   string            `json:"kind"`
		Items  []json.RawMessage `json:"items"`
		Offset int               `json:"offset"`
		Total  *int              `json:"total"`
	}
	if err := json.Unmarshal(request, &head); err != nil || head.Kind != "batch" || len(head.Items) < 2 || head.Offset != 0 || head.Total != nil {
		return nil
	}
	return head.Items
}

// errUndone is a batch an item refused: what the items before it wrote goes
// with the rollback, and the refusal is the batch's.
var errUndone = errors.New("undone")

// attemptBatch runs a batch's items once in the store's own transaction,
// one at a time, each a batch of one that says where it stands (itemHead),
// its unit applied before the next item reads, so an item reads what the
// ones before it wrote: each item's result in order, committed, when every
// item's unit applied; the first refusal, rolled back; errMoved, rolled
// back, when a fence did not hold.
func attemptBatch(ctx context.Context, store Store, items int, itemHead func(offset int) string, maxReadRounds int, respond *Respond) (outcome Outcome, err error) {
	if err := store.Begin(ctx); err != nil {
		return Outcome{}, err
	}
	defer func() {
		if errors.Is(err, errUndone) {
			if err = store.Rollback(ctx); err == nil {
				outcome, err = written(outcome, respond)
			}
			return
		}
		if err != nil {
			if undo := store.Rollback(ctx); undo != nil && !errors.Is(err, errMoved) {
				err = errors.Join(err, undo)
			} else if undo != nil {
				err = undo
			}
			return
		}
		if err = store.Commit(ctx); err == nil {
			outcome, err = written(outcome, respond)
		}
	}()
	results := make([]json.RawMessage, 0, items)
	for offset := 0; offset < items; offset++ {
		one, err := runOnce(ctx, store, "batch", itemHead(offset), maxReadRounds)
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

// attemptOnce runs a request once in the store's own transaction: its
// outcome, committed, when its unit applied, errMoved, rolled back, when a
// fence did not hold.
func attemptOnce(ctx context.Context, store Store, kind, head string, maxReadRounds int) (outcome Outcome, err error) {
	if err := store.Begin(ctx); err != nil {
		return Outcome{}, err
	}
	defer func() {
		if err != nil {
			if undo := store.Rollback(ctx); undo != nil && !errors.Is(err, errMoved) {
				err = errors.Join(err, undo)
			} else if undo != nil {
				err = undo
			}
			return
		}
		err = store.Commit(ctx)
	}()
	return runOnce(ctx, store, kind, head, maxReadRounds)
}

// runOnce runs a request once in the transaction the store has open: its
// outcome when its unit applied, errMoved when a fence did not hold.
func runOnce(ctx context.Context, store Store, kind, head string, maxReadRounds int) (Outcome, error) {
	var answers []string
	for round := 0; round < maxReadRounds; round++ {
		out, err := Call(OpRun, []byte(head+`,"answers":{"reads":[`+strings.Join(answers, ",")+`]}}`))
		if err != nil {
			return Outcome{}, err
		}
		var s step
		if err := json.Unmarshal(out, &s); err != nil {
			return Outcome{}, fmt.Errorf("rules-handler: decode the handler's step: %w", err)
		}
		if s.Done == nil {
			for _, raw := range s.Read {
				var read StoreRead
				if err := json.Unmarshal(raw, &read); err != nil {
					return Outcome{}, fmt.Errorf("rules-handler: decode a read: %w", err)
				}
				answer, err := store.Read(ctx, read)
				if err != nil {
					return Outcome{}, err
				}
				answers = append(answers, "["+string(raw)+","+string(answer)+"]")
			}
			continue
		}
		done := s.Done
		if len(done.Unit.Writes) > 0 {
			applied, err := store.Apply(ctx, done.Unit)
			if err != nil {
				return Outcome{}, err
			}
			if !applied {
				return Outcome{}, errMoved
			}
		}
		if done.Refused != nil {
			return Outcome{Refused: done.Refused, HTTP: done.HTTP}, nil
		}
		return Outcome{Response: done.Response, HTTP: done.HTTP}, nil
	}
	return Outcome{}, &RefusalError{RefusalOf("internal", fmt.Sprintf("%s: the request still asked for reads after %d rounds", kind, maxReadRounds))}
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
