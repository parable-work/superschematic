// Package share is what a database's ORM says of its share links, its
// invitations and the people its documents mention (#1360, #1348): which
// tables hold them, which column plays which part, and which tables' rows
// they open. A generated ORM holds it as ShareTables.
package share

import (
	"encoding/json"
	"fmt"

	sharedesc "github.com/parable-work/superschematic/ir/descriptor/share"
)

// MembersPrincipal is the reserved principal id that stands, in a resolved
// audience of a table whose rows may be public or be opened by a link, for
// every signed-in caller who is no guest. Such a caller has it among its ids
// where it reads a table whose definition says members, and nowhere else.
const MembersPrincipal = "00000000-0000-8000-8000-000000000e01"

// Header is the request header a share link's token travels in, and
// TokenPrefix what a token begins with.
const (
	Header      = "Share-Link"
	TokenPrefix = "link_"
)

// Definition is a database's share descriptor. Every name in it is a
// table's or a column's, not quoted.
type Definition = sharedesc.Descriptor

// Links is the @shareLinks table. A link whose target's type is not in
// Targets opens nothing.
type Links = sharedesc.Links

// LinkColumns are the columns of the @shareLinks table. Tenant is "" for a
// table of no tenant.
type LinkColumns = sharedesc.LinksColumns

// Invitations is the @invitations table, and Targets the types an address
// may be invited to a row of.
type Invitations = sharedesc.Invitations

// InvitationColumns are the columns of the @invitations table.
type InvitationColumns = sharedesc.InvitationsColumns

// Invitation is the @invitations table with its targets by type, as an
// identity descriptor holds it for the store that claims them.
type Invitation = sharedesc.Invitation

// Target is a table whose rows a link or an invitation opens. Tenant,
// Version, DeletedAt and UpdatedAt are "" for a table without the column.
type Target = sharedesc.Target

// Level is one level of a target: the field a write names its own list by,
// that field's column, and the column of whom it resolves to.
type Level = sharedesc.Level

// Mentions is the sub-table of the people the documents of a table's rows
// mention: those they mention now have no RemovedAt. Queue is the class
// whose messages name whom a write added.
type Mentions = sharedesc.Mentions

// MentionColumns are the sub-table's columns.
type MentionColumns = sharedesc.MentionsColumns

// MustParse reads the descriptor a generated ORM holds, and panics on one it
// cannot: a generator's mistake.
func MustParse(definition string) *Definition {
	d := &Definition{}
	if err := json.Unmarshal([]byte(definition), d); err != nil {
		panic(fmt.Sprintf("share: the generated descriptor: %v", err))
	}
	if d.Version != sharedesc.Version {
		panic(fmt.Sprintf("share: the generated descriptor is version %d, and this runtime reads version %d", d.Version, sharedesc.Version))
	}
	return d
}
