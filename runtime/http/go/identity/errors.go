package identity

import (
	"errors"
	"net/http"

	"github.com/parable-work/superschematic/runtime/http/go/apperror"
	"github.com/parable-work/superschematic/runtime/http/go/requestctx"
	"github.com/parable-work/superschematic/runtime/http/go/response"
	"github.com/parable-work/superschematic/runtime/schema/go/validate"
	"go.uber.org/zap"
)

// The problem codes the identity runtime answers with, the code member of
// the RFC 9457 body. A refused input is response.ValidationCode
// (bad_request), with its field errors.
const (
	// CodeInvalidCredentials: a login, or changePassword's current
	// password, that does not verify, for whatever reason. 401.
	CodeInvalidCredentials = "invalid_credentials"
	// CodeUnauthorized: a route that needs a caller, without a usable
	// session or API key: none, an unusable Authorization header, a session
	// that is unknown, expired, revoked or idle, an API key that is
	// unknown, expired or revoked, or a user who is disabled. 401.
	CodeUnauthorized = "unauthorized"
	// CodeForbidden: the caller lacks the route's permission, grants what
	// they do not hold, or is an API key on a route that acts on its own
	// account. 403.
	CodeForbidden = "forbidden"
	// CodeCrossOrigin: a cookie request, or a cookie login, the
	// cross-origin check refuses. 403.
	CodeCrossOrigin = "cross_origin"
	// CodeNotFound: no user or role has the id, the user has no live API
	// key with it, or the database holds no API key table. 404.
	CodeNotFound = "not_found"
	// CodeConflict: the login or the role name is taken. 409.
	CodeConflict = "conflict"
	// CodeInvalidPermission: a role's permission, or one an API key names,
	// is not dotted segments of letters, digits, '_' and '-', or an API key
	// names one twice. 422, with the permissions in details.
	CodeInvalidPermission = "invalid_permission"
	// CodePendingApproval: a login whose password verifies for a user who
	// waits for an administrator's approval (D81). 403.
	CodePendingApproval = "pending_approval"
	// CodeNotPending: approveUser for a user who is not waiting for
	// approval (D81). 409.
	CodeNotPending = "not_pending"
)

func problem(category, code, message string, cause error) *apperror.AppError {
	return &apperror.AppError{Code: category, ErrorCode: code, Message: message, Err: cause}
}

func invalidCredentials(cause error) *apperror.AppError {
	return problem(apperror.ErrCodeUnauthorized, CodeInvalidCredentials, "Invalid login or password", cause)
}

func pendingApproval() *apperror.AppError {
	return problem(apperror.ErrCodeForbidden, CodePendingApproval, "The user waits for an administrator's approval", nil)
}

func notPending() *apperror.AppError {
	return problem(apperror.ErrCodeConflict, CodeNotPending, "The user is not waiting for approval", nil)
}

func unauthenticated(cause error) *apperror.AppError {
	return problem(apperror.ErrCodeUnauthorized, CodeUnauthorized, "Authentication required", cause)
}

// notCoveredMessage is the 403 of a write to a user who holds a permission
// the caller does not (Service.covers).
const notCoveredMessage = "No one administers a user holding a permission they do not hold"

const (
	// noPasswordsMessage is the 403 of an operation that takes a password on
	// a service without them (WithoutPasswords), the same text in every
	// runtime.
	noPasswordsMessage = "This API takes no passwords"
	// disabledMessage is the 403 of IssueSession for a disabled user, the
	// same text in every runtime.
	disabledMessage = "The user is disabled"
)

// The refusals of the API key operations (D114), the same text in every
// runtime.
const (
	// sessionOnlyMessage is the 403 of a caller an API key authenticated on
	// a route that acts on its own account: the key routes of the session
	// set, logout and changePassword.
	sessionOnlyMessage = "An API key does not act on its own account: sign in with a session"
	// oauthTokenNotHeldMessage is the 403 of a caller an OAuth access token
	// authenticated on a route that acts on its own account (#695).
	oauthTokenNotHeldMessage = "An API key or an OAuth token does not act on its own account: sign in with a session"
	// apiKeyNotHeldMessage is the 403 of a createApiKey naming a permission
	// the caller does not hold.
	apiKeyNotHeldMessage = "An API key names only permissions its user holds"
	// noAPIKeysMessage is the 404 of an API key operation over a store
	// whose descriptor names no API key table.
	noAPIKeysMessage = "API keys are not available: this database's types hold no API key table"
	// noAPIKeyBindingsMessage is the 404 when createApiKey asks for origin or
	// address bindings on a store whose API key table omits those columns.
	noAPIKeyBindingsMessage = "API key bindings are not available: this database's API key table holds no binding columns"
	// noRoleProposalsMessage is the 404 of a role proposal operation over a
	// store whose descriptor names no role proposal table (#625).
	noRoleProposalsMessage = "Role proposals are not available: this database's types hold no role proposal table"
	// selfApprovalMessage is the 403 when a proposer tries to approve their
	// own role proposal (#625).
	selfApprovalMessage = "The proposer cannot approve their own role proposal"
	// proposalNotPendingMessage is the 409 when approving or denying a role
	// proposal that is already decided (#625).
	proposalNotPendingMessage = "The role proposal is already decided"
)

func noAPIKeys() *apperror.AppError {
	return problem(apperror.ErrCodeNotFound, CodeNotFound, noAPIKeysMessage, ErrNoAPIKeys)
}

func noAPIKeyBindings() *apperror.AppError {
	return problem(apperror.ErrCodeNotFound, CodeNotFound, noAPIKeyBindingsMessage, ErrNoAPIKeyBindings)
}

func noRoleProposals() *apperror.AppError {
	return problem(apperror.ErrCodeNotFound, CodeNotFound, noRoleProposalsMessage, ErrNoRoleProposals)
}

func proposalNotPending() *apperror.AppError {
	return problem(apperror.ErrCodeConflict, CodeNotPending, proposalNotPendingMessage, ErrNotPending)
}

func forbidden(message string, details any) *apperror.AppError {
	e := problem(apperror.ErrCodeForbidden, CodeForbidden, message, nil)
	e.Details = details
	return e
}

func crossOrigin(cause error) *apperror.AppError {
	return problem(apperror.ErrCodeForbidden, CodeCrossOrigin, "Cross-origin request refused", cause)
}

func notFound(what string) *apperror.AppError {
	return problem(apperror.ErrCodeNotFound, CodeNotFound, what+" not found", nil)
}

func conflict(message string) *apperror.AppError {
	return problem(apperror.ErrCodeConflict, CodeConflict, message, nil)
}

func invalidPermissions(permissions []string) *apperror.AppError {
	e := problem(apperror.ErrCodeUnprocessable, CodeInvalidPermission, "A permission is dotted segments of letters, digits, '_' and '-'", nil)
	e.Details = map[string]any{"permissions": permissions}
	return e
}

// fieldErrors collects the refusals of an input's fields.
type fieldErrors struct {
	errs validate.ValidationErrors
}

func (f *fieldErrors) add(field, validator, message string) {
	if f.errs == nil {
		f.errs = validate.NewValidationErrors()
	}
	f.errs.AddFieldError(field, validator, message)
}

// err is the 400 the fields' refusals are, or nil without any.
func (f *fieldErrors) err() error {
	if f.errs == nil || !f.errs.HasErrors() {
		return nil
	}
	return apperror.NewValidationError(f.errs, nil)
}

// WriteError answers a request with a service error: an *apperror.AppError
// as its status, code and detail (and details), a validation error as 400
// bad_request with its field errors, and anything else as 500. It logs the
// refusal on the request's logger, Warn below 500 and Error from it, and
// never sends the cause.
func WriteError(w http.ResponseWriter, r *http.Request, err error) {
	logger := requestctx.LoggerFromContext(r.Context())
	var validation *apperror.ValidationAppError
	if errors.As(err, &validation) {
		response.LoggedValidationErrors(w, r, validation.Errors)
		return
	}
	var appErr *apperror.AppError
	if !errors.As(err, &appErr) {
		appErr = apperror.InternalError(err)
	}
	status := appErr.HTTPStatus()
	if rec, ok := w.(interface{ SetErrorCode(string) }); ok && appErr.ErrorCode != "" {
		rec.SetErrorCode(appErr.ErrorCode)
	}
	fields := []zap.Field{zap.Int("status", status), zap.String("error_code", appErr.ErrorCode)}
	if appErr.Err != nil {
		fields = append(fields, zap.NamedError("cause", appErr.Err))
	}
	if status >= http.StatusInternalServerError {
		logger.Error("identity request failed", fields...)
	} else {
		logger.Warn("identity request refused", fields...)
	}
	if appErr.Details != nil {
		response.ErrorWithDetails(w, status, appErr.Message, appErr.ErrorCode, appErr.Details)
		return
	}
	response.RequestError(w, r, status, appErr.Message, appErr.ErrorCode)
}
