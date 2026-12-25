package erasure

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
)

// An approval covers the inventory whose digest it names. What is written to
// the root after that inventory was frozen is found again: once the root is
// fenced and its open writers ended, by a second listing; at the purge, under
// the locks of the rows a late one hangs on; and by verification. None of it
// is erased before an approval of a manifest that lists it (#926).

// lateItems are the objects and rows of a root its manifest does not list.
type lateItems struct {
	objects []string
	rows    []LateRows
}

func (l lateItems) empty() bool { return len(l.objects) == 0 && len(l.rows) == 0 }

func (l lateItems) String() string {
	var found []string
	if n := len(l.objects); n > 0 {
		found = append(found, fmt.Sprintf("%s:%d", StoreBucket, n))
	}
	for _, rows := range l.rows {
		found = append(found, fmt.Sprintf("db.%s:%d", rows.Table.TableName, len(rows.Keys)))
	}
	return strings.Join(found, ", ")
}

// listing is the set of keys a manifest lists, by table, and by StoreBucket
// for the objects.
type listing map[string]map[string]bool

func listedItems(chunks []ManifestChunk) (listing, error) {
	out := listing{}
	for _, ch := range chunks {
		var p DBChunkPayload // a bucket chunk has its keys only
		if ch.StoreKind != StoreDB && ch.StoreKind != StoreBucket {
			continue
		}
		if err := json.Unmarshal(ch.Payload, &p); err != nil {
			return nil, err
		}
		of := ch.StoreKind
		if ch.StoreKind == StoreDB {
			of = "db." + p.TableName
		}
		if out[of] == nil {
			out[of] = make(map[string]bool, len(p.Keys))
		}
		for _, key := range p.Keys {
			out[of][key] = true
		}
	}
	return out, nil
}

// objects and rows part keys into those the manifest lists and the others.
func (l listing) objects(keys []string) (listed, late []string) { return l.split(StoreBucket, keys) }

func (l listing) rows(table TablePlan, keys []string) (listed, late []string) {
	return l.split("db."+table.TableName, keys)
}

func (l listing) split(of string, keys []string) (listed, late []string) {
	for _, key := range keys {
		if l[of][key] {
			listed = append(listed, key)
		} else {
			late = append(late, key)
		}
	}
	return listed, late
}

// childrenOf are the tables of cfg whose rows name a row of tableName.
func childrenOf(cfg RootConfig, tableName string) []TablePlan {
	var out []TablePlan
	for _, table := range cfg.Tables {
		if len(table.Path) > 0 && table.Path[0].ParentTable == tableName {
			out = append(out, table)
		}
	}
	return out
}

// amendable reports whether a request in stage may have had its manifest
// amended, so that no approval means it waits for another.
func amendable(stage string) bool {
	return stage == StageFenced || stage == StagePurging || stage == StageVerifying
}

// amend adds late to the request's manifest and takes back its approval. The
// request stays in its stage, and so the root stays fenced.
func (e *Executor) amend(ctx context.Context, lease WorkLease, req Request, cfg RootConfig, chunks []ManifestChunk, late lateItems) (StepResult, error) {
	next := map[string]int64{}
	for _, ch := range chunks {
		next[ch.StoreKind] = max(next[ch.StoreKind], ch.ChunkSeq+1)
	}
	size, now := NormalizeChunkSize(cfg.MaxChunkSize), e.now()
	var added []ManifestChunk
	add := func(storeKind string, payload any) error {
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		seq := next[storeKind]
		next[storeKind]++
		added = append(added, ManifestChunk{
			ID: uuid.NewString(), RequestID: req.ID, StoreKind: storeKind, ChunkSeq: seq,
			Payload: raw, ChunkDigest: ChunkDigest(storeKind, seq, raw), CreatedAt: now,
		})
		return nil
	}
	sort.Strings(late.objects)
	for _, batch := range ChunkSlice(late.objects, size) {
		if err := add(StoreBucket, KeysChunkPayload{Keys: batch}); err != nil {
			return StepResult{}, err
		}
	}
	for _, rows := range late.rows {
		sort.Strings(rows.Keys)
		for _, batch := range ChunkSlice(dedupeSorted(rows.Keys), size) {
			if err := add(StoreDB, dbPayload(rows.Table, batch)); err != nil {
				return StepResult{}, err
			}
		}
	}
	digest := InventoryDigest(append(append([]ManifestChunk{}, chunks...), added...))
	diagnostic := fmt.Sprintf("written after the inventory was approved (%s): the new inventory needs an approval", late)
	amended, err := e.store.AmendManifest(ctx, lease, req.Stage, added, digest, diagnostic)
	if err != nil {
		return StepResult{}, err
	}
	return e.reapprove(ctx, amended, cfg)
}

// reapprove approves an amended manifest of a root whose approval is
// automatic, and otherwise waits for an operator to.
func (e *Executor) reapprove(ctx context.Context, req Request, cfg RootConfig) (StepResult, error) {
	if cfg.Approval != ApprovalOwnerAutomatic || req.InventoryDigest == nil {
		return StepResult{Request: req, WaitingApproval: true}, nil
	}
	approved, err := e.store.ApproveRequest(ctx, req.ID, *req.InventoryDigest, req.RequestedBy)
	if err != nil {
		return StepResult{}, err
	}
	return StepResult{Request: approved, Advanced: true}, nil
}
