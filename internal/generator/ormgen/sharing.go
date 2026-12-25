package ormgen

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/identitydesc"
	"github.com/parable-work/superschematic/internal/generator/sharedesc"
	ir "github.com/parable-work/superschematic/ir"
)

// sharing.go of a generated ORM holds the database's Sharing (#1360, #1348):
// the schema runtime's sharing over the database or a transaction, which
// makes, lists and ends share links and invitations, says whom a document
// mentions, and reads another person as they would call. It is written for a
// database with share links, invitations or mentions, and for one whose
// everyone leaves somebody out: public rows, links or guests.

// SharingModel is what sharing.go is generated from.
type SharingModel struct {
	// People is where the database keeps who its people are, as the JSON
	// sharing.MustParsePeople reads; "" for a database with no User table.
	People string

	// Tables are the tables a link or an invitation opens, and those whose
	// documents mention people, sorted by type.
	Tables []SharedTable

	// UsesTypes reports a key of the types module's, which sharing.go
	// imports.
	UsesTypes bool
}

// SharedTable is one table sharing.go reads and shares rows of.
type SharedTable struct {
	Repository
	// Levels are the levels a link or an invitation shares a row at: the
	// field of the level's own list, as sharing.Change names it, and its Go
	// member. None for a table only mentions name.
	Levels []SharedLevel
}

// SharedLevel is the list of one level.
type SharedLevel struct {
	Field, GoField string
}

// sharingOf is the sharing model of schema, nil for a database whose rows
// open to nobody but the signed-in and that has no guests.
func sharingOf(schema *ir.Schema, repositories []Repository, access *AccessModel) (*SharingModel, error) {
	shared, err := sharedesc.Of(schema)
	if err != nil {
		return nil, err
	}
	people, err := peopleOf(schema)
	if err != nil {
		return nil, err
	}
	guests := people != nil && (people.Guest != "" || people.Members != nil && people.Members.Guest != "")
	if shared == nil && !guests && (access == nil || !access.Members) {
		return nil, nil
	}
	model := &SharingModel{}
	if people != nil {
		definition, err := json.Marshal(people)
		if err != nil {
			return nil, err
		}
		model.People = string(definition)
	}
	if shared == nil {
		return model, nil
	}
	for _, repo := range repositories {
		target, opens := shared.Targets[repo.TypeName]
		_, mentions := shared.Mentions[repo.TypeName]
		if !opens && !mentions {
			continue
		}
		table := SharedTable{Repository: repo}
		if opens {
			if repo.AudienceWrites == nil {
				return nil, fmt.Errorf("ormgen: %s, whose rows a share link or an invitation opens, has no writes of its audience", repo.TypeName)
			}
			for _, level := range target.Levels {
				table.Levels = append(table.Levels, SharedLevel{Field: level.Field, GoField: codegen.ToPascalCase(level.Field)})
			}
		}
		model.UsesTypes = true
		model.Tables = append(model.Tables, table)
	}
	slices.SortFunc(model.Tables, func(a, b SharedTable) int {
		if a.TypeName < b.TypeName {
			return -1
		}
		return 1
	})
	return model, nil
}

// peopleDef is sharing.People of the schema runtime.
type peopleDef struct {
	Table      string               `json:"table"`
	Key        string               `json:"key"`
	UUID       bool                 `json:"uuid,omitempty"`
	Guest      string               `json:"guest,omitempty"`
	Credential *peopleCredentialDef `json:"credential,omitempty"`
	Members    *peopleMembersDef    `json:"members,omitempty"`
}

type peopleCredentialDef struct {
	Table      string `json:"table"`
	User       string `json:"user"`
	DisabledAt string `json:"disabledAt"`
	PendingAt  string `json:"pendingAt"`
}

type peopleMembersDef struct {
	Table     string `json:"table"`
	Tenant    string `json:"tenant"`
	User      string `json:"user"`
	RevokedAt string `json:"revokedAt"`
	Guest     string `json:"guest,omitempty"`
}

// peopleOf reads the identity descriptor for the tables and columns that say
// who somebody is, nil for a schema with no User table.
func peopleOf(schema *ir.Schema) (*peopleDef, error) {
	if schema == nil || schema.UserTable() == nil {
		return nil, nil
	}
	// A schema that is not expanded, a unit test's, has no table the loader
	// adds, and no guests either.
	if schema.Types[ir.IdentitySessionTable] == nil {
		return nil, nil
	}
	d, ok, err := identitydesc.Describe(schema)
	if err != nil || !ok {
		return nil, err
	}
	people := &peopleDef{
		Table: d.User.Table, Key: d.User.Columns.Key, Guest: d.User.Columns.Guest,
		UUID: d.User.KeyScalar == "Identity.UUID" || d.User.KeyScalar == "Identity.UserID",
	}
	if c := d.Credential; c.Table != "" {
		people.Credential = &peopleCredentialDef{Table: c.Table, User: c.Columns.User, DisabledAt: c.Columns.DisabledAt, PendingAt: c.Columns.PendingAt}
	}
	if d.Tenancy != nil && d.Tenancy.Members != nil {
		m := d.Tenancy.Members
		people.Members = &peopleMembersDef{Table: m.Table, Tenant: m.Columns.Tenant, User: m.Columns.User, RevokedAt: m.Columns.RevokedAt, Guest: m.Columns.Guest}
	}
	return people, nil
}

// sharedRepositoryData is what the methods Sharing calls on one repository
// render from: Name the repository's type, and Bind how id, a key, binds to
// a statement; "" for one a SQLite repository binds.
type sharedRepositoryData struct {
	Table      SharedTable
	Name, Bind string
}

func sharedOn(table SharedTable, name, bind string) sharedRepositoryData {
	return sharedRepositoryData{Table: table, Name: name, Bind: bind}
}

// sharingMembersData is what the members both dialects' hosts have render
// from.
type sharingMembersData struct {
	Output *ORMOutput
	Host   string
}

func sharingMembers(output *ORMOutput, host string) sharingMembersData {
	return sharingMembersData{Output: output, Host: host}
}
