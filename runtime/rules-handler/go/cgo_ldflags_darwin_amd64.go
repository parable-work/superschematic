//go:build darwin && amd64

package ruleshandler

// #cgo LDFLAGS: -L${SRCDIR}/lib/darwin_amd64 -lsuperschematic_rules_handler
import "C"
