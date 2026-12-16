//go:build cgo && !versiongraph_wasm

package versiongraph

/*
#cgo CFLAGS: -I${SRCDIR}/include
#include "versiongraph.h"
*/
import "C"

import (
	"errors"
	"fmt"
	"unsafe"
)

// call runs one operation of the core on a JSON input. It returns the output
// document and whether it is the operation's result (true) or an error
// document (false).
func call(o op, in []byte) ([]byte, bool, error) {
	var inPtr *C.uint8_t
	if len(in) > 0 {
		inPtr = (*C.uint8_t)(unsafe.Pointer(&in[0]))
	}
	inLen := C.size_t(len(in))
	var outPtr *C.uint8_t
	var outLen C.size_t
	var code C.int32_t
	switch o {
	case opCompose:
		code = C.vg_compose(inPtr, inLen, &outPtr, &outLen)
	case opMerge:
		code = C.vg_merge(inPtr, inLen, &outPtr, &outLen)
	case opDiff:
		code = C.vg_diff(inPtr, inLen, &outPtr, &outLen)
	case opContentHash:
		code = C.vg_content_hash(inPtr, inLen, &outPtr, &outLen)
	case opValidate:
		code = C.vg_validate(inPtr, inLen, &outPtr, &outLen)
	case opOrderKeys:
		code = C.vg_order_keys(inPtr, inLen, &outPtr, &outLen)
	case opArrange:
		code = C.vg_arrange(inPtr, inLen, &outPtr, &outLen)
	case opUpgrade:
		code = C.vg_upgrade(inPtr, inLen, &outPtr, &outLen)
	default:
		return nil, false, fmt.Errorf("versiongraph: unknown operation %d", o)
	}
	if code == C.VG_BAD_ARGUMENTS {
		return nil, false, errors.New("versiongraph: the core refused its arguments")
	}
	defer C.vg_free(outPtr, outLen)
	return C.GoBytes(unsafe.Pointer(outPtr), C.int(outLen)), code == C.VG_OK, nil
}
