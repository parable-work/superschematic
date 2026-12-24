// Package batch runs an operation once for each id a request names (#819):
// the routes the loader adds beside an update, a delete or a behavior's
// operation that declares batch, which a generated server's batches.go
// serves.
//
// A row runs by the operation's own function, handed the batch's
// transaction, in which its own transaction is a savepoint. So a row is held
// to all a request to the one-row route is held to: its row rule, its
// table's @audience, its tenant, the behaviors' core; and it leaves the
// events that request would leave. No statement of a batch writes more than
// one row of the operation's.
//
// A row the operation refuses, with a status of 400 to 499, rolls the whole
// batch back when onError is abort, the default, and the answer is the
// refusal, details.batch naming the row; with continue it rolls its own
// savepoint back, and the answer says how each row went, in the order asked.
// Any other failure is the batch's, whatever onError says: what a server
// could not do is no answer about a row.
//
// A transaction holds the locks of the rows it wrote until it ends, so two
// batches over the same rows in opposite orders each wait for the other
// until the database ends one of them. The batch it ends runs again from its
// start, having written nothing.
//
// The TypeScript runtime's batch-routes.ts and the Rust runtime's batch
// module do the same.
package batch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/bodyargs"
	"github.com/parable-work/superschematic/runtime/http/go/response"
	"github.com/parable-work/superschematic/runtime/schema/go/validate"
)

// attempts is how many times a batch runs that the database ends to break a
// deadlock, as many as the behaviors' core runs a command whose row keeps
// moving.
const attempts = 5

// Row is how one row of a batch went: the operation's result, or the
// problem it refused the row with.
type Row[K, V any] struct {
	ID      K        `json:"id"`
	OK      bool     `json:"ok"`
	Value   *V       `json:"value,omitempty"`
	Problem *Problem `json:"problem,omitempty"`
}

// Result is a batch's answer: one row for each id, in the order asked.
type Result[K, V any] struct {
	Results []Row[K, V] `json:"results"`
}

// Problem is why a batch did not write a row: what the row's own request
// would have been answered with.
type Problem struct {
	Status  int             `json:"status"`
	Title   string          `json:"title"`
	Detail  string          `json:"detail"`
	Code    string          `json:"code,omitempty"`
	Details json.RawMessage `json:"details,omitempty"`
	Errors  json.RawMessage `json:"errors,omitempty"`
}

// Responder answers an operation's error, as its one-row route does.
type Responder func(w http.ResponseWriter, r *http.Request, err error)

// Batch is one request's batch: the operation, by name, the ids asked for,
// in order, whether a refused row ends it, and how its route answers an
// error.
type Batch[K any] struct {
	Operation string
	IDs       []K
	Continue  bool
	Respond   Responder
}

// Input is the input member of a batch's body as its JSON holds it, which an
// operation reads for each row as it reads its own request's body. A batch
// without one is refused at the member: read as an empty input, it would
// answer that it wrote each row.
func Input(body json.RawMessage) (json.RawMessage, *bodyargs.InputRefusal) {
	var members struct {
		Input json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(body, &members); err != nil {
		return nil, &bodyargs.InputRefusal{Detail: bodyargs.BodyNotJSON}
	}
	if members.Input == nil || string(members.Input) == "null" {
		errs := validate.NewValidationErrors()
		errs.AddFieldError("input", "required", "required field")
		return nil, bodyargs.Mismatch("validation failed", errs)
	}
	return members.Input, nil
}

// repeated is the errors of the ids that name a row an id before them names,
// at their places in the body; nil when each names a row of its own.
func repeated[K comparable](ids []K) validate.ValidationErrors {
	var errs validate.ValidationErrors
	seen := make(map[K]int, len(ids))
	for i, id := range ids {
		first, held := seen[id]
		if !held {
			seen[id] = i
			continue
		}
		if errs == nil {
			errs = validate.NewValidationErrors()
		}
		errs.AddFieldError(fmt.Sprintf("ids[%d]", i), "unique", fmt.Sprintf("names the row ids[%d] names", first))
	}
	return errs
}

// answered is the answer to a row's error, held rather than sent.
type answered struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (a *answered) Header() http.Header { return a.header }

func (a *answered) WriteHeader(status int) {
	if a.status == 0 {
		a.status = status
	}
}

func (a *answered) Write(p []byte) (int, error) {
	a.WriteHeader(http.StatusOK)
	return a.body.Write(p)
}

// stopped ends a batch's transaction with the answer the batch gets.
type stopped struct {
	answer *answered
	// row is set when the batch stops at a row the operation refused, whose
	// problem the answer is.
	row *struct {
		id    any
		index int
	}
	err error
}

func (s *stopped) Error() string { return "batch: " + s.err.Error() }
func (s *stopped) Unwrap() error { return s.err }

// ended reports whether the database ended the transaction err is of so
// another could go on: serialization_failure or deadlock_detected. Nothing
// of it was written, so it may run again.
func ended(err error) bool {
	var state interface{ SQLState() string }
	if errors.As(err, &state) {
		return state.SQLState() == "40001" || state.SQLState() == "40P01"
	}
	// A command of the behaviors' core is refused as busy for either
	// (rules.Refusal), and the refusal does not unwrap to it (#1360).
	var refused interface{ TransactionEnded() bool }
	return errors.As(err, &refused) && refused.TransactionEnded()
}

// Run runs row once for each id of b, in the order asked, in one
// transaction, and returns how each went. transaction opens it, and row runs
// the operation for one id in a savepoint of tx. ok is false when the batch
// was refused or failed, which Run has answered w with.
func Run[K comparable, V, T any](w http.ResponseWriter, r *http.Request, b Batch[K], transaction func(ctx context.Context, fn func(tx T) error) error, row func(ctx context.Context, tx T, id K) (V, error)) (result Result[K, V], ok bool) {
	if errs := repeated(b.IDs); errs != nil {
		response.LoggedInputRefusal(w, r, bodyargs.Mismatch("validation failed", errs))
		return result, false
	}
	for attempt := 1; ; attempt++ {
		err := transaction(r.Context(), func(tx T) (err error) {
			result.Results, err = rows(r, b, tx, row)
			return err
		})
		if err == nil {
			return result, true
		}
		var stop *stopped
		switch {
		case ended(err) && attempt < attempts:
			if pause(r.Context(), attempt) {
				continue
			}
			// The caller is gone or the operation's time is up.
			b.Respond(w, r, r.Context().Err())
		case ended(err):
			// The TypeScript and Rust runtimes answer the same words.
			response.LoggedError(w, r, http.StatusServiceUnavailable, fmt.Sprintf("%s: other writes held the batch's rows each of the %d times it ran, and nothing was written; it may be tried again", b.Operation, attempts), "busy")
		case errors.As(err, &stop):
			stop.send(w)
		default:
			b.Respond(w, r, err)
		}
		return result, false
	}
}

// rows is one attempt's rows, in tx.
func rows[K, V, T any](r *http.Request, b Batch[K], tx T, row func(ctx context.Context, tx T, id K) (V, error)) ([]Row[K, V], error) {
	ctx := r.Context()
	results := make([]Row[K, V], 0, len(b.IDs))
	for index, id := range b.IDs {
		// The caller is gone or the operation's time is up: nothing is kept.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		value, err := row(ctx, tx, id)
		if err == nil {
			results = append(results, Row[K, V]{ID: id, OK: true, Value: &value})
			continue
		}
		if ended(err) || ctx.Err() != nil {
			return nil, err
		}
		answer := &answered{header: http.Header{}}
		b.Respond(answer, r, err)
		stop := &stopped{answer: answer, err: err}
		if answer.status < 400 || answer.status > 499 {
			return nil, stop
		}
		if !b.Continue {
			stop.row = &struct {
				id    any
				index int
			}{id, index}
			return nil, stop
		}
		problem := &Problem{}
		if err := json.Unmarshal(answer.body.Bytes(), problem); err != nil {
			return nil, err
		}
		results = append(results, Row[K, V]{ID: id, Problem: problem})
	}
	return results, nil
}

// send answers w as the row's own request would have been answered, with
// which row it was in details.batch.
func (s *stopped) send(w http.ResponseWriter) {
	for name, values := range s.answer.header {
		w.Header()[name] = values
	}
	var problem map[string]json.RawMessage
	var code string
	if err := json.Unmarshal(s.answer.body.Bytes(), &problem); err != nil {
		w.WriteHeader(s.answer.status)
		_, _ = w.Write(s.answer.body.Bytes())
		return
	}
	_ = json.Unmarshal(problem["code"], &code)
	body := map[string]any{}
	for name, value := range problem {
		body[name] = value
	}
	if s.row != nil {
		details := map[string]any{}
		if held, ok := problem["details"]; ok {
			var members map[string]json.RawMessage
			if err := json.Unmarshal(held, &members); err == nil {
				for name, value := range members {
					details[name] = value
				}
			} else {
				details["details"] = held
			}
		}
		details["batch"] = map[string]any{"id": s.row.id, "index": s.row.index}
		body["details"] = details
	}
	response.WriteProblem(w, s.answer.status, s.answer.header.Get("Content-Type"), code, body)
}

// pause waits a little, longer after each attempt, so two batches that met
// do not meet again; false when ctx ends first.
func pause(ctx context.Context, attempt int) bool {
	timer := time.NewTimer(rand.N(25 * time.Millisecond << attempt))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
