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
)

// ChainSpec describes an @auditChain or chained @accessLog SQL table.
type ChainSpec struct {
	Table       string
	ScopeColumn string // Empty for a global single-chain table.
	PayloadCol  string // JSON/JSONB column holding the payload (default "payload").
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

// AppendTx appends a hash-chained entry inside the caller's Postgres transaction,
// acquiring pg_advisory_xact_lock(hashtextextended(<table>:<scope>, 0)) so
// concurrent writers to the same scope serialize cleanly without cross-scope blocking.
func (s *PostgresChainStore) AppendTx(ctx context.Context, tx pgx.Tx, scopeID string, values map[string]any, now time.Time) (AppendResult, error) {
	if scopeID == "" {
		scopeID = core.GlobalScopeID
	}
	lockKey := s.Spec.Table + ":" + scopeID
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", lockKey); err != nil {
		return AppendResult{}, fmt.Errorf("audit: acquire advisory lock: %w", err)
	}

	prevSeq := int64(0)
	prevHash := core.GenesisHash
	var headQuery string
	var headArgs []any
	if s.Spec.ScopeColumn != "" {
		headQuery = fmt.Sprintf(`SELECT "seq", "entry_hash" FROM %s WHERE %s = $1 ORDER BY "seq" DESC LIMIT 1`, quotePG(s.Spec.Table), quotePG(s.Spec.ScopeColumn))
		headArgs = []any{scopeID}
	} else {
		headQuery = fmt.Sprintf(`SELECT "seq", "entry_hash" FROM %s ORDER BY "seq" DESC LIMIT 1`, quotePG(s.Spec.Table))
	}
	err := tx.QueryRow(ctx, headQuery, headArgs...).Scan(&prevSeq, &prevHash)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return AppendResult{}, fmt.Errorf("audit: read head: %w", err)
	}

	nextSeq := prevSeq + 1
	if now.IsZero() {
		now = time.Now().UTC()
	}
	micros := core.ToStoragePrecision(now)
	ts := core.TimeFromUTCMicros(micros)

	payloadMap := buildPayloadMap(s.Spec, values)
	canonPayload, err := core.CanonicalJSON(payloadMap)
	if err != nil {
		return AppendResult{}, fmt.Errorf("audit: canonicalize payload: %w", err)
	}
	entryHash := core.ComputeEntryHash(scopeID, nextSeq, prevHash, micros, canonPayload)

	id, _ := values["id"].(string)
	if id == "" {
		id = uuid.NewString()
	}

	cols := []string{`"id"`}
	placeholders := []string{"$1"}
	args := []any{id}
	idx := 2

	if s.Spec.ScopeColumn != "" {
		cols = append(cols, quotePG(s.Spec.ScopeColumn))
		placeholders = append(placeholders, fmt.Sprintf("$%d", idx))
		args = append(args, scopeID)
		idx++
	}
	for _, b := range s.Spec.ExtraColumns {
		if b.Column == "id" || b.Column == s.Spec.ScopeColumn {
			continue
		}
		cols = append(cols, quotePG(b.Column))
		placeholders = append(placeholders, fmt.Sprintf("$%d", idx))
		val := values[b.Field]
		if b.IsJSON {
			raw, merr := json.Marshal(val)
			if merr != nil {
				return AppendResult{}, merr
			}
			args = append(args, string(raw))
		} else {
			args = append(args, val)
		}
		idx++
	}
	if s.Spec.PayloadCol != "" {
		cols = append(cols, quotePG(s.Spec.PayloadCol))
		placeholders = append(placeholders, fmt.Sprintf("$%d", idx))
		args = append(args, canonPayload)
		idx++
	}
	cols = append(cols, `"seq"`, `"prev_hash"`, `"entry_hash"`, `"created_at"`)
	placeholders = append(placeholders,
		fmt.Sprintf("$%d", idx),
		fmt.Sprintf("$%d", idx+1),
		fmt.Sprintf("$%d", idx+2),
		fmt.Sprintf("$%d", idx+3),
	)
	args = append(args, nextSeq, prevHash, entryHash, ts)

	insertSQL := fmt.Sprintf(`INSERT INTO %s (%s) VALUES (%s)`,
		quotePG(s.Spec.Table), strings.Join(cols, ", "), strings.Join(placeholders, ", "))
	if _, err := tx.Exec(ctx, insertSQL, args...); err != nil {
		return AppendResult{}, fmt.Errorf("audit: insert chain row: %w", err)
	}
	return AppendResult{
		ID:              id,
		ScopeID:         scopeID,
		Seq:             nextSeq,
		PrevHash:        prevHash,
		EntryHash:       entryHash,
		CreatedAtMicros: micros,
	}, nil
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

// ReadEntries reads all chain entries for scopeID ordered by seq ASC.
func (s *PostgresChainStore) ReadEntries(ctx context.Context, scopeID string) ([]core.ChainEntry, error) {
	if scopeID == "" {
		scopeID = core.GlobalScopeID
	}
	selectCols := []string{`"seq"`, `"prev_hash"`, `"entry_hash"`, `"created_at"`}
	if s.Spec.ScopeColumn != "" {
		selectCols = append(selectCols, quotePG(s.Spec.ScopeColumn)+"::text")
	}
	for _, b := range s.Spec.ExtraColumns {
		if b.Column == "id" || b.Column == s.Spec.ScopeColumn {
			continue
		}
		if b.IsJSON {
			selectCols = append(selectCols, quotePG(b.Column)+"::text")
		} else {
			selectCols = append(selectCols, quotePG(b.Column))
		}
	}
	if s.Spec.PayloadCol != "" {
		selectCols = append(selectCols, quotePG(s.Spec.PayloadCol)+"::text")
	}

	var q string
	var args []any
	if s.Spec.ScopeColumn != "" {
		q = fmt.Sprintf(`SELECT %s FROM %s WHERE %s = $1 ORDER BY "seq" ASC`,
			strings.Join(selectCols, ", "), quotePG(s.Spec.Table), quotePG(s.Spec.ScopeColumn))
		args = []any{scopeID}
	} else {
		q = fmt.Sprintf(`SELECT %s FROM %s ORDER BY "seq" ASC`,
			strings.Join(selectCols, ", "), quotePG(s.Spec.Table))
	}

	rows, err := s.Pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var entries []core.ChainEntry
	for rows.Next() {
		var seq int64
		var prevHash, entryHash string
		var createdAt time.Time
		rowScope := core.GlobalScopeID
		dest := []any{&seq, &prevHash, &entryHash, &createdAt}
		if s.Spec.ScopeColumn != "" {
			dest = append(dest, &rowScope)
		}
		extraVals := make([]any, 0, len(s.Spec.ExtraColumns))
		extraBindings := make([]ColumnBinding, 0, len(s.Spec.ExtraColumns))
		for _, b := range s.Spec.ExtraColumns {
			if b.Column == "id" || b.Column == s.Spec.ScopeColumn {
				continue
			}
			var v any
			extraVals = append(extraVals, &v)
			extraBindings = append(extraBindings, b)
			dest = append(dest, &v)
		}
		var payloadText string
		if s.Spec.PayloadCol != "" {
			dest = append(dest, &payloadText)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		var payloadRaw json.RawMessage
		if s.Spec.PayloadCol != "" {
			payloadRaw = json.RawMessage(payloadText)
		} else {
			m := map[string]any{}
			for i, b := range extraBindings {
				val := *(extraVals[i].(*any))
				if b.IsJSON {
					if str, ok := val.(string); ok {
						m[b.Field] = json.RawMessage(str)
						continue
					}
				}
				m[b.Field] = normalizeDBValue(val)
			}
			canon, err := core.CanonicalJSON(m)
			if err != nil {
				return nil, err
			}
			payloadRaw = json.RawMessage(canon)
		}
		entries = append(entries, core.ChainEntry{
			ScopeID:         rowScope,
			Seq:             seq,
			PrevHash:        strings.TrimSpace(prevHash),
			EntryHash:       strings.TrimSpace(entryHash),
			CreatedAtMicros: core.ToStoragePrecision(createdAt),
			Payload:         payloadRaw,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return entries, nil
}

// VerifyChain reads and verifies the full chain for scopeID.
func (s *PostgresChainStore) VerifyChain(ctx context.Context, scopeID string, opts core.VerifyChainOptions) (core.ChainVerificationResult, error) {
	if scopeID == "" {
		scopeID = core.GlobalScopeID
	}
	entries, err := s.ReadEntries(ctx, scopeID)
	if err != nil {
		return core.ChainVerificationResult{}, err
	}
	if opts.ExpectedScopeID == "" {
		opts.ExpectedScopeID = scopeID
	}
	return core.VerifyChain(entries, opts)
}

// ExportChain verifies the chain and produces a signed offline-verifiable export bundle.
func (s *PostgresChainStore) ExportChain(ctx context.Context, scopeID string, opts ExportOptions) (core.ChainExportBundle, error) {
	if scopeID == "" {
		scopeID = core.GlobalScopeID
	}
	entries, err := s.ReadEntries(ctx, scopeID)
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
		Table:            s.Spec.Table,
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
		Table:      s.Spec.Table,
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
	if scopeID == "" {
		scopeID = core.GlobalScopeID
	}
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

	prevSeq := int64(0)
	prevHash := core.GenesisHash
	var headQuery string
	var headArgs []any
	if s.Spec.ScopeColumn != "" {
		headQuery = fmt.Sprintf(`SELECT "seq", "entry_hash" FROM %s WHERE %s = ? ORDER BY "seq" DESC LIMIT 1`, quotePG(s.Spec.Table), quotePG(s.Spec.ScopeColumn))
		headArgs = []any{scopeID}
	} else {
		headQuery = fmt.Sprintf(`SELECT "seq", "entry_hash" FROM %s ORDER BY "seq" DESC LIMIT 1`, quotePG(s.Spec.Table))
	}
	err = conn.QueryRowContext(ctx, headQuery, headArgs...).Scan(&prevSeq, &prevHash)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return AppendResult{}, err
	}

	nextSeq := prevSeq + 1
	if now.IsZero() {
		now = time.Now().UTC()
	}
	micros := core.ToStoragePrecision(now)
	tsStr := core.FormatUTCMicros(micros)

	payloadMap := buildPayloadMap(s.Spec, values)
	canonPayload, err := core.CanonicalJSON(payloadMap)
	if err != nil {
		return AppendResult{}, err
	}
	entryHash := core.ComputeEntryHash(scopeID, nextSeq, prevHash, micros, canonPayload)

	id, _ := values["id"].(string)
	if id == "" {
		id = uuid.NewString()
	}

	cols := []string{`"id"`}
	placeholders := []string{"?"}
	args := []any{id}
	if s.Spec.ScopeColumn != "" {
		cols = append(cols, quotePG(s.Spec.ScopeColumn))
		placeholders = append(placeholders, "?")
		args = append(args, scopeID)
	}
	for _, b := range s.Spec.ExtraColumns {
		if b.Column == "id" || b.Column == s.Spec.ScopeColumn {
			continue
		}
		cols = append(cols, quotePG(b.Column))
		placeholders = append(placeholders, "?")
		val := values[b.Field]
		if b.IsJSON {
			raw, merr := json.Marshal(val)
			if merr != nil {
				return AppendResult{}, merr
			}
			args = append(args, string(raw))
		} else {
			args = append(args, val)
		}
	}
	if s.Spec.PayloadCol != "" {
		cols = append(cols, quotePG(s.Spec.PayloadCol))
		placeholders = append(placeholders, "?")
		args = append(args, canonPayload)
	}
	cols = append(cols, `"seq"`, `"prev_hash"`, `"entry_hash"`, `"created_at"`)
	placeholders = append(placeholders, "?", "?", "?", "?")
	args = append(args, nextSeq, prevHash, entryHash, tsStr)

	insertSQL := fmt.Sprintf(`INSERT INTO %s (%s) VALUES (%s)`,
		quotePG(s.Spec.Table), strings.Join(cols, ", "), strings.Join(placeholders, ", "))
	if _, err := conn.ExecContext(ctx, insertSQL, args...); err != nil {
		return AppendResult{}, err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return AppendResult{}, err
	}
	committed = true
	return AppendResult{
		ID:              id,
		ScopeID:         scopeID,
		Seq:             nextSeq,
		PrevHash:        prevHash,
		EntryHash:       entryHash,
		CreatedAtMicros: micros,
	}, nil
}

// VerifyChain reads and verifies all entries for scopeID on SQLite.
func (s *SQLiteChainStore) VerifyChain(ctx context.Context, scopeID string, opts core.VerifyChainOptions) (core.ChainVerificationResult, error) {
	if scopeID == "" {
		scopeID = core.GlobalScopeID
	}
	selectCols := []string{`"seq"`, `"prev_hash"`, `"entry_hash"`, `"created_at"`}
	if s.Spec.ScopeColumn != "" {
		selectCols = append(selectCols, quotePG(s.Spec.ScopeColumn))
	}
	for _, b := range s.Spec.ExtraColumns {
		if b.Column == "id" || b.Column == s.Spec.ScopeColumn {
			continue
		}
		selectCols = append(selectCols, quotePG(b.Column))
	}
	if s.Spec.PayloadCol != "" {
		selectCols = append(selectCols, quotePG(s.Spec.PayloadCol))
	}
	var q string
	var args []any
	if s.Spec.ScopeColumn != "" {
		q = fmt.Sprintf(`SELECT %s FROM %s WHERE %s = ? ORDER BY "seq" ASC`,
			strings.Join(selectCols, ", "), quotePG(s.Spec.Table), quotePG(s.Spec.ScopeColumn))
		args = []any{scopeID}
	} else {
		q = fmt.Sprintf(`SELECT %s FROM %s ORDER BY "seq" ASC`,
			strings.Join(selectCols, ", "), quotePG(s.Spec.Table))
	}
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return core.ChainVerificationResult{}, err
	}
	defer func() { _ = rows.Close() }()

	var entries []core.ChainEntry
	for rows.Next() {
		var seq int64
		var prevHash, entryHash, createdAtStr string
		rowScope := core.GlobalScopeID
		dest := []any{&seq, &prevHash, &entryHash, &createdAtStr}
		if s.Spec.ScopeColumn != "" {
			dest = append(dest, &rowScope)
		}
		extraVals := make([]any, 0, len(s.Spec.ExtraColumns))
		extraBindings := make([]ColumnBinding, 0, len(s.Spec.ExtraColumns))
		for _, b := range s.Spec.ExtraColumns {
			if b.Column == "id" || b.Column == s.Spec.ScopeColumn {
				continue
			}
			var v any
			extraVals = append(extraVals, &v)
			extraBindings = append(extraBindings, b)
			dest = append(dest, &v)
		}
		var payloadText string
		if s.Spec.PayloadCol != "" {
			dest = append(dest, &payloadText)
		}
		if err := rows.Scan(dest...); err != nil {
			return core.ChainVerificationResult{}, err
		}
		micros, err := core.ParseUTCMicros(createdAtStr)
		if err != nil {
			return core.ChainVerificationResult{}, err
		}
		var payloadRaw json.RawMessage
		if s.Spec.PayloadCol != "" {
			payloadRaw = json.RawMessage(payloadText)
		} else {
			m := map[string]any{}
			for i, b := range extraBindings {
				val := *(extraVals[i].(*any))
				if b.IsJSON {
					if str, ok := val.(string); ok {
						m[b.Field] = json.RawMessage(str)
						continue
					}
				}
				m[b.Field] = normalizeDBValue(val)
			}
			canon, err := core.CanonicalJSON(m)
			if err != nil {
				return core.ChainVerificationResult{}, err
			}
			payloadRaw = json.RawMessage(canon)
		}
		entries = append(entries, core.ChainEntry{
			ScopeID:         rowScope,
			Seq:             seq,
			PrevHash:        prevHash,
			EntryHash:       entryHash,
			CreatedAtMicros: micros,
			Payload:         payloadRaw,
		})
	}
	if err := rows.Err(); err != nil {
		return core.ChainVerificationResult{}, err
	}
	if opts.ExpectedScopeID == "" {
		opts.ExpectedScopeID = scopeID
	}
	return core.VerifyChain(entries, opts)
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
		quotePG(r.Table),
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

func quotePG(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}
