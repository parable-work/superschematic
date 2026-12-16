//go:build !cgo || versiongraph_wasm

package versiongraph

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"runtime"
	"sync"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

//go:embed lib/superschematic_versiongraph.wasm
var wasmCore []byte

// The binary is immutable. Compile it only on the first graph operation,
// including when several goroutines make that call together.
var wasmBinding = sync.OnceValues(func() (*wasmPool, error) {
	return newWasmPool(wasmCore, min(4, runtime.GOMAXPROCS(0)), wasmMemoryLimit)
})

func call(o op, in []byte) ([]byte, bool, error) {
	pool, err := wasmBinding()
	if err != nil {
		return nil, false, err
	}
	return pool.call(o, in)
}

const (
	wasmMemoryLimit = 256 << 20
	wasmKeepLimit   = 16 << 20
	// Two little-endian wasm32 out parameters precede the input document.
	wasmHeader = 8
)

var wasmOps = [...]string{
	opCompose:     "vg_compose",
	opMerge:       "vg_merge",
	opDiff:        "vg_diff",
	opContentHash: "vg_content_hash",
	opValidate:    "vg_validate",
	opOrderKeys:   "vg_order_keys",
	opArrange:     "vg_arrange",
	opUpgrade:     "vg_upgrade",
}

type wasmPool struct {
	runtime  wazero.Runtime
	compiled wazero.CompiledModule
	slots    chan *wasmInstance
	limit    int
}

func newWasmPool(binary []byte, size, limit int) (*wasmPool, error) {
	ctx := context.Background()
	// A WebAssembly page is 64 KiB. Memory grows on demand.
	rt := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfig().WithMemoryLimitPages(uint32(limit>>16)))
	compiled, err := rt.CompileModule(ctx, binary)
	if err != nil {
		_ = rt.Close(ctx)
		return nil, fmt.Errorf("versiongraph: compile WebAssembly core: %w", err)
	}
	p := &wasmPool{runtime: rt, compiled: compiled, slots: make(chan *wasmInstance, size), limit: limit}
	for range size {
		p.slots <- nil
	}
	return p, nil
}

func (p *wasmPool) call(o op, in []byte) ([]byte, bool, error) {
	if o < 0 || int(o) >= len(wasmOps) {
		return nil, false, fmt.Errorf("versiongraph: unknown operation %d", o)
	}
	if len(in) > p.limit-wasmHeader {
		return nil, false, errors.New("versiongraph: input exceeds WebAssembly memory limit")
	}

	// An instance owns its linear memory and function stacks exclusively.
	// A nil slot reserves capacity for an instance we have yet to create.
	ctx := context.Background()
	instance := <-p.slots
	defer func() { p.slots <- instance }()
	if instance == nil {
		var err error
		instance, err = p.instantiate(ctx)
		if err != nil {
			return nil, false, err
		}
	}
	out, ok, err := instance.run(ctx, o, in)
	// A trap can leave allocations live. Discard the instance on any ABI
	// failure, and release unusually large heaps since memory cannot shrink.
	if err != nil || instance.memory.Size() > wasmKeepLimit {
		_ = instance.module.Close(ctx)
		instance = nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("versiongraph: %s: %w", wasmOps[o], err)
	}
	return out, ok, nil
}

type wasmInstance struct {
	module               api.Module
	memory               api.Memory
	alloc, dealloc, free api.Function
	ops                  [len(wasmOps)]api.Function
}

func (p *wasmPool) instantiate(ctx context.Context) (*wasmInstance, error) {
	m, err := p.runtime.InstantiateModule(ctx, p.compiled, wazero.NewModuleConfig().WithName(""))
	if err != nil {
		return nil, fmt.Errorf("versiongraph: instantiate WebAssembly core: %w", err)
	}
	w := &wasmInstance{
		module:  m,
		memory:  m.ExportedMemory("memory"),
		alloc:   m.ExportedFunction("vg_alloc"),
		dealloc: m.ExportedFunction("vg_dealloc"),
		free:    m.ExportedFunction("vg_free"),
	}
	if w.memory == nil || w.alloc == nil || w.dealloc == nil || w.free == nil {
		_ = m.Close(ctx)
		return nil, errors.New("versiongraph: WebAssembly core lacks memory or allocator exports")
	}
	for o, name := range wasmOps {
		w.ops[o] = m.ExportedFunction(name)
		if w.ops[o] == nil {
			_ = m.Close(ctx)
			return nil, fmt.Errorf("versiongraph: WebAssembly core lacks %s", name)
		}
	}
	return w, nil
}

// run calls the same C ABI as the native binding. A refused request still
// returns a document, which the shared Go decoder turns into *Error.
func (w *wasmInstance) run(ctx context.Context, o op, in []byte) ([]byte, bool, error) {
	n := uint64(len(in))
	buf, err := w.alloc.Call(ctx, n+wasmHeader)
	if err != nil {
		return nil, false, err
	}
	if len(buf) != 1 || buf[0] == 0 || buf[0] > wasmMemoryLimit-wasmHeader || !w.memory.Write(uint32(buf[0])+wasmHeader, in) {
		return nil, false, errors.New("invalid WebAssembly input buffer")
	}
	ptr := buf[0]
	code, err := w.ops[o].Call(ctx, ptr+wasmHeader, n, ptr, ptr+4)
	if err != nil {
		return nil, false, err
	}
	if len(code) != 1 || code[0] > 1 {
		return nil, false, errors.New("the core refused its arguments")
	}
	offset, hasOffset := w.memory.ReadUint32Le(uint32(ptr))
	size, hasSize := w.memory.ReadUint32Le(uint32(ptr) + 4)
	data, ok := w.memory.Read(offset, size)
	if !hasOffset || !hasSize || !ok {
		return nil, false, errors.New("invalid WebAssembly output buffer")
	}
	// Read aliases the guest's memory until the next allocation or call.
	out := bytes.Clone(data)
	if _, err := w.free.Call(ctx, uint64(offset), uint64(size)); err != nil {
		return nil, false, err
	}
	if _, err := w.dealloc.Call(ctx, ptr, n+wasmHeader); err != nil {
		return nil, false, err
	}
	return out, code[0] == 0, nil
}
