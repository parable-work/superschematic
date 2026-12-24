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
// a moderator cannot restrict themselves, an owner, or a peer moderator unless
// the actor holds explicit ownerPermission (and target is not an owner).
func CheckRestrictionHierarchy(actorID string, actorPerms []string, targetID string, targetPerms []string, moderatorPerm, ownerPerm string) error {
	if slices.Contains(storedForms(actorID), targetID) {
		return &ProblemError{
			Status:  http.StatusForbidden,
			Code:    CodeCannotRestrictPeerOrOwner,
			Message: "A moderator cannot restrict themselves",
		}
	}
	targetIsOwner := (ownerPerm != "" && session.HasAnyPermission(targetPerms, []string{ownerPerm})) ||
		session.HasAnyPermission(targetPerms, []string{"owner"})
	if targetIsOwner {
		return &ProblemError{
			Status:  http.StatusForbidden,
			Code:    CodeCannotRestrictPeerOrOwner,
			Message: "Cannot restrict an owner",
		}
	}
	targetIsMod := moderatorPerm != "" && session.HasAnyPermission(targetPerms, []string{moderatorPerm})
	if targetIsMod {
		actorIsOwner := ownerPerm != "" && session.HasAnyPermission(actorPerms, []string{ownerPerm})
		if !actorIsOwner {
			return &ProblemError{
				Status:  http.StatusForbidden,
				Code:    CodeCannotRestrictPeerOrOwner,
				Message: "Cannot restrict a peer moderator without owner permission",
			}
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
// connection (SQLite or Postgres).
type SQLRestrictionReader struct {
	DB       *sql.DB
	Table    string
	Postgres bool
}

type sqliteORM interface {
	SQL() *sql.DB
}

type pgxQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

type pgxRestrictionReader struct {
	db    pgxQuerier
	table string
}

func (r *pgxRestrictionReader) ActiveRestriction(ctx context.Context, subjects []string, scopeID string, now time.Time) (*ActiveRestriction, error) {
	if r == nil || r.db == nil || len(subjects) == 0 {
		return nil, nil
	}
	nowIso := now.UTC().Format(time.RFC3339Nano)
	q := fmt.Sprintf(
		`SELECT id::text, scope_id, principal_id::text, kind::text, sanitized_reason, expires_at
		 FROM %s
		 WHERE principal_id::text = ANY($1)
		   AND (scope_id = $2 OR scope_id = '')
		   AND revoked_at IS NULL
		   AND starts_at <= $3::timestamptz
		   AND (expires_at IS NULL OR expires_at > $3::timestamptz)
		 ORDER BY CASE WHEN kind::text = 'ban' THEN 0 ELSE 1 END, starts_at DESC
		 LIMIT 1`,
		quoteIdent(r.table),
	)
	rows, err := r.db.Query(ctx, q, storedForms(subjects...), scopeID, nowIso)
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
func NewORMRestrictions(db any, table string) RestrictionReader {
	switch d := db.(type) {
	case sqliteORM:
		return &SQLRestrictionReader{DB: d.SQL(), Table: table, Postgres: false}
	case *sql.DB:
		return &SQLRestrictionReader{DB: d, Table: table, Postgres: false}
	case pgxQuerier:
		return &pgxRestrictionReader{db: d, table: table}
	default:
		return nil
	}
}

func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func (r *SQLRestrictionReader) ActiveRestriction(ctx context.Context, subjects []string, scopeID string, now time.Time) (*ActiveRestriction, error) {
	if len(subjects) == 0 || r.DB == nil {
		return nil, nil
	}
	principals := storedForms(subjects...)
	placeholders := make([]string, len(principals))
	args := make([]any, 0, len(principals)+1)
	for i, s := range principals {
		if r.Postgres {
			placeholders[i] = fmt.Sprintf("$%d", i+1)
		} else {
			placeholders[i] = "?"
		}
		args = append(args, s)
	}
	scopePlaceholder := "?"
	if r.Postgres {
		scopePlaceholder = fmt.Sprintf("$%d", len(principals)+1)
	}
	args = append(args, scopeID)

	query := fmt.Sprintf(
		`SELECT id, scope_id, principal_id, kind, sanitized_reason, starts_at, expires_at, revoked_at FROM %s WHERE principal_id IN (%s) AND revoked_at IS NULL AND (scope_id = '' OR scope_id = %s)`,
		quoteIdent(r.Table), strings.Join(placeholders, ", "), scopePlaceholder,
	)
	rows, err := r.DB.QueryContext(ctx, query, args...)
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

// Service implements Report, Queue, and Act over SQLite or Postgres.
type Service struct {
	opts   ServiceOptions
	reader *SQLRestrictionReader
	// uuidKeys holds, by a target's SQL table, whether its key column is a
	// UUID on Postgres, once a statement has asked.
	uuidKeys sync.Map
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
	if s.opts.Postgres {
		return fmt.Sprintf("$%d", i)
	}
	return "?"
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
	row, err := s.readTarget(ctx, actor, in.TargetType, in.TargetID, true)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, &ProblemError{Status: http.StatusNotFound, Code: "not_found", Message: fmt.Sprintf("%s %s not found", in.TargetType, in.TargetID)}
	}

	author := target.authorOf(row)
	if author == "" && s.opts.ReadTarget != nil {
		// The caller's row may leave its author out, as a generated ORM's
		// does a relation's key.
		if row, err = s.readTarget(ctx, actor, in.TargetType, in.TargetID, false); err != nil {
			return nil, err
		}
		author = target.authorOf(row)
	}
	authorID := sql.NullString{String: author, Valid: author != ""}

	var note sql.NullString
	if in.Note != "" {
		note = sql.NullString{String: in.Note, Valid: true}
	}
	reportID := uuid.NewString()
	nowIso := s.opts.Now().UTC().Format(time.RFC3339Nano)
	q := fmt.Sprintf(
		`INSERT INTO %s (id, scope_id, target_type, target_id, target_author_id, reporter_id, reason, note, status, created_at) VALUES (%s, %s, %s, %s, %s, %s, %s, %s, %s, %s)`,
		quoteIdent(s.opts.ReportsTable),
		s.ph(1), s.ph(2), s.ph(3), s.ph(4), s.ph(5), s.ph(6), s.ph(7), s.ph(8), s.ph(9), s.ph(10),
	)
	if _, err := s.opts.DB.ExecContext(ctx, q, reportID, in.ScopeID, in.TargetType, in.TargetID, authorID, actor.Subject, in.Reason, note, "open", nowIso); err != nil {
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

	args := []any{scopeID, "open"}
	where := fmt.Sprintf("scope_id = %s AND status = %s", s.ph(1), s.ph(2))
	if targetType != "" {
		args = append(args, targetType)
		where += fmt.Sprintf(" AND target_type = %s", s.ph(len(args)))
	}
	q := fmt.Sprintf(`SELECT id, target_type, target_id, target_author_id, reporter_id, reason, note, created_at FROM %s WHERE %s ORDER BY created_at DESC, id DESC`, quoteIdent(s.opts.ReportsTable), where)
	rows, err := s.opts.DB.QueryContext(ctx, q, args...)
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
			var authors []string
			var cntArgs []any
			for i, form := range storedForms(g.item.TargetAuthorID) {
				authors = append(authors, s.ph(i+1))
				cntArgs = append(cntArgs, form)
			}
			cntArgs = append(cntArgs, scopeID)
			cntQ := fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE principal_id IN (%s) AND (scope_id = '' OR scope_id = %s)`, quoteIdent(s.opts.RestrictionsTable), strings.Join(authors, ", "), s.ph(len(cntArgs)))
			_ = s.opts.DB.QueryRowContext(ctx, cntQ, cntArgs...).Scan(&g.item.AuthorHistory.PriorRestrictionsCount)
			if active, _ := s.reader.ActiveRestriction(ctx, []string{g.item.TargetAuthorID}, scopeID, now); active != nil {
				g.item.AuthorHistory.ActiveRestrictionKind = active.Kind
				if active.ExpiresAt != nil {
					g.item.AuthorHistory.ActiveRestrictionExpiresAt = active.ExpiresAt.UTC().Format(time.RFC3339Nano)
				}
			}
		}
		out = append(out, g.item)
	}
	return out, more, nil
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

	targetRow, err := s.readTarget(ctx, actor, in.TargetType, in.TargetID, false)
	if err != nil {
		return nil, err
	}
	targetAuthorID := ""
	if targetRow != nil {
		if raw := targetRow[target.AuthorField]; raw != nil {
			targetAuthorID = fmt.Sprint(raw)
		} else if target.AuthorColumn != "" && targetRow[target.AuthorColumn] != nil {
			targetAuthorID = fmt.Sprint(targetRow[target.AuthorColumn])
		}
	}

	// Collect matching open reports. A report holds the target's id as its
	// reporter gave it, in either form of a UUID.
	repArgs := []any{in.ScopeID, in.TargetType, "open"}
	var targetIDs []string
	forms, err := s.keyForms(ctx, target, in.TargetID)
	if err != nil {
		return nil, err
	}
	for _, form := range forms {
		repArgs = append(repArgs, form)
		targetIDs = append(targetIDs, s.ph(len(repArgs)))
	}
	repQ := fmt.Sprintf(`SELECT id, reporter_id, target_author_id FROM %s WHERE scope_id = %s AND target_type = %s AND status = %s AND target_id IN (%s)`, quoteIdent(s.opts.ReportsTable), s.ph(1), s.ph(2), s.ph(3), strings.Join(targetIDs, ", "))
	repRows, err := s.opts.DB.QueryContext(ctx, repQ, repArgs...)
	if err != nil {
		return nil, err
	}
	wantIDs := map[string]bool{}
	for _, id := range storedForms(in.ReportIDs...) {
		wantIDs[id] = true
	}
	var resolvedIDs []string
	reporterSet := map[string]bool{}
	for repRows.Next() {
		var id, reporter string
		var author sql.NullString
		if err := repRows.Scan(&id, &reporter, &author); err != nil {
			_ = repRows.Close()
			return nil, err
		}
		if len(wantIDs) > 0 && !wantIDs[id] {
			continue
		}
		resolvedIDs = append(resolvedIDs, id)
		if reporter != "" {
			reporterSet[reporter] = true
		}
		if targetAuthorID == "" && author.Valid {
			targetAuthorID = author.String
		}
	}
	_ = repRows.Close()

	if in.Action == "timeout" || in.Action == "ban" {
		if targetAuthorID == "" {
			return nil, &ProblemError{Status: http.StatusBadRequest, Code: "bad_request", Message: "Target has no resolvable author principal"}
		}
		var targetPerms []string
		if s.opts.PermissionsOf != nil {
			targetPerms, err = s.opts.PermissionsOf(ctx, targetAuthorID, in.ScopeID)
			if err != nil {
				return nil, err
			}
		}
		if err := CheckRestrictionHierarchy(actor.Subject, actorPerms, targetAuthorID, targetPerms, target.ModeratorPermission, target.OwnerPermission); err != nil {
			return nil, err
		}
	}

	var removedKey string
	if in.Action == "remove" {
		if removedKey, err = s.targetKey(ctx, target, in.TargetID); err != nil {
			return nil, err
		}
	}

	now := s.opts.Now().UTC()
	nowIso := now.Format(time.RFC3339Nano)
	decisionID := uuid.NewString()
	var restrictionID, expiresAtIso, escalationID string

	tx, err := s.opts.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	switch in.Action {
	case "remove":
		if removedKey == "" {
			break
		}
		q := fmt.Sprintf(`UPDATE %s SET moderation_removed_at = %s, moderation_tombstone_reason = %s, moderation_removed_by = %s WHERE %s = %s`, quoteIdent(target.SQLTable), s.ph(1), s.ph(2), s.ph(3), quoteIdent(target.keyColumn()), s.ph(4))
		if _, err := tx.ExecContext(ctx, q, nowIso, in.SanitizedReason, actor.Subject, removedKey); err != nil {
			return nil, err
		}
	case "timeout", "ban":
		restrictionID = uuid.NewString()
		var expArg sql.NullString
		if in.Action == "timeout" {
			expiresAtIso = now.Add(time.Duration(in.DurationSeconds) * time.Second).Format(time.RFC3339Nano)
			expArg = sql.NullString{String: expiresAtIso, Valid: true}
		}
		var noteArg sql.NullString
		if in.InternalNote != "" {
			noteArg = sql.NullString{String: in.InternalNote, Valid: true}
		}
		q := fmt.Sprintf(`INSERT INTO %s (id, scope_id, principal_id, kind, sanitized_reason, internal_note, issued_by, starts_at, expires_at, revoked_at) VALUES (%s, %s, %s, %s, %s, %s, %s, %s, %s, NULL)`, quoteIdent(s.opts.RestrictionsTable), s.ph(1), s.ph(2), s.ph(3), s.ph(4), s.ph(5), s.ph(6), s.ph(7), s.ph(8), s.ph(9))
		if _, err := tx.ExecContext(ctx, q, restrictionID, in.ScopeID, targetAuthorID, in.Action, in.SanitizedReason, noteArg, actor.Subject, nowIso, expArg); err != nil {
			return nil, err
		}
	case "escalate":
		escalationID = uuid.NewString()
		snapshot := targetRow
		if snapshot == nil {
			snapshot = map[string]any{}
		}
		snapshotJSON, err := json.Marshal(snapshot)
		if err != nil {
			return nil, err
		}
		escalatedJSON, err := json.Marshal(nonNilSlice(resolvedIDs))
		if err != nil {
			return nil, err
		}
		var noteArg sql.NullString
		if in.InternalNote != "" {
			noteArg = sql.NullString{String: in.InternalNote, Valid: true}
		}
		// A message of the queue, a column per field: the queue's own columns
		// take their defaults, so it is due at once.
		q := fmt.Sprintf(`INSERT INTO %s (id, report_ids, scope_id, target_type, target_id, target_snapshot, escalated_by, reason, internal_note) VALUES (%s, %s, %s, %s, %s, %s, %s, %s, %s)`, quoteIdent(s.opts.EscalationsTable), s.ph(1), s.ph(2), s.ph(3), s.ph(4), s.ph(5), s.ph(6), s.ph(7), s.ph(8), s.ph(9))
		if _, err := tx.ExecContext(ctx, q, escalationID, string(escalatedJSON), in.ScopeID, in.TargetType, in.TargetID, string(snapshotJSON), actor.Subject, in.SanitizedReason, noteArg); err != nil {
			return nil, err
		}
	case "dismiss":
	default:
		return nil, &ProblemError{Status: http.StatusBadRequest, Code: "bad_request", Message: fmt.Sprintf("Unsupported moderation action %q", in.Action)}
	}

	nextStatus := "resolved"
	switch in.Action {
	case "dismiss":
		nextStatus = "dismissed"
	case "escalate":
		nextStatus = "escalated"
	}
	for _, id := range resolvedIDs {
		q := fmt.Sprintf(`UPDATE %s SET status = %s, resolved_at = %s, resolved_by = %s WHERE id = %s AND status = %s`, quoteIdent(s.opts.ReportsTable), s.ph(1), s.ph(2), s.ph(3), s.ph(4), s.ph(5))
		if _, err := tx.ExecContext(ctx, q, nextStatus, nowIso, actor.Subject, id, "open"); err != nil {
			return nil, err
		}
	}

	reportIDsJSON, _ := json.Marshal(nonNilSlice(resolvedIDs))
	var restrictedArg, internalArg sql.NullString
	if in.Action == "timeout" || in.Action == "ban" {
		restrictedArg = sql.NullString{String: targetAuthorID, Valid: true}
	}
	if in.InternalNote != "" {
		internalArg = sql.NullString{String: in.InternalNote, Valid: true}
	}
	auditQ := fmt.Sprintf(`INSERT INTO %s (id, scope_id, decision_kind, actor_id, target_type, target_id, restricted_principal_id, sanitized_reason, internal_reason, report_ids, enforced_at) VALUES (%s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s)`, quoteIdent(s.opts.AuditTable), s.ph(1), s.ph(2), s.ph(3), s.ph(4), s.ph(5), s.ph(6), s.ph(7), s.ph(8), s.ph(9), s.ph(10), s.ph(11))
	if _, err := tx.ExecContext(ctx, auditQ, decisionID, in.ScopeID, in.Action, actor.Subject, in.TargetType, in.TargetID, restrictedArg, in.SanitizedReason, internalArg, string(reportIDsJSON), nowIso); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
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
		reporters := slices.Sorted(maps.Keys(reporterSet))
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

func (t TargetConfig) keyColumn() string {
	if t.KeyColumn == "" {
		return "id"
	}
	return t.KeyColumn
}

// keyedByUUID reports whether target's key column is a UUID on Postgres,
// which refuses a base62 text as one. SQLite holds each key as a text, so
// the column does not say.
func (s *Service) keyedByUUID(ctx context.Context, target TargetConfig) (bool, error) {
	if held, ok := s.uuidKeys.Load(target.SQLTable); ok {
		return held.(bool), nil
	}
	rows, err := s.opts.DB.QueryContext(ctx, fmt.Sprintf(`SELECT %s FROM %s LIMIT 0`, quoteIdent(target.keyColumn()), quoteIdent(target.SQLTable)))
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
func (s *Service) keyForms(ctx context.Context, target TargetConfig, id string) ([]string, error) {
	if s.opts.Postgres {
		held, err := s.keyedByUUID(ctx, target)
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
func (s *Service) targetKey(ctx context.Context, target TargetConfig, id string) (string, error) {
	if s.opts.Postgres {
		held, err := s.keyedByUUID(ctx, target)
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
	marks, args := make([]string, len(forms)), make([]any, len(forms), len(forms)+1)
	for i, form := range forms {
		marks[i], args[i] = "?", form
	}
	column := quoteIdent(target.keyColumn())
	q := fmt.Sprintf(`SELECT CAST(%s AS TEXT) FROM %s WHERE %s IN (%s) ORDER BY %s = ? DESC LIMIT 1`, column, quoteIdent(target.SQLTable), column, strings.Join(marks, ", "), column)
	var key string
	err := s.opts.DB.QueryRowContext(ctx, q, append(args, id)...).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return key, err
}

func (s *Service) readTarget(ctx context.Context, actor session.Caller, targetType, targetID string, enforceVisibility bool) (map[string]any, error) {
	if enforceVisibility && s.opts.ReadTarget != nil {
		return s.opts.ReadTarget(ctx, actor, targetType, targetID)
	}
	target, ok := s.opts.Targets[targetType]
	if !ok {
		return nil, nil
	}
	key, err := s.targetKey(ctx, target, targetID)
	if err != nil || key == "" {
		return nil, err
	}
	q := fmt.Sprintf(`SELECT * FROM %s WHERE %s = %s LIMIT 1`, quoteIdent(target.SQLTable), quoteIdent(target.keyColumn()), s.ph(1))
	rows, err := s.opts.DB.QueryContext(ctx, q, key)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	if !rows.Next() {
		return nil, nil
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
