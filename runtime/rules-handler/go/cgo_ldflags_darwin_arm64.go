//go:build darwin && arm64

package ruleshandler

// #cgo LDFLAGS: -L${SRCDIR}/lib/darwin_arm64 -lsuperschematic_rules_handler
import "C"
