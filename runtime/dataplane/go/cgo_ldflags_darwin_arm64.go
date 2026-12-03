//go:build dataplane_cgo && darwin && arm64

package dataplane

// #cgo LDFLAGS: -L${SRCDIR}/lib/darwin_arm64 -lsuperschematic_dataplane_jit -framework CoreFoundation
import "C"
