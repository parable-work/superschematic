package apperror

import (
	"errors"
	"strings"
)

// sqlStateError matches database driver errors exposing a 5-character SQLSTATE
// code, including *pgconn.PgError from pgx/v5.
type sqlStateError interface {
	SQLState() string
}

// SanitizeDatabaseError converts a raw PostgreSQL or SQLite database error
// into a client-safe AppError whose Message and Details never expose
// constraint names, table or column identifiers, SQLSTATE detail payloads, or
// conflicting key tuples. The original error is preserved in AppError.Err for
// server-side logging only.
func SanitizeDatabaseError(err error) *AppError {
	if err == nil {
		return nil
	}

	var se sqlStateError
	if errors.As(err, &se) {
		switch se.SQLState() {
		case "23505":
			return ConflictError("A conflicting record already exists", err).WithCode("conflict")
		case "23503":
			return ConflictError("Referenced record does not exist or is in use", err).WithCode("conflict")
		case "23502":
			return BadRequestError("Required field is missing", err).WithCode("invalid_input")
		case "23514":
			return UnprocessableEntityError("Input violates a validation constraint", err).WithCode("invalid_input")
		case "42501":
			return ForbiddenError(err).WithCode("forbidden")
		default:
			return InternalError(err).WithCode("internal")
		}
	}

	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "unique constraint failed"), strings.Contains(msg, "primary key constraint failed"):
		return ConflictError("A conflicting record already exists", err).WithCode("conflict")
	case strings.Contains(msg, "foreign key constraint failed"):
		return ConflictError("Referenced record does not exist or is in use", err).WithCode("conflict")
	case strings.Contains(msg, "not null constraint failed"):
		return BadRequestError("Required field is missing", err).WithCode("invalid_input")
	case strings.Contains(msg, "check constraint failed"):
		return UnprocessableEntityError("Input violates a validation constraint", err).WithCode("invalid_input")
	default:
		return InternalError(err).WithCode("internal")
	}
}
