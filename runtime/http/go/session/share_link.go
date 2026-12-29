package session

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"github.com/parable-work/superschematic/runtime/http/go/response"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/share"
	"github.com/parable-work/superschematic/runtime/schema/go/sharing"
)

// ShareLinks resolves the token of a share link, in the context's tenant
// (#1360): the generated ORM's Sharing. It answers sharing.ErrLinkEnded for a
// token that opens nothing, whatever the reason.
type ShareLinks interface {
	ResolveLink(ctx context.Context, token string) (sharing.Link, error)
}

// The codes a share link is refused with. link_ended says nothing of why:
// a link nobody made, one that was revoked and one of another tenant read
// alike. sign_in_required is the answer to an edit link with no credential
// beside it: whoever signs in accepts it.
const (
	CodeLinkEnded      = "link_ended"
	CodeSignInRequired = "sign_in_required"
)

type (
	// linkAloneKey holds the link of a request with no other caller, until
	// the route admits it.
	linkAloneKey struct{}
	// nobodyKey marks a request that may go on with no credential.
	nobodyKey struct{}
	// shareLinkKey holds the open link of a request, whoever its caller is.
	shareLinkKey struct{}
)

// ShareLink is the share link ctx's request carries, which
// ShareLinkAuthenticator resolved, and false for a request with none. It says
// nothing of who is calling: that is GetCaller, a link alone among them.
func ShareLink(ctx context.Context) (sharing.Link, bool) {
	link, ok := ctx.Value(shareLinkKey{}).(sharing.Link)
	return link, ok
}

// NobodyAdmitted reports whether an auth step lets a request with no
// credential through with no caller, where it would answer 401: the request
// holds a share link, which ShareLinkAuthenticator takes it for once the step
// has found nobody. A request with a bad credential is refused as ever. The
// identity runtime's Middleware asks it; an auth step of a project's own that
// refuses nobody asks it too, or a link alone is refused there.
func NobodyAdmitted(ctx context.Context) bool {
	admitted, _ := ctx.Value(nobodyKey{}).(bool)
	return admitted
}

// ShareLinkAuthenticator is the auth step of share links (#1360): a request
// with the header Share-Link is refused 403 link_ended when links does not
// resolve its token, on every call, and otherwise goes to inner, the step
// that establishes its caller. A caller inner finds keeps what it is and
// gains the link's id among those a row's lists may name (Caller.Links);
// inner's refusal of a bad credential stands. With no caller the request is
// the link's own, which a route takes with AdmitShareLink and refuses with
// RefuseShareLink; until then it is nobody's. An edit link opens nothing
// before somebody accepts it, so beside a caller it adds nothing, and alone it
// is answered 401 sign_in_required. A request without the header is inner's
// alone, and one of a nil inner passes as it came.
//
// The token is in no log line, answer or context.
func ShareLinkAuthenticator(links ShareLinks, inner func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	if inner == nil {
		inner = func(next http.Handler) http.Handler { return next }
	}
	return func(next http.Handler) http.Handler {
		plain := inner(next)
		linked := inner(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := context.WithValue(r.Context(), nobodyKey{}, false)
			link, _ := ctx.Value(linkAloneKey{}).(*sharing.Link)
			ctx = context.WithValue(ctx, linkAloneKey{}, (*sharing.Link)(nil))
			if caller := GetCaller(ctx); !caller.Anonymous() {
				if link.Level != "edit" && caller.Kind != access.KindLink {
					if !slices.Contains(caller.Links, link.ID) {
						caller.Links = append(slices.Clip(caller.Links), link.ID)
						ctx = ContextWithCaller(ctx, caller)
					}
				}
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}
			if link.Level == "edit" {
				response.RequestError(w, r, http.StatusUnauthorized, "Sign in to use this link", CodeSignInRequired)
				return
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(ctx, linkAloneKey{}, link)))
		}))
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tokens := r.Header.Values(share.Header)
			if len(tokens) == 0 {
				plain.ServeHTTP(w, r)
				return
			}
			var link sharing.Link
			err := sharing.ErrLinkEnded
			if len(tokens) == 1 {
				link, err = links.ResolveLink(r.Context(), tokens[0])
			}
			if errors.Is(err, sharing.ErrLinkEnded) {
				response.RequestError(w, r, http.StatusForbidden, "This link has ended", CodeLinkEnded)
				return
			}
			if err != nil {
				response.Error(w, http.StatusInternalServerError, "Internal server error")
				return
			}
			ctx := context.WithValue(context.WithValue(r.Context(), shareLinkKey{}, link), nobodyKey{}, true)
			if GetCaller(ctx).Kind == access.KindLink {
				// An earlier check of this request, or the MCP endpoint
				// whose tool's call it is, took it as a link's.
				ctx = ContextWithCaller(ctx, Caller{})
			}
			linked.ServeHTTP(w, r.WithContext(context.WithValue(ctx, linkAloneKey{}, &link)))
		})
	}
}

// OnShareLink is auth for a request with a Share-Link header, and nothing for
// any other: the auth step of a route that needs no caller, where a link may
// still have ended and still opens its row (#1360).
func OnShareLink(auth func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		held := auth(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if len(r.Header.Values(share.Header)) == 0 {
				next.ServeHTTP(w, r)
				return
			}
			held.ServeHTTP(w, r)
		})
	}
}

// linkAlone is the share link a request with no caller came with.
func linkAlone(ctx context.Context) *sharing.Link {
	link, _ := ctx.Value(linkAloneKey{}).(*sharing.Link)
	return link
}

// AdmitShareLink takes a request that holds a share link and no caller as the
// link's (#1360): a caller of kind link whose id is the link's, with no
// permission, team or role. Only a route the build opens to links has it.
func AdmitShareLink(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if link := linkAlone(ctx); link != nil && GetCaller(ctx).Anonymous() {
			ctx = ContextWithRoles(ctx, nil)
			r = r.WithContext(ContextWithCaller(ctx, Caller{Subject: link.ID, Kind: access.KindLink, Links: []string{link.ID}}))
		}
		next.ServeHTTP(w, r)
	})
}

// RefuseShareLink answers a request that holds a share link and no caller 401,
// as one with no credential, before the route's handler runs (#1360): the
// route is not one a link alone reaches.
func RefuseShareLink(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if linkAlone(r.Context()) != nil || GetCaller(r.Context()).Kind == access.KindLink {
			response.Error(w, http.StatusUnauthorized, "Authentication required")
			return
		}
		next.ServeHTTP(w, r)
	})
}
