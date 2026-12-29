package apperror

import (
	"errors"
	"strings"

	"github.com/parable-work/superschematic/runtime/schema/go/sharing"
	"github.com/parable-work/superschematic/runtime/schema/go/validate"
)

// ShareProblem is the problem an error of a database's Sharing is (#1360):
// 401 for a caller who is nobody or a link alone, 403 link_ended for a token
// that opens nothing, 403 forbidden for a caller of another kind than a user
// who accepts one, 400 at the member of a bad value, 409 for an invitation
// somebody accepted, and 404 for notFound, the ORM's error of a row that is
// not there. Any other error is answered as it is.
func ShareProblem(err, notFound error) error {
	var invalid *sharing.InvalidError
	switch {
	case errors.Is(err, sharing.ErrSignInRequired):
		return &AppError{Code: ErrCodeUnauthorized, Message: "Authentication required", Err: err}
	case errors.Is(err, sharing.ErrLinkEnded):
		return &AppError{Code: ErrCodeForbidden, ErrorCode: "link_ended", Message: "This link has ended", Err: err}
	case errors.Is(err, sharing.ErrNoLink):
		return &AppError{Code: ErrCodeNotFound, ErrorCode: "not_found", Message: "This request carries no link", Err: err}
	case errors.Is(err, sharing.ErrNotAPerson):
		return &AppError{Code: ErrCodeForbidden, ErrorCode: "forbidden", Message: "Only a person accepts a share link", Err: err}
	case errors.Is(err, sharing.ErrAccepted):
		return &AppError{Code: ErrCodeConflict, ErrorCode: "conflict", Message: "The invitation was accepted: take the person out of the row's audience instead", Err: err}
	case errors.As(err, &invalid):
		refused := validate.NewValidationErrors()
		refused.AddFieldError(invalid.Field, "invalid", invalid.Message)
		return NewValidationError(refused, err)
	case notFound != nil && errors.Is(err, notFound):
		return &AppError{Code: ErrCodeNotFound, ErrorCode: "not_found", Message: strings.TrimPrefix(err.Error(), notFound.Error()+": "), Err: err}
	}
	return err
}
