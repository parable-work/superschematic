// Package share defines the JSON contract for share links, invitations and
// mentions used by the schema generators and the Go runtimes. Table and
// column names are unquoted.
package share

// Version identifies the share descriptor format.
const Version = 1

// Descriptor is a schema's share descriptor.
type Descriptor struct {
	Version int `json:"version"`
	// Links is the @shareLinks table, and Invitations the @invitations
	// table; nil without one.
	Links       *Links       `json:"links,omitempty"`
	Invitations *Invitations `json:"invitations,omitempty"`
	// Targets are the tables whose rows one of them opens, by type.
	Targets map[string]Target `json:"targets,omitempty"`
	// Mentions are the @mentions tables, by type.
	Mentions map[string]Mentions `json:"mentions,omitempty"`
}

// Links is the @shareLinks table. Targets are the types whose @audience
// names it: a link whose targetType is none of them opens nothing.
type Links struct {
	Type    string       `json:"type"`
	Table   string       `json:"table"`
	Columns LinksColumns `json:"columns"`
	Targets []string     `json:"targets"`
}

// LinksColumns are every column of the @shareLinks table.
type LinksColumns struct {
	ID         string `json:"id"`
	TargetType string `json:"targetType"`
	TargetID   string `json:"targetId"`
	Level      string `json:"level"`
	EndsAt     string `json:"endsAt"`
	RevokedAt  string `json:"revokedAt"`
	TokenHash  string `json:"tokenHash"`
	CreatedBy  string `json:"createdBy"`
	CreatedAt  string `json:"createdAt"`
	// Tenant is the column of the link's tenant, when the table has one.
	Tenant string `json:"tenant,omitempty"`
}

// Invitations is the @invitations table. Targets are the types an address
// may be invited to a row of (ir.AudienceDef.Invites): those whose rows keep
// lists by level that count beside everyone and beside an audience a row
// inherits.
type Invitations struct {
	Type    string             `json:"type"`
	Table   string             `json:"table"`
	Columns InvitationsColumns `json:"columns"`
	Targets []string           `json:"targets"`
}

// InvitationsColumns are every column of the @invitations table.
type InvitationsColumns struct {
	ID         string `json:"id"`
	Email      string `json:"email"`
	TargetType string `json:"targetType"`
	TargetID   string `json:"targetId"`
	Level      string `json:"level"`
	InvitedBy  string `json:"invitedBy"`
	CreatedAt  string `json:"createdAt"`
	EndsAt     string `json:"endsAt"`
	AcceptedAt string `json:"acceptedAt"`
	AcceptedBy string `json:"acceptedBy"`
	RevokedAt  string `json:"revokedAt"`
	Tenant     string `json:"tenant,omitempty"`
}

// Target is a table whose rows a link or an invitation opens.
type Target struct {
	Table string `json:"table"`
	Key   string `json:"key"`
	// UUID reports a key that is a UUID.
	UUID bool `json:"uuid,omitempty"`
	// Tenant, Version, DeletedAt and UpdatedAt are the columns the table
	// has of those it may have none of.
	Tenant    string `json:"tenant,omitempty"`
	Version   string `json:"version,omitempty"`
	DeletedAt string `json:"deletedAt,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
	// Audience is the column of the row's own audience, Everyone that of
	// the level everyone has, and Owner that of who owns the row.
	Audience string `json:"audience"`
	Everyone string `json:"everyone"`
	Owner    string `json:"owner"`
	// Public, Links and Inherits are what the table's @audience takes: a
	// row may be public, a link may open one, and one may take the audience
	// of the row it is under. Members is a table with public or links, where
	// ir.MembersPrincipal in a resolved column is everyone.
	Members  bool `json:"members,omitempty"`
	Public   bool `json:"public,omitempty"`
	Links    bool `json:"links,omitempty"`
	Inherits bool `json:"inherits,omitempty"`
	// Permission is the @audience's sharePermission.
	Permission string `json:"permission,omitempty"`
	// Levels are the table's levels, in order.
	Levels []Level `json:"levels"`
}

// Level is one level of a target: its name, the field a write names its own
// list by, that field's column, and the column of whom it resolves to.
type Level struct {
	Level    string `json:"level"`
	Field    string `json:"field"`
	Column   string `json:"column"`
	Resolved string `json:"resolved"`
}

// Mentions is what a @mentions table keeps: the sub-table of the people its
// rows' documents mention, whose rows with no removedAt are those they
// mention now, the type of those people, and the queue class whose messages
// name whom a write added.
type Mentions struct {
	Table   string          `json:"table"`
	Columns MentionsColumns `json:"columns"`
	People  string          `json:"people"`
	Queue   string          `json:"queue"`
}

// MentionsColumns are the sub-table's columns.
type MentionsColumns struct {
	Row         string `json:"row"`
	Person      string `json:"person"`
	MentionedAt string `json:"mentionedAt"`
	RemovedAt   string `json:"removedAt"`
	Tenant      string `json:"tenant,omitempty"`
}

// Invitation is the @invitations table with its targets by type, as an
// identity descriptor holds it for the store that claims them.
type Invitation struct {
	Table   string             `json:"table"`
	Columns InvitationsColumns `json:"columns"`
	Targets map[string]Target  `json:"targets"`
}
