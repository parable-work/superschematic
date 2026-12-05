package erasure_test

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/parable-work/superschematic/runtime/http/go/bucket"
	"github.com/parable-work/superschematic/runtime/http/go/erasure"
)

type memLeaseStore struct {
	mu           sync.Mutex
	fenced       map[erasure.RootRef]bool
	leases       map[string]erasure.ServingLease
	renewals     int
	failNextBeat bool
}

func newMemLeaseStore() *memLeaseStore {
	return &memLeaseStore{
		fenced: map[erasure.RootRef]bool{},
		leases: map[string]erasure.ServingLease{},
	}
}

func (m *memLeaseStore) AcquireServingLease(_ context.Context, root erasure.RootRef, operation, holder string, ttl time.Duration) (erasure.ServingLease, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fenced[root] {
		return erasure.ServingLease{}, erasure.ErrRootFenced
	}
	now := time.Now().UTC()
	l := erasure.ServingLease{
		ID:        uuid.NewString(),
		RootType:  root.RootType,
		RootID:    root.RootID,
		Operation: operation,
		Holder:    holder,
		ExpiresAt: now.Add(ttl),
		CreatedAt: now,
	}
	m.leases[l.ID] = l
	return l, nil
}

func (m *memLeaseStore) RenewServingLease(_ context.Context, leaseID string, root erasure.RootRef, ttl time.Duration) (time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fenced[root] {
		return time.Time{}, erasure.ErrRootFenced
	}
	if m.failNextBeat {
		return time.Time{}, errors.New("simulated network partition")
	}
	l, ok := m.leases[leaseID]
	if !ok || l.ReleasedAt != nil || !time.Now().UTC().Before(l.ExpiresAt) {
		return time.Time{}, erasure.ErrLeaseLost
	}
	l.ExpiresAt = time.Now().UTC().Add(ttl)
	m.leases[leaseID] = l
	m.renewals++
	return l.ExpiresAt, nil
}

func (m *memLeaseStore) ReleaseServingLease(_ context.Context, leaseID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if l, ok := m.leases[leaseID]; ok && l.ReleasedAt == nil {
		now := time.Now().UTC()
		l.ReleasedAt = &now
		m.leases[leaseID] = l
	}
	return nil
}

func (m *memLeaseStore) IsServingLeaseAlive(_ context.Context, leaseID string, root erasure.RootRef) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fenced[root] {
		return false, nil
	}
	l, ok := m.leases[leaseID]
	if !ok || l.ReleasedAt != nil || !time.Now().UTC().Before(l.ExpiresAt) {
		return false, nil
	}
	return true, nil
}

func (m *memLeaseStore) IsRootFenced(_ context.Context, root erasure.RootRef) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.fenced[root], nil
}

func (m *memLeaseStore) ReapExpiredServingLeases(_ context.Context, root erasure.RootRef) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UTC()
	var active int64
	for id, l := range m.leases {
		if l.RootType != root.RootType || l.RootID != root.RootID || l.ReleasedAt != nil {
			continue
		}
		if !now.Before(l.ExpiresAt) {
			l.ReleasedAt = &now
			m.leases[id] = l
			continue
		}
		active++
	}
	return active, nil
}

func TestServingWriteGuardHeartbeatRenewal(t *testing.T) {
	store := newMemLeaseStore()
	root := erasure.RootRef{RootType: "Workspace", RootID: uuid.NewString()}

	guard, err := erasure.AcquireServingWrite(
		context.Background(), store, root, "bucket.put",
		erasure.WithLeaseTTL(120*time.Millisecond),
		erasure.WithHeartbeatInterval(25*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("AcquireServingWrite failed: %v", err)
	}
	initialExpiry := guard.Lease().ExpiresAt

	err = guard.Protect(context.Background(), func(ctx context.Context) error {
		select {
		case <-time.After(90 * time.Millisecond):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	if err != nil {
		t.Fatalf("Protect failed: %v", err)
	}

	store.mu.Lock()
	renewals := store.renewals
	lease := store.leases[guard.Lease().ID]
	store.mu.Unlock()

	if renewals < 2 {
		t.Fatalf("expected >= 2 heartbeat renewals, got %d", renewals)
	}
	if !lease.ExpiresAt.After(initialExpiry) {
		t.Fatalf("expected expires_at (%v) to advance past initial (%v)", lease.ExpiresAt, initialExpiry)
	}
	if lease.ReleasedAt == nil {
		t.Fatal("expected lease to be released after Protect completed")
	}
}

func TestServingWriteGuardCancelsOnLeaseLoss(t *testing.T) {
	store := newMemLeaseStore()
	root := erasure.RootRef{RootType: "Workspace", RootID: uuid.NewString()}

	guard, err := erasure.AcquireServingWrite(
		context.Background(), store, root, "bucket.upload",
		erasure.WithLeaseTTL(200*time.Millisecond),
		erasure.WithHeartbeatInterval(20*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("AcquireServingWrite failed: %v", err)
	}

	started := make(chan struct{})
	cancelled := make(chan struct{})
	errCh := make(chan error, 1)

	go func() {
		errCh <- guard.Protect(context.Background(), func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			close(cancelled)
			return ctx.Err()
		})
	}()

	<-started
	// Simulate root entering fenced (or network partition losing heartbeat).
	store.mu.Lock()
	store.failNextBeat = true
	store.mu.Unlock()

	select {
	case <-cancelled:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected Protect context to be cancelled on heartbeat loss")
	}
	err = <-errCh
	if !errors.Is(err, erasure.ErrLeaseLost) {
		t.Fatalf("expected ErrLeaseLost, got %v", err)
	}
	if !guard.Lost() {
		t.Fatal("expected guard.Lost() == true")
	}
}

func TestServingWriteGuardRefusesFencedRootImmediately(t *testing.T) {
	store := newMemLeaseStore()
	root := erasure.RootRef{RootType: "Workspace", RootID: uuid.NewString()}
	store.fenced[root] = true

	_, err := erasure.AcquireServingWrite(context.Background(), store, root, "attachments.beginUpload")
	if !errors.Is(err, erasure.ErrRootFenced) {
		t.Fatalf("expected ErrRootFenced, got %v", err)
	}
	if status := erasure.HTTPStatusForError(err); status != 403 {
		t.Fatalf("HTTPStatusForError(ErrRootFenced) = %d, want 403", status)
	}

	// GuardedBucket must refuse Put/Delete/SignedURL(PUT) once fenced.
	memBucket := bucket.NewMemory("uploads")
	guarded := erasure.WrapBucket(memBucket, store, root)
	if _, err := guarded.Put(context.Background(), "tenants/"+root.RootID+"/a.txt", bytes.NewReader([]byte("hi")), bucket.PutOptions{}); !errors.Is(err, erasure.ErrRootFenced) {
		t.Fatalf("expected GuardedBucket.Put to return ErrRootFenced, got %v", err)
	}
	if _, err := guarded.SignedURL(context.Background(), "tenants/"+root.RootID+"/b.txt", bucket.SignedURLOptions{Method: "PUT", Expires: time.Minute}); !errors.Is(err, erasure.ErrRootFenced) {
		t.Fatalf("expected GuardedBucket.SignedURL(PUT) to return ErrRootFenced, got %v", err)
	}
}
