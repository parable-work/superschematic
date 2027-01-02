// Package moderation implements the Go runtime for composable moderation (#931):
//   - Identity-seam enforcement middleware (Authenticator) checking active
//     unexpired, unrevoked restrictions for both the caller's subject and
//     caller.ActingFor (so an agent acting for a restricted user inherits the
//     restriction).
//   - Hierarchy guardrails refusing peer moderator or owner restriction unless
//     the actor holds explicit ownerPermission (403 cannot_restrict_peer_or_owner).
//   - Atomic moderation operations (Report, Queue, Act) over SQLite or Postgres
//     with private report deduplication, durable platform-safety escalations,
//     immutable audit logging, best-effort post-commit MemoryStore ban
//     revocations, and best-effort closed-loop notifier dispatches.
package moderation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/parable-work/superschematic/runtime/http/go/identity"
	"github.com/parable-work/superschematic/runtime/http/go/memorystore"
	"github.com/parable-work/superschematic/runtime/http/go/paging"
	"github.com/parable-work/superschematic/runtime/http/go/response"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"
	"github.com/parable-work/superschematic/runtime/schema/go/sqldialect"
)

// Application error codes matching the TypeScript and Rust runtimes (#931).
const (
	CodeAccountBanned             = "account_banned"
	CodeAccountTimedOut           = "account_timed_out"
	CodeCannotRestrictPeerOrOwner = "cannot_restrict_peer_or_owner"
	CodeDuplicateReport           = "duplicate_report"
)

// RevocationRef is the MemoryStore channel Ref for ban revocation signals.
var RevocationRef = memorystore.Ref{
	Declaration: "moderation.revocations",
	Name:        "moderation:revocations",
}

// DefaultAllowWhenBanned are path suffixes that stay reachable while banned.
var DefaultAllowWhenBanned = []string{
	"/auth/logout",
	"/auth/me",
	"/auth/status",
	"/moderation/status",
}

// DefaultMCPPaths are MCP endpoint path suffixes passed through the outer POST
// seam on timeout so read-only MCP tools succeed while mutating inner routes
// are rejected with 403 account_timed_out.
var DefaultMCPPaths = []string{"/api/mcp"}

// ActiveRestriction is a live, unexpired, unrevoked moderation restriction.
type ActiveRestriction struct {
	ID              string
	ScopeID         string
	PrincipalID     string
	Kind            string // "ban" or "timeout"
	SanitizedReason string
	ExpiresAt       *time.Time
}

// BanRevocationEvent is published on MemoryStore when a ban lands.
type BanRevocationEvent struct {
	Kind        string `json:"kind"`
	PrincipalID string `json:"principalId"`
	ScopeID     string `json:"scopeId"`
	Reason      string `json:"reason"`
	RevokedAt   string `json:"revokedAt"`
}

// RestrictionReader loads the highest-priority active restriction for any of
// subjects in scopeID (matching both scope_id = ” and scope_id = scopeID).
type RestrictionReader interface {
	ActiveRestriction(ctx context.Context, subjects []string, scopeID string, now time.Time) (*ActiveRestriction, error)
}

// RestrictionReaderFunc adapts a function to RestrictionReader.
type RestrictionReaderFunc func(ctx context.Context, subjects []string, scopeID string, now time.Time) (*ActiveRestriction, error)

func (f RestrictionReaderFunc) ActiveRestriction(ctx context.Context, subjects []string, scopeID string, now time.Time) (*ActiveRestriction, error) {
	return f(ctx, subjects, scopeID, now)
}

// AuthenticatorOptions customizes Authenticator.
type AuthenticatorOptions struct {
	Now             func() time.Time
	ScopeOf         func(*http.Request, session.Caller) string
	AllowWhenBanned []string
	MCPPaths        []string
}

// RestrictionSubjects returns the caller's subject and, when present, the
// subject it acts for (so agents acting for a restricted user inherit it).
func RestrictionSubjects(caller session.Caller) []string {
	var out []string
	if caller.Subject != "" {
		out = append(out, caller.Subject)
	}
	if caller.ActingFor != nil && caller.ActingFor.Subject != "" && caller.ActingFor.Subject != caller.Subject {
		out = append(out, caller.ActingFor.Subject)
	}
	return out
}

// storedForms are the texts a restriction may name subjects by. A row holds a
// UUID author hyphenated, which Act writes as it reads it, and a subject
// holds the same UUID in base62. So a subject is looked for as it is, and a
// UUID in its other form too. A text that is only shaped as base62 keeps its
// spelling: 007 and 7 are two subjects.
func storedForms(subjects ...string) []string {
	var out []string
	add := func(form string) {
		if form != "" && !slices.Contains(out, form) {
			out = append(out, form)
		}
	}
	for _, subject := range subjects {
		add(subject)
		add(rowrefs.UUIDToDB(subject))
		if len(subject) == 36 {
			add(rowrefs.UUIDFromDB(subject))
		}
	}
	return out
}

// Authenticator wraps an inner auth middleware with identity-seam moderation
// enforcement (#931).
func Authenticator(reader RestrictionReader, inner func(http.Handler) http.Handler, opts ...AuthenticatorOptions) func(http.Handler) http.Handler {
	var cfg AuthenticatorOptions
	if len(opts) > 0 {
		cfg = opts[0]
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	allowWhenBanned := cfg.AllowWhenBanned
	if len(allowWhenBanned) == 0 {
		allowWhenBanned = DefaultAllowWhenBanned
	}
	mcpPaths := cfg.MCPPaths
	if len(mcpPaths) == 0 {
		mcpPaths = DefaultMCPPaths
	}
	scopeOf := cfg.ScopeOf
	if scopeOf == nil {
		scopeOf = func(r *http.Request, _ session.Caller) string {
			return r.Header.Get("X-Scope-Id")
		}
	}

	return func(next http.Handler) http.Handler {
		enforce := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if reader == nil {
				next.ServeHTTP(w, r)
				return
			}
			caller := session.GetCaller(r.Context())
			subjects := RestrictionSubjects(caller)
			if len(subjects) == 0 {
				next.ServeHTTP(w, r)
				return
			}
			scopeID := scopeOf(r, caller)
			active, err := reader.ActiveRestriction(r.Context(), subjects, scopeID, nowFn())
			if err != nil {
				response.Error(w, http.StatusInternalServerError, "Internal server error")
				return
			}
			if active == nil {
				next.ServeHTTP(w, r)
				return
			}
			path := r.URL.Path
			if active.Kind == "ban" {
				if !matchesSuffix(path, allowWhenBanned) {
					detail := active.SanitizedReason
					if detail == "" {
						detail = "Account is banned"
					}
					response.ErrorWithDetails(w, http.StatusForbidden, detail, CodeAccountBanned, map[string]any{
						"reason":    active.SanitizedReason,
						"expiresAt": nil,
					})
					return
				}
				next.ServeHTTP(w, r)
				return
			}
			// Timeout: permit read-only methods, status/logout, and outer MCP seam.
			if isReadOnlyMethod(r.Method) || matchesSuffix(path, allowWhenBanned) || matchesSuffix(path, mcpPaths) {
				next.ServeHTTP(w, r)
				return
			}
			var expires any
			if active.ExpiresAt != nil {
				expires = active.ExpiresAt.UTC().Format(time.RFC3339Nano)
			}
			detail := active.SanitizedReason
			if detail == "" {
				detail = "Account is timed out"
			}
			response.ErrorWithDetails(w, http.StatusForbidden, detail, CodeAccountTimedOut, map[string]any{
				"reason":    active.SanitizedReason,
				"expiresAt": expires,
			})
		})
		if inner == nil {
			return enforce
		}
		return inner(enforce)
	}
}

func matchesSuffix(path string, suffixes []string) bool {
	for _, s := range suffixes {
		if path == s || strings.HasSuffix(path, s) {
			return true
		}
	}
	return false
}

func isReadOnlyMethod(method string) bool {
	switch strings.ToUpper(method) {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	return false
}

// PublishBanRevocation publishes a ban revocation signal on MemoryStore
// best-effort; errors are passed to onErr (if non-nil) and never fail bans.
func PublishBanRevocation(ctx context.Context, store memorystore.Store, event BanRevocationEvent, onErr func(error)) {
	if store == nil || !store.Available() {
		return
	}
	data, err := json.Marshal(event)
	if err != nil {
		if onErr != nil {
			onErr(err)
		}
		return
	}
	if err := store.Publish(ctx, RevocationRef, data); err != nil && onErr != nil {
		onErr(err)
	}
}

// SubscribeBanRevocations subscribes to ban revocation signals on MemoryStore.
func SubscribeBanRevocations(ctx context.Context, store memorystore.Store, handler func(BanRevocationEvent)) (memorystore.Subscription, error) {
	return store.Subscribe(ctx, RevocationRef, func(_ context.Context, data []byte) {
		var ev BanRevocationEvent
		if err := json.Unmarshal(data, &ev); err == nil {
			handler(ev)
		}
	})
}

// ProblemError represents an HTTP problem raised by moderation operations.
type ProblemError struct {
	Status  int
	Code    string
	Message string
	Details any
}

func (e *ProblemError) Error() string {
	return fmt.Sprintf("%d %s: %s", e.Status, e.Code, e.Message)
}

// CheckRestrictionHierarchy enforces moderation hierarchy guardrails (#931):
// a moderator cannot restrict themselves, nor an owner or a peer moderator
// unless the actor holds explicit ownerPermission. An owner holds
// ownerPermission or the bare permission "owner".
func CheckRestrictionHierarchy(actorID string, actorPerms []string, targetID string, targetPerms []string, moderatorPerm, ownerPerm string) error {
	if slices.Contains(storedForms(actorID), targetID) {
		return &ProblemError{
			Status:  http.StatusForbidden,
			Code:    CodeCannotRestrictPeerOrOwner,
			Message: "A moderator cannot restrict themselves",
		}
	}
	if ownerPerm != "" && session.HasAnyPermission(actorPerms, []string{ownerPerm}) {
		return nil
	}
	targetIsOwner := (ownerPerm != "" && session.HasAnyPermission(targetPerms, []string{ownerPerm})) ||
		session.HasAnyPermission(targetPerms, []string{"owner"})
	if targetIsOwner {
		return &ProblemError{
			Status:  http.StatusForbidden,
			Code:    CodeCannotRestrictPeerOrOwner,
			Message: "Cannot restrict an owner without owner permission",
		}
	}
	targetIsMod := moderatorPerm != "" && session.HasAnyPermission(targetPerms, []string{moderatorPerm})
	if targetIsMod {
		return &ProblemError{
			Status:  http.StatusForbidden,
			Code:    CodeCannotRestrictPeerOrOwner,
			Message: "Cannot restrict a peer moderator without owner permission",
		}
	}
	return nil
}

// ApplyTombstone masks field to nil and attaches sanitized tombstone metadata
// on view when removedAt is non-empty and the caller does not hold
// moderatorPerm.
func ApplyTombstone(view map[string]any, removedAt, tombstoneReason string, callerRoles []session.Role, field, moderatorPerm string) {
	if removedAt == "" {
		return
	}
	if moderatorPerm != "" && session.AnyRoleCovers(callerRoles, moderatorPerm) {
		return
	}
	if _, ok := view[field]; ok {
		view[field] = nil
	}
	delete(view, "moderationRemovedBy")
	reason := tombstoneReason
	if reason == "" {
		reason = "removed by moderator"
	}
	view["tombstone"] = map[string]any{
		"removed": true,
		"reason":  reason,
	}
}

// SQLRestrictionReader reads active moderation restrictions from a database/sql
// connection (SQLite or Postgres). Where the table is a tenant's (#923), it
// reads those of the context's tenant, and finds none with no tenant.
type SQLRestrictionReader struct {
	DB       *sql.DB
	Table    string
	Postgres bool

	scopes scopes
}

type sqliteORM interface {
	SQL() *sql.DB
}

type pgxQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

type pgxRestrictionReader struct {
	db     pgxQuerier
	table  string
	scopes scopes
}

func (r *pgxRestrictionReader) ActiveRestriction(ctx context.Context, subjects []string, scopeID string, now time.Time) (*ActiveRestriction, error) {
	if r == nil || r.db == nil || len(subjects) == 0 {
		return nil, nil
	}
	scoped, err := r.scoped(ctx)
	if err != nil {
		return nil, err
	}
	if !scoped {
		return r.active(ctx, r.db, "", subjects, scopeID, now)
	}
	var active *ActiveRestriction
	err = r.withinTenant(ctx, func(ctx context.Context, q pgxQuerier) error {
		tenant := tenantOf(ctx)
		if tenant == "" {
			return nil
		}
		active, err = r.active(ctx, q, tenant, subjects, scopeID, now)
		return err
	})
	return active, err
}

// active reads the active restriction on db, in tenant where the table is a
// tenant's.
func (r *pgxRestrictionReader) active(ctx context.Context, db pgxQuerier, tenant string, subjects []string, scopeID string, now time.Time) (*ActiveRestriction, error) {
	args := []any{storedForms(subjects...), scopeID, now.UTC().Format(time.RFC3339Nano)}
	q := fmt.Sprintf(
		`SELECT id::text, scope_id, principal_id::text, kind::text, sanitized_reason, expires_at
		 FROM %s
		 WHERE principal_id::text = ANY($1)
		   AND (scope_id = $2 OR scope_id = '')
		   AND revoked_at IS NULL
		   AND starts_at <= $3::timestamptz
		   AND (expires_at IS NULL OR expires_at > $3::timestamptz)%s
		 ORDER BY CASE WHEN kind::text = 'ban' THEN 0 ELSE 1 END, starts_at DESC
		 LIMIT 1`,
		sqldialect.QuoteIdent(r.table), andTenant(true, tenant, &args),
	)
	rows, err := db.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	var rec ActiveRestriction
	var expires sql.NullTime
	if err := rows.Scan(&rec.ID, &rec.ScopeID, &rec.PrincipalID, &rec.Kind, &rec.SanitizedReason, &expires); err != nil {
		return nil, err
	}
	if expires.Valid {
		t := expires.Time.UTC()
		rec.ExpiresAt = &t
	}
	return &rec, nil
}

// NewORMRestrictions returns a RestrictionReader over a generated Go ORM
// database (*orm.Database on Postgres, *orm.SQLiteDatabase on SQLite) or *sql.DB.
// Where the table is a tenant's (#923), it reads those of the context's
// tenant, or the one the database is bound to, and finds none with no tenant.
func NewORMRestrictions(db any, table string) RestrictionReader {
	switch d := db.(type) {
	case sqliteORM:
		reader := &SQLRestrictionReader{DB: d.SQL(), Table: table, Postgres: false}
		tenants, ok := db.(sqliteTenantORM)
		if !ok {
			return reader
		}
		return RestrictionReaderFunc(func(ctx context.Context, subjects []string, scopeID string, now time.Time) (active *ActiveRestriction, err error) {
			err = tenants.WithinTenant(ctx, func(ctx context.Context, _ *sql.DB) error {
				active, err = reader.ActiveRestriction(ctx, subjects, scopeID, now)
				return err
			})
			return active, err
		})
	case *sql.DB:
		return &SQLRestrictionReader{DB: d, Table: table, Postgres: false}
	case pgxQuerier:
		return &pgxRestrictionReader{db: d, table: table}
	default:
		return nil
	}
}

func (r *SQLRestrictionReader) ActiveRestriction(ctx context.Context, subjects []string, scopeID string, now time.Time) (*ActiveRestriction, error) {
	if len(subjects) == 0 || r.DB == nil {
		return nil, nil
	}
	var active *ActiveRestriction
	err := within(ctx, r.DB, r.Postgres, func(q querier) error {
		scoped, err := r.scopes.of(ctx, q, r.Postgres, r.Table)
		if err != nil {
			return err
		}
		tenant := ""
		if scoped {
			if tenant = tenantOf(ctx); tenant == "" {
				return nil
			}
		}
		active, err = r.active(ctx, q, tenant, subjects, scopeID, now)
		return err
	})
	return active, err
}

// active reads the active restriction on q, in tenant where the table is a
// tenant's.
func (r *SQLRestrictionReader) active(ctx context.Context, q querier, tenant string, subjects []string, scopeID string, now time.Time) (*ActiveRestriction, error) {
	principals := storedForms(subjects...)
	placeholders := make([]string, len(principals))
	args := make([]any, 0, len(principals)+2)
	for i, s := range principals {
		placeholders[i] = mark(r.Postgres, i+1)
		args = append(args, s)
	}
	args = append(args, scopeID)
	scopePlaceholder := mark(r.Postgres, len(args))

	query := fmt.Sprintf(
		`SELECT id, scope_id, principal_id, kind, sanitized_reason, starts_at, expires_at, revoked_at FROM %s WHERE principal_id IN (%s) AND revoked_at IS NULL AND (scope_id = '' OR scope_id = %s)%s`,
		sqldialect.QuoteIdent(r.Table), strings.Join(placeholders, ", "), scopePlaceholder, andTenant(r.Postgres, tenant, &args),
	)
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var best *ActiveRestriction
	for rows.Next() {
		var (
			id, scope, principal, kind, reason string
			startsRaw                          string
			expiresRaw, revokedRaw             sql.NullString
		)
		if err := rows.Scan(&id, &scope, &principal, &kind, &reason, &startsRaw, &expiresRaw, &revokedRaw); err != nil {
			return nil, err
		}
		if revokedRaw.Valid && revokedRaw.String != "" {
			continue
		}
		if t, err := parseTS(startsRaw); err == nil && t.After(now) {
			continue
		}
		var expPtr *time.Time
		if expiresRaw.Valid && expiresRaw.String != "" {
			if t, err := parseTS(expiresRaw.String); err == nil {
				if !t.After(now) {
					continue
				}
				expPtr = &t
			}
		}
		cand := &ActiveRestriction{
			ID:              id,
			ScopeID:         scope,
			PrincipalID:     principal,
			Kind:            kind,
			SanitizedReason: reason,
		}
		if kind != "ban" {
			cand.ExpiresAt = expPtr
		}
		if best == nil || (cand.Kind == "ban" && best.Kind != "ban") {
			best = cand
		} else if cand.Kind == "timeout" && best.Kind == "timeout" && cand.ExpiresAt != nil && (best.ExpiresAt == nil || cand.ExpiresAt.After(*best.ExpiresAt)) {
			best = cand
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return best, nil
}

func parseTS(raw string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05.999999999-07:00", "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("cannot parse timestamp %q", raw)
}

// TargetConfig describes a reportable table implementing Moderation. The
// service reads from the table whether KeyColumn holds a UUID.
type TargetConfig struct {
	Table               string
	SQLTable            string
	KeyColumn           string
	Reasons             []string
	ModeratorPermission string
	EscalatePermission  string
	OwnerPermission     string
	TombstoneField      string
	AuthorField         string
	AuthorColumn        string
}

// Notifier dispatches best-effort closed-loop notices after commit.
type Notifier interface {
	Notify(ctx context.Context, kind string, recipient string, payload map[string]any) error
}

// NotifierFunc adapts a function to Notifier.
type NotifierFunc func(ctx context.Context, kind string, recipient string, payload map[string]any) error

func (f NotifierFunc) Notify(ctx context.Context, kind string, recipient string, payload map[string]any) error {
	return f(ctx, kind, recipient, payload)
}

// ServiceOptions configures Service.
type ServiceOptions struct {
	DB                *sql.DB
	Postgres          bool
	ReportsTable      string
	RestrictionsTable string
	AuditTable        string
	EscalationsTable  string
	Targets           map[string]TargetConfig
	// ReadTarget reads the row a report names as its caller sees it, nil for
	// none or one they may not see. Without it a report reads the stored row.
	// A row it answers without its author has the stored row's.
	ReadTarget func(ctx context.Context, actor session.Caller, targetType, targetID string) (map[string]any, error)
	// PermissionsOf answers the permissions a restriction's target holds,
	// which refuse the restriction of a moderator's peer and of an owner.
	// principalID is the author as the row's column holds it, a UUID in
	// either form.
	PermissionsOf   func(ctx context.Context, principalID, scopeID string) ([]string, error)
	Notifier        Notifier
	MemoryStore     memorystore.Store
	Now             func() time.Time
	OnBestEffortErr func(phase string, err error)
}

// Service implements Report, Queue, and Act over SQLite or Postgres. Over a
// tenant's tables (#923), which their tenant_id column tells, each reads and
// writes the rows of the context's tenant, and is refused, 403, with none.
type Service struct {
	opts   ServiceOptions
	reader *SQLRestrictionReader
	// uuidKeys holds, by a target's SQL table, whether its key column is a
	// UUID on Postgres, once a statement has asked.
	uuidKeys sync.Map
	scopes   scopes
}

// NewService creates a moderation Service.
func NewService(opts ServiceOptions) *Service {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Service{
		opts: opts,
		reader: &SQLRestrictionReader{
			DB:       opts.DB,
			Table:    opts.RestrictionsTable,
			Postgres: opts.Postgres,
		},
	}
}

// Reader returns the RestrictionReader backed by the service's restrictions table.
func (s *Service) Reader() RestrictionReader { return s.reader }

func (s *Service) ph(i int) string {
	return mark(s.opts.Postgres, i)
}

// authorOf is row's author, by the target's field or its column, or "".
func (t TargetConfig) authorOf(row map[string]any) string {
	for _, name := range []string{t.AuthorField, t.AuthorColumn} {
		if raw := row[name]; raw != nil && fmt.Sprint(raw) != "" {
			return fmt.Sprint(raw)
		}
	}
	return ""
}

// IdentityPermissions is ServiceOptions.PermissionsOf over an identity
// store's UserRoles: the permissions of the roles a user holds now, and none
// for someone who is no user of the store.
func IdentityPermissions(userRoles func(ctx context.Context, userID string) ([]identity.Role, error)) func(ctx context.Context, principalID, scopeID string) ([]string, error) {
	return func(ctx context.Context, principalID, _ string) ([]string, error) {
		roles, err := userRoles(ctx, principalID)
		if errors.Is(err, identity.ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		var permissions []string
		for _, role := range roles {
			permissions = append(permissions, role.Permissions...)
		}
		return permissions, nil
	}
}

// ReportInput is the input to Service.Report.
type ReportInput struct {
	ScopeID    string
	TargetType string
	TargetID   string
	Reason     string
	Note       string
}

// ReportReceipt is the non-leaking receipt returned to the reporter.
type ReportReceipt struct {
	ReportID string `json:"reportId"`
	Status   string `json:"status"`
}

// Report submits a private abuse report if the caller can read the target row.
func (s *Service) Report(ctx context.Context, actor session.Caller, in ReportInput) (*ReportReceipt, error) {
	if actor.Subject == "" {
		return nil, &ProblemError{Status: http.StatusUnauthorized, Code: "unauthorized", Message: "Authentication required"}
	}
	target, ok := s.opts.Targets[in.TargetType]
	if !ok {
		return nil, &ProblemError{Status: http.StatusNotFound, Code: "not_found", Message: "Target type not found"}
	}
	validReason := false
	for _, r := range target.Reasons {
		if r == in.Reason {
			validReason = true
			break
		}
	}
	if !validReason {
		return nil, &ProblemError{Status: http.StatusBadRequest, Code: "bad_request", Message: fmt.Sprintf("Invalid moderation reason %q", in.Reason)}
	}
	// The host reads before the service takes a connection, since it may read
	// through the same pool.
	var seen map[string]any
	if s.opts.ReadTarget != nil {
		var err error
		if seen, err = s.opts.ReadTarget(ctx, actor, in.TargetType, in.TargetID); err != nil {
			return nil, err
		}
	}
	var receipt *ReportReceipt
	err := within(ctx, s.opts.DB, s.opts.Postgres, func(q querier) error {
		row := seen
		if s.opts.ReadTarget == nil {
			var err error
			if row, err = s.readTarget(ctx, q, target, in.TargetID); err != nil {
				return err
			}
		}
		if row == nil {
			return &ProblemError{Status: http.StatusNotFound, Code: "not_found", Message: fmt.Sprintf("%s %s not found", in.TargetType, in.TargetID)}
		}
		var err error
		receipt, err = s.insertReport(ctx, q, actor, target, row, in)
		return err
	})
	if err != nil {
		return nil, err
	}
	return receipt, nil
}

// insertReport writes actor's report of the target whose row is row.
func (s *Service) insertReport(ctx context.Context, q querier, actor session.Caller, target TargetConfig, row map[string]any, in ReportInput) (*ReportReceipt, error) {
	author := target.authorOf(row)
	if author == "" && s.opts.ReadTarget != nil {
		// The caller's row may leave its author out, as a generated ORM's
		// does a relation's key.
		stored, err := s.readTarget(ctx, q, target, in.TargetID)
		if err != nil {
			return nil, err
		}
		author = target.authorOf(stored)
	}
	authorID := sql.NullString{String: author, Valid: author != ""}

	var note sql.NullString
	if in.Note != "" {
		note = sql.NullString{String: in.Note, Valid: true}
	}
	reportID := uuid.NewString()
	nowIso := s.opts.Now().UTC().Format(time.RFC3339Nano)
	if err := s.insert(ctx, q, s.opts.ReportsTable, []cell{
		{"id", reportID}, {"scope_id", in.ScopeID}, {"target_type", in.TargetType}, {"target_id", in.TargetID},
		{"target_author_id", authorID}, {"reporter_id", actor.Subject}, {"reason", in.Reason}, {"note", note},
		{"status", "open"}, {"created_at", nowIso},
	}); err != nil {
		if isUniqueErr(err) {
			return nil, &ProblemError{Status: http.StatusConflict, Code: CodeDuplicateReport, Message: "You already have an open report on this item"}
		}
		return nil, err
	}
	return &ReportReceipt{ReportID: reportID, Status: "open"}, nil
}

// QueueItem is one grouped target in the moderator report queue.
type QueueItem struct {
	TargetType       string        `json:"targetType"`
	TargetID         string        `json:"targetId"`
	TargetAuthorID   string        `json:"targetAuthorId,omitempty"`
	ReportCount      int           `json:"reportCount"`
	LatestReportedAt string        `json:"latestReportedAt"`
	Reasons          []string      `json:"reasons"`
	Reports          []QueueReport `json:"reports"`
	AuthorHistory    AuthorHistory `json:"authorHistory"`
}

// QueueReport is one open report inside a QueueItem.
type QueueReport struct {
	ID         string `json:"id"`
	ReporterID string `json:"reporterId"`
	Reason     string `json:"reason"`
	Note       string `json:"note,omitempty"`
	CreatedAt  string `json:"createdAt"`
}

// AuthorHistory summarizes prior and active restrictions on the target author.
type AuthorHistory struct {
	PriorRestrictionsCount     int    `json:"priorRestrictionsCount"`
	ActiveRestrictionKind      string `json:"activeRestrictionKind,omitempty"`
	ActiveRestrictionExpiresAt string `json:"activeRestrictionExpiresAt,omitempty"`
}

// Queue lists open reports grouped by (target_type, target_id), newest first.
func (s *Service) Queue(ctx context.Context, actorPerms []string, scopeID, targetType string) ([]QueueItem, error) {
	items, _, err := s.queue(ctx, actorPerms, scopeID, targetType, 0, 0)
	return items, err
}

// queueCursor is the position of a page of the queue: how many items come
// before it.
type queueCursor struct {
	Offset *int `json:"offset"`
}

// QueuePage is the page of Queue that page asks for: what the generated
// GET /api/moderation/queue route answers.
func (s *Service) QueuePage(ctx context.Context, actorPerms []string, scopeID, targetType string, page paging.Request) (paging.Page[QueueItem], error) {
	none := paging.Page[QueueItem]{}
	offset := 0
	if page.Cursor != "" {
		var cursor queueCursor
		if err := paging.DecodeCursor(page.Cursor, &cursor); err != nil {
			return none, err
		}
		if cursor.Offset == nil || *cursor.Offset < 0 {
			return none, paging.RefusedCursor()
		}
		offset = *cursor.Offset
	}
	limit := page.Limit
	if limit <= 0 {
		limit = 20
	}
	items, more, err := s.queue(ctx, actorPerms, scopeID, targetType, offset, limit)
	if err != nil {
		return none, err
	}
	if !more {
		return paging.Last(items), nil
	}
	following := offset + limit
	next, err := paging.EncodeCursor(queueCursor{Offset: &following})
	if err != nil {
		return none, err
	}
	return paging.More(items, next), nil
}

// queue is the limit items of the queue after the first offset, all of them
// for a limit of 0, and whether more follow.
func (s *Service) queue(ctx context.Context, actorPerms []string, scopeID, targetType string, offset, limit int) (items []QueueItem, more bool, err error) {
	if targetType != "" {
		if cfg, ok := s.opts.Targets[targetType]; ok && !session.HasAnyPermission(actorPerms, []string{cfg.ModeratorPermission}) {
			return nil, false, &ProblemError{Status: http.StatusForbidden, Code: "forbidden", Message: "Insufficient permissions"}
		}
	} else {
		for _, cfg := range s.opts.Targets {
			if !session.HasAnyPermission(actorPerms, []string{cfg.ModeratorPermission}) {
				return nil, false, &ProblemError{Status: http.StatusForbidden, Code: "forbidden", Message: "Insufficient permissions"}
			}
			break
		}
	}

	err = within(ctx, s.opts.DB, s.opts.Postgres, func(q querier) error {
		items, more, err = s.readQueue(ctx, q, scopeID, targetType, offset, limit)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	return items, more, nil
}

// readQueue is queue's reads, on q.
func (s *Service) readQueue(ctx context.Context, q querier, scopeID, targetType string, offset, limit int) (items []QueueItem, more bool, err error) {
	tenant, err := s.tenantOver(ctx, q, s.opts.ReportsTable)
	if err != nil {
		return nil, false, err
	}
	args := []any{scopeID, "open"}
	where := fmt.Sprintf("scope_id = %s AND status = %s", s.ph(1), s.ph(2))
	if targetType != "" {
		args = append(args, targetType)
		where += fmt.Sprintf(" AND target_type = %s", s.ph(len(args)))
	}
	where += andTenant(s.opts.Postgres, tenant, &args)
	openQ := fmt.Sprintf(`SELECT id, target_type, target_id, target_author_id, reporter_id, reason, note, created_at FROM %s WHERE %s ORDER BY created_at DESC, id DESC`, sqldialect.QuoteIdent(s.opts.ReportsTable), where)
	rows, err := q.QueryContext(ctx, openQ, args...)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rows.Close() }()

	type acc struct {
		item    QueueItem
		reasons map[string]bool
	}
	grouped := map[string]*acc{}
	var order []string
	for rows.Next() {
		var id, tType, tID, reporter, reason, created string
		var author, note sql.NullString
		if err := rows.Scan(&id, &tType, &tID, &author, &reporter, &reason, &note, &created); err != nil {
			return nil, false, err
		}
		key := tType + "\x00" + tID
		g, ok := grouped[key]
		if !ok {
			g = &acc{
				item: QueueItem{
					TargetType:       tType,
					TargetID:         tID,
					TargetAuthorID:   author.String,
					LatestReportedAt: created,
				},
				reasons: map[string]bool{},
			}
			grouped[key] = g
			order = append(order, key)
		}
		if g.item.TargetAuthorID == "" && author.Valid {
			g.item.TargetAuthorID = author.String
		}
		g.reasons[reason] = true
		g.item.Reports = append(g.item.Reports, QueueReport{
			ID:         id,
			ReporterID: reporter,
			Reason:     reason,
			Note:       note.String,
			CreatedAt:  created,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	order = order[min(offset, len(order)):]
	if limit > 0 && len(order) > limit {
		order, more = order[:limit], true
	}

	now := s.opts.Now()
	out := make([]QueueItem, 0, len(order))
	for _, key := range order {
		g := grouped[key]
		g.item.ReportCount = len(g.item.Reports)
		for r := range g.reasons {
			g.item.Reasons = append(g.item.Reasons, r)
		}
		sort.Strings(g.item.Reasons)
		if g.item.TargetAuthorID != "" {
			if g.item.AuthorHistory, err = s.authorHistory(ctx, q, g.item.TargetAuthorID, scopeID, now); err != nil {
				return nil, false, err
			}
		}
		out = append(out, g.item)
	}
	return out, more, nil
}

// authorHistory is the restrictions author has had in scopeID, and the one
// active at now.
func (s *Service) authorHistory(ctx context.Context, q querier, author, scopeID string, now time.Time) (AuthorHistory, error) {
	var history AuthorHistory
	tenant, err := s.tenantOver(ctx, q, s.opts.RestrictionsTable)
	if err != nil {
		return history, err
	}
	var marks []string
	var args []any
	for i, form := range storedForms(author) {
		marks = append(marks, s.ph(i+1))
		args = append(args, form)
	}
	args = append(args, scopeID)
	where := fmt.Sprintf("principal_id IN (%s) AND (scope_id = '' OR scope_id = %s)", strings.Join(marks, ", "), s.ph(len(args)))
	where += andTenant(s.opts.Postgres, tenant, &args)
	countQ := fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE %s`, sqldialect.QuoteIdent(s.opts.RestrictionsTable), where)
	if err := q.QueryRowContext(ctx, countQ, args...).Scan(&history.PriorRestrictionsCount); err != nil {
		return history, err
	}
	active, err := s.reader.active(ctx, q, tenant, []string{author}, scopeID, now)
	if err != nil || active == nil {
		return history, err
	}
	history.ActiveRestrictionKind = active.Kind
	if active.ExpiresAt != nil {
		history.ActiveRestrictionExpiresAt = active.ExpiresAt.UTC().Format(time.RFC3339Nano)
	}
	return history, nil
}

// ActInput is the payload for an atomic moderation decision.
type ActInput struct {
	ScopeID         string   `json:"scopeId,omitempty"`
	TargetType      string   `json:"targetType"`
	TargetID        string   `json:"targetId"`
	ReportIDs       []string `json:"reportIds,omitempty"`
	Action          string   `json:"action"` // dismiss|remove|timeout|ban|escalate
	DurationSeconds int64    `json:"durationSeconds,omitempty"`
	SanitizedReason string   `json:"sanitizedReason"`
	InternalNote    string   `json:"internalNote,omitempty"`
}

// ActResult is the result of an atomic moderation decision.
type ActResult struct {
	DecisionID        string   `json:"decisionId"`
	Action            string   `json:"action"`
	TargetType        string   `json:"targetType"`
	TargetID          string   `json:"targetId"`
	ResolvedReportIDs []string `json:"resolvedReportIds"`
	RestrictionID     string   `json:"restrictionId,omitempty"`
	ExpiresAt         string   `json:"expiresAt,omitempty"`
	EscalationID      string   `json:"escalationId,omitempty"`
}

// Act executes an atomic moderation decision and dispatches best-effort notices
// and MemoryStore ban revocations after commit.
func (s *Service) Act(ctx context.Context, actor session.Caller, actorPerms []string, in ActInput) (*ActResult, error) {
	target, ok := s.opts.Targets[in.TargetType]
	if !ok {
		return nil, &ProblemError{Status: http.StatusNotFound, Code: "not_found", Message: "Unknown moderation target"}
	}
	if !session.HasAnyPermission(actorPerms, []string{target.ModeratorPermission}) {
		return nil, &ProblemError{Status: http.StatusForbidden, Code: "forbidden", Message: "Insufficient permissions"}
	}
	if in.Action == "escalate" {
		escPerm := target.EscalatePermission
		if escPerm == "" {
			escPerm = target.ModeratorPermission
		}
		if !session.HasAnyPermission(actorPerms, []string{escPerm}) {
			return nil, &ProblemError{Status: http.StatusForbidden, Code: "forbidden", Message: "Insufficient escalate permission"}
		}
		if s.opts.EscalationsTable == "" {
			return nil, &ProblemError{Status: http.StatusInternalServerError, Code: "internal_error", Message: "Escalations queue is not configured"}
		}
	}
	if strings.TrimSpace(in.SanitizedReason) == "" {
		return nil, &ProblemError{Status: http.StatusBadRequest, Code: "bad_request", Message: "sanitizedReason is required"}
	}
	if in.Action == "timeout" && in.DurationSeconds <= 0 {
		return nil, &ProblemError{Status: http.StatusBadRequest, Code: "bad_request", Message: "timeout requires a positive durationSeconds"}
	}

	var about decided
	if err := within(ctx, s.opts.DB, s.opts.Postgres, func(q querier) (err error) {
		about, err = s.readDecided(ctx, q, target, in)
		return err
	}); err != nil {
		return nil, err
	}
	targetAuthorID, resolvedIDs := about.author, about.reports

	if in.Action == "timeout" || in.Action == "ban" {
		if targetAuthorID == "" {
			return nil, &ProblemError{Status: http.StatusBadRequest, Code: "bad_request", Message: "Target has no resolvable author principal"}
		}
		var targetPerms []string
		if s.opts.PermissionsOf != nil {
			var err error
			targetPerms, err = s.opts.PermissionsOf(ctx, targetAuthorID, in.ScopeID)
			if err != nil {
				return nil, err
			}
		}
		if err := CheckRestrictionHierarchy(actor.Subject, actorPerms, targetAuthorID, targetPerms, target.ModeratorPermission, target.OwnerPermission); err != nil {
			return nil, err
		}
	}

	now := s.opts.Now().UTC()
	nowIso := now.Format(time.RFC3339Nano)
	decisionID := uuid.NewString()
	var restrictionID, expiresAtIso, escalationID string
	nextStatus := "resolved"
	switch in.Action {
	case "dismiss":
		nextStatus = "dismissed"
	case "escalate":
		nextStatus = "escalated"
	}
	reportIDsJSON, err := json.Marshal(nonNilSlice(resolvedIDs))
	if err != nil {
		return nil, err
	}
	noteArg := sql.NullString{String: in.InternalNote, Valid: in.InternalNote != ""}

	if err := transact(ctx, s.opts.DB, s.opts.Postgres, func(tx querier) error {
		switch in.Action {
		case "remove":
			if about.key == "" {
				break
			}
			tenant, err := s.tenantOver(ctx, tx, target.SQLTable)
			if err != nil {
				return err
			}
			args := []any{nowIso, in.SanitizedReason, actor.Subject, about.key}
			q := fmt.Sprintf(`UPDATE %s SET moderation_removed_at = %s, moderation_tombstone_reason = %s, moderation_removed_by = %s WHERE %s = %s%s`, sqldialect.QuoteIdent(target.SQLTable), s.ph(1), s.ph(2), s.ph(3), sqldialect.QuoteIdent(target.keyColumn()), s.ph(4), andTenant(s.opts.Postgres, tenant, &args))
			if _, err := tx.ExecContext(ctx, q, args...); err != nil {
				return err
			}
		case "timeout", "ban":
			restrictionID = uuid.NewString()
			var expArg sql.NullString
			if in.Action == "timeout" {
				expiresAtIso = now.Add(time.Duration(in.DurationSeconds) * time.Second).Format(time.RFC3339Nano)
				expArg = sql.NullString{String: expiresAtIso, Valid: true}
			}
			if err := s.insert(ctx, tx, s.opts.RestrictionsTable, []cell{
				{"id", restrictionID}, {"scope_id", in.ScopeID}, {"principal_id", targetAuthorID}, {"kind", in.Action},
				{"sanitized_reason", in.SanitizedReason}, {"internal_note", noteArg}, {"issued_by", actor.Subject},
				{"starts_at", nowIso}, {"expires_at", expArg},
			}); err != nil {
				return err
			}
		case "escalate":
			escalationID = uuid.NewString()
			snapshot := about.row
			if snapshot == nil {
				snapshot = map[string]any{}
			}
			snapshotJSON, err := json.Marshal(snapshot)
			if err != nil {
				return err
			}
			// A message of the queue, a column per field: the queue's own columns
			// take their defaults, so it is due at once.
			if err := s.insert(ctx, tx, s.opts.EscalationsTable, []cell{
				{"id", escalationID}, {"report_ids", string(reportIDsJSON)}, {"scope_id", in.ScopeID},
				{"target_type", in.TargetType}, {"target_id", in.TargetID}, {"target_snapshot", string(snapshotJSON)},
				{"escalated_by", actor.Subject}, {"reason", in.SanitizedReason}, {"internal_note", noteArg},
			}); err != nil {
				return err
			}
		case "dismiss":
		default:
			return &ProblemError{Status: http.StatusBadRequest, Code: "bad_request", Message: fmt.Sprintf("Unsupported moderation action %q", in.Action)}
		}

		tenant, err := s.tenantOver(ctx, tx, s.opts.ReportsTable)
		if err != nil {
			return err
		}
		for _, id := range resolvedIDs {
			args := []any{nextStatus, nowIso, actor.Subject, id, "open"}
			q := fmt.Sprintf(`UPDATE %s SET status = %s, resolved_at = %s, resolved_by = %s WHERE id = %s AND status = %s%s`, sqldialect.QuoteIdent(s.opts.ReportsTable), s.ph(1), s.ph(2), s.ph(3), s.ph(4), s.ph(5), andTenant(s.opts.Postgres, tenant, &args))
			if _, err := tx.ExecContext(ctx, q, args...); err != nil {
				return err
			}
		}

		var restrictedArg sql.NullString
		if in.Action == "timeout" || in.Action == "ban" {
			restrictedArg = sql.NullString{String: targetAuthorID, Valid: true}
		}
		return s.insert(ctx, tx, s.opts.AuditTable, []cell{
			{"id", decisionID}, {"scope_id", in.ScopeID}, {"decision_kind", in.Action}, {"actor_id", actor.Subject},
			{"target_type", in.TargetType}, {"target_id", in.TargetID}, {"restricted_principal_id", restrictedArg},
			{"sanitized_reason", in.SanitizedReason}, {"internal_reason", noteArg}, {"report_ids", string(reportIDsJSON)},
			{"enforced_at", nowIso},
		})
	}); err != nil {
		return nil, err
	}

	// Best-effort post-commit side effects: never fail or roll back enforcement.
	if in.Action == "ban" && targetAuthorID != "" {
		PublishBanRevocation(ctx, s.opts.MemoryStore, BanRevocationEvent{
			Kind:        "ban",
			PrincipalID: targetAuthorID,
			ScopeID:     in.ScopeID,
			Reason:      in.SanitizedReason,
			RevokedAt:   nowIso,
		}, func(err error) {
			if s.opts.OnBestEffortErr != nil {
				s.opts.OnBestEffortErr("revocation", err)
			}
		})
	}
	if s.opts.Notifier != nil {
		if (in.Action == "timeout" || in.Action == "ban") && targetAuthorID != "" {
			var expVal any
			if expiresAtIso != "" {
				expVal = expiresAtIso
			}
			if err := s.opts.Notifier.Notify(ctx, "moderation.restricted", targetAuthorID, map[string]any{
				"kind":            in.Action,
				"sanitizedReason": in.SanitizedReason,
				"expiresAt":       expVal,
				"targetType":      in.TargetType,
				"targetId":        in.TargetID,
			}); err != nil && s.opts.OnBestEffortErr != nil {
				s.opts.OnBestEffortErr("notifier", err)
			}
		}
		reporters := slices.Sorted(maps.Keys(about.reporters))
		for _, rep := range reporters {
			if err := s.opts.Notifier.Notify(ctx, "moderation.reportResolved", rep, map[string]any{
				"outcome":    nextStatus,
				"targetType": in.TargetType,
				"targetId":   in.TargetID,
			}); err != nil && s.opts.OnBestEffortErr != nil {
				s.opts.OnBestEffortErr("notifier", err)
			}
		}
	}

	return &ActResult{
		DecisionID:        decisionID,
		Action:            in.Action,
		TargetType:        in.TargetType,
		TargetID:          in.TargetID,
		ResolvedReportIDs: nonNilSlice(resolvedIDs),
		RestrictionID:     restrictionID,
		ExpiresAt:         expiresAtIso,
		EscalationID:      escalationID,
	}, nil
}

// decided is what a decision is about: its target's row by column, nil for
// one that is gone, and the row's key where the decision removes it; the
// target's author, by the row or else its reports; and the open reports the
// decision resolves, with who made them.
type decided struct {
	row       map[string]any
	key       string
	author    string
	reports   []string
	reporters map[string]bool
}

func (s *Service) readDecided(ctx context.Context, q querier, target TargetConfig, in ActInput) (decided, error) {
	about := decided{reporters: map[string]bool{}}
	row, err := s.readTarget(ctx, q, target, in.TargetID)
	if err != nil {
		return about, err
	}
	about.row = row
	if raw := row[target.AuthorField]; raw != nil {
		about.author = fmt.Sprint(raw)
	} else if target.AuthorColumn != "" && row[target.AuthorColumn] != nil {
		about.author = fmt.Sprint(row[target.AuthorColumn])
	}
	if in.Action == "remove" {
		if about.key, err = s.targetKey(ctx, q, target, in.TargetID); err != nil {
			return about, err
		}
	}

	// A report holds the target's id as its reporter gave it, in either form
	// of a UUID.
	tenant, err := s.tenantOver(ctx, q, s.opts.ReportsTable)
	if err != nil {
		return about, err
	}
	forms, err := s.keyForms(ctx, q, target, in.TargetID)
	if err != nil {
		return about, err
	}
	args := []any{in.ScopeID, in.TargetType, "open"}
	var targetIDs []string
	for _, form := range forms {
		args = append(args, form)
		targetIDs = append(targetIDs, s.ph(len(args)))
	}
	reportsQ := fmt.Sprintf(`SELECT id, reporter_id, target_author_id FROM %s WHERE scope_id = %s AND target_type = %s AND status = %s AND target_id IN (%s)%s`, sqldialect.QuoteIdent(s.opts.ReportsTable), s.ph(1), s.ph(2), s.ph(3), strings.Join(targetIDs, ", "), andTenant(s.opts.Postgres, tenant, &args))
	rows, err := q.QueryContext(ctx, reportsQ, args...)
	if err != nil {
		return about, err
	}
	defer func() { _ = rows.Close() }()
	named := storedForms(in.ReportIDs...)
	for rows.Next() {
		var id, reporter string
		var author sql.NullString
		if err := rows.Scan(&id, &reporter, &author); err != nil {
			return about, err
		}
		if len(named) > 0 && !slices.Contains(named, id) {
			continue
		}
		about.reports = append(about.reports, id)
		if reporter != "" {
			about.reporters[reporter] = true
		}
		if about.author == "" && author.Valid {
			about.author = author.String
		}
	}
	return about, rows.Err()
}

func (t TargetConfig) keyColumn() string {
	if t.KeyColumn == "" {
		return "id"
	}
	return t.KeyColumn
}

// keyedByUUID reports whether target's key column is a UUID on Postgres,
// which refuses a base62 text as one. SQLite holds each key as a text, so
// the column does not say.
func (s *Service) keyedByUUID(ctx context.Context, q querier, target TargetConfig) (bool, error) {
	if held, ok := s.uuidKeys.Load(target.SQLTable); ok {
		return held.(bool), nil
	}
	rows, err := q.QueryContext(ctx, fmt.Sprintf(`SELECT %s FROM %s LIMIT 0`, sqldialect.QuoteIdent(target.keyColumn()), sqldialect.QuoteIdent(target.SQLTable)))
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	columns, err := rows.ColumnTypes()
	if err != nil {
		return false, err
	}
	held := columns[0].DatabaseTypeName() == "UUID"
	s.uuidKeys.Store(target.SQLTable, held)
	return held, nil
}

// keyForms are the texts a report or a row of target may hold the key id by:
// on Postgres id alone unless the key is a UUID, and on SQLite, whose column
// does not say, id and the other form of a UUID.
func (s *Service) keyForms(ctx context.Context, q querier, target TargetConfig, id string) ([]string, error) {
	if s.opts.Postgres {
		held, err := s.keyedByUUID(ctx, q, target)
		if err != nil {
			return nil, err
		}
		if !held {
			return []string{id}, nil
		}
	}
	if forms := storedForms(id); len(forms) > 0 {
		return forms, nil
	}
	return []string{id}, nil
}

// targetKey is the key of the row of target id names, as its column holds
// it: a UUID hyphenated. It is empty when id names no row a statement can
// look for.
func (s *Service) targetKey(ctx context.Context, q querier, target TargetConfig, id string) (string, error) {
	if s.opts.Postgres {
		held, err := s.keyedByUUID(ctx, q, target)
		if err != nil || !held {
			return id, err
		}
		return rowrefs.UUIDToDB(id), nil
	}
	// A text key is matched as it is before a UUID it is only shaped as.
	forms := storedForms(id)
	if len(forms) == 0 {
		return "", nil
	}
	tenant, err := s.tenantOver(ctx, q, target.SQLTable)
	if err != nil {
		return "", err
	}
	marks, args := make([]string, len(forms)), make([]any, len(forms), len(forms)+2)
	for i, form := range forms {
		marks[i], args[i] = "?", form
	}
	column := sqldialect.QuoteIdent(target.keyColumn())
	keyQ := fmt.Sprintf(`SELECT CAST(%s AS TEXT) FROM %s WHERE %s IN (%s)%s ORDER BY %s = ? DESC LIMIT 1`, column, sqldialect.QuoteIdent(target.SQLTable), column, strings.Join(marks, ", "), andTenant(false, tenant, &args), column)
	var key string
	err = q.QueryRowContext(ctx, keyQ, append(args, id)...).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return key, err
}

// readTarget is the row of target id names, by column, nil for none,
// whoever sees it.
func (s *Service) readTarget(ctx context.Context, q querier, target TargetConfig, id string) (map[string]any, error) {
	tenant, err := s.tenantOver(ctx, q, target.SQLTable)
	if err != nil {
		return nil, err
	}
	key, err := s.targetKey(ctx, q, target, id)
	if err != nil || key == "" {
		return nil, err
	}
	args := []any{key}
	rowQ := fmt.Sprintf(`SELECT * FROM %s WHERE %s = %s%s LIMIT 1`, sqldialect.QuoteIdent(target.SQLTable), sqldialect.QuoteIdent(target.keyColumn()), s.ph(1), andTenant(s.opts.Postgres, tenant, &args))
	rows, err := q.QueryContext(ctx, rowQ, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	if !rows.Next() {
		return nil, rows.Err()
	}
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := rows.Scan(ptrs...); err != nil {
		return nil, err
	}
	out := make(map[string]any, len(cols))
	for i, c := range cols {
		if b, ok := vals[i].([]byte); ok {
			out[c] = string(b)
		} else {
			out[c] = vals[i]
		}
	}
	return out, nil
}

func isUniqueErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint") || strings.Contains(msg, "duplicate key") || strings.Contains(msg, "23505")
}

func nonNilSlice(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// WriteError writes a ProblemError (or 500 for unexpected errors) as RFC 9457 JSON.
func WriteError(w http.ResponseWriter, err error) {
	var pe *ProblemError
	if errors.As(err, &pe) {
		if pe.Details != nil {
			response.ErrorWithDetails(w, pe.Status, pe.Message, pe.Code, pe.Details)
			return
		}
		response.Error(w, pe.Status, pe.Message, pe.Code)
		return
	}
	response.Error(w, http.StatusInternalServerError, "Internal server error")
}
