package identity

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/parable-work/superschematic/runtime/http/go/internal/sqldialect"
	"github.com/parable-work/superschematic/runtime/http/go/requestctx"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"github.com/parable-work/superschematic/runtime/schema/go/share"
	"go.uber.org/zap"
)

// maxClaims bounds the invitations one sign-in claims, the oldest first. The
// next sign-in claims the next.
const maxClaims = 200

// GuestStore is a TenantStore that says whether a membership is a guest's
// (#1360). SQLStore is one.
type GuestStore interface {
	// HasGuestMembers reports whether a membership can be a guest's here.
	HasGuestMembers() bool
	// TenantMembership reports whether userID holds a live membership in
	// tenantID, and whether as a guest.
	TenantMembership(ctx context.Context, tenantID, userID string) (member, guest bool, err error)
}

// InvitationStore is a Store that claims the invitations of an address
// (#1360). SQLStore is one, for a descriptor that names the @invitations
// table.
type InvitationStore interface {
	// HasInvitations reports whether the descriptor names such a table.
	HasInvitations() bool
	// VerifiedLogin is the address of the user's login when the login's email
	// identity is verified, and "" when it is not. It writes none.
	VerifiedLogin(ctx context.Context, userID string) (string, error)
	// OpenInvitations are the open invitations of address, the oldest first
	// and at most 200: of tenant alone unless it is "", and of every tenant
	// then.
	OpenInvitations(ctx context.Context, address, tenant string) ([]OpenInvitation, error)
	// ClaimInvitation gives userID what the invitation gives, in one
	// transaction of the invitation's own tenant. It reports false for one
	// that gives nothing now.
	ClaimInvitation(ctx context.Context, invitation OpenInvitation, userID, address string) (bool, error)
}

// OpenInvitation is all that is read of an invitation outside its tenant.
type OpenInvitation struct {
	ID, TargetType, TargetID string
	// Tenant is "" for a table of no tenant.
	Tenant string
}

// ClaimInvitations gives the user what the open invitations of address give
// them: the level each names on its row, and with tenants a membership as a
// guest where they have none (#1360). A sign-in of a user whose login's
// address is confirmed claims by itself, and so does ConfirmEmail.
//
// It is for server code that has verified itself who the person is, at an
// identity provider for one. The caller vouches that the address is the
// user's: whoever is given here gets what was shared with it. Of an OIDC
// token that is the address of a claim whose email_verified is the boolean
// true, and only when it is the user's login too.
//
// A user who is disabled or waits for approval claims nothing. An invitation
// that fails is logged and left for the next sign-in, and is no error here.
func (s *Service) ClaimInvitations(ctx context.Context, userID, address string) error {
	rec, err := s.store.FindCredential(ctx, userID)
	if err != nil {
		return storeError(err, "User")
	}
	return s.claimInvitations(ctx, rec.User, address, "")
}

func (s *Service) claimInvitations(ctx context.Context, user User, address, tenant string) error {
	store, ok := s.store.(InvitationStore)
	if !ok || !store.HasInvitations() || user.Disabled || user.Pending {
		return nil
	}
	address, ok = LoginAddress(address)
	if !ok {
		return nil
	}
	open, err := store.OpenInvitations(ctx, address, tenant)
	if err != nil {
		return err
	}
	for _, invitation := range open {
		if _, err := store.ClaimInvitation(ctx, invitation, user.ID, address); err != nil {
			requestctx.LoggerFromContext(ctx).Warn("identity: an invitation was not claimed",
				zap.String("invitation", invitation.ID), zap.Error(err))
		}
	}
	return nil
}

// claimAtSignIn claims for a user who signs in by the login identity, when it
// is verified. What fails is logged: it stops no sign-in.
func (s *Service) claimAtSignIn(ctx context.Context, user User, login *LoginIdentity) {
	if login == nil || login.Trust != TrustVerified {
		return
	}
	if err := s.claimInvitations(ctx, user, login.Address, ""); err != nil {
		requestctx.LoggerFromContext(ctx).Warn("identity: no invitation was claimed", zap.Error(err))
	}
}

// claimInTenant claims, for a user who is no member of tenant, the
// invitations to it.
func (s *Service) claimInTenant(ctx context.Context, user User, tenant string) {
	store, ok := s.store.(InvitationStore)
	if !ok || !store.HasInvitations() {
		return
	}
	address, err := store.VerifiedLogin(ctx, user.ID)
	if err == nil && address != "" {
		err = s.claimInvitations(ctx, user, address, tenant)
	}
	if err != nil {
		requestctx.LoggerFromContext(ctx).Warn("identity: no invitation was claimed", zap.Error(err))
	}
}

// guestColumn reads a column that marks a guest; one the schema has not is
// false.
func guestColumn(alias, column string) string {
	if column == "" {
		return "FALSE"
	}
	return "COALESCE(" + alias + "." + column + ", FALSE)"
}

// HasGuestMembers implements GuestStore (#1360).
func (s *SQLStore) HasGuestMembers() bool { return s.t.memberGuest != "" }

// TenantMembership implements GuestStore (#1360).
func (s *SQLStore) TenantMembership(ctx context.Context, tenantID, userID string) (member, guest bool, err error) {
	if !s.HasTenantMembers() {
		return false, false, errors.New("identity: descriptor has no tenant members table")
	}
	userKey, ok := s.userKey.toDB(userID)
	if tenantID == "" || !ok {
		return false, false, nil
	}
	member, guest, _, err = s.memberships(ctx, s.db, tenantID, userKey)
	return member, guest, err
}

// memberships reads what userKey is in the tenant: a live member, a guest by
// any live membership, and whether one of theirs ended.
func (s *SQLStore) memberships(ctx context.Context, q querier, tenantID, userKey string) (member, guest, ended bool, err error) {
	t := s.t
	rows, err := q.QueryContext(ctx, s.bind("SELECT m."+t.memberRevokedAt+" IS NULL, "+guestColumn("m", t.memberGuest)+
		" FROM "+t.memberTable+" m WHERE m."+t.memberTenant+" = ? AND m."+t.memberUser+" = ?"), tenantID, userKey)
	if err != nil {
		return false, false, false, fmt.Errorf("identity: check tenant membership: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var live, asGuest bool
		if err := rows.Scan(&live, &asGuest); err != nil {
			return false, false, false, fmt.Errorf("identity: check tenant membership: %w", err)
		}
		member, guest, ended = member || live, guest || live && asGuest, ended || !live
	}
	if err := rows.Err(); err != nil {
		return false, false, false, fmt.Errorf("identity: check tenant membership: %w", err)
	}
	return member, guest, ended, nil
}

// HasInvitations implements InvitationStore (#1360).
func (s *SQLStore) HasInvitations() bool { return s.desc.Invitation != nil }

// inTenant runs fn in a transaction of tenant, or of the system with "": on
// Postgres the row policies hold it to the one and let the other read all.
func (s *SQLStore) inTenant(ctx context.Context, tenant string, fn func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("identity: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if s.dialect == Postgres {
		bypass := "off"
		if tenant == "" {
			bypass = "on"
		}
		if _, err := tx.ExecContext(ctx, "SELECT set_config('app.tenant_bypass', $1, true), set_config('app.tenant_id', $2, true)", bypass, tenant); err != nil {
			return fmt.Errorf("identity: set tenant context: %w", err)
		}
	}
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("identity: commit: %w", err)
	}
	return nil
}

// VerifiedLogin implements InvitationStore (#1360). With a channel identity
// table of each tenant's own it reads that of ctx's tenant.
func (s *SQLStore) VerifiedLogin(ctx context.Context, userID string) (string, error) {
	key, ok := s.userKey.toDB(userID)
	if !ok || !s.HasLoginIdentities() {
		return "", nil
	}
	tenant := ""
	if s.t.identityTenant != "" {
		tc, ok := tenancy.FromContext(ctx)
		if !ok || tc.IsZero() {
			return "", nil
		}
		tenant = tc.TenantID()
	}
	verified := ""
	err := s.inTenant(ctx, tenant, func(tx *sql.Tx) error {
		rec, err := s.findUser(ctx, tx, s.t.userKey, key)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		address, ok := LoginAddress(rec.User.Login)
		if !ok {
			return nil
		}
		t := s.t
		inTenant, args := s.inIdentityTenant(tenant, "email", address, key, TrustVerified)
		var one int
		err = tx.QueryRowContext(ctx, s.bind("SELECT 1 FROM "+t.identity+" WHERE "+t.identityKind+" = ? AND "+t.identityAddress+" = ? AND "+
			t.identityPrincipal+" = ? AND "+t.identityTrust+" = ? AND "+t.identityRevokedAt+" IS NULL"+inTenant+" LIMIT 1"), args...).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("identity: find the login's email identity: %w", err)
		}
		verified = address
		return nil
	})
	return verified, err
}

// databaseNow is the database's clock, which the times of invitations are by.
func (s *SQLStore) databaseNow() string {
	if s.dialect == SQLite {
		return "strftime('%Y-%m-%dT%H:%M:%fZ', 'now')"
	}
	return "now()"
}

// openInvitation is the condition of an open invitation, over c's quoted
// columns.
func (s *SQLStore) openInvitation(c share.InvitationColumns) string {
	return c.AcceptedAt + " IS NULL AND " + c.RevokedAt + " IS NULL AND (" + c.EndsAt + " IS NULL OR " + c.EndsAt + " > " + s.databaseNow() + ")"
}

// invitationTable is the @invitations table with every name quoted.
func (s *SQLStore) invitationTable() (string, share.InvitationColumns) {
	i := *s.desc.Invitation
	c := i.Columns
	quote := sqldialect.QuoteIdent
	tenant := ""
	if c.Tenant != "" {
		tenant = quote(c.Tenant)
	}
	return quote(i.Table), share.InvitationColumns{
		ID: quote(c.ID), Email: quote(c.Email), TargetType: quote(c.TargetType), TargetID: quote(c.TargetID), Level: quote(c.Level),
		InvitedBy: quote(c.InvitedBy), CreatedAt: quote(c.CreatedAt), EndsAt: quote(c.EndsAt),
		AcceptedAt: quote(c.AcceptedAt), AcceptedBy: quote(c.AcceptedBy), RevokedAt: quote(c.RevokedAt), Tenant: tenant,
	}
}

// OpenInvitations implements InvitationStore (#1360). It reads across tenants
// as the system, and no more than whose each is.
func (s *SQLStore) OpenInvitations(ctx context.Context, address, tenant string) ([]OpenInvitation, error) {
	if !s.HasInvitations() {
		return nil, nil
	}
	table, c := s.invitationTable()
	of, where, args := "''", "", []any{address}
	if c.Tenant != "" {
		of = "CAST(" + c.Tenant + " AS TEXT)"
		if tenant != "" {
			where, args = " AND "+c.Tenant+" = ?", append(args, tenant)
		}
	}
	var out []OpenInvitation
	err := s.inTenant(ctx, tenant, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, s.bind("SELECT CAST("+c.ID+" AS TEXT), "+c.TargetType+", CAST("+c.TargetID+" AS TEXT), "+of+
			" FROM "+table+" WHERE "+c.Email+" = ? AND "+s.openInvitation(c)+where+" ORDER BY "+c.CreatedAt+", "+c.ID+fmt.Sprintf(" LIMIT %d", maxClaims)), args...)
		if err != nil {
			return fmt.Errorf("identity: find the invitations of an address: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var i OpenInvitation
			if err := rows.Scan(&i.ID, &i.TargetType, &i.TargetID, &i.Tenant); err != nil {
				return fmt.Errorf("identity: find the invitations of an address: %w", err)
			}
			out = append(out, i)
		}
		return rows.Err()
	})
	return out, err
}

// ClaimInvitation implements InvitationStore (#1360).
func (s *SQLStore) ClaimInvitation(ctx context.Context, invitation OpenInvitation, userID, address string) (bool, error) {
	user, ok := s.userKey.toDB(userID)
	if !ok || !s.HasInvitations() {
		return false, nil
	}
	table, c := s.invitationTable()
	if c.Tenant != "" && invitation.Tenant == "" {
		return false, nil
	}
	claimed := false
	err := s.inTenant(ctx, invitation.Tenant, func(tx *sql.Tx) error {
		forUpdate, asUUID := " FOR UPDATE", "::uuid"
		if s.dialect == SQLite {
			// The first statement is a write, so that the transaction holds the
			// database before it reads what it decides by.
			forUpdate, asUUID = "", ""
			if _, err := tx.ExecContext(ctx, "UPDATE "+table+" SET "+c.Level+" = "+c.Level+" WHERE "+c.ID+" = ?", invitation.ID); err != nil {
				return fmt.Errorf("identity: hold an invitation: %w", err)
			}
		} else if target, ok := s.desc.Invitation.Targets[invitation.TargetType]; ok {
			// The row before its invitation, as whoever opens a private row
			// takes them: that revokes the row's invitations while it holds
			// the row (sharing.Store).
			where, args := targetRow(target, invitation.TargetID, invitation.Tenant)
			if _, err := tx.ExecContext(ctx, s.bind("SELECT 1 FROM "+sqldialect.QuoteIdent(target.Table)+" WHERE "+where+forUpdate), args...); err != nil {
				return fmt.Errorf("identity: hold an invitation's row: %w", err)
			}
		}
		ofTenant, args := "", []any{invitation.ID, address}
		if c.Tenant != "" {
			ofTenant, args = " AND "+c.Tenant+" = ?", append(args, invitation.Tenant)
		}
		var targetType, targetID, level string
		err := tx.QueryRowContext(ctx, s.bind("SELECT "+c.TargetType+", CAST("+c.TargetID+" AS TEXT), "+c.Level+" FROM "+table+
			" WHERE "+c.ID+" = ? AND "+c.Email+" = ? AND "+s.openInvitation(c)+ofTenant+forUpdate), args...).Scan(&targetType, &targetID, &level)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("identity: read an invitation: %w", err)
		}
		target, ok := s.desc.Invitation.Targets[targetType]
		if !ok {
			return nil
		}
		at := slices.IndexFunc(target.Levels, func(l share.Level) bool { return l.Level == level })
		if at < 0 {
			return nil
		}
		given, err := s.giveTarget(ctx, tx, target, sqldialect.QuoteIdent(target.Levels[at].Column), targetID, invitation.Tenant, user, forUpdate, asUUID)
		if err != nil || !given {
			return err
		}
		if s.HasTenantMembers() && c.Tenant != "" {
			joined, err := s.joinAsGuest(ctx, tx, invitation.Tenant, user)
			if err != nil {
				return err
			}
			if !joined {
				return errNotClaimed
			}
		}
		if _, err := tx.ExecContext(ctx, s.bind("UPDATE "+table+" SET "+c.AcceptedAt+" = "+s.databaseNow()+", "+c.AcceptedBy+" = ? WHERE "+c.ID+" = ?"), user, invitation.ID); err != nil {
			return fmt.Errorf("identity: accept an invitation: %w", err)
		}
		claimed = true
		return nil
	})
	if errors.Is(err, errNotClaimed) {
		return false, nil
	}
	return claimed && err == nil, err
}

// errNotClaimed rolls a claim back that gives nothing.
var errNotClaimed = errors.New("identity: the invitation gives nothing")

// targetRow is the condition of target's live row id, in tenant where the
// table has one.
func targetRow(target share.Target, id, tenant string) (string, []any) {
	where, args := sqldialect.QuoteIdent(target.Key)+" = ?", []any{id}
	if target.Tenant != "" {
		where, args = where+" AND "+sqldialect.QuoteIdent(target.Tenant)+" = ?", append(args, tenant)
	}
	if target.DeletedAt != "" {
		where += " AND " + sqldialect.QuoteIdent(target.DeletedAt) + " IS NULL"
	}
	return where, args
}

// giveTarget puts user in the list of the invitation's level on its row, once,
// and reports false for a row that is gone, in the trash or private: whoever
// may share a private row opens it, and no claim does. The row's triggers
// resolve who reads it.
func (s *SQLStore) giveTarget(ctx context.Context, tx *sql.Tx, target share.Target, list, id, tenant, user, forUpdate, asUUID string) (bool, error) {
	quote := sqldialect.QuoteIdent
	table, audience := quote(target.Table), quote(target.Audience)
	where, whereArgs := targetRow(target, id, tenant)
	holds, added := "?"+asUUID+" = ANY("+list+")", "array_append("+list+", ?"+asUUID+")"
	if s.dialect == SQLite {
		holds, added = "EXISTS (SELECT 1 FROM json_each("+list+") WHERE json_each.value = ?)", "json_insert(COALESCE("+list+", '[]'), '$[#]', ?)"
	}
	var now string
	var owns, listed bool
	err := tx.QueryRowContext(ctx, s.bind("SELECT "+audience+", COALESCE("+quote(target.Owner)+" = ?"+asUUID+", FALSE), COALESCE("+holds+", FALSE) FROM "+table+" WHERE "+where+forUpdate),
		append([]any{user, user}, whereArgs...)...).Scan(&now, &owns, &listed)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("identity: read an invitation's row: %w", err)
	}
	if now == "private" {
		return false, nil
	}
	if owns || listed {
		return true, nil
	}
	set, args := list+" = "+added, []any{user}
	if target.UpdatedAt != "" {
		set += ", " + quote(target.UpdatedAt) + " = " + s.databaseNow()
	}
	if target.Version != "" {
		set += ", " + quote(target.Version) + " = " + quote(target.Version) + " + 1"
	}
	if _, err := tx.ExecContext(ctx, s.bind("UPDATE "+table+" SET "+set+" WHERE "+where), append(args, whereArgs...)...); err != nil {
		return false, fmt.Errorf("identity: share an invitation's row: %w", err)
	}
	return true, nil
}

// joinAsGuest makes user a guest of the tenant unless they are of it already.
// It reports false for one whose membership ended, which no invitation brings
// back, and where the table cannot say that a member is a guest: a full member
// is more than anybody invited.
func (s *SQLStore) joinAsGuest(ctx context.Context, tx *sql.Tx, tenant, user string) (bool, error) {
	member, _, ended, err := s.memberships(ctx, tx, tenant, user)
	if err != nil || member {
		return member, err
	}
	t := s.t
	if ended || t.memberGuest == "" {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, s.bind("INSERT INTO "+t.memberTable+" ("+t.memberID+", "+t.memberTenant+", "+t.memberUser+", "+t.memberCreatedAt+", "+t.memberGuest+
		") VALUES (?, ?, ?, "+s.databaseNow()+", "+s.boolTrue()+")"), uuid.NewString(), tenant, user); err != nil {
		return false, fmt.Errorf("identity: make a guest of the tenant: %w", err)
	}
	return true, nil
}
