// Package share is what a database's ORM says of its share links, its
// invitations and the people its documents mention (#1360, #1348): which
// tables hold them, which column plays which part, and which tables' rows
// they open. A generated ORM holds it as ShareTables.
package share

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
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
type Definition struct {
	Version int `json:"version"`
	// Links and Invitations are nil for a database without them.
	Links       *Links       `json:"links,omitempty"`
	Invitations *Invitations `json:"invitations,omitempty"`
	// Targets are the tables whose rows a link or an invitation opens, and
	// Mentions the @mentions tables, each by type.
	Targets  map[string]Target   `json:"targets,omitempty"`
	Mentions map[string]Mentions `json:"mentions,omitempty"`
}

// Links is the @shareLinks table. A link whose target's type is not in
// Targets opens nothing.
type Links struct {
	Type    string      `json:"type"`
	Table   string      `json:"table"`
	Columns LinkColumns `json:"columns"`
	Targets []string    `json:"targets"`
}

// LinkColumns are the columns of the @shareLinks table. Tenant is "" for a
// table of no tenant.
type LinkColumns struct {
	ID         string `json:"id"`
	TargetType string `json:"targetType"`
	TargetID   string `json:"targetId"`
	Level      string `json:"level"`
	EndsAt     string `json:"endsAt"`
	RevokedAt  string `json:"revokedAt"`
	TokenHash  string `json:"tokenHash"`
	CreatedBy  string `json:"createdBy"`
	CreatedAt  string `json:"createdAt"`
	Tenant     string `json:"tenant,omitempty"`
}

// Invitations is the @invitations table, and Targets the types an address
// may be invited to a row of.
type Invitations struct {
	Type    string            `json:"type"`
	Table   string            `json:"table"`
	Columns InvitationColumns `json:"columns"`
	Targets []string          `json:"targets"`
}

// InvitationColumns are the columns of the @invitations table.
type InvitationColumns struct {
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

// Invitation is the @invitations table with its targets by type, as an
// identity descriptor holds it for the store that claims them.
type Invitation struct {
	Table   string            `json:"table"`
	Columns InvitationColumns `json:"columns"`
	Targets map[string]Target `json:"targets"`
}

// Check refuses an empty name of a table or a column that must have one, and
// a name that holds a NUL, which no quoting carries. Its error begins with
// the member's path.
func (i Invitation) Check() error {
	data, err := json.Marshal(i)
	if err != nil {
		return err
	}
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	return checkNames("", value)
}

func checkNames(path string, value any) error {
	switch v := value.(type) {
	case string:
		if v == "" {
			return fmt.Errorf("%s is empty", path)
		}
		if strings.ContainsRune(v, 0) {
			return fmt.Errorf("%s holds a NUL", path)
		}
	case []any:
		for i, item := range v {
			if err := checkNames(fmt.Sprintf("%s.%d", path, i), item); err != nil {
				return err
			}
		}
	case map[string]any:
		for _, member := range slices.Sorted(maps.Keys(v)) {
			if err := checkNames(path+"."+member, v[member]); err != nil {
				return err
			}
		}
	case nil:
		return fmt.Errorf("%s is empty", path)
	}
	return nil
}

// Target is a table whose rows a link or an invitation opens. Tenant,
// Version, DeletedAt and UpdatedAt are "" for a table without the column.
type Target struct {
	Table      string  `json:"table"`
	Key        string  `json:"key"`
	UUID       bool    `json:"uuid,omitempty"`
	Tenant     string  `json:"tenant,omitempty"`
	Version    string  `json:"version,omitempty"`
	DeletedAt  string  `json:"deletedAt,omitempty"`
	UpdatedAt  string  `json:"updatedAt,omitempty"`
	Audience   string  `json:"audience"`
	Everyone   string  `json:"everyone"`
	Owner      string  `json:"owner"`
	Members    bool    `json:"members,omitempty"`
	Public     bool    `json:"public,omitempty"`
	Links      bool    `json:"links,omitempty"`
	Inherits   bool    `json:"inherits,omitempty"`
	Permission string  `json:"permission,omitempty"`
	Levels     []Level `json:"levels"`
}

// Level is one level of a target: the field a write names its own list by,
// that field's column, and the column of whom it resolves to.
type Level struct {
	Level    string `json:"level"`
	Field    string `json:"field"`
	Column   string `json:"column"`
	Resolved string `json:"resolved"`
}

// Mentions is the sub-table of the people the documents of a table's rows
// mention: those they mention now have no RemovedAt. Queue is the class
// whose messages name whom a write added.
type Mentions struct {
	Table   string         `json:"table"`
	Columns MentionColumns `json:"columns"`
	People  string         `json:"people"`
	Queue   string         `json:"queue"`
}

// MentionColumns are the sub-table's columns.
type MentionColumns struct {
	Row         string `json:"row"`
	Person      string `json:"person"`
	MentionedAt string `json:"mentionedAt"`
	RemovedAt   string `json:"removedAt"`
	Tenant      string `json:"tenant,omitempty"`
}

// MustParse reads the descriptor a generated ORM holds, and panics on one it
// cannot: a generator's mistake.
func MustParse(definition string) *Definition {
	d := &Definition{}
	if err := json.Unmarshal([]byte(definition), d); err != nil {
		panic(fmt.Sprintf("share: the generated descriptor: %v", err))
	}
	if d.Version != 1 {
		panic(fmt.Sprintf("share: the generated descriptor is version %d, and this runtime reads version 1", d.Version))
	}
	return d
}
