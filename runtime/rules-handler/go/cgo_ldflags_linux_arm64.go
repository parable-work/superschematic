//go:build linux && arm64

package ruleshandler

// #cgo LDFLAGS: -L${SRCDIR}/lib/linux_arm64 -lsuperschematic_rules_handler -lm -ldl -lpthread
import "C"
