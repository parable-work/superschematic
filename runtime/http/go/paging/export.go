package paging

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/response"
)

/*
An export (#820): the route the loader adds beside a list that declares
export, which streams every row the list holds for its caller, one JSON
value a line (application/x-ndjson).

It reads the list a page at a time, by the list's own function, so an
export holds what the list holds: its filter, its search and its order, its
row rule, its table's @audience and its tenant. A page is read once the one
before it is written, and none is kept, so a slow client holds neither the
rows nor a transaction. Each page is a transaction of its own, after the
last row of the one before: an export is no snapshot, and a row written
behind the cursor while it runs is not in it.

An export may outlast what let its caller begin it, so the caller is
established anew before each page after the first, as a subscription's is
before each run. One who may no longer read gets no more rows, and the
refusal as the last line.

A page that fails before the first byte is answered as the list answers it.
After it the status is sent, so the stream says how it ended in its last
line, which no row can be, since no view has a member whose name begins
with $:

	{"$end":{"rows":1204}}      every row was sent
	{"$error":{"status":500,…}} the rows stop short, for this problem

A stream that ends with neither was cut.
*/

// ExportContentType is the media type of an export.
const ExportContentType = "application/x-ndjson"

// ExportOptions is an export's list: its @paginated limits, whose MaxLimit
// is how many rows a page of the export reads, and Timeout, its @timeout,
// which bounds the read of the first page; zero is none. The rest of the
// stream lasts as long as its client reads. Recheck establishes the caller
// of r anew and returns the request that carries it, or the problem it is
// refused with; nil when the route checks no caller.
type ExportOptions struct {
	Spec    Spec
	Timeout time.Duration
	Recheck func(r *http.Request) (fresh *http.Request, refusal []byte)
}

// Export streams every row of a list as lines: read answers the page it is
// asked for, by the list's own function, and respond answers an error of
// it as the list's route does.
func Export[T any](w http.ResponseWriter, r *http.Request, options ExportOptions, read func(ctx context.Context, page Request) (Page[T], error), respond func(w http.ResponseWriter, r *http.Request, err error)) {
	asked := Request{Limit: options.Spec.MaxLimit}
	if options.Spec.Sort != nil {
		sort, ok := ReadSort(w, r, *options.Spec.Sort)
		if !ok {
			return
		}
		asked.Sort = sort
	}
	page, err := firstPage(r.Context(), options.Timeout, asked, read)
	if err != nil {
		if options.Timeout > 0 && errors.Is(err, context.DeadlineExceeded) {
			response.RequestError(w, r, http.StatusGatewayTimeout, "Gateway Timeout", "gateway_timeout")
			return
		}
		respond(w, r, err)
		return
	}

	header := w.Header()
	header.Set("Content-Type", ExportContentType)
	header.Set("Cache-Control", "no-store")
	header.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	stream := http.NewResponseController(w)
	rows := 0
	var refusal []byte
	for {
		var lines bytes.Buffer
		out := json.NewEncoder(&lines)
		for _, item := range page.Items {
			if err = out.Encode(item); err != nil {
				break
			}
			rows++
		}
		last := err != nil || refusal != nil || page.Next == nil
		if refusal != nil {
			_ = out.Encode(map[string]json.RawMessage{"$error": problemIn(refusal)})
		} else if err != nil {
			_ = out.Encode(map[string]json.RawMessage{"$error": problemOf(r, err, respond)})
		} else if last {
			_ = out.Encode(map[string]any{"$end": map[string]int{"rows": rows}})
		}
		// Write waits for a slow client, and fails for one that is gone.
		if _, err := w.Write(lines.Bytes()); err != nil {
			return
		}
		_ = stream.Flush()
		if last {
			return
		}
		asked.Cursor = *page.Next
		page = Page[T]{}
		current := r
		if options.Recheck != nil {
			current, refusal = options.Recheck(r)
		}
		if refusal == nil {
			if page, err = read(current.Context(), asked); err != nil {
				page = Page[T]{}
			}
		}
		if (refusal != nil || err != nil) && r.Context().Err() != nil {
			// The client is gone: there is no one to tell.
			return
		}
	}
}

// firstPage reads the first page within timeout, zero for none.
func firstPage[T any](ctx context.Context, timeout time.Duration, asked Request, read func(ctx context.Context, page Request) (Page[T], error)) (Page[T], error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	page, err := read(ctx, asked)
	if err != nil && ctx.Err() != nil {
		err = errors.Join(ctx.Err(), err)
	}
	return page, err
}

// problemOf is the problem respond answers err with.
func problemOf(r *http.Request, err error, respond func(w http.ResponseWriter, r *http.Request, err error)) json.RawMessage {
	held := &heldProblem{header: http.Header{}}
	respond(held, r, err)
	return problemIn(held.body.Bytes())
}

// problemIn is the problem of an answer's body, and a server's own when the
// body is none.
func problemIn(body []byte) json.RawMessage {
	if !json.Valid(body) {
		return json.RawMessage(`{"type":"about:blank","title":"Internal Server Error","status":500,"detail":"` + response.InternalErrorDetail + `"}`)
	}
	return bytes.TrimSpace(body)
}

// heldProblem holds a problem rather than sending it.
type heldProblem struct {
	header http.Header
	body   bytes.Buffer
}

func (h *heldProblem) Header() http.Header         { return h.header }
func (h *heldProblem) WriteHeader(int)             {}
func (h *heldProblem) Write(p []byte) (int, error) { return h.body.Write(p) }
