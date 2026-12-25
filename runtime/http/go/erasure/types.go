// Package erasure implements the durable, crash-resumable cross-store erasure
// pipeline (@erasureRoot) and heartbeated ServingWriteGuard runtime primitive
// (#926).
package erasure

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/runtime/http/go/apperror"
)

// Pipeline stages, re-exported from ir for runtime ergonomics.
const (
	StageSubmitted   = ir.ErasureStageSubmitted
	StageInventoried = ir.ErasureStageInventoried
	StageApproved    = ir.ErasureStageApproved
	StageFenced      = ir.ErasureStageFenced
	StageDrained     = ir.ErasureStageDrained
	StagePurging     = ir.ErasureStagePurging
	StageVerifying   = ir.ErasureStageVerifying
	StageDeleted     = ir.ErasureStageDeleted
	StageAborted     = ir.ErasureStageAborted
)

// Store kinds in strict purge order: bucket -> search -> memoryStore -> db.
const (
	StoreBucket      = ir.ErasureStoreBucket
	StoreSearch      = ir.ErasureStoreSearch
	StoreMemoryStore = ir.ErasureStoreMemoryStore
	StoreDB          = ir.ErasureStoreDB
)

// Approval modes.
const (
	ApprovalRequired       = ir.ErasureApprovalRequired
	ApprovalOwnerAutomatic = ir.ErasureApprovalOwnerAutomatic
)

// Problem codes.
const (
	CodeRootFenced     = ir.ErasureCodeRootFenced
	CodeIrreversible   = ir.ErasureCodeIrreversible
	CodeConflict       = ir.ErasureCodeConflict
	CodeDigestMismatch = ir.ErasureCodeDigestMismatch
	// CodeServingLeaseLost, CodeNotFound and CodeInternal are the codes
	// TypeScript and Rust answer a lost serving-write lease (503), an
	// unknown request (404) and a store's failure (500) with.
	CodeServingLeaseLost = ir.ErasureCodeServingLeaseLost
	CodeNotFound         = "not_found"
	CodeInternal         = "internal_error"
)

// Sentinel errors mapped to HTTP problem responses.
var (
	ErrRootFenced     = errors.New("erasure: root is fenced for erasure")
	ErrIrreversible   = errors.New("erasure: request has passed the point of no return and cannot be aborted")
	ErrConflict       = errors.New("erasure: root already has an active erasure request or invalid stage transition")
	ErrDigestMismatch = errors.New("erasure: approval inventory digest does not match frozen manifest")
	ErrLeaseLost      = errors.New("erasure: serving-write lease lost or expired")
	ErrWorkLeaseLost  = errors.New("erasure: executor work lease lost to another generation")
	ErrNotFound       = errors.New("erasure: request not found")
)

// IsRootFencedError reports whether err is ErrRootFenced or a Postgres/SQLite
// trigger error raised by the erasure fence (SQLSTATE SSE01 or 'root_fenced').
func IsRootFencedError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrRootFenced) {
		return true
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == ir.ErasureFencedSQLState {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, ir.ErasureFencedSQLState) || strings.Contains(msg, "root_fenced")
}

// ToAppError maps an erasure sentinel or SQLSTATE SSE01 error to an *apperror.AppError
// with the exact HTTP status and problem code required by #926.
func ToAppError(err error) *apperror.AppError {
	if err == nil {
		return nil
	}
	var mapped *apperror.AppError
	if errors.As(err, &mapped) {
		return mapped
	}
	switch {
	case IsRootFencedError(err):
		return (&apperror.AppError{
			Code:      apperror.ErrCodeForbidden,
			ErrorCode: CodeRootFenced,
			Message:   "root is fenced for erasure",
			Err:       err,
		})
	case errors.Is(err, ErrIrreversible):
		return &apperror.AppError{
			Code:      apperror.ErrCodeConflict,
			ErrorCode: CodeIrreversible,
			Message:   err.Error(),
			Err:       err,
		}
	case errors.Is(err, ErrDigestMismatch):
		return &apperror.AppError{
			Code:      apperror.ErrCodeConflict,
			ErrorCode: CodeDigestMismatch,
			Message:   err.Error(),
			Err:       err,
		}
	case errors.Is(err, ErrConflict), errors.Is(err, ErrWorkLeaseLost):
		// Another executor's generation holds the request's work lease:
		// 409 conflict, as Rust answers it.
		return &apperror.AppError{
			Code:      apperror.ErrCodeConflict,
			ErrorCode: CodeConflict,
			Message:   err.Error(),
			Err:       err,
		}
	case errors.Is(err, ErrLeaseLost):
		return &apperror.AppError{
			Code:      apperror.ErrCodeServiceUnavailable,
			ErrorCode: CodeServingLeaseLost,
			Message:   err.Error(),
			Err:       err,
		}
	case errors.Is(err, ErrNotFound):
		return &apperror.AppError{
			Code:      apperror.ErrCodeNotFound,
			ErrorCode: CodeNotFound,
			Message:   err.Error(),
			Err:       err,
		}
	default:
		return &apperror.AppError{
			Code:      apperror.ErrCodeInternal,
			ErrorCode: CodeInternal,
			Message:   err.Error(),
			Err:       err,
		}
	}
}

// HTTPStatusForError returns the HTTP status code for an erasure error.
func HTTPStatusForError(err error) int {
	if err == nil {
		return http.StatusOK
	}
	return ToAppError(err).HTTPStatus()
}

// RootRef identifies one @erasureRoot row by its type name and UUID primary key.
type RootRef struct {
	RootType string `json:"rootType"`
	RootID   string `json:"rootId"`
}

// Request represents one row of @erasure("requests").
type Request struct {
	ID              string     `json:"id"`
	RootType        string     `json:"rootType"`
	RootID          string     `json:"rootId"`
	Stage           string     `json:"stage"`
	RequestedBy     *string    `json:"requestedBy,omitempty"`
	MediatingActor  *string    `json:"mediatingActor,omitempty"`
	InventoryDigest *string    `json:"inventoryDigest,omitempty"`
	ApprovedBy      *string    `json:"approvedBy,omitempty"`
	ApprovedAt      *time.Time `json:"approvedAt,omitempty"`
	LeaseHolder     *string    `json:"leaseHolder,omitempty"`
	LeaseGeneration int64      `json:"leaseGeneration"`
	LeaseExpiresAt  *time.Time `json:"leaseExpiresAt,omitempty"`
	Diagnostic      *string    `json:"diagnostic,omitempty"`
	CreatedAt       time.Time  `json:"createdAt"`
	UpdatedAt       time.Time  `json:"updatedAt"`
	AbortedAt       *time.Time `json:"abortedAt,omitempty"`
	CompletedAt     *time.Time `json:"completedAt,omitempty"`
}

// ManifestChunk represents one bounded chunk row of @erasure("manifests").
type ManifestChunk struct {
	ID          string          `json:"id"`
	RequestID   string          `json:"requestId"`
	StoreKind   string          `json:"storeKind"`
	ChunkSeq    int64           `json:"chunkSeq"`
	Payload     json.RawMessage `json:"payload"`
	ChunkDigest string          `json:"chunkDigest"`
	PurgedAt    *time.Time      `json:"purgedAt,omitempty"`
	CreatedAt   time.Time       `json:"createdAt"`
}

// Inventory is the complete frozen manifest for a request.
type Inventory struct {
	RequestID       string          `json:"requestId"`
	RootType        string          `json:"rootType"`
	RootID          string          `json:"rootId"`
	Stage           string          `json:"stage"`
	InventoryDigest *string         `json:"inventoryDigest,omitempty"`
	Chunks          []ManifestChunk `json:"chunks"`
}

// ServingLease represents one row of @erasure("servingLeases").
type ServingLease struct {
	ID         string     `json:"id"`
	RootType   string     `json:"rootType"`
	RootID     string     `json:"rootId"`
	Operation  string     `json:"operation"`
	Holder     string     `json:"holder"`
	ExpiresAt  time.Time  `json:"expiresAt"`
	ReleasedAt *time.Time `json:"releasedAt,omitempty"`
	CreatedAt  time.Time  `json:"createdAt"`
}

// WorkLease is a generation-fenced execution claim on an erasure request.
type WorkLease struct {
	RequestID  string
	Holder     string
	Generation int64
	ExpiresAt  time.Time
}

// GraphHop describes one step up from a table row to its parent table.
type GraphHop struct {
	// Column is the SQL column name on the current table (FK or tenant_id).
	Column string
	// ParentTable is the SQL table name of the parent table.
	ParentTable string
	// ParentPKColumn is the SQL primary key column of the parent table (usually "id").
	ParentPKColumn string
}

// TablePlan describes one table in a root's deterministic leaf-to-root
// ErasureGraph, mapped to physical SQL table and column names.
type TablePlan struct {
	TypeName      string
	TableName     string
	PKColumn      string
	Path          []GraphHop
	Retain        bool
	AnonymizeCols []string
	DetachCols    []string
	Versioned     bool
	HistoryTable  string
	Searchable    bool
	Objects       bool
}

// RootConfig defines how an @erasureRoot is inventoried, approved, fenced,
// purged, and verified.
type RootConfig struct {
	RootType           string
	Approval           string // "required" | "owner-automatic"
	SettleDelaySeconds int
	// Tenant indicates the root is the @tenant table (bucket prefix "tenants/<rootId>/",
	// memory store prefix "<store>@<rootId>:").
	Tenant bool
	// Tables are ordered leaf-to-root (root table last).
	Tables []TablePlan
	// ReferenceTables are @references sub-tables cleared whenever any erased row is targeted.
	ReferenceTables []string
	// BucketPrefix, when non-empty, overrides the default bucket prefix for LIST pagination.
	BucketPrefix func(rootID string) string
	// MemoryStorePrefix, when non-empty, overrides the default memory-store prefix.
	MemoryStorePrefix func(rootID string) string
	// MaxChunkSize bounds keys per manifest chunk (defaults to 1000, max 10000).
	MaxChunkSize int
}

// DBChunkPayload is the JSON payload stored in a "db" manifest chunk.
type DBChunkPayload struct {
	TypeName      string   `json:"typeName"`
	TableName     string   `json:"tableName"`
	PKColumn      string   `json:"pkColumn"`
	Keys          []string `json:"keys"`
	Retain        bool     `json:"retain,omitempty"`
	ClearColumn   string   `json:"clearColumn,omitempty"`
	AnonymizeCols []string `json:"anonymizeCols,omitempty"`
	DetachCols    []string `json:"detachCols,omitempty"`
	Versioned     bool     `json:"versioned,omitempty"`
	HistoryTable  string   `json:"historyTable,omitempty"`
}

// LateRows are rows of one table of a root that the request's manifest does
// not list: written after it was frozen.
type LateRows struct {
	Table TablePlan
	Keys  []string
}

// KeysChunkPayload is the JSON payload stored in "bucket", "search", and
// "memoryStore" manifest chunks.
type KeysChunkPayload struct {
	Keys []string `json:"keys"`
}

// LeaseStore is the minimal store interface required by ServingWriteGuard.
type LeaseStore interface {
	// AcquireServingLease checks that root is not fenced and inserts a short-TTL
	// lease row in a single quick DB call. Returns ErrRootFenced when fenced.
	AcquireServingLease(ctx context.Context, root RootRef, operation, holder string, ttl time.Duration) (ServingLease, error)
	// RenewServingLease extends expires_at for an unreleased lease, returning
	// ErrRootFenced if the root entered fenced or ErrLeaseLost if the lease no
	// longer exists or was already released.
	RenewServingLease(ctx context.Context, leaseID string, root RootRef, ttl time.Duration) (time.Time, error)
	// ReleaseServingLease marks released_at = now() for leaseID.
	ReleaseServingLease(ctx context.Context, leaseID string) error
	// IsServingLeaseAlive checks that leaseID is unreleased, unexpired, and
	// that root is not fenced.
	IsServingLeaseAlive(ctx context.Context, leaseID string, root RootRef) (bool, error)
	// IsRootFenced reports whether root currently has a request in stage
	// fenced, drained, purging, or verifying.
	IsRootFenced(ctx context.Context, root RootRef) (bool, error)
	// ReapExpiredServingLeases marks expired unreleased leases as released and
	// returns the number of remaining active unexpired leases for root.
	ReapExpiredServingLeases(ctx context.Context, root RootRef) (int64, error)
}

// DeletionStore is the store-agnostic persistence interface for the staged
// erasure state machine (#926).
type DeletionStore interface {
	LeaseStore

	// SubmitRequest inserts a new request row or returns the existing row when
	// the same (requestID, root) is resubmitted idempotently. Returns
	// ErrConflict when a different requestID is already active for root.
	SubmitRequest(ctx context.Context, requestID string, root RootRef, requestedBy, mediatingActor *string) (Request, bool, error)
	// GetRequest loads one request by ID, returning ErrNotFound when absent.
	GetRequest(ctx context.Context, requestID string) (Request, error)
	// ClaimWorkLease claims or reclaims a generation-fenced work lease on the
	// request, returning ErrWorkLeaseLost if another live holder owns it. It
	// leaves the request's UpdatedAt, which the settle delay is measured from.
	ClaimWorkLease(ctx context.Context, requestID, holder string, ttl time.Duration) (WorkLease, error)
	// TransitionStage advances the request's stage guarded by lease generation
	// and expected current stage.
	TransitionStage(ctx context.Context, lease WorkLease, fromStage, toStage string, digest *string, diagnostic *string) (Request, error)
	// AwaitFenceWriters returns how many transactions that were writing one
	// of tables when the root was fenced are still open. Such a write passed
	// the fence, and no snapshot shows it before it commits. The first call,
	// after the fence committed, records which they are, so a later writer
	// is not waited for.
	AwaitFenceWriters(ctx context.Context, lease WorkLease, tables []string) (int64, error)
	// AmendManifest adds chunks to the frozen manifest of a request in
	// stage, binds the request to digest, and takes back its approval, all in
	// one transaction.
	AmendManifest(ctx context.Context, lease WorkLease, stage string, chunks []ManifestChunk, digest, diagnostic string) (Request, error)
	// WriteManifestChunks persists frozen manifest chunks idempotently.
	WriteManifestChunks(ctx context.Context, lease WorkLease, chunks []ManifestChunk) error
	// ListManifestChunks returns all manifest chunks for requestID ordered by
	// purge order (bucket, search, memoryStore, db) and chunkSeq.
	ListManifestChunks(ctx context.Context, requestID string) ([]ManifestChunk, error)
	// MarkChunkPurged stamps purged_at = now() on one chunk guarded by lease.
	MarkChunkPurged(ctx context.Context, lease WorkLease, chunkID string) error
	// RecordDiagnostic stores a diagnostic note on the request without leaving
	// its current stage.
	RecordDiagnostic(ctx context.Context, lease WorkLease, diagnostic string) error
	// ApproveRequest binds approval strictly to inventoryDigest and transitions
	// inventoried -> approved. A request from fenced on whose manifest was
	// amended is approved again in its stage. Returns ErrDigestMismatch on
	// digest mismatch.
	ApproveRequest(ctx context.Context, requestID, inventoryDigest string, approvedBy *string) (Request, error)
	// AbortRequest transitions a request in submitted..fenced to aborted,
	// releasing any fence. Returns ErrIrreversible from drained onward.
	AbortRequest(ctx context.Context, requestID string) (Request, error)
	// SnapshotTableKeys lists all primary keys of table belonging to rootID.
	SnapshotTableKeys(ctx context.Context, table TablePlan, rootID string) ([]string, error)
	// PurgeDBChunk idempotently deletes (or anonymizes if Retain) the rows in
	// payload, clearing @versioned history and @references pointing to them.
	// It first locks the rows and looks for rows of children, the tables
	// whose first hop is payload's table, that still name one of them and
	// that requestID's manifest does not list. When there are any it changes
	// nothing and returns them: a cascade would erase them unapproved.
	PurgeDBChunk(ctx context.Context, requestID string, payload DBChunkPayload, referenceTables []string, children []TablePlan) ([]LateRows, error)
}

// ObjectPurger enumerates and batch-deletes Bucket objects for a root.
type ObjectPurger interface {
	ListObjects(ctx context.Context, root RootRef, prefix string) ([]string, error)
	DeleteObjects(ctx context.Context, root RootRef, keys []string) error
}

// SearchPurger enumerates and deletes @searchable index entries for a root.
type SearchPurger interface {
	ListSearchDocs(ctx context.Context, root RootRef, searchableTables []string) ([]string, error)
	DeleteSearchDocs(ctx context.Context, root RootRef, docIDs []string) error
}

// MemoryStorePurger enumerates and deletes MemoryStore keys for a root prefix.
type MemoryStorePurger interface {
	ListKeys(ctx context.Context, root RootRef, prefix string) ([]string, error)
	DeleteKeys(ctx context.Context, root RootRef, keys []string) error
}
