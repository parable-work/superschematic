package erasure_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/parable-work/superschematic/runtime/http/go/bucket"
	"github.com/parable-work/superschematic/runtime/http/go/erasure"
	"github.com/parable-work/superschematic/runtime/http/go/memorystore"
)

// lateErasure is an erasure of one workspace, for the tests of what is
// written after its inventory was frozen.
type lateErasure struct {
	t         *testing.T
	db        *sql.DB
	bucket    bucket.Bucket
	exec      *erasure.Executor
	workspace string
	project   string
	request   string
}

func newLateErasure(t *testing.T, approval string) *lateErasure {
	t.Helper()
	db, _ := openTestPG(t)
	b := bucket.NewMemory("app-uploads")
	ms := memorystore.NewInProcess("app-cache")
	t.Cleanup(func() { _ = ms.Close() })
	workspace, project, _, _ := seedWorkspace(t, db, b, ms, "late")
	store, err := erasure.NewPostgresStore(db, erasure.PostgresTables{})
	if err != nil {
		t.Fatal(err)
	}
	return &lateErasure{
		t: t, db: db, bucket: b, workspace: workspace, project: project, request: uuid.NewString(),
		exec: erasure.NewExecutor(store, []erasure.RootConfig{workspaceRootConfig(10, approval)},
			erasure.WithObjectPurger(&erasure.BucketObjectPurger{Bucket: b}),
			erasure.WithSearchPurger(store),
			erasure.WithMemoryStorePurger(&erasure.InProcessMemoryStorePurger{Store: ms}),
		),
	}
}

func (l *lateErasure) exec1(q string, args ...any) {
	l.t.Helper()
	if _, err := l.db.Exec(q, args...); err != nil {
		l.t.Fatalf("exec %s: %v", q, err)
	}
}

func (l *lateErasure) count(q string, args ...any) int {
	l.t.Helper()
	var n int
	if err := l.db.QueryRow(q, args...).Scan(&n); err != nil {
		l.t.Fatalf("query %s: %v", q, err)
	}
	return n
}

// inventoried submits the erasure and freezes its inventory.
func (l *lateErasure) inventoried() erasure.Request {
	l.t.Helper()
	if _, _, err := l.exec.Submit(context.Background(), l.request, erasure.RootRef{RootType: "Workspace", RootID: l.workspace}, nil, nil); err != nil {
		l.t.Fatal(err)
	}
	return l.step(erasure.StageInventoried)
}

func (l *lateErasure) step(stage string) erasure.Request {
	l.t.Helper()
	res, err := l.exec.Step(context.Background(), l.request)
	if err != nil || res.Request.Stage != stage {
		l.t.Fatalf("step = (%+v, %v), want stage %s", res, err, stage)
	}
	return res.Request
}

func (l *lateErasure) approve(digest string) erasure.Request {
	l.t.Helper()
	req, err := l.exec.Approve(context.Background(), l.request, digest, nil)
	if err != nil {
		l.t.Fatalf("approve: %v", err)
	}
	return req
}

func (l *lateErasure) drain() erasure.StepResult {
	l.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := l.exec.AdvanceAll(ctx, l.request)
	if err != nil {
		l.t.Fatalf("drain: %v", err)
	}
	return res
}

// wantsApproval drains and expects the erasure to stop in stage for the
// approval of an inventory other than digest, which lists key.
func (l *lateErasure) wantsApproval(stage, digest, key string) string {
	l.t.Helper()
	req := l.drain().Request
	if req.Stage != stage || req.ApprovedAt != nil || req.ApprovedBy != nil {
		l.t.Fatalf("the drain = stage %s, approved at %v; want %s, waiting for an approval", req.Stage, req.ApprovedAt, stage)
	}
	if req.InventoryDigest == nil || *req.InventoryDigest == digest {
		l.t.Fatal("the inventory's digest did not change")
	}
	if _, err := l.exec.Approve(context.Background(), l.request, digest, nil); !errors.Is(err, erasure.ErrDigestMismatch) {
		l.t.Errorf("approving the first digest again = %v, want ErrDigestMismatch", err)
	}
	inv, err := l.exec.Inventory(context.Background(), l.request)
	if err != nil {
		l.t.Fatal(err)
	}
	listed := false
	for _, ch := range inv.Chunks {
		listed = listed || strings.Contains(string(ch.Payload), key)
	}
	if !listed {
		l.t.Errorf("the new inventory does not list %s", key)
	}
	// Another drain changes nothing while the approval is missing.
	if again := l.drain().Request; again.Stage != stage || *again.InventoryDigest != *req.InventoryDigest {
		l.t.Errorf("a drain without the approval = stage %s, digest changed %v", again.Stage, *again.InventoryDigest != *req.InventoryDigest)
	}
	return *req.InventoryDigest
}

func (l *lateErasure) deleted() {
	l.t.Helper()
	if req := l.drain().Request; req.Stage != erasure.StageDeleted {
		l.t.Fatalf("the last drain = stage %s, want deleted", req.Stage)
	}
	if n := l.count(`SELECT (SELECT count(*) FROM workspace WHERE id = $1) + (SELECT count(*) FROM project WHERE tenant_id = $1) + (SELECT count(*) FROM task WHERE tenant_id = $1) + (SELECT count(*) FROM access_entry WHERE tenant_id = $1)`, l.workspace); n != 0 {
		l.t.Errorf("%d rows name the erased workspace, want 0", n)
	}
}

// TestE2ELateRowsNeedANewApproval writes to each kind of store between the
// inventory and the fence: the drain erases nothing and asks for an approval
// of an inventory that lists what is new, and the root stays fenced.
func TestE2ELateRowsNeedANewApproval(t *testing.T) {
	for name, write := range map[string]func(l *lateErasure) string{
		"row": func(l *lateErasure) string {
			id := uuid.NewString()
			l.exec1(`INSERT INTO project (id, tenant_id, name) VALUES ($1, $2, 'late')`, id, l.workspace)
			return id
		},
		"kept row": func(l *lateErasure) string {
			id := uuid.NewString()
			l.exec1(`INSERT INTO access_entry (id, tenant_id, actor_note) VALUES ($1, $2, 'late')`, id, l.workspace)
			return id
		},
		"object": func(l *lateErasure) string {
			key := "tenants/" + l.workspace + "/files/late.pdf"
			if _, err := l.bucket.Put(context.Background(), key, bytes.NewReader([]byte("late")), bucket.PutOptions{}); err != nil {
				l.t.Fatal(err)
			}
			return key
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLateErasure(t, erasure.ApprovalRequired)
			first := *l.inventoried().InventoryDigest
			key := write(l)
			l.approve(first)

			second := l.wantsApproval(erasure.StageFenced, first, key)
			if n := l.count(`SELECT (SELECT count(*) FROM project WHERE tenant_id = $1) + (SELECT count(*) FROM task WHERE tenant_id = $1)`, l.workspace); n < 2 {
				t.Fatalf("%d rows left before the approval: the drain erased some", n)
			}
			if _, err := l.db.Exec(`INSERT INTO project (id, tenant_id, name) VALUES ($1, $2, 'refused')`, uuid.NewString(), l.workspace); !erasure.IsRootFencedError(err) {
				t.Errorf("a write while the approval is missing = %v, want root_fenced", err)
			}
			if req := l.approve(second); req.Stage != erasure.StageFenced || req.ApprovedAt == nil {
				t.Errorf("the second approval = stage %s, approved at %v; want fenced and approved", req.Stage, req.ApprovedAt)
			}
			l.deleted()
		})
	}
}

// TestE2ELateRowsAbortAndOwnerAutomatic aborts an erasure that waits for its second
// approval, and one whose owner approves by itself goes on without one.
func TestE2ELateRowsAbortAndOwnerAutomatic(t *testing.T) {
	l := newLateErasure(t, erasure.ApprovalRequired)
	first := *l.inventoried().InventoryDigest
	id := uuid.NewString()
	l.exec1(`INSERT INTO project (id, tenant_id, name) VALUES ($1, $2, 'late')`, id, l.workspace)
	l.approve(first)
	l.wantsApproval(erasure.StageFenced, first, id)
	if req, err := l.exec.Abort(context.Background(), l.request); err != nil || req.Stage != erasure.StageAborted {
		t.Fatalf("abort = (%+v, %v)", req, err)
	}
	l.exec1(`INSERT INTO project (id, tenant_id, name) VALUES ($1, $2, 'after the abort')`, uuid.NewString(), l.workspace)

	auto := newLateErasure(t, erasure.ApprovalOwnerAutomatic)
	if _, _, err := auto.exec.Submit(context.Background(), auto.request, erasure.RootRef{RootType: "Workspace", RootID: auto.workspace}, nil, nil); err != nil {
		t.Fatal(err)
	}
	approved := auto.step(erasure.StageApproved)
	auto.exec1(`INSERT INTO project (id, tenant_id, name) VALUES ($1, $2, 'late')`, uuid.NewString(), auto.workspace)
	auto.deleted()
	req, err := auto.exec.Status(context.Background(), auto.request)
	if err != nil {
		t.Fatal(err)
	}
	if *req.InventoryDigest == *approved.InventoryDigest || req.ApprovedAt == nil {
		t.Errorf("the late row was erased under the first digest, or without an approval (approved at %v)", req.ApprovedAt)
	}
}

// TestE2EDrainWaitsForOpenWriters leaves a transaction open that wrote to
// the root before the fence: the drain waits for it, and then asks for an
// approval of what it wrote.
func TestE2EDrainWaitsForOpenWriters(t *testing.T) {
	for _, level := range []sql.IsolationLevel{sql.LevelReadCommitted, sql.LevelRepeatableRead} {
		t.Run(level.String(), func(t *testing.T) {
			ctx := context.Background()
			l := newLateErasure(t, erasure.ApprovalRequired)
			writer, err := l.db.BeginTx(ctx, &sql.TxOptions{Isolation: level})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = writer.Rollback() }()
			first := *l.inventoried().InventoryDigest
			id := uuid.NewString()
			if _, err := writer.Exec(`INSERT INTO project (id, tenant_id, name) VALUES ($1, $2, 'open')`, id, l.workspace); err != nil {
				t.Fatal(err)
			}
			l.approve(first)

			for range 2 {
				if res := l.drain(); res.Request.Stage != erasure.StageFenced || !res.WaitingDrain || res.OpenWriters != 1 {
					t.Fatalf("the drain with a writer open = stage %s, waitingDrain %v, open writers %d; want fenced, true, 1", res.Request.Stage, res.WaitingDrain, res.OpenWriters)
				}
			}
			// Who writes after the fence is not waited for.
			other, err := l.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = other.Rollback() }()
			if _, err := other.Exec(`UPDATE task SET title = title`); err != nil {
				t.Fatal(err)
			}
			if err := writer.Commit(); err != nil {
				t.Fatal(err)
			}
			second := l.wantsApproval(erasure.StageFenced, first, id)
			if err := other.Rollback(); err != nil {
				t.Fatal(err)
			}
			l.approve(second)
			l.deleted()
		})
	}
}

// TestE2EPurgeKeepsRowsNobodyApproved commits a row after the drained stage
// from a transaction whose snapshot is older than the request, which no
// fence stops: the purge does not take it with its parent, whether the
// relation restricts or cascades, and asks for an approval.
func TestE2EPurgeKeepsRowsNobodyApproved(t *testing.T) {
	for _, onDelete := range []string{"RESTRICT", "CASCADE"} {
		t.Run(onDelete, func(t *testing.T) {
			l := newLateErasure(t, erasure.ApprovalRequired)
			l.exec1(`ALTER TABLE project DROP CONSTRAINT project_tenant_id_fkey, ADD FOREIGN KEY (tenant_id) REFERENCES workspace(id) ON DELETE ` + onDelete)
			writer, err := l.db.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = writer.Rollback() }()
			if _, err := writer.Exec(`SELECT 1 FROM workspace`); err != nil {
				t.Fatal(err)
			}
			first := *l.inventoried().InventoryDigest
			l.approve(first)
			l.step(erasure.StageFenced)
			l.step(erasure.StageDrained)
			id := uuid.NewString()
			if _, err := writer.Exec(`INSERT INTO project (id, tenant_id, name) VALUES ($1, $2, 'unseen')`, id, l.workspace); err != nil {
				t.Fatal(err)
			}
			if err := writer.Commit(); err != nil {
				t.Fatal(err)
			}

			second := l.wantsApproval(erasure.StagePurging, first, id)
			if n := l.count(`SELECT (SELECT count(*) FROM project WHERE id = $1) + (SELECT count(*) FROM workspace WHERE id = $2)`, id, l.workspace); n != 2 {
				t.Fatalf("%d of the late row and its workspace are left before the approval, want 2", n)
			}
			l.approve(second)
			l.deleted()
		})
	}
}

// TestE2EVerifyingAsksForWhatIsNew uploads an object after the purge, with a
// URL signed before the fence: verifying asks for an approval of it. A
// search document it finds is a copy, which goes without one.
func TestE2EVerifyingAsksForWhatIsNew(t *testing.T) {
	ctx := context.Background()
	l := newLateErasure(t, erasure.ApprovalRequired)
	first := *l.inventoried().InventoryDigest
	l.approve(first)
	l.step(erasure.StageFenced)
	l.step(erasure.StageDrained)
	l.step(erasure.StageVerifying)
	key := "tenants/" + l.workspace + "/files/uploaded-late.pdf"
	if _, err := l.bucket.Put(ctx, key, bytes.NewReader([]byte("late")), bucket.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	// One the approved inventory lists comes back: it goes again.
	listed := "tenants/" + l.workspace + "/files/doc1.pdf"
	if _, err := l.bucket.Put(ctx, listed, bytes.NewReader([]byte("again")), bucket.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	l.exec1(`INSERT INTO search_index (id, tenant_id, source_table, title) VALUES ($1, $2, 'Project', 'late')`, uuid.NewString(), l.workspace)

	second := l.wantsApproval(erasure.StageVerifying, first, key)
	page, err := l.bucket.List(ctx, bucket.ListOptions{Prefix: "tenants/" + l.workspace + "/"})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Objects) != 1 || page.Objects[0].Name != key {
		t.Errorf("objects left before the approval = %+v, want only %s", page.Objects, key)
	}
	if n := l.count(`SELECT count(*) FROM search_index WHERE tenant_id = $1`, l.workspace); n != 0 {
		t.Errorf("%d search documents left, want 0", n)
	}
	l.approve(second)
	if res := l.drain(); res.Request.Stage == erasure.StageVerifying {
		l.deleted()
	}
	if page, err = l.bucket.List(ctx, bucket.ListOptions{Prefix: "tenants/" + l.workspace + "/"}); err != nil || len(page.Objects) != 0 {
		t.Errorf("objects left at the end = (%+v, %v), want none", page.Objects, err)
	}
}
