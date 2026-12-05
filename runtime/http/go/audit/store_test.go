package audit_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "modernc.org/sqlite"

	httpaudit "github.com/parable-work/superschematic/runtime/http/go/audit"
	core "github.com/parable-work/superschematic/runtime/schema/go/audit"
)

func testPostgresPool(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	dsn := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run Postgres audit chain tests")
	}
	ctx := context.Background()
	schemaName := fmt.Sprintf("audit_test_%d", time.Now().UnixNano())
	basePool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect postgres: %v", err)
	}
	if _, err := basePool.Exec(ctx, fmt.Sprintf(`CREATE SCHEMA "%s"`, schemaName)); err != nil {
		basePool.Close()
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		_, _ = basePool.Exec(context.Background(), fmt.Sprintf(`DROP SCHEMA IF EXISTS "%s" CASCADE`, schemaName))
		basePool.Close()
	})
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse pg config: %v", err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schemaName + ",public"
	cfg.MaxConns = 24
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect scoped pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool, schemaName
}

const pgAuditDDL = `
CREATE TABLE governance_audit (
  id UUID PRIMARY KEY,
  workspace_id UUID NOT NULL,
  action TEXT NOT NULL,
  payload JSONB NOT NULL,
  seq BIGINT NOT NULL,
  prev_hash CHAR(64) NOT NULL,
  entry_hash CHAR(64) NOT NULL,
  created_at TIMESTAMPTZ DEFAULT statement_timestamp() NOT NULL
);
CREATE UNIQUE INDEX uq_governance_audit_audit_chain_seq ON governance_audit (workspace_id, seq);

CREATE OR REPLACE FUNCTION governance_audit_audit_chain_immutable()
RETURNS TRIGGER AS $$
BEGIN
  IF TG_OP = 'UPDATE' THEN
    RAISE EXCEPTION 'audit_chain_immutable: cannot update append-only audit row in %', TG_TABLE_NAME
      USING ERRCODE = '55000';
  END IF;
  IF TG_OP = 'DELETE' THEN
    IF NULLIF(current_setting('app.audit_prune_checkpoint', true), '') IS NULL THEN
      RAISE EXCEPTION 'audit_chain_immutable: cannot delete append-only audit row in % without signed retention checkpoint', TG_TABLE_NAME
        USING ERRCODE = '55000';
    END IF;
    IF OLD.created_at >= statement_timestamp() - make_interval(days => 30) THEN
      RAISE EXCEPTION 'audit_chain_immutable: cannot prune row in % before retention period (30 days) expires', TG_TABLE_NAME
        USING ERRCODE = '55000';
    END IF;
    RETURN OLD;
  END IF;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_governance_audit_audit_chain_immutable
  BEFORE UPDATE OR DELETE ON governance_audit
  FOR EACH ROW EXECUTE FUNCTION governance_audit_audit_chain_immutable();

CREATE TABLE decision_receipt (
  id UUID PRIMARY KEY,
  scope_id TEXT NOT NULL,
  target_type TEXT NOT NULL,
  target_id TEXT NOT NULL,
  operation TEXT NOT NULL,
  outcome TEXT NOT NULL,
  rule_snapshot JSONB NOT NULL,
  evidence_snapshot JSONB NOT NULL,
  actor_id TEXT NOT NULL,
  acting_for_id TEXT,
  receipt_digest CHAR(64) NOT NULL,
  signature TEXT,
  key_id TEXT,
  created_at TIMESTAMPTZ DEFAULT statement_timestamp() NOT NULL
);
`

// TestPostgresAuditChainConcurrencyAndNonBlocking verifies:
//  1. N parallel writers across two scopes produce zero sequence collisions (23505)
//     and strictly linear hash chains per scope.
//  2. Holding the per-scope advisory lock on Scope A does NOT block Scope B writes.
//  3. Signed export bundles verify offline with Ed25519.
//  4. Direct SQL UPDATE and DELETE are rejected by audit_chain_immutable trigger,
//     while retention-pruning an expired row with app.audit_prune_checkpoint succeeds.
func TestPostgresAuditChainConcurrencyImmutabilityAndReceipts(t *testing.T) {
	pool, _ := testPostgresPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, pgAuditDDL); err != nil {
		t.Fatalf("apply DDL: %v", err)
	}

	store := &httpaudit.PostgresChainStore{
		Pool: pool,
		Spec: httpaudit.ChainSpec{
			Table:       "governance_audit",
			ScopeColumn: "workspace_id",
			PayloadCol:  "payload",
			ExtraColumns: []httpaudit.ColumnBinding{
				{Column: "action", Field: "action"},
			},
		},
	}

	scopeA := uuid.NewString()
	scopeB := uuid.NewString()
	const writersPerScope = 12

	// 1. Spawn N parallel writers across both scopes simultaneously.
	var wg sync.WaitGroup
	errCh := make(chan error, writersPerScope*2)
	for i := 0; i < writersPerScope; i++ {
		for _, scope := range []string{scopeA, scopeB} {
			wg.Add(1)
			go func(sc string, idx int) {
				defer wg.Done()
				_, err := store.Append(ctx, sc, map[string]any{
					"action": "write",
					"payload": map[string]any{
						"worker": idx,
						"scope":  sc,
					},
				}, time.Time{})
				if err != nil {
					errCh <- err
				}
			}(scope, i)
		}
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent append failed (sequence collision or lock error): %v", err)
	}

	// Verify both chains are strictly linear 1..writersPerScope and valid.
	for _, scope := range []string{scopeA, scopeB} {
		res, err := store.VerifyChain(ctx, scope, core.VerifyChainOptions{})
		if err != nil {
			t.Fatalf("VerifyChain(%s) failed: %v", scope, err)
		}
		if res.EntryCount != writersPerScope || res.HeadSeq != writersPerScope {
			t.Fatalf("VerifyChain(%s): got count=%d head=%d, want %d", scope, res.EntryCount, res.HeadSeq, writersPerScope)
		}
	}

	// 2. Prove no cross-scope lock blocking: hold Scope A's advisory lock in an
	//    open transaction and verify Scope B appends complete immediately.
	txA, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = txA.Rollback(ctx) }()
	if _, err := store.AppendTx(ctx, txA, scopeA, map[string]any{
		"action":  "hold_lock",
		"payload": map[string]any{"held": true},
	}, time.Time{}); err != nil {
		t.Fatalf("AppendTx scopeA: %v", err)
	}
	ctxB, cancelB := context.WithTimeout(ctx, 2*time.Second)
	defer cancelB()
	resB, err := store.Append(ctxB, scopeB, map[string]any{
		"action":  "unblocked",
		"payload": map[string]any{"blocked": false},
	}, time.Time{})
	if err != nil {
		t.Fatalf("scopeB was blocked while scopeA held its advisory lock: %v", err)
	}
	if resB.Seq != writersPerScope+1 {
		t.Fatalf("expected scopeB seq %d, got %d", writersPerScope+1, resB.Seq)
	}
	if err := txA.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	// 3. Export signed bundle and verify offline.
	signer, err := core.ParseSigner("9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60")
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := store.ExportChain(ctx, scopeA, httpaudit.ExportOptions{Signer: signer})
	if err != nil {
		t.Fatalf("ExportChain: %v", err)
	}
	verified, err := core.VerifyExport(bundle, signer.PublicKey())
	if err != nil {
		t.Fatalf("VerifyExport: %v", err)
	}
	if verified.EntryCount != writersPerScope+1 {
		t.Fatalf("VerifyExport count = %d, want %d", verified.EntryCount, writersPerScope+1)
	}

	// 4. SQL immutability trigger tests on Postgres.
	if _, err := pool.Exec(ctx, `UPDATE governance_audit SET action = 'tampered' WHERE workspace_id = $1 AND seq = 1`, scopeA); err == nil || !strings.Contains(err.Error(), "audit_chain_immutable") {
		t.Fatalf("expected UPDATE to fail with audit_chain_immutable, got: %v", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM governance_audit WHERE workspace_id = $1 AND seq = 1`, scopeA); err == nil || !strings.Contains(err.Error(), "audit_chain_immutable") {
		t.Fatalf("expected DELETE without checkpoint to fail with audit_chain_immutable, got: %v", err)
	}
	// Premature delete even WITH checkpoint must fail because retentionDays = 30.
	txPruneFail, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = txPruneFail.Exec(ctx, `SELECT set_config('app.audit_prune_checkpoint', $1, true)`, bundle.Checkpoint.Signature)
	_, err = txPruneFail.Exec(ctx, `DELETE FROM governance_audit WHERE workspace_id = $1 AND seq = 1`, scopeA)
	_ = txPruneFail.Rollback(ctx)
	if err == nil || !strings.Contains(err.Error(), "retention period") {
		t.Fatalf("expected premature retention prune to fail, got: %v", err)
	}

	// Expired row (older than 30 days) deleted with signed checkpoint succeeds!
	oldScope := uuid.NewString()
	oldTime := time.Now().UTC().AddDate(0, 0, -45)
	if _, err := store.Append(ctx, oldScope, map[string]any{
		"action":  "ancient",
		"payload": map[string]any{"old": true},
	}, oldTime); err != nil {
		t.Fatalf("append old row: %v", err)
	}
	txPruneOK, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := txPruneOK.Exec(ctx, `SELECT set_config('app.audit_prune_checkpoint', $1, true)`, bundle.Checkpoint.Signature); err != nil {
		t.Fatal(err)
	}
	if _, err := txPruneOK.Exec(ctx, `DELETE FROM governance_audit WHERE workspace_id = $1 AND seq = 1`, oldScope); err != nil {
		_ = txPruneOK.Rollback(ctx)
		t.Fatalf("expected expired retention prune with signed checkpoint to succeed, got: %v", err)
	}
	if err := txPruneOK.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	// 5. Tamper test: disable trigger out-of-band to simulate compromised DBA modifying seq 2,
	//    then confirm VerifyChain pinpoints exact (scopeA, 2).
	if _, err := pool.Exec(ctx, `ALTER TABLE governance_audit DISABLE TRIGGER trg_governance_audit_audit_chain_immutable`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE governance_audit SET payload = '{"tampered":true}'::jsonb WHERE workspace_id = $1 AND seq = 2`, scopeA); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `ALTER TABLE governance_audit ENABLE TRIGGER trg_governance_audit_audit_chain_immutable`); err != nil {
		t.Fatal(err)
	}
	_, err = store.VerifyChain(ctx, scopeA, core.VerifyChainOptions{})
	var te *core.TamperError
	if !errors.As(err, &te) || te.ScopeID != scopeA || te.Seq != 2 || te.Kind != "entry_hash_mismatch" {
		t.Fatalf("expected TamperError at (%s, 2), got: %v", scopeA, err)
	}

	// 6. Decision receipt persistence: accepted in tx + refused in independent tx after rollback!
	receiptStore := &httpaudit.PostgresReceiptStore{
		Pool:   pool,
		Table:  "decision_receipt",
		Signer: signer,
	}
	// Accepted inside a committed business tx.
	txAccept, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := receiptStore.RecordInTx(ctx, txAccept, core.DecisionReceiptBody{
		ScopeID:          scopeA,
		TargetType:       "Release",
		TargetID:         uuid.NewString(),
		Operation:        "status.transition:landed",
		Outcome:          "accepted",
		RuleSnapshot:     json.RawMessage(`{"floor":[{"name":"org-sec","count":1}]}`),
		EvidenceSnapshot: json.RawMessage(`{"signOffs":["alice"]}`),
		ActorID:          "alice",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := txAccept.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := core.VerifyReceipt(accepted, signer.PublicKey()); err != nil {
		t.Fatalf("VerifyReceipt(accepted): %v", err)
	}

	// Refused: business tx rolls back, refusal receipt persisted in independent tx!
	txRefuse, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = txRefuse.Rollback(ctx)
	refused, err := receiptStore.RecordIndependent(ctx, core.DecisionReceiptBody{
		ScopeID:          scopeA,
		TargetType:       "Release",
		TargetID:         uuid.NewString(),
		Operation:        "status.transition:landed",
		Outcome:          "refused",
		RuleSnapshot:     json.RawMessage(`{"floor":[{"name":"org-sec","count":2}]}`),
		EvidenceSnapshot: json.RawMessage(`{"vetoCode":"approvals_missing","count":1}`),
		ActorID:          "bob",
	})
	if err != nil {
		t.Fatalf("RecordIndependent(refused): %v", err)
	}
	if err := core.VerifyReceipt(refused, signer.PublicKey()); err != nil {
		t.Fatalf("VerifyReceipt(refused): %v", err)
	}
	var receiptCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM decision_receipt WHERE id IN ($1, $2)`, accepted.ID, refused.ID).Scan(&receiptCount); err != nil {
		t.Fatal(err)
	}
	if receiptCount != 2 {
		t.Fatalf("expected both accepted and rolled-back refused receipts persisted, got %d", receiptCount)
	}
}

func TestSQLiteAuditChainImmutabilityAndVerify(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	const sqliteDDL = `
CREATE TABLE governance_audit (
  id TEXT PRIMARY KEY,
  workspace_id TEXT NOT NULL,
  payload TEXT NOT NULL,
  seq INTEGER NOT NULL,
  prev_hash TEXT NOT NULL,
  entry_hash TEXT NOT NULL,
  created_at TEXT NOT NULL
);
CREATE UNIQUE INDEX uq_governance_audit_audit_chain_seq ON governance_audit (workspace_id, seq);
CREATE TRIGGER trg_governance_audit_audit_chain_immutable_update BEFORE UPDATE ON governance_audit FOR EACH ROW
BEGIN
  SELECT RAISE(ABORT, 'audit_chain_immutable: cannot update append-only audit row in governance_audit');
END;
CREATE TRIGGER trg_governance_audit_audit_chain_immutable_delete BEFORE DELETE ON governance_audit FOR EACH ROW
BEGIN
  SELECT RAISE(ABORT, 'audit_chain_immutable: cannot delete append-only audit row in governance_audit');
END;
`
	if _, err := db.ExecContext(ctx, sqliteDDL); err != nil {
		t.Fatal(err)
	}
	store := &httpaudit.SQLiteChainStore{
		DB: db,
		Spec: httpaudit.ChainSpec{
			Table:       "governance_audit",
			ScopeColumn: "workspace_id",
			PayloadCol:  "payload",
		},
	}
	scope := "ws-sqlite-1"
	for i := 1; i <= 3; i++ {
		res, err := store.Append(ctx, scope, map[string]any{
			"payload": map[string]any{"step": i},
		}, time.Time{})
		if err != nil {
			t.Fatalf("sqlite append %d: %v", i, err)
		}
		if res.Seq != int64(i) {
			t.Fatalf("expected seq %d, got %d", i, res.Seq)
		}
	}
	verified, err := store.VerifyChain(ctx, scope, core.VerifyChainOptions{})
	if err != nil {
		t.Fatalf("sqlite VerifyChain: %v", err)
	}
	if verified.EntryCount != 3 || verified.HeadSeq != 3 {
		t.Fatalf("unexpected verified result: %+v", verified)
	}
	if _, err := db.ExecContext(ctx, `UPDATE governance_audit SET payload = '{"tampered":true}' WHERE seq = 1`); err == nil || !strings.Contains(err.Error(), "audit_chain_immutable") {
		t.Fatalf("expected SQLite UPDATE to abort with audit_chain_immutable, got: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM governance_audit WHERE seq = 1`); err == nil || !strings.Contains(err.Error(), "audit_chain_immutable") {
		t.Fatalf("expected SQLite DELETE to abort with audit_chain_immutable, got: %v", err)
	}
}
