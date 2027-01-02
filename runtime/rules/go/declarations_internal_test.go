package rules

import (
	"bytes"
	"encoding/json"
	"sync"
	"testing"
)

func TestNativeDeclarationsSnapshot(t *testing.T) {
	core := Native()
	files, err := declarationsOf(core)
	if err != nil || len(files) == 0 {
		t.Fatalf("read declarations: %v", err)
	}
	again, err := declarationsOf(core)
	if err != nil || &files[0] != &again[0] {
		t.Fatalf("adapter did not reuse decoded declarations: %v", err)
	}
	before, err := json.Marshal(files)
	if err != nil {
		t.Fatal(err)
	}

	// Every field a caller can mutate must be its own, even when a
	// concurrent caller is copying the same native declaration snapshot.
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			out, err := core.Declarations()
			if err != nil {
				t.Error(err)
				return
			}
			for i := range out {
				d := &out[i]
				d.Name = "changed"
				clear(d.Fields)
				for j := range d.Tables {
					clear(d.Tables[j].Fields)
				}
				clear(d.Tables)
				clear(d.Purges)
				for _, op := range d.Operations {
					clear(op.ParamsSchema)
					clear(op.ResultSchema)
				}
				clear(d.Operations)
				for _, event := range d.Events {
					clear(event.PayloadSchema)
				}
				clear(d.Events)
				clear(d.Contracts)
			}
		})
	}
	wg.Wait()
	after, err := json.Marshal(files)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("mutating a result changed native declarations: %v", err)
	}

	if _, err := DeclareJSON([]byte(`{"declarations":[]}`)); err != nil {
		t.Fatal(err)
	}
	refreshed, err := declarationsOf(core)
	if err != nil || len(refreshed) == 0 || &files[0] == &refreshed[0] {
		t.Fatalf("raw DeclareJSON did not invalidate the decoded declarations: %v", err)
	}
}

func BenchmarkDeclarations(b *testing.B) {
	core := Native()
	if _, err := core.Declarations(); err != nil {
		b.Fatal(err)
	}
	raw, err := DeclarationsJSON()
	if err != nil {
		b.Fatal(err)
	}
	b.Run("decode", func(b *testing.B) {
		for b.Loop() {
			var files []Declaration
			if err := json.Unmarshal(raw, &files); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("adapter", func(b *testing.B) {
		for b.Loop() {
			if _, err := declarationsOf(core); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("caller", func(b *testing.B) {
		for b.Loop() {
			if _, err := core.Declarations(); err != nil {
				b.Fatal(err)
			}
		}
	})
}
