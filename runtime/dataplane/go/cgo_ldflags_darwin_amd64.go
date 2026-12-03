//go:build dataplane_cgo && darwin && amd64

package dataplane

// #cgo LDFLAGS: -L${SRCDIR}/lib/darwin_amd64 -lsuperschematic_dataplane_jit -framework CoreFoundation
import "C"
