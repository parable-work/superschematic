// Package audit provides Postgres and SQLite runtime stores for tamper-evident
// @auditChain tables and signed decision receipts (#925).
package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	core "github.com/parable-work/superschematic/runtime/schema/go/audit"
	"github.com/parable-work/superschematic/runtime/schema/go/sqldialect"
)

// ChainSpec describes an @auditChain or chained @accessLog SQL table.
type ChainSpec struct {
	Table       string
	ScopeColumn string // Empty for a global single-chain table.
	PayloadCol  string // JSON/JSONB column holding the payload, or empty for domain columns.
	// ExtraColumns lists additional domain columns folded into the canonical
	// payload alongside PayloadCol when a table stores domain columns directly.
	ExtraColumns []ColumnBinding
}

// ColumnBinding maps a SQL column name to its camelCase JSON payload key.
type ColumnBinding struct {
	Column string
	Field  string
	IsJSON bool
}

// ExportOptions configures ExportChain.
type ExportOptions struct {
	Signer *core.Signer
	Now    func() time.Time
}

// AppendResult holds the assigned sequence, hashes, and storage-precision timestamp.
type AppendResult struct {
	ID              string
	ScopeID         string
	Seq             int64
	PrevHash        string
	EntryHash       string
	CreatedAtMicros int64
}

// PostgresChainStore implements per-scope advisory-locked appends, verification,
// and signed exports over Postgres (#925).
type PostgresChainStore struct {
	Pool *pgxpool.Pool
	Spec ChainSpec
}

// AppendTx appends in the caller's transaction, serializing writers to one scope.
func (s *PostgresChainStore) AppendTx(ctx context.Context, tx pgx.Tx, scopeID string, values map[string]any, now time.Time) (AppendResult, error) {
	payload, err := core.CanonicalJSON(buildPayloadMap(s.Spec, values))
	if err != nil {
		return AppendResult{}, fmt.Errorf("audit: canonicalize payload: %w", err)
	}
	entry, err := s.Spec.PrepareAppendTx(ctx, tx, scopeID, payload, now)
	if err != nil {
		return AppendResult{}, err
	}
	return s.Spec.insert(sqldialect.Postgres, entry, values, payload, func(q string, args ...any) error {
		_, err := tx.Exec(ctx, q, args...)
		return err
	})
}

// PrepareAppendTx locks the scope and computes an entry from the canonical
// payload. The caller must insert it on tx before releasing that lock. Generated
// repositories perform the insert through their own checked CreateOne.
func (spec ChainSpec) PrepareAppendTx(ctx context.Context, tx pgx.Tx, scopeID, payload string, now time.Time) (AppendResult, error) {
	scopeID = scopeOrGlobal(scopeID)
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", spec.Table+":"+scopeID); err != nil {
		return AppendResult{}, fmt.Errorf("audit: acquire advisory lock: %w", err)
	}
	q, args := spec.selectSQL(sqldialect.Postgres, scopeID, nil)
	return prepareEntry(tx.QueryRow(ctx, q, args...), scopeID, payload, now)
}

func scopeOrGlobal(scopeID string) string {
	if scopeID == "" {
		return core.GlobalScopeID
	}
	return scopeID
}

// A nil column list reads only the head. Both drivers bind the scope in
// its native column type, so the scope and sequence index remains usable.
func (spec ChainSpec) selectSQL(d sqldialect.Dialect, scopeID string, columns []string) (string, []any) {
	order := "ASC"
	if columns == nil {
		columns = []string{`"seq"`, `"entry_hash"`}
		order = "DESC LIMIT 1"
	}
	q := "SELECT " + strings.Join(columns, ", ") + " FROM " + sqldialect.QuoteIdent(spec.Table)
	var args []any
	if spec.ScopeColumn != "" {
		q += " WHERE " + sqldialect.QuoteIdent(spec.ScopeColumn) + " = " + d.Placeholder(1)
		args = []any{scopeOrGlobal(scopeID)}
	}
	return q + ` ORDER BY "seq" ` + order, args
}

func prepareEntry(row interface{ Scan(...any) error }, scopeID, payload string, now time.Time) (AppendResult, error) {
	var seq int64
	prev := core.GenesisHash
	// pgx.ErrNoRows wraps sql.ErrNoRows.
	if err := row.Scan(&seq, &prev); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return AppendResult{}, fmt.Errorf("audit: read head: %w", err)
	}
	prev = strings.TrimSpace(prev)
	if now.IsZero() {
		now = time.Now()
	}
	micros := core.ToStoragePrecision(now)
	return AppendResult{
		ScopeID: scopeID, Seq: seq + 1, PrevHash: prev, CreatedAtMicros: micros,
		EntryHash: core.ComputeEntryHash(scopeID, seq+1, prev, micros, payload),
	}, nil
}

func (spec ChainSpec) insert(d sqldialect.Dialect, entry AppendResult, values map[string]any, payload string, exec func(string, ...any) error) (AppendResult, error) {
	entry.ID, _ = values["id"].(string)
	if entry.ID == "" {
		entry.ID = uuid.NewString()
	}
	var columns, marks []string
	var args []any
	add := func(column string, value any) {
		columns = append(columns, sqldialect.QuoteIdent(column))
		args = append(args, value)
		marks = append(marks, d.Placeholder(len(args)))
	}
	add("id", entry.ID)
	if spec.ScopeColumn != "" {
		add(spec.ScopeColumn, entry.ScopeID)
	}
	for _, b := range spec.ExtraColumns {
		if b.Column == "id" || b.Column == spec.ScopeColumn {
			continue
		}
		value := values[b.Field]
		if b.IsJSON {
			raw, err := json.Marshal(value)
			if err != nil {
				return AppendResult{}, err
			}
			value = string(raw)
		}
		add(b.Column, value)
	}
	if spec.PayloadCol != "" {
		add(spec.PayloadCol, payload)
	}
	add("seq", entry.Seq)
	add("prev_hash", entry.PrevHash)
	add("entry_hash", entry.EntryHash)
	// The audit wire format preserves six fractional places even on SQLite.
	if d == sqldialect.SQLite {
		add("created_at", core.FormatUTCMicros(entry.CreatedAtMicros))
	} else {
		add("created_at", core.TimeFromUTCMicros(entry.CreatedAtMicros))
	}
	q := fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", sqldialect.QuoteIdent(spec.Table), strings.Join(columns, ", "), strings.Join(marks, ", "))
	if err := exec(q, args...); err != nil {
		return AppendResult{}, fmt.Errorf("audit: insert chain row: %w", err)
	}
	return entry, nil
}

// Append opens a transaction on s.Pool, appends one entry, and commits.
func (s *PostgresChainStore) Append(ctx context.Context, scopeID string, values map[string]any, now time.Time) (AppendResult, error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return AppendResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	res, err := s.AppendTx(ctx, tx, scopeID, values, now)
	if err != nil {
		return AppendResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return AppendResult{}, err
	}
	return res, nil
}

func (spec ChainSpec) entriesSQL(d sqldialect.Dialect, scopeID string) (string, []any) {
	cols := []string{`"seq"`, `"prev_hash"`, `"entry_hash"`, `"created_at"`}
	if spec.ScopeColumn != "" {
		cols = append(cols, d.AsText(sqldialect.QuoteIdent(spec.ScopeColumn)))
	}
	for _, b := range spec.ExtraColumns {
		if b.Column == "id" || b.Column == spec.ScopeColumn {
			continue
		}
		col := sqldialect.QuoteIdent(b.Column)
		if b.IsJSON {
			col = d.AsText(col)
		}
		cols = append(cols, col)
	}
	if spec.PayloadCol != "" {
		cols = append(cols, d.AsText(sqldialect.QuoteIdent(spec.PayloadCol)))
	}
	return spec.selectSQL(d, scopeID, cols)
}

// ReadEntries reads all chain entries for scopeID ordered by seq ASC.
func (s *PostgresChainStore) ReadEntries(ctx context.Context, scopeID string) ([]core.ChainEntry, error) {
	q, args := s.Spec.entriesSQL(sqldialect.Postgres, scopeID)
	rows, err := s.Pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.Spec.scanEntries(rows, sqldialect.Postgres)
}

type chainRows interface {
	Next() bool
	Scan(...any) error
	Err() error
}

func (spec ChainSpec) scanEntries(rows chainRows, d sqldialect.Dialect) ([]core.ChainEntry, error) {
	var entries []core.ChainEntry
	for rows.Next() {
		var created time.Time
		var timeText string
		var timestamp any = &created
		if d == sqldialect.SQLite {
			timestamp = &timeText
		}
		entry := core.ChainEntry{ScopeID: core.GlobalScopeID}
		dest := []any{&entry.Seq, &entry.PrevHash, &entry.EntryHash, timestamp}
		if spec.ScopeColumn != "" {
			dest = append(dest, &entry.ScopeID)
		}
		values := make([]any, len(spec.ExtraColumns))
		for i, b := range spec.ExtraColumns {
			if b.Column != "id" && b.Column != spec.ScopeColumn {
				dest = append(dest, &values[i])
			}
		}
		var payload string
		if spec.PayloadCol != "" {
			dest = append(dest, &payload)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		if d == sqldialect.SQLite {
			micros, err := core.ParseUTCMicros(timeText)
			if err != nil {
				return nil, err
			}
			entry.CreatedAtMicros = micros
		} else {
			entry.CreatedAtMicros = core.ToStoragePrecision(created)
		}
		if spec.PayloadCol == "" {
			m := map[string]any{}
			for i, b := range spec.ExtraColumns {
				if b.Column == "id" || b.Column == spec.ScopeColumn {
					continue
				}
				v := normalizeDBValue(values[i])
				if str, ok := v.(string); b.IsJSON && ok {
					v = json.RawMessage(str)
				}
				m[b.Field] = v
			}
			canon, err := core.CanonicalJSON(m)
			if err != nil {
				return nil, err
			}
			payload = canon
		}
		entry.Payload = json.RawMessage(payload)
		entry.PrevHash = strings.TrimSpace(entry.PrevHash)
		entry.EntryHash = strings.TrimSpace(entry.EntryHash)
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return entries, nil
}

// ReadChain loads entries for one scope in sequence order. Generated
// repositories use their normal access checks and typed decoding here.
type ReadChain func(context.Context, string) ([]core.ChainEntry, error)

// VerifyChain reads and verifies the full chain for scopeID.
func (s *PostgresChainStore) VerifyChain(ctx context.Context, scopeID string, opts core.VerifyChainOptions) (core.ChainVerificationResult, error) {
	return VerifyChain(ctx, scopeID, s.ReadEntries, opts)
}

// VerifyChain checks one scope, using its first set of verification options.
func VerifyChain(ctx context.Context, scopeID string, read ReadChain, options ...core.VerifyChainOptions) (core.ChainVerificationResult, error) {
	scopeID = scopeOrGlobal(scopeID)
	var opts core.VerifyChainOptions
	if len(options) > 0 {
		opts = options[0]
	}
	entries, err := read(ctx, scopeID)
	if err != nil {
		return core.ChainVerificationResult{}, err
	}
	if opts.ExpectedScopeID == "" {
		opts.ExpectedScopeID = scopeID
	}
	return core.VerifyChain(entries, opts)
}

// ExportChain verifies the chain and produces an offline-verifiable bundle.
func (s *PostgresChainStore) ExportChain(ctx context.Context, scopeID string, opts ExportOptions) (core.ChainExportBundle, error) {
	return s.Spec.ExportChain(ctx, scopeID, s.ReadEntries, opts)
}

// ExportChain verifies the exact entries that it checkpoints and exports.
func (spec ChainSpec) ExportChain(ctx context.Context, scopeID string, read ReadChain, options ...ExportOptions) (core.ChainExportBundle, error) {
	scopeID = scopeOrGlobal(scopeID)
	var opts ExportOptions
	if len(options) > 0 {
		opts = options[0]
	}
	entries, err := read(ctx, scopeID)
	if err != nil {
		return core.ChainExportBundle{}, err
	}
	verified, err := core.VerifyChain(entries, core.VerifyChainOptions{ExpectedScopeID: scopeID})
	if err != nil {
		return core.ChainExportBundle{}, err
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	cpBody := core.ChainCheckpointBody{
		Table:            spec.Table,
		ScopeID:          scopeID,
		HeadSeq:          verified.HeadSeq,
		HeadHash:         verified.HeadHash,
		EntryCount:       verified.EntryCount,
		ExportedAtMicros: core.ToStoragePrecision(nowFn().UTC()),
	}
	var cp core.SignedChainCheckpoint
	if opts.Signer != nil {
		cp, err = opts.Signer.SignCheckpoint(cpBody)
		if err != nil {
			return core.ChainExportBundle{}, err
		}
	} else {
		digest, err := core.ComputeCheckpointDigest(cpBody)
		if err != nil {
			return core.ChainExportBundle{}, err
		}
		cp = core.SignedChainCheckpoint{
			Table:            cpBody.Table,
			ScopeID:          cpBody.ScopeID,
			HeadSeq:          cpBody.HeadSeq,
			HeadHash:         cpBody.HeadHash,
			EntryCount:       cpBody.EntryCount,
			ExportedAtMicros: cpBody.ExportedAtMicros,
			CheckpointDigest: digest,
		}
	}
	return core.ChainExportBundle{
		Kind:       "auditChainExport",
		Version:    core.HashVersion,
		Table:      spec.Table,
		ScopeID:    scopeID,
		Entries:    entries,
		Checkpoint: cp,
	}, nil
}

// SQLiteChainStore implements BEGIN IMMEDIATE serialized appends, verification,
// and signed exports over SQLite (#925).
type SQLiteChainStore struct {
	DB   *sql.DB
	Spec ChainSpec
}

// Append opens a BEGIN IMMEDIATE transaction on SQLite and appends one entry.
func (s *SQLiteChainStore) Append(ctx context.Context, scopeID string, values map[string]any, now time.Time) (AppendResult, error) {
	scopeID = scopeOrGlobal(scopeID)
	conn, err := s.DB.Conn(ctx)
	if err != nil {
		return AppendResult{}, err
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return AppendResult{}, fmt.Errorf("audit sqlite begin immediate: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	payload, err := core.CanonicalJSON(buildPayloadMap(s.Spec, values))
	if err != nil {
		return AppendResult{}, err
	}
	q, args := s.Spec.selectSQL(sqldialect.SQLite, scopeID, nil)
	entry, err := prepareEntry(conn.QueryRowContext(ctx, q, args...), scopeID, payload, now)
	if err != nil {
		return AppendResult{}, err
	}
	result, err := s.Spec.insert(sqldialect.SQLite, entry, values, payload, func(q string, args ...any) error {
		_, err := conn.ExecContext(ctx, q, args...)
		return err
	})
	if err != nil {
		return AppendResult{}, err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return AppendResult{}, err
	}
	committed = true
	return result, nil
}

// VerifyChain reads and verifies all entries for scopeID on SQLite.
func (s *SQLiteChainStore) VerifyChain(ctx context.Context, scopeID string, opts core.VerifyChainOptions) (core.ChainVerificationResult, error) {
	return VerifyChain(ctx, scopeID, s.readEntries, opts)
}

func (s *SQLiteChainStore) readEntries(ctx context.Context, scopeID string) ([]core.ChainEntry, error) {
	q, args := s.Spec.entriesSQL(sqldialect.SQLite, scopeID)
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return s.Spec.scanEntries(rows, sqldialect.SQLite)
}

// PostgresReceiptStore persists signed decision receipts atomically on
// acceptance (in the caller's tx) or durably on refusal (in an independent
// transaction on Pool so rolled-back refusals still leave a signed receipt).
type PostgresReceiptStore struct {
	Pool   *pgxpool.Pool
	Table  string
	Signer *core.Signer
}

// RecordInTx signs (when Signer is configured) and inserts a receipt inside tx.
func (r *PostgresReceiptStore) RecordInTx(ctx context.Context, tx pgx.Tx, body core.DecisionReceiptBody) (core.DecisionReceipt, error) {
	receipt, err := r.seal(body)
	if err != nil {
		return core.DecisionReceipt{}, err
	}
	if err := r.insert(ctx, tx.Exec, receipt); err != nil {
		return core.DecisionReceipt{}, err
	}
	return receipt, nil
}

// RecordIndependent opens an independent short transaction on Pool to persist
// a refusal receipt even when the primary business transaction rolled back.
func (r *PostgresReceiptStore) RecordIndependent(ctx context.Context, body core.DecisionReceiptBody) (core.DecisionReceipt, error) {
	receipt, err := r.seal(body)
	if err != nil {
		return core.DecisionReceipt{}, err
	}
	tx, err := r.Pool.Begin(ctx)
	if err != nil {
		return core.DecisionReceipt{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := r.insert(ctx, tx.Exec, receipt); err != nil {
		return core.DecisionReceipt{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return core.DecisionReceipt{}, err
	}
	return receipt, nil
}

func (r *PostgresReceiptStore) seal(body core.DecisionReceiptBody) (core.DecisionReceipt, error) {
	if body.ID == "" {
		body.ID = uuid.NewString()
	}
	if body.ScopeID == "" {
		body.ScopeID = core.GlobalScopeID
	}
	if body.CreatedAtMicros == 0 {
		body.CreatedAtMicros = core.ToStoragePrecision(time.Now().UTC())
	}
	if r.Signer != nil {
		return r.Signer.SignReceipt(body)
	}
	digest, err := core.ComputeReceiptDigest(body)
	if err != nil {
		return core.DecisionReceipt{}, err
	}
	return core.DecisionReceipt{
		Kind:             "decisionReceipt",
		ID:               body.ID,
		ScopeID:          body.ScopeID,
		TargetType:       body.TargetType,
		TargetID:         body.TargetID,
		Operation:        body.Operation,
		Outcome:          body.Outcome,
		RuleSnapshot:     body.RuleSnapshot,
		EvidenceSnapshot: body.EvidenceSnapshot,
		ActorID:          body.ActorID,
		ActingForID:      body.ActingForID,
		CreatedAtMicros:  body.CreatedAtMicros,
		ReceiptDigest:    digest,
	}, nil
}

func (r *PostgresReceiptStore) insert(ctx context.Context, exec func(context.Context, string, ...any) (pgconn.CommandTag, error), receipt core.DecisionReceipt) error {
	var sig, keyID any
	if receipt.Signature != "" {
		sig = receipt.Signature
	}
	if receipt.KeyID != "" {
		keyID = receipt.KeyID
	}
	q := fmt.Sprintf(
		`INSERT INTO %s ("id", "scope_id", "target_type", "target_id", "operation", "outcome", "rule_snapshot", "evidence_snapshot", "actor_id", "acting_for_id", "receipt_digest", "signature", "key_id", "created_at") VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`,
		sqldialect.QuoteIdent(r.Table),
	)
	_, err := exec(ctx, q,
		receipt.ID,
		receipt.ScopeID,
		receipt.TargetType,
		receipt.TargetID,
		receipt.Operation,
		receipt.Outcome,
		string(receipt.RuleSnapshot),
		string(receipt.EvidenceSnapshot),
		receipt.ActorID,
		receipt.ActingForID,
		receipt.ReceiptDigest,
		sig,
		keyID,
		core.TimeFromUTCMicros(receipt.CreatedAtMicros),
	)
	return err
}

func buildPayloadMap(spec ChainSpec, values map[string]any) any {
	if spec.PayloadCol != "" {
		if v, ok := values["payload"]; ok {
			return v
		}
		if v, ok := values[spec.PayloadCol]; ok {
			return v
		}
		return map[string]any{}
	}
	m := map[string]any{}
	for _, b := range spec.ExtraColumns {
		if b.Column == "id" || b.Column == spec.ScopeColumn {
			continue
		}
		m[b.Field] = values[b.Field]
	}
	return m
}

func normalizeDBValue(v any) any {
	switch x := v.(type) {
	case time.Time:
		return core.FormatUTCMicros(core.ToStoragePrecision(x))
	case []byte:
		return string(x)
	default:
		return x
	}
}
