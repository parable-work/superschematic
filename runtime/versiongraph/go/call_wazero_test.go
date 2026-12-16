//go:build !cgo || versiongraph_wasm

package versiongraph

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
)

func TestWasmParallelCalls(t *testing.T) {
	// More callers than instances. Each request has a different result.
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 24 {
		wg.Go(func() {
			<-start
			for j := range 8 {
				request := OrderKeysRequest{Count: 1 + i + j}
				result, err := OrderKeys(request)
				if err != nil {
					t.Error(err)
					return
				}
				if len(result.Keys) != request.Count || !slices.IsSorted(result.Keys) {
					t.Errorf("OrderKeys(%d) returned %v", request.Count, result.Keys)
					return
				}
			}
		})
	}
	close(start)
	wg.Wait()
}

func TestWasmPoolRecoversAfterTrap(t *testing.T) {
	const limit = 2 << 20
	pool, err := newWasmPool(wasmCore, 1, limit)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.runtime.Close(context.Background()) })

	// The input fits the address limit but leaves too little room for the
	// Rust stack and allocator. A trap must return the slot for a new guest.
	if _, _, err := pool.call(opOrderKeys, make([]byte, limit-1024)); err == nil {
		t.Fatal("expected a WebAssembly allocation error")
	}
	out, ok, err := pool.call(opOrderKeys, []byte(`{"count":3}`))
	if err != nil || !ok {
		t.Fatalf("after trap: %s, %v", out, err)
	}

	// Keep the first bytes live while a refused request and several more
	// operations reuse the same guest and its output allocation.
	refused, ok, err := pool.call(opDiff, nil)
	var inputErr *Error
	if err != nil || ok || !errors.As(decodeError(refused), &inputErr) || inputErr.Code != "invalid_json" {
		t.Fatalf("expected invalid_json, got %s, %v", refused, err)
	}
	for count := range 8 {
		input := fmt.Appendf(nil, `{"count":%d}`, count+1)
		if _, ok, err := pool.call(opOrderKeys, input); err != nil || !ok {
			t.Fatalf("after refusal: %s, %v", input, err)
		}
	}
	var result OrderKeysResult
	if err := json.Unmarshal(out, &result); err != nil || len(result.Keys) != 3 {
		t.Fatalf("result changed after reuse: %s, %v", out, err)
	}

	if _, _, err := pool.call(opDiff, make([]byte, limit)); err == nil {
		t.Fatal("an input over the memory budget was accepted")
	}
}

func TestWasmBindingRejectsBadCore(t *testing.T) {
	if _, err := newWasmPool([]byte("invalid"), 1, wasmMemoryLimit); err == nil {
		t.Fatal("an invalid module compiled")
	}

	// An incompatible binary with a missing export must fail without
	// panicking or leaving future callers waiting for the only slot.
	module := bytes.ReplaceAll(wasmCore, []byte("vg_order_keys"), []byte("vg_order_old_"))
	pool, err := newWasmPool(module, 1, wasmMemoryLimit)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.runtime.Close(context.Background()) })
	for range 2 {
		if _, _, err := pool.call(opOrderKeys, []byte(`{"count":1}`)); err == nil {
			t.Fatal("expected a missing-export error")
		}
	}
}

func TestWasmPoolReleasesLargeHeaps(t *testing.T) {
	pool, err := newWasmPool(wasmCore, 1, wasmMemoryLimit)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.runtime.Close(context.Background()) })

	// Reuse a small guest, then force it to grow with a large but valid JSON
	// document. Later calls must not retain the guest's high-water mark.
	input := []byte(`{"count":1}`)
	if _, ok, err := pool.call(opOrderKeys, input); err != nil || !ok {
		t.Fatalf("first call: %v", err)
	}
	guest := <-pool.slots
	if guest == nil {
		t.Fatal("small guest was not retained")
	}
	pool.slots <- guest
	large := append(bytes.Repeat([]byte(" "), wasmKeepLimit), input...)
	if _, ok, err := pool.call(opOrderKeys, large); err != nil || !ok {
		t.Fatalf("large call: %v", err)
	}
	if !guest.module.IsClosed() {
		t.Fatal("large guest retained")
	}
	if _, ok, err := pool.call(opOrderKeys, input); err != nil || !ok {
		t.Fatalf("call after release: %v", err)
	}
}
