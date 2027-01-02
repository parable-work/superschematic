// Package engine is the Go engine of the version graph (D17, D19): every
// graph operation, written once over a storage adapter (package storage)
// and the core's Go binding.
//
// The engine reads and writes canonical rows only: JSON objects keyed by
// column name, whose values are each column's canonical JSON
// (runtime/versiongraph/README.md). An adapter normalizes what its database
// returns; a typed facade, such as the one the ORM generator writes per
// graph, turns typed values into canonical rows and back. Every id the
// engine takes or returns is a UUID; it reads the canonical form (base62)
// and the hyphenated one, and returns the canonical form.
//
// Each operation runs in one transaction of the adapter. Every write takes
// an actor, recorded in the audit columns, and every write through a ref
// takes the ref's expected version and fails with ErrVersionConflict when
// the ref has moved on.
//
// A save, a commit and a merge may name the time they are written at, for
// an import of history made elsewhere (#1043): the engine holds the time to
// its import permission and to the rules of importTime and follows, and
// hands it to the adapter with each row and with the commit. A write that
// names none is at the storage's clock.
//
// A primary line (a ref with no parent) takes writes only from Merge: work
// happens on a change set, which Rebase catches up with its parent's head
// and Merge brings back. A root's release pointer names one tagged commit,
// which Release moves and Released reads. A commit is snapshotted, its full
// pin set stored, when it is tagged, released, or Options.SnapshotEvery
// commits past the nearest snapshot on its chain, and Materialize stops at
// the nearest snapshot. Sweep and RunSweeper are the graph's maintenance.
package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	versiongraph "github.com/parable-work/superschematic/runtime/versiongraph/go"
	"github.com/parable-work/superschematic/runtime/versiongraph/go/canonical"
	graph "github.com/parable-work/superschematic/runtime/versiongraph/go/descriptor"
	"github.com/parable-work/superschematic/runtime/versiongraph/go/storage"
)

// DefaultWalkCeiling is how many commits Materialize reads, walking a
// commit's parents, before it stops with ErrWalkCeiling.
const DefaultWalkCeiling = 4096

// DefaultSnapshotEvery is how many commits past the nearest snapshot on its
// chain a commit is snapshotted at, unless Options.SnapshotEvery says
// otherwise.
const DefaultSnapshotEvery = 64

// Options configure an Engine.
type Options struct {
	// SchemaEpoch is the graph's schema epoch: every commit records it, and
	// Materialize refuses a commit from a newer one.
	SchemaEpoch int64
	// Epochs are the graph's epoch steps, the core's upgrade steps: a JSON
	// array of {"epoch", "kinds"}, each epoch at most SchemaEpoch, that say
	// how a row written before each epoch reads at it. A tree of a commit
	// from an older epoch is read through every step above its epoch. Nil
	// is none: every older commit reads as it was written.
	Epochs json.RawMessage
	// WalkCeiling bounds a commit walk; 0 is DefaultWalkCeiling.
	WalkCeiling int
	// SnapshotEvery is the graph's snapshot interval
	// (@versionGraph({ snapshotEvery })); 0 is DefaultSnapshotEvery.
	SnapshotEvery int
	// ImportPermission is the permission a write that names a time needs
	// (SaveOptions.At, CommitOptions.At): the write's permissions must
	// cover it. "" is none, and then no write takes a time, whoever asks.
	ImportPermission string
	// Clock is the engine's clock, which no write's time may be after: the
	// time now, in microseconds since the Unix epoch, as the SQLite
	// adapter's clock gives it. Nil is the system clock. Give the engine
	// the clock its storage writes with, when the storage has one of its
	// own.
	Clock func() int64
}

// Engine runs one graph's operations.
type Engine struct {
	descriptor    json.RawMessage
	kinds         []kindRoles
	byName        map[string]*kindRoles
	storage       storage.Storage
	schemaEpoch   int64
	epochs        json.RawMessage
	steps         []epochStep
	walkCeiling   int
	snapshotEvery int
	// importPermission is the permission a write that names a time needs;
	// "" for none, and then no write takes a time.
	importPermission string
	// clock is the engine's clock, in microseconds since the Unix epoch.
	clock func() int64
}

// kindRoles are a kind of the descriptor: the engine reads the columns of
// its rows that hold its key, id, tombstone and version, and its
// ReleasedTable, which Release rewrites.
type kindRoles = graph.Kind

// New returns the engine of the graph descriptor describes (version 3),
// over s. The core checks the descriptor.
func New(descriptor json.RawMessage, s storage.Storage, opts Options) (*Engine, error) {
	if _, err := versiongraph.Validate(versiongraph.TreeRequest{Descriptor: descriptor, Tree: json.RawMessage(`{}`)}); err != nil {
		return nil, err
	}
	var d graph.Descriptor
	if err := json.Unmarshal(descriptor, &d); err != nil {
		return nil, fmt.Errorf("engine: read the descriptor: %w", err)
	}
	epochs, steps, err := checkEpochs(descriptor, d.Kinds, opts)
	if err != nil {
		return nil, err
	}
	e := &Engine{
		descriptor:    append(json.RawMessage(nil), descriptor...),
		kinds:         d.Kinds,
		byName:        make(map[string]*kindRoles, len(d.Kinds)),
		storage:       s,
		schemaEpoch:   opts.SchemaEpoch,
		epochs:        epochs,
		steps:         steps,
		walkCeiling:   opts.WalkCeiling,
		snapshotEvery: opts.SnapshotEvery,

		importPermission: opts.ImportPermission,
		clock:            opts.Clock,
	}
	if e.clock == nil {
		e.clock = systemClock
	}
	for i := range e.kinds {
		e.byName[e.kinds[i].Kind] = &e.kinds[i]
	}
	if e.walkCeiling <= 0 {
		e.walkCeiling = DefaultWalkCeiling
	}
	if e.snapshotEvery <= 0 {
		e.snapshotEvery = DefaultSnapshotEvery
	}
	return e, nil
}

// epochStep is one of the graph's epoch steps.
type epochStep struct {
	epoch int64
	// columns are, by kind, the classes to read a history image by when this
	// is the first step above its epoch (see stepBack).
	columns map[string]map[string]string
}

// transform is a transform of an epoch step, which has one member.
type transform struct {
	Rename *struct {
		From string `json:"from"`
		To   string `json:"to"`
	} `json:"rename,omitempty"`
	Drop *struct {
		Column string `json:"column"`
	} `json:"drop,omitempty"`
	Fill *struct {
		Column string          `json:"column"`
		Value  json.RawMessage `json:"value"`
	} `json:"fill,omitempty"`
	Map *struct {
		Column string `json:"column"`
		// Values are pairs of an old value and the new one.
		Values [][2]json.RawMessage `json:"values"`
	} `json:"map,omitempty"`
}

// checkEpochs has the core check the graph's epoch steps against the
// descriptor and the engine's epoch, and returns them, their constants in
// canonical form (see stepBack), with each step as the engine reads it.
func checkEpochs(descriptor json.RawMessage, kinds []kindRoles, opts Options) (json.RawMessage, []epochStep, error) {
	if len(opts.Epochs) == 0 {
		return json.RawMessage(`[]`), nil, nil
	}
	epochs := append(json.RawMessage(nil), opts.Epochs...)
	request := versiongraph.UpgradeRequest{Descriptor: descriptor, Epochs: epochs, From: opts.SchemaEpoch, To: opts.SchemaEpoch, Tree: json.RawMessage(`{}`)}
	if _, err := versiongraph.Upgrade(request); err != nil {
		return nil, nil, err
	}
	var steps []struct {
		Epoch int64                  `json:"epoch"`
		Kinds map[string][]transform `json:"kinds"`
	}
	err := json.Unmarshal(epochs, &steps)
	if err != nil {
		return nil, nil, fmt.Errorf("engine: read the epoch steps: %w", err)
	}
	// After the last step a row has the descriptor's columns, so the steps
	// are read from the last to the first.
	out := make([]epochStep, len(steps))
	after := make(map[string]map[string]string, len(kinds))
	for _, k := range kinds {
		after[k.Kind] = k.Columns
	}
	for i := len(steps) - 1; i >= 0; i-- {
		before := make(map[string]map[string]string, len(kinds))
		for _, k := range kinds {
			if before[k.Kind], err = stepBack(after[k.Kind], steps[i].Kinds[k.Kind]); err != nil {
				return nil, nil, fmt.Errorf("engine: epoch step %d of kind %s: %w", steps[i].Epoch, k.Kind, err)
			}
		}
		out[i] = epochStep{epoch: steps[i].Epoch, columns: before}
		after = before
	}
	if epochs, err = json.Marshal(steps); err != nil {
		return nil, nil, fmt.Errorf("engine: write the epoch steps: %w", err)
	}
	return epochs, out, nil
}

// stepBack gives each column of a row, before transforms, the class of the
// column its value is in after them: a renamed column has its new name's
// class, whatever column has its old name since, so an image has one form for
// every step above it to name (#1254). A column the transforms drop, or leave
// in one after lacks, has none. It reads each constant the transforms write, a
// fill's value or a map's new one, by the class its column has there, so a
// later step finds it in the form it finds an image's value in.
func stepBack(after map[string]string, transforms []transform) (map[string]string, error) {
	before := maps.Clone(after)
	for _, t := range slices.Backward(transforms) {
		var err error
		if t.Fill != nil {
			if t.Fill.Value, err = recordedValue(before, t.Fill.Column, t.Fill.Value); err != nil {
				return nil, err
			}
		}
		if t.Map != nil {
			for i := range t.Map.Values {
				if t.Map.Values[i][1], err = recordedValue(before, t.Map.Column, t.Map.Values[i][1]); err != nil {
					return nil, err
				}
			}
		}
		if t.Drop != nil {
			delete(before, t.Drop.Column)
		}
		if t.Rename != nil {
			if class, ok := before[t.Rename.To]; ok {
				before[t.Rename.From] = class
			} else {
				delete(before, t.Rename.From)
			}
		}
	}
	return before, nil
}

// recordedValue reads value as canonical.RecordedRow reads it in column.
func recordedValue(columns map[string]string, column string, value json.RawMessage) (json.RawMessage, error) {
	row, err := json.Marshal(map[string]json.RawMessage{column: value})
	if err != nil {
		return nil, err
	}
	if row, err = canonical.RecordedRow(columns, row); err != nil {
		return nil, err
	}
	var read map[string]json.RawMessage
	err = json.Unmarshal(row, &read)
	return read[column], err
}

// stepAbove is the index of the first epoch step above epoch, or how many
// steps there are when none is. Every step is at most the engine's epoch.
func (e *Engine) stepAbove(epoch int64) int {
	for i, step := range e.steps {
		if step.epoch > epoch {
			return i
		}
	}
	return len(e.steps)
}

// transformsBetween reports whether an epoch step lies above from and at
// most to: whether a row written at from reads differently at to.
func (e *Engine) transformsBetween(from, to int64) bool {
	return e.stepAbove(from) < e.stepAbove(to)
}

// WithStorage returns a copy of e over s.
func (e *Engine) WithStorage(s storage.Storage) *Engine {
	copied := *e
	copied.storage = s
	return &copied
}

// WithWalkCeiling returns a copy of e that walks at most n commits to read
// a commit's tree, and fails with ErrWalkCeiling past them. n <= 0 is
// DefaultWalkCeiling.
func (e *Engine) WithWalkCeiling(n int) *Engine {
	copied := *e
	copied.walkCeiling = n
	if n <= 0 {
		copied.walkCeiling = DefaultWalkCeiling
	}
	return &copied
}

// Tree is a tree of canonical rows by kind. A kind with no rows is absent.
type Tree map[string][]json.RawMessage

func (t Tree) add(kind string, row json.RawMessage) {
	t[kind] = append(t[kind], row)
}

func (t Tree) json() (json.RawMessage, error) {
	if len(t) == 0 {
		return json.RawMessage(`{}`), nil
	}
	return json.Marshal(map[string][]json.RawMessage(t))
}

func decodeTree(raw json.RawMessage) (Tree, error) {
	tree := Tree{}
	if err := json.Unmarshal(raw, &tree); err != nil {
		return nil, fmt.Errorf("engine: decode tree: %w", err)
	}
	for kind, rows := range tree {
		if len(rows) == 0 {
			delete(tree, kind)
		}
	}
	return tree, nil
}

// KindEdits are one kind's edits of a ref. Upsert writes each row as the
// ref's row of its entity, found by its entity key; a row without one is a
// new entity, whose key the database generates. Delete writes a row that
// deletes each entity, by entity key, on the ref. Unset removes the ref's
// own row of each entity, so the ref reads the entity through its base
// again.
type KindEdits struct {
	Upsert []json.RawMessage
	Delete []string
	Unset  []string
}

// Edits are a Save's edits by kind. Save applies every kind's upserts, then
// every kind's deletes, then every kind's unsets, each in descriptor order.
type Edits map[string]KindEdits

// SaveResult is a saved ref at its new version and the rows Save upserted,
// as stored, in edit order per kind.
type SaveResult struct {
	Ref   storage.Ref
	Saved Tree
}

// SaveOptions are the time a save's rows are written at, and the
// permissions the time is held to: an import of history made elsewhere
// names the time each of its writes happened.
type SaveOptions struct {
	// At is the time of every row the save writes: its updated_at, and its
	// created_at when the save creates the ref's row of the entity. A
	// date-time with an offset (RFC 3339), kept to the microsecond, digits
	// past it dropped. With "" the rows are written at the storage's clock,
	// and Permissions is not read.
	//
	// The engine refuses a time before it writes anything. With no
	// Options.ImportPermission, or with Permissions that do not cover it,
	// the write is ErrImportForbidden. A time that is not a date-time with
	// an offset, is after the engine's clock, or is more than 2^53 - 1
	// microseconds from the Unix epoch is ErrInvalidTime.
	At string
	// Permissions are the permissions the caller holds. One covers the
	// import permission when they are equal or the import permission is
	// nested under it with a dot: "recipes" covers "recipes.import", and
	// "recipesx" does not.
	Permissions []string
}

// CommitOptions are a commit's message, whether it is tagged, and the time
// it is written at.
type CommitOptions struct {
	Message string
	// Tag is set for a tagged commit, which takes the root's next sequence.
	Tag bool
	// At is the time the commit is written at, its CreatedAt, and the time
	// of every row the operation writes: the rows a merge writes onto its
	// target, and the rows an epoch boundary writes again. It is read and
	// refused as SaveOptions.At is, and it is ErrInvalidTime too when it is
	// before the time of the commit the new one is written on (the ref's
	// head, or its base when it has no commit of its own) or, for a merge,
	// before the time of the source's head. With "" the commit is at the
	// storage's clock, and Permissions is not read.
	At string
	// Permissions are the permissions the caller holds, which At is held
	// to as SaveOptions.Permissions is.
	Permissions []string
}

// CommitResult is a ref at its new version and the commit written, nil when
// there was nothing to commit.
type CommitResult struct {
	Ref    storage.Ref
	Commit *storage.Commit
}

// MergeResult is the target of a merge, or the change set a rebase moved,
// and the commit written. When Conflicts is not empty nothing was written
// and Ref is the ref as it was.
type MergeResult struct {
	Ref       storage.Ref
	Commit    *storage.Commit
	Conflicts []versiongraph.Conflict
}

// TreeResult is a tree in the core's order (rows by their order column,
// then by entity key), its content hash, and, for a composed ref, the
// problems compose found.
type TreeResult struct {
	Tree        Tree
	ContentHash string
	Findings    []versiongraph.Finding
}

// ReleasedResult is a root's release pointer and the tree of the commit it
// names.
type ReleasedResult struct {
	Release storage.Release
	TreeResult
}

// id normalizes a UUID argument to its canonical form.
func id(what, value string) (string, error) {
	quoted, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	out, err := canonical.Postgres(canonical.UUID, quoted)
	if err != nil {
		return "", fmt.Errorf("engine: %s: %w", what, err)
	}
	var s string
	err = json.Unmarshal(out, &s)
	return s, err
}

// actorID normalizes a write's actor; an empty one is ErrNoActor.
func actorID(actor string) (string, error) {
	if actor == "" {
		return "", ErrNoActor
	}
	return id("actor", actor)
}

// ids normalizes several UUID arguments in place.
func ids(pairs ...*string) error {
	for _, p := range pairs {
		normalized, err := id("id", *p)
		if err != nil {
			return err
		}
		*p = normalized
	}
	return nil
}

// covers reports whether a granted permission covers a required one: equal,
// or the required one nested under it with a dot. It is the rule the HTTP
// runtime holds a route's permissions to.
func covers(granted, required string) bool {
	return granted == required || strings.HasPrefix(required, granted+".")
}

// systemClock is the system clock, in microseconds since the Unix epoch.
func systemClock() int64 {
	return time.Now().UnixMicro()
}

// importTime is a write's time as the engine holds it: its canonical
// dateTime, to the microsecond, and its microseconds since the Unix epoch.
type importTime struct {
	at     string
	micros int64
}

// text is the time a write hands its storage with a row or a commit: the
// canonical dateTime, "" for the storage's clock.
func (t *importTime) text() string {
	if t == nil {
		return ""
	}
	return t.at
}

// importTime is the time a write names, held to the rules every write's
// time meets before its transaction begins, in this order; nil for a write
// that names none, whose permissions are not read.
//
// The engine must have an import permission and the write's permissions
// must cover it, else ErrImportForbidden, whatever the time is. The time
// must be a date-time with an offset, as the canonical dateTime rule reads
// one, else ErrInvalidTime; it is kept to the microsecond, the precision
// the adapters store, with finer digits dropped. It must not be more than
// 2^53 - 1 microseconds from the Unix epoch, which the SQLite layout cannot
// hold, nor after the engine's clock: nothing is written in the future, so
// a later write at the clock's time is never before it.
func (e *Engine) importTime(at string, permissions []string) (*importTime, error) {
	if at == "" {
		return nil, nil
	}
	required := e.importPermission
	if required == "" {
		return nil, fmt.Errorf("%w: this graph has none", ErrImportForbidden)
	}
	held := false
	for _, granted := range permissions {
		if covers(granted, required) {
			held = true
			break
		}
	}
	if !held {
		return nil, fmt.Errorf("%w: %s", ErrImportForbidden, required)
	}
	micros, err := canonical.DateTimeMicros(at)
	if err != nil {
		var refused *canonical.Error
		if errors.As(err, &refused) {
			return nil, fmt.Errorf("%w: %s", ErrInvalidTime, refused.Message)
		}
		return nil, fmt.Errorf("%w: %w", ErrInvalidTime, err)
	}
	if micros > canonical.MaxExactMicros || micros < -canonical.MaxExactMicros {
		return nil, fmt.Errorf("%w: %s is more than 2^53 - 1 microseconds from the Unix epoch", ErrInvalidTime, at)
	}
	if micros > e.clock() {
		return nil, fmt.Errorf("%w: %s is after the engine's clock", ErrInvalidTime, at)
	}
	text, err := canonical.MicrosDateTime(micros)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidTime, err)
	}
	return &importTime{at: text, micros: micros}, nil
}

// follows holds a commit's time to the commit it follows: a commit is never
// older than its parent, nor a merge's than its source's head. commit is
// the commit followed, "" for none; a time before its time is
// ErrInvalidTime, and a time equal to it is taken.
func (e *Engine) follows(ctx context.Context, tx storage.Tx, at *importTime, commit, what string) error {
	if at == nil || commit == "" {
		return nil
	}
	followed, err := tx.ReadCommit(ctx, commit)
	if err != nil {
		return err
	}
	micros, err := canonical.DateTimeMicros(followed.CreatedAt)
	if err != nil {
		return fmt.Errorf("engine: commit %s: %w", followed.ID, err)
	}
	if at.micros < micros {
		return fmt.Errorf("%w: %s is before %s, commit %s of %s", ErrInvalidTime, at.at, what, followed.ID, followed.CreatedAt)
	}
	return nil
}

func (e *Engine) kind(name string) (*kindRoles, error) {
	k, ok := e.byName[name]
	if !ok {
		return nil, fmt.Errorf("engine: unknown kind %q", name)
	}
	return k, nil
}

// operationTx belongs to a single invocation of the storage callback.
// Only immutable commits are reusable. A ref's own rows can change between
// two compositions, and the same adapter may serve another transaction.
type operationTx struct {
	storage.Tx
	materialized map[string]materialized
}

type materialized struct {
	tree Tree
	resolved
}

// transact runs fn in one transaction of the engine's storage.
func (e *Engine) transact(ctx context.Context, fn func(ctx context.Context, tx storage.Tx) error) error {
	return e.storage.Transact(ctx, func(ctx context.Context, tx storage.Tx) error {
		return fn(ctx, &operationTx{Tx: tx})
	})
}

// CreatePrimary creates a primary line of root: a ref with no parent.
func (e *Engine) CreatePrimary(ctx context.Context, actor, root, name string) (storage.Ref, error) {
	actor, err := actorID(actor)
	if err != nil {
		return storage.Ref{}, err
	}
	if err := ids(&root); err != nil {
		return storage.Ref{}, err
	}
	var ref storage.Ref
	err = e.transact(ctx, func(ctx context.Context, tx storage.Tx) error {
		ref, err = tx.CreateRef(ctx, storage.NewRef{Root: root, Name: name, Actor: actor})
		return err
	})
	return ref, err
}

// Branch creates a change set of fromRef whose base is fromRef's head.
func (e *Engine) Branch(ctx context.Context, actor, fromRef, name string) (storage.Ref, error) {
	return e.BranchAt(ctx, actor, fromRef, name, "")
}

// BranchAt creates a change set of fromRef whose base is the commit base
// names: a commit of fromRef's root, so a change set can start at an older
// commit and merge three ways against it. An empty base is fromRef's head.
// A base that does not exist is ErrNotFound; another root's is
// ErrRootMismatch.
func (e *Engine) BranchAt(ctx context.Context, actor, fromRef, name, base string) (storage.Ref, error) {
	actor, err := actorID(actor)
	if err != nil {
		return storage.Ref{}, err
	}
	if err := ids(&fromRef); err != nil {
		return storage.Ref{}, err
	}
	if base != "" {
		if err := ids(&base); err != nil {
			return storage.Ref{}, err
		}
	}
	var ref storage.Ref
	err = e.transact(ctx, func(ctx context.Context, tx storage.Tx) error {
		from, err := e.readRef(ctx, tx, fromRef, nil, false)
		if err != nil {
			return err
		}
		at := from.Head
		if base != "" {
			commit, err := tx.ReadCommit(ctx, base)
			if err != nil {
				return err
			}
			if commit.Root != from.Root {
				return ErrRootMismatch
			}
			at = commit.ID
		}
		ref, err = tx.CreateRef(ctx, storage.NewRef{Root: from.Root, Parent: from.ID, Base: at, Name: name, Actor: actor})
		return err
	})
	return ref, err
}

// Save applies edits to a change set at version. It refuses a sealed ref,
// and a primary line with ErrPrimaryMergeOnly. Its rows are written at the
// storage's clock; SaveWith names their time.
func (e *Engine) Save(ctx context.Context, actor, ref string, version int64, edits Edits) (*SaveResult, error) {
	return e.SaveWith(ctx, actor, ref, version, edits, SaveOptions{})
}

// SaveWith is Save with options: opts.At is the time of the rows it writes,
// held to opts.Permissions (see SaveOptions); without it they are written
// at the storage's clock, as Save writes them.
func (e *Engine) SaveWith(ctx context.Context, actor, ref string, version int64, edits Edits, opts SaveOptions) (*SaveResult, error) {
	actor, err := actorID(actor)
	if err != nil {
		return nil, err
	}
	if err := ids(&ref); err != nil {
		return nil, err
	}
	for name := range edits {
		if _, err := e.kind(name); err != nil {
			return nil, err
		}
	}
	named, err := e.importTime(opts.At, opts.Permissions)
	if err != nil {
		return nil, err
	}
	at := named.text()
	result := &SaveResult{Saved: Tree{}}
	err = e.transact(ctx, func(ctx context.Context, tx storage.Tx) error {
		r, err := e.readDraft(ctx, tx, ref, version)
		if err != nil {
			return err
		}
		deletes := false
		for _, k := range e.kinds {
			for _, row := range edits[k.Kind].Upsert {
				stored, err := e.writeRow(ctx, tx, k.Kind, r, row, false, actor, at)
				if err != nil {
					return err
				}
				result.Saved.add(k.Kind, stored)
			}
			deletes = deletes || len(edits[k.Kind].Delete) > 0
		}
		if err := e.checkSaved(result.Saved); err != nil {
			return err
		}
		if deletes {
			composed, _, _, err := e.compose(ctx, tx, r)
			if err != nil {
				return err
			}
			byKey, err := e.index(composed)
			if err != nil {
				return err
			}
			for _, k := range e.kinds {
				for _, key := range edits[k.Kind].Delete {
					if err := ids(&key); err != nil {
						return err
					}
					if err := e.deleteEntity(ctx, tx, r, byKey, k.Kind, key, actor, at); err != nil {
						return err
					}
				}
			}
		}
		for _, k := range e.kinds {
			for _, key := range edits[k.Kind].Unset {
				if err := ids(&key); err != nil {
					return err
				}
				removed, err := tx.RemoveRow(ctx, k.Kind, r.ID, key, actor)
				if err != nil {
					return err
				}
				if !removed {
					return fmt.Errorf("%w: no %s override of %s", ErrEntityNotFound, k.Kind, key)
				}
			}
		}
		result.Ref, err = tx.UpdateRef(ctx, storage.RefUpdate{ID: r.ID, Version: r.Version, Actor: actor})
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// Arrange puts one parent's children of kind in the order keys gives, on a
// change set at version (D137). keys are the entity keys of every live
// child of parent in the ref's tree, in the order wanted; an empty parent
// is none, the rows of the kind that have no parent. The longest run of
// children already in order keeps its order keys, and each other child
// takes a new one between its neighbors', written as the ref's row of it.
// It returns the ref at its new version and the rows written, in the order
// wanted. The kind's order is a string key: the core refuses another with
// order_not_a_key, and a list that is not exactly the parent's live
// children with invalid_arrangement. It refuses a sealed ref, and a primary
// line with ErrPrimaryMergeOnly.
func (e *Engine) Arrange(ctx context.Context, actor, ref string, version int64, kind, parent string, keys []string) (*SaveResult, error) {
	actor, err := actorID(actor)
	if err != nil {
		return nil, err
	}
	if err := ids(&ref); err != nil {
		return nil, err
	}
	if _, err := e.kind(kind); err != nil {
		return nil, err
	}
	if parent != "" {
		if err := ids(&parent); err != nil {
			return nil, err
		}
	}
	wanted := make([]string, len(keys))
	for i, key := range keys {
		if wanted[i], err = id("entity key", key); err != nil {
			return nil, err
		}
	}
	result := &SaveResult{Saved: Tree{}}
	err = e.transact(ctx, func(ctx context.Context, tx storage.Tx) error {
		r, err := e.readDraft(ctx, tx, ref, version)
		if err != nil {
			return err
		}
		composed, _, _, err := e.compose(ctx, tx, r)
		if err != nil {
			return err
		}
		composedJSON, err := composed.json()
		if err != nil {
			return err
		}
		arranged, err := versiongraph.Arrange(versiongraph.ArrangeRequest{
			Descriptor: e.descriptor, Tree: composedJSON, Kind: kind, Parent: parent, Keys: wanted,
		})
		if err != nil {
			return err
		}
		for _, row := range arranged.Rows {
			stored, err := e.writeRow(ctx, tx, kind, r, row, false, actor, "")
			if err != nil {
				return err
			}
			result.Saved.add(kind, stored)
		}
		result.Ref, err = tx.UpdateRef(ctx, storage.RefUpdate{ID: r.ID, Version: r.Version, Actor: actor})
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// OrderKeys makes count order keys that sort strictly between before and
// after, the start and the end when empty: evenly spread, each as short as
// it can be (D137). A row saved with one of them as its order reads between
// the rows that hold the bounds. The core makes them, so every language
// makes the same keys.
func OrderKeys(before, after string, count int) ([]string, error) {
	result, err := versiongraph.OrderKeys(versiongraph.OrderKeysRequest{Before: before, After: after, Count: count})
	if err != nil {
		return nil, err
	}
	return result.Keys, nil
}

// Commit composes a change set at version, diffs it against its last
// commit (or its base), writes a commit with a patch per changed entity and
// moves the ref's head. It returns ErrNothingToCommit when nothing changed,
// an *InvalidTreeError when the composed tree breaks the graph's rules, and
// ErrPrimaryMergeOnly for a primary line, whose commits Merge writes.
// opts.At is the commit's time, held to opts.Permissions (see
// CommitOptions), and never before the time of the ref's head, or of its
// base when it has no commit of its own.
func (e *Engine) Commit(ctx context.Context, actor, ref string, version int64, opts CommitOptions) (*CommitResult, error) {
	return e.commitRef(ctx, actor, ref, version, opts, false, false)
}

// Seal commits a change set at version when it has changes, and seals it:
// the ref then refuses writes. A primary line is ErrPrimaryMergeOnly.
func (e *Engine) Seal(ctx context.Context, actor, ref string, version int64) (*CommitResult, error) {
	return e.commitRef(ctx, actor, ref, version, CommitOptions{}, true, true)
}

func (e *Engine) commitRef(ctx context.Context, actor, ref string, version int64, opts CommitOptions, allowEmpty, seal bool) (*CommitResult, error) {
	actor, err := actorID(actor)
	if err != nil {
		return nil, err
	}
	if err := ids(&ref); err != nil {
		return nil, err
	}
	at, err := e.importTime(opts.At, opts.Permissions)
	if err != nil {
		return nil, err
	}
	result := &CommitResult{}
	err = e.transact(ctx, func(ctx context.Context, tx storage.Tx) error {
		r, err := e.readDraft(ctx, tx, ref, version)
		if err != nil {
			return err
		}
		if err := e.follows(ctx, tx, at, headOrBase(r), "the commit it follows"); err != nil {
			return err
		}
		result.Ref, result.Commit, err = e.commitAndMove(ctx, tx, r, opts, allowEmpty, seal, actor, at.text())
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// Merge merges source's head into target at targetVersion, against
// source's base. Without conflicts it writes the result onto target and
// commits it in the same transaction, with opts' message and tag. With
// conflicts left after resolutions it returns them and writes nothing.
// Merge is the only write a primary line takes. opts.At is the time of the
// commit and of the rows written onto target, held to opts.Permissions (see
// CommitOptions), and never before the time of target's head (or its base,
// with none) or of source's head.
func (e *Engine) Merge(ctx context.Context, actor, source, target string, targetVersion int64, resolutions []versiongraph.Resolution, opts CommitOptions) (*MergeResult, error) {
	actor, err := actorID(actor)
	if err != nil {
		return nil, err
	}
	if err := ids(&source, &target); err != nil {
		return nil, err
	}
	at, err := e.importTime(opts.At, opts.Permissions)
	if err != nil {
		return nil, err
	}
	result := &MergeResult{}
	err = e.transact(ctx, func(ctx context.Context, tx storage.Tx) error {
		t, err := e.readRef(ctx, tx, target, &targetVersion, true)
		if err != nil {
			return err
		}
		s, err := e.readRef(ctx, tx, source, nil, false)
		if err != nil {
			return err
		}
		if s.Root != t.Root {
			return ErrRootMismatch
		}
		if s.ID == t.ID {
			return ErrMergeIntoItself
		}
		if err := e.follows(ctx, tx, at, headOrBase(t), "the commit it follows"); err != nil {
			return err
		}
		if err := e.follows(ctx, tx, at, s.Head, "the head of the ref it merges"); err != nil {
			return err
		}
		conflicts, err := e.merge(ctx, tx, s, t, resolutions, actor, at.text())
		if err != nil {
			return err
		}
		if len(conflicts) > 0 {
			result.Ref, result.Conflicts = t, conflicts
			return nil
		}
		result.Ref, result.Commit, err = e.commitAndMove(ctx, tx, t, opts, true, false, actor, at.text())
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// Rebase moves a change set at version onto its parent's head. It merges
// the parent's head into the change set, with the change set's base as the
// merge base and its composed tree, uncommitted work included, as ours.
// With conflicts left after resolutions it returns them and writes nothing.
// Otherwise it writes the change set's rows so it composes to the merged
// tree over the parent's head, makes that head its base, and commits on it
// with its previous head (or, with none, its new base) as the parent, so
// its History keeps its commits. A primary line has no parent to rebase
// onto: ErrNoParent.
func (e *Engine) Rebase(ctx context.Context, actor, draft string, version int64, resolutions []versiongraph.Resolution) (*MergeResult, error) {
	actor, err := actorID(actor)
	if err != nil {
		return nil, err
	}
	if err := ids(&draft); err != nil {
		return nil, err
	}
	result := &MergeResult{}
	err = e.transact(ctx, func(ctx context.Context, tx storage.Tx) error {
		d, err := e.readRef(ctx, tx, draft, &version, true)
		if err != nil {
			return err
		}
		if d.Parent == "" {
			return ErrNoParent
		}
		parent, err := e.readRef(ctx, tx, d.Parent, nil, false)
		if err != nil {
			return err
		}
		if parent.Head == d.Base {
			// Already on the parent's head: nothing to merge.
			result.Ref, err = tx.UpdateRef(ctx, storage.RefUpdate{ID: d.ID, Version: d.Version, Actor: actor})
			return err
		}
		base, err := e.materialize(ctx, tx, d.Base)
		if err != nil {
			return err
		}
		theirs, err := e.materialize(ctx, tx, parent.Head)
		if err != nil {
			return err
		}
		ours, _, own, err := e.compose(ctx, tx, d)
		if err != nil {
			return err
		}
		merged, conflicts, err := e.coreMerge(base, ours, theirs, resolutions)
		if err != nil {
			return err
		}
		if len(conflicts) > 0 {
			result.Ref, result.Conflicts = d, conflicts
			return nil
		}
		moved := d
		moved.Base = parent.Head
		if err := e.overlay(ctx, tx, moved, theirs, merged, ours, own, actor); err != nil {
			return err
		}
		var written *storage.Commit
		commit, err := e.commit(ctx, tx, moved, CommitOptions{}, actor, headOrBase(d), "")
		switch {
		case err == nil:
			written = &commit
		case errors.Is(err, ErrNothingToCommit):
		default:
			return err
		}
		update := storage.RefUpdate{ID: d.ID, Version: d.Version, Base: parent.Head, Actor: actor}
		if written != nil {
			update.Head = written.ID
		}
		result.Commit = written
		result.Ref, err = tx.UpdateRef(ctx, update)
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// Revert writes the rows that make a change set at version compose to the
// tree of toCommit, and commits them. History is never rewritten. A primary
// line is ErrPrimaryMergeOnly: revert a change set of it and merge that.
func (e *Engine) Revert(ctx context.Context, actor, ref string, version int64, toCommit string) (*CommitResult, error) {
	actor, err := actorID(actor)
	if err != nil {
		return nil, err
	}
	if err := ids(&ref, &toCommit); err != nil {
		return nil, err
	}
	result := &CommitResult{}
	err = e.transact(ctx, func(ctx context.Context, tx storage.Tx) error {
		r, err := e.readDraft(ctx, tx, ref, version)
		if err != nil {
			return err
		}
		commit, err := tx.ReadCommit(ctx, toCommit)
		if err != nil {
			return err
		}
		if commit.Root != r.Root {
			return ErrRootMismatch
		}
		tree, err := e.materialize(ctx, tx, toCommit)
		if err != nil {
			return err
		}
		if err := e.revert(ctx, tx, r, tree, actor); err != nil {
			return err
		}
		result.Ref, result.Commit, err = e.commitAndMove(ctx, tx, r, CommitOptions{}, true, false, actor, "")
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// Release points root's release at commit, a tagged commit of root, fenced
// by the pointer's version: 0 for the root's first release. It snapshots
// the commit and writes no member rows, so a rollback is a Release to an
// earlier tagged commit, and the pointer's history is the release log. An
// untagged commit is ErrNotTagged; another root's is ErrRootMismatch.
//
// For each kind that keeps a released table (D139) it rewrites the root's
// rows there in the same transaction, from the diff between the tree of the
// commit released before and this one's: an added or changed entity is
// written with this commit and its sequence, and a deleted one removed. A
// root's first release writes the whole tree, and so does a release of the
// commit already released, which rebuilds the root's rows.
func (e *Engine) Release(ctx context.Context, actor, root, commit string, version int64) (storage.Release, error) {
	actor, err := actorID(actor)
	if err != nil {
		return storage.Release{}, err
	}
	if err := ids(&root, &commit); err != nil {
		return storage.Release{}, err
	}
	var release storage.Release
	err = e.transact(ctx, func(ctx context.Context, tx storage.Tx) error {
		c, err := tx.ReadCommit(ctx, commit)
		if err != nil {
			return err
		}
		if c.Root != root {
			return ErrRootMismatch
		}
		if c.Sequence == nil {
			return ErrNotTagged
		}
		if _, err := e.ensureSnapshot(ctx, tx, c); err != nil {
			return err
		}
		before, err := e.releasedBefore(ctx, tx, root)
		if err != nil {
			return err
		}
		if release, err = tx.WriteRelease(ctx, storage.ReleaseWrite{Root: root, Commit: c.ID, Version: version, Actor: actor}); err != nil {
			return err
		}
		return e.writeReleased(ctx, tx, before, c)
	})
	return release, err
}

// keepsReleased reports whether any kind keeps a released table.
func (e *Engine) keepsReleased() bool {
	for _, k := range e.kinds {
		if k.ReleasedTable != "" {
			return true
		}
	}
	return false
}

// releasedBefore reads the commit root's release names before a release
// moves it, "" for a root never released, when a kind keeps a released
// table; the engine reads nothing otherwise.
func (e *Engine) releasedBefore(ctx context.Context, tx storage.Tx, root string) (string, error) {
	if !e.keepsReleased() {
		return "", nil
	}
	held, err := tx.ReadRelease(ctx, root)
	switch {
	case err == nil:
		return held.Commit, nil
	case errors.Is(err, ErrNotFound):
		return "", nil
	}
	return "", err
}

// writeReleased rewrites the released tables' rows of a commit's root
// for a release that moved the root's pointer from before to commit.
func (e *Engine) writeReleased(ctx context.Context, tx storage.Tx, before string, commit storage.Commit) error {
	if !e.keepsReleased() {
		return nil
	}
	// A first release, and a release of the commit already released,
	// write the whole tree over whatever the tables hold of the root.
	replace := before == "" || before == commit.ID
	from := Tree{}
	if !replace {
		var err error
		if from, err = e.materialize(ctx, tx, before); err != nil {
			return err
		}
	}
	to, err := e.materialize(ctx, tx, commit.ID)
	if err != nil {
		return err
	}
	changes, err := e.diff(from, to)
	if err != nil {
		return err
	}
	for _, k := range e.kinds {
		if k.ReleasedTable == "" {
			continue
		}
		write := storage.ReleasedWrite{Root: commit.Root, Commit: commit.ID, Sequence: *commit.Sequence, Replace: replace}
		for _, change := range changes {
			switch {
			case change.Kind != k.Kind:
			case change.Operation == "DELETE":
				write.Delete = append(write.Delete, change.EntityKey)
			default:
				write.Upsert = append(write.Upsert, change.Row)
			}
		}
		if !replace && len(write.Delete) == 0 && len(write.Upsert) == 0 {
			continue
		}
		if err := tx.WriteReleased(ctx, k.Kind, write); err != nil {
			return err
		}
	}
	return nil
}

// Released reads root's release pointer and the tree of the commit it
// names. A root that has never been released is ErrNotFound.
func (e *Engine) Released(ctx context.Context, root string) (*ReleasedResult, error) {
	if err := ids(&root); err != nil {
		return nil, err
	}
	var result *ReleasedResult
	err := e.transact(ctx, func(ctx context.Context, tx storage.Tx) error {
		release, err := tx.ReadRelease(ctx, root)
		if err != nil {
			return err
		}
		tree, err := e.materialize(ctx, tx, release.Commit)
		if err != nil {
			return err
		}
		if tree, err = e.order(tree); err != nil {
			return err
		}
		read, err := e.treeResult(tree, nil)
		if err != nil {
			return err
		}
		result = &ReleasedResult{Release: release, TreeResult: *read}
		return nil
	})
	return result, err
}

// Materialize reads a commit's tree by walking its parents: each entity's
// nearest patch wins, and a DELETE removes it.
func (e *Engine) Materialize(ctx context.Context, commit string) (*TreeResult, error) {
	if err := ids(&commit); err != nil {
		return nil, err
	}
	var result *TreeResult
	err := e.transact(ctx, func(ctx context.Context, tx storage.Tx) error {
		tree, err := e.materialize(ctx, tx, commit)
		if err != nil {
			return err
		}
		if tree, err = e.order(tree); err != nil {
			return err
		}
		result, err = e.treeResult(tree, nil)
		return err
	})
	return result, err
}

// Compose reads a ref's tree: its base commit's tree with the ref's own
// rows laid over it.
func (e *Engine) Compose(ctx context.Context, ref string) (*TreeResult, error) {
	if err := ids(&ref); err != nil {
		return nil, err
	}
	var result *TreeResult
	err := e.transact(ctx, func(ctx context.Context, tx storage.Tx) error {
		r, err := e.readRef(ctx, tx, ref, nil, false)
		if err != nil {
			return err
		}
		tree, findings, _, err := e.compose(ctx, tx, r)
		if err != nil {
			return err
		}
		result, err = e.treeResult(tree, findings)
		return err
	})
	return result, err
}

// Diff lists the entities the trees of two commits differ on.
func (e *Engine) Diff(ctx context.Context, from, to string) ([]versiongraph.Change, error) {
	if err := ids(&from, &to); err != nil {
		return nil, err
	}
	var changes []versiongraph.Change
	err := e.transact(ctx, func(ctx context.Context, tx storage.Tx) error {
		fromTree, err := e.materialize(ctx, tx, from)
		if err != nil {
			return err
		}
		toTree, err := e.materialize(ctx, tx, to)
		if err != nil {
			return err
		}
		changes, err = e.diff(fromTree, toTree)
		return err
	})
	return changes, err
}

// History lists the commits a ref wrote, newest first.
func (e *Engine) History(ctx context.Context, ref string) ([]storage.Commit, error) {
	if err := ids(&ref); err != nil {
		return nil, err
	}
	var commits []storage.Commit
	err := e.transact(ctx, func(ctx context.Context, tx storage.Tx) error {
		r, err := e.readRef(ctx, tx, ref, nil, false)
		if err != nil {
			return err
		}
		if r.Head == "" {
			return nil
		}
		commits, err = tx.RefCommits(ctx, r.ID, r.Head, e.walkCeiling)
		return err
	})
	return commits, err
}

// EntityChange is one commit that changed an entity, what it did to it
// (Operation is ADD, UPDATE or DELETE), and the entity's row as of the
// commit, as the commit's tree holds it: Row is nil for a DELETE, and for a
// row version history no longer holds.
type EntityChange struct {
	Commit    storage.Commit
	Operation string
	Row       json.RawMessage
}

// EntityHistory lists the commits of root's primary line that changed the
// entity key of kind, newest first, each with what it did to the entity
// (D138) and, but for a DELETE, the entity's row as of the commit: the row
// version the commit's patch pins, read from history as the engine's epoch
// reads it, which is the row the commit's tree holds; an entry whose row
// version history no longer holds has none. It reads the line's commits,
// the entity's patches among them and those row versions, and no tree. A
// root with several primary lines lists each line's in the order the lines
// were created; one with none, or an entity no commit changed, lists
// nothing. It walks at most the engine's ceiling of commits a line.
func (e *Engine) EntityHistory(ctx context.Context, root, kind, key string) ([]EntityChange, error) {
	if err := ids(&root); err != nil {
		return nil, err
	}
	roles, err := e.kind(kind)
	if err != nil {
		return nil, err
	}
	key, err = id("entity key", key)
	if err != nil {
		return nil, err
	}
	var changes []EntityChange
	err = e.transact(ctx, func(ctx context.Context, tx storage.Tx) error {
		lines, err := tx.PrimaryRefs(ctx, root)
		if err != nil {
			return err
		}
		for _, line := range lines {
			if line.Head == "" {
				continue
			}
			commits, err := tx.RefCommits(ctx, line.ID, line.Head, e.walkCeiling)
			if err != nil {
				return err
			}
			commitIDs := make([]string, len(commits))
			for i, c := range commits {
				commitIDs[i] = c.ID
			}
			patches, err := tx.EntityPatches(ctx, commitIDs, kind, key)
			if err != nil {
				return err
			}
			// The row versions the patches pin, read from history: each is
			// the entity's row in its commit's tree.
			byCommit := make(map[string]storage.Patch, len(patches))
			for _, p := range patches {
				byCommit[p.Commit] = p
			}
			// The images of each commit are read by its own epoch: those with
			// the same step first above them together.
			pins := make([][]storage.Pin, len(e.steps)+1)
			for _, c := range commits {
				if p, ok := byCommit[c.ID]; ok && p.Operation != "DELETE" {
					step := e.stepAbove(c.SchemaEpoch)
					pins[step] = append(pins[step], storage.Pin{ID: p.EntityID, Version: p.EntityVersion})
				}
			}
			images := make([]map[storage.Pin]json.RawMessage, len(pins))
			for step := range pins {
				if images[step], err = e.entityImages(ctx, tx, step, roles, pins[step]); err != nil {
					return err
				}
			}
			for _, c := range commits {
				patch, ok := byCommit[c.ID]
				if !ok {
					continue
				}
				change := EntityChange{Commit: c, Operation: patch.Operation}
				// A DELETE has no row, and neither has a row version history
				// no longer holds.
				image, held := images[e.stepAbove(c.SchemaEpoch)][storage.Pin{ID: patch.EntityID, Version: patch.EntityVersion}]
				if patch.Operation != "DELETE" && held {
					if c.SchemaEpoch > e.schemaEpoch {
						return fmt.Errorf("%w: commit %s has epoch %d, this graph %d", ErrSchemaEpoch, c.ID, c.SchemaEpoch, e.schemaEpoch)
					}
					tree, err := e.upgrade(Tree{kind: {image}}, c.SchemaEpoch)
					if err != nil {
						return err
					}
					change.Row = image
					if rows := tree[kind]; len(rows) > 0 {
						change.Row = rows[0]
					}
				}
				changes = append(changes, change)
			}
		}
		return nil
	})
	return changes, err
}

// entityImages reads the row versions pins name of one kind, by pin (see
// readImages).
func (e *Engine) entityImages(ctx context.Context, tx storage.Tx, step int, roles *kindRoles, pins []storage.Pin) (map[storage.Pin]json.RawMessage, error) {
	out := make(map[storage.Pin]json.RawMessage, len(pins))
	if len(pins) == 0 {
		return out, nil
	}
	images, err := e.readImages(ctx, tx, step, roles.Kind, pins)
	if err != nil {
		return nil, err
	}
	for _, image := range images {
		r, err := e.readRow(roles, image)
		if err != nil {
			return nil, err
		}
		out[storage.Pin{ID: r.id, Version: r.version}] = image
	}
	return out, nil
}

// Discard soft-deletes a ref at version, which frees its name.
func (e *Engine) Discard(ctx context.Context, actor, ref string, version int64) error {
	actor, err := actorID(actor)
	if err != nil {
		return err
	}
	if err := ids(&ref); err != nil {
		return err
	}
	return e.transact(ctx, func(ctx context.Context, tx storage.Tx) error {
		if _, err := e.readRef(ctx, tx, ref, &version, false); err != nil {
			return err
		}
		return tx.DiscardRef(ctx, ref, version, actor)
	})
}

// readRef reads a ref. With expected set it locks the ref's row, and
// refuses a ref at another version, and with write set a sealed ref.
func (e *Engine) readRef(ctx context.Context, tx storage.Tx, id string, expected *int64, write bool) (storage.Ref, error) {
	read := tx.ReadRef
	if expected != nil {
		read = tx.LockRef
	}
	ref, err := read(ctx, id)
	if err != nil {
		return ref, err
	}
	if ref.Discarded {
		return ref, ErrNotFound
	}
	if expected != nil && ref.Version != *expected {
		return ref, ErrVersionConflict
	}
	if write && ref.Sealed {
		return ref, ErrRefSealed
	}
	return ref, nil
}

// readDraft reads a ref to write through at version: a live, unsealed
// change set. A primary line takes writes only from Merge.
func (e *Engine) readDraft(ctx context.Context, tx storage.Tx, id string, version int64) (storage.Ref, error) {
	ref, err := e.readRef(ctx, tx, id, &version, true)
	if err != nil {
		return ref, err
	}
	if ref.Parent == "" {
		return ref, ErrPrimaryMergeOnly
	}
	return ref, nil
}

// headOrBase is the commit a ref's next commit is written on: its head, or
// its base when it has no commit of its own, "" for a ref with neither.
func headOrBase(ref storage.Ref) string {
	if ref.Head != "" {
		return ref.Head
	}
	return ref.Base
}

// row is what the engine reads of one row.
type row struct {
	key       string
	id        string
	version   int64
	tombstone bool
}

func (e *Engine) readRow(kind *kindRoles, raw json.RawMessage) (row, error) {
	var columns map[string]json.RawMessage
	if err := json.Unmarshal(raw, &columns); err != nil {
		return row{}, fmt.Errorf("engine: decode %s row: %w", kind.Kind, err)
	}
	var r row
	if err := json.Unmarshal(columns[kind.Key], &r.key); err != nil {
		return row{}, fmt.Errorf("engine: %s row %s: %w", kind.Kind, kind.Key, err)
	}
	if err := json.Unmarshal(columns[kind.ID], &r.id); err != nil {
		return row{}, fmt.Errorf("engine: %s row %s: %w", kind.Kind, kind.ID, err)
	}
	if err := json.Unmarshal(columns[kind.Version], &r.version); err != nil {
		return row{}, fmt.Errorf("engine: %s row %s: %w", kind.Kind, kind.Version, err)
	}
	if raw := columns[kind.Tombstone]; len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &r.tombstone); err != nil {
			return row{}, fmt.Errorf("engine: %s row %s: %w", kind.Kind, kind.Tombstone, err)
		}
	}
	return r, nil
}

// index maps each kind's rows by entity key.
func (e *Engine) index(tree Tree) (map[string]map[string]json.RawMessage, error) {
	byKey := map[string]map[string]json.RawMessage{}
	for name, rows := range tree {
		kind, err := e.kind(name)
		if err != nil {
			return nil, err
		}
		byKey[name] = map[string]json.RawMessage{}
		for _, raw := range rows {
			r, err := e.readRow(kind, raw)
			if err != nil {
				return nil, err
			}
			byKey[name][r.key] = raw
		}
	}
	return byKey, nil
}

// ownRows reads every row a ref holds, tombstones included.
func (e *Engine) ownRows(ctx context.Context, tx storage.Tx, ref string) (Tree, error) {
	tree := Tree{}
	for _, k := range e.kinds {
		rows, err := tx.Rows(ctx, k.Kind, ref)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			tree.add(k.Kind, r)
		}
	}
	return tree, nil
}

// entity names one entity of a tree.
type entity struct{ kind, key string }

// pinSet is a commit's tree as the row versions it holds, by entity.
type pinSet map[entity]storage.SnapshotEntry

// resolved is a commit's tree as its pin set (see resolve).
type resolved struct {
	pins pinSet
	// distance is the commit's distance from the nearest snapshot on its
	// chain: 0 for a snapshotted commit, else how many commits separate
	// them, the snapshot excluded, counting a chain with no snapshot from
	// before its first commit.
	distance int
	// epoch is the commit's schema epoch, which its tree's rows are read
	// at; oldest is the oldest epoch of a commit that pinned one of them.
	// Both are the engine's epoch for the empty commit.
	epoch, oldest int64
}

// resolve reads the pin set of a commit's tree: it walks the commit's
// parents to the nearest snapshot, takes that snapshot's pins, and lays
// each nearer commit's patches over them, the nearest winning and a DELETE
// removing the entity. An empty commit is the empty set at distance 0.
func (e *Engine) resolve(ctx context.Context, tx storage.Tx, commit string) (resolved, error) {
	r := resolved{pins: pinSet{}, epoch: e.schemaEpoch, oldest: e.schemaEpoch}
	if commit == "" {
		return r, nil
	}
	chain, err := tx.Walk(ctx, commit, e.walkCeiling)
	if err != nil {
		return r, err
	}
	if len(chain) == 0 {
		return r, ErrNotFound
	}
	epochs := make(map[string]int64, len(chain))
	for _, c := range chain {
		if c.SchemaEpoch > e.schemaEpoch {
			return r, fmt.Errorf("%w: commit %s has epoch %d, this graph %d", ErrSchemaEpoch, c.ID, c.SchemaEpoch, e.schemaEpoch)
		}
		epochs[c.ID] = c.SchemaEpoch
	}
	r.epoch, r.oldest = chain[0].SchemaEpoch, chain[0].SchemaEpoch
	last := chain[len(chain)-1]
	r.distance = len(chain)
	patched := chain
	switch {
	case last.Snapshot:
		entries, err := tx.Snapshot(ctx, last.ID)
		if err != nil {
			return r, err
		}
		for _, entry := range entries {
			r.pins[entity{entry.Kind, entry.EntityKey}] = entry
		}
		if len(entries) > 0 {
			r.oldest = min(r.oldest, last.SchemaEpoch)
		}
		r.distance = len(chain) - 1
		patched = chain[:len(chain)-1]
	case last.Parent != "":
		return r, fmt.Errorf("%w: %d commits", ErrWalkCeiling, e.walkCeiling)
	}
	if len(patched) == 0 {
		return r, nil
	}
	depth := make(map[string]int, len(patched))
	patchedIDs := make([]string, len(patched))
	for i, c := range patched {
		depth[c.ID] = i
		patchedIDs[i] = c.ID
	}
	patches, err := tx.Patches(ctx, patchedIDs)
	if err != nil {
		return r, err
	}
	nearest := map[entity]storage.Patch{}
	for _, p := range patches {
		at := entity{p.Kind, p.EntityKey}
		if seen, ok := nearest[at]; !ok || depth[p.Commit] < depth[seen.Commit] {
			nearest[at] = p
		}
	}
	for _, p := range nearest {
		if p.Operation != "DELETE" {
			r.oldest = min(r.oldest, epochs[p.Commit])
		}
	}
	r.pins.apply(nearest)
	return r, nil
}

// apply lays patches over the pin set: a DELETE removes its entity, and
// any other patch pins its row version.
func (s pinSet) apply(patches map[entity]storage.Patch) {
	for at, p := range patches {
		if p.Operation == "DELETE" {
			delete(s, at)
			continue
		}
		s[at] = storage.SnapshotEntry{Kind: p.Kind, EntityKey: p.EntityKey, EntityID: p.EntityID, EntityVersion: p.EntityVersion}
	}
}

// entries lists the pin set as a snapshot's entries, ordered by kind and
// entity key.
func (s pinSet) entries() []storage.SnapshotEntry {
	out := make([]storage.SnapshotEntry, 0, len(s))
	for _, entry := range s {
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].EntityKey < out[j].EntityKey
	})
	return out
}

// readImages reads the history images of row versions of a kind that commits
// pinned with step the first above their epoch (see stepAbove): as the kind's
// rows when no step is, and else as history recorded them, each column by the
// class of the one the steps leave its value in.
func (e *Engine) readImages(ctx context.Context, tx storage.Tx, step int, kind string, pins []storage.Pin) ([]json.RawMessage, error) {
	if step == len(e.steps) {
		return tx.Images(ctx, kind, pins)
	}
	return tx.RecordedImages(ctx, kind, e.steps[step].columns[kind], pins)
}

// images reads the history image of every row version a pin set of a commit
// of epoch holds (see readImages).
func (e *Engine) images(ctx context.Context, tx storage.Tx, pins pinSet, epoch int64) (Tree, error) {
	step := e.stepAbove(epoch)
	byKind := map[string][]storage.Pin{}
	for _, entry := range pins {
		byKind[entry.Kind] = append(byKind[entry.Kind], storage.Pin{ID: entry.EntityID, Version: entry.EntityVersion})
	}
	tree := Tree{}
	for _, k := range e.kinds {
		want := byKind[k.Kind]
		if len(want) == 0 {
			continue
		}
		images, err := e.readImages(ctx, tx, step, k.Kind, want)
		if err != nil {
			return nil, err
		}
		if len(images) != len(want) {
			return nil, fmt.Errorf("%w: %d of %d %s rows", ErrHistoryMissing, len(want)-len(images), len(want), k.Kind)
		}
		for _, image := range images {
			tree.add(k.Kind, image)
		}
	}
	return tree, nil
}

// materialize reads a commit's tree: the row versions its pin set holds,
// read from history, as the engine's epoch reads them. An empty commit is
// the empty tree.
func (e *Engine) materialize(ctx context.Context, tx storage.Tx, commit string) (Tree, error) {
	tree, _, err := e.materializePins(ctx, tx, commit)
	return tree, err
}

// materializePins is materialize, with the commit's pin set (see resolve).
// A tree is read at its commit's epoch, so every row version it pins must
// have been pinned by a commit no epoch step separates from it; a commit
// written past a step without an epoch boundary is ErrSchemaEpoch. The
// tree is then read through every step above its commit's epoch.
func (e *Engine) materializePins(ctx context.Context, tx storage.Tx, commit string) (Tree, resolved, error) {
	// Borrow the tree and pins read-only. Copy on write when building a
	// child's snapshot or handing a history row to a mutating adapter.
	op, _ := tx.(*operationTx)
	if op != nil {
		if cached, ok := op.materialized[commit]; ok {
			return cached.tree, cached.resolved, nil
		}
	}
	r, err := e.resolve(ctx, tx, commit)
	if err != nil {
		return nil, r, err
	}
	if e.transformsBetween(r.oldest, r.epoch) {
		return nil, r, fmt.Errorf("%w: commit %s, of epoch %d, holds rows a commit of epoch %d pinned, with an epoch step between them", ErrSchemaEpoch, commit, r.epoch, r.oldest)
	}
	tree, err := e.images(ctx, tx, r.pins, r.epoch)
	if err != nil {
		return nil, r, err
	}
	if tree, err = e.upgrade(tree, r.epoch); err != nil {
		return nil, r, err
	}
	if op != nil && commit != "" {
		if op.materialized == nil {
			op.materialized = make(map[string]materialized)
		}
		op.materialized[commit] = materialized{tree, r}
	}
	return tree, r, nil
}

// upgrade reads a tree of rows written at epoch from as the engine's epoch
// reads them, through every epoch step between. The rows it takes are as
// history recorded them, so each is then read by its kind's columns: a
// renamed column has its new column's class, and a row the steps leave in
// another shape is ErrSchemaEpoch.
func (e *Engine) upgrade(tree Tree, from int64) (Tree, error) {
	if !e.transformsBetween(from, e.schemaEpoch) {
		return tree, nil
	}
	treeJSON, err := tree.json()
	if err != nil {
		return nil, err
	}
	result, err := versiongraph.Upgrade(versiongraph.UpgradeRequest{Descriptor: e.descriptor, Epochs: e.epochs, From: from, To: e.schemaEpoch, Tree: treeJSON})
	if err != nil {
		return nil, err
	}
	out, err := decodeTree(result.Tree)
	if err != nil {
		return nil, err
	}
	for _, k := range e.kinds {
		for i, row := range out[k.Kind] {
			if out[k.Kind][i], err = canonical.Row(k.Columns, row); err != nil {
				return nil, fmt.Errorf("%w: the epoch steps above %d leave a %s row epoch %d does not read: %w", ErrSchemaEpoch, from, k.Kind, e.schemaEpoch, err)
			}
		}
	}
	return out, nil
}

// stale reports whether rows a commit pinned, or a ref's own rows written
// since it, may read differently at the engine's epoch: the commit is from
// an older epoch with an epoch step between, or there is no commit (""),
// which bounds nothing, and the graph has an epoch step.
func (e *Engine) stale(ctx context.Context, tx storage.Tx, commit string) (bool, error) {
	if len(e.steps) == 0 {
		return false, nil
	}
	if commit == "" {
		return true, nil
	}
	c, err := tx.ReadCommit(ctx, commit)
	if err != nil {
		return false, err
	}
	return e.transformsBetween(c.SchemaEpoch, e.schemaEpoch), nil
}

// ensureSnapshot snapshots a commit that has no snapshot yet. It reports
// whether it wrote one: a commit whose tree is empty has no entries to
// write.
func (e *Engine) ensureSnapshot(ctx context.Context, tx storage.Tx, commit storage.Commit) (bool, error) {
	if commit.Snapshot {
		return false, nil
	}
	r, err := e.resolve(ctx, tx, commit.ID)
	if err != nil {
		return false, err
	}
	if len(r.pins) == 0 {
		return false, nil
	}
	return true, tx.InsertSnapshot(ctx, commit.ID, r.pins.entries())
}

// compose is core.compose(materialize(ref.base) or empty, the ref's own
// rows). It returns the composed tree, the core's findings and the own rows.
func (e *Engine) compose(ctx context.Context, tx storage.Tx, ref storage.Ref) (Tree, []versiongraph.Finding, Tree, error) {
	base, err := e.materialize(ctx, tx, ref.Base)
	if err != nil {
		return nil, nil, nil, err
	}
	own, err := e.ownRows(ctx, tx, ref.ID)
	if err != nil {
		return nil, nil, nil, err
	}
	baseJSON, err := base.json()
	if err != nil {
		return nil, nil, nil, err
	}
	ownJSON, err := own.json()
	if err != nil {
		return nil, nil, nil, err
	}
	result, err := versiongraph.Compose(versiongraph.ComposeRequest{Descriptor: e.descriptor, Base: baseJSON, Overlay: ownJSON})
	if err != nil {
		return nil, nil, nil, err
	}
	tree, err := decodeTree(result.Tree)
	if err != nil {
		return nil, nil, nil, err
	}
	return tree, result.Findings, own, nil
}

// checkSaved holds the rows a save wrote to the core's rules for a row, as
// a compose of the ref would later: an order key that is not one is the
// core's invalid_row now, and the save writes nothing, rather than a row
// that makes every later compose, arrange and commit of the ref fail. An
// entity saved twice is checked as its last row.
func (e *Engine) checkSaved(saved Tree) error {
	if len(saved) == 0 {
		return nil
	}
	byKey, err := e.index(saved)
	if err != nil {
		return err
	}
	tree := Tree{}
	for kind, rows := range byKey {
		for _, row := range rows {
			tree.add(kind, row)
		}
	}
	_, err = e.order(tree)
	return err
}

// order returns tree in the core's order: rows by their order column, then
// by entity key. A materialized tree comes out of history in no order.
func (e *Engine) order(tree Tree) (Tree, error) {
	treeJSON, err := tree.json()
	if err != nil {
		return nil, err
	}
	result, err := versiongraph.Compose(versiongraph.ComposeRequest{Descriptor: e.descriptor, Base: treeJSON, Overlay: json.RawMessage(`{}`)})
	if err != nil {
		return nil, err
	}
	return decodeTree(result.Tree)
}

func (e *Engine) contentHash(tree Tree) (string, error) {
	treeJSON, err := tree.json()
	if err != nil {
		return "", err
	}
	result, err := versiongraph.ContentHash(versiongraph.TreeRequest{Descriptor: e.descriptor, Tree: treeJSON})
	if err != nil {
		return "", err
	}
	return result.ContentHash, nil
}

func (e *Engine) treeResult(tree Tree, findings []versiongraph.Finding) (*TreeResult, error) {
	hash, err := e.contentHash(tree)
	if err != nil {
		return nil, err
	}
	return &TreeResult{Tree: tree, ContentHash: hash, Findings: findings}, nil
}

func (e *Engine) diff(from, to Tree) ([]versiongraph.Change, error) {
	fromJSON, err := from.json()
	if err != nil {
		return nil, err
	}
	toJSON, err := to.json()
	if err != nil {
		return nil, err
	}
	result, err := versiongraph.Diff(versiongraph.DiffRequest{Descriptor: e.descriptor, From: fromJSON, To: toJSON})
	if err != nil {
		return nil, err
	}
	return result.Changes, nil
}

// writeRow writes a row onto a ref as the ref's row of its entity: live, or
// with tombstone set, the row that deletes the entity on the ref. at is the
// time the write names, already checked, "" for the storage's clock, and
// then the write names none to its adapter. It returns the row as stored.
func (e *Engine) writeRow(ctx context.Context, tx storage.Tx, kind string, ref storage.Ref, row json.RawMessage, tombstone bool, actor, at string) (json.RawMessage, error) {
	return tx.UpsertRow(ctx, kind, storage.RowWrite{Ref: ref.ID, Root: ref.Root, Row: row, Tombstone: tombstone, Actor: actor, At: at})
}

// deleteEntity writes the row that deletes an entity on a ref: a copy of
// the entity's effective row, so every required column holds, with its
// tombstone set, at the time the write names (at, "" for the storage's
// clock).
func (e *Engine) deleteEntity(ctx context.Context, tx storage.Tx, ref storage.Ref, composed map[string]map[string]json.RawMessage, kind, key, actor, at string) error {
	row, ok := composed[kind][key]
	if !ok {
		return fmt.Errorf("%w: %s %s", ErrEntityNotFound, kind, key)
	}
	_, err := e.writeRow(ctx, tx, kind, ref, bytes.Clone(row), true, actor, at)
	return err
}

// commit composes the ref, diffs it against its last commit (or its base)
// and writes a commit with a patch per changed entity. It returns the new
// commit, or ErrNothingToCommit. The caller moves the ref's head.
//
// Every row version a commit pins was written at its epoch, so its tree
// reads at its epoch (see boundary). ownSince is the commit the ref's own
// rows were written since: its head, else its base, as they were before
// the operation that commits. at is the time the commit names, already
// checked, "" for the storage's clock: the commit's time, and the time of
// the rows it writes at an epoch boundary. opts' own At is not read here.
func (e *Engine) commit(ctx context.Context, tx storage.Tx, ref storage.Ref, opts CommitOptions, actor, ownSince, at string) (storage.Commit, error) {
	composed, _, own, err := e.compose(ctx, tx, ref)
	if err != nil {
		return storage.Commit{}, err
	}
	composedJSON, err := composed.json()
	if err != nil {
		return storage.Commit{}, err
	}
	validated, err := versiongraph.Validate(versiongraph.TreeRequest{Descriptor: e.descriptor, Tree: composedJSON})
	if err != nil {
		return storage.Commit{}, err
	}
	if len(validated.Findings) > 0 {
		return storage.Commit{}, &InvalidTreeError{Findings: validated.Findings}
	}
	parent := headOrBase(ref)
	previous, prior, err := e.materializePins(ctx, tx, parent)
	if err != nil {
		return storage.Commit{}, err
	}
	pins := prior.pins
	changes, err := e.diff(previous, composed)
	if err != nil {
		return storage.Commit{}, err
	}
	if len(changes) == 0 {
		return storage.Commit{}, ErrNothingToCommit
	}
	ownByKey, err := e.index(own)
	if err != nil {
		return storage.Commit{}, err
	}
	b, err := e.boundary(ctx, tx, ref, composed, parent, ownSince, actor, at)
	if err != nil {
		return storage.Commit{}, err
	}
	previousByKey, err := e.index(previous)
	if err != nil {
		return storage.Commit{}, err
	}
	patches := make([]storage.Patch, 0, len(changes))
	nearest := make(map[entity]storage.Patch, len(changes))
	for _, change := range changes {
		kind, err := e.kind(change.Kind)
		if err != nil {
			return storage.Commit{}, err
		}
		// An ADD or UPDATE pins the winning row, as written again at the
		// engine's epoch when the boundary wrote it. A DELETE pins the
		// ref's tombstone, or the entity's last committed row when a
		// removed parent took it with it.
		pinned := change.Row
		if row, ok := b.written[entity{change.Kind, change.EntityKey}]; ok {
			pinned = row
		} else if change.Operation != "DELETE" && b.baseStale {
			// A row the ref does not hold reads through from the base, of
			// an older epoch: it is written onto the ref. (A row the ref
			// holds as a tombstone leaves the entity out of its tree.)
			if _, ok := ownByKey[change.Kind][change.EntityKey]; !ok {
				if pinned, err = e.writeRow(ctx, tx, change.Kind, ref, change.Row, false, actor, at); err != nil {
					return storage.Commit{}, err
				}
			}
		}
		if change.Operation == "DELETE" {
			pinned = previousByKey[change.Kind][change.EntityKey]
			if raw, ok := ownByKey[change.Kind][change.EntityKey]; ok {
				if r, err := e.readRow(kind, raw); err == nil && r.tombstone {
					pinned = raw
				}
			}
		}
		r, err := e.readRow(kind, pinned)
		if err != nil {
			return storage.Commit{}, err
		}
		patch := storage.Patch{Kind: change.Kind, EntityKey: change.EntityKey, EntityID: r.id, EntityVersion: r.version, Operation: change.Operation}
		patches = append(patches, patch)
		nearest[entity{patch.Kind, patch.EntityKey}] = patch
	}
	hash, err := e.contentHash(composed)
	if err != nil {
		return storage.Commit{}, err
	}
	var sequence *int64
	if opts.Tag {
		next, err := tx.NextSequence(ctx, ref.Root)
		if err != nil {
			return storage.Commit{}, err
		}
		sequence = &next
	}
	written, err := tx.InsertCommit(ctx, storage.NewCommit{
		Root: ref.Root, Ref: ref.ID, Parent: parent, Message: opts.Message,
		SchemaEpoch: e.schemaEpoch, ContentHash: hash, Sequence: sequence, Actor: actor,
		// A commit that names no time names none to its adapter.
		CreatedAt: at,
	})
	if err != nil {
		return storage.Commit{}, err
	}
	if err := tx.InsertPatches(ctx, written.ID, patches); err != nil {
		return storage.Commit{}, err
	}
	// A tagged commit is snapshotted, and so is one snapshotEvery commits
	// past the nearest snapshot on its chain: its parent's pins with its
	// own patches laid over them. An epoch boundary is snapshotted with
	// the rows it wrote, so no later read walks past it.
	if b.full {
		if pins, err = e.pinsOf(b.written); err != nil {
			return storage.Commit{}, err
		}
	}
	if opts.Tag || b.full || prior.distance+1 >= e.snapshotEvery {
		if !b.full {
			pins = maps.Clone(pins)
			pins.apply(nearest)
		}
		if len(pins) > 0 {
			if err := tx.InsertSnapshot(ctx, written.ID, pins.entries()); err != nil {
				return storage.Commit{}, err
			}
			written.Snapshot = true
		}
	}
	return written, nil
}

// epochBoundary is what a commit writes so that every row version it pins
// was written at the engine's epoch.
//
// A commit's tree is read at its commit's epoch, so a commit pins only
// rows written at its epoch. The rows a commit pins are the ref's own rows
// and rows its tree reads through from its base or its last commit. When
// the ref's last commit (or its base, with none), or the commit its own
// rows were written since, is from an older epoch with an epoch step
// between, or there is none and the graph has a step, the commit is a full
// boundary: it writes every live entity of the ref's tree again onto the
// ref, as the engine's epoch reads it, pins those rows, and is
// snapshotted with them, so no read of it or a later commit walks past it
// to an older epoch. Otherwise, when only the ref's base is from such an
// epoch, each row the commit pins that reads through from the base is
// written onto the ref first.
type epochBoundary struct {
	// full is set when the commit writes every live entity again.
	full bool
	// baseStale is set when rows the ref reads through from its base are
	// from an older epoch.
	baseStale bool
	// written holds the rows a full boundary wrote, as stored.
	written map[entity]json.RawMessage
}

func (e *Engine) boundary(ctx context.Context, tx storage.Tx, ref storage.Ref, composed Tree, parent, ownSince, actor, at string) (epochBoundary, error) {
	var b epochBoundary
	if len(e.steps) == 0 {
		return b, nil
	}
	var err error
	if b.full, err = e.stale(ctx, tx, parent); err != nil {
		return b, err
	}
	if !b.full && ownSince != parent {
		if b.full, err = e.stale(ctx, tx, ownSince); err != nil {
			return b, err
		}
	}
	if !b.full {
		if ref.Base != "" {
			b.baseStale, err = e.stale(ctx, tx, ref.Base)
		}
		return b, err
	}
	// Each live entity's row, with every content column the descriptor
	// declares, as diff gives an added row.
	rows, err := e.diff(Tree{}, composed)
	if err != nil {
		return b, err
	}
	b.written = make(map[entity]json.RawMessage, len(rows))
	for _, change := range rows {
		stored, err := e.writeRow(ctx, tx, change.Kind, ref, change.Row, false, actor, at)
		if err != nil {
			return b, err
		}
		b.written[entity{change.Kind, change.EntityKey}] = stored
	}
	return b, nil
}

// pinsOf is the pin set of rows as stored, by entity.
func (e *Engine) pinsOf(rows map[entity]json.RawMessage) (pinSet, error) {
	pins := make(pinSet, len(rows))
	for at, raw := range rows {
		kind, err := e.kind(at.kind)
		if err != nil {
			return nil, err
		}
		r, err := e.readRow(kind, raw)
		if err != nil {
			return nil, err
		}
		pins[at] = storage.SnapshotEntry{Kind: at.kind, EntityKey: at.key, EntityID: r.id, EntityVersion: r.version}
	}
	return pins, nil
}

// commitAndMove commits the ref and moves its head, sealing it when asked.
// Nothing to commit is not an error when allowEmpty is set: the ref's
// version still moves and the returned commit is nil. at is the time the
// commit names, already checked, "" for the storage's clock.
func (e *Engine) commitAndMove(ctx context.Context, tx storage.Tx, ref storage.Ref, opts CommitOptions, allowEmpty, seal bool, actor, at string) (storage.Ref, *storage.Commit, error) {
	var written *storage.Commit
	commit, err := e.commit(ctx, tx, ref, opts, actor, headOrBase(ref), at)
	switch {
	case err == nil:
		written = &commit
	case allowEmpty && errors.Is(err, ErrNothingToCommit):
	default:
		return storage.Ref{}, nil, err
	}
	update := storage.RefUpdate{ID: ref.ID, Version: ref.Version, Seal: seal, Actor: actor}
	if written != nil {
		update.Head = written.ID
	}
	moved, err := tx.UpdateRef(ctx, update)
	if err != nil {
		return storage.Ref{}, nil, err
	}
	return moved, written, nil
}

// merge merges source's head into target against source's base. With no
// conflicts it writes every entity the target does not already hold as the
// merge left it: the merged row, or the row that deletes the entity, each
// at the time the merge names (at, "" for the storage's clock).
func (e *Engine) merge(ctx context.Context, tx storage.Tx, source, target storage.Ref, resolutions []versiongraph.Resolution, actor, at string) ([]versiongraph.Conflict, error) {
	base, err := e.materialize(ctx, tx, source.Base)
	if err != nil {
		return nil, err
	}
	theirs := base
	if source.Head != "" {
		if theirs, err = e.materialize(ctx, tx, source.Head); err != nil {
			return nil, err
		}
	}
	ours, _, _, err := e.compose(ctx, tx, target)
	if err != nil {
		return nil, err
	}
	result, err := e.coreMergeResult(base, ours, theirs, resolutions)
	if err != nil {
		return nil, err
	}
	if len(result.Conflicts) > 0 {
		return result.Conflicts, nil
	}
	merged, err := decodeTree(result.Merged)
	if err != nil {
		return nil, err
	}
	mergedByKey, err := e.index(merged)
	if err != nil {
		return nil, err
	}
	oursByKey, err := e.index(ours)
	if err != nil {
		return nil, err
	}
	for _, outcome := range result.Entities {
		// A result equal to ours is ours' side, a delete on both sides
		// included, so a delete from another side deletes a live entity of
		// ours.
		if outcome.Side == "ours" {
			continue
		}
		if outcome.Deleted {
			if err := e.deleteEntity(ctx, tx, target, oursByKey, outcome.Kind, outcome.EntityKey, actor, at); err != nil {
				return nil, err
			}
			continue
		}
		r, ok := mergedByKey[outcome.Kind][outcome.EntityKey]
		if !ok {
			return nil, fmt.Errorf("engine: the merge left no %s row for %s", outcome.Kind, outcome.EntityKey)
		}
		if _, err := e.writeRow(ctx, tx, outcome.Kind, target, r, false, actor, at); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

// coreMergeResult runs the core's three-way merge of three trees, with the
// resolutions' entity keys in their canonical form.
func (e *Engine) coreMergeResult(base, ours, theirs Tree, resolutions []versiongraph.Resolution) (*versiongraph.MergeResult, error) {
	resolutions = append([]versiongraph.Resolution(nil), resolutions...)
	var err error
	for i := range resolutions {
		if resolutions[i].EntityKey, err = id("resolution entity key", resolutions[i].EntityKey); err != nil {
			return nil, err
		}
	}
	request := versiongraph.MergeRequest{Descriptor: e.descriptor, Resolutions: resolutions}
	if request.Base, err = base.json(); err != nil {
		return nil, err
	}
	if request.Ours, err = ours.json(); err != nil {
		return nil, err
	}
	if request.Theirs, err = theirs.json(); err != nil {
		return nil, err
	}
	return versiongraph.Merge(request)
}

// coreMerge is coreMergeResult's merged tree, or its conflicts.
func (e *Engine) coreMerge(base, ours, theirs Tree, resolutions []versiongraph.Resolution) (Tree, []versiongraph.Conflict, error) {
	result, err := e.coreMergeResult(base, ours, theirs, resolutions)
	if err != nil {
		return nil, nil, err
	}
	if len(result.Conflicts) > 0 {
		return nil, result.Conflicts, nil
	}
	merged, err := decodeTree(result.Merged)
	return merged, nil, err
}

// overlay writes a ref's own rows so that, over the tree of its base
// (base), it composes to want. current is what the ref composes to now and
// own its rows. Each entity want holds differently from base gets the ref's
// row of it (a tombstone where want lacks it) unless the ref's row already
// gives it; every other row the ref holds is removed, so the entity reads
// through the base.
func (e *Engine) overlay(ctx context.Context, tx storage.Tx, ref storage.Ref, base, want, current, own Tree, actor string) error {
	changes, err := e.diff(base, want)
	if err != nil {
		return err
	}
	moved, err := e.diff(current, want)
	if err != nil {
		return err
	}
	differs := make(map[entity]bool, len(moved))
	for _, change := range moved {
		differs[entity{change.Kind, change.EntityKey}] = true
	}
	ownByKey, err := e.index(own)
	if err != nil {
		return err
	}
	baseByKey, err := e.index(base)
	if err != nil {
		return err
	}
	kept := make(map[entity]bool, len(changes))
	for _, change := range changes {
		at := entity{change.Kind, change.EntityKey}
		kept[at] = true
		kind, err := e.kind(change.Kind)
		if err != nil {
			return err
		}
		ownRow, hasOwn := ownByKey[change.Kind][change.EntityKey]
		tombstone := false
		if hasOwn {
			r, err := e.readRow(kind, ownRow)
			if err != nil {
				return err
			}
			tombstone = r.tombstone
		}
		if change.Operation == "DELETE" {
			if hasOwn && tombstone {
				continue
			}
			if err := e.deleteEntity(ctx, tx, ref, baseByKey, change.Kind, change.EntityKey, actor, ""); err != nil {
				return err
			}
			continue
		}
		if hasOwn && !tombstone && !differs[at] {
			continue
		}
		if _, err := e.writeRow(ctx, tx, change.Kind, ref, change.Row, false, actor, ""); err != nil {
			return err
		}
	}
	for _, k := range e.kinds {
		for key := range ownByKey[k.Kind] {
			if kept[entity{k.Kind, key}] {
				continue
			}
			if _, err := tx.RemoveRow(ctx, k.Kind, ref.ID, key, actor); err != nil {
				return err
			}
		}
	}
	return nil
}

// revert writes the rows that make the ref compose to tree: each entity
// tree holds that the ref composes differently is written from tree, and
// each entity only the ref holds is deleted on it.
func (e *Engine) revert(ctx context.Context, tx storage.Tx, ref storage.Ref, tree Tree, actor string) error {
	current, _, _, err := e.compose(ctx, tx, ref)
	if err != nil {
		return err
	}
	changes, err := e.diff(current, tree)
	if err != nil {
		return err
	}
	currentByKey, err := e.index(current)
	if err != nil {
		return err
	}
	for _, change := range changes {
		if change.Operation == "DELETE" {
			if err := e.deleteEntity(ctx, tx, ref, currentByKey, change.Kind, change.EntityKey, actor, ""); err != nil {
				return err
			}
			continue
		}
		if _, err := e.writeRow(ctx, tx, change.Kind, ref, change.Row, false, actor, ""); err != nil {
			return err
		}
	}
	return nil
}
