// Package deploylock implements the per-run StateLocker protocol.
package deploylock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"

	"github.com/parable-work/superschematic/registry"
)

// Object is a fresh handle for one operation on one lock. Create returns
// false on contention. Read snapshots a generation, or returns fs.ErrNotExist.
// DeleteIfUnchanged removes only that snapshot, returning false on a race.
type Object interface {
	Create(context.Context, []byte) (bool, error)
	Read(context.Context) ([]byte, error)
	DeleteIfUnchanged(context.Context) (bool, error)
}

// Target names an object and, for an unreadable lock, how to remove it.
type Target struct {
	Object
	Location, Remove string
}

// Store supplies the storage-specific object for each operation. A lock
// has no expiry. Only release of the matching ID can clear it.
type Store struct {
	Provider string
	Open     func(registry.Run) (Target, error)
}

var _ registry.StateLocker = Store{}

// Bound retries when the lock changes hands between a read and a write.
const attempts = 3

func (s Store) Lock(ctx context.Context, run registry.Run, lock registry.DeployLock) error {
	t, err := s.Open(run)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(lock, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	for range attempts {
		created, err := t.Create(ctx, data)
		if err != nil || created {
			return err
		}
		held, err := s.read(ctx, t)
		if err != nil {
			return err
		}
		if held != nil {
			return &registry.LockHeldError{Lock: *held}
		}
	}
	return fmt.Errorf("%s: the deploy lock of %s changed hands %d times while this deploy took it; deploy again", s.Provider, run.Name(), attempts)
}

func (s Store) ReadLock(ctx context.Context, run registry.Run) (*registry.DeployLock, error) {
	t, err := s.Open(run)
	if err != nil {
		return nil, err
	}
	return s.read(ctx, t)
}

func (s Store) Unlock(ctx context.Context, run registry.Run, id string) error {
	t, err := s.Open(run)
	if err != nil {
		return err
	}
	for range attempts {
		held, err := s.read(ctx, t)
		switch {
		case err != nil || held == nil:
			return err
		case held.ID != id:
			return &registry.LockHeldError{Lock: *held}
		}
		deleted, err := t.DeleteIfUnchanged(ctx)
		if err != nil || deleted {
			return err
		}
	}
	return fmt.Errorf("%s: the deploy lock of %s changed %d times while it was released; run `stack unlock` to remove it", s.Provider, run.Name(), attempts)
}

func (s Store) read(ctx context.Context, t Target) (*registry.DeployLock, error) {
	data, err := t.Read(ctx)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var held registry.DeployLock
	if err := json.Unmarshal(data, &held); err != nil || held.ID == "" {
		if err == nil {
			err = errors.New("it has no id")
		}
		msg := fmt.Sprintf("%s: %s holds no deploy lock superschematic reads (%v)", s.Provider, t.Location, err)
		if t.Remove != "" {
			msg += "; once no deploy runs, delete it with `" + t.Remove + "`"
		}
		return nil, errors.New(msg)
	}
	return &held, nil
}
