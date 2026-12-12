package erasure_test

import (
	"fmt"
	"testing"

	"github.com/parable-work/superschematic/runtime/http/go/erasure"
)

// Every erasure error answers with the status and code the TypeScript and
// Rust runtimes answer it with (runtime/http/rust/tests/erasure.rs holds
// Rust's to the same table).
func TestErasureErrorsAnswerTheSharedStatusAndCode(t *testing.T) {
	for _, c := range []struct {
		err    error
		status int
		code   string
	}{
		{erasure.ErrRootFenced, 403, "root_fenced"},
		{erasure.ErrIrreversible, 409, "erasure_irreversible"},
		{erasure.ErrConflict, 409, "conflict"},
		{erasure.ErrDigestMismatch, 409, "digest_mismatch"},
		{erasure.ErrLeaseLost, 503, "serving_lease_lost"},
		{erasure.ErrWorkLeaseLost, 409, "conflict"},
		{erasure.ErrNotFound, 404, "not_found"},
		{fmt.Errorf("a store failed"), 500, "internal_error"},
	} {
		ae := erasure.ToAppError(c.err)
		if got := ae.HTTPStatus(); got != c.status {
			t.Errorf("%v: status %d, want %d", c.err, got, c.status)
		}
		if ae.ErrorCode != c.code {
			t.Errorf("%v: code %q, want %q", c.err, ae.ErrorCode, c.code)
		}
	}
}
