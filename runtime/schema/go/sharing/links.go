package sharing

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"slices"
	"strings"
	"time"

	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/share"
	"github.com/parable-work/superschematic/runtime/schema/go/sqldialect"
)

// Link is a share link, without its token, which nothing keeps.
type Link struct {
	ID, TargetType, TargetID, Level string
	EndsAt, RevokedAt               *time.Time
	CreatedBy                       string
	CreatedAt                       time.Time
}

// ended reports whether the link opens nothing at now.
func (l Link) ended(now time.Time) bool {
	return l.RevokedAt != nil || l.EndsAt != nil && !l.EndsAt.After(now)
}

// newToken is a link's token: share.TokenPrefix and 43 characters of
// base64url, 32 random bytes.
func newToken() (string, error) {
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	return share.TokenPrefix + base64.RawURLEncoding.EncodeToString(random[:]), nil
}

// tokenHash is the SHA-256 of a token's text, the only trace a link keeps of
// it, and "" for a text no link's token is, which is asked of no database.
func tokenHash(token string) string {
	body, ok := strings.CutPrefix(token, share.TokenPrefix)
	if random, err := base64.RawURLEncoding.Strict().DecodeString(body); !ok || err != nil || len(random) != 32 {
		return ""
	}
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (s *Store) linkColumns(w sqlWords) string {
	c := s.def.Links.Columns
	return strings.Join([]string{
		w.AsText(quoted(c.ID)) + " AS id", quoted(c.TargetType) + " AS target_type", w.AsText(quoted(c.TargetID)) + " AS target_id",
		quoted(c.Level) + " AS level", quoted(c.EndsAt) + " AS ends_at", quoted(c.RevokedAt) + " AS revoked_at",
		w.AsText(quoted(c.CreatedBy)) + " AS created_by", quoted(c.CreatedAt) + " AS created_at",
	}, ", ")
}

func linkOf(row Row) Link {
	link := Link{
		ID: text(row, "id"), TargetType: text(row, "target_type"), TargetID: text(row, "target_id"), Level: text(row, "level"),
		EndsAt: timeOf(row, "ends_at"), RevokedAt: timeOf(row, "revoked_at"), CreatedBy: text(row, "created_by"),
	}
	if at := timeOf(row, "created_at"); at != nil {
		link.CreatedAt = *at
	}
	return link
}

// links reads the links where keeps, in ctx's tenant.
func (s *Store) links(ctx context.Context, h Host, where func(q *query, w sqlWords) string, rest string) ([]Link, error) {
	c, w, q := s.def.Links.Columns, words(h), &query{}
	condition := where(q, w)
	if c.Tenant != "" {
		tenant := h.Tenant(ctx)
		if tenant == "" {
			return nil, nil
		}
		condition += " AND " + quoted(c.Tenant) + " = " + q.arg(tenant) + w.uuid()
	}
	rows, err := h.Query(h.System(ctx), "SELECT "+s.linkColumns(w)+" FROM "+quoted(s.def.Links.Table)+" WHERE "+condition+rest, q.args...)
	if err != nil {
		return nil, err
	}
	out := make([]Link, len(rows))
	for i, row := range rows {
		out[i] = linkOf(row)
	}
	return out, nil
}

// ResolveLink is the link of token, in ctx's tenant: ErrLinkEnded for one
// that opens nothing, whatever the reason. A text no token is asks the
// database nothing.
func (s *Store) ResolveLink(ctx context.Context, token string) (Link, error) {
	if s == nil || s.def.Links == nil {
		return Link{}, ErrLinkEnded
	}
	hash := tokenHash(token)
	if hash == "" {
		return Link{}, ErrLinkEnded
	}
	found, err := s.links(ctx, s.host, func(q *query, _ sqlWords) string {
		return quoted(s.def.Links.Columns.TokenHash) + " = " + q.arg(hash)
	}, "")
	if err != nil {
		return Link{}, err
	}
	if len(found) != 1 || found[0].ended(s.now()) || !slices.Contains(s.def.Links.Targets, found[0].TargetType) {
		return Link{}, ErrLinkEnded
	}
	if _, err := s.levelOf(found[0].TargetType, found[0].Level); err != nil {
		return Link{}, ErrLinkEnded
	}
	return found[0], nil
}

// in is the store over h, a transaction of its host.
func (s *Store) in(h Host) *Store {
	out := *s
	out.host = h
	return &out
}

// CreateLink makes a link that opens the row of typeName key names at level,
// until endsAt when it is given, and answers its token, which nothing answers
// again. The link's id joins the row's list of the level as the row's own
// update by ctx's caller, but for a link of level edit: it opens nothing until
// somebody accepts it (AcceptLink). A private row opens with it, for a link of
// any level, for nobody its lists named before (Change.Opens), and nothing
// given of it before opens it again (endBefore).
func (s *Store) CreateLink(ctx context.Context, typeName, key, level string, endsAt *time.Time) (Link, string, error) {
	if s == nil || s.def.Links == nil {
		return Link{}, "", ErrNoDatabase
	}
	token, err := newToken()
	if err != nil {
		return Link{}, "", err
	}
	var link Link
	err = s.host.Transaction(ctx, func(h Host) error {
		caller, err := s.sharer(ctx, h, typeName, key)
		if err != nil {
			return err
		}
		at, err := s.levelOf(typeName, level)
		if err != nil {
			return err
		}
		ends, err := s.ending(endsAt)
		if err != nil {
			return err
		}
		target := access.UUIDText(key)
		audience, there, err := s.lockTarget(ctx, h, typeName, target)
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
		c, w, q := s.def.Links.Columns, words(h), &query{}
		columns := []string{quoted(c.ID), quoted(c.TargetType), quoted(c.TargetID), quoted(c.Level), quoted(c.EndsAt), quoted(c.TokenHash), quoted(c.CreatedBy)}
		values := []string{q.arg(id) + w.uuid(), q.arg(typeName), q.arg(target) + w.uuid(), q.arg(level), q.arg(ends), q.arg(tokenHash(token)), q.arg(access.UUIDText(caller.Subject)) + w.uuid()}
		if c.Tenant != "" {
			columns, values = append(columns, quoted(c.Tenant)), append(values, q.arg(h.Tenant(ctx))+w.uuid())
		}
		rows, err := h.Query(h.System(ctx), "INSERT INTO "+quoted(s.def.Links.Table)+" ("+strings.Join(columns, ", ")+") VALUES ("+strings.Join(values, ", ")+") RETURNING "+s.linkColumns(w), q.args...)
		if err != nil {
			return err
		}
		link = linkOf(rows[0])
		change := Change{Field: at.Field, Opens: audience == audiencePrivate}
		if level != levelEdit {
			change.Add = []string{id}
		} else if !change.Opens {
			return nil
		}
		if err := h.Change(ctx, typeName, key, change); err != nil || !change.Opens {
			return err
		}
		return s.endBefore(ctx, h, typeName, key, id)
	})
	if err != nil {
		return Link{}, "", err
	}
	return link, token, nil
}

// endBefore revokes what was given of a private row before the link or the
// invitation keep opened it: its other links, and its invitations nobody
// accepted. They opened nothing while the row was private, and would again
// now that it is shared with somebody else (#1360).
func (s *Store) endBefore(ctx context.Context, h Host, typeName, key, keep string) error {
	end := func(table, id, typeColumn, idColumn, tenant, revokedAt string, unset ...string) error {
		w, q := words(h), &query{}
		where := s.ofRow(typeColumn, idColumn, typeName, key)(q, w) + " AND " + quoted(id) + " <> " + q.arg(keep) + w.uuid()
		if tenant != "" {
			where += " AND " + quoted(tenant) + " = " + q.arg(h.Tenant(ctx)) + w.uuid()
		}
		for _, column := range append(unset, revokedAt) {
			where += " AND " + quoted(column) + " IS NULL"
		}
		_, err := h.Exec(h.System(ctx), "UPDATE "+quoted(table)+" SET "+quoted(revokedAt)+" = "+w.Now()+" WHERE "+where, q.args...)
		return err
	}
	if links := s.def.Links; links != nil {
		c := links.Columns
		if err := end(links.Table, c.ID, c.TargetType, c.TargetID, c.Tenant, c.RevokedAt); err != nil {
			return err
		}
	}
	if invitations := s.def.Invitations; invitations != nil {
		c := invitations.Columns
		return end(invitations.Table, c.ID, c.TargetType, c.TargetID, c.Tenant, c.RevokedAt, c.AcceptedAt)
	}
	return nil
}

// The names of a level and an audience the operations tell apart.
const (
	levelEdit       = "edit"
	audiencePrivate = "private"
)

func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return access.FormatUUID(b), nil
}

// Links are the row's links, the newest first, those that ended among them,
// for a caller who may share it.
func (s *Store) Links(ctx context.Context, typeName, key string) ([]Link, error) {
	if s == nil || s.def.Links == nil {
		return nil, ErrNoDatabase
	}
	if err := s.keeper(ctx, s.host, typeName, key); err != nil {
		return nil, err
	}
	c := s.def.Links.Columns
	return s.links(ctx, s.host, s.ofRow(c.TargetType, c.TargetID, typeName, key), " ORDER BY "+quoted(c.CreatedAt)+" DESC, "+quoted(c.ID))
}

// ofRow is the condition of the links or invitations of one row.
func (s *Store) ofRow(typeColumn, idColumn, typeName, key string) func(q *query, w sqlWords) string {
	return func(q *query, w sqlWords) string {
		return quoted(typeColumn) + " = " + q.arg(typeName) + " AND " + quoted(idColumn) + " = " + q.arg(access.UUIDText(key)) + w.uuid()
	}
}

// oneOf is ofRow's condition with the id of one of them.
func (s *Store) oneOf(idColumn string, row func(q *query, w sqlWords) string, id string) func(q *query, w sqlWords) string {
	return func(q *query, w sqlWords) string {
		return row(q, w) + " AND " + quoted(idColumn) + " = " + q.arg(access.UUIDText(id)) + w.uuid()
	}
}

// RevokeLink ends the row's link id for a caller who may share the row, and
// takes it out of the row's lists; one revoked before is answered as it is.
// Whoever accepted an edit link stays, and so does the row's audience.
func (s *Store) RevokeLink(ctx context.Context, typeName, key, id string) (Link, error) {
	if s == nil || s.def.Links == nil {
		return Link{}, ErrNoDatabase
	}
	var link Link
	err := s.host.Transaction(ctx, func(h Host) error {
		if err := s.keeper(ctx, h, typeName, key); err != nil {
			return err
		}
		c := s.def.Links.Columns
		if access.UUIDText(id) == "" {
			return h.NotFound("no such link")
		}
		one := s.oneOf(c.ID, s.ofRow(c.TargetType, c.TargetID, typeName, key), id)
		// The row before its links, as CreateLink and AcceptLink take them.
		_, live, err := s.lockTarget(ctx, h, typeName, access.UUIDText(key))
		if err != nil {
			return err
		}
		found, err := s.links(ctx, h, one, words(h).forUpdate())
		if err != nil {
			return err
		}
		if len(found) == 0 {
			return h.NotFound("no such link")
		}
		if link = found[0]; link.RevokedAt != nil {
			return nil
		}
		w, q := words(h), &query{}
		if _, err := h.Exec(h.System(ctx), "UPDATE "+quoted(s.def.Links.Table)+" SET "+quoted(c.RevokedAt)+" = "+w.Now()+" WHERE "+quoted(c.ID)+" = "+q.arg(link.ID)+w.uuid(), q.args...); err != nil {
			return err
		}
		if found, err = s.links(ctx, h, one, ""); err != nil || len(found) == 0 {
			return err
		}
		link = found[0]
		at, err := s.levelOf(typeName, link.Level)
		if err != nil || link.Level == levelEdit || !live {
			// A level the table dropped has no list to leave, and the id a row
			// in the trash keeps in its list names a link that opens nothing.
			return nil
		}
		return h.Change(ctx, typeName, key, Change{Field: at.Field, Remove: []string{link.ID}})
	})
	return link, err
}

// AcceptLink puts ctx's caller, a guest or a member, in the list of the level
// edit of the row token opens, a row of typeName: the one thing a link of that
// level does. The link stands in for the right to share the row, for that one
// write. One of an earlier level changes nothing. A private row is closed:
// only who may share it opens it, and a link of it has ended for anybody but
// its owner, whom no link changes anything for. Only a person accepts: a list
// names people, and whom an agent's run acts for did not choose it.
func (s *Store) AcceptLink(ctx context.Context, typeName, token string) (Link, error) {
	if s == nil || s.def.Links == nil {
		return Link{}, ErrNoDatabase
	}
	if caller, ok := s.host.Caller(ctx); ok && caller.Subject != "" && caller.Kind != access.KindLink && caller.KindOrUser() != access.KindUser {
		return Link{}, ErrNotAPerson
	}
	caller, err := s.person(ctx)
	if err != nil {
		return Link{}, err
	}
	var link Link
	err = s.host.Transaction(ctx, func(h Host) error {
		in := s.in(h)
		if link, err = in.ResolveLink(ctx, token); err != nil {
			return err
		}
		if link.TargetType != typeName {
			return ErrLinkEnded
		}
		audience, there, err := s.lockTarget(ctx, h, typeName, link.TargetID)
		if err != nil {
			return err
		}
		if !there {
			return ErrLinkEnded
		}
		// Again, now that the row is held: a revoke that came first holds.
		if link, err = in.ResolveLink(ctx, token); err != nil {
			return err
		}
		owns, listed, err := s.names(ctx, h, typeName, link.TargetID, link.Level, caller.Subject)
		if err != nil || owns {
			return err
		}
		if audience == audiencePrivate {
			return ErrLinkEnded
		}
		if listed || link.Level != levelEdit {
			return nil
		}
		at, err := s.levelOf(typeName, levelEdit)
		if err != nil {
			return err
		}
		return h.Change(h.Granted(ctx), typeName, link.TargetID, Change{Field: at.Field, Add: []string{access.UUIDText(caller.Subject)}})
	})
	return link, err
}

// Opened is link, which a request of ctx carries and ResolveLink answered, as
// it opens a row of typeName now (#1401): Level is what it lets its bearer do
// with the row. The answer is about the link, so it is one for everyone who
// sends it, whoever is signed in beside it. A link of an earlier level than
// edit is asked as itself, so one whose row is gone, private, or no longer
// names it has ended, as one that was revoked; a link of the level edit opens
// the row to whoever accepts it, which a private or deleted row lets nobody
// do. A link of another table's row has ended too, as it has to AcceptLink.
func (s *Store) Opened(ctx context.Context, typeName string, link Link) (Link, error) {
	if s == nil || s.def.Links == nil {
		return Link{}, ErrNoDatabase
	}
	if link.TargetType != typeName {
		return Link{}, ErrLinkEnded
	}
	if link.Level == levelEdit {
		if caller, ok := s.host.Caller(ctx); !ok || caller.Subject == "" || caller.Kind == access.KindLink {
			return Link{}, ErrSignInRequired
		}
		audience, there, err := s.readTarget(ctx, s.host, typeName, link.TargetID, "")
		if err != nil {
			return Link{}, err
		}
		if !there || audience == audiencePrivate {
			return Link{}, ErrLinkEnded
		}
		return link, nil
	}
	alone := s.host.As(ctx, access.Principal{Subject: link.ID, Kind: access.KindLink, Links: []string{link.ID}})
	level, err := s.host.Level(alone, typeName, link.TargetID)
	if err != nil {
		if s.host.IsNotFound(err) {
			err = ErrLinkEnded
		}
		return Link{}, err
	}
	link.Level = level
	return link, nil
}

// names reports whether id owns the row, and whether the row's own list of
// level holds it.
func (s *Store) names(ctx context.Context, h Host, typeName, key, level, id string) (owns, listed bool, err error) {
	at, err := s.levelOf(typeName, level)
	if err != nil {
		return false, false, err
	}
	target, w, q := s.def.Targets[typeName], words(h), &query{}
	subject := q.arg(access.UUIDText(id))
	holds := subject + "::uuid = ANY(" + quoted(at.Column) + ")"
	if w.Dialect == sqldialect.SQLite {
		holds = "EXISTS (SELECT 1 FROM json_each(" + quoted(at.Column) + ") WHERE json_each.value = " + subject + ")"
	}
	rows, err := h.Query(h.System(ctx), "SELECT COALESCE("+quoted(target.Owner)+" = "+subject+w.uuid()+", FALSE) AS owns, COALESCE("+holds+", FALSE) AS listed FROM "+
		quoted(target.Table)+" WHERE "+quoted(target.Key)+" = "+q.arg(key)+w.uuid(), q.args...)
	if err != nil || len(rows) == 0 {
		return false, false, err
	}
	return boolean(rows[0], "owns"), boolean(rows[0], "listed"), nil
}
