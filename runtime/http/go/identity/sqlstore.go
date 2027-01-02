package identity

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	superscalar "github.com/parable-work/superscalar/go"

	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"github.com/parable-work/superschematic/runtime/schema/go/sqldialect"
)

// Dialect is the public driver name accepted by NewSQLStore. It remains a
// string for callers that read the name from configuration.
type Dialect string

const (
	// Postgres: $n placeholders, TIMESTAMPTZ timestamps, TEXT[] permissions
	// (read and written as JSON through array_to_json and
	// json_array_elements_text), a role's and an API key's alike.
	Postgres Dialect = sqldialect.PostgresName
	// SQLite: ? placeholders, timestamps as TEXT in SQLiteTimeLayout, and
	// permissions as a JSON array in TEXT, as sqlite/create.sql declares
	// them.
	SQLite Dialect = sqldialect.SQLiteName
)

// SQLiteTimeLayout is how a SQLite store writes a timestamp: UTC to the
// millisecond, the form the DDL's strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
// default writes, so every value has one width and compares as text in
// time order.
const SQLiteTimeLayout = sqldialect.SQLiteTimeLayout

// sessionKeyScalar is the key of every table the loader adds, the API key
// table among them: AutoGenerate<Identity.UUID>.
const sessionKeyScalar = "Identity.UUID"

// SQLStore is the Store over database/sql, built from a schema's identity
// descriptor. It links no driver: the caller opens db with one (pgx's
// stdlib or lib/pq for Postgres, modernc.org/sqlite for SQLite). It quotes
// every name the descriptor gives, finds a login by equality after the
// login scalar parses it, and leaves the case rule to the column (CITEXT,
// TEXT COLLATE NOCASE). Keys are in their scalar's wire form outside the
// store: an Identity.UUID key is its base62 form, as the generated types
// write it, and hyphenated in the database.
//
// A SQLite connection should set foreign_keys and a busy_timeout; the
// store deletes a role's grants itself, so it does not rely on the
// cascade.
type SQLStore struct {
	db      *sql.DB
	dialect sqldialect.Dialect
	desc    Descriptor

	userKey, roleKey, sessionKey, apiKeyKey, proposalKey keyCodec
	identityKey                                          keyCodec
	loginScalar, nameScalar                              string
	nameIsLogin                                          bool
	// loginRules are the login field's Validate rules (#1035), nil for
	// none: a login the store writes is held to them.
	loginRules *CompiledLoginRules

	t names
}

// SQLStoreOption configures a SQLStore.
type SQLStoreOption func(*SQLStore)

// names are the quoted table and column names the statements use.
type names struct {
	user, userKey, userLogin, userName, userGuest                         string
	session, sessionID, sessionUser, tokenHash                            string
	createdAt, expiresAt, lastSeenAt, revokedAt                           string
	credential, credentialUser, passwordHash, passwordChangedAt, disabled string
	pending                                                               string
	role, roleKey, roleName, rolePermissions                              string
	grant, grantUser, grantRole, grantedAt, grantTenant                   string
	apiKey, apiKeyID, apiKeyUser, apiKeyName, apiKeyTokenHash             string
	apiKeyTokenHint, apiKeyPermissions                                    string
	apiKeyAllowedOrigins, apiKeyAllowedAddresses                          string
	apiKeyCreatedAt, apiKeyExpiresAt, apiKeyLastUsedAt, apiKeyRevokedAt   string
	proposal, proposalID, proposalKind, proposalStatus                    string
	proposalRole, proposalUser, proposalRoleName, proposalPermissions     string
	proposalProposedBy, proposalProposedAt                                string
	proposalDecidedBy, proposalDecidedAt, proposalTenant                  string
	oauthGrant, oauthGrantID, oauthGrantUser, oauthGrantClient            string
	oauthGrantPermissions, oauthGrantResource                             string
	oauthGrantCreatedAt, oauthGrantExpiresAt                              string
	oauthGrantLastUsedAt, oauthGrantRevokedAt                             string
	oauthToken, oauthTokenID, oauthTokenGrant, oauthTokenKind             string
	oauthTokenHash, oauthTokenCreatedAt, oauthTokenExpiresAt              string
	oauthTokenUsedAt, oauthTokenRevokedAt                                 string
	identity, identityID, identityKind, identityAddress                   string
	identityPrincipalKind, identityPrincipal, identityTrust               string
	identityVerifiedAt, identityCreatedAt, identityRevokedAt              string
	identityLoginOwned, identityTenant                                    string
	tenantTable, tenantKey, tenantHost                                    string
	memberTable, memberID, memberTenant, memberUser                       string
	memberCreatedAt, memberRevokedAt, memberGuest                         string
}

// NewSQLStore builds a store over db from the identity descriptor's JSON.
func NewSQLStore(db *sql.DB, dialect Dialect, descriptor []byte, opts ...SQLStoreOption) (*SQLStore, error) {
	if db == nil {
		return nil, errors.New("identity: NewSQLStore needs a database")
	}
	if dialect != Postgres && dialect != SQLite {
		return nil, fmt.Errorf("identity: unknown dialect %q (postgres or sqlite)", dialect)
	}
	d, err := ParseDescriptor(descriptor)
	if err != nil {
		return nil, err
	}
	if !superscalar.KnownScalar(d.User.LoginScalar) {
		return nil, fmt.Errorf("identity: the login scalar %q is not one superscalar knows", d.User.LoginScalar)
	}
	loginRules, err := CompileLoginRules(d.User.LoginRules)
	if err != nil {
		return nil, fmt.Errorf("identity: descriptor: %w", err)
	}
	s := &SQLStore{
		loginRules:  loginRules,
		db:          db,
		dialect:     sqldialect.FromSQLite(dialect == SQLite),
		desc:        d,
		userKey:     newKeyCodec(d.User.KeyScalar),
		sessionKey:  newKeyCodec(sessionKeyScalar),
		apiKeyKey:   newKeyCodec(sessionKeyScalar),
		proposalKey: newKeyCodec(sessionKeyScalar),
		identityKey: newKeyCodec(sessionKeyScalar),
		loginScalar: d.User.LoginScalar,
		nameScalar:  d.User.NameScalar,
		nameIsLogin: d.User.Columns.Name == d.User.Columns.Login,
	}
	if d.Role != nil {
		s.roleKey = newKeyCodec(d.Role.KeyScalar)
	}
	for _, opt := range opts {
		opt(s)
	}
	quote := sqldialect.QuoteIdent
	u, se, c := d.User, d.Session, d.Credential
	s.t = names{
		user: quote(u.Table), userKey: quote(u.Columns.Key), userLogin: quote(u.Columns.Login), userName: quote(u.Columns.Name),
		session: quote(se.Table), sessionID: quote(se.Columns.ID), sessionUser: quote(se.Columns.User), tokenHash: quote(se.Columns.TokenHash),
		createdAt: quote(se.Columns.CreatedAt), expiresAt: quote(se.Columns.ExpiresAt), lastSeenAt: quote(se.Columns.LastSeenAt), revokedAt: quote(se.Columns.RevokedAt),
		credential: quote(c.Table), credentialUser: quote(c.Columns.User), passwordHash: quote(c.Columns.PasswordHash),
		passwordChangedAt: quote(c.Columns.PasswordChangedAt), disabled: quote(c.Columns.DisabledAt), pending: quote(c.Columns.PendingAt),
	}
	if u.Columns.Guest != "" {
		s.t.userGuest = quote(u.Columns.Guest)
	}
	if r, g := d.Role, d.RoleGrant; r != nil {
		s.t.role, s.t.roleKey, s.t.roleName, s.t.rolePermissions = quote(r.Table), quote(r.Columns.Key), quote(r.Columns.Name), quote(r.Columns.Permissions)
		s.t.grant, s.t.grantUser, s.t.grantRole, s.t.grantedAt = quote(g.Table), quote(g.Columns.User), quote(g.Columns.Role), quote(g.Columns.GrantedAt)
		if g.Columns.Tenant != "" {
			s.t.grantTenant = quote(g.Columns.Tenant)
		}
	}
	if k := d.APIKey; k != nil {
		s.t.apiKey, s.t.apiKeyID, s.t.apiKeyUser, s.t.apiKeyName = quote(k.Table), quote(k.Columns.ID), quote(k.Columns.User), quote(k.Columns.Name)
		s.t.apiKeyTokenHash, s.t.apiKeyPermissions = quote(k.Columns.TokenHash), quote(k.Columns.Permissions)
		if k.Columns.TokenHint != "" {
			s.t.apiKeyTokenHint = quote(k.Columns.TokenHint)
		}
		if k.Columns.AllowedOrigins != "" {
			s.t.apiKeyAllowedOrigins = quote(k.Columns.AllowedOrigins)
		}
		if k.Columns.AllowedAddresses != "" {
			s.t.apiKeyAllowedAddresses = quote(k.Columns.AllowedAddresses)
		}
		s.t.apiKeyCreatedAt, s.t.apiKeyExpiresAt = quote(k.Columns.CreatedAt), quote(k.Columns.ExpiresAt)
		s.t.apiKeyLastUsedAt, s.t.apiKeyRevokedAt = quote(k.Columns.LastUsedAt), quote(k.Columns.RevokedAt)
	}
	if p := d.RoleProposal; p != nil {
		s.t.proposal, s.t.proposalID = quote(p.Table), quote(p.Columns.ID)
		s.t.proposalKind, s.t.proposalStatus = quote(p.Columns.Kind), quote(p.Columns.Status)
		s.t.proposalRole, s.t.proposalUser = quote(p.Columns.Role), quote(p.Columns.User)
		s.t.proposalRoleName, s.t.proposalPermissions = quote(p.Columns.RoleName), quote(p.Columns.Permissions)
		s.t.proposalProposedBy, s.t.proposalProposedAt = quote(p.Columns.ProposedBy), quote(p.Columns.ProposedAt)
		s.t.proposalDecidedBy, s.t.proposalDecidedAt = quote(p.Columns.DecidedBy), quote(p.Columns.DecidedAt)
		if p.Columns.Tenant != "" {
			s.t.proposalTenant = quote(p.Columns.Tenant)
		}
	}
	if ci := d.ChannelIdentity; ci != nil {
		s.t.identity, s.t.identityID = quote(ci.Table), quote(ci.Columns.ID)
		s.t.identityKind, s.t.identityAddress = quote(ci.Columns.Kind), quote(ci.Columns.Address)
		s.t.identityPrincipalKind, s.t.identityPrincipal = quote(ci.Columns.PrincipalKind), quote(ci.Columns.Principal)
		s.t.identityTrust, s.t.identityVerifiedAt = quote(ci.Columns.Trust), quote(ci.Columns.VerifiedAt)
		s.t.identityCreatedAt, s.t.identityRevokedAt = quote(ci.Columns.CreatedAt), quote(ci.Columns.RevokedAt)
		if ci.Columns.LoginOwned != "" {
			s.t.identityLoginOwned = quote(ci.Columns.LoginOwned)
		}
		if ci.Columns.Tenant != "" {
			s.t.identityTenant = quote(ci.Columns.Tenant)
		}
	}
	if o := d.OAuth; o != nil {
		g := o.Grant
		s.t.oauthGrant, s.t.oauthGrantID, s.t.oauthGrantUser, s.t.oauthGrantClient = quote(g.Table), quote(g.Columns.ID), quote(g.Columns.User), quote(g.Columns.Client)
		s.t.oauthGrantPermissions, s.t.oauthGrantResource = quote(g.Columns.Permissions), quote(g.Columns.Resource)
		s.t.oauthGrantCreatedAt, s.t.oauthGrantExpiresAt = quote(g.Columns.CreatedAt), quote(g.Columns.ExpiresAt)
		s.t.oauthGrantLastUsedAt, s.t.oauthGrantRevokedAt = quote(g.Columns.LastUsedAt), quote(g.Columns.RevokedAt)
		tok := o.Token
		s.t.oauthToken, s.t.oauthTokenID, s.t.oauthTokenGrant, s.t.oauthTokenKind = quote(tok.Table), quote(tok.Columns.ID), quote(tok.Columns.Grant), quote(tok.Columns.Kind)
		s.t.oauthTokenHash, s.t.oauthTokenCreatedAt, s.t.oauthTokenExpiresAt = quote(tok.Columns.TokenHash), quote(tok.Columns.CreatedAt), quote(tok.Columns.ExpiresAt)
		s.t.oauthTokenUsedAt, s.t.oauthTokenRevokedAt = quote(tok.Columns.UsedAt), quote(tok.Columns.RevokedAt)
	}
	if td := d.Tenancy; td != nil {
		s.t.tenantTable, s.t.tenantKey = quote(td.TenantTable), quote(td.TenantKey)
		if td.HostColumn != "" {
			s.t.tenantHost = quote(td.HostColumn)
		}
		if m := td.Members; m != nil {
			s.t.memberTable = quote(m.Table)
			s.t.memberID = quote(m.Columns.ID)
			s.t.memberTenant = quote(m.Columns.Tenant)
			s.t.memberUser = quote(m.Columns.User)
			s.t.memberCreatedAt = quote(m.Columns.CreatedAt)
			s.t.memberRevokedAt = quote(m.Columns.RevokedAt)
			if m.Columns.Guest != "" {
				s.t.memberGuest = quote(m.Columns.Guest)
			}
		}
	}
	return s, nil
}

// Descriptor is the descriptor the store was built from.
func (s *SQLStore) Descriptor() Descriptor { return s.desc }

// keyCodec moves a key between its wire form and the database's. A key of
// a scalar whose SQL type is UUID (Identity.UUID, Identity.UserID) is
// base62 on the wire and hyphenated in the database; any other is the
// same text in both, parsed by its scalar on the way in when superscalar
// knows it.
type keyCodec struct {
	scalar string
	uuid   bool
}

func newKeyCodec(scalar string) keyCodec {
	c := keyCodec{scalar: scalar}
	for _, m := range superscalar.SCALAR_METADATA {
		if m.CanonicalName == scalar {
			c.uuid = strings.EqualFold(m.SQLType, "UUID")
		}
	}
	return c
}

// toDB is a wire key's database form, and false for a value that is not a
// key of the scalar, which names no row.
func (c keyCodec) toDB(key string) (string, bool) {
	if c.uuid {
		u, err := superscalar.ParseUUID(key)
		if err != nil {
			return "", false
		}
		return u.ToUUID().String(), true
	}
	if superscalar.KnownScalar(c.scalar) {
		parsed, err := superscalar.Parse(c.scalar, key)
		if err != nil {
			return "", false
		}
		return parsed, true
	}
	return key, key != ""
}

// toWire is a database key's wire form.
func (c keyCodec) toWire(key string) string {
	if c.uuid {
		if u, err := uuid.Parse(key); err == nil {
			return superscalar.FromUUID(u).String()
		}
	}
	return key
}

// parseLogin is the login scalar's parse of login.
func (s *SQLStore) parseLogin(login string) (string, error) {
	parsed, err := superscalar.Parse(s.loginScalar, login)
	if err != nil {
		return "", &InvalidLoginError{Scalar: s.loginScalar, Err: err}
	}
	return parsed, nil
}

// parseNewLogin is parseLogin for a login the store is about to write, a
// new user's or a changed one: the parse must also pass the login field's
// Validate rules (#1035).
func (s *SQLStore) parseNewLogin(login string) (string, error) {
	parsed, err := s.parseLogin(login)
	if err != nil {
		return "", err
	}
	if reason := s.loginRules.Refusal(parsed); reason != "" {
		return "", &InvalidLoginError{Err: errors.New(reason)}
	}
	return parsed, nil
}

// normalizeStoredLogin normalises a stored login for equality checks, falling
// back to trim/lowercase if a legacy row is non-conforming.
func (s *SQLStore) normalizeStoredLogin(login string) string {
	if parsed, err := s.parseLogin(login); err == nil {
		return parsed
	}
	return strings.ToLower(strings.TrimSpace(login))
}

// boolTrue is a boolean true literal in the store's SQL dialect.
func (s *SQLStore) boolTrue() string {
	if s.dialect == sqldialect.Postgres {
		return "TRUE"
	}
	return "1"
}

// isUniqueViolation reports whether err is a Postgres or SQLite unique
// constraint violation.
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	var sqlState interface{ SQLState() string }
	if errors.As(err, &sqlState) && sqlState.SQLState() == "23505" {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "23505") || strings.Contains(msg, "unique constraint")
}

// bind turns a statement written with ? placeholders into the dialect's,
// leaving quoted names and literals alone.
func (s *SQLStore) bind(query string) string {
	return s.dialect.Bind(query)
}

// timeArg is a timestamp as the dialect stores it.
func (s *SQLStore) timeArg(t time.Time) any {
	return s.dialect.TimeArg(t.UTC())
}

// permissionsRead is the expression that reads a role's permissions as a
// JSON array, and permissionsWrite the one that writes them from one.
func (s *SQLStore) permissionsRead(alias string) string {
	return s.listRead(alias, s.t.rolePermissions)
}

// listRead is the expression that reads a column of permissions as a JSON
// array, and as null when the column is.
func (s *SQLStore) listRead(alias, column string) string {
	ref := column
	if alias != "" {
		ref = alias + "." + column
	}
	if s.dialect == sqldialect.Postgres {
		return "array_to_json(" + ref + ")::text"
	}
	return ref
}

func (s *SQLStore) permissionsWrite() string {
	if s.dialect == sqldialect.Postgres {
		return "ARRAY(SELECT e FROM json_array_elements_text(CAST(? AS json)) WITH ORDINALITY AS p(e, n) ORDER BY n)"
	}
	return "?"
}

func permissionsJSON(permissions []string) string {
	if permissions == nil {
		permissions = []string{}
	}
	b, _ := json.Marshal(permissions)
	return string(b)
}

// timeScan scans a timestamp in any form the drivers return one: a
// time.Time, or text in RFC 3339 or SQLite's own layouts.
type timeScan struct {
	t     time.Time
	valid bool
}

func (ts *timeScan) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		ts.valid = false
		return nil
	case time.Time:
		ts.t, ts.valid = v.UTC(), true
		return nil
	case []byte:
		return ts.parse(string(v))
	case string:
		return ts.parse(v)
	default:
		return fmt.Errorf("identity: cannot read a timestamp from %T", src)
	}
}

func (ts *timeScan) parse(v string) error {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05.999999999", "2006-01-02T15:04:05.999999999"} {
		if t, err := time.Parse(layout, v); err == nil {
			ts.t, ts.valid = t.UTC(), true
			return nil
		}
	}
	return fmt.Errorf("identity: cannot read %q as a timestamp", v)
}

func (ts *timeScan) ptr() *time.Time {
	if !ts.valid {
		return nil
	}
	t := ts.t
	return &t
}

// querier is a *sql.DB or a *sql.Tx.
type querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// applyTenantLocal sets the Postgres transaction-local tenant GUC so
// FORCE ROW LEVEL SECURITY policies on tenant-scoped identity tables
// (UserRoleGrant, UserRoleProposal, the channel identities) match the
// caller's TenantContext or explicit system bypass without leaking across
// pooled connections.
func (s *SQLStore) applyTenantLocal(ctx context.Context, tx *sql.Tx) error {
	if s.dialect != sqldialect.Postgres || (s.t.grantTenant == "" && s.t.proposalTenant == "" && s.t.identityTenant == "") {
		return nil
	}
	if tc, ok := tenancy.FromContext(ctx); ok && !tc.IsZero() {
		if _, err := tx.ExecContext(ctx, "SELECT set_config('app.tenant_id', $1, true)", tc.TenantID()); err != nil {
			return fmt.Errorf("identity: set tenant context: %w", err)
		}
		return nil
	}
	if tenancy.IsSystemBypass(ctx) {
		if _, err := tx.ExecContext(ctx, "SELECT set_config('app.tenant_bypass', 'on', true)"); err != nil {
			return fmt.Errorf("identity: set tenant bypass: %w", err)
		}
	}
	return nil
}

// inTenantRead runs fn inside a transaction carrying the transaction-local
// tenant GUC on Postgres when identity tables are RLS-protected, and directly
// against s.db otherwise.
func (s *SQLStore) inTenantRead(ctx context.Context, fn func(q querier) error) error {
	if s.dialect == sqldialect.Postgres && (s.t.grantTenant != "" || s.t.proposalTenant != "") {
		return s.inTx(ctx, func(tx *sql.Tx) error { return fn(tx) })
	}
	return fn(s.db)
}

// inTx runs fn in a transaction, committing when it returns nil.
func (s *SQLStore) inTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("identity: begin: %w", err)
	}
	if err := s.applyTenantLocal(ctx, tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("identity: commit: %w", err)
	}
	return nil
}

// exists reports whether a row of table has key.
func (s *SQLStore) exists(ctx context.Context, q querier, table, column, key string) (bool, error) {
	var one int
	err := q.QueryRowContext(ctx, s.bind("SELECT 1 FROM "+table+" WHERE "+column+" = ?"), key).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("identity: look up %s: %w", table, err)
	}
	return true, nil
}

// userSelect selects a user's key, login, name, whether they are a guest,
// disabledAt, pendingAt and password hash, the credential joined when there
// is one.
func (s *SQLStore) userSelect() string {
	t := s.t
	return "SELECT u." + t.userKey + ", u." + t.userLogin + ", u." + t.userName + ", " + guestColumn("u", t.userGuest) + ", c." + t.disabled + ", c." + t.pending + ", c." + t.passwordHash +
		" FROM " + t.user + " u LEFT JOIN " + t.credential + " c ON c." + t.credentialUser + " = u." + t.userKey
}

type scanner interface{ Scan(dest ...any) error }

func (s *SQLStore) scanUser(row scanner) (LoginRecord, error) {
	var key, login, name string
	var guest bool
	var disabled, pending timeScan
	var hash sql.NullString
	if err := row.Scan(&key, &login, &name, &guest, &disabled, &pending, &hash); err != nil {
		return LoginRecord{}, err
	}
	return LoginRecord{
		User:         User{ID: s.userKey.toWire(key), Login: login, Name: name, Guest: guest, Disabled: disabled.valid, Pending: pending.valid},
		PasswordHash: hash.String,
	}, nil
}

func (s *SQLStore) findUser(ctx context.Context, q querier, where string, arg string) (LoginRecord, error) {
	rec, err := s.scanUser(q.QueryRowContext(ctx, s.bind(s.userSelect()+" WHERE u."+where+" = ?"), arg))
	if errors.Is(err, sql.ErrNoRows) {
		return LoginRecord{}, ErrNotFound
	}
	if err != nil {
		return LoginRecord{}, fmt.Errorf("identity: find a user: %w", err)
	}
	return rec, nil
}

// FindLogin implements Store.
func (s *SQLStore) FindLogin(ctx context.Context, login string) (LoginRecord, error) {
	parsed, err := s.parseLogin(login)
	if err != nil {
		return LoginRecord{}, err
	}
	return s.findUser(ctx, s.db, s.t.userLogin, parsed)
}

// FindCredential implements Store.
func (s *SQLStore) FindCredential(ctx context.Context, userID string) (LoginRecord, error) {
	key, ok := s.userKey.toDB(userID)
	if !ok {
		return LoginRecord{}, ErrNotFound
	}
	return s.findUser(ctx, s.db, s.t.userKey, key)
}

// GetUser implements Store.
func (s *SQLStore) GetUser(ctx context.Context, id string) (User, error) {
	key, ok := s.userKey.toDB(id)
	if !ok {
		return User{}, ErrNotFound
	}
	rec, err := s.findUser(ctx, s.db, s.t.userKey, key)
	if err != nil {
		return User{}, err
	}
	rec.User.Roles, err = s.UserRoles(ctx, rec.User.ID)
	if err != nil {
		return User{}, err
	}
	return rec.User, nil
}

// ListUsers implements Store.
func (s *SQLStore) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx, s.userSelect())
	if err != nil {
		return nil, fmt.Errorf("identity: list users: %w", err)
	}
	defer func() { _ = rows.Close() }()
	users := []User{}
	for rows.Next() {
		rec, err := s.scanUser(rows)
		if err != nil {
			return nil, fmt.Errorf("identity: list users: %w", err)
		}
		rec.User.Roles = []Role{}
		users = append(users, rec.User)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("identity: list users: %w", err)
	}
	if s.HasRoles() {
		tenantID, filterTenant, err := s.tenantForGrant(ctx, true)
		if err != nil {
			return nil, err
		}
		t := s.t
		queryStr := "SELECT g." + t.grantUser + ", r." + t.roleKey + ", r." + t.roleName + ", " + s.permissionsRead("r") +
			" FROM " + t.grant + " g JOIN " + t.role + " r ON r." + t.roleKey + " = g." + t.grantRole
		var args []any
		if filterTenant {
			queryStr += " WHERE g." + t.grantTenant + " = ?"
			args = append(args, tenantID)
		}
		var grants []grantedRole
		if err := s.inTenantRead(ctx, func(q querier) error {
			var qerr error
			grants, qerr = s.queryRoles(ctx, q, queryStr, true, args...)
			return qerr
		}); err != nil {
			return nil, err
		}
		byUser := map[string][]Role{}
		for _, g := range grants {
			byUser[g.user] = append(byUser[g.user], g.role)
		}
		for i := range users {
			if roles := byUser[users[i].ID]; roles != nil {
				sortRoles(roles)
				users[i].Roles = roles
			}
		}
	}
	slices.SortFunc(users, func(a, b User) int { return strings.Compare(a.Login, b.Login) })
	return users, nil
}

// CreateUser implements Store.
func (s *SQLStore) CreateUser(ctx context.Context, nu NewUser) (User, error) {
	login, name, err := s.userValues(nu)
	if err != nil {
		return User{}, err
	}
	if (len(nu.Roles) > 0 || nu.First != nil) && !s.HasRoles() {
		return User{}, ErrNoRoles
	}
	// A grant seen now rules out the first administrator without the lock
	// below, so only the registrations of an empty database take it.
	first := nu.First != nil
	if first {
		if err := s.inTenantRead(ctx, func(q querier) error {
			var nerr error
			first, nerr = s.noGrant(ctx, q)
			return nerr
		}); err != nil {
			return User{}, err
		}
	}
	var user User
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		// Two first users at once make one administrator, as two
		// bootstraps do (D81). On Postgres the lock conflicts with itself
		// and with every write to the grants, so a second waits for the
		// first to commit and then finds its grant. On SQLite the user's
		// insert takes the database's one write lock before the grants are
		// read, so the second reads after the first commits.
		if first && s.dialect == sqldialect.Postgres {
			if _, err := tx.ExecContext(ctx, "LOCK TABLE "+s.t.grant+" IN SHARE ROW EXCLUSIVE MODE"); err != nil {
				return fmt.Errorf("identity: lock the role grants: %w", err)
			}
		}
		var key string
		var err error
		if user, key, err = s.insertUser(ctx, tx, login, name, nu); err != nil {
			return err
		}
		if first {
			if first, err = s.noGrant(ctx, tx); err != nil {
				return err
			}
		}
		roles := []NewRole{}
		for _, role := range nu.Roles {
			roles = append(roles, NewRole{Name: role})
		}
		if first {
			if user.Pending {
				if _, err := tx.ExecContext(ctx, s.bind("UPDATE "+s.t.credential+" SET "+s.t.pending+" = NULL WHERE "+s.t.credentialUser+" = ?"), key); err != nil {
					return fmt.Errorf("identity: approve the first administrator: %w", err)
				}
				user.Pending = false
			}
			roles = append(roles, NewRole{Name: nu.First.Role, Permissions: nu.First.Permissions})
		}
		if user.Roles, err = s.grantNewRoles(ctx, tx, key, roles, nu.At); err != nil {
			return err
		}
		if first {
			return s.joinAsAdministrator(ctx, tx, key, nu.At)
		}
		return nil
	})
	return user, err
}

// joinAsAdministrator makes the first administrator with the database key
// user a member of the tenant their role is granted in, no guest, where the
// schema has a @tenantMembers table: every request of someone who is no
// member is refused. A membership they have already stays as it is.
func (s *SQLStore) joinAsAdministrator(ctx context.Context, tx *sql.Tx, user string, at time.Time) error {
	if !s.HasTenantMembers() {
		return nil
	}
	tenantID, ofTenant, err := s.tenantForGrant(ctx, false)
	if err != nil || !ofTenant {
		return err
	}
	t := s.t
	if _, err := tx.ExecContext(ctx, s.bind("INSERT INTO "+t.memberTable+" ("+t.memberID+", "+t.memberTenant+", "+t.memberUser+", "+t.memberCreatedAt+") VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING"),
		uuid.NewString(), tenantID, user, s.timeArg(at)); err != nil {
		return fmt.Errorf("identity: make the first administrator a member of the tenant: %w", err)
	}
	return nil
}

// NewRole is a role CreateUser grants, created with Permissions when no
// role has the name.
type NewRole struct {
	Name        string
	Permissions []string
}

// noGrant reports whether no role grant exists (within the active tenant when
// grants are tenant-scoped).
func (s *SQLStore) noGrant(ctx context.Context, q querier) (bool, error) {
	tenantID, filterTenant, err := s.tenantForGrant(ctx, true)
	if err != nil {
		return false, err
	}
	var one int
	query := "SELECT 1 FROM " + s.t.grant + " LIMIT 1"
	var args []any
	if filterTenant {
		query = s.bind("SELECT 1 FROM " + s.t.grant + " WHERE " + s.t.grantTenant + " = ? LIMIT 1")
		args = append(args, tenantID)
	}
	switch err := q.QueryRowContext(ctx, query, args...).Scan(&one); {
	case errors.Is(err, sql.ErrNoRows):
		return true, nil
	case err != nil:
		return false, fmt.Errorf("identity: look up the role grants: %w", err)
	}
	return false, nil
}

// grantNewRoles grants the user with the database key user each role,
// creating the ones no role has the name of, and returns the roles by
// name.
func (s *SQLStore) grantNewRoles(ctx context.Context, tx *sql.Tx, user string, roles []NewRole, at time.Time) ([]Role, error) {
	if len(roles) == 0 {
		return []Role{}, nil
	}
	tenantID, filterTenant, err := s.tenantForGrant(ctx, false)
	if err != nil {
		return nil, err
	}
	t := s.t
	granted := []Role{}
	for _, nr := range roles {
		if _, err := tx.ExecContext(ctx, s.bind("INSERT INTO "+t.role+" ("+t.roleName+", "+t.rolePermissions+") VALUES (?, "+s.permissionsWrite()+") ON CONFLICT ("+t.roleName+") DO NOTHING"),
			nr.Name, permissionsJSON(nr.Permissions)); err != nil {
			return nil, fmt.Errorf("identity: create role %s: %w", nr.Name, err)
		}
		found, err := s.queryRoles(ctx, tx, s.roleSelect()+" WHERE r."+t.roleName+" = ?", false, nr.Name)
		if err != nil {
			return nil, err
		}
		if len(found) == 0 {
			return nil, fmt.Errorf("identity: role %s is missing once created", nr.Name)
		}
		role := found[0].role
		key, _ := s.roleKey.toDB(role.ID)
		if filterTenant {
			if _, err := tx.ExecContext(ctx, s.bind("INSERT INTO "+t.grant+" ("+t.grantTenant+", "+t.grantUser+", "+t.grantRole+", "+t.grantedAt+") VALUES (?, ?, ?, ?) ON CONFLICT ("+t.grantTenant+", "+t.grantUser+", "+t.grantRole+") DO NOTHING"),
				tenantID, user, key, s.timeArg(at)); err != nil {
				return nil, fmt.Errorf("identity: grant role %s: %w", nr.Name, err)
			}
		} else {
			if _, err := tx.ExecContext(ctx, s.bind("INSERT INTO "+t.grant+" ("+t.grantUser+", "+t.grantRole+", "+t.grantedAt+") VALUES (?, ?, ?) ON CONFLICT ("+t.grantUser+", "+t.grantRole+") DO NOTHING"),
				user, key, s.timeArg(at)); err != nil {
				return nil, fmt.Errorf("identity: grant role %s: %w", nr.Name, err)
			}
		}
		if !slices.ContainsFunc(granted, func(r Role) bool { return r.Name == role.Name }) {
			granted = append(granted, role)
		}
	}
	sortRoles(granted)
	return granted, nil
}

// ApproveUser implements Store.
func (s *SQLStore) ApproveUser(ctx context.Context, userID string) error {
	key, ok := s.userKey.toDB(userID)
	if !ok {
		return ErrNotFound
	}
	t := s.t
	txCtx := ctx
	if s.t.grantTenant != "" {
		txCtx = tenancy.WithSystemBypass(ctx)
	}
	return s.inTx(txCtx, func(tx *sql.Tx) error {
		if found, err := s.exists(ctx, tx, t.user, t.userKey, key); err != nil || !found {
			return orNotFound(err)
		}
		res, err := tx.ExecContext(ctx, s.bind("UPDATE "+t.credential+" SET "+t.pending+" = NULL WHERE "+t.credentialUser+" = ? AND "+t.pending+" IS NOT NULL"), key)
		if err != nil {
			return fmt.Errorf("identity: approve a user: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return fmt.Errorf("identity: approve a user: %w", err)
		} else if n == 0 {
			return ErrNotPending
		}
		return nil
	})
}

// userValues are the login and the display name a new user is written
// with: the login as the login scalar parses it, and the name as the name
// scalar parses it, or the login when the name is empty or is the login's
// column.
func (s *SQLStore) userValues(nu NewUser) (login, name string, err error) {
	if login, err = s.parseNewLogin(nu.Login); err != nil {
		return "", "", err
	}
	name = nu.Name
	if name == "" || s.nameIsLogin {
		return login, login, nil
	}
	if superscalar.KnownScalar(s.nameScalar) {
		// The name column has its scalar's bounds; a name outside them is
		// the caller's, not a failed write.
		if name, err = superscalar.Parse(s.nameScalar, name); err != nil {
			return "", "", &InvalidNameError{Scalar: s.nameScalar, Err: err}
		}
	}
	return login, name, nil
}

// insertUser writes a user, with userValues' login and name, and their
// credential in tx. It returns the user and their database key.
func (s *SQLStore) insertUser(ctx context.Context, tx *sql.Tx, login, name string, nu NewUser) (User, string, error) {
	t := s.t
	columns, values, args := t.userLogin, "?", []any{login}
	if !s.nameIsLogin {
		columns, values, args = columns+", "+t.userName, values+", ?", append(args, name)
	}
	var key string
	err := tx.QueryRowContext(ctx, s.bind("INSERT INTO "+t.user+" ("+columns+") VALUES ("+values+") ON CONFLICT ("+t.userLogin+") DO NOTHING RETURNING "+t.userKey), args...).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, "", ErrLoginTaken
	}
	if err != nil {
		return User{}, "", fmt.Errorf("identity: create a user: %w", err)
	}
	var pending any
	if nu.Pending {
		pending = s.timeArg(nu.At)
	}
	if _, err := tx.ExecContext(ctx, s.bind("INSERT INTO "+t.credential+" ("+t.credentialUser+", "+t.passwordHash+", "+t.passwordChangedAt+", "+t.pending+") VALUES (?, ?, ?, ?)"),
		key, nu.PasswordHash, s.timeArg(nu.At), pending); err != nil {
		return User{}, "", fmt.Errorf("identity: create a credential: %w", err)
	}
	if err := s.insertLoginIdentity(ctx, tx, key, login, nu.IdentityTrust, nu.At); err != nil {
		return User{}, "", err
	}
	return User{ID: s.userKey.toWire(key), Login: login, Name: name, Pending: nu.Pending, Roles: []Role{}}, key, nil
}

// HasLoginIdentities implements LoginIdentityStore (#815).
func (s *SQLStore) HasLoginIdentities() bool { return s.desc.ChannelIdentity != nil }

// insertLoginIdentity writes the login's email identity for the user with
// the database key key (#815), when the descriptor names a channel
// identity table and the login is an email address. An entered row is
// verified as it is written, as the notifier's AddIdentity writes one. A
// tenant's table takes the row in ctx's tenant (#923).
func (s *SQLStore) insertLoginIdentity(ctx context.Context, q querier, key, login, trust string, at time.Time) error {
	address, ok := LoginAddress(login)
	if !s.HasLoginIdentities() || !ok {
		return nil
	}
	tenantID, err := s.tenantForIdentity(ctx)
	if err != nil {
		return err
	}
	if trust == "" {
		trust = TrustUnverified
	}
	var verifiedAt any
	if trust == TrustEntered {
		verifiedAt = s.timeArg(at)
	}
	t := s.t
	cols := t.identityKind + ", " + t.identityAddress + ", " + t.identityPrincipalKind + ", " + t.identityPrincipal + ", " +
		t.identityTrust + ", " + t.identityVerifiedAt + ", " + t.identityCreatedAt
	vals := "?, ?, ?, ?, ?, ?, ?"
	args := []any{"email", address, "user", key, trust, verifiedAt, s.timeArg(at)}
	if t.identityTenant != "" {
		cols += ", " + t.identityTenant
		vals += ", ?"
		args = append(args, tenantID)
	}
	if t.identityLoginOwned != "" {
		cols += ", " + t.identityLoginOwned
		vals += ", " + s.boolTrue()
	}
	if _, err := q.ExecContext(ctx, s.bind("INSERT INTO "+t.identity+" ("+cols+") VALUES ("+vals+")"),
		args...); err != nil {
		return fmt.Errorf("identity: write the login's email identity: %w", err)
	}
	return nil
}

// tenantForIdentity is the tenant a login's email identity is written and
// read in (#923): ctx's, and "" when the table is no tenant's. A system
// bypass names no tenant to write the row in, so it is refused as no tenant
// is.
func (s *SQLStore) tenantForIdentity(ctx context.Context) (string, error) {
	if s.t.identityTenant == "" {
		return "", nil
	}
	if tc, ok := tenancy.FromContext(ctx); ok && !tc.IsZero() {
		return tc.TenantID(), nil
	}
	return "", ErrMissingTenant
}

// inIdentityTenant is the end of a WHERE that keeps a statement over the
// channel identity table to tenantID, and args with its argument.
func (s *SQLStore) inIdentityTenant(tenantID string, args ...any) (string, []any) {
	if s.t.identityTenant == "" {
		return "", args
	}
	return " AND " + s.t.identityTenant + " = ?", append(args, tenantID)
}

// LoginIdentity implements LoginIdentityStore (#815).
func (s *SQLStore) LoginIdentity(ctx context.Context, userID, trust string, at time.Time) (*LoginIdentity, error) {
	if !s.HasLoginIdentities() {
		return nil, nil
	}
	key, ok := s.userKey.toDB(userID)
	if !ok {
		return nil, ErrNotFound
	}
	t := s.t
	var result *LoginIdentity
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		rec, err := s.findUser(ctx, tx, t.userKey, key)
		if err != nil {
			return err
		}
		address, ok := LoginAddress(rec.User.Login)
		if !ok {
			return nil
		}
		tenantID, err := s.tenantForIdentity(ctx)
		if err != nil {
			return err
		}
		if t.identityLoginOwned != "" {
			inTenant, args := s.inIdentityTenant(tenantID, s.timeArg(at), key, "email", address)
			if _, err := tx.ExecContext(ctx, s.bind("UPDATE "+t.identity+" SET "+t.identityRevokedAt+" = ? WHERE "+
				t.identityPrincipal+" = ? AND "+t.identityKind+" = ? AND "+t.identityLoginOwned+" = "+s.boolTrue()+
				" AND "+t.identityAddress+" <> ? AND "+t.identityRevokedAt+" IS NULL"+inTenant),
				args...); err != nil {
				return fmt.Errorf("identity: revoke stale login email identities: %w", err)
			}
		}
		inTenant, args := s.inIdentityTenant(tenantID, "email", address, key)
		query := s.bind("SELECT " + t.identityID + ", " + t.identityTrust + " FROM " + t.identity +
			" WHERE " + t.identityKind + " = ? AND " + t.identityAddress + " = ? AND " + t.identityPrincipal + " = ? AND " + t.identityRevokedAt + " IS NULL" + inTenant +
			" ORDER BY " + t.identityCreatedAt + ", " + t.identityID + " LIMIT 1")
		find := func() (*LoginIdentity, error) {
			var id, held string
			switch err := tx.QueryRowContext(ctx, query, args...).Scan(&id, &held); {
			case errors.Is(err, sql.ErrNoRows):
				return nil, nil
			case err != nil:
				return nil, fmt.Errorf("identity: find the login's email identity: %w", err)
			}
			return &LoginIdentity{ID: s.identityKey.toWire(id), Address: address, Trust: held}, nil
		}
		found, err := find()
		if err != nil {
			return err
		}
		if found != nil {
			result = found
			return nil
		}
		if err := s.insertLoginIdentity(ctx, tx, key, rec.User.Login, trust, at); err != nil {
			return err
		}
		found, err = find()
		if err != nil {
			return err
		}
		if found == nil {
			return errors.New("identity: the login's email identity is missing once written")
		}
		result = found
		return nil
	})
	return result, err
}

// ChangeLogin implements LoginIdentityStore (#815).
func (s *SQLStore) ChangeLogin(ctx context.Context, userID, newLogin, trust string, at time.Time) (User, error) {
	parsed, err := s.parseNewLogin(newLogin)
	if err != nil {
		return User{}, err
	}
	key, ok := s.userKey.toDB(userID)
	if !ok {
		return User{}, ErrNotFound
	}
	newAddress, hasNewAddr := LoginAddress(parsed)
	t := s.t
	var updated User
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		rec, err := s.findUser(ctx, tx, t.userKey, key)
		if err != nil {
			return err
		}
		if parsed == s.normalizeStoredLogin(rec.User.Login) {
			rec.User.Roles, err = s.userRolesIn(ctx, tx, key)
			if err != nil {
				return err
			}
			updated = rec.User
			return nil
		}
		var one int
		switch err := tx.QueryRowContext(ctx, s.bind("SELECT 1 FROM "+t.user+" WHERE "+t.userLogin+" = ? AND "+t.userKey+" <> ?"), parsed, key).Scan(&one); {
		case err == nil:
			return ErrLoginTaken
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("identity: look up a login: %w", err)
		}
		if _, err := tx.ExecContext(ctx, s.bind("UPDATE "+t.user+" SET "+t.userLogin+" = ? WHERE "+t.userKey+" = ?"), parsed, key); err != nil {
			if isUniqueViolation(err) {
				return ErrLoginTaken
			}
			return fmt.Errorf("identity: update a login: %w", err)
		}
		if s.HasLoginIdentities() && hasNewAddr {
			tenantID, err := s.tenantForIdentity(ctx)
			if err != nil {
				return err
			}
			var replaced []string
			args := []any{s.timeArg(at), key, "email", newAddress}
			if t.identityLoginOwned != "" {
				replaced = append(replaced, t.identityLoginOwned+" = "+s.boolTrue())
			}
			if oldAddress, ok := LoginAddress(rec.User.Login); ok {
				replaced = append(replaced, t.identityAddress+" = ?")
				args = append(args, oldAddress)
			}
			if len(replaced) > 0 {
				inTenant, args := s.inIdentityTenant(tenantID, args...)
				if _, err := tx.ExecContext(ctx, s.bind("UPDATE "+t.identity+" SET "+t.identityRevokedAt+" = ? WHERE "+
					t.identityPrincipal+" = ? AND "+t.identityKind+" = ? AND "+t.identityRevokedAt+" IS NULL AND "+
					t.identityAddress+" <> ? AND ("+strings.Join(replaced, " OR ")+")"+inTenant), args...); err != nil {
					return fmt.Errorf("identity: revoke old login email identity: %w", err)
				}
			}
			var existingID string
			inTenant, args := s.inIdentityTenant(tenantID, "email", newAddress, key)
			switch err := tx.QueryRowContext(ctx, s.bind("SELECT "+t.identityID+" FROM "+t.identity+
				" WHERE "+t.identityKind+" = ? AND "+t.identityAddress+" = ? AND "+t.identityPrincipal+" = ? AND "+t.identityRevokedAt+" IS NULL"+inTenant+" LIMIT 1"),
				args...).Scan(&existingID); {
			case errors.Is(err, sql.ErrNoRows):
				if err := s.insertLoginIdentity(ctx, tx, key, parsed, trust, at); err != nil {
					return err
				}
			case err != nil:
				return fmt.Errorf("identity: find the new login's email identity: %w", err)
			}
		}
		after, err := s.findUser(ctx, tx, t.userKey, key)
		if err != nil {
			return err
		}
		after.User.Roles, err = s.userRolesIn(ctx, tx, key)
		if err != nil {
			return err
		}
		updated = after.User
		return nil
	})
	return updated, err
}

// SetPassword implements Store.
func (s *SQLStore) SetPassword(ctx context.Context, userID, passwordHash string, at time.Time, keepSession string) error {
	key, ok := s.userKey.toDB(userID)
	if !ok {
		return ErrNotFound
	}
	var keep string
	if keepSession != "" {
		if keep, ok = s.sessionKey.toDB(keepSession); !ok {
			return ErrNotFound
		}
	}
	t := s.t
	txCtx := ctx
	if s.t.grantTenant != "" {
		txCtx = tenancy.WithSystemBypass(ctx)
	}
	return s.inTx(txCtx, func(tx *sql.Tx) error {
		if found, err := s.exists(ctx, tx, t.user, t.userKey, key); err != nil || !found {
			return orNotFound(err)
		}
		if _, err := tx.ExecContext(ctx, s.bind("INSERT INTO "+t.credential+" ("+t.credentialUser+", "+t.passwordHash+", "+t.passwordChangedAt+") VALUES (?, ?, ?)"+
			" ON CONFLICT ("+t.credentialUser+") DO UPDATE SET "+t.passwordHash+" = excluded."+t.passwordHash+", "+t.passwordChangedAt+" = excluded."+t.passwordChangedAt),
			key, passwordHash, s.timeArg(at)); err != nil {
			return fmt.Errorf("identity: set a password: %w", err)
		}
		return s.revokeUserSessions(ctx, tx, key, keep, at)
	})
}

// RehashPassword implements Store.
func (s *SQLStore) RehashPassword(ctx context.Context, userID, oldHash, newHash string) error {
	key, ok := s.userKey.toDB(userID)
	if !ok {
		return ErrNotFound
	}
	t := s.t
	if _, err := s.db.ExecContext(ctx, s.bind("UPDATE "+t.credential+" SET "+t.passwordHash+" = ? WHERE "+t.credentialUser+" = ? AND "+t.passwordHash+" = ?"),
		newHash, key, oldHash); err != nil {
		return fmt.Errorf("identity: rehash a password: %w", err)
	}
	return nil
}

// SetDisabled implements Store.
func (s *SQLStore) SetDisabled(ctx context.Context, userID string, disabled bool, at time.Time) error {
	key, ok := s.userKey.toDB(userID)
	if !ok {
		return ErrNotFound
	}
	t := s.t
	txCtx := ctx
	if s.t.grantTenant != "" {
		txCtx = tenancy.WithSystemBypass(ctx)
	}
	return s.inTx(txCtx, func(tx *sql.Tx) error {
		if found, err := s.exists(ctx, tx, t.user, t.userKey, key); err != nil || !found {
			return orNotFound(err)
		}
		if !disabled {
			if _, err := tx.ExecContext(ctx, s.bind("UPDATE "+t.credential+" SET "+t.disabled+" = NULL WHERE "+t.credentialUser+" = ?"), key); err != nil {
				return fmt.Errorf("identity: enable a user: %w", err)
			}
			return nil
		}
		// A user without a credential gets one with no password, which
		// matches none, so the user still reads as disabled.
		if _, err := tx.ExecContext(ctx, s.bind("INSERT INTO "+t.credential+" ("+t.credentialUser+", "+t.passwordHash+", "+t.passwordChangedAt+", "+t.disabled+") VALUES (?, '', ?, ?)"+
			" ON CONFLICT ("+t.credentialUser+") DO UPDATE SET "+t.disabled+" = excluded."+t.disabled),
			key, s.timeArg(at), s.timeArg(at)); err != nil {
			return fmt.Errorf("identity: disable a user: %w", err)
		}
		if err := s.revokeUserSessions(ctx, tx, key, "", at); err != nil {
			return err
		}
		if err := s.revokeUserAPIKeys(ctx, tx, key, at); err != nil {
			return err
		}
		return s.revokeUserOAuthGrants(ctx, tx, key, at)
	})
}

// CreateSession implements Store.
func (s *SQLStore) CreateSession(ctx context.Context, ns NewSession) (Session, error) {
	key, ok := s.userKey.toDB(ns.UserID)
	if !ok {
		return Session{}, ErrNotFound
	}
	t := s.t
	var id string
	if err := s.db.QueryRowContext(ctx, s.bind("INSERT INTO "+t.session+" ("+t.sessionUser+", "+t.tokenHash+", "+t.createdAt+", "+t.expiresAt+") VALUES (?, ?, ?, ?) RETURNING "+t.sessionID),
		key, ns.TokenHash, s.timeArg(ns.CreatedAt), s.timeArg(ns.ExpiresAt)).Scan(&id); err != nil {
		return Session{}, fmt.Errorf("identity: create a session: %w", err)
	}
	return Session{ID: s.sessionKey.toWire(id), UserID: ns.UserID, CreatedAt: ns.CreatedAt.UTC(), ExpiresAt: ns.ExpiresAt.UTC()}, nil
}

// FindSession implements Store.
func (s *SQLStore) FindSession(ctx context.Context, tokenHash string) (SessionRecord, error) {
	t := s.t
	query := "SELECT s." + t.sessionID + ", s." + t.sessionUser + ", s." + t.createdAt + ", s." + t.expiresAt + ", s." + t.lastSeenAt + ", s." + t.revokedAt +
		", u." + t.userLogin + ", u." + t.userName + ", " + guestColumn("u", t.userGuest) + ", c." + t.disabled + ", c." + t.pending +
		" FROM " + t.session + " s JOIN " + t.user + " u ON u." + t.userKey + " = s." + t.sessionUser +
		" LEFT JOIN " + t.credential + " c ON c." + t.credentialUser + " = s." + t.sessionUser +
		" WHERE s." + t.tokenHash + " = ?"
	var id, user, login, name string
	var guest bool
	var created, expires, lastSeen, revoked, disabled, pending timeScan
	err := s.db.QueryRowContext(ctx, s.bind(query), tokenHash).Scan(&id, &user, &created, &expires, &lastSeen, &revoked, &login, &name, &guest, &disabled, &pending)
	if errors.Is(err, sql.ErrNoRows) {
		return SessionRecord{}, ErrNotFound
	}
	if err != nil {
		return SessionRecord{}, fmt.Errorf("identity: find a session: %w", err)
	}
	userID := s.userKey.toWire(user)
	return SessionRecord{
		Session: Session{
			ID: s.sessionKey.toWire(id), UserID: userID, CreatedAt: created.t, ExpiresAt: expires.t,
			LastSeenAt: lastSeen.ptr(), RevokedAt: revoked.ptr(),
		},
		User: User{ID: userID, Login: login, Name: name, Guest: guest, Disabled: disabled.valid, Pending: pending.valid},
	}, nil
}

// TouchSession implements Store.
func (s *SQLStore) TouchSession(ctx context.Context, sessionID string, at, staleBefore time.Time) error {
	id, ok := s.sessionKey.toDB(sessionID)
	if !ok {
		return ErrNotFound
	}
	t := s.t
	if _, err := s.db.ExecContext(ctx, s.bind("UPDATE "+t.session+" SET "+t.lastSeenAt+" = ? WHERE "+t.sessionID+" = ? AND ("+t.lastSeenAt+" IS NULL OR "+t.lastSeenAt+" < ?)"),
		s.timeArg(at), id, s.timeArg(staleBefore)); err != nil {
		return fmt.Errorf("identity: touch a session: %w", err)
	}
	return nil
}

// sameSessionID reports whether a and b name the same session id, whether in
// base62 or hyphenated UUID form.
func sameSessionID(a, b string) bool {
	if a == b {
		return true
	}
	ua, errA := superscalar.ParseUUID(a)
	ub, errB := superscalar.ParseUUID(b)
	return errA == nil && errB == nil && ua == ub
}

// RevokeSession implements Store.
func (s *SQLStore) RevokeSession(ctx context.Context, sessionID string, at time.Time) error {
	id, ok := s.sessionKey.toDB(sessionID)
	if !ok {
		return ErrNotFound
	}
	t := s.t
	if _, err := s.db.ExecContext(ctx, s.bind("UPDATE "+t.session+" SET "+t.revokedAt+" = ? WHERE "+t.sessionID+" = ? AND "+t.revokedAt+" IS NULL"),
		s.timeArg(at), id); err != nil {
		return fmt.Errorf("identity: revoke a session: %w", err)
	}
	return nil
}

// ListSessions implements Store.
func (s *SQLStore) ListSessions(ctx context.Context, userID string) ([]Session, error) {
	user, ok := s.userKey.toDB(userID)
	if !ok {
		return nil, ErrNotFound
	}
	t := s.t
	query := "SELECT s." + t.sessionID + ", s." + t.sessionUser + ", s." + t.createdAt + ", s." + t.expiresAt + ", s." + t.lastSeenAt + ", s." + t.revokedAt +
		" FROM " + t.session + " s WHERE s." + t.sessionUser + " = ? AND s." + t.revokedAt + " IS NULL" +
		" ORDER BY s." + t.createdAt + " DESC, s." + t.sessionID + " DESC"
	rows, err := s.db.QueryContext(ctx, s.bind(query), user)
	if err != nil {
		return nil, fmt.Errorf("identity: list sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	sessions := []Session{}
	for rows.Next() {
		var id, userDB string
		var created, expires, lastSeen, revoked timeScan
		if err := rows.Scan(&id, &userDB, &created, &expires, &lastSeen, &revoked); err != nil {
			return nil, fmt.Errorf("identity: list sessions: %w", err)
		}
		sessions = append(sessions, Session{
			ID:         s.sessionKey.toWire(id),
			UserID:     s.userKey.toWire(userDB),
			CreatedAt:  created.t,
			ExpiresAt:  expires.t,
			LastSeenAt: lastSeen.ptr(),
			RevokedAt:  revoked.ptr(),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("identity: list sessions: %w", err)
	}
	return sessions, nil
}

// RevokeUserSession implements Store.
func (s *SQLStore) RevokeUserSession(ctx context.Context, userID, sessionID string, at time.Time) error {
	user, ok := s.userKey.toDB(userID)
	if !ok {
		return ErrNotFound
	}
	id, ok := s.sessionKey.toDB(sessionID)
	if !ok {
		return ErrNotFound
	}
	t := s.t
	res, err := s.db.ExecContext(ctx, s.bind("UPDATE "+t.session+" SET "+t.revokedAt+" = ? WHERE "+t.sessionID+" = ? AND "+t.sessionUser+" = ? AND "+t.revokedAt+" IS NULL"),
		s.timeArg(at), id, user)
	if err != nil {
		return fmt.Errorf("identity: revoke a session: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("identity: revoke a session: %w", err)
	} else if n == 0 {
		return ErrNotFound
	}
	return nil
}

// RevokeUserSessions implements Store.
func (s *SQLStore) RevokeUserSessions(ctx context.Context, userID, exceptSession string, at time.Time) error {
	key, ok := s.userKey.toDB(userID)
	if !ok {
		return ErrNotFound
	}
	var keep string
	if exceptSession != "" {
		if keep, ok = s.sessionKey.toDB(exceptSession); !ok {
			return ErrNotFound
		}
	}
	return s.revokeUserSessions(ctx, s.db, key, keep, at)
}

// revokeUserSessions revokes the live sessions of the user with the
// database key key, but the session with the database key keep.
func (s *SQLStore) revokeUserSessions(ctx context.Context, q querier, key, keep string, at time.Time) error {
	t := s.t
	query := "UPDATE " + t.session + " SET " + t.revokedAt + " = ? WHERE " + t.sessionUser + " = ? AND " + t.revokedAt + " IS NULL"
	args := []any{s.timeArg(at), key}
	if keep != "" {
		query += " AND " + t.sessionID + " <> ?"
		args = append(args, keep)
	}
	if _, err := q.ExecContext(ctx, s.bind(query), args...); err != nil {
		return fmt.Errorf("identity: revoke a user's sessions: %w", err)
	}
	return nil
}

// HasAPIKeys implements Store.
func (s *SQLStore) HasAPIKeys() bool { return s.desc.APIKey != nil }

// apiKeyColumns are an API key's columns as apiKeyScan reads them, of the
// table aliased k.
func (s *SQLStore) apiKeyColumns() string {
	return s.apiKeyColumnsFor("k")
}

// apiKeyColumnsFor are an API key's columns with an optional table alias
// (empty for RETURNING clauses), substituting NULL for optional columns
// omitted by older v1 descriptors.
func (s *SQLStore) apiKeyColumnsFor(alias string) string {
	t := s.t
	ref := func(col string) string {
		if alias == "" {
			return col
		}
		return alias + "." + col
	}
	hint := "NULL"
	if t.apiKeyTokenHint != "" {
		hint = ref(t.apiKeyTokenHint)
	}
	origins := "NULL"
	if t.apiKeyAllowedOrigins != "" {
		origins = s.listRead(alias, t.apiKeyAllowedOrigins)
	}
	addresses := "NULL"
	if t.apiKeyAllowedAddresses != "" {
		addresses = s.listRead(alias, t.apiKeyAllowedAddresses)
	}
	return ref(t.apiKeyID) + ", " + ref(t.apiKeyUser) + ", " + ref(t.apiKeyName) + ", " + hint +
		", " + s.listRead(alias, t.apiKeyPermissions) + ", " + origins + ", " + addresses +
		", " + ref(t.apiKeyCreatedAt) + ", " + ref(t.apiKeyExpiresAt) + ", " + ref(t.apiKeyLastUsedAt) + ", " + ref(t.apiKeyRevokedAt)
}

// apiKeyScan is where a row of apiKeyColumns is scanned.
type apiKeyScan struct {
	id, user, name                            string
	tokenHint                                 sql.NullString
	permissions, allowedOrigins, allowedAddrs sql.NullString
	created, expires, lastUsed, revoked       timeScan
}

func (a *apiKeyScan) dest() []any {
	return []any{&a.id, &a.user, &a.name, &a.tokenHint, &a.permissions, &a.allowedOrigins, &a.allowedAddrs, &a.created, &a.expires, &a.lastUsed, &a.revoked}
}

func parseNullableList(src sql.NullString, what, id string) ([]string, error) {
	if !src.Valid {
		return nil, nil
	}
	out := []string{}
	if src.String != "" {
		if err := json.Unmarshal([]byte(src.String), &out); err != nil {
			return nil, fmt.Errorf("identity: read API key %s's %s: %w", id, what, err)
		}
		if out == nil {
			out = []string{}
		}
	}
	return out, nil
}

// apiKey is the API key a scanned. Null list columns stay nil.
func (s *SQLStore) apiKey(a *apiKeyScan) (APIKey, error) {
	key := APIKey{
		ID: s.apiKeyKey.toWire(a.id), UserID: s.userKey.toWire(a.user), Name: a.name,
		TokenHint: a.tokenHint.String,
		CreatedAt: a.created.t, ExpiresAt: a.expires.t, LastUsedAt: a.lastUsed.ptr(), RevokedAt: a.revoked.ptr(),
	}
	var err error
	if key.Permissions, err = parseNullableList(a.permissions, "permissions", key.ID); err != nil {
		return APIKey{}, err
	}
	if key.AllowedOrigins, err = parseNullableList(a.allowedOrigins, "allowedOrigins", key.ID); err != nil {
		return APIKey{}, err
	}
	if key.AllowedAddresses, err = parseNullableList(a.allowedAddrs, "allowedAddresses", key.ID); err != nil {
		return APIKey{}, err
	}
	return key, nil
}

// CreateAPIKey implements Store.
func (s *SQLStore) CreateAPIKey(ctx context.Context, nk NewAPIKeyRow) (APIKey, error) {
	if !s.HasAPIKeys() {
		return APIKey{}, ErrNoAPIKeys
	}
	t := s.t
	if (len(nk.AllowedOrigins) > 0 && t.apiKeyAllowedOrigins == "") || (len(nk.AllowedAddresses) > 0 && t.apiKeyAllowedAddresses == "") {
		return APIKey{}, ErrNoAPIKeyBindings
	}
	user, ok := s.userKey.toDB(nk.UserID)
	if !ok {
		return APIKey{}, ErrNotFound
	}
	cols := []string{t.apiKeyUser, t.apiKeyName, t.apiKeyTokenHash}
	vals := []string{"?", "?", "?"}
	args := []any{user, nk.Name, nk.TokenHash}
	tokenHint := ""
	if t.apiKeyTokenHint != "" {
		cols = append(cols, t.apiKeyTokenHint)
		if nk.TokenHint == "" {
			vals = append(vals, "NULL")
		} else {
			vals = append(vals, "?")
			args = append(args, nk.TokenHint)
			tokenHint = nk.TokenHint
		}
	}
	cols = append(cols, t.apiKeyPermissions)
	if nk.Permissions == nil {
		vals = append(vals, "NULL")
	} else {
		vals = append(vals, s.permissionsWrite())
		args = append(args, permissionsJSON(nk.Permissions))
	}
	if t.apiKeyAllowedOrigins != "" {
		cols = append(cols, t.apiKeyAllowedOrigins)
		if nk.AllowedOrigins == nil {
			vals = append(vals, "NULL")
		} else {
			vals = append(vals, s.permissionsWrite())
			args = append(args, permissionsJSON(nk.AllowedOrigins))
		}
	}
	if t.apiKeyAllowedAddresses != "" {
		cols = append(cols, t.apiKeyAllowedAddresses)
		if nk.AllowedAddresses == nil {
			vals = append(vals, "NULL")
		} else {
			vals = append(vals, s.permissionsWrite())
			args = append(args, permissionsJSON(nk.AllowedAddresses))
		}
	}
	cols = append(cols, t.apiKeyCreatedAt, t.apiKeyExpiresAt)
	vals = append(vals, "?", "?")
	args = append(args, s.timeArg(nk.CreatedAt), s.timeArg(nk.ExpiresAt))
	var id string
	query := "INSERT INTO " + t.apiKey + " (" + strings.Join(cols, ", ") + ") VALUES (" + strings.Join(vals, ", ") + ") RETURNING " + t.apiKeyID
	if err := s.db.QueryRowContext(ctx, s.bind(query), args...).Scan(&id); err != nil {
		return APIKey{}, fmt.Errorf("identity: create an API key: %w", err)
	}
	return APIKey{
		ID: s.apiKeyKey.toWire(id), UserID: s.userKey.toWire(user), Name: nk.Name,
		TokenHint:        tokenHint,
		Permissions:      slices.Clone(nk.Permissions),
		AllowedOrigins:   slices.Clone(nk.AllowedOrigins),
		AllowedAddresses: slices.Clone(nk.AllowedAddresses),
		CreatedAt:        nk.CreatedAt.UTC(), ExpiresAt: nk.ExpiresAt.UTC(),
	}, nil
}

// FindAPIKey implements Store.
func (s *SQLStore) FindAPIKey(ctx context.Context, tokenHash string) (APIKeyRecord, error) {
	if !s.HasAPIKeys() {
		return APIKeyRecord{}, ErrNotFound
	}
	t := s.t
	query := "SELECT " + s.apiKeyColumns() + ", u." + t.userLogin + ", u." + t.userName + ", " + guestColumn("u", t.userGuest) + ", c." + t.disabled + ", c." + t.pending +
		" FROM " + t.apiKey + " k JOIN " + t.user + " u ON u." + t.userKey + " = k." + t.apiKeyUser +
		" LEFT JOIN " + t.credential + " c ON c." + t.credentialUser + " = k." + t.apiKeyUser +
		" WHERE k." + t.apiKeyTokenHash + " = ?"
	var a apiKeyScan
	var login, name string
	var guest bool
	var disabled, pending timeScan
	err := s.db.QueryRowContext(ctx, s.bind(query), tokenHash).Scan(append(a.dest(), &login, &name, &guest, &disabled, &pending)...)
	if errors.Is(err, sql.ErrNoRows) {
		return APIKeyRecord{}, ErrNotFound
	}
	if err != nil {
		return APIKeyRecord{}, fmt.Errorf("identity: find an API key: %w", err)
	}
	key, err := s.apiKey(&a)
	if err != nil {
		return APIKeyRecord{}, err
	}
	return APIKeyRecord{
		APIKey: key,
		User:   User{ID: key.UserID, Login: login, Name: name, Guest: guest, Disabled: disabled.valid, Pending: pending.valid},
	}, nil
}

// TouchAPIKey implements Store.
func (s *SQLStore) TouchAPIKey(ctx context.Context, keyID string, at, staleBefore time.Time) error {
	if !s.HasAPIKeys() {
		return ErrNoAPIKeys
	}
	id, ok := s.apiKeyKey.toDB(keyID)
	if !ok {
		return ErrNotFound
	}
	t := s.t
	if _, err := s.db.ExecContext(ctx, s.bind("UPDATE "+t.apiKey+" SET "+t.apiKeyLastUsedAt+" = ? WHERE "+t.apiKeyID+" = ? AND ("+t.apiKeyLastUsedAt+" IS NULL OR "+t.apiKeyLastUsedAt+" < ?)"),
		s.timeArg(at), id, s.timeArg(staleBefore)); err != nil {
		return fmt.Errorf("identity: touch an API key: %w", err)
	}
	return nil
}

// ListAPIKeys implements Store.
func (s *SQLStore) ListAPIKeys(ctx context.Context, userID string) ([]APIKey, error) {
	if !s.HasAPIKeys() {
		return nil, ErrNoAPIKeys
	}
	user, ok := s.userKey.toDB(userID)
	if !ok {
		return nil, ErrNotFound
	}
	t := s.t
	rows, err := s.db.QueryContext(ctx, s.bind("SELECT "+s.apiKeyColumns()+" FROM "+t.apiKey+" k WHERE k."+t.apiKeyUser+" = ? AND k."+t.apiKeyRevokedAt+" IS NULL"+
		" ORDER BY k."+t.apiKeyCreatedAt+" DESC, k."+t.apiKeyID+" DESC"), user)
	if err != nil {
		return nil, fmt.Errorf("identity: list API keys: %w", err)
	}
	defer func() { _ = rows.Close() }()
	keys := []APIKey{}
	for rows.Next() {
		var a apiKeyScan
		if err := rows.Scan(a.dest()...); err != nil {
			return nil, fmt.Errorf("identity: list API keys: %w", err)
		}
		key, err := s.apiKey(&a)
		if err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("identity: list API keys: %w", err)
	}
	return keys, nil
}

// RevokeAPIKey implements Store.
func (s *SQLStore) RevokeAPIKey(ctx context.Context, userID, keyID string, at time.Time) error {
	if !s.HasAPIKeys() {
		return ErrNoAPIKeys
	}
	user, ok := s.userKey.toDB(userID)
	if !ok {
		return ErrNotFound
	}
	id, ok := s.apiKeyKey.toDB(keyID)
	if !ok {
		return ErrNotFound
	}
	t := s.t
	res, err := s.db.ExecContext(ctx, s.bind("UPDATE "+t.apiKey+" SET "+t.apiKeyRevokedAt+" = ? WHERE "+t.apiKeyID+" = ? AND "+t.apiKeyUser+" = ? AND "+t.apiKeyRevokedAt+" IS NULL"),
		s.timeArg(at), id, user)
	if err != nil {
		return fmt.Errorf("identity: revoke an API key: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("identity: revoke an API key: %w", err)
	} else if n == 0 {
		return ErrNotFound
	}
	return nil
}

// RotateAPIKey implements Store.
func (s *SQLStore) RotateAPIKey(ctx context.Context, userID, keyID, tokenHash, tokenHint string, now time.Time) (APIKey, error) {
	if !s.HasAPIKeys() {
		return APIKey{}, ErrNoAPIKeys
	}
	user, ok := s.userKey.toDB(userID)
	if !ok {
		return APIKey{}, ErrNotFound
	}
	id, ok := s.apiKeyKey.toDB(keyID)
	if !ok {
		return APIKey{}, ErrNotFound
	}
	t := s.t
	sets := []string{t.apiKeyTokenHash + " = ?"}
	args := []any{tokenHash}
	if t.apiKeyTokenHint != "" {
		if tokenHint == "" {
			sets = append(sets, t.apiKeyTokenHint+" = NULL")
		} else {
			sets = append(sets, t.apiKeyTokenHint+" = ?")
			args = append(args, tokenHint)
		}
	}
	args = append(args, id, user, s.timeArg(now))
	query := "UPDATE " + t.apiKey + " SET " + strings.Join(sets, ", ") +
		" WHERE " + t.apiKeyID + " = ? AND " + t.apiKeyUser + " = ? AND " + t.apiKeyRevokedAt + " IS NULL AND " + t.apiKeyExpiresAt + " > ?" +
		" RETURNING " + s.apiKeyColumnsFor("")
	var a apiKeyScan
	err := s.db.QueryRowContext(ctx, s.bind(query), args...).Scan(a.dest()...)
	if errors.Is(err, sql.ErrNoRows) {
		return APIKey{}, ErrNotFound
	}
	if err != nil {
		return APIKey{}, fmt.Errorf("identity: rotate an API key: %w", err)
	}
	return s.apiKey(&a)
}

// revokeUserAPIKeys revokes the live API keys of the user with the
// database key key, when the descriptor names their table.
func (s *SQLStore) revokeUserAPIKeys(ctx context.Context, q querier, key string, at time.Time) error {
	if !s.HasAPIKeys() {
		return nil
	}
	t := s.t
	if _, err := q.ExecContext(ctx, s.bind("UPDATE "+t.apiKey+" SET "+t.apiKeyRevokedAt+" = ? WHERE "+t.apiKeyUser+" = ? AND "+t.apiKeyRevokedAt+" IS NULL"),
		s.timeArg(at), key); err != nil {
		return fmt.Errorf("identity: revoke a user's API keys: %w", err)
	}
	return nil
}

// HasOAuth implements Store.
func (s *SQLStore) HasOAuth() bool { return s.desc.OAuth != nil }

// FindOAuthToken implements Store.
func (s *SQLStore) FindOAuthToken(ctx context.Context, tokenHash string) (OAuthTokenRecord, error) {
	if !s.HasOAuth() {
		return OAuthTokenRecord{}, ErrNotFound
	}
	t := s.t
	query := "SELECT tok." + t.oauthTokenID + ", tok." + t.oauthTokenGrant + ", tok." + t.oauthTokenKind +
		", tok." + t.oauthTokenCreatedAt + ", tok." + t.oauthTokenExpiresAt + ", tok." + t.oauthTokenUsedAt + ", tok." + t.oauthTokenRevokedAt +
		", g." + t.oauthGrantID + ", g." + t.oauthGrantUser + ", g." + t.oauthGrantClient + ", " + s.listRead("g", t.oauthGrantPermissions) +
		", g." + t.oauthGrantResource + ", g." + t.oauthGrantCreatedAt + ", g." + t.oauthGrantExpiresAt + ", g." + t.oauthGrantLastUsedAt + ", g." + t.oauthGrantRevokedAt +
		", u." + t.userLogin + ", u." + t.userName + ", " + guestColumn("u", t.userGuest) + ", c." + t.disabled + ", c." + t.pending +
		" FROM " + t.oauthToken + " tok JOIN " + t.oauthGrant + " g ON g." + t.oauthGrantID + " = tok." + t.oauthTokenGrant +
		" JOIN " + t.user + " u ON u." + t.userKey + " = g." + t.oauthGrantUser +
		" LEFT JOIN " + t.credential + " c ON c." + t.credentialUser + " = g." + t.oauthGrantUser +
		" WHERE tok." + t.oauthTokenHash + " = ?"
	var tokID, tokGrant, tokKind string
	var tokCreated, tokExpires, tokUsed, tokRevoked timeScan
	var grantID, grantUser, grantClient, grantResource string
	var grantPermissions sql.NullString
	var grantCreated, grantExpires, grantLastUsed, grantRevoked timeScan
	var login, name string
	var guest bool
	var disabled, pending timeScan
	err := s.db.QueryRowContext(ctx, s.bind(query), tokenHash).Scan(
		&tokID, &tokGrant, &tokKind, &tokCreated, &tokExpires, &tokUsed, &tokRevoked,
		&grantID, &grantUser, &grantClient, &grantPermissions, &grantResource, &grantCreated, &grantExpires, &grantLastUsed, &grantRevoked,
		&login, &name, &guest, &disabled, &pending,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return OAuthTokenRecord{}, ErrNotFound
	}
	if err != nil {
		return OAuthTokenRecord{}, fmt.Errorf("identity: find an OAuth token: %w", err)
	}
	wireGrantID := s.sessionKey.toWire(grantID)
	wireUserID := s.userKey.toWire(grantUser)
	grant := OAuthGrant{
		ID: wireGrantID, UserID: wireUserID, ClientID: s.sessionKey.toWire(grantClient),
		Resource: grantResource, CreatedAt: grantCreated.t, ExpiresAt: grantExpires.t,
		LastUsedAt: grantLastUsed.ptr(), RevokedAt: grantRevoked.ptr(),
	}
	if grantPermissions.Valid {
		grant.Permissions = []string{}
		if grantPermissions.String != "" {
			if err := json.Unmarshal([]byte(grantPermissions.String), &grant.Permissions); err != nil {
				return OAuthTokenRecord{}, fmt.Errorf("identity: read OAuth grant %s's permissions: %w", grant.ID, err)
			}
			if grant.Permissions == nil {
				grant.Permissions = []string{}
			}
		}
	}
	return OAuthTokenRecord{
		Token: OAuthToken{
			ID: s.sessionKey.toWire(tokID), GrantID: s.sessionKey.toWire(tokGrant), Kind: tokKind,
			CreatedAt: tokCreated.t, ExpiresAt: tokExpires.t, UsedAt: tokUsed.ptr(), RevokedAt: tokRevoked.ptr(),
		},
		Grant: grant,
		User:  User{ID: wireUserID, Login: login, Name: name, Guest: guest, Disabled: disabled.valid, Pending: pending.valid},
	}, nil
}

// TouchOAuthGrant implements Store.
func (s *SQLStore) TouchOAuthGrant(ctx context.Context, grantID string, at, staleBefore time.Time) error {
	if !s.HasOAuth() {
		return ErrNoOAuth
	}
	id, ok := s.sessionKey.toDB(grantID)
	if !ok {
		return ErrNotFound
	}
	t := s.t
	if _, err := s.db.ExecContext(ctx, s.bind("UPDATE "+t.oauthGrant+" SET "+t.oauthGrantLastUsedAt+" = ? WHERE "+t.oauthGrantID+" = ? AND ("+t.oauthGrantLastUsedAt+" IS NULL OR "+t.oauthGrantLastUsedAt+" < ?)"),
		s.timeArg(at), id, s.timeArg(staleBefore)); err != nil {
		return fmt.Errorf("identity: touch an OAuth grant: %w", err)
	}
	return nil
}

// revokeUserOAuthGrants revokes the live OAuth grants and their tokens of the
// user with the database key key, when the descriptor names the OAuth tables.
func (s *SQLStore) revokeUserOAuthGrants(ctx context.Context, q querier, key string, at time.Time) error {
	if !s.HasOAuth() {
		return nil
	}
	t := s.t
	now := s.timeArg(at)
	if _, err := q.ExecContext(ctx, s.bind("UPDATE "+t.oauthToken+" SET "+t.oauthTokenRevokedAt+" = ? WHERE "+t.oauthTokenRevokedAt+" IS NULL AND "+t.oauthTokenGrant+" IN (SELECT "+t.oauthGrantID+" FROM "+t.oauthGrant+" WHERE "+t.oauthGrantUser+" = ? AND "+t.oauthGrantRevokedAt+" IS NULL)"),
		now, key); err != nil {
		return fmt.Errorf("identity: revoke a user's OAuth tokens: %w", err)
	}
	if _, err := q.ExecContext(ctx, s.bind("UPDATE "+t.oauthGrant+" SET "+t.oauthGrantRevokedAt+" = ? WHERE "+t.oauthGrantUser+" = ? AND "+t.oauthGrantRevokedAt+" IS NULL"),
		now, key); err != nil {
		return fmt.Errorf("identity: revoke a user's OAuth grants: %w", err)
	}
	return nil
}

// HasRoles implements Store.
func (s *SQLStore) HasRoles() bool { return s.desc.Role != nil }

// grantedRole is a role and the database key of a user who holds it.
type grantedRole struct {
	user string
	role Role
}

// queryRoles reads roles: key, name and permissions, after the holder's
// key when withUser.
func (s *SQLStore) queryRoles(ctx context.Context, q querier, query string, withUser bool, args ...any) ([]grantedRole, error) {
	rows, err := q.QueryContext(ctx, s.bind(query), args...)
	if err != nil {
		return nil, fmt.Errorf("identity: read roles: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []grantedRole
	for rows.Next() {
		var user, key, name string
		var permissions sql.NullString
		dest := []any{&key, &name, &permissions}
		if withUser {
			dest = append([]any{&user}, dest...)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("identity: read roles: %w", err)
		}
		role := Role{ID: s.roleKey.toWire(key), Name: name, Permissions: []string{}}
		if permissions.Valid && permissions.String != "" {
			if err := json.Unmarshal([]byte(permissions.String), &role.Permissions); err != nil {
				return nil, fmt.Errorf("identity: read role %s's permissions: %w", name, err)
			}
			if role.Permissions == nil {
				role.Permissions = []string{}
			}
		}
		out = append(out, grantedRole{user: s.userKey.toWire(user), role: role})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("identity: read roles: %w", err)
	}
	return out, nil
}

func (s *SQLStore) roleSelect() string {
	return "SELECT r." + s.t.roleKey + ", r." + s.t.roleName + ", " + s.permissionsRead("r") + " FROM " + s.t.role + " r"
}

func rolesOf(granted []grantedRole) []Role {
	roles := make([]Role, len(granted))
	for i, g := range granted {
		roles[i] = g.role
	}
	sortRoles(roles)
	return roles
}

// sortRoles orders roles by name, in byte order, the same in every
// dialect and database collation.
func sortRoles(roles []Role) {
	slices.SortFunc(roles, func(a, b Role) int { return strings.Compare(a.Name, b.Name) })
}

// UserRoles implements Store.
func (s *SQLStore) UserRoles(ctx context.Context, userID string) ([]Role, error) {
	if !s.HasRoles() {
		return []Role{}, nil
	}
	key, ok := s.userKey.toDB(userID)
	if !ok {
		return nil, ErrNotFound
	}
	var roles []Role
	if err := s.inTenantRead(ctx, func(q querier) error {
		var rerr error
		roles, rerr = s.userRolesIn(ctx, q, key)
		return rerr
	}); err != nil {
		return nil, err
	}
	return roles, nil
}

func (s *SQLStore) userRolesIn(ctx context.Context, q querier, key string) ([]Role, error) {
	if !s.HasRoles() {
		return []Role{}, nil
	}
	tenantID, filterTenant, err := s.tenantForGrant(ctx, true)
	if err != nil {
		return nil, err
	}
	t := s.t
	query := "SELECT r." + t.roleKey + ", r." + t.roleName + ", " + s.permissionsRead("r") +
		" FROM " + t.grant + " g JOIN " + t.role + " r ON r." + t.roleKey + " = g." + t.grantRole
	var args []any
	if filterTenant {
		query += " WHERE g." + t.grantTenant + " = ? AND g." + t.grantUser + " = ?"
		args = []any{tenantID, key}
	} else {
		query += " WHERE g." + t.grantUser + " = ?"
		args = []any{key}
	}
	granted, err := s.queryRoles(ctx, q, query, false, args...)
	if err != nil {
		return nil, err
	}
	return rolesOf(granted), nil
}

// ListRoles implements Store.
func (s *SQLStore) ListRoles(ctx context.Context) ([]Role, error) {
	if !s.HasRoles() {
		return nil, ErrNoRoles
	}
	granted, err := s.queryRoles(ctx, s.db, s.roleSelect(), false)
	if err != nil {
		return nil, err
	}
	return rolesOf(granted), nil
}

// GetRole implements Store.
func (s *SQLStore) GetRole(ctx context.Context, id string) (Role, error) {
	if !s.HasRoles() {
		return Role{}, ErrNoRoles
	}
	key, ok := s.roleKey.toDB(id)
	if !ok {
		return Role{}, ErrNotFound
	}
	return s.getRole(ctx, s.db, key)
}

func (s *SQLStore) getRole(ctx context.Context, q querier, key string) (Role, error) {
	granted, err := s.queryRoles(ctx, q, s.roleSelect()+" WHERE r."+s.t.roleKey+" = ?", false, key)
	if err != nil {
		return Role{}, err
	}
	if len(granted) == 0 {
		return Role{}, ErrNotFound
	}
	return granted[0].role, nil
}

// CreateRole implements Store.
func (s *SQLStore) CreateRole(ctx context.Context, name string, permissions []string) (Role, error) {
	if !s.HasRoles() {
		return Role{}, ErrNoRoles
	}
	role, _, err := s.insertRole(ctx, s.db, name, permissions)
	return role, err
}

// insertRole writes a role, and returns it and its database key.
func (s *SQLStore) insertRole(ctx context.Context, q querier, name string, permissions []string) (Role, string, error) {
	t := s.t
	var key string
	err := q.QueryRowContext(ctx, s.bind("INSERT INTO "+t.role+" ("+t.roleName+", "+t.rolePermissions+") VALUES (?, "+s.permissionsWrite()+") ON CONFLICT ("+t.roleName+") DO NOTHING RETURNING "+t.roleKey),
		name, permissionsJSON(permissions)).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return Role{}, "", ErrRoleNameTaken
	}
	if err != nil {
		return Role{}, "", fmt.Errorf("identity: create a role: %w", err)
	}
	return Role{ID: s.roleKey.toWire(key), Name: name, Permissions: slices.Clone(permissions)}, key, nil
}

// UpdateRole implements Store.
func (s *SQLStore) UpdateRole(ctx context.Context, id, name string, permissions []string) (Role, error) {
	if !s.HasRoles() {
		return Role{}, ErrNoRoles
	}
	key, ok := s.roleKey.toDB(id)
	if !ok {
		return Role{}, ErrNotFound
	}
	t := s.t
	var role Role
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		if found, err := s.exists(ctx, tx, t.role, t.roleKey, key); err != nil || !found {
			return orNotFound(err)
		}
		var one int
		err := tx.QueryRowContext(ctx, s.bind("SELECT 1 FROM "+t.role+" WHERE "+t.roleName+" = ? AND "+t.roleKey+" <> ?"), name, key).Scan(&one)
		switch {
		case err == nil:
			return ErrRoleNameTaken
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("identity: look up a role name: %w", err)
		}
		if _, err := tx.ExecContext(ctx, s.bind("UPDATE "+t.role+" SET "+t.roleName+" = ?, "+t.rolePermissions+" = "+s.permissionsWrite()+" WHERE "+t.roleKey+" = ?"),
			name, permissionsJSON(permissions), key); err != nil {
			return fmt.Errorf("identity: update a role: %w", err)
		}
		var err2 error
		role, err2 = s.getRole(ctx, tx, key)
		return err2
	})
	return role, err
}

// DeleteRole implements Store.
func (s *SQLStore) DeleteRole(ctx context.Context, id string) error {
	if !s.HasRoles() {
		return ErrNoRoles
	}
	key, ok := s.roleKey.toDB(id)
	if !ok {
		return ErrNotFound
	}
	t := s.t
	txCtx := ctx
	if s.t.grantTenant != "" {
		txCtx = tenancy.WithSystemBypass(ctx)
	}
	return s.inTx(txCtx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, s.bind("DELETE FROM "+t.grant+" WHERE "+t.grantRole+" = ?"), key); err != nil {
			return fmt.Errorf("identity: delete a role's grants: %w", err)
		}
		res, err := tx.ExecContext(ctx, s.bind("DELETE FROM "+t.role+" WHERE "+t.roleKey+" = ?"), key)
		if err != nil {
			return fmt.Errorf("identity: delete a role: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return fmt.Errorf("identity: delete a role: %w", err)
		} else if n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// GrantRole implements Store.
func (s *SQLStore) GrantRole(ctx context.Context, userID, roleID string, at time.Time) error {
	tenantID, filterTenant, err := s.tenantForGrant(ctx, false)
	if err != nil {
		return err
	}
	return s.changeGrant(ctx, userID, roleID, func(tx *sql.Tx, user, role string) error {
		t := s.t
		if filterTenant {
			if _, err := tx.ExecContext(ctx, s.bind("INSERT INTO "+t.grant+" ("+t.grantTenant+", "+t.grantUser+", "+t.grantRole+", "+t.grantedAt+") VALUES (?, ?, ?, ?) ON CONFLICT ("+t.grantTenant+", "+t.grantUser+", "+t.grantRole+") DO NOTHING"),
				tenantID, user, role, s.timeArg(at)); err != nil {
				return fmt.Errorf("identity: grant a role: %w", err)
			}
			return nil
		}
		if _, err := tx.ExecContext(ctx, s.bind("INSERT INTO "+t.grant+" ("+t.grantUser+", "+t.grantRole+", "+t.grantedAt+") VALUES (?, ?, ?) ON CONFLICT ("+t.grantUser+", "+t.grantRole+") DO NOTHING"),
			user, role, s.timeArg(at)); err != nil {
			return fmt.Errorf("identity: grant a role: %w", err)
		}
		return nil
	})
}

// RevokeRole implements Store.
func (s *SQLStore) RevokeRole(ctx context.Context, userID, roleID string) error {
	tenantID, filterTenant, err := s.tenantForGrant(ctx, true)
	if err != nil {
		return err
	}
	return s.changeGrant(ctx, userID, roleID, func(tx *sql.Tx, user, role string) error {
		t := s.t
		if filterTenant {
			if _, err := tx.ExecContext(ctx, s.bind("DELETE FROM "+t.grant+" WHERE "+t.grantTenant+" = ? AND "+t.grantUser+" = ? AND "+t.grantRole+" = ?"),
				tenantID, user, role); err != nil {
				return fmt.Errorf("identity: revoke a role: %w", err)
			}
			return nil
		}
		if _, err := tx.ExecContext(ctx, s.bind("DELETE FROM "+t.grant+" WHERE "+t.grantUser+" = ? AND "+t.grantRole+" = ?"), user, role); err != nil {
			return fmt.Errorf("identity: revoke a role: %w", err)
		}
		return nil
	})
}

// changeGrant runs change in a transaction once the user and the role are
// found, with their database keys.
func (s *SQLStore) changeGrant(ctx context.Context, userID, roleID string, change func(tx *sql.Tx, user, role string) error) error {
	if !s.HasRoles() {
		return ErrNoRoles
	}
	user, ok := s.userKey.toDB(userID)
	if !ok {
		return ErrNotFound
	}
	role, ok := s.roleKey.toDB(roleID)
	if !ok {
		return ErrNotFound
	}
	t := s.t
	txCtx := ctx
	if s.t.grantTenant != "" {
		txCtx = tenancy.WithSystemBypass(ctx)
	}
	return s.inTx(txCtx, func(tx *sql.Tx) error {
		if found, err := s.exists(ctx, tx, t.user, t.userKey, user); err != nil || !found {
			return orNotFound(err)
		}
		if found, err := s.exists(ctx, tx, t.role, t.roleKey, role); err != nil || !found {
			return orNotFound(err)
		}
		return change(tx, user, role)
	})
}

// Bootstrap implements Store.
func (s *SQLStore) Bootstrap(ctx context.Context, b NewBootstrap) (Role, User, error) {
	if !s.HasRoles() {
		return Role{}, User{}, ErrNoRoles
	}
	tenantID, filterTenant, err := s.tenantForGrant(ctx, false)
	if err != nil {
		return Role{}, User{}, err
	}
	login, name, err := s.userValues(b.User)
	if err != nil {
		return Role{}, User{}, err
	}
	t := s.t
	var role Role
	var user User
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		// Two bootstraps at once create one administrator. On Postgres the
		// lock conflicts with itself and with every write to the grants, so
		// a second bootstrap waits for the first to commit and then finds
		// its grant. SQLite lets one transaction write at a time, and the
		// second's write fails once the first has written.
		if s.dialect == sqldialect.Postgres {
			if _, err := tx.ExecContext(ctx, "LOCK TABLE "+t.grant+" IN SHARE ROW EXCLUSIVE MODE"); err != nil {
				return fmt.Errorf("identity: lock the role grants: %w", err)
			}
		}
		var one int
		checkQuery := "SELECT 1 FROM " + t.grant + " LIMIT 1"
		var checkArgs []any
		if filterTenant {
			checkQuery = s.bind("SELECT 1 FROM " + t.grant + " WHERE " + t.grantTenant + " = ? LIMIT 1")
			checkArgs = append(checkArgs, tenantID)
		}
		switch err := tx.QueryRowContext(ctx, checkQuery, checkArgs...).Scan(&one); {
		case err == nil:
			return ErrGrantExists
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("identity: look up the role grants: %w", err)
		}
		var roleKey, userKey string
		var err error
		if role, roleKey, err = s.insertRole(ctx, tx, b.Role, b.Permissions); err != nil {
			return err
		}
		if user, userKey, err = s.insertUser(ctx, tx, login, name, b.User); err != nil {
			return err
		}
		if filterTenant {
			if _, err := tx.ExecContext(ctx, s.bind("INSERT INTO "+t.grant+" ("+t.grantTenant+", "+t.grantUser+", "+t.grantRole+", "+t.grantedAt+") VALUES (?, ?, ?, ?)"),
				tenantID, userKey, roleKey, s.timeArg(b.User.At)); err != nil {
				return fmt.Errorf("identity: grant a role: %w", err)
			}
		} else {
			if _, err := tx.ExecContext(ctx, s.bind("INSERT INTO "+t.grant+" ("+t.grantUser+", "+t.grantRole+", "+t.grantedAt+") VALUES (?, ?, ?)"),
				userKey, roleKey, s.timeArg(b.User.At)); err != nil {
				return fmt.Errorf("identity: grant a role: %w", err)
			}
		}
		user.Roles = []Role{role}
		return s.joinAsAdministrator(ctx, tx, userKey, b.User.At)
	})
	if err != nil {
		return Role{}, User{}, err
	}
	return role, user, nil
}

// orNotFound is err, or ErrNotFound when err is nil.
func orNotFound(err error) error {
	if err != nil {
		return err
	}
	return ErrNotFound
}

// HasRoleProposals implements Store.
func (s *SQLStore) HasRoleProposals() bool { return s.desc.RoleProposal != nil }

func (s *SQLStore) proposalColumns() string {
	t := s.t
	return "p." + t.proposalID + ", p." + t.proposalKind + ", p." + t.proposalStatus +
		", p." + t.proposalRole + ", p." + t.proposalUser + ", p." + t.proposalRoleName +
		", " + s.listRead("p", t.proposalPermissions) +
		", p." + t.proposalProposedBy + ", p." + t.proposalProposedAt +
		", p." + t.proposalDecidedBy + ", p." + t.proposalDecidedAt
}

type roleProposalScan struct {
	id, kind, status, role, proposedBy string
	user, roleName, permissions        sql.NullString
	decidedBy                          sql.NullString
	proposedAt, decidedAt              timeScan
}

func (p *roleProposalScan) dest() []any {
	return []any{
		&p.id, &p.kind, &p.status, &p.role, &p.user, &p.roleName,
		&p.permissions, &p.proposedBy, &p.proposedAt, &p.decidedBy, &p.decidedAt,
	}
}

func (s *SQLStore) roleProposal(row *roleProposalScan) (RoleProposal, error) {
	out := RoleProposal{
		ID:         s.proposalKey.toWire(row.id),
		Kind:       row.kind,
		Status:     row.status,
		RoleID:     s.roleKey.toWire(row.role),
		ProposedBy: s.userKey.toWire(row.proposedBy),
		ProposedAt: row.proposedAt.t,
		DecidedAt:  row.decidedAt.ptr(),
	}
	if row.user.Valid {
		out.UserID = s.userKey.toWire(row.user.String)
	}
	if row.roleName.Valid {
		out.RoleName = row.roleName.String
	}
	if row.permissions.Valid {
		out.Permissions = []string{}
		if row.permissions.String != "" {
			if err := json.Unmarshal([]byte(row.permissions.String), &out.Permissions); err != nil {
				return RoleProposal{}, fmt.Errorf("identity: read role proposal %s's permissions: %w", out.ID, err)
			}
			if out.Permissions == nil {
				out.Permissions = []string{}
			}
		}
	}
	if row.decidedBy.Valid {
		out.DecidedBy = s.userKey.toWire(row.decidedBy.String)
	}
	return out, nil
}

// CreateRoleProposal implements Store.
func (s *SQLStore) CreateRoleProposal(ctx context.Context, np NewRoleProposal) (RoleProposal, error) {
	if !s.HasRoleProposals() {
		return RoleProposal{}, ErrNoRoleProposals
	}
	tenantID, filterTenant, err := s.tenantForProposal(ctx, false)
	if err != nil {
		return RoleProposal{}, err
	}
	roleDB, ok := s.roleKey.toDB(np.RoleID)
	if !ok {
		return RoleProposal{}, ErrNotFound
	}
	proposerDB, ok := s.userKey.toDB(np.ProposedBy)
	if !ok {
		return RoleProposal{}, ErrNotFound
	}
	var userDB any
	var targetUserDB string
	if np.Kind == RoleProposalKindGrantRole {
		var ok bool
		targetUserDB, ok = s.userKey.toDB(np.UserID)
		if !ok {
			return RoleProposal{}, ErrNotFound
		}
		userDB = targetUserDB
	}
	var roleNameArg any
	if np.Kind == RoleProposalKindUpdateRole {
		roleNameArg = np.RoleName
	}
	t := s.t
	at := np.ProposedAt.UTC()
	var proposalID string
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		if found, err := s.exists(ctx, tx, t.role, t.roleKey, roleDB); err != nil || !found {
			return orNotFound(err)
		}
		if found, err := s.exists(ctx, tx, t.user, t.userKey, proposerDB); err != nil || !found {
			return orNotFound(err)
		}
		if np.Kind == RoleProposalKindGrantRole {
			if found, err := s.exists(ctx, tx, t.user, t.userKey, targetUserDB); err != nil || !found {
				return orNotFound(err)
			}
		}
		if np.Kind == RoleProposalKindUpdateRole {
			var one int
			err := tx.QueryRowContext(ctx, s.bind("SELECT 1 FROM "+t.role+" WHERE "+t.roleName+" = ? AND "+t.roleKey+" <> ?"), np.RoleName, roleDB).Scan(&one)
			switch {
			case err == nil:
				return ErrRoleNameTaken
			case !errors.Is(err, sql.ErrNoRows):
				return fmt.Errorf("identity: look up a role name: %w", err)
			}
		}
		permsExpr, args := "NULL", []any{np.Kind, RoleProposalStatusPending, roleDB, userDB, roleNameArg}
		if np.Kind == RoleProposalKindUpdateRole {
			permsExpr = s.permissionsWrite()
			args = append(args, permissionsJSON(np.Permissions))
		}
		args = append(args, proposerDB, s.timeArg(at))
		cols := t.proposalKind + ", " + t.proposalStatus + ", " + t.proposalRole + ", " + t.proposalUser + ", " +
			t.proposalRoleName + ", " + t.proposalPermissions + ", " + t.proposalProposedBy + ", " + t.proposalProposedAt
		vals := "?, ?, ?, ?, ?, " + permsExpr + ", ?, ?"
		if filterTenant {
			cols += ", " + t.proposalTenant
			vals += ", ?"
			args = append(args, tenantID)
		}
		query := "INSERT INTO " + t.proposal + " (" + cols + ") VALUES (" + vals + ") RETURNING " + t.proposalID
		if err := tx.QueryRowContext(ctx, s.bind(query), args...).Scan(&proposalID); err != nil {
			return fmt.Errorf("identity: create a role proposal: %w", err)
		}
		return nil
	})
	if err != nil {
		return RoleProposal{}, err
	}
	out := RoleProposal{
		ID:         s.proposalKey.toWire(proposalID),
		Kind:       np.Kind,
		Status:     RoleProposalStatusPending,
		RoleID:     s.roleKey.toWire(roleDB),
		ProposedBy: s.userKey.toWire(proposerDB),
		ProposedAt: at,
	}
	if np.Kind == RoleProposalKindGrantRole {
		out.UserID = s.userKey.toWire(targetUserDB)
	}
	if np.Kind == RoleProposalKindUpdateRole {
		out.RoleName = np.RoleName
		out.Permissions = slices.Clone(np.Permissions)
		if out.Permissions == nil {
			out.Permissions = []string{}
		}
	}
	return out, nil
}

// ListRoleProposals implements Store.
func (s *SQLStore) ListRoleProposals(ctx context.Context, status string) ([]RoleProposal, error) {
	if !s.HasRoleProposals() {
		return nil, ErrNoRoleProposals
	}
	tenantID, filterTenant, err := s.tenantForProposal(ctx, true)
	if err != nil {
		return nil, err
	}
	t := s.t
	query := "SELECT " + s.proposalColumns() + " FROM " + t.proposal + " p"
	var clauses []string
	var args []any
	if filterTenant {
		clauses = append(clauses, "p."+t.proposalTenant+" = ?")
		args = append(args, tenantID)
	}
	if status != "" {
		clauses = append(clauses, "p."+t.proposalStatus+" = ?")
		args = append(args, status)
	}
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY p." + t.proposalProposedAt + " DESC, p." + t.proposalID + " DESC"
	out := []RoleProposal{}
	if err := s.inTenantRead(ctx, func(q querier) error {
		rows, err := q.QueryContext(ctx, s.bind(query), args...)
		if err != nil {
			return fmt.Errorf("identity: list role proposals: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var row roleProposalScan
			if err := rows.Scan(row.dest()...); err != nil {
				return fmt.Errorf("identity: list role proposals: %w", err)
			}
			proposal, err := s.roleProposal(&row)
			if err != nil {
				return err
			}
			out = append(out, proposal)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("identity: list role proposals: %w", err)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return out, nil
}

// ApproveRoleProposal implements Store.
func (s *SQLStore) ApproveRoleProposal(ctx context.Context, id, reviewerID string, at time.Time) (RoleProposal, error) {
	if !s.HasRoleProposals() {
		return RoleProposal{}, ErrNoRoleProposals
	}
	tenantID, filterTenant, err := s.tenantForProposal(ctx, true)
	if err != nil {
		return RoleProposal{}, err
	}
	proposalDB, ok := s.proposalKey.toDB(id)
	if !ok {
		return RoleProposal{}, ErrNotFound
	}
	reviewerDB, ok := s.userKey.toDB(reviewerID)
	if !ok {
		return RoleProposal{}, ErrNotFound
	}
	t := s.t
	at = at.UTC()
	var approved RoleProposal
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		cols := s.proposalColumns()
		if t.proposalTenant != "" {
			cols += ", CAST(p." + t.proposalTenant + " AS TEXT)"
		}
		query := "SELECT " + cols + " FROM " + t.proposal + " p WHERE p." + t.proposalID + " = ?"
		selectArgs := []any{proposalDB}
		if filterTenant {
			query += " AND p." + t.proposalTenant + " = ?"
			selectArgs = append(selectArgs, tenantID)
		}
		if s.dialect == sqldialect.Postgres {
			query += " FOR UPDATE"
		}
		var row roleProposalScan
		dest := row.dest()
		var rowTenant sql.NullString
		if t.proposalTenant != "" {
			dest = append(dest, &rowTenant)
		}
		err := tx.QueryRowContext(ctx, s.bind(query), selectArgs...).Scan(dest...)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("identity: read role proposal: %w", err)
		}
		if row.status != RoleProposalStatusPending {
			return ErrNotPending
		}
		if row.proposedBy == reviewerDB {
			return ErrSelfApproval
		}
		proposal, err := s.roleProposal(&row)
		if err != nil {
			return err
		}
		switch row.kind {
		case RoleProposalKindUpdateRole:
			if !row.roleName.Valid {
				return ErrNotFound
			}
			if found, err := s.exists(ctx, tx, t.role, t.roleKey, row.role); err != nil || !found {
				return orNotFound(err)
			}
			var one int
			err := tx.QueryRowContext(ctx, s.bind("SELECT 1 FROM "+t.role+" WHERE "+t.roleName+" = ? AND "+t.roleKey+" <> ?"), row.roleName.String, row.role).Scan(&one)
			switch {
			case err == nil:
				return ErrRoleNameTaken
			case !errors.Is(err, sql.ErrNoRows):
				return fmt.Errorf("identity: look up a role name: %w", err)
			}
			if _, err := tx.ExecContext(ctx, s.bind("UPDATE "+t.role+" SET "+t.roleName+" = ?, "+t.rolePermissions+" = "+s.permissionsWrite()+" WHERE "+t.roleKey+" = ?"),
				row.roleName.String, permissionsJSON(proposal.Permissions), row.role); err != nil {
				return fmt.Errorf("identity: apply role update proposal: %w", err)
			}
		case RoleProposalKindGrantRole:
			if !row.user.Valid {
				return ErrNotFound
			}
			if found, err := s.exists(ctx, tx, t.user, t.userKey, row.user.String); err != nil || !found {
				return orNotFound(err)
			}
			if found, err := s.exists(ctx, tx, t.role, t.roleKey, row.role); err != nil || !found {
				return orNotFound(err)
			}
			if t.grantTenant != "" {
				grantTenantID := tenantID
				if grantTenantID == "" {
					grantTenantID = rowTenant.String
				}
				if grantTenantID == "" {
					return ErrMissingTenant
				}
				if _, err := tx.ExecContext(ctx, s.bind("INSERT INTO "+t.grant+" ("+t.grantTenant+", "+t.grantUser+", "+t.grantRole+", "+t.grantedAt+") VALUES (?, ?, ?, ?) ON CONFLICT ("+t.grantTenant+", "+t.grantUser+", "+t.grantRole+") DO NOTHING"),
					grantTenantID, row.user.String, row.role, s.timeArg(at)); err != nil {
					return fmt.Errorf("identity: apply role grant proposal: %w", err)
				}
			} else {
				if _, err := tx.ExecContext(ctx, s.bind("INSERT INTO "+t.grant+" ("+t.grantUser+", "+t.grantRole+", "+t.grantedAt+") VALUES (?, ?, ?) ON CONFLICT ("+t.grantUser+", "+t.grantRole+") DO NOTHING"),
					row.user.String, row.role, s.timeArg(at)); err != nil {
					return fmt.Errorf("identity: apply role grant proposal: %w", err)
				}
			}
		default:
			return fmt.Errorf("identity: unknown role proposal kind %q", row.kind)
		}
		updateQuery := "UPDATE " + t.proposal + " SET " + t.proposalStatus + " = ?, " + t.proposalDecidedBy + " = ?, " + t.proposalDecidedAt + " = ? WHERE " + t.proposalID + " = ? AND " + t.proposalStatus + " = ?"
		updateArgs := []any{RoleProposalStatusApproved, reviewerDB, s.timeArg(at), proposalDB, RoleProposalStatusPending}
		if filterTenant {
			updateQuery += " AND " + t.proposalTenant + " = ?"
			updateArgs = append(updateArgs, tenantID)
		}
		res, err := tx.ExecContext(ctx, s.bind(updateQuery), updateArgs...)
		if err != nil {
			return fmt.Errorf("identity: mark role proposal approved: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return fmt.Errorf("identity: mark role proposal approved: %w", err)
		} else if n == 0 {
			return ErrNotPending
		}
		proposal.Status = RoleProposalStatusApproved
		proposal.DecidedBy = s.userKey.toWire(reviewerDB)
		proposal.DecidedAt = &at
		approved = proposal
		return nil
	})
	return approved, err
}

// DenyRoleProposal implements Store.
func (s *SQLStore) DenyRoleProposal(ctx context.Context, id, reviewerID string, at time.Time) (RoleProposal, error) {
	if !s.HasRoleProposals() {
		return RoleProposal{}, ErrNoRoleProposals
	}
	tenantID, filterTenant, err := s.tenantForProposal(ctx, true)
	if err != nil {
		return RoleProposal{}, err
	}
	proposalDB, ok := s.proposalKey.toDB(id)
	if !ok {
		return RoleProposal{}, ErrNotFound
	}
	reviewerDB, ok := s.userKey.toDB(reviewerID)
	if !ok {
		return RoleProposal{}, ErrNotFound
	}
	t := s.t
	at = at.UTC()
	var denied RoleProposal
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		query := "SELECT " + s.proposalColumns() + " FROM " + t.proposal + " p WHERE p." + t.proposalID + " = ?"
		selectArgs := []any{proposalDB}
		if filterTenant {
			query += " AND p." + t.proposalTenant + " = ?"
			selectArgs = append(selectArgs, tenantID)
		}
		if s.dialect == sqldialect.Postgres {
			query += " FOR UPDATE"
		}
		var row roleProposalScan
		err := tx.QueryRowContext(ctx, s.bind(query), selectArgs...).Scan(row.dest()...)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("identity: read role proposal: %w", err)
		}
		if row.status != RoleProposalStatusPending {
			return ErrNotPending
		}
		proposal, err := s.roleProposal(&row)
		if err != nil {
			return err
		}
		updateQuery := "UPDATE " + t.proposal + " SET " + t.proposalStatus + " = ?, " + t.proposalDecidedBy + " = ?, " + t.proposalDecidedAt + " = ? WHERE " + t.proposalID + " = ? AND " + t.proposalStatus + " = ?"
		updateArgs := []any{RoleProposalStatusDenied, reviewerDB, s.timeArg(at), proposalDB, RoleProposalStatusPending}
		if filterTenant {
			updateQuery += " AND " + t.proposalTenant + " = ?"
			updateArgs = append(updateArgs, tenantID)
		}
		res, err := tx.ExecContext(ctx, s.bind(updateQuery), updateArgs...)
		if err != nil {
			return fmt.Errorf("identity: mark role proposal denied: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return fmt.Errorf("identity: mark role proposal denied: %w", err)
		} else if n == 0 {
			return ErrNotPending
		}
		proposal.Status = RoleProposalStatusDenied
		proposal.DecidedBy = s.userKey.toWire(reviewerDB)
		proposal.DecidedAt = &at
		denied = proposal
		return nil
	})
	return denied, err
}

// HasTenancy implements TenantStore (#923).
func (s *SQLStore) HasTenancy() bool { return s.desc.Tenancy != nil }

// HasTenantMembers implements TenantStore (#923).
func (s *SQLStore) HasTenantMembers() bool {
	return s.desc.Tenancy != nil && s.desc.Tenancy.Members != nil
}

func (s *SQLStore) tenantForGrant(ctx context.Context, allowBypass bool) (string, bool, error) {
	if s.t.grantTenant == "" {
		return "", false, nil
	}
	if tc, ok := tenancy.FromContext(ctx); ok {
		return tc.TenantID(), true, nil
	}
	if allowBypass && tenancy.IsSystemBypass(ctx) {
		return "", false, nil
	}
	return "", false, ErrMissingTenant
}

func (s *SQLStore) tenantForProposal(ctx context.Context, allowBypass bool) (string, bool, error) {
	if s.t.proposalTenant == "" {
		return "", false, nil
	}
	if tc, ok := tenancy.FromContext(ctx); ok {
		return tc.TenantID(), true, nil
	}
	if allowBypass && tenancy.IsSystemBypass(ctx) {
		return "", false, nil
	}
	return "", false, ErrMissingTenant
}

// IsTenantMember implements TenantStore (#923): reports whether userID holds an
// active (non-revoked) membership in tenantID.
func (s *SQLStore) IsTenantMember(ctx context.Context, tenantID, userID string) (bool, error) {
	if !s.HasTenantMembers() {
		return false, errors.New("identity: descriptor has no tenant members table")
	}
	if tenantID == "" {
		return false, nil
	}
	userKey, ok := s.userKey.toDB(userID)
	if !ok {
		return false, nil
	}
	t := s.t
	var one int
	err := s.db.QueryRowContext(ctx, s.bind("SELECT 1 FROM "+t.memberTable+" WHERE "+t.memberTenant+" = ? AND "+t.memberUser+" = ? AND "+t.memberRevokedAt+" IS NULL LIMIT 1"),
		tenantID, userKey).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("identity: check tenant membership: %w", err)
	}
	return true, nil
}

// ResolveTenantByHost implements TenantStore (#923): looks up a tenant ID by
// its normalized host column.
func (s *SQLStore) ResolveTenantByHost(ctx context.Context, host string) (string, bool, error) {
	if !s.HasTenancy() || s.t.tenantHost == "" {
		return "", false, errors.New("identity: descriptor has no tenancy hostColumn")
	}
	if host == "" {
		return "", false, nil
	}
	t := s.t
	var tenantID string
	err := s.db.QueryRowContext(ctx, s.bind("SELECT CAST("+t.tenantKey+" AS TEXT) FROM "+t.tenantTable+" WHERE LOWER("+t.tenantHost+") = LOWER(?) LIMIT 1"),
		host).Scan(&tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("identity: resolve tenant by host: %w", err)
	}
	return tenantID, true, nil
}

// ResolveTenantByKey implements TenantStore (#923): looks up a tenant ID by its
// key column.
func (s *SQLStore) ResolveTenantByKey(ctx context.Context, key string) (string, bool, error) {
	if !s.HasTenancy() {
		return "", false, errors.New("identity: descriptor has no tenancy configuration")
	}
	if key == "" {
		return "", false, nil
	}
	t := s.t
	var tenantID string
	err := s.db.QueryRowContext(ctx, s.bind("SELECT CAST("+t.tenantKey+" AS TEXT) FROM "+t.tenantTable+" WHERE "+t.tenantKey+" = ? LIMIT 1"),
		key).Scan(&tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		var sqlState interface{ SQLState() string }
		if errors.As(err, &sqlState) && sqlState.SQLState() == "22P02" {
			return "", false, nil
		}
		return "", false, fmt.Errorf("identity: resolve tenant by key: %w", err)
	}
	return tenantID, true, nil
}

var _ Store = (*SQLStore)(nil)
var _ LoginIdentityStore = (*SQLStore)(nil)
var _ TenantStore = (*SQLStore)(nil)
