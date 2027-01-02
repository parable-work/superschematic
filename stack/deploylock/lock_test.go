package deploylock

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

func TestFileLock(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "locks", "staging.json")
	store := Store{Provider: "local", Open: func(registry.Run) (Target, error) { return File(path), nil }}
	run := registry.Run{Environment: &ir.ResolvedEnvironment{Environment: "staging"}}
	if held, err := store.ReadLock(ctx, run); err != nil || held != nil {
		t.Fatalf("initial read: %+v, %v", held, err)
	}
	// Each contender opens a separate handle, as independent CLIs do.
	var group sync.WaitGroup
	winners := make(chan string, 16)
	for i := range cap(winners) {
		group.Go(func() {
			id := fmt.Sprint(i)
			err := store.Lock(ctx, run, registry.DeployLock{ID: id})
			if err == nil {
				winners <- id
			} else if !errors.Is(err, registry.ErrLockHeld) {
				t.Errorf("lock: %v", err)
			}
		})
	}
	group.Wait()
	close(winners)
	if len(winners) != 1 {
		t.Fatalf("won %d times", len(winners))
	}
	id := <-winners

	// A second process clears a stale lock and acquires its successor
	// after the original holder read it but before that holder unlinks it.
	stale := File(path)
	if _, err := stale.Read(ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.Unlock(ctx, run, id); err != nil {
		t.Fatal(err)
	}
	if err := store.Lock(ctx, run, registry.DeployLock{ID: "next"}); err != nil {
		t.Fatal(err)
	}
	if ok, err := stale.DeleteIfUnchanged(ctx); err != nil || ok {
		t.Fatalf("stale release: %v, %v", ok, err)
	}
	if err := store.Unlock(ctx, run, id); !errors.Is(err, registry.ErrLockHeld) {
		t.Fatalf("old holder: %v", err)
	}
	if err := store.Unlock(ctx, run, "next"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("after release: %v", err)
	}
}

type contended struct{ creates, reads, deletes int }

func (o *contended) Create(context.Context, []byte) (bool, error) { o.creates++; return false, nil }
func (o *contended) Read(context.Context) ([]byte, error) {
	o.reads++
	if o.creates > 0 {
		return nil, fs.ErrNotExist
	}
	return []byte(`{"id":"current"}`), nil
}
func (o *contended) DeleteIfUnchanged(context.Context) (bool, error) { o.deletes++; return false, nil }

func TestContentionIsBounded(t *testing.T) {
	var object contended
	store := Store{Provider: "example", Open: func(registry.Run) (Target, error) { return Target{Object: &object}, nil }}
	run := registry.Run{Environment: &ir.ResolvedEnvironment{Environment: "staging"}}
	if err := store.Unlock(t.Context(), run, "current"); err == nil || object.deletes != 3 || object.reads != 3 {
		t.Fatalf("unlock: %+v, %v", object, err)
	}
	object = contended{}
	if err := store.Lock(t.Context(), run, registry.DeployLock{ID: "next"}); err == nil || object.creates != 3 || object.reads != 3 {
		t.Fatalf("lock: %+v, %v", object, err)
	}
}
