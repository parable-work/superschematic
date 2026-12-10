package mcp

import (
	"errors"

	"go.uber.org/zap"
)

// InternalError is a failure the endpoint answers as the JSON-RPC
// internal error, -32603 "Internal error", with nothing of it on the wire,
// as Options.Log hears it (#1170): the request's id, the method that
// failed, the tool's name for tools/call, and the cause.
type InternalError struct {
	RequestID string
	Method    string
	Tool      string
	Err       error
}

func (e *InternalError) Error() string {
	if e.Err == nil {
		return "mcp: " + e.Method + ": internal error"
	}
	return "mcp: " + e.Method + ": " + e.Err.Error()
}

func (e *InternalError) Unwrap() error { return e.Err }

// LogInternalError writes err, the failure behind an internal error, once
// on logger at error level, as the runtime logs the error behind a 500
// (response.SanitizedInternalError): "internal error", with the request
// id, the MCP method and, for tools/call, the tool, beside the cause.
func LogInternalError(logger *zap.Logger, err error) {
	if logger == nil || err == nil {
		return
	}
	fields := []zap.Field{}
	cause := err
	var failure *InternalError
	if errors.As(err, &failure) {
		fields = append(fields, zap.String("requestId", failure.RequestID), zap.String("mcpMethod", failure.Method))
		if failure.Tool != "" {
			fields = append(fields, zap.String("tool", failure.Tool))
		}
		if failure.Err != nil {
			cause = failure.Err
		}
	}
	logger.Error("internal error", append(fields, zap.Error(cause))...)
}
