package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/parable-work/superschematic/runtime/versiongraph/go/engine"
	"github.com/parable-work/superschematic/runtime/versiongraph/go/storage"
)

// Count the actual history reads while the engine uses the SQLite adapter.
type historyReads struct {
	storage.Storage
	walked []string
	images int
}

type historyTx struct {
	storage.Tx
	reads *historyReads
}

func (s *historyReads) Transact(ctx context.Context, fn func(context.Context, storage.Tx) error) error {
	return s.Storage.Transact(ctx, func(ctx context.Context, tx storage.Tx) error {
		return fn(ctx, historyTx{tx, s})
	})
}

func (tx historyTx) Walk(ctx context.Context, id string, limit int) ([]storage.Commit, error) {
	tx.reads.walked = append(tx.reads.walked, id)
	return tx.Tx.Walk(ctx, id, limit)
}

func (tx historyTx) Images(ctx context.Context, kind string, pins []storage.Pin) ([]json.RawMessage, error) {
	tx.reads.images++
	return tx.Tx.Images(ctx, kind, pins)
}

func TestMaterializeOncePerCommitAndOperation(t *testing.T) {
	g := newImportGraph(t, engine.Options{})
	main, draft := g.lines(t, "Bread")
	saved := g.save(t, draft, mixEdits("Mix"), "")
	first := g.commit(t, saved.Ref, "")
	main = g.merge(t, first.Ref, main, "").Ref
	waiting := g.branch(t, main, "waiting")
	update := g.branch(t, main, "update")
	saved = g.save(t, update, mixEdits("Mix well"), "")

	reads := &historyReads{Storage: g.store}
	g.engine = g.engine.WithStorage(reads)
	check := func(commits ...string) {
		t.Helper()
		// Each tree holds one kind, so each takes exactly one Images call.
		if !slices.Equal(reads.walked, commits) || reads.images != len(commits) {
			t.Fatalf("walks %v, images %d, want one of each for %v", reads.walked, reads.images, commits)
		}
		reads.walked, reads.images = nil, 0
	}
	// The first commit's base is also its parent. At merge that same
	// commit is both the source base and the target head.
	updated := g.commit(t, saved.Ref, "")
	check(main.Head)
	moved := g.merge(t, updated.Ref, main, "")
	check(main.Head, updated.Ref.Head)
	// Rebase composes against both the old base and the new one, then
	// compares to its new parent. No uncommitted work remains.
	rebased, err := g.engine.Rebase(g.ctx, defaultActor, waiting.ID, waiting.Version, nil)
	if err != nil || rebased.Ref.Base != moved.Ref.Head || rebased.Commit != nil {
		t.Fatalf("rebase = %+v, %v", rebased, err)
	}
	check(main.Head, moved.Ref.Head)

	for range 2 {
		changes, err := g.engine.Diff(g.ctx, main.Head, main.Head)
		if err != nil || len(changes) != 0 {
			t.Fatalf("diff = %v, %v", changes, err)
		}
		check(main.Head)
	}
	other := newImportGraph(t, engine.Options{})
	if _, err := g.engine.WithStorage(other.store).Materialize(g.ctx, main.Head); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("materialize on another graph = %v, want not found", err)
	}
}
