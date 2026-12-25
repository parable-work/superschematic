package tsgen

import (
	"encoding/json"

	"github.com/parable-work/superschematic/internal/generator/identitydesc"
	ir "github.com/parable-work/superschematic/ir"
)

// ormPeople is what the repositories read of a person who is not the caller
// (#1360): whether they may sign in, whether they are a member of the active
// tenant, and whether they are a guest. The notifier's readers, a feed's
// holder, whom an agent run acts for and the people a document mentions are
// held to it. It is a part of the identity descriptor, which the ORM does
// not carry.
type ormPeople struct {
	Table      string               `json:"table"`
	Key        string               `json:"key"`
	Guest      string               `json:"guest,omitempty"`
	Credential *ormPeopleCredential `json:"credential,omitempty"`
	Members    *ormPeopleMembers    `json:"members,omitempty"`
}

type ormPeopleCredential struct {
	Table      string `json:"table"`
	User       string `json:"user"`
	DisabledAt string `json:"disabledAt"`
	PendingAt  string `json:"pendingAt,omitempty"`
}

type ormPeopleMembers struct {
	Table     string `json:"table"`
	Tenant    string `json:"tenant"`
	User      string `json:"user"`
	RevokedAt string `json:"revokedAt,omitempty"`
	Guest     string `json:"guest,omitempty"`
}

// peopleJSON is the people of schema as orm.ts writes them, or "" for a
// database where nobody has to be told apart: one with no guests, no
// @audience that has public rows or links, and no mentions. A database that
// has one of them and no User table has none either, and its repositories
// then hold anyone but the caller as a guest.
func peopleJSON(schema *ir.Schema) (string, error) {
	desc, ok, err := identitydesc.Describe(schema)
	if err != nil || !ok {
		return "", err
	}
	people := ormPeople{Table: desc.User.Table, Key: desc.User.Columns.Key, Guest: desc.User.Columns.Guest}
	if desc.Credential.Table != "" {
		people.Credential = &ormPeopleCredential{
			Table: desc.Credential.Table, User: desc.Credential.Columns.User,
			DisabledAt: desc.Credential.Columns.DisabledAt, PendingAt: desc.Credential.Columns.PendingAt,
		}
	}
	guests := people.Guest != ""
	if desc.Tenancy != nil && desc.Tenancy.Members != nil {
		c := desc.Tenancy.Members.Columns
		people.Members = &ormPeopleMembers{Table: desc.Tenancy.Members.Table, Tenant: c.Tenant, User: c.User, RevokedAt: c.RevokedAt, Guest: c.Guest}
		guests = guests || c.Guest != ""
	}
	if !guests && !marksMembers(schema) && len(schema.MentionsTables()) == 0 {
		return "", nil
	}
	out, err := json.Marshal(people)
	return string(out), err
}

// marksMembers reports whether a table of schema has public rows or links.
func marksMembers(schema *ir.Schema) bool {
	for _, td := range schema.Types {
		if td != nil && td.Audience != nil && td.Audience.Members() {
			return true
		}
	}
	return false
}
