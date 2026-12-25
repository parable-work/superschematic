package identity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/runtime/http/go/apperror"
	"github.com/parable-work/superschematic/runtime/http/go/response"
	"github.com/parable-work/superschematic/runtime/http/go/routing"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
)

// maxBodyBytes bounds an identity route's JSON body.
const maxBodyBytes = 64 << 10

type principalKey struct{}

// WithPrincipal returns a context carrying p, and p's id, name, session id,
// credential and roles through the session package's helpers, so RequireAuth,
// RequirePermissions, AccessLogged and every handler that reads them see the
// caller. An API key's or OAuth token's principal has no session id, carries
// its credential on session.Caller, and holds the narrowed roles.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	ctx = context.WithValue(ctx, principalKey{}, p)
	caller := session.Caller{Subject: p.ID, Kind: access.KindUser, Guest: p.Guest}
	switch {
	case p.OAuthGrantID != "":
		caller.Credential = &access.Credential{Kind: access.CredentialOAuth, ID: p.OAuthGrantID}
	case p.APIKeyID != "":
		caller.Credential = &access.Credential{Kind: access.CredentialAPIKey, ID: p.APIKeyID}
	}
	ctx = session.ContextWithCaller(ctx, caller)
	ctx = session.ContextWithPrincipalName(ctx, p.Name)
	ctx = session.ContextWithSessionID(ctx, p.SessionID)
	if p.SignedInAt != nil {
		// When the session signed in, which an Approvals requirement's
		// recent-sign-in proof reads (D200).
		ctx = session.ContextWithAssurance(ctx, session.Assurance{SignedInAt: p.SignedInAt})
	}
	return session.ContextWithRoles(ctx, p.Roles)
}

// PrincipalFromContext returns the principal Middleware put on the
// request, and false when it put none.
func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}

// Middleware authenticates every request (Authenticate) and puts the
// principal on its context (WithPrincipal). A request it cannot
// authenticate is answered with the problem: 401 unauthorized, 403
// cross_origin, or 403 forbidden when active tenant membership is missing or
// revoked; a refused session cookie is cleared only with 401 so a user's
// global session stays valid for other tenants. A request with no credential
// that holds a share link goes on with no caller (session.NobodyAdmitted,
// #1360). It is a generated server's AuthMiddleware for the routes that need a
// caller.
func (s *Service) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if session.NobodyAdmitted(r.Context()) && !session.HasPrincipalID(r.Context()) {
			if _, outcome := ExtractCredential(r.Header, s.cfg.CookieName()); outcome == NoCredential {
				next.ServeHTTP(w, r)
				return
			}
		}
		p, ok := s.principal(w, r)
		if !ok {
			return
		}
		ctx := WithPrincipal(r.Context(), p)
		if s.customMatcher {
			ctx = session.ContextWithMatcher(ctx, s.matcher)
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// RequirePermissions is the permission check a generated server runs on a
// user model route that needs permissions (an administration route), in
// the route's place for one (after its rate and body limits and its
// service step, before its timeout). It admits the caller when the
// service's matcher gives their roles one of permissions, as the route's
// handler and capabilities do, and answers a refusal with the problem the
// routes' contract names (ir.IdentityOperationErrors): 401 unauthorized
// without a usable session, 403 forbidden otherwise.
func (s *Service) RequirePermissions(permissions ...string) func(http.Handler) http.Handler {
	required := append([]string(nil), permissions...)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p, ok := s.principal(w, r)
			if !ok {
				return
			}
			if !s.matcher(p.Roles, required) {
				WriteError(w, r, forbidden("Insufficient permissions", nil))
				return
			}
			ctx := WithPrincipal(r.Context(), p)
			if s.customMatcher {
				ctx = session.ContextWithMatcher(ctx, s.matcher)
			}
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// CORS is the credentialed CORS middleware for the config's trusted
// origins (package function CORS).
func (s *Service) CORS() func(http.Handler) http.Handler {
	return CORS(s.cfg.TrustedOrigins)
}

// principal is the request's principal: the one Middleware put on it, or
// one authenticated now. A request already authenticated as a non-identity
// caller (such as a provider extension or access grant) is refused 401
// without falling back to the identity service. It answers the refusal
// itself and reports false.
func (s *Service) principal(w http.ResponseWriter, r *http.Request) (Principal, bool) {
	// One whose id the context no longer names was put there for an earlier
	// check of a stream or an export, whose caller is established anew.
	if p, ok := PrincipalFromContext(r.Context()); ok && p.ID == session.GetPrincipalID(r.Context()) {
		return p, true
	}
	if !session.GetCaller(r.Context()).Anonymous() {
		WriteError(w, r, unauthenticated(nil))
		return Principal{}, false
	}
	p, transport, err := s.authenticate(r)
	if err != nil {
		var appErr *apperror.AppError
		if transport == TransportCookie && errors.As(err, &appErr) && appErr.ErrorCode == CodeUnauthorized {
			http.SetCookie(w, s.cfg.ClearCookie())
		}
		WriteError(w, r, err)
		return Principal{}, false
	}
	return p, true
}

// The API key operations' names (D114), each the operation's name in its
// set as the ir IdentityOp constants are the others'.
const (
	// OpCreateAPIKey is POST <path>/keys, CreateApiKeyInput to
	// CreatedApiKey: a caller signed in with a session.
	OpCreateAPIKey = "createApiKey"
	// OpListAPIKeys is GET <path>/keys, to ApiKey[]: a caller signed in
	// with a session.
	OpListAPIKeys = "listApiKeys"
	// OpRotateAPIKey is POST <path>/keys/{id}/rotate, to CreatedApiKey: a
	// caller signed in with a session.
	OpRotateAPIKey = ir.IdentityOpRotateAPIKey
	// OpRevokeAPIKey is DELETE <path>/keys/{id}, to true: a caller signed
	// in with a session.
	OpRevokeAPIKey = "revokeApiKey"
	// OpListUserAPIKeys is GET <path>/users/{id}/keys, to ApiKey[]
	// (users.read).
	OpListUserAPIKeys = "listUserApiKeys"
	// OpRevokeUserAPIKey is DELETE <path>/users/{id}/keys/{keyId}, to true
	// (users.write).
	OpRevokeUserAPIKey = "revokeUserApiKey"
	// OpListRoleProposals is GET <path>/role-proposals, to RoleProposal[]
	// (review.permission, #625).
	OpListRoleProposals = ir.IdentityOpListRoleProposals
	// OpApproveRoleProposal is POST <path>/role-proposals/{id}/approve, to
	// RoleProposal (review.permission, #625).
	OpApproveRoleProposal = ir.IdentityOpApproveRoleProposal
	// OpDenyRoleProposal is POST <path>/role-proposals/{id}/deny, to
	// RoleProposal (review.permission, #625).
	OpDenyRoleProposal = ir.IdentityOpDenyRoleProposal
	// OpListSessions is GET <path>/sessions, to IdentitySession[] (#656).
	OpListSessions = ir.IdentityOpListSessions
	// OpRevokeSession is DELETE <path>/sessions/{id}, to true (#656).
	OpRevokeSession = ir.IdentityOpRevokeSession
)

// Operation is one of the user model's routes: its name (an ir IdentityOp
// constant, or an Op constant of this package), the set it belongs to, its
// method and its path under the set's path, with {id}, {roleId} and
// {keyId} for its path parameters.
type Operation struct {
	Name string
	// Administration: the route is @userAdministration's, under its path
	// (ir.DefaultUserAdministrationPath by default); otherwise
	// @userSessions', under ir.DefaultUserSessionsPath.
	Administration bool
	// APIKeys: the route is one of the API key operations (D114), which its
	// set has only when they are turned on for it (WithAPIKeys,
	// WithAPIKeyAdministration).
	APIKeys bool
	// RoleReview: the route is one of the reviewed role-proposal operations
	// (#625), which the administration set has only when WithRoleReview is on.
	RoleReview bool
	// EmailConfirmation: the route is one of the email confirmation
	// operations (#815), which the session set has only when
	// WithEmailConfirmation turns them on and the set has the login.
	EmailConfirmation bool
	// Password: the route takes a password and nothing without one, so a
	// service without passwords (WithoutPasswords) does not serve it.
	Password bool
	Method   string
	Path     string
}

// Operations are every route of the user model, in ir/identity_routes.go's
// order, each set's API key operations after its others.
var Operations = []Operation{
	{Name: ir.IdentityOpLogin, Password: true, Method: http.MethodPost, Path: "login"},
	{Name: ir.IdentityOpLogout, Method: http.MethodPost, Path: "logout"},
	{Name: ir.IdentityOpMe, Method: http.MethodGet, Path: "me"},
	{Name: ir.IdentityOpCapabilities, Method: http.MethodGet, Path: "capabilities"},
	{Name: ir.IdentityOpChangePassword, Password: true, Method: http.MethodPost, Path: "password"},
	{Name: ir.IdentityOpListSessions, Method: http.MethodGet, Path: "sessions"},
	{Name: ir.IdentityOpRevokeSession, Method: http.MethodDelete, Path: "sessions/{id}"},
	{Name: ir.IdentityOpRegister, Password: true, Method: http.MethodPost, Path: "register"},
	{Name: OpCreateAPIKey, APIKeys: true, Method: http.MethodPost, Path: "keys"},
	{Name: OpListAPIKeys, APIKeys: true, Method: http.MethodGet, Path: "keys"},
	{Name: OpRotateAPIKey, APIKeys: true, Method: http.MethodPost, Path: "keys/{id}/rotate"},
	{Name: OpRevokeAPIKey, APIKeys: true, Method: http.MethodDelete, Path: "keys/{id}"},
	{Name: ir.IdentityOpSendEmailConfirmation, EmailConfirmation: true, Method: http.MethodPost, Path: "email/code"},
	{Name: ir.IdentityOpConfirmEmail, EmailConfirmation: true, Method: http.MethodPost, Path: "email/confirm"},
	{Name: ir.IdentityOpCreateUser, Administration: true, Method: http.MethodPost, Path: "users"},
	{Name: ir.IdentityOpListUsers, Administration: true, Method: http.MethodGet, Path: "users"},
	{Name: ir.IdentityOpGetUser, Administration: true, Method: http.MethodGet, Path: "users/{id}"},
	{Name: ir.IdentityOpDisableUser, Administration: true, Method: http.MethodPost, Path: "users/{id}/disable"},
	{Name: ir.IdentityOpEnableUser, Administration: true, Method: http.MethodPost, Path: "users/{id}/enable"},
	{Name: ir.IdentityOpApproveUser, Administration: true, Method: http.MethodPost, Path: "users/{id}/approve"},
	{Name: ir.IdentityOpSetUserPassword, Administration: true, Password: true, Method: http.MethodPut, Path: "users/{id}/password"},
	{Name: ir.IdentityOpListRoles, Administration: true, Method: http.MethodGet, Path: "roles"},
	{Name: ir.IdentityOpCreateRole, Administration: true, Method: http.MethodPost, Path: "roles"},
	{Name: ir.IdentityOpUpdateRole, Administration: true, Method: http.MethodPut, Path: "roles/{id}"},
	{Name: ir.IdentityOpDeleteRole, Administration: true, Method: http.MethodDelete, Path: "roles/{id}"},
	{Name: ir.IdentityOpGrantRole, Administration: true, Method: http.MethodPut, Path: "users/{id}/roles/{roleId}"},
	{Name: ir.IdentityOpRevokeRole, Administration: true, Method: http.MethodDelete, Path: "users/{id}/roles/{roleId}"},
	{Name: OpListUserAPIKeys, Administration: true, APIKeys: true, Method: http.MethodGet, Path: "users/{id}/keys"},
	{Name: OpRevokeUserAPIKey, Administration: true, APIKeys: true, Method: http.MethodDelete, Path: "users/{id}/keys/{keyId}"},
	{Name: OpListRoleProposals, Administration: true, RoleReview: true, Method: http.MethodGet, Path: "role-proposals"},
	{Name: OpApproveRoleProposal, Administration: true, RoleReview: true, Method: http.MethodPost, Path: "role-proposals/{id}/approve"},
	{Name: OpDenyRoleProposal, Administration: true, RoleReview: true, Method: http.MethodPost, Path: "role-proposals/{id}/deny"},
}

// Handler returns the handler of the operation named op (an Operation's
// name), and false for a name that is none. A handler of a route that
// needs a caller reads the principal Middleware put on the request, or
// authenticates the request itself when there is none. Success is the
// generated servers' envelope ({"data": ..., "meta": {"requestId": ...}})
// with 200; logout, changePassword, setUserPassword, deleteRole,
// revokeApiKey and revokeUserApiKey, which the contract types as the
// boolean true, answer {"data": true, ...}. A refusal is the problem
// WriteError writes. An API key operation has its handler whether the
// operations are turned on or not; Routes is what leaves it out. A service
// without passwords (WithoutPasswords) has no handler of an operation that
// takes one.
func (s *Service) Handler(op string) (http.Handler, bool) {
	if s.noPasswords && slices.ContainsFunc(Operations, func(o Operation) bool { return o.Name == op && o.Password }) {
		return nil, false
	}
	var h http.HandlerFunc
	switch op {
	case ir.IdentityOpLogin:
		h = s.serveLogin
	case ir.IdentityOpRegister:
		h = s.serveRegister
	case ir.IdentityOpLogout:
		h = s.authed(func(w http.ResponseWriter, r *http.Request, p Principal) {
			if err := s.Logout(r.Context(), p); err != nil {
				WriteError(w, r, err)
				return
			}
			if p.Transport == TransportCookie {
				http.SetCookie(w, s.cfg.ClearCookie())
			}
			respond(w, r, true, nil)
		})
	case ir.IdentityOpMe:
		h = s.authed(func(w http.ResponseWriter, r *http.Request, p Principal) { respond(w, r, s.Me(p), nil) })
	case ir.IdentityOpCapabilities:
		h = s.authed(func(w http.ResponseWriter, r *http.Request, p Principal) { respond(w, r, s.Capabilities(p), nil) })
	case ir.IdentityOpChangePassword:
		h = s.authed(func(w http.ResponseWriter, r *http.Request, p Principal) {
			var in ChangePasswordInput
			if decode(w, r, &in) {
				respondTrue(w, r, s.ChangePassword(r.Context(), p, in))
			}
		})
	case ir.IdentityOpListSessions:
		h = s.authed(func(w http.ResponseWriter, r *http.Request, p Principal) {
			out, err := s.ListSessions(r.Context(), p)
			respondList(w, r, out, err)
		})
	case ir.IdentityOpRevokeSession:
		h = s.withID(func(w http.ResponseWriter, r *http.Request, p Principal, id string) {
			if err := s.RevokeSession(r.Context(), p, id); err != nil {
				WriteError(w, r, err)
				return
			}
			if p.Transport == TransportCookie && sameSessionID(id, p.SessionID) {
				http.SetCookie(w, s.cfg.ClearCookie())
			}
			respond(w, r, true, nil)
		})
	case ir.IdentityOpSendEmailConfirmation:
		h = s.authed(func(w http.ResponseWriter, r *http.Request, p Principal) {
			respondTrue(w, r, s.SendEmailConfirmation(r.Context(), p))
		})
	case ir.IdentityOpConfirmEmail:
		h = s.authed(func(w http.ResponseWriter, r *http.Request, p Principal) {
			var in ConfirmEmailInput
			if decode(w, r, &in) {
				respondTrue(w, r, s.ConfirmEmail(r.Context(), p, in))
			}
		})
	case ir.IdentityOpCreateUser:
		h = s.authed(func(w http.ResponseWriter, r *http.Request, p Principal) {
			var in CreateUserInput
			if s.noPasswords {
				// The API's CreateUserInput has no password member.
				var named struct {
					Login string `json:"login"`
					Name  string `json:"name,omitempty"`
				}
				if !decode(w, r, &named) {
					return
				}
				in.Login, in.Name = named.Login, named.Name
			} else if !decode(w, r, &in) {
				return
			}
			out, err := s.CreateUser(r.Context(), p, in)
			respond(w, r, out, err)
		})
	case ir.IdentityOpListUsers:
		h = s.authed(func(w http.ResponseWriter, r *http.Request, p Principal) {
			pending, ok := pendingParam(w, r)
			if !ok {
				return
			}
			out, err := s.ListUsers(r.Context(), p, pending)
			respondList(w, r, out, err)
		})
	case ir.IdentityOpGetUser:
		h = s.withID(func(w http.ResponseWriter, r *http.Request, p Principal, id string) {
			out, err := s.GetUser(r.Context(), p, id)
			respond(w, r, out, err)
		})
	case ir.IdentityOpDisableUser:
		h = s.withID(func(w http.ResponseWriter, r *http.Request, p Principal, id string) {
			out, err := s.DisableUser(r.Context(), p, id)
			respond(w, r, out, err)
		})
	case ir.IdentityOpEnableUser:
		h = s.withID(func(w http.ResponseWriter, r *http.Request, p Principal, id string) {
			out, err := s.EnableUser(r.Context(), p, id)
			respond(w, r, out, err)
		})
	case ir.IdentityOpApproveUser:
		h = s.withID(func(w http.ResponseWriter, r *http.Request, p Principal, id string) {
			out, err := s.ApproveUser(r.Context(), p, id)
			respond(w, r, out, err)
		})
	case ir.IdentityOpSetUserPassword:
		h = s.withID(func(w http.ResponseWriter, r *http.Request, p Principal, id string) {
			var in SetPasswordInput
			if decode(w, r, &in) {
				respondTrue(w, r, s.SetUserPassword(r.Context(), p, id, in))
			}
		})
	case ir.IdentityOpListRoles:
		h = s.authed(func(w http.ResponseWriter, r *http.Request, p Principal) {
			out, err := s.ListRoles(r.Context(), p)
			respondList(w, r, out, err)
		})
	case ir.IdentityOpCreateRole:
		h = s.authed(func(w http.ResponseWriter, r *http.Request, p Principal) {
			var in RoleInput
			if decode(w, r, &in) {
				out, err := s.CreateRole(r.Context(), p, in)
				respond(w, r, out, err)
			}
		})
	case ir.IdentityOpUpdateRole:
		h = s.withID(func(w http.ResponseWriter, r *http.Request, p Principal, id string) {
			var in RoleInput
			if decode(w, r, &in) {
				if s.roleReview != nil {
					out, err := s.ProposeRoleUpdate(r.Context(), p, id, in)
					respond(w, r, out, err)
					return
				}
				out, err := s.UpdateRole(r.Context(), p, id, in)
				respond(w, r, out, err)
			}
		})
	case ir.IdentityOpDeleteRole:
		h = s.withID(func(w http.ResponseWriter, r *http.Request, p Principal, id string) {
			respondTrue(w, r, s.DeleteRole(r.Context(), p, id))
		})
	case ir.IdentityOpGrantRole:
		h = s.withID(func(w http.ResponseWriter, r *http.Request, p Principal, id string) {
			roleID, ok := pathParam(w, r, "roleId")
			if !ok {
				return
			}
			if s.roleReview != nil {
				out, err := s.ProposeRoleGrant(r.Context(), p, id, roleID)
				respond(w, r, out, err)
				return
			}
			out, err := s.GrantRole(r.Context(), p, id, roleID)
			respond(w, r, out, err)
		})
	case ir.IdentityOpRevokeRole:
		h = s.withID(func(w http.ResponseWriter, r *http.Request, p Principal, id string) {
			roleID, ok := pathParam(w, r, "roleId")
			if !ok {
				return
			}
			out, err := s.RevokeRole(r.Context(), p, id, roleID)
			respond(w, r, out, err)
		})
	case OpListRoleProposals:
		h = s.authed(func(w http.ResponseWriter, r *http.Request, p Principal) {
			status, ok := statusParam(w, r)
			if !ok {
				return
			}
			out, err := s.ListRoleProposals(r.Context(), p, status)
			respondList(w, r, out, err)
		})
	case OpApproveRoleProposal:
		h = s.withID(func(w http.ResponseWriter, r *http.Request, p Principal, id string) {
			out, err := s.ApproveRoleProposal(r.Context(), p, id)
			respond(w, r, out, err)
		})
	case OpDenyRoleProposal:
		h = s.withID(func(w http.ResponseWriter, r *http.Request, p Principal, id string) {
			out, err := s.DenyRoleProposal(r.Context(), p, id)
			respond(w, r, out, err)
		})
	case OpCreateAPIKey:
		h = s.authed(func(w http.ResponseWriter, r *http.Request, p Principal) {
			var in CreateAPIKeyInput
			if decode(w, r, &in) {
				out, err := s.CreateAPIKey(r.Context(), p, in)
				respond(w, r, out, err)
			}
		})
	case OpListAPIKeys:
		h = s.authed(func(w http.ResponseWriter, r *http.Request, p Principal) {
			out, err := s.ListAPIKeys(r.Context(), p)
			respondList(w, r, out, err)
		})
	case OpRotateAPIKey:
		h = s.withID(func(w http.ResponseWriter, r *http.Request, p Principal, id string) {
			out, err := s.RotateAPIKey(r.Context(), p, id)
			respond(w, r, out, err)
		})
	case OpRevokeAPIKey:
		h = s.withID(func(w http.ResponseWriter, r *http.Request, p Principal, id string) {
			respondTrue(w, r, s.RevokeAPIKey(r.Context(), p, id))
		})
	case OpListUserAPIKeys:
		h = s.withID(func(w http.ResponseWriter, r *http.Request, p Principal, id string) {
			out, err := s.ListUserAPIKeys(r.Context(), p, id)
			respondList(w, r, out, err)
		})
	case OpRevokeUserAPIKey:
		h = s.withID(func(w http.ResponseWriter, r *http.Request, p Principal, id string) {
			keyID, ok := pathParam(w, r, "keyId")
			if !ok {
				return
			}
			respondTrue(w, r, s.RevokeUserAPIKey(r.Context(), p, id, keyID))
		})
	default:
		return nil, false
	}
	return h, true
}

// Routes are the routes of the sets an API declares, for routing.Register:
// the session routes when sessions is not nil, under its path (without
// login, logout and changePassword when NoLogin, and with register only
// when Register), and the administration routes when admin is not nil,
// under its path. A set has its API key routes only when the service
// turns them on for it (WithAPIKeys, WithAPIKeyAdministration), and none
// that takes a password when the service (WithoutPasswords) or sessions
// (NoPasswords) says so. Paths start with "/"; the caller adds its server's
// own prefix.
func (s *Service) Routes(sessions *ir.UserSessionsConfig, admin *ir.UserAdministrationConfig) []routing.Route {
	var routes []routing.Route
	for _, op := range Operations {
		var base string
		switch {
		case op.Password && (s.noPasswords || (sessions != nil && sessions.NoPasswords)):
			continue
		case op.Administration && admin == nil:
			continue
		case op.Administration && op.APIKeys && !s.apiKeyAdministration:
			continue
		case op.Administration && op.RoleReview && s.roleReview == nil:
			continue
		case op.Administration:
			base = admin.UserAdministrationPath()
		case sessions == nil:
			continue
		case sessions.NoLogin && (op.Name == ir.IdentityOpLogin || op.Name == ir.IdentityOpLogout || op.Name == ir.IdentityOpChangePassword || op.Name == ir.IdentityOpListSessions || op.Name == ir.IdentityOpRevokeSession || op.Name == ir.IdentityOpRegister):
			continue
		case !sessions.Register && op.Name == ir.IdentityOpRegister:
			continue
		case op.APIKeys && !s.apiKeys:
			continue
		case op.EmailConfirmation && (sessions.NoLogin || !s.EmailConfirmation()):
			continue
		default:
			base = sessions.UserSessionsPath()
		}
		h, _ := s.Handler(op.Name)
		routes = append(routes, routing.Route{Method: op.Method, Path: "/" + strings.Trim(base, "/") + "/" + op.Path, Handler: h})
	}
	return routes
}

func (s *Service) serveLogin(w http.ResponseWriter, r *http.Request) {
	var in LoginInput
	if !decode(w, r, &in) || !s.checkCookieLogin(w, r, in.Session) {
		return
	}
	issued, err := s.Login(r.Context(), in)
	s.respondIssued(w, r, issued, err)
}

func (s *Service) serveRegister(w http.ResponseWriter, r *http.Request) {
	var in RegisterInput
	if !decode(w, r, &in) || !s.checkCookieLogin(w, r, in.Session) {
		return
	}
	registered, err := s.Register(r.Context(), in)
	switch {
	case err != nil:
		WriteError(w, r, err)
	case !s.registration.Approval:
		s.respondIssued(w, r, *registered.Issued, nil)
	default:
		// Under approval register answers RegisterResult (D81): 202 with
		// no session for a pending user, 200 with one otherwise.
		status := http.StatusOK
		if registered.Pending {
			status = http.StatusAccepted
		} else if registered.Issued.Transport == TransportCookie {
			http.SetCookie(w, s.cfg.SessionCookie(registered.Issued.Token, s.cfg.SessionTTL()))
		}
		response.JSONEnvelope(w, status, registered.RegisterResult(), meta(r))
	}
}

// checkCookieLogin runs the cross-origin check on a login that asks for a
// cookie session, since its cookie would sign the browser in.
func (s *Service) checkCookieLogin(w http.ResponseWriter, r *http.Request, t Transport) bool {
	if t != TransportCookie {
		return true
	}
	if err := s.cop.Check(r); err != nil {
		WriteError(w, r, crossOrigin(err))
		return false
	}
	return true
}

func (s *Service) respondIssued(w http.ResponseWriter, r *http.Request, issued IssuedSession, err error) {
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if issued.Transport == TransportCookie {
		http.SetCookie(w, s.cfg.SessionCookie(issued.Token, s.cfg.SessionTTL()))
	}
	respond(w, r, issued.Result, nil)
}

// authed is a handler of a route that needs a caller.
func (s *Service) authed(h func(http.ResponseWriter, *http.Request, Principal)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if p, ok := s.principal(w, r); ok {
			h(w, r, p)
		}
	}
}

// withID is authed with the route's {id}.
func (s *Service) withID(h func(http.ResponseWriter, *http.Request, Principal, string)) http.HandlerFunc {
	return s.authed(func(w http.ResponseWriter, r *http.Request, p Principal) {
		if id, ok := pathParam(w, r, "id"); ok {
			h(w, r, p, id)
		}
	})
}

// pathParam reads a path parameter: chi's, decoded once as
// routing.PathParam does, or the standard mux's.
func pathParam(w http.ResponseWriter, r *http.Request, name string) (string, bool) {
	var value string
	if chi.RouteContext(r.Context()) != nil {
		v, err := routing.PathParam(r, name)
		if err != nil {
			WriteError(w, r, apperror.BadRequestError(name+" must be percent-encoded UTF-8", err).WithCode(response.ValidationCode))
			return "", false
		}
		value = v
	} else {
		value = r.PathValue(name)
	}
	if value == "" {
		WriteError(w, r, apperror.BadRequestError(name+" is required", nil).WithCode(response.ValidationCode))
		return "", false
	}
	return value, true
}

// pendingParam reads listUsers' ?pending: nil when absent, else true or
// false, and 400 bad_request for any other value (D81).
func pendingParam(w http.ResponseWriter, r *http.Request) (*bool, bool) {
	values, ok := r.URL.Query()[ir.IdentityPendingArgument]
	if !ok {
		return nil, true
	}
	var pending bool
	switch {
	case len(values) == 1 && values[0] == "true":
		pending = true
	case len(values) == 1 && values[0] == "false":
	default:
		WriteError(w, r, apperror.BadRequestError("pending must be true or false", nil).WithCode(response.ValidationCode))
		return nil, false
	}
	return &pending, true
}

// statusParam reads listRoleProposals' optional ?status query parameter (#625).
func statusParam(w http.ResponseWriter, r *http.Request) (string, bool) {
	values, ok := r.URL.Query()[ir.IdentityStatusArgument]
	if !ok {
		return "", true
	}
	if len(values) != 1 {
		WriteError(w, r, apperror.BadRequestError("status must be pending, approved or denied", nil).WithCode(response.ValidationCode))
		return "", false
	}
	return values[0], true
}

// decode reads a JSON body into v, refusing unknown members (a member
// named in another case among them), a second value and a body over
// maxBodyBytes with 400 bad_request.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err == nil {
		err = checkMemberNames(body, reflect.TypeOf(v))
	}
	if err == nil {
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.DisallowUnknownFields()
		if err = dec.Decode(v); err == nil && dec.More() {
			err = errors.New("a second JSON value follows the body")
		}
	}
	if err != nil {
		WriteError(w, r, apperror.BadRequestError("The body is not the operation's JSON input: "+err.Error(), err).WithCode(response.ValidationCode))
		return false
	}
	return true
}

func meta(r *http.Request) *response.Meta {
	return &response.Meta{RequestID: chimiddleware.GetReqID(r.Context())}
}

func respond(w http.ResponseWriter, r *http.Request, data any, err error) {
	if err != nil {
		WriteError(w, r, err)
		return
	}
	response.JSONEnvelope(w, http.StatusOK, data, meta(r))
}

func respondList(w http.ResponseWriter, r *http.Request, data any, err error) {
	if err != nil {
		WriteError(w, r, err)
		return
	}
	response.CollectionEnvelope(w, http.StatusOK, data, meta(r))
}

// respondTrue answers an operation the contract types as the boolean
// true: {"data": true, ...} with 200, as every generated server answers
// one, or the problem err is.
func respondTrue(w http.ResponseWriter, r *http.Request, err error) {
	respond(w, r, true, err)
}
