package access

import (
	"errors"
	"slices"

	"github.com/parable-work/superschematic/runtime/schema/go/share"
)

// Audience is what an @audience table's definition says of its rows
// (#1360): Members, that share.MembersPrincipal among a resolved column's
// ids is every signed-in caller who is no guest, which a table with public
// rows or share links does; Public, that a row may be public; Links, that
// a share link may open one. The zero Audience is a table with none, whose
// null means everyone.
type Audience struct {
	Members, Public, Links bool
}

// Terms are whom a row's resolved audience is compared with for one caller:
// the rows that hold one of IDs, and with NullRead those whose read column
// is null, or with NullLater those whose later level's is. A caller with no
// ids and no null finds no row.
type Terms struct {
	// IDs are UUIDs in hyphenated lower case, each once.
	IDs []string
	// NullRead and NullLater say whether a null admits the caller: in the
	// column of read, and in a later level's.
	NullRead, NullLater bool
}

// None reports that no row's column of read, or with later of a later
// level, admits the caller.
func (t Terms) None(later bool) bool { return len(t.IDs) == 0 && !t.Null(later) }

// Null is whether a null admits the caller, in read's column or with later
// a later level's.
func (t Terms) Null(later bool) bool {
	if later {
		return t.NullLater
	}
	return t.NullRead
}

// For is the one place that says whom p is to a table's audience (#1360):
// every condition the generated ORM and the search across tables write is
// made of it.
//
// p's ids are its own, whom an agent run acts for, its teams and the share
// links of its request. On a table with Members a caller who is signed in,
// no guest and no link alone has the members' id beside them. A null is
// everyone's on a table without Members, but for a guest and a link alone,
// who read only what names them. On one with Members a public row's read is
// everyone's, and any other null, which only an adoption in progress leaves,
// is the members'. A link alone has no row of a table without Links.
func (a Audience) For(p Principal) Terms {
	link := p.Kind == KindLink
	if link && !a.Links {
		return Terms{}
	}
	var terms Terms
	add := func(text string) {
		id := UUIDText(text)
		if id != "" && id != share.MembersPrincipal && !slices.Contains(terms.IDs, id) {
			terms.IDs = append(terms.IDs, id)
		}
	}
	for _, subject := range AudienceSubjects(p) {
		add(subject)
	}
	for _, id := range p.Links {
		add(id)
	}
	if !a.Members {
		terms.NullRead = !p.Guest && !link
		terms.NullLater = terms.NullRead
		return terms
	}
	member := p.IsMember()
	if member {
		terms.IDs = append(terms.IDs, share.MembersPrincipal)
	}
	terms.NullRead = a.Public || member
	terms.NullLater = member
	return terms
}

// IsMember reports whether p is one of the signed-in members everyone means
// on a table with public rows or share links: a caller, whatever its kind,
// who is no guest, acts for none, and is no link alone. One whose subject is
// no UUID is a member too, though no row can name it.
func (p Principal) IsMember() bool {
	return p.Subject != "" && !p.Guest && p.Kind != KindLink && !NamesMembers(p)
}

// ErrMembersPrincipal is the error of a principal that claims the members'
// id as its own: an authenticator that passes on an id a client wrote would
// otherwise make anybody a member.
var ErrMembersPrincipal = errors.New("a principal may not have the members' id (" + share.MembersPrincipal + ") as its subject, a team, a link or whom it acts for")

// IsMembersID reports whether text is share.MembersPrincipal in either form
// of a UUID.
func IsMembersID(text string) bool { return UUIDText(text) == share.MembersPrincipal }

// NamesMembers reports whether p claims the members' id as its subject,
// whom it acts for, a team or a link.
func NamesMembers(p Principal) bool {
	if IsMembersID(p.Subject) || p.ActingFor != nil && IsMembersID(p.ActingFor.Subject) {
		return true
	}
	return slices.ContainsFunc(p.Teams, IsMembersID) || slices.ContainsFunc(p.Links, IsMembersID)
}
