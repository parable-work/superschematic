package erasure_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/parable-work/superschematic/runtime/http/go/bucket"
	"github.com/parable-work/superschematic/runtime/http/go/erasure"
	"github.com/parable-work/superschematic/runtime/http/go/memorystore"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
)

func openTestPG(t *testing.T) (*sql.DB, string) {
	t.Helper()
	dsn := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run Postgres erasure E2E tests")
	}
	schemaName := "erasure_e2e_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]

	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open admin pg: %v", err)
	}
	if _, err := admin.Exec(`CREATE SCHEMA ` + schemaName); err != nil {
		_ = admin.Close()
		t.Fatalf("create schema %s: %v", schemaName, err)
	}

	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	scopedDSN := dsn + sep + "search_path=" + schemaName + ",public"
	db, err := sql.Open("pgx", scopedDSN)
	if err != nil {
		_, _ = admin.Exec(`DROP SCHEMA IF EXISTS ` + schemaName + ` CASCADE`)
		_ = admin.Close()
		t.Fatalf("open scoped pg: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Close()
		_, _ = admin.Exec(`DROP SCHEMA IF EXISTS ` + schemaName + ` CASCADE`)
		_ = admin.Close()
	})

	// Create schema tables + partial unique index + fenced-root helper + SSE01 fence triggers.
	ddl := `
CREATE TABLE workspace (
	id UUID PRIMARY KEY,
	slug TEXT NOT NULL
);

CREATE TABLE project (
	id UUID PRIMARY KEY,
	tenant_id UUID NOT NULL REFERENCES workspace(id),
	name TEXT NOT NULL
);

CREATE TABLE project_history (
	history_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	id UUID NOT NULL,
	tenant_id UUID NOT NULL,
	name TEXT NOT NULL
);

CREATE TABLE task (
	id UUID PRIMARY KEY,
	tenant_id UUID NOT NULL REFERENCES workspace(id),
	project_id UUID NOT NULL REFERENCES project(id),
	title TEXT NOT NULL
);

CREATE TABLE access_entry (
	id UUID PRIMARY KEY,
	tenant_id UUID REFERENCES workspace(id),
	actor_note TEXT
);

CREATE TABLE search_index (
	id UUID PRIMARY KEY,
	tenant_id UUID NOT NULL,
	source_table TEXT NOT NULL,
	title TEXT NOT NULL
);

CREATE TABLE erasure_request (
	id UUID PRIMARY KEY,
	root_type TEXT NOT NULL,
	root_id UUID NOT NULL,
	stage TEXT NOT NULL DEFAULT 'submitted',
	requested_by UUID,
	mediating_actor UUID,
	inventory_digest TEXT,
	approved_by UUID,
	approved_at TIMESTAMPTZ,
	lease_holder TEXT,
	lease_generation BIGINT NOT NULL DEFAULT 0,
	lease_expires_at TIMESTAMPTZ,
	diagnostic TEXT,
	fence_writers TEXT,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	aborted_at TIMESTAMPTZ,
	completed_at TIMESTAMPTZ
);

CREATE UNIQUE INDEX uq_erasure_request_active_root
	ON erasure_request (root_type, root_id)
	WHERE stage NOT IN ('aborted', 'deleted');

CREATE TABLE erasure_manifest_chunk (
	id UUID PRIMARY KEY,
	request_id UUID NOT NULL REFERENCES erasure_request(id) ON DELETE CASCADE,
	store_kind TEXT NOT NULL,
	chunk_seq BIGINT NOT NULL,
	payload JSONB NOT NULL,
	chunk_digest TEXT NOT NULL,
	purged_at TIMESTAMPTZ,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	UNIQUE (request_id, store_kind, chunk_seq)
);

CREATE TABLE serving_write_lease (
	id UUID PRIMARY KEY,
	root_type TEXT NOT NULL,
	root_id UUID NOT NULL,
	operation TEXT NOT NULL,
	holder TEXT NOT NULL,
	expires_at TIMESTAMPTZ NOT NULL,
	released_at TIMESTAMPTZ,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_serving_write_lease_root_expiry
	ON serving_write_lease (root_type, root_id, expires_at);

CREATE OR REPLACE FUNCTION erasure_is_root_fenced(p_root_type TEXT, p_root_id UUID) RETURNS BOOLEAN AS $$
BEGIN
	IF current_setting('app.erasure_bypass', true) = 'on' THEN
		RETURN FALSE;
	END IF;
	RETURN EXISTS (
		SELECT 1 FROM erasure_request
		WHERE root_type = p_root_type
		  AND root_id = p_root_id
		  AND stage IN ('fenced', 'drained', 'purging', 'verifying')
	);
END;
$$ LANGUAGE plpgsql STABLE;

CREATE OR REPLACE FUNCTION serving_write_lease_erasure_fence() RETURNS trigger AS $$
BEGIN
	IF NEW.released_at IS NULL AND erasure_is_root_fenced(NEW.root_type, NEW.root_id) THEN
		RAISE EXCEPTION 'root_fenced: % % is fenced for erasure', NEW.root_type, NEW.root_id
			USING ERRCODE = 'SSE01';
	END IF;
	RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_serving_write_lease_erasure_fence
	BEFORE INSERT OR UPDATE ON serving_write_lease
	FOR EACH ROW EXECUTE FUNCTION serving_write_lease_erasure_fence();

CREATE OR REPLACE FUNCTION project_erasure_fence() RETURNS trigger AS $$
DECLARE
	v_root_id UUID;
BEGIN
	IF TG_OP = 'DELETE' THEN
		v_root_id := OLD.tenant_id;
	ELSE
		v_root_id := NEW.tenant_id;
	END IF;
	IF v_root_id IS NOT NULL AND erasure_is_root_fenced('Workspace', v_root_id) THEN
		RAISE EXCEPTION 'root_fenced: Workspace % is fenced for erasure', v_root_id
			USING ERRCODE = 'SSE01';
	END IF;
	IF TG_OP = 'DELETE' THEN RETURN OLD; END IF;
	RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_project_erasure_fence
	BEFORE INSERT OR UPDATE OR DELETE ON project
	FOR EACH ROW EXECUTE FUNCTION project_erasure_fence();
`
	if _, err := db.Exec(ddl); err != nil {
		t.Fatalf("apply test DDL: %v", err)
	}
	return db, schemaName
}

func workspaceRootConfig(maxChunk int, approval string) erasure.RootConfig {
	return erasure.RootConfig{
		RootType:           "Workspace",
		Approval:           approval,
		SettleDelaySeconds: 0,
		Tenant:             true,
		MaxChunkSize:       maxChunk,
		Tables: []erasure.TablePlan{
			{
				TypeName:  "Task",
				TableName: "task",
				PKColumn:  "id",
				Path:      []erasure.GraphHop{{Column: "tenant_id", ParentTable: "workspace", ParentPKColumn: "id"}},
			},
			{
				TypeName:     "Project",
				TableName:    "project",
				PKColumn:     "id",
				Path:         []erasure.GraphHop{{Column: "tenant_id", ParentTable: "workspace", ParentPKColumn: "id"}},
				Versioned:    true,
				HistoryTable: "project_history",
				Searchable:   true,
			},
			{
				TypeName:      "AccessEntry",
				TableName:     "access_entry",
				PKColumn:      "id",
				Path:          []erasure.GraphHop{{Column: "tenant_id", ParentTable: "workspace", ParentPKColumn: "id"}},
				Retain:        true,
				AnonymizeCols: []string{"actor_note"},
			},
			{
				TypeName:  "Workspace",
				TableName: "workspace",
				PKColumn:  "id",
			},
		},
	}
}

func seedWorkspace(t *testing.T, db *sql.DB, b bucket.Bucket, ms *memorystore.InProcess, slug string) (wsID, projID, taskID, accessID string) {
	t.Helper()
	ctx := context.Background()
	wsID = uuid.NewString()
	projID = uuid.NewString()
	taskID = uuid.NewString()
	accessID = uuid.NewString()

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("exec %s: %v", q, err)
		}
	}
	mustExec(`INSERT INTO workspace (id, slug) VALUES ($1, $2)`, wsID, slug)
	mustExec(`INSERT INTO project (id, tenant_id, name) VALUES ($1, $2, $3)`, projID, wsID, slug+"-proj")
	mustExec(`INSERT INTO project_history (id, tenant_id, name) VALUES ($1, $2, $3)`, projID, wsID, slug+"-proj-v1")
	mustExec(`INSERT INTO task (id, tenant_id, project_id, title) VALUES ($1, $2, $3, $4)`, taskID, wsID, projID, slug+"-task")
	mustExec(`INSERT INTO access_entry (id, tenant_id, actor_note) VALUES ($1, $2, $3)`, accessID, wsID, "sensitive-"+slug)
	mustExec(`INSERT INTO search_index (id, tenant_id, source_table, title) VALUES ($1, $2, 'Project', $3)`, uuid.NewString(), wsID, slug+"-proj")

	// Seed bucket objects including an unlinked pending upload!
	for _, suffix := range []string{"files/doc1.pdf", "pending/unlinked-upload.bin", "files/doc2.pdf"} {
		if _, err := b.Put(ctx, "tenants/"+wsID+"/"+suffix, bytes.NewReader([]byte("bytes-"+slug)), bucket.PutOptions{}); err != nil {
			t.Fatalf("bucket put: %v", err)
		}
	}

	// Seed tenant-scoped MemoryStore keys.
	tc := tenancy.NewForTest(wsID, "")
	scopedMS, err := memorystore.ForTenant(ms, tc)
	if err != nil {
		t.Fatalf("memorystore.ForTenant: %v", err)
	}
	if _, err := scopedMS.Increment(ctx, memorystore.Ref{Declaration: "rate", Name: "rate:login"}, time.Hour); err != nil {
		t.Fatalf("memorystore increment: %v", err)
	}
	if _, err := scopedMS.Increment(ctx, memorystore.Ref{Declaration: "rate", Name: "rate:api"}, time.Hour); err != nil {
		t.Fatalf("memorystore increment: %v", err)
	}
	return wsID, projID, taskID, accessID
}

func TestE2EFullLifecycleLeavesSiblingUntouched(t *testing.T) {
	db, _ := openTestPG(t)
	ctx := context.Background()

	b := bucket.NewMemory("app-uploads")
	ms := memorystore.NewInProcess("app-cache")
	defer func() { _ = ms.Close() }()

	wsA, _, _, accessA := seedWorkspace(t, db, b, ms, "alpha")
	wsB, _, _, accessB := seedWorkspace(t, db, b, ms, "beta")

	store, err := erasure.NewPostgresStore(db, erasure.PostgresTables{})
	if err != nil {
		t.Fatal(err)
	}
	exec := erasure.NewExecutor(
		store,
		[]erasure.RootConfig{workspaceRootConfig(2, erasure.ApprovalRequired)},
		erasure.WithObjectPurger(&erasure.BucketObjectPurger{Bucket: b, PageSize: 2}),
		erasure.WithSearchPurger(store),
		erasure.WithMemoryStorePurger(&erasure.InProcessMemoryStorePurger{Store: ms}),
	)

	reqID := uuid.NewString()
	rootA := erasure.RootRef{RootType: "Workspace", RootID: wsA}

	// 1. Idempotent submission + conflict on different requestID.
	req, created, err := exec.Submit(ctx, reqID, rootA, nil, nil)
	if err != nil || !created || req.Stage != erasure.StageSubmitted {
		t.Fatalf("Submit 1 = (%+v, %v, %v)", req, created, err)
	}
	reqAgain, createdAgain, err := exec.Submit(ctx, reqID, rootA, nil, nil)
	if err != nil || createdAgain || reqAgain.ID != reqID {
		t.Fatalf("idempotent re-submit = (%+v, %v, %v)", reqAgain, createdAgain, err)
	}
	if _, _, err := exec.Submit(ctx, uuid.NewString(), rootA, nil, nil); !errors.Is(err, erasure.ErrConflict) {
		t.Fatalf("expected ErrConflict for different requestID on active root, got %v", err)
	}

	// 2. Step: submitted -> inventoried.
	res, err := exec.Step(ctx, reqID)
	if err != nil || res.Request.Stage != erasure.StageInventoried || res.Request.InventoryDigest == nil {
		t.Fatalf("inventory step = (%+v, %v)", res, err)
	}
	digest := *res.Request.InventoryDigest

	// 3. Approval bound strictly to inventoryDigest.
	if _, err := exec.Approve(ctx, reqID, "wrong-digest", nil); !errors.Is(err, erasure.ErrDigestMismatch) {
		t.Fatalf("expected ErrDigestMismatch, got %v", err)
	}
	approved, err := exec.Approve(ctx, reqID, digest, nil)
	if err != nil || approved.Stage != erasure.StageApproved {
		t.Fatalf("Approve = (%+v, %v)", approved, err)
	}

	// 4. Advance: approved -> fenced -> drained -> purging -> verifying -> deleted.
	finalRes, err := exec.AdvanceAll(ctx, reqID)
	if err != nil || finalRes.Request.Stage != erasure.StageDeleted || finalRes.Request.CompletedAt == nil {
		t.Fatalf("AdvanceAll = (%+v, %v)", finalRes, err)
	}

	// Verify ZERO rows remain for wsA across workspace, project, project_history, task, search_index.
	for _, check := range []struct {
		q    string
		want int
	}{
		{`SELECT COUNT(*) FROM workspace WHERE id = $1`, 0},
		{`SELECT COUNT(*) FROM project WHERE tenant_id = $1`, 0},
		{`SELECT COUNT(*) FROM project_history WHERE tenant_id = $1`, 0},
		{`SELECT COUNT(*) FROM task WHERE tenant_id = $1`, 0},
		{`SELECT COUNT(*) FROM search_index WHERE tenant_id = $1`, 0},
	} {
		var cnt int
		if err := db.QueryRowContext(ctx, check.q, wsA).Scan(&cnt); err != nil {
			t.Fatalf("query %s: %v", check.q, err)
		}
		if cnt != check.want {
			t.Errorf("wsA %s = %d, want %d", check.q, cnt, check.want)
		}
	}

	// Verify retentionExempt access_entry row for wsA was RETAINED and ANONYMIZED.
	var tenantNull, noteNull bool
	if err := db.QueryRowContext(ctx, `SELECT tenant_id IS NULL, actor_note IS NULL FROM access_entry WHERE id = $1`, accessA).Scan(&tenantNull, &noteNull); err != nil {
		t.Fatalf("check retained access_entry: %v", err)
	}
	if !tenantNull || !noteNull {
		t.Errorf("expected retained access_entry to clear tenant_id and actor_note; got tenantNull=%v noteNull=%v", tenantNull, noteNull)
	}

	// Verify ZERO bucket objects and ZERO memory-store keys for wsA.
	pageA, err := b.List(ctx, bucket.ListOptions{Prefix: "tenants/" + wsA + "/"})
	if err != nil || len(pageA.Objects) != 0 {
		t.Fatalf("expected 0 bucket objects for wsA, got %d (err=%v)", len(pageA.Objects), err)
	}
	keysA, err := ms.ListKeysWithPrefix(ctx, "app-cache@"+wsA+":")
	if err != nil || len(keysA) != 0 {
		t.Fatalf("expected 0 memorystore keys for wsA, got %v (err=%v)", keysA, err)
	}

	// Verify sibling root wsB is 100% UNTOUCHED across every store!
	for _, q := range []string{
		`SELECT COUNT(*) FROM workspace WHERE id = $1`,
		`SELECT COUNT(*) FROM project WHERE tenant_id = $1`,
		`SELECT COUNT(*) FROM project_history WHERE tenant_id = $1`,
		`SELECT COUNT(*) FROM task WHERE tenant_id = $1`,
		`SELECT COUNT(*) FROM search_index WHERE tenant_id = $1`,
	} {
		var cnt int
		if err := db.QueryRowContext(ctx, q, wsB).Scan(&cnt); err != nil || cnt != 1 {
			t.Errorf("sibling wsB %s = %d (err=%v), want 1", q, cnt, err)
		}
	}
	var noteB string
	if err := db.QueryRowContext(ctx, `SELECT actor_note FROM access_entry WHERE id = $1`, accessB).Scan(&noteB); err != nil || noteB != "sensitive-beta" {
		t.Errorf("sibling access_entry mutated: %q (err=%v)", noteB, err)
	}
	pageB, err := b.List(ctx, bucket.ListOptions{Prefix: "tenants/" + wsB + "/"})
	if err != nil || len(pageB.Objects) != 3 {
		t.Errorf("sibling wsB bucket objects = %d, want 3", len(pageB.Objects))
	}
	keysB, err := ms.ListKeysWithPrefix(ctx, "app-cache@"+wsB+":")
	if err != nil || len(keysB) != 2 {
		t.Errorf("sibling wsB memorystore keys = %d, want 2", len(keysB))
	}
}

func TestE2EInFlightUploadBlocksDrainUntilReleaseOrExpiry(t *testing.T) {
	db, _ := openTestPG(t)
	ctx := context.Background()

	b := bucket.NewMemory("app-uploads")
	ms := memorystore.NewInProcess("app-cache")
	defer func() { _ = ms.Close() }()

	wsID, _, _, _ := seedWorkspace(t, db, b, ms, "inflight")
	root := erasure.RootRef{RootType: "Workspace", RootID: wsID}

	store, err := erasure.NewPostgresStore(db, erasure.PostgresTables{})
	if err != nil {
		t.Fatal(err)
	}
	exec := erasure.NewExecutor(
		store,
		[]erasure.RootConfig{workspaceRootConfig(10, erasure.ApprovalOwnerAutomatic)},
		erasure.WithObjectPurger(&erasure.BucketObjectPurger{Bucket: b}),
		erasure.WithSearchPurger(store),
		erasure.WithMemoryStorePurger(&erasure.InProcessMemoryStorePurger{Store: ms}),
	)

	// Start an in-flight upload holding a ServingWriteGuard BEFORE fencing!
	guard, err := erasure.AcquireServingWrite(
		ctx, store, root, "attachments.beginUpload",
		erasure.WithLeaseTTL(5*time.Second),
		erasure.WithHeartbeatInterval(2*time.Second),
	)
	if err != nil {
		t.Fatalf("AcquireServingWrite before fence failed: %v", err)
	}

	reqID := uuid.NewString()
	if _, _, err := exec.Submit(ctx, reqID, root, nil, nil); err != nil {
		t.Fatal(err)
	}
	// owner-automatic: submitted -> inventoried -> approved -> fenced, then BLOCKS on drain!
	res, err := exec.AdvanceAll(ctx, reqID)
	if err != nil {
		t.Fatalf("AdvanceAll while upload in flight: %v", err)
	}
	if res.Request.Stage != erasure.StageFenced || !res.WaitingDrain || res.ActiveLeases != 1 {
		t.Fatalf("expected stage=fenced waitingDrain=true activeLeases=1, got %+v", res)
	}

	// New serving-write acquisition and direct DB writes MUST fail closed while fenced!
	if _, err := erasure.AcquireServingWrite(ctx, store, root, "attachments.beginUpload"); !errors.Is(err, erasure.ErrRootFenced) {
		t.Fatalf("expected AcquireServingWrite while fenced to fail with ErrRootFenced, got %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO project (id, tenant_id, name) VALUES ($1, $2, 'blocked')`, uuid.NewString(), wsID); !erasure.IsRootFencedError(err) {
		t.Fatalf("expected direct SQL INSERT on fenced root to raise SSE01 root_fenced, got %v", err)
	}

	// Finish the in-flight upload and release its lease -> drain now proceeds to deleted!
	if err := guard.Release(ctx); err != nil {
		t.Fatalf("guard.Release: %v", err)
	}
	finalRes, err := exec.AdvanceAll(ctx, reqID)
	if err != nil || finalRes.Request.Stage != erasure.StageDeleted {
		t.Fatalf("expected convergence to deleted after lease release, got (%+v, %v)", finalRes, err)
	}
}

func TestE2ECrashMidPurgeResumesAndConverges(t *testing.T) {
	db, _ := openTestPG(t)
	ctx := context.Background()

	b := bucket.NewMemory("app-uploads")
	ms := memorystore.NewInProcess("app-cache")
	defer func() { _ = ms.Close() }()

	wsID, _, _, _ := seedWorkspace(t, db, b, ms, "crash")
	root := erasure.RootRef{RootType: "Workspace", RootID: wsID}

	store, err := erasure.NewPostgresStore(db, erasure.PostgresTables{})
	if err != nil {
		t.Fatal(err)
	}

	// Executor 1 crashes immediately after purging the first chunk (chunk size = 1 ensures multiple chunks).
	crashErr := errors.New("simulated SIGKILL mid-purge")
	chunksDoneBeforeCrash := 0
	exec1 := erasure.NewExecutor(
		store,
		[]erasure.RootConfig{workspaceRootConfig(1, erasure.ApprovalOwnerAutomatic)},
		erasure.WithExecutorHolder("worker-1"),
		erasure.WithWorkLeaseTTL(50*time.Millisecond),
		erasure.WithObjectPurger(&erasure.BucketObjectPurger{Bucket: b}),
		erasure.WithSearchPurger(store),
		erasure.WithMemoryStorePurger(&erasure.InProcessMemoryStorePurger{Store: ms}),
		erasure.WithAfterChunkHook(func(_ erasure.ManifestChunk) error {
			chunksDoneBeforeCrash++
			if chunksDoneBeforeCrash == 2 {
				return crashErr
			}
			return nil
		}),
	)

	reqID := uuid.NewString()
	if _, _, err := exec1.Submit(ctx, reqID, root, nil, nil); err != nil {
		t.Fatal(err)
	}
	_, err = exec1.AdvanceAll(ctx, reqID)
	if !errors.Is(err, crashErr) {
		t.Fatalf("expected simulated crash error, got %v", err)
	}

	midReq, err := exec1.Status(ctx, reqID)
	if err != nil || midReq.Stage != erasure.StagePurging {
		t.Fatalf("expected stage=purging after crash, got %+v (err=%v)", midReq, err)
	}

	// Aborting during purging MUST be refused with ErrIrreversible (409)!
	if _, err := exec1.Abort(ctx, reqID); !errors.Is(err, erasure.ErrIrreversible) {
		t.Fatalf("expected ErrIrreversible when aborting in purging, got %v", err)
	}
	if status := erasure.HTTPStatusForError(erasure.ErrIrreversible); status != 409 {
		t.Fatalf("status for ErrIrreversible = %d, want 409", status)
	}

	// Wait for worker-1's short work lease to expire, then start a fresh worker-2.
	time.Sleep(80 * time.Millisecond)

	resumedChunks := 0
	exec2 := erasure.NewExecutor(
		store,
		[]erasure.RootConfig{workspaceRootConfig(1, erasure.ApprovalOwnerAutomatic)},
		erasure.WithExecutorHolder("worker-2"),
		erasure.WithObjectPurger(&erasure.BucketObjectPurger{Bucket: b}),
		erasure.WithSearchPurger(store),
		erasure.WithMemoryStorePurger(&erasure.InProcessMemoryStorePurger{Store: ms}),
		erasure.WithAfterChunkHook(func(_ erasure.ManifestChunk) error {
			resumedChunks++
			return nil
		}),
	)

	finalRes, err := exec2.AdvanceAll(ctx, reqID)
	if err != nil || finalRes.Request.Stage != erasure.StageDeleted {
		t.Fatalf("worker-2 failed to resume and converge: (%+v, %v)", finalRes, err)
	}
	inv, err := exec2.Inventory(ctx, reqID)
	if err != nil {
		t.Fatal(err)
	}
	if resumedChunks != len(inv.Chunks)-2 {
		t.Fatalf("expected worker-2 to skip 2 already-purged chunks and process %d remaining chunks, processed %d", len(inv.Chunks)-2, resumedChunks)
	}
}

func TestE2EAbortInFencedRestoresWritesAndHTTPRoutes(t *testing.T) {
	db, _ := openTestPG(t)
	ctx := context.Background()

	b := bucket.NewMemory("app-uploads")
	ms := memorystore.NewInProcess("app-cache")
	defer func() { _ = ms.Close() }()

	wsID, _, _, _ := seedWorkspace(t, db, b, ms, "abortable")
	root := erasure.RootRef{RootType: "Workspace", RootID: wsID}

	store, err := erasure.NewPostgresStore(db, erasure.PostgresTables{})
	if err != nil {
		t.Fatal(err)
	}
	exec := erasure.NewExecutor(
		store,
		[]erasure.RootConfig{workspaceRootConfig(10, erasure.ApprovalRequired)},
		erasure.WithObjectPurger(&erasure.BucketObjectPurger{Bucket: b}),
		erasure.WithSearchPurger(store),
		erasure.WithMemoryStorePurger(&erasure.InProcessMemoryStorePurger{Store: ms}),
	)

	r := chi.NewRouter()
	routes := &erasure.Routes{Executor: exec, RootType: "Workspace"}
	routes.Mount(r, "/api/erasure/workspace")
	srv := httptest.NewServer(r)
	defer srv.Close()

	reqID := uuid.NewString()
	// POST /api/erasure/workspace -> 202 Accepted
	resp, err := http.Post(srv.URL+"/api/erasure/workspace", "application/json",
		strings.NewReader(fmt.Sprintf(`{"requestId":%q,"rootId":%q}`, reqID, wsID)))
	if err != nil || resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST submit = %v (err=%v), want 202", resp, err)
	}
	_ = resp.Body.Close()

	// Step to inventoried, fetch inventory via HTTP, approve via HTTP, step to fenced.
	if _, err := exec.Step(ctx, reqID); err != nil {
		t.Fatal(err)
	}
	invResp, err := http.Get(srv.URL + "/api/erasure/workspace/" + reqID + "/inventory")
	if err != nil || invResp.StatusCode != http.StatusOK {
		t.Fatalf("GET inventory = %v (err=%v)", invResp, err)
	}
	var inv erasure.Inventory
	if err := json.NewDecoder(invResp.Body).Decode(&inv); err != nil {
		t.Fatal(err)
	}
	_ = invResp.Body.Close()

	appResp, err := http.Post(srv.URL+"/api/erasure/workspace/"+reqID+"/approve", "application/json",
		strings.NewReader(fmt.Sprintf(`{"inventoryDigest":%q}`, *inv.InventoryDigest)))
	if err != nil || appResp.StatusCode != http.StatusOK {
		t.Fatalf("POST approve = %v (err=%v)", appResp, err)
	}
	_ = appResp.Body.Close()

	// Step once to enter fenced.
	fencedRes, err := exec.Step(ctx, reqID)
	if err != nil || fencedRes.Request.Stage != erasure.StageFenced {
		t.Fatalf("expected fenced, got %+v (err=%v)", fencedRes, err)
	}

	// Confirm writes are refused while fenced.
	if _, err := db.ExecContext(ctx, `INSERT INTO project (id, tenant_id, name) VALUES ($1, $2, 'blocked')`, uuid.NewString(), wsID); !erasure.IsRootFencedError(err) {
		t.Fatalf("expected root_fenced while fenced, got %v", err)
	}

	// POST abort during fenced -> 200 aborted, restores normal writes immediately!
	abortResp, err := http.Post(srv.URL+"/api/erasure/workspace/"+reqID+"/abort", "application/json", nil)
	if err != nil || abortResp.StatusCode != http.StatusOK {
		t.Fatalf("POST abort = %v (err=%v)", abortResp, err)
	}
	_ = abortResp.Body.Close()

	if _, err := db.ExecContext(ctx, `INSERT INTO project (id, tenant_id, name) VALUES ($1, $2, 'restored')`, uuid.NewString(), wsID); err != nil {
		t.Fatalf("expected normal writes to succeed after abort in fenced, got %v", err)
	}
	if fenced, err := store.IsRootFenced(ctx, root); err != nil || fenced {
		t.Fatalf("expected IsRootFenced=false after abort, got (%v, %v)", fenced, err)
	}
}

// TestE2EDrainAnswersWhileTheSettleDelayRuns drains an erasure whose root
// settles for 30 seconds: a drain answers at once in verifying, and one more
// drain in between, which claims the work lease, does not start the wait
// again.
func TestE2EDrainAnswersWhileTheSettleDelayRuns(t *testing.T) {
	db, _ := openTestPG(t)
	ctx := context.Background()

	b := bucket.NewMemory("app-uploads")
	ms := memorystore.NewInProcess("app-cache")
	defer func() { _ = ms.Close() }()
	wsID, _, _, _ := seedWorkspace(t, db, b, ms, "settling")

	store, err := erasure.NewPostgresStore(db, erasure.PostgresTables{})
	if err != nil {
		t.Fatal(err)
	}
	clock := time.Now().UTC()
	now := func() time.Time { return clock }
	store.SetClock(now)
	cfg := workspaceRootConfig(10, erasure.ApprovalOwnerAutomatic)
	cfg.SettleDelaySeconds = 30
	exec := erasure.NewExecutor(store, []erasure.RootConfig{cfg}, erasure.WithClock(now), erasure.WithSearchPurger(store))

	reqID := uuid.NewString()
	if _, _, err := exec.Submit(ctx, reqID, erasure.RootRef{RootType: "Workspace", RootID: wsID}, nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		after time.Duration
		stage string
	}{
		{0, erasure.StageVerifying},
		{20 * time.Second, erasure.StageVerifying},
		{10 * time.Second, erasure.StageDeleted},
	} {
		clock = clock.Add(step.after)
		started := time.Now()
		res, err := exec.AdvanceAll(ctx, reqID)
		if err != nil {
			t.Fatal(err)
		}
		if took := time.Since(started); took > 10*time.Second {
			t.Errorf("the drain %s after the last took %s: it waited inside the call", step.after, took)
		}
		if waiting := step.stage == erasure.StageVerifying; res.Request.Stage != step.stage || res.WaitingSettle != waiting {
			t.Fatalf("the drain %s after the last = stage %s, waitingSettle %v; want %s, %v", step.after, res.Request.Stage, res.WaitingSettle, step.stage, waiting)
		}
	}
}

func TestE2EPurgeInfersKeyTypes(t *testing.T) {
	db, _ := openTestPG(t)
	store, err := erasure.NewPostgresStore(db, erasure.PostgresTables{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		table, keyType, keep string
		keys                 []string
	}{
		{"int_keys", "BIGINT", "1", []string{"2", "9223372036854775807"}},
		{"text_keys", "TEXT", "keep", []string{"", "NULL", "a,b", "}{", "a\"b", "x\\y", "  "}},
		{"uuid_keys", "UUID", uuid.NewString(), []string{uuid.NewString(), uuid.NewString()}},
	} {
		t.Run(tc.keyType, func(t *testing.T) {
			if _, err := db.Exec("CREATE TABLE " + tc.table + " (code " + tc.keyType + " PRIMARY KEY)"); err != nil {
				t.Fatal(err)
			}
			for _, key := range append([]string{tc.keep}, tc.keys...) {
				if _, err := db.Exec("INSERT INTO "+tc.table+" VALUES ($1)", key); err != nil {
					t.Fatal(err)
				}
			}
			_, err := store.PurgeDBChunk(t.Context(), uuid.NewString(), erasure.DBChunkPayload{
				TableName: tc.table, PKColumn: "code", Keys: tc.keys,
			}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			var remaining int
			var key string
			if err := db.QueryRow("SELECT count(*), min(code::text) FROM "+tc.table).Scan(&remaining, &key); err != nil {
				t.Fatal(err)
			}
			if remaining != 1 || key != tc.keep {
				t.Fatalf("got %d rows including %q, want only %q", remaining, key, tc.keep)
			}
		})
	}
}
