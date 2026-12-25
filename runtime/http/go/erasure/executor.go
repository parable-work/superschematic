package erasure

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	// DefaultWorkLeaseTTL is the default generation-fenced work lease TTL.
	DefaultWorkLeaseTTL = 60 * time.Second
)

// ExecutorOption configures an Executor.
type ExecutorOption func(*Executor)

// WithExecutorHolder overrides the executor's worker holder identifier.
func WithExecutorHolder(holder string) ExecutorOption {
	return func(e *Executor) {
		if holder != "" {
			e.holder = holder
		}
	}
}

// WithWorkLeaseTTL overrides the generation-fenced work lease TTL.
func WithWorkLeaseTTL(ttl time.Duration) ExecutorOption {
	return func(e *Executor) {
		if ttl > 0 {
			e.workLeaseTTL = ttl
		}
	}
}

// WithClock overrides the executor's clock for deterministic testing.
func WithClock(now func() time.Time) ExecutorOption {
	return func(e *Executor) {
		if now != nil {
			e.now = now
		}
	}
}

// WithObjectPurger attaches a Bucket ObjectPurger.
func WithObjectPurger(p ObjectPurger) ExecutorOption {
	return func(e *Executor) { e.objects = p }
}

// WithSearchPurger attaches a SearchPurger.
func WithSearchPurger(p SearchPurger) ExecutorOption {
	return func(e *Executor) { e.search = p }
}

// WithMemoryStorePurger attaches a MemoryStorePurger.
func WithMemoryStorePurger(p MemoryStorePurger) ExecutorOption {
	return func(e *Executor) { e.memory = p }
}

// WithAfterChunkHook registers an optional hook invoked immediately after a
// manifest chunk is purged and marked purged_at (useful for crash-recovery
// tests simulating mid-purge executor termination).
func WithAfterChunkHook(fn func(chunk ManifestChunk) error) ExecutorOption {
	return func(e *Executor) { e.afterChunk = fn }
}

// StepResult describes the outcome of one executor step.
type StepResult struct {
	Request       Request
	Advanced      bool
	WaitingDrain  bool
	ActiveLeases  int64
	WaitingSettle bool
	// OpenWriters are the transactions a drain waits for: open since before
	// the fence, and writing a table of the root's.
	OpenWriters int64
	// WaitingApproval reports that what was written after the inventory was
	// frozen needs an approval of its own.
	WaitingApproval bool
}

// Executor drives the durable, crash-resumable staged cross-store erasure
// state machine (#926):
// submitted -> inventoried -> approved -> fenced -> drained -> purging -> verifying -> deleted
// with reversible abort open through fenced.
type Executor struct {
	store        DeletionStore
	roots        map[string]RootConfig
	objects      ObjectPurger
	search       SearchPurger
	memory       MemoryStorePurger
	holder       string
	workLeaseTTL time.Duration
	now          func() time.Time
	afterChunk   func(chunk ManifestChunk) error
}

// NewExecutor constructs an Executor over store for the configured roots.
func NewExecutor(store DeletionStore, roots []RootConfig, opts ...ExecutorOption) *Executor {
	host, _ := os.Hostname()
	if host == "" {
		host = "executor"
	}
	e := &Executor{
		store:        store,
		roots:        make(map[string]RootConfig, len(roots)),
		holder:       fmt.Sprintf("%s:%d", host, os.Getpid()),
		workLeaseTTL: DefaultWorkLeaseTTL,
		now:          func() time.Time { return time.Now().UTC() },
	}
	for _, r := range roots {
		e.roots[r.RootType] = r
	}
	for _, opt := range opts {
		opt(e)
	}
	return e
}

// Submit creates an erasure request idempotently by requestID. Re-submitting
// the same (requestID, root) returns the existing request; submitting a
// different requestID while root already has an active request returns
// ErrConflict.
func (e *Executor) Submit(ctx context.Context, requestID string, root RootRef, requestedBy, mediatingActor *string) (Request, bool, error) {
	if _, ok := e.roots[root.RootType]; !ok {
		return Request{}, false, fmt.Errorf("erasure: unknown root type %q", root.RootType)
	}
	if requestID == "" {
		requestID = uuid.NewString()
	}
	return e.store.SubmitRequest(ctx, requestID, root, requestedBy, mediatingActor)
}

// Status returns the current request state.
func (e *Executor) Status(ctx context.Context, requestID string) (Request, error) {
	return e.store.GetRequest(ctx, requestID)
}

// Inventory returns the frozen manifest chunks and digest for requestID.
func (e *Executor) Inventory(ctx context.Context, requestID string) (Inventory, error) {
	req, err := e.store.GetRequest(ctx, requestID)
	if err != nil {
		return Inventory{}, err
	}
	chunks, err := e.store.ListManifestChunks(ctx, requestID)
	if err != nil {
		return Inventory{}, err
	}
	if chunks == nil {
		chunks = []ManifestChunk{}
	}
	return Inventory{
		RequestID:       req.ID,
		RootType:        req.RootType,
		RootID:          req.RootID,
		Stage:           req.Stage,
		InventoryDigest: req.InventoryDigest,
		Chunks:          chunks,
	}, nil
}

// Approve approves an inventoried request strictly bound to inventoryDigest.
// It also approves a request that stopped in fenced, purging or verifying
// over what was written after its inventory was frozen.
func (e *Executor) Approve(ctx context.Context, requestID, inventoryDigest string, approvedBy *string) (Request, error) {
	return e.store.ApproveRequest(ctx, requestID, inventoryDigest, approvedBy)
}

// Abort aborts a request in submitted, inventoried, approved, or fenced stage
// and restores writes. Refuses with ErrIrreversible from drained onward.
func (e *Executor) Abort(ctx context.Context, requestID string) (Request, error) {
	return e.store.AbortRequest(ctx, requestID)
}

// Step claims a generation-fenced work lease on requestID and advances one
// logical stage of the state machine.
func (e *Executor) Step(ctx context.Context, requestID string) (StepResult, error) {
	req, err := e.store.GetRequest(ctx, requestID)
	if err != nil {
		return StepResult{}, err
	}
	if req.Stage == StageDeleted || req.Stage == StageAborted {
		return StepResult{Request: req, Advanced: false}, nil
	}
	cfg, ok := e.roots[req.RootType]
	if !ok {
		return StepResult{}, fmt.Errorf("erasure: unknown root type %q", req.RootType)
	}

	lease, err := e.store.ClaimWorkLease(ctx, requestID, e.holder, e.workLeaseTTL)
	if err != nil {
		return StepResult{}, err
	}

	// Re-read after lease claim for fresh state.
	req, err = e.store.GetRequest(ctx, requestID)
	if err != nil {
		return StepResult{}, err
	}

	if amendable(req.Stage) && req.ApprovedAt == nil {
		return e.reapprove(ctx, req, cfg)
	}

	switch req.Stage {
	case StageSubmitted:
		return e.stepInventory(ctx, lease, req, cfg)
	case StageInventoried:
		if cfg.Approval == ApprovalOwnerAutomatic && req.InventoryDigest != nil {
			approved, err := e.store.ApproveRequest(ctx, req.ID, *req.InventoryDigest, req.RequestedBy)
			if err != nil {
				return StepResult{}, err
			}
			return StepResult{Request: approved, Advanced: true}, nil
		}
		// Waiting for operator approval.
		return StepResult{Request: req, Advanced: false}, nil
	case StageApproved:
		fenced, err := e.store.TransitionStage(ctx, lease, StageApproved, StageFenced, nil, nil)
		if err != nil {
			return StepResult{}, err
		}
		return StepResult{Request: fenced, Advanced: true}, nil
	case StageFenced:
		return e.stepDrain(ctx, lease, req, cfg)
	case StageDrained:
		purging, err := e.store.TransitionStage(ctx, lease, StageDrained, StagePurging, nil, nil)
		if err != nil {
			return StepResult{}, err
		}
		return e.stepPurge(ctx, lease, purging, cfg)
	case StagePurging:
		return e.stepPurge(ctx, lease, req, cfg)
	case StageVerifying:
		return e.stepVerify(ctx, lease, req, cfg)
	default:
		return StepResult{Request: req, Advanced: false}, nil
	}
}

// AdvanceAll drives requestID through as many stages as can proceed without
// external approval or waiting on live serving leases or the root's settle
// delay. It never waits itself: call it again to go on.
func (e *Executor) AdvanceAll(ctx context.Context, requestID string) (StepResult, error) {
	var last StepResult
	for i := 0; i < 32; i++ {
		res, err := e.Step(ctx, requestID)
		if err != nil {
			return res, err
		}
		last = res
		if !res.Advanced || res.WaitingDrain || res.WaitingSettle || res.WaitingApproval {
			return last, nil
		}
		if res.Request.Stage == StageDeleted || res.Request.Stage == StageAborted || res.Request.Stage == StageInventoried {
			return last, nil
		}
	}
	return last, nil
}

func (e *Executor) stepInventory(ctx context.Context, lease WorkLease, req Request, cfg RootConfig) (StepResult, error) {
	root := RootRef{RootType: req.RootType, RootID: req.RootID}
	chunkSize := NormalizeChunkSize(cfg.MaxChunkSize)
	now := e.now()
	var chunks []ManifestChunk

	addKeyChunks := func(storeKind string, keys []string) error {
		sort.Strings(keys)
		keys = dedupeSorted(keys)
		for seq, batch := range ChunkSlice(keys, chunkSize) {
			raw, err := json.Marshal(KeysChunkPayload{Keys: batch})
			if err != nil {
				return err
			}
			chunks = append(chunks, ManifestChunk{
				ID:          uuid.NewString(),
				RequestID:   req.ID,
				StoreKind:   storeKind,
				ChunkSeq:    int64(seq),
				Payload:     raw,
				ChunkDigest: ChunkDigest(storeKind, int64(seq), raw),
				CreatedAt:   now,
			})
		}
		return nil
	}

	// 1. Bucket objects via direct prefix LIST pagination (captures unlinked pending uploads!).
	if e.objects != nil {
		prefix := bucketPrefixFor(cfg, req.RootID)
		keys, err := e.objects.ListObjects(ctx, root, prefix)
		if err != nil {
			return StepResult{}, fmt.Errorf("erasure: inventory bucket: %w", err)
		}
		if err := addKeyChunks(StoreBucket, keys); err != nil {
			return StepResult{}, err
		}
	}

	// 2. Search index entries.
	if e.search != nil {
		var searchable []string
		for _, t := range cfg.Tables {
			if t.Searchable && !t.Retain {
				searchable = append(searchable, t.TypeName)
			}
		}
		if len(searchable) > 0 {
			docIDs, err := e.search.ListSearchDocs(ctx, root, searchable)
			if err != nil {
				return StepResult{}, fmt.Errorf("erasure: inventory search: %w", err)
			}
			if err := addKeyChunks(StoreSearch, docIDs); err != nil {
				return StepResult{}, err
			}
		}
	}

	// 3. MemoryStore keys.
	if e.memory != nil {
		prefix := memoryPrefixFor(cfg, req.RootID)
		keys, err := e.memory.ListKeys(ctx, root, prefix)
		if err != nil {
			return StepResult{}, fmt.Errorf("erasure: inventory memoryStore: %w", err)
		}
		if err := addKeyChunks(StoreMemoryStore, keys); err != nil {
			return StepResult{}, err
		}
	}

	// 4. DB rows in leaf-to-root order.
	var dbSeq int64
	for _, table := range cfg.Tables {
		pks, err := e.store.SnapshotTableKeys(ctx, table, req.RootID)
		if err != nil {
			return StepResult{}, fmt.Errorf("erasure: inventory db table %s: %w", table.TableName, err)
		}
		sort.Strings(pks)
		pks = dedupeSorted(pks)
		for _, batch := range ChunkSlice(pks, chunkSize) {
			payload := dbPayload(table, batch)
			raw, err := json.Marshal(payload)
			if err != nil {
				return StepResult{}, err
			}
			chunks = append(chunks, ManifestChunk{
				ID:          uuid.NewString(),
				RequestID:   req.ID,
				StoreKind:   StoreDB,
				ChunkSeq:    dbSeq,
				Payload:     raw,
				ChunkDigest: ChunkDigest(StoreDB, dbSeq, raw),
				CreatedAt:   now,
			})
			dbSeq++
		}
	}

	if err := e.store.WriteManifestChunks(ctx, lease, chunks); err != nil {
		return StepResult{}, err
	}
	// Compute deterministic SHA-256 inventory_digest over all persisted chunks.
	persisted, err := e.store.ListManifestChunks(ctx, req.ID)
	if err != nil {
		return StepResult{}, err
	}
	digest := InventoryDigest(persisted)
	updated, err := e.store.TransitionStage(ctx, lease, StageSubmitted, StageInventoried, &digest, nil)
	if err != nil {
		return StepResult{}, err
	}
	// Auto-approve when configured as owner-automatic.
	if cfg.Approval == ApprovalOwnerAutomatic {
		approved, err := e.store.ApproveRequest(ctx, updated.ID, digest, updated.RequestedBy)
		if err != nil {
			return StepResult{}, err
		}
		return StepResult{Request: approved, Advanced: true}, nil
	}
	return StepResult{Request: updated, Advanced: true}, nil
}

func (e *Executor) stepDrain(ctx context.Context, lease WorkLease, req Request, cfg RootConfig) (StepResult, error) {
	root := RootRef{RootType: req.RootType, RootID: req.RootID}
	active, err := e.store.ReapExpiredServingLeases(ctx, root)
	if err != nil {
		return StepResult{}, err
	}
	if active > 0 {
		diag := fmt.Sprintf("waiting for %d active serving-write lease(s) to finish or expire", active)
		_ = e.store.RecordDiagnostic(ctx, lease, diag)
		fresh, err := e.store.GetRequest(ctx, req.ID)
		if err != nil {
			return StepResult{}, err
		}
		return StepResult{Request: fresh, Advanced: false, WaitingDrain: true, ActiveLeases: active}, nil
	}
	tables := make([]string, 0, len(cfg.Tables))
	for _, table := range cfg.Tables {
		tables = append(tables, table.TableName)
	}
	writers, err := e.store.AwaitFenceWriters(ctx, lease, tables)
	if err != nil {
		return StepResult{}, err
	}
	if writers > 0 {
		diag := fmt.Sprintf("waiting for %d transaction(s) that were writing when the root was fenced", writers)
		_ = e.store.RecordDiagnostic(ctx, lease, diag)
		fresh, err := e.store.GetRequest(ctx, req.ID)
		if err != nil {
			return StepResult{}, err
		}
		return StepResult{Request: fresh, Advanced: false, WaitingDrain: true, OpenWriters: writers}, nil
	}

	// Nothing of the root's is being written any more. What came between the
	// inventory and the fence is not in the manifest the digest covers.
	chunks, err := e.store.ListManifestChunks(ctx, req.ID)
	if err != nil {
		return StepResult{}, err
	}
	listed, err := listedItems(chunks)
	if err != nil {
		return StepResult{}, err
	}
	var late lateItems
	if e.objects != nil {
		keys, err := e.objects.ListObjects(ctx, root, bucketPrefixFor(cfg, req.RootID))
		if err != nil {
			return StepResult{}, fmt.Errorf("erasure: list the bucket again: %w", err)
		}
		_, late.objects = listed.objects(keys)
	}
	for _, table := range cfg.Tables {
		keys, err := e.store.SnapshotTableKeys(ctx, table, req.RootID)
		if err != nil {
			return StepResult{}, fmt.Errorf("erasure: list db table %s again: %w", table.TableName, err)
		}
		if _, keys = listed.rows(table, keys); len(keys) > 0 {
			late.rows = append(late.rows, LateRows{Table: table, Keys: keys})
		}
	}
	if !late.empty() {
		return e.amend(ctx, lease, req, cfg, chunks, late)
	}
	drained, err := e.store.TransitionStage(ctx, lease, StageFenced, StageDrained, nil, nil)
	if err != nil {
		return StepResult{}, err
	}
	return StepResult{Request: drained, Advanced: true}, nil
}

func (e *Executor) stepPurge(ctx context.Context, lease WorkLease, req Request, cfg RootConfig) (StepResult, error) {
	if stopped, err := e.purgeManifest(ctx, lease, req, cfg); err != nil || stopped != nil {
		if stopped == nil {
			stopped = &StepResult{}
		}
		return *stopped, err
	}
	verifying, err := e.store.TransitionStage(ctx, lease, StagePurging, StageVerifying, nil, nil)
	if err != nil {
		return StepResult{}, err
	}
	return StepResult{Request: verifying, Advanced: true}, nil
}

// purgeManifest purges every chunk of the approved manifest not purged yet.
// It returns a result when it stopped over rows the manifest does not list.
func (e *Executor) purgeManifest(ctx context.Context, lease WorkLease, req Request, cfg RootConfig) (*StepResult, error) {
	root := RootRef{RootType: req.RootType, RootID: req.RootID}
	chunks, err := e.store.ListManifestChunks(ctx, req.ID)
	if err != nil {
		return nil, err
	}
	// Sort strictly in purge order: bucket -> search -> memoryStore -> db,
	// the rows leaf to root. An amended manifest lists late rows after the
	// root's own chunk, so a row's place is its table's.
	type place struct {
		table  string
		retain bool
	}
	rank := make(map[place]int, len(cfg.Tables))
	for i, table := range cfg.Tables {
		if at := (place{table.TableName, table.Retain}); rank[at] == 0 {
			rank[at] = i
		}
	}
	order := make(map[string]int, len(chunks))
	for _, ch := range chunks {
		if ch.StoreKind == StoreDB {
			var p DBChunkPayload
			if err := json.Unmarshal(ch.Payload, &p); err != nil {
				return nil, err
			}
			order[ch.ID] = rank[place{p.TableName, p.Retain}]
		}
	}
	sort.SliceStable(chunks, func(i, j int) bool {
		if oi, oj := StoreOrder(chunks[i].StoreKind), StoreOrder(chunks[j].StoreKind); oi != oj {
			return oi < oj
		}
		if oi, oj := order[chunks[i].ID], order[chunks[j].ID]; oi != oj {
			return oi < oj
		}
		return chunks[i].ChunkSeq < chunks[j].ChunkSeq
	})

	for _, ch := range chunks {
		if ch.PurgedAt != nil {
			// Already purged before crash/restart: skip idempotently!
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		switch ch.StoreKind {
		case StoreBucket:
			if e.objects != nil {
				var p KeysChunkPayload
				if err := json.Unmarshal(ch.Payload, &p); err != nil {
					return nil, err
				}
				if len(p.Keys) > 0 {
					if err := e.objects.DeleteObjects(ctx, root, p.Keys); err != nil {
						return nil, fmt.Errorf("erasure: purge bucket chunk %d: %w", ch.ChunkSeq, err)
					}
				}
			}
		case StoreSearch:
			if e.search != nil {
				var p KeysChunkPayload
				if err := json.Unmarshal(ch.Payload, &p); err != nil {
					return nil, err
				}
				if len(p.Keys) > 0 {
					if err := e.search.DeleteSearchDocs(ctx, root, p.Keys); err != nil {
						return nil, fmt.Errorf("erasure: purge search chunk %d: %w", ch.ChunkSeq, err)
					}
				}
			}
		case StoreMemoryStore:
			if e.memory != nil {
				var p KeysChunkPayload
				if err := json.Unmarshal(ch.Payload, &p); err != nil {
					return nil, err
				}
				if len(p.Keys) > 0 {
					if err := e.memory.DeleteKeys(ctx, root, p.Keys); err != nil {
						return nil, fmt.Errorf("erasure: purge memoryStore chunk %d: %w", ch.ChunkSeq, err)
					}
				}
			}
		case StoreDB:
			var p DBChunkPayload
			if err := json.Unmarshal(ch.Payload, &p); err != nil {
				return nil, err
			}
			if len(p.Keys) > 0 {
				late, err := e.store.PurgeDBChunk(ctx, req.ID, p, cfg.ReferenceTables, childrenOf(cfg, p.TableName))
				if err != nil {
					return nil, fmt.Errorf("erasure: purge db chunk %d (%s): %w", ch.ChunkSeq, p.TableName, err)
				}
				if len(late) > 0 {
					res, err := e.amend(ctx, lease, req, cfg, chunks, lateItems{rows: late})
					return &res, err
				}
			}
		}
		if err := e.store.MarkChunkPurged(ctx, lease, ch.ID); err != nil {
			return nil, err
		}
		if e.afterChunk != nil {
			if err := e.afterChunk(ch); err != nil {
				return nil, err
			}
		}
	}

	return nil, nil
}

func (e *Executor) stepVerify(ctx context.Context, lease WorkLease, req Request, cfg RootConfig) (StepResult, error) {
	chunks, err := e.store.ListManifestChunks(ctx, req.ID)
	if err != nil {
		return StepResult{}, err
	}
	if slices.ContainsFunc(chunks, func(ch ManifestChunk) bool { return ch.PurgedAt == nil }) {
		// What the last verification found, approved since.
		if stopped, err := e.purgeManifest(ctx, lease, req, cfg); err != nil || stopped != nil {
			if stopped == nil {
				stopped = &StepResult{}
			}
			return *stopped, err
		}
		if err := e.store.RecordDiagnostic(ctx, lease, "purged what was approved since; scheduled re-verification"); err != nil {
			return StepResult{}, err
		}
		if req, err = e.store.GetRequest(ctx, req.ID); err != nil {
			return StepResult{}, err
		}
	}

	// The request was last updated when the purge ended, or when a
	// verification last purged stragglers: a lease claim leaves that time.
	settled := req.UpdatedAt.Add(time.Duration(cfg.SettleDelaySeconds) * time.Second)
	if e.now().Before(settled) {
		return StepResult{Request: req, Advanced: false, WaitingSettle: true}, nil
	}

	root := RootRef{RootType: req.RootType, RootID: req.RootID}
	listed, err := listedItems(chunks)
	if err != nil {
		return StepResult{}, err
	}
	var stragglers []string
	var late lateItems

	// 1. Re-verify Bucket has zero remaining objects for root.
	if e.objects != nil {
		prefix := bucketPrefixFor(cfg, req.RootID)
		rem, err := e.objects.ListObjects(ctx, root, prefix)
		if err != nil {
			return StepResult{}, err
		}
		rem, late.objects = listed.objects(rem)
		if len(rem) > 0 {
			stragglers = append(stragglers, fmt.Sprintf("bucket:%d", len(rem)))
			if err := e.objects.DeleteObjects(ctx, root, rem); err != nil {
				return StepResult{}, err
			}
		}
	}

	// 2. Re-verify Search index has zero remaining entries for root. These
	// and the memory store's keys are copies, or short-lived: any that is
	// left goes, listed or not, and the diagnostic counts them.
	if e.search != nil {
		var searchable []string
		for _, t := range cfg.Tables {
			if t.Searchable && !t.Retain {
				searchable = append(searchable, t.TypeName)
			}
		}
		if len(searchable) > 0 {
			rem, err := e.search.ListSearchDocs(ctx, root, searchable)
			if err != nil {
				return StepResult{}, err
			}
			if len(rem) > 0 {
				stragglers = append(stragglers, fmt.Sprintf("search:%d", len(rem)))
				if err := e.search.DeleteSearchDocs(ctx, root, rem); err != nil {
					return StepResult{}, err
				}
			}
		}
	}

	// 3. Re-verify MemoryStore has zero remaining keys for root.
	if e.memory != nil {
		prefix := memoryPrefixFor(cfg, req.RootID)
		rem, err := e.memory.ListKeys(ctx, root, prefix)
		if err != nil {
			return StepResult{}, err
		}
		if len(rem) > 0 {
			stragglers = append(stragglers, fmt.Sprintf("memoryStore:%d", len(rem)))
			if err := e.memory.DeleteKeys(ctx, root, rem); err != nil {
				return StepResult{}, err
			}
		}
	}

	// 4. Re-verify DB has zero remaining rows across non-retained tables.
	for _, table := range cfg.Tables {
		if table.Retain {
			continue
		}
		keys, err := e.store.SnapshotTableKeys(ctx, table, req.RootID)
		if err != nil {
			return StepResult{}, err
		}
		again, unlisted := listed.rows(table, keys)
		if len(unlisted) > 0 {
			late.rows = append(late.rows, LateRows{Table: table, Keys: unlisted})
		}
		if len(again) > 0 {
			stragglers = append(stragglers, fmt.Sprintf("db.%s:%d", table.TableName, len(again)))
			below, err := e.store.PurgeDBChunk(ctx, req.ID, dbPayload(table, again), cfg.ReferenceTables, childrenOf(cfg, table.TableName))
			if err != nil {
				return StepResult{}, err
			}
			late.rows = append(late.rows, below...)
		}
	}

	if !late.empty() {
		return e.amend(ctx, lease, req, cfg, chunks, late)
	}
	if len(stragglers) > 0 {
		diag := "verification found stragglers (" + strings.Join(stragglers, ", ") + "); purged and scheduled re-verification"
		_ = e.store.RecordDiagnostic(ctx, lease, diag)
		fresh, err := e.store.GetRequest(ctx, req.ID)
		if err != nil {
			return StepResult{}, err
		}
		return StepResult{Request: fresh, Advanced: false, WaitingSettle: true}, nil
	}

	deleted, err := e.store.TransitionStage(ctx, lease, StageVerifying, StageDeleted, nil, nil)
	if err != nil {
		return StepResult{}, err
	}
	return StepResult{Request: deleted, Advanced: true}, nil
}

// dbPayload is the manifest payload of rows of table.
func dbPayload(table TablePlan, keys []string) DBChunkPayload {
	clearCol := ""
	if table.Retain && len(table.Path) > 0 {
		clearCol = table.Path[0].Column
	}
	return DBChunkPayload{
		TypeName:      table.TypeName,
		TableName:     table.TableName,
		PKColumn:      table.PKColumn,
		Keys:          keys,
		Retain:        table.Retain,
		ClearColumn:   clearCol,
		AnonymizeCols: table.AnonymizeCols,
		DetachCols:    table.DetachCols,
		Versioned:     table.Versioned,
		HistoryTable:  table.HistoryTable,
	}
}

func bucketPrefixFor(cfg RootConfig, rootID string) string {
	if cfg.BucketPrefix != nil {
		return cfg.BucketPrefix(rootID)
	}
	if cfg.Tenant {
		return "tenants/" + rootID + "/"
	}
	return strings.ToLower(cfg.RootType) + "/" + rootID + "/"
}

func memoryPrefixFor(cfg RootConfig, rootID string) string {
	if cfg.MemoryStorePrefix != nil {
		return cfg.MemoryStorePrefix(rootID)
	}
	return rootID + ":"
}

func dedupeSorted(items []string) []string {
	if len(items) <= 1 {
		return items
	}
	out := items[:1]
	for _, s := range items[1:] {
		if s != out[len(out)-1] {
			out = append(out, s)
		}
	}
	return out
}

// ErrAbortedInFlight is returned when an operation checks for abort.
var ErrAbortedInFlight = errors.New("erasure: request was aborted")
