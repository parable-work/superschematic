package subscribe_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/memorystore"
	"github.com/parable-work/superschematic/runtime/http/go/subscribe"
)

// TestAttachMemoryStoreBeforeTheStoreIsUp: a server attaches its hubs while
// its store is still connecting, since opening a store never waits for it
// (D75). The bridge subscribes all the same, so once the store is up a
// notice one replica's hub hears wakes the other's (#696). A disabled store
// is no error: the hub keeps to its own replica.
func TestAttachMemoryStoreBeforeTheStoreIsUp(t *testing.T) {
	store := memorystore.NewInProcess("shop-cache")
	store.SetAvailable(false)
	ref, err := subscribe.MemoryStoreChannel("shop-db")
	if err != nil {
		t.Fatal(err)
	}
	if ref.Declaration != "subscription-changes" || ref.Name != "subscription-changes:shop-db" {
		t.Fatalf("MemoryStoreChannel(shop-db) = %+v", ref)
	}
	hubA := subscribe.NewHubWithOptions(subscribe.WithReplicaID("rep-a"))
	hubB := subscribe.NewHubWithOptions(subscribe.WithReplicaID("rep-b"))
	defer hubA.Close()
	defer hubB.Close()
	var seenB atomic.Int64
	hubB.Register([]string{"order"}, "", func(*subscribe.Notice) { seenB.Add(1) })
	for _, hub := range []*subscribe.InProcessHub{hubA, hubB} {
		detach, err := subscribe.AttachMemoryStore(context.Background(), store, ref, hub)
		if err != nil {
			t.Fatalf("AttachMemoryStore while the store is down: %v", err)
		}
		defer func() { _ = detach() }()
	}
	store.SetAvailable(true)
	hubA.NotifyLocal(subscribe.Notice{Table: "order", Key: "o-1", EventID: "evt-1"})
	for deadline := time.Now().Add(2 * time.Second); seenB.Load() == 0 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
	}
	if seenB.Load() != 1 {
		t.Fatalf("replica B heard %d notices, want 1", seenB.Load())
	}

	detach, err := subscribe.AttachMemoryStore(context.Background(), memorystore.Disabled("shop-cache"), ref, hubA)
	if err != nil {
		t.Fatalf("AttachMemoryStore on a disabled store: %v", err)
	}
	if err := detach(); err != nil {
		t.Fatal(err)
	}
}
