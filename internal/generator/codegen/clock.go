package codegen

import (
	"os"
	"strconv"
	"strings"
	"time"
)

// Clock is a function that returns the current time.
// In production this wraps time.Now unless SOURCE_DATE_EPOCH is set. In tests
// it can be replaced with a fixed-time function for deterministic output.
type Clock func() time.Time

// DefaultClock returns a Clock pinned to the Unix timestamp in the
// SOURCE_DATE_EPOCH environment variable when it is set to a valid base-10
// integer (following the Reproducible Builds specification). Otherwise it
// returns time.Now.
func DefaultClock() Clock {
	if raw := strings.TrimSpace(os.Getenv("SOURCE_DATE_EPOCH")); raw != "" {
		if sec, err := strconv.ParseInt(raw, 10, 64); err == nil {
			return FixedClock(time.Unix(sec, 0).UTC())
		}
	}
	return time.Now
}

// FixedClock returns a Clock pinned to t, for deterministic test output.
func FixedClock(t time.Time) Clock {
	return func() time.Time { return t }
}

// RFC3339 returns the clock's current time formatted as RFC3339 in UTC.
// This is the standard timestamp format used in generated file headers.
func (c Clock) RFC3339() string {
	return c().UTC().Format(time.RFC3339)
}
