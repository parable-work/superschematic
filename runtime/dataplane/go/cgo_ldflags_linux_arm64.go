//go:build dataplane_cgo && linux && arm64

package dataplane

// #cgo LDFLAGS: -L${SRCDIR}/lib/linux_arm64 -lsuperschematic_dataplane_jit -lm -ldl -lpthread
import "C"
