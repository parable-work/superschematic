package requestctx

import (
	"errors"
	"fmt"
	"io"
	"net/http"
)

// ErrBodyTooLarge is ReadBody's refusal of a body over its limit, which a
// route answers with 413.
var ErrBodyTooLarge = errors.New("request body too large")

// ReadBody reads r's body, refusing one over limit bytes with
// ErrBodyTooLarge. io.ReadAll(io.LimitReader(r.Body, limit)) alone is not
// that: it hands back the first limit bytes as if they were the whole body.
// A body http.MaxBytesReader cut off earlier is ErrBodyTooLarge too, and a
// request with no body is an empty one.
func ReadBody(r *http.Request, limit int64) ([]byte, error) {
	if r.ContentLength > limit {
		return nil, fmt.Errorf("%w: over %d bytes", ErrBodyTooLarge, limit)
	}
	if r.Body == nil {
		return []byte{}, nil
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, fmt.Errorf("%w: over %d bytes", ErrBodyTooLarge, maxErr.Limit)
		}
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w: over %d bytes", ErrBodyTooLarge, limit)
	}
	return data, nil
}
