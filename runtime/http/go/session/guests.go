package session

import (
	"context"
	"net/http"

	"github.com/parable-work/superschematic/runtime/http/go/response"
)

// GuestAuthority says whether a caller is a guest (#1360). The generated
// ORM's Sharing is one.
type GuestAuthority interface {
	MarkGuest(ctx context.Context, caller Caller) (Caller, error)
}

// GuestAuthenticator is inner, the auth step, followed by the marking of its
// caller: a person the database knows for a guest, or an agent run for one, is
// a guest on this request, whether or not inner knows of guests (#1360). The
// flag is read on every request, and one that inner set stays.
func GuestAuthenticator(people GuestAuthority, inner func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		marked := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			caller := GetCaller(r.Context())
			if caller.Anonymous() || caller.Guest {
				next.ServeHTTP(w, r)
				return
			}
			known, err := people.MarkGuest(r.Context(), caller)
			if err != nil {
				response.Error(w, http.StatusInternalServerError, "Internal server error")
				return
			}
			if known.Guest {
				r = r.WithContext(ContextWithCaller(r.Context(), known))
			}
			next.ServeHTTP(w, r)
		})
		if inner == nil {
			return marked
		}
		return inner(marked)
	}
}
