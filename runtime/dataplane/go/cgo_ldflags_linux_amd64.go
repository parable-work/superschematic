//go:build dataplane_cgo && linux && amd64

package dataplane

// #cgo LDFLAGS: -L${SRCDIR}/lib/linux_amd64 -lsuperschematic_dataplane_jit -lm -ldl -lpthread
import "C"
