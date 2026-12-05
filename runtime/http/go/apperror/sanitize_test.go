package apperror_test

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/parable-work/superschematic/runtime/http/go/apperror"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	_ "modernc.org/sqlite"
)

func TestSanitizeDatabaseError_PostgresSQLStates(t *testing.T) {
	sensitiveTokens := []string{
		"secret_invoices",
		"uq_tenant_email_idx",
		"fk_parent_tenant",
		"tenant-victim-99",
		"ceo@victim.example",
		"chk_amount_positive",
		"rls_policy_tenant",
		"private_schema",
		"pg_hba",
	}

	tests := []struct {
		name       string
		sqlState   string
		detail     string
		constraint string
		wantStatus int
		wantCode   string
		wantDetail string
	}{
		{
			name:       "unique_violation_23505",
			sqlState:   "23505",
			detail:     "Key (tenant_id, email)=(tenant-victim-99, ceo@victim.example) already exists.",
			constraint: "uq_tenant_email_idx",
			wantStatus: http.StatusConflict,
			wantCode:   "conflict",
			wantDetail: "A conflicting record already exists",
		},
		{
			name:       "foreign_key_violation_23503",
			sqlState:   "23503",
			detail:     "Key (parent_id)=(tenant-victim-99) is not present in table secret_invoices.",
			constraint: "fk_parent_tenant",
			wantStatus: http.StatusConflict,
			wantCode:   "conflict",
			wantDetail: "Referenced record does not exist or is in use",
		},
		{
			name:       "not_null_violation_23502",
			sqlState:   "23502",
			detail:     "Failing row contains (tenant-victim-99, null) in secret_invoices.",
			constraint: "not_null_col",
			wantStatus: http.StatusBadRequest,
			wantCode:   "invalid_input",
			wantDetail: "Required field is missing",
		},
		{
			name:       "check_violation_23514",
			sqlState:   "23514",
			detail:     "Failing row violates chk_amount_positive in secret_invoices.",
			constraint: "chk_amount_positive",
			wantStatus: http.StatusUnprocessableEntity,
			wantCode:   "invalid_input",
			wantDetail: "Input violates a validation constraint",
		},
		{
			name:       "insufficient_privilege_rls_42501",
			sqlState:   "42501",
			detail:     "new row violates row-level security policy rls_policy_tenant for table secret_invoices",
			constraint: "rls_policy_tenant",
			wantStatus: http.StatusForbidden,
			wantCode:   "forbidden",
			wantDetail: "Access denied",
		},
		{
			name:       "unknown_sqlstate_500",
			sqlState:   "42P01",
			detail:     "relation private_schema.secret_invoices does not exist",
			constraint: "pg_hba",
			wantStatus: http.StatusInternalServerError,
			wantCode:   "internal",
			wantDetail: "An unexpected error occurred",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pgErr := &pgconn.PgError{
				Severity:       "ERROR",
				Code:           tc.sqlState,
				Message:        "database error on secret_invoices",
				Detail:         tc.detail,
				Hint:           "check pg_hba",
				SchemaName:     "private_schema",
				TableName:      "secret_invoices",
				ColumnName:     "email",
				ConstraintName: tc.constraint,
			}
			wrapped := fmt.Errorf("repo.Insert: %w", pgErr)

			sanitized := apperror.SanitizeDatabaseError(wrapped)
			require.NotNil(t, sanitized)
			assert.Equal(t, tc.wantStatus, sanitized.HTTPStatus())
			assert.Equal(t, tc.wantCode, sanitized.ErrorCode)
			assert.Equal(t, tc.wantDetail, sanitized.Message)
			assert.Nil(t, sanitized.Details)
			assert.ErrorIs(t, sanitized, pgErr)

			rec := httptest.NewRecorder()
			apperror.Respond(rec, zap.NewNop(), sanitized)
			assert.Equal(t, tc.wantStatus, rec.Code)
			assert.Equal(t, "application/problem+json", rec.Header().Get("Content-Type"))

			rawBody := rec.Body.String()
			for _, secret := range sensitiveTokens {
				assert.NotContains(t, rawBody, secret, "response body leaked %q", secret)
			}

			var body map[string]any
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
			assert.Equal(t, tc.wantDetail, body["detail"])
			assert.Equal(t, tc.wantCode, body["code"])
			_, hasDetails := body["details"]
			assert.False(t, hasDetails)
		})
	}
}

func TestSanitizeDatabaseError_SQLiteRealConstraints(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "sanitize.sqlite")
	db, err := sql.Open("sqlite", dbPath+"?_pragma=foreign_keys(1)")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	_, err = db.Exec(`
		CREATE TABLE secret_parent (
			id TEXT PRIMARY KEY
		);
		CREATE TABLE secret_child (
			id TEXT PRIMARY KEY,
			parent_id TEXT NOT NULL REFERENCES secret_parent(id),
			secret_email TEXT NOT NULL UNIQUE,
			secret_amount INTEGER NOT NULL CHECK (secret_amount > 0)
		);
		INSERT INTO secret_parent (id) VALUES ('p1');
		INSERT INTO secret_child (id, parent_id, secret_email, secret_amount) VALUES ('c1', 'p1', 'alice@secret.internal', 10);
	`)
	require.NoError(t, err)

	cases := []struct {
		name       string
		sql        string
		wantStatus int
		wantCode   string
		wantDetail string
	}{
		{
			name:       "sqlite_unique",
			sql:        `INSERT INTO secret_child (id, parent_id, secret_email, secret_amount) VALUES ('c2', 'p1', 'alice@secret.internal', 20)`,
			wantStatus: http.StatusConflict,
			wantCode:   "conflict",
			wantDetail: "A conflicting record already exists",
		},
		{
			name:       "sqlite_foreign_key",
			sql:        `INSERT INTO secret_child (id, parent_id, secret_email, secret_amount) VALUES ('c3', 'missing-parent', 'bob@secret.internal', 20)`,
			wantStatus: http.StatusConflict,
			wantCode:   "conflict",
			wantDetail: "Referenced record does not exist or is in use",
		},
		{
			name:       "sqlite_not_null",
			sql:        `INSERT INTO secret_child (id, parent_id, secret_email, secret_amount) VALUES ('c4', 'p1', NULL, 20)`,
			wantStatus: http.StatusBadRequest,
			wantCode:   "invalid_input",
			wantDetail: "Required field is missing",
		},
		{
			name:       "sqlite_check",
			sql:        `INSERT INTO secret_child (id, parent_id, secret_email, secret_amount) VALUES ('c5', 'p1', 'carol@secret.internal', -5)`,
			wantStatus: http.StatusUnprocessableEntity,
			wantCode:   "invalid_input",
			wantDetail: "Input violates a validation constraint",
		},
		{
			name:       "sqlite_other_error",
			sql:        `SELECT * FROM nonexistent_secret_table`,
			wantStatus: http.StatusInternalServerError,
			wantCode:   "internal",
			wantDetail: "An unexpected error occurred",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, execErr := db.Exec(tc.sql)
			require.Error(t, execErr)

			sanitized := apperror.SanitizeDatabaseError(execErr)
			require.NotNil(t, sanitized)
			assert.Equal(t, tc.wantStatus, sanitized.HTTPStatus())
			assert.Equal(t, tc.wantCode, sanitized.ErrorCode)
			assert.Equal(t, tc.wantDetail, sanitized.Message)

			rec := httptest.NewRecorder()
			apperror.Respond(rec, zap.NewNop(), sanitized)
			assert.Equal(t, tc.wantStatus, rec.Code)

			rawBody := rec.Body.String()
			for _, forbidden := range []string{"secret_child", "secret_parent", "secret_email", "secret_amount", "nonexistent_secret_table", "alice@secret.internal"} {
				assert.NotContains(t, rawBody, forbidden)
			}
		})
	}

	assert.Nil(t, apperror.SanitizeDatabaseError(nil))
}

func TestRespond_SanitizesInternalAppErrorMessageAndDetails(t *testing.T) {
	core, logs := observer.New(zap.DebugLevel)
	logger := zap.New(core)

	cases := []struct {
		name       string
		err        *apperror.AppError
		wantStatus int
	}{
		{
			name: "internal_code_with_secret_message_and_details",
			err: apperror.NewAppError(
				apperror.ErrCodeInternal,
				"pq: duplicate key value violates unique constraint secret_idx",
				errors.New("raw pgx dial tcp 10.0.0.5:5432 refused"),
			).WithDetails(map[string]any{"query": "SELECT password FROM users"}),
			wantStatus: http.StatusInternalServerError,
		},
		{
			name: "unknown_category_maps_to_500_sanitized",
			err: apperror.NewAppError(
				"DB_CRASH",
				"internal stack trace leak",
				errors.New("secret cause"),
			).WithDetails(map[string]any{"host": "10.0.0.5"}),
			wantStatus: http.StatusInternalServerError,
		},
		{
			name: "wire_error_code_internal_sanitized",
			err: apperror.NewAppError(
				apperror.ErrCodeBadRequest,
				"leaked internal detail",
				errors.New("secret"),
			).WithCode(apperror.ErrCodeInternal).WithDetails(map[string]any{"secret": true}),
			wantStatus: http.StatusBadRequest,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs.TakeAll()
			rec := httptest.NewRecorder()
			apperror.Respond(rec, logger, tc.err)

			assert.Equal(t, tc.wantStatus, rec.Code)
			var body map[string]any
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
			assert.Equal(t, "An unexpected error occurred", body["detail"])
			_, hasDetails := body["details"]
			assert.False(t, hasDetails, "5xx / internal responses must omit details")
			assert.NotContains(t, rec.Body.String(), "secret")
			assert.NotContains(t, rec.Body.String(), "10.0.0.5")
			assert.NotContains(t, rec.Body.String(), "stack trace")

			entries := logs.TakeAll()
			require.Len(t, entries, 1)
			assert.Equal(t, tc.err.Message, entries[0].ContextMap()["message"])
		})
	}
}
