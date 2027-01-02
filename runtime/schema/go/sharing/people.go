package sharing

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/runtime/schema/go/access"
)

// People is where a database keeps who its people are: the table with the
// User trait, its credentials, and with tenants the memberships. Every name
// is a table's or a column's, not quoted.
type People struct {
	Table string `json:"table"`
	Key   string `json:"key"`
	UUID  bool   `json:"uuid,omitempty"`
	// Guest is the column that marks a user a guest, "" for none.
	Guest      string            `json:"guest,omitempty"`
	Credential *PeopleCredential `json:"credential,omitempty"`
	Members    *PeopleMembers    `json:"members,omitempty"`
}

// PeopleCredential is the table that says a user is disabled or waits for
// approval.
type PeopleCredential struct {
	Table      string `json:"table"`
	User       string `json:"user"`
	DisabledAt string `json:"disabledAt"`
	PendingAt  string `json:"pendingAt"`
}

// PeopleMembers is the table of who belongs to which tenant, and Guest the
// column that says as a guest, "" for none.
type PeopleMembers struct {
	Table     string `json:"table"`
	Tenant    string `json:"tenant"`
	User      string `json:"user"`
	RevokedAt string `json:"revokedAt"`
	Guest     string `json:"guest,omitempty"`
}

// MustParsePeople reads what a generated ORM holds of its people, and panics
// on what it cannot: a generator's mistake.
func MustParsePeople(definition string) *People {
	out := &People{}
	if err := json.Unmarshal([]byte(definition), out); err != nil {
		panic(fmt.Sprintf("sharing: the generated people: %v", err))
	}
	return out
}

// Person is somebody who is not the caller, as they would be if they called
// now: their principal, with their teams and whether they are a guest, and
// Active, that they could sign in to the tenant of the context at all. Known
// is whether the database could tell: it keeps the person, and the context
// names the tenant their membership is of.
type Person struct {
	Principal     access.Principal
	Active, Known bool
}

// Person reads who id is, for a check on another than the caller: whether
// they may read a row a notice, a mention or a feed tells them of. A person
// the database does not know, and one of a database that keeps no people, is
// a guest: where it cannot tell, a row shared with everyone is not theirs.
// One who is not active, by a disabled account or a membership that ended,
// is nobody: they read what is public.
func (s *Store) Person(ctx context.Context, id string) (Person, error) {
	if s == nil {
		return Person{}, ErrNoDatabase
	}
	return s.personIn(ctx, s.host, id)
}

func (s *Store) personIn(ctx context.Context, h Host, id string) (Person, error) {
	nobody := Person{Principal: access.Principal{Guest: true}}
	if id == "" || access.IsMembersID(id) {
		return nobody, nil
	}
	guest, active := true, true
	if p := s.people; p != nil {
		key := id
		if p.UUID {
			if key = access.UUIDText(id); key == "" {
				return nobody, nil
			}
		}
		w, q := words(h), &query{}
		keyArg := func() string {
			if p.UUID {
				return q.arg(key) + w.uuid()
			}
			return q.arg(key)
		}
		flag := func(alias, column string) string {
			if column == "" {
				return "FALSE"
			}
			return alias + "." + quoted(column)
		}
		columns := []string{flag("u", p.Guest) + " AS guest"}
		from := " FROM " + quoted(p.Table) + " AS u"
		if c := p.Credential; c != nil {
			columns = append(columns, "c."+quoted(c.DisabledAt)+" IS NOT NULL AS disabled", "c."+quoted(c.PendingAt)+" IS NOT NULL AS pending")
			from += " LEFT JOIN " + quoted(c.Table) + " AS c ON c." + quoted(c.User) + " = u." + quoted(p.Key)
		}
		if m := p.Members; m != nil {
			tenant := h.Tenant(ctx)
			if tenant == "" {
				return nobody, nil
			}
			columns = append(columns, "m."+quoted(m.User)+" IS NOT NULL AS member", flag("m", m.Guest)+" AS member_guest")
			from += " LEFT JOIN " + quoted(m.Table) + " AS m ON m." + quoted(m.User) + " = u." + quoted(p.Key) +
				" AND m." + quoted(m.Tenant) + " = " + q.arg(tenant) + w.uuid() + " AND m." + quoted(m.RevokedAt) + " IS NULL"
		}
		rows, err := h.Query(h.System(ctx), "SELECT "+strings.Join(columns, ", ")+from+" WHERE u."+quoted(p.Key)+" = "+keyArg(), q.args...)
		if err != nil {
			return Person{}, err
		}
		if len(rows) == 0 {
			return nobody, nil
		}
		guest, active = false, false
		for _, row := range rows {
			// Two memberships of one person are a row each: a guest by any is one.
			guest = guest || boolean(row, "guest") || boolean(row, "member_guest")
			active = active || !boolean(row, "disabled") && !boolean(row, "pending") && (p.Members == nil || boolean(row, "member"))
		}
	}
	if !active {
		nobody.Known = true
		return nobody, nil
	}
	person := Person{Principal: access.Principal{Subject: id, Kind: access.KindUser, Guest: guest}, Active: true, Known: s.people != nil}
	teams, err := h.Teams(ctx, access.TeamSubjects(person.Principal))
	if err != nil {
		return Person{}, err
	}
	person.Principal.Teams = teams
	return person, nil
}

// ActsAs is principal, somebody other than the caller, with what the database
// knows of the person it is or acts for (access.PersonAuthority): whether they
// are a guest, and a user's teams. It adds a flag and takes none off, so a
// guest an authenticator marked stays one. A user who may not sign in, by a
// disabled account or a membership that ended, is nobody; one the database
// cannot tell of is a guest. A party, a service and a link are as they are.
func (s *Store) ActsAs(ctx context.Context, principal access.Principal) (access.Principal, error) {
	subject, ok := personOf(principal)
	if s == nil || !ok {
		return principal, nil
	}
	person, err := s.Person(ctx, subject)
	if err != nil {
		return principal, err
	}
	if principal.KindOrUser() == access.KindUser && person.Known && !person.Active {
		return person.Principal, nil
	}
	principal.Guest = principal.Guest || person.Principal.Guest
	if principal.KindOrUser() != access.KindUser {
		return principal, nil
	}
	for _, team := range person.Principal.Teams {
		if !slices.Contains(principal.Teams, team) {
			principal.Teams = append(slices.Clip(principal.Teams), team)
		}
	}
	return principal, nil
}

// MarkGuest is caller, whom an auth step has established, marked as a guest
// when the database says that the person it is or acts for is one, or no
// member of the tenant at all, and when it has guests by tenant and the
// context names none. A caller the database does not know stays what the auth
// step says, which takes no flag off either.
func (s *Store) MarkGuest(ctx context.Context, caller access.Principal) (access.Principal, error) {
	subject, ok := personOf(caller)
	if s == nil || !ok || caller.Guest || s.people == nil {
		return caller, nil
	}
	if m := s.people.Members; m != nil && m.Guest != "" && s.host.Tenant(ctx) == "" {
		caller.Guest = true
		return caller, nil
	}
	person, err := s.Person(ctx, subject)
	if err != nil {
		return caller, err
	}
	caller.Guest = person.Known && person.Principal.Guest
	return caller, nil
}

// personOf is the id of the person principal is or acts for, false for one
// that is no person's.
func personOf(principal access.Principal) (string, bool) {
	switch principal.KindOrUser() {
	case access.KindUser:
		return principal.Subject, principal.Subject != ""
	case access.KindAgent:
		if a := principal.ActingFor; a != nil && (a.Kind == access.KindUser || a.Kind == "") {
			return a.Subject, a.Subject != ""
		}
	}
	return "", false
}

// Mention is a person a row's documents mention, and whether they may read
// the row.
type Mention struct {
	ID    string
	Reads bool
}

// Mentions are the people the row's documents mention now, for a caller who
// may edit the row.
func (s *Store) Mentions(ctx context.Context, typeName, key string) ([]Mention, error) {
	if s == nil {
		return nil, ErrNoDatabase
	}
	if _, err := s.person(ctx); err != nil {
		return nil, err
	}
	if err := s.host.MayEdit(ctx, typeName, key); err != nil {
		return nil, err
	}
	people, err := s.mentioned(ctx, s.host, typeName, key)
	if err != nil {
		return nil, err
	}
	out := make([]Mention, len(people))
	for i, id := range people {
		_, reads, err := s.mayRead(ctx, s.host, typeName, key, id)
		if err != nil {
			return nil, err
		}
		out[i] = Mention{ID: id, Reads: reads}
	}
	return out, nil
}

// mentioned are the ids of the people the row's documents mention now, those
// mentioned first at the front.
func (s *Store) mentioned(ctx context.Context, h Host, typeName, key string) ([]string, error) {
	m, ok := s.def.Mentions[typeName]
	if !ok {
		return nil, ErrNoDatabase
	}
	c, w, q := m.Columns, words(h), &query{}
	where := quoted(c.Row) + " = " + q.arg(access.UUIDText(key)) + w.uuid() + " AND " + quoted(c.RemovedAt) + " IS NULL"
	// A context past the tenants names none: the row's key says which.
	if tenant := h.Tenant(ctx); c.Tenant != "" && tenant != "" {
		where += " AND " + quoted(c.Tenant) + " = " + q.arg(tenant) + w.uuid()
	}
	rows, err := h.Query(h.System(ctx), "SELECT "+w.AsText(quoted(c.Person))+" AS person FROM "+quoted(m.Table)+" WHERE "+where+" ORDER BY "+quoted(c.MentionedAt)+", "+quoted(c.Person), q.args...)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(rows))
	for i, row := range rows {
		out[i] = text(row, "person")
	}
	return out, nil
}

// mayRead reports whether id is active and reads the row, by its audience as
// it is for them.
func (s *Store) mayRead(ctx context.Context, h Host, typeName, key, id string) (Person, bool, error) {
	person, err := s.personIn(ctx, h, id)
	if err != nil || !person.Active {
		return person, false, err
	}
	reads, err := s.sees(h.As(ctx, person.Principal), h, typeName, key)
	return person, reads, err
}

func (s *Store) sees(ctx context.Context, h Host, typeName, key string) (bool, error) {
	err := h.Reads(ctx, typeName, key)
	if err == nil {
		return true, nil
	}
	if h.IsNotFound(err) {
		return false, nil
	}
	return false, err
}

// Told are the people of people who are to hear that the row mentions them:
// each one it still mentions, who is active and reads it now. The rest hear
// nothing, then or later.
func (s *Store) Told(ctx context.Context, typeName, key string, people []string) ([]string, error) {
	if s == nil {
		return nil, ErrNoDatabase
	}
	now, err := s.mentioned(ctx, s.host, typeName, key)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, id := range people {
		id = access.UUIDText(id)
		if id == "" || !slices.Contains(now, id) || slices.Contains(out, id) {
			continue
		}
		_, reads, err := s.mayRead(ctx, s.host, typeName, key, id)
		if err != nil {
			return nil, err
		}
		if reads {
			out = append(out, id)
		}
	}
	return out, nil
}

// Unread are the people the row mentions now, not among before, who may not
// read it: whom a write of its documents tells its writer of. A caller reads
// before with Mentioned ahead of the write, in the write's transaction. The
// ids are as a server's answer writes them; nil when the write added nobody.
func (s *Store) Unread(ctx context.Context, typeName, key string, before []string) ([]string, error) {
	now, err := s.Mentioned(ctx, typeName, key)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, id := range now {
		if slices.Contains(before, id) {
			continue
		}
		if out == nil {
			// Somebody was added, whom the answer says read it all.
			out = []string{}
		}
		_, reads, err := s.mayRead(ctx, s.host, typeName, key, id)
		if err != nil {
			return nil, err
		}
		if !reads {
			out = append(out, access.UUIDWire(id))
		}
	}
	return out, nil
}

// Mentioned are the ids of the people the row's documents mention now, read
// as the system.
func (s *Store) Mentioned(ctx context.Context, typeName, key string) ([]string, error) {
	if s == nil {
		return nil, ErrNoDatabase
	}
	return s.mentioned(ctx, s.host, typeName, key)
}
