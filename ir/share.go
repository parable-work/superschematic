package ir

import (
	"fmt"
	"slices"
	"strings"
)

// Links, guests, invitations and mentions (#1360, #1348).
//
// An @audience with public: true may open a row to anyone, signed in or
// not, and one with links names the @shareLinks class, the table of the
// links a row is opened by. An @invitations class is the table of the
// people a row is shared with before they have an account. A table marked
// @mentions tells each person its documents newly mention. The loader fills
// the fields of all three ([ShareLinkFields], [InvitationFields],
// [MentionQueueFields]).

// MembersPrincipal is the reserved principal id that stands, in a resolved
// audience of a table with public or links (AudienceDef.Members), for every
// signed-in caller who is no guest (#1360). A caller who is one of them has it among its ids; a
// guest, a link alone and a request with no caller do not. No row names it
// in a list or as its owner: the audience trigger refuses it, since a list
// that held it would share the row with everyone.
const MembersPrincipal = "00000000-0000-8000-8000-000000000e01"

// PrincipalLink is the kind of a request that carries a share link and no
// other credential (#1360): its subject is the link's id, and it holds no
// permission. It is in no list of PrincipalKinds, since no grant, channel
// or log row names one as a holder.
const PrincipalLink = "link"

// ShareLinkHeader is the request header a share link's token travels in.
// A token is never in a URL.
const ShareLinkHeader = "Share-Link"

// ShareLinkTokenPrefix starts a share link's token, which 43 characters of
// base64url follow: 32 random bytes. A database keeps the SHA-256 of the
// whole token.
const ShareLinkTokenPrefix = "link_"

// ShareLinksDef is the @shareLinks declaration of a DB class (#1360): the
// class is the table of share links, whose fields the loader fills. A
// schema has at most one.
type ShareLinksDef struct{}

// InvitationsDef is the @invitations declaration of a DB class (#1360): the
// class is the table of invitations, whose fields the loader fills. A
// schema has at most one, and it needs the core user model.
type InvitationsDef struct{}

// The fields of a @shareLinks table, beside its key, which the loader adds.
const (
	// ShareLinkTargetTypeField is the table of the row the link opens, by
	// its type's name, and ShareLinkTargetIDField the row's key.
	ShareLinkTargetTypeField = "targetType"
	ShareLinkTargetIDField   = "targetId"
	// ShareLinkLevelField is what the link lets its bearer do with the
	// row, one of the levels of the target's table.
	ShareLinkLevelField = "level"
	// ShareLinkEndsAtField is when the link ends; null for no date.
	ShareLinkEndsAtField = "endsAt"
	// ShareLinkRevokedAtField is when it was revoked.
	ShareLinkRevokedAtField = "revokedAt"
	// ShareLinkTokenHashField is the SHA-256 of its token.
	ShareLinkTokenHashField = "tokenHash"
	// ShareLinkCreatedByField and ShareLinkCreatedAtField are who made it,
	// and when.
	ShareLinkCreatedByField = "createdBy"
	ShareLinkCreatedAtField = "createdAt"
)

// ShareLinkFields are the fields of a @shareLinks table beside its key, in
// order.
var ShareLinkFields = []string{
	ShareLinkTargetTypeField, ShareLinkTargetIDField, ShareLinkLevelField, ShareLinkEndsAtField,
	ShareLinkRevokedAtField, ShareLinkTokenHashField, ShareLinkCreatedByField, ShareLinkCreatedAtField,
}

// The fields of an @invitations table, beside its key, which the loader
// adds.
const (
	// InvitationEmailField is the invited address, normalized as a login
	// of its scalar is.
	InvitationEmailField = "email"
	// InvitationTargetTypeField is the table of the row shared, by its
	// type's name, and InvitationTargetIDField the row's key.
	InvitationTargetTypeField = "targetType"
	InvitationTargetIDField   = "targetId"
	// InvitationLevelField is the level the person gets, one of the
	// target's table's.
	InvitationLevelField = "level"
	// InvitationInvitedByField and InvitationCreatedAtField are who
	// invited, and when.
	InvitationInvitedByField = "invitedBy"
	InvitationCreatedAtField = "createdAt"
	// InvitationEndsAtField is when the invitation can no longer be
	// claimed; null for no date.
	InvitationEndsAtField = "endsAt"
	// InvitationAcceptedAtField and InvitationAcceptedByField are when it
	// was claimed, and by which user.
	InvitationAcceptedAtField = "acceptedAt"
	InvitationAcceptedByField = "acceptedBy"
	// InvitationRevokedAtField is when it was revoked.
	InvitationRevokedAtField = "revokedAt"
)

// InvitationFields are the fields of an @invitations table beside its key,
// in order.
var InvitationFields = []string{
	InvitationEmailField, InvitationTargetTypeField, InvitationTargetIDField, InvitationLevelField,
	InvitationInvitedByField, InvitationCreatedAtField, InvitationEndsAtField, InvitationAcceptedAtField,
	InvitationAcceptedByField, InvitationRevokedAtField,
}

// MentionsDef is the @mentions declaration of a DB table with a RichText
// field (#1348): each person a write of the row's documents newly mentions
// is told once.
//
// In TypeScript: @mentions<T>({ people, queue })
type MentionsDef struct {
	// People is the table whose rows are the people a document mentions,
	// by its type's name: the User table.
	People string `json:"people" yaml:"people"`

	// Queue is the @queue class of the schema a write that adds mentions
	// enqueues one message on, whose fields the loader fills
	// ([MentionQueueFields]).
	Queue string `json:"queue" yaml:"queue"`
}

// MentionQuietHours is how long after a mention was taken out of a row's
// documents putting it back tells nobody (#1348).
const MentionQuietHours = 24

// OriginMentions marks a type or a field the loader added for @mentions
// (#1348).
const OriginMentions = "mentions"

// MentionsTypeName is the type of the sub-table that keeps whom the
// documents of typeName's rows mention: PageMentionedPeople, whose table is
// page_mentioned_people.
func MentionsTypeName(typeName string) string { return typeName + "MentionedPeople" }

// The fields of a mentions sub-table, beside its key and its relation to
// the row (#1348).
const (
	// MentionPersonField is the person mentioned, by their key.
	MentionPersonField = "person"
	// MentionAtField is when a write last added the mention.
	MentionAtField = "mentionedAt"
	// MentionRemovedAtField is when a write took it out; null while a
	// document of the row holds it.
	MentionRemovedAtField = "removedAt"
)

// The fields of a message of a @mentions queue.
const (
	// MentionQueueTableField is the table of the row whose documents
	// mention the people, by its type's name, and MentionQueueKeyField the
	// row's key as the database writes it as text.
	MentionQueueTableField = "rowTable"
	MentionQueueKeyField   = "rowKey"
	// MentionQueuePeopleField is the people the write added, by their keys.
	MentionQueuePeopleField = "people"
	// MentionQueueWriterField is who wrote the row, who is never among the
	// people; null when the write named nobody.
	MentionQueueWriterField = "writer"
)

// MentionQueueFields are the fields of a @mentions queue's message, in
// order.
var MentionQueueFields = []string{MentionQueueTableField, MentionQueueKeyField, MentionQueuePeopleField, MentionQueueWriterField}

// MentionEventKind is the kind of the event the queue's worker hands the
// notifier for a row of typeName (#1348): page.mentioned.
func MentionEventKind(typeName string) string {
	if typeName == "" {
		return ""
	}
	return strings.ToLower(typeName[:1]) + typeName[1:] + ".mentioned"
}

// ShareLinksTable returns the schema's @shareLinks table, or nil.
func (s *Schema) ShareLinksTable() *TypeDef {
	return s.tableMarked(func(td *TypeDef) bool { return td.ShareLinks != nil })
}

// InvitationsTable returns the schema's @invitations table, or nil.
func (s *Schema) InvitationsTable() *TypeDef {
	return s.tableMarked(func(td *TypeDef) bool { return td.Invitations != nil })
}

func (s *Schema) tableMarked(marked func(*TypeDef) bool) *TypeDef {
	if s == nil {
		return nil
	}
	for _, name := range s.typeNames() {
		if td := s.Types[name]; td != nil && marked(td) {
			return td
		}
	}
	return nil
}

// MentionsTables returns the schema's @mentions tables, in name order.
func (s *Schema) MentionsTables() []*TypeDef {
	var out []*TypeDef
	if s == nil {
		return out
	}
	for _, name := range s.typeNames() {
		if td := s.Types[name]; td != nil && td.Mentions != nil {
			out = append(out, td)
		}
	}
	return out
}

// validateShare checks what td's share declarations decide on their own.
func validateShare(td *TypeDef) []error {
	var errs []error
	var marks []string
	for _, mark := range []struct {
		name string
		on   bool
	}{
		{"@shareLinks", td.ShareLinks != nil}, {"@invitations", td.Invitations != nil},
		{"@accessGrants", td.AccessGrants != nil}, {"@accessLog", td.AccessLog != nil},
		{"@team", td.Team != nil}, {"@teamMembers", td.TeamMembers != nil},
		{"@tenant", td.Tenant != nil}, {"@tenantMembers", td.TenantMembers != nil},
	} {
		if mark.on {
			marks = append(marks, mark.name)
		}
	}
	if td.ShareLinks == nil && td.Invitations == nil && td.Mentions == nil {
		return nil
	}
	if len(marks) > 1 && (td.ShareLinks != nil || td.Invitations != nil) {
		errs = append(errs, fmt.Errorf("%s: %s each mark a table of their own; a class is one of them", td.Name, strings.Join(marks, " and ")))
	}
	if (td.ShareLinks != nil || td.Invitations != nil) && td.Audience != nil {
		errs = append(errs, fmt.Errorf("%s: %s marks a table the runtime reads to decide access, and takes no @audience", td.Name, marks[0]))
	}
	if td.Mentions != nil {
		if td.Mentions.People == "" {
			errs = append(errs, fmt.Errorf("%s: @mentions needs people, the table whose rows a document mentions", td.Name))
		}
		if td.Mentions.Queue == "" {
			errs = append(errs, fmt.Errorf("%s: @mentions needs queue, the @queue class a new mention enqueues a message on", td.Name))
		}
	}
	return errs
}

// Share link and invitation operations (#1360). An API serves a table's
// share links by marking a class with no members
// @shareLinkOperations(Page), and its invitations with
// @invitationOperations(Page), both from @superschematic/api:
//
//	@shareLinkOperations(Page)
//	@auth
//	export abstract class PageLinks {}
//
// The reader records the decorator as OperationSet.ShareLinkOperations or
// OperationSet.InvitationOperations and the class's @auth and
// @requirePermission as the set's Auth and Permissions. The loader reads
// the API's database and fills the set, each operation with Origin
// OriginShareLinkOperations or OriginInvitationOperations and
// FieldDef.ShareLinkOperation or FieldDef.InvitationOperation set.
//
// Whoever may change whom the row is shared with (its owner, or an editor
// with the @audience's sharePermission) runs them. A share link's accept is
// for any signed-in person who holds the token, and opened for whoever sends
// one, a link alone among them.

// OriginShareLinkOperations and OriginInvitationOperations are the Origins
// of what the loader adds for the two sets, so the schema writer writes the
// decorator in their place. The enum both name has the first's.
const (
	OriginShareLinkOperations  = "shareLinkOperations"
	OriginInvitationOperations = "invitationOperations"
)

// The operations of a @shareLinkOperations set.
const (
	// ShareLinkOpCreate makes a link to the row and answers its token, once.
	ShareLinkOpCreate = "create"
	// ShareLinkOpList lists the row's links.
	ShareLinkOpList = "list"
	// ShareLinkOpRevoke ends one of the row's links.
	ShareLinkOpRevoke = "revoke"
	// ShareLinkOpAccept adds the signed-in caller to the list of the row a
	// link of the level edit opens.
	ShareLinkOpAccept = "accept"
	// ShareLinkOpOpened answers which row the link the request carries
	// opens, and at which level (#1401).
	ShareLinkOpOpened = "opened"
)

// ShareLinkOperationNames are the operations of a @shareLinkOperations set,
// in the order the loader adds them.
var ShareLinkOperationNames = []string{ShareLinkOpCreate, ShareLinkOpList, ShareLinkOpRevoke, ShareLinkOpAccept, ShareLinkOpOpened}

// The operations of an @invitationOperations set.
const (
	// InvitationOpInvite invites an address to the row.
	InvitationOpInvite = "invite"
	// InvitationOpList lists the row's invitations.
	InvitationOpList = "list"
	// InvitationOpRevoke ends one of the row's open invitations.
	InvitationOpRevoke = "revoke"
)

// InvitationOperationNames are the operations of an @invitationOperations
// set, in the order the loader adds them.
var InvitationOperationNames = []string{InvitationOpInvite, InvitationOpList, InvitationOpRevoke}

// ShareInputArgument is the argument the body of a share link's or an
// invitation's operation travels as.
const ShareInputArgument = "input"

// ShareLinkParam and InvitationParam are the path parameters that name one
// link and one invitation of a row, by its id.
const (
	ShareLinkParam  = "link"
	InvitationParam = "invitation"
)

// The segments the routes of the two sets are under, below the row's, when
// their options name none: page/{id}/links and page/{id}/invitations.
const (
	ShareLinkDefaultPath  = "links"
	InvitationDefaultPath = "invitations"
)

// ShareLinkOperationsConfig is @shareLinkOperations(Type, { path? }) on an
// operation set.
type ShareLinkOperationsConfig struct {
	// Type is the table whose links the set serves, by its name as the API
	// imports it: a table of the API's database whose @audience has links.
	Type string `json:"type" yaml:"type"`

	// Path is the segment the routes are under, below the row's. Empty is
	// ShareLinkDefaultPath.
	Path string `json:"path,omitempty" yaml:"path,omitempty"`
}

// InvitationOperationsConfig is @invitationOperations(Type, { path? }) on an
// operation set.
type InvitationOperationsConfig struct {
	// Type is the table whose invitations the set serves, by its name as
	// the API imports it: a table of the API's database whose @audience has
	// levels.
	Type string `json:"type" yaml:"type"`

	// Path is the segment the routes are under, below the row's. Empty is
	// InvitationDefaultPath.
	Path string `json:"path,omitempty" yaml:"path,omitempty"`
}

// Segment is the segment the set's routes are under.
func (c *ShareLinkOperationsConfig) Segment() string {
	if c == nil || c.Path == "" {
		return ShareLinkDefaultPath
	}
	return c.Path
}

// Segment is the segment the set's routes are under.
func (c *InvitationOperationsConfig) Segment() string {
	if c == nil || c.Path == "" {
		return InvitationDefaultPath
	}
	return c.Path
}

// ShareLinkOperation marks an operation the loader added for a
// @shareLinkOperations set.
type ShareLinkOperation struct {
	// Database is the DB service the table belongs to, the API's database.
	Database string `json:"database" yaml:"database"`

	// Type is the table's type name and Key its @key field, the route's
	// path parameter that names the row (accept and opened have none: the
	// link names it).
	Type string `json:"type" yaml:"type"`
	Key  string `json:"key" yaml:"key"`

	// Links is the type name of the @shareLinks table.
	Links string `json:"links" yaml:"links"`

	// Levels are the levels of the table, which a link may open.
	Levels []string `json:"levels" yaml:"levels"`

	// Operation is the operation's name, one of [ShareLinkOperationNames].
	Operation string `json:"operation" yaml:"operation"`
}

// InvitationOperation marks an operation the loader added for an
// @invitationOperations set.
type InvitationOperation struct {
	// Database is the DB service the table belongs to, the API's database.
	Database string `json:"database" yaml:"database"`

	// Type is the table's type name and Key its @key field, the route's
	// path parameter that names the row.
	Type string `json:"type" yaml:"type"`
	Key  string `json:"key" yaml:"key"`

	// Invitations is the type name of the @invitations table.
	Invitations string `json:"invitations" yaml:"invitations"`

	// Levels are the levels of the table, which an invitation may give.
	Levels []string `json:"levels" yaml:"levels"`

	// Operation is the operation's name, one of [InvitationOperationNames].
	Operation string `json:"operation" yaml:"operation"`
}

// IsShareLinkOperations reports whether the set is @shareLinkOperations,
// whose operations the loader adds.
func (s *OperationSet) IsShareLinkOperations() bool {
	return s != nil && s.ShareLinkOperations != nil
}

// IsInvitationOperations reports whether the set is @invitationOperations,
// whose operations the loader adds.
func (s *OperationSet) IsInvitationOperations() bool {
	return s != nil && s.InvitationOperations != nil
}

// AdmitsLink reports whether a request that carries a share link and no
// other credential may reach the operation (#1360): a public route, or one
// the loader marked OpenToLinks. Every other answers it 401, as a request
// with no credential.
func (f *FieldDef) AdmitsLink() bool {
	return f != nil && (f.Public || f.OpenToLinks)
}

// ValidShareLevel reports whether level is one of a's.
func (a *AudienceDef) ValidShareLevel(level string) bool {
	return a != nil && slices.Contains(a.Levels, level)
}
