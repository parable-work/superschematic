//go:build linux && amd64

package ruleshandler

// #cgo LDFLAGS: -L${SRCDIR}/lib/linux_amd64 -lsuperschematic_rules_handler -lm -ldl -lpthread
import "C"
