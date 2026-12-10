package codegen

import (
	"testing"
	"time"
)

func TestDefaultClock_SourceDateEpoch(t *testing.T) {
	t.Run("unset falls back to wall clock", func(t *testing.T) {
		t.Setenv("SOURCE_DATE_EPOCH", "")
		before := time.Now().Add(-time.Second)
		got := DefaultClock()()
		after := time.Now().Add(time.Second)
		if got.Before(before) || got.After(after) {
			t.Fatalf("DefaultClock() = %v, want between %v and %v", got, before, after)
		}
	})

	t.Run("zero pins to unix epoch", func(t *testing.T) {
		t.Setenv("SOURCE_DATE_EPOCH", "0")
		c := DefaultClock()
		if got, want := c.RFC3339(), "1970-01-01T00:00:00Z"; got != want {
			t.Fatalf("DefaultClock().RFC3339() = %q, want %q", got, want)
		}
	})

	t.Run("valid epoch with whitespace pins to UTC timestamp", func(t *testing.T) {
		t.Setenv("SOURCE_DATE_EPOCH", "  1700000000 \n")
		c := DefaultClock()
		if got, want := c.RFC3339(), "2023-11-14T22:13:20Z"; got != want {
			t.Fatalf("DefaultClock().RFC3339() = %q, want %q", got, want)
		}
	})

	t.Run("invalid value falls back to wall clock", func(t *testing.T) {
		t.Setenv("SOURCE_DATE_EPOCH", "not-a-timestamp")
		before := time.Now().Add(-time.Second)
		got := DefaultClock()()
		after := time.Now().Add(time.Second)
		if got.Before(before) || got.After(after) {
			t.Fatalf("DefaultClock() = %v, want between %v and %v", got, before, after)
		}
	})
}
