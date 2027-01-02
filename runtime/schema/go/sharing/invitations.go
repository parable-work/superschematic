package sharing

import (
	"context"
	"strings"
	"time"

	"github.com/parable-work/superschematic/runtime/schema/go/access"
)

// Invitation is an address a row is shared with before anybody signs in by
// it, or after: whoever does claims it (the identity runtime's
// ClaimInvitations).
type Invitation struct {
	ID, Email, TargetType, TargetID, Level string
	InvitedBy                              string
	CreatedAt                              time.Time
	EndsAt, AcceptedAt                     *time.Time
	AcceptedBy                             string
	RevokedAt                              *time.Time
}

func (s *Store) invitationColumns(w sqlWords) string {
	c := s.def.Invitations.Columns
	return strings.Join([]string{
		w.AsText(quoted(c.ID)) + " AS id", w.AsText(quoted(c.Email)) + " AS email", quoted(c.TargetType) + " AS target_type",
		w.AsText(quoted(c.TargetID)) + " AS target_id", quoted(c.Level) + " AS level", w.AsText(quoted(c.InvitedBy)) + " AS invited_by",
		quoted(c.CreatedAt) + " AS created_at", quoted(c.EndsAt) + " AS ends_at", quoted(c.AcceptedAt) + " AS accepted_at",
		w.AsText(quoted(c.AcceptedBy)) + " AS accepted_by", quoted(c.RevokedAt) + " AS revoked_at",
	}, ", ")
}

func invitationOf(row Row) Invitation {
	out := Invitation{
		ID: text(row, "id"), Email: text(row, "email"), TargetType: text(row, "target_type"), TargetID: text(row, "target_id"),
		Level: text(row, "level"), InvitedBy: text(row, "invited_by"), EndsAt: timeOf(row, "ends_at"),
		AcceptedAt: timeOf(row, "accepted_at"), AcceptedBy: text(row, "accepted_by"), RevokedAt: timeOf(row, "revoked_at"),
	}
	if at := timeOf(row, "created_at"); at != nil {
		out.CreatedAt = *at
	}
	return out
}

func (s *Store) invitations(ctx context.Context, h Host, where func(q *query, w sqlWords) string, rest string) ([]Invitation, error) {
	c, w, q := s.def.Invitations.Columns, words(h), &query{}
	condition := where(q, w)
	if c.Tenant != "" {
		tenant := h.Tenant(ctx)
		if tenant == "" {
			return nil, nil
		}
		condition += " AND " + quoted(c.Tenant) + " = " + q.arg(tenant) + w.uuid()
	}
	rows, err := h.Query(h.System(ctx), "SELECT "+s.invitationColumns(w)+" FROM "+quoted(s.def.Invitations.Table)+" WHERE "+condition+rest, q.args...)
	if err != nil {
		return nil, err
	}
	out := make([]Invitation, len(rows))
	for i, row := range rows {
		out[i] = invitationOf(row)
	}
	return out, nil
}

// Invite shares the row of typeName key names with email at level, until
// endsAt when it is given, for whoever signs in by the address. One open
// invitation holds per row and address: inviting it again writes the level,
// the end and the inviter anew. A private row opens with it, for nobody its
// lists named before (Change.Opens), as the row's own update by ctx's caller,
// and nothing else given of it before opens it again (endBefore): a claim
// opens none. It reads nothing of who has an account, and its answer
// says nothing of it.
func (s *Store) Invite(ctx context.Context, typeName, key, email, level string, endsAt *time.Time) (Invitation, error) {
	if s == nil || s.def.Invitations == nil {
		return Invitation{}, ErrNoDatabase
	}
	var out Invitation
	err := s.host.Transaction(ctx, func(h Host) error {
		caller, err := s.sharer(ctx, h, typeName, key)
		if err != nil {
			return err
		}
		if _, err := s.levelOf(typeName, level); err != nil {
			return err
		}
		ends, err := s.ending(endsAt)
		if err != nil {
			return err
		}
		// As a login is kept (Contact.Email), whose address the claim compares.
		email := strings.ToLower(strings.TrimSpace(email))
		if at := strings.LastIndexByte(email, '@'); at <= 0 || at == len(email)-1 {
			return &InvalidError{Field: "email", Message: "is no address"}
		}
		// The row before its invitations, as a claim takes them.
		audience, there, err := s.lockTarget(ctx, h, typeName, access.UUIDText(key))
		if err != nil {
			return err
		}
		if !there {
			return h.NotFound(typeName + " " + key + " is not there")
		}
		id, err := newID()
		if err != nil {
			return err
		}
		c, w, q := s.def.Invitations.Columns, words(h), &query{}
		columns := []string{quoted(c.ID), quoted(c.Email), quoted(c.TargetType), quoted(c.TargetID), quoted(c.Level), quoted(c.InvitedBy), quoted(c.EndsAt)}
		values := []string{q.arg(id) + w.uuid(), q.arg(email), q.arg(typeName), q.arg(access.UUIDText(key)) + w.uuid(), q.arg(level), q.arg(access.UUIDText(caller.Subject)) + w.uuid(), q.arg(ends)}
		unique := []string{quoted(c.TargetType), quoted(c.TargetID), quoted(c.Email)}
		if c.Tenant != "" {
			columns, values = append(columns, quoted(c.Tenant)), append(values, q.arg(h.Tenant(ctx))+w.uuid())
			unique = append([]string{quoted(c.Tenant)}, unique...)
		}
		rows, err := h.Query(h.System(ctx), "INSERT INTO "+quoted(s.def.Invitations.Table)+" ("+strings.Join(columns, ", ")+") VALUES ("+strings.Join(values, ", ")+
			") ON CONFLICT ("+strings.Join(unique, ", ")+") WHERE "+quoted(c.AcceptedAt)+" IS NULL AND "+quoted(c.RevokedAt)+" IS NULL DO UPDATE SET "+
			quoted(c.Level)+" = excluded."+quoted(c.Level)+", "+quoted(c.EndsAt)+" = excluded."+quoted(c.EndsAt)+", "+quoted(c.InvitedBy)+" = excluded."+quoted(c.InvitedBy)+
			" RETURNING "+s.invitationColumns(w), q.args...)
		if err != nil {
			return err
		}
		out = invitationOf(rows[0])
		if audience != audiencePrivate {
			return nil
		}
		if err := h.Change(ctx, typeName, key, Change{Opens: true}); err != nil {
			return err
		}
		return s.endBefore(ctx, h, typeName, key, out.ID)
	})
	return out, err
}

// Invitations are the row's, the newest first, for a caller who may share it.
func (s *Store) Invitations(ctx context.Context, typeName, key string) ([]Invitation, error) {
	if s == nil || s.def.Invitations == nil {
		return nil, ErrNoDatabase
	}
	if err := s.keeper(ctx, s.host, typeName, key); err != nil {
		return nil, err
	}
	c := s.def.Invitations.Columns
	return s.invitations(ctx, s.host, s.ofRow(c.TargetType, c.TargetID, typeName, key), " ORDER BY "+quoted(c.CreatedAt)+" DESC, "+quoted(c.ID))
}

// RevokeInvitation ends the row's invitation id for a caller who may share
// the row: ErrAccepted for one somebody accepted, and one revoked before
// answered as it is.
func (s *Store) RevokeInvitation(ctx context.Context, typeName, key, id string) (Invitation, error) {
	if s == nil || s.def.Invitations == nil {
		return Invitation{}, ErrNoDatabase
	}
	var out Invitation
	err := s.host.Transaction(ctx, func(h Host) error {
		if err := s.keeper(ctx, h, typeName, key); err != nil {
			return err
		}
		if access.UUIDText(id) == "" {
			return h.NotFound("no such invitation")
		}
		c := s.def.Invitations.Columns
		one := s.oneOf(c.ID, s.ofRow(c.TargetType, c.TargetID, typeName, key), id)
		found, err := s.invitations(ctx, h, one, words(h).forUpdate())
		if err != nil {
			return err
		}
		if len(found) == 0 {
			return h.NotFound("no such invitation")
		}
		if out = found[0]; out.AcceptedAt != nil {
			return ErrAccepted
		}
		if out.RevokedAt != nil {
			return nil
		}
		w, q := words(h), &query{}
		if _, err := h.Exec(h.System(ctx), "UPDATE "+quoted(s.def.Invitations.Table)+" SET "+quoted(c.RevokedAt)+" = "+w.Now()+" WHERE "+quoted(c.ID)+" = "+q.arg(out.ID)+w.uuid(), q.args...); err != nil {
			return err
		}
		if found, err = s.invitations(ctx, h, one, ""); err == nil && len(found) > 0 {
			out = found[0]
		}
		return err
	})
	return out, err
}
