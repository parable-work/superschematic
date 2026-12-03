//go:build !dataplane_cgo

package dataplane_test

import (
	"errors"
	"testing"

	dataplane "github.com/parable-work/superschematic/runtime/dataplane/go"
)

func TestStubReturnsErrNotBuilt(t *testing.T) {
	if _, err := dataplane.NewEngine(); !errors.Is(err, dataplane.ErrNotBuilt) {
		t.Fatalf("NewEngine() error = %v, want ErrNotBuilt", err)
	}
}
