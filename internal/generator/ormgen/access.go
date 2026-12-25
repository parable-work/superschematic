package ormgen

import (
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// The Go ORM's per-record access (D156, D180): access.go holds the caller
// an operation's reads and writes keep to, the conditions that keep them
// to it, and the grants and the access log of the database. It is written
// for a database with an @audience table or an @accessGrants table, and
// for one with an @accessLog table, which a reveal records in. Every
// repository of such a database keeps its reads to the caller: an
// @audience table's to the rows whose audience holds them, and any
// table's, for a party or an agent run that calls through grants, to the
// rows one of its grants reaches.

// accessChoice reports whether field is one of the string fields @audience
// adds a table with a default (D156): audience, agentAccess and
// effectiveAgents, each one of a few values the table's trigger checks or
// sets, "" never among them. A create that leaves one at its Go zero value
// takes its default, as it takes an enum's (Field.EnumDefault), so a
// struct literal that names neither audience nor agentAccess inserts the
// table's, as a create through the API, whose body takes the schema's
// defaults, does.
func accessChoice(field *ir.FieldDef) bool {
	return field.Origin == ir.OriginAccess && field.TypeRef.Name == "string" && !field.TypeRef.IsArray && !field.TypeRef.IsMap
}

// AccessModel is what access.go is generated from.
type AccessModel struct {
	// Tables are the database's tables, by type, sorted: each one's
	// audience, key and relations, which the conditions of a caller's
	// reads and a grant's paths read.
	Tables []AccessTable

	// Grants is the @accessGrants table's type, and Roles the UserRole
	// table's, whose rows a grant's role names; empty without grants.
	Grants string
	Roles  string

	// Log is the @accessLog table's type; empty without one.
	Log        string
	LogChained bool

	// Held reports whether the repositories keep their reads to a caller:
	// a database with an @audience table or grants. A database with an
	// access log alone has only its log.
	Held bool

	// Resolves are the tables whose @audience names a queue (#734), by
	// type, sorted, each with the statement that resolves a batch of its
	// rows that inherit from one parent: audience_resolve.go's
	// ResolveAudience runs it.
	Resolves []AudienceResolve

	// Levels reports whether a table's @audience lists levels (#1324), and
	// Parents whether a table's rows inherit an audience from another's: a
	// write then answers which level it lacks, and holds the row it goes
	// under to the caller. SharePermission is a table whose @audience names
	// the permission that shares its rows.
	Levels, Parents, SharePermission bool

	// Members reports whether a table's rows may be public or be opened by
	// a share link, so that everyone is share.MembersPrincipal on it (#1360).
	Members bool

	// Teams and SQLiteTeams are the statement that reads the teams ids are
	// members of, through every nesting, over the @teamMembers table (#735,
	// sqlutil.TeamsSQL), on Postgres and on SQLite; empty for a database
	// with no teams. teams.go runs them. TeamsTenantScoped is whether the
	// table is a tenant's (#923), whose statements take the tenant as their
	// second parameter (sqlutil.TenantTeamsSQL).
	Teams, SQLiteTeams string
	TeamsTenantScoped  bool
}

// AudienceResolve is a table whose @audience names a queue, by its type,
// and its resolve statement on Postgres and on SQLite
// (sqlutil.AudienceModel's Resolve and SQLiteResolve).
type AudienceResolve struct {
	Type, Statement, SQLiteStatement string
}

// AccessTable is one table as access reads it.
type AccessTable struct {
	// Type is the table's type, and Repository the Go member of its
	// repository's getter (Get<Repository>Repository).
	Type string

	// Effective and Agents are an @audience table's resolved columns,
	// qualified by its table; empty for a table no audience holds. Probe,
	// on a projection of one, holds the view to the source's rows of the
	// WHERE %s.
	Effective, Agents, Probe string

	// Public and Links are what the table's @audience takes (#1360): a
	// null resolved column is then the public, and a share link may open a
	// row. Members is a table with either, where share.MembersPrincipal
	// among a resolved column's ids is everyone.
	Members, Public, Links bool

	// Levels are the levels a table's @audience lists (#1324), in order,
	// each with its resolved column, and Sharing who may change whom a row
	// is shared with; none for a table with no levels.
	Levels  []sqlutil.AudienceLevel
	Sharing *sqlutil.AudienceSharing

	// Key is the table's key column, qualified, and KeyKind how a grant's
	// target id binds to it: uuid, text or int. KeyGo is the key's member
	// of the table's filter, and KeyFilter its filter type, which a read of
	// a grant's target by its key names; empty KeyGo for a table whose key
	// no grant targets (not a UUID).
	Key       string
	KeyKind   string
	KeyGo     string
	KeyFilter string

	// Steps are the table's relations a path steps through: each to-one
	// relation and each one-to-many one, by name.
	Steps []AccessStep
}

// AccessStep is one relation a path steps through (D108, D156): Name its
// member, Target the table it reaches, Probe the condition that keeps this
// table's rows whose relation reaches a row of Target of the WHERE %s,
// and Live the target's live condition, empty for a target with no
// deletedAt.
type AccessStep struct {
	Name, Target, Probe, Live string
}

// accessOf is the access model of schema's tables, nil for a database
// with no @audience table, no @accessGrants table and no @accessLog.
func accessOf(schema *ir.Schema, tables []sqlutil.TableModel, repositories []Repository, projections []ProjectionRepository) (*AccessModel, error) {
	grants, log, members := schema.AccessGrantsTable(), schema.AccessLogTable(), schema.TeamMembersTable()
	audiences := schema.AudienceTables()
	if grants == nil && log == nil && members == nil && len(audiences) == 0 {
		return nil, nil
	}
	model := &AccessModel{Held: grants != nil || len(audiences) > 0}
	if grants != nil {
		model.Grants = grants.Name
		role := schema.UserRoleTable()
		if role == nil {
			return nil, fmt.Errorf("ormgen: %s is @accessGrants, and the database has no UserRole table whose rows a grant's role names (D156)", grants.Name)
		}
		model.Roles = role.Name
	}
	if log != nil {
		model.Log = log.Name
		model.LogChained = log.AccessLog != nil && log.AccessLog.Chained
	}
	if members != nil {
		for i := range tables {
			if tables[i].Type != members.Name {
				continue
			}
			postgres, sqlite := sqlutil.TeamsSQL, sqlutil.SQLiteTeamsSQL
			if model.TeamsTenantScoped = tables[i].TenantScoped && schema.HasTenancy(); model.TeamsTenantScoped {
				postgres, sqlite = sqlutil.TenantTeamsSQL, sqlutil.TenantSQLiteTeamsSQL
			}
			var err error
			if model.Teams, err = postgres(tables[i]); err != nil {
				return nil, err
			}
			if model.SQLiteTeams, err = sqlite(tables[i]); err != nil {
				return nil, err
			}
		}
	}
	served := map[string]bool{}
	for _, repo := range repositories {
		served[repo.TypeName] = true
	}
	byType := make(map[string]*sqlutil.TableModel, len(tables))
	for i := range tables {
		byType[tables[i].Type] = &tables[i]
	}
	for i := range tables {
		table := &tables[i]
		if !served[table.Type] {
			continue
		}
		key := table.KeyColumn()
		if key == nil {
			continue
		}
		at := AccessTable{Type: table.Type, Key: key.Qualified}
		switch key.Filter {
		case sqlutil.FilterUUID:
			at.KeyKind, at.KeyGo, at.KeyFilter = "uuid", codegen.ToPascalCase(key.Field), "UUIDFilter"
		case sqlutil.FilterInt:
			at.KeyKind = "int"
		default:
			at.KeyKind = "text"
		}
		if table.Audience != nil {
			at.Effective, at.Agents = table.Audience.Effective, table.Audience.Agents
			at.Levels, at.Sharing = table.Audience.Levels, table.Audience.Sharing
			at.Members, at.Public, at.Links = table.Audience.Members, table.Audience.Public, table.Audience.Links
			model.Members = model.Members || at.Members
			model.Levels = model.Levels || len(at.Levels) > 0
			model.Parents = model.Parents || table.Audience.Parent != nil
			model.SharePermission = model.SharePermission || at.Sharing != nil && at.Sharing.Permission != ""
			if table.Audience.Resolve != "" {
				model.Resolves = append(model.Resolves, AudienceResolve{Type: table.Type, Statement: table.Audience.Resolve, SQLiteStatement: table.Audience.SQLiteResolve})
			}
		}
		for _, rel := range table.ToOne {
			if !served[rel.Target] {
				continue
			}
			at.Steps = append(at.Steps, AccessStep{Name: rel.Field, Target: rel.Target, Probe: rel.Probe, Live: rel.TargetLive})
		}
		for _, rel := range table.ToMany {
			source := byType[rel.Source]
			if source == nil || !served[rel.Source] {
				continue
			}
			at.Steps = append(at.Steps, AccessStep{Name: rel.Name, Target: rel.Source, Probe: ToManyProbe(table, source, rel), Live: sourceLive(source)})
		}
		model.Tables = append(model.Tables, at)
	}
	// A projection keyed by its source's key reads as its source's rows
	// the caller sees (D156); a party or an agent run reaches its rows
	// only where its role names the projection.
	for _, p := range projections {
		at := AccessTable{Type: p.TypeName, Key: p.QualifiedKey, KeyKind: "text"}
		if p.Key.IsUUIDScalar {
			at.KeyKind = "uuid"
		}
		if p.Audience != nil {
			at.Effective, at.Agents, at.Probe = p.Audience.Effective, p.Audience.Agents, p.Audience.Probe
			at.Members, at.Public, at.Links = p.Audience.Members, p.Audience.Public, p.Audience.Links
		}
		model.Tables = append(model.Tables, at)
	}
	slices.SortFunc(model.Tables, func(a, b AccessTable) int { return strings.Compare(a.Type, b.Type) })
	slices.SortFunc(model.Resolves, func(a, b AudienceResolve) int { return strings.Compare(a.Type, b.Type) })
	return model, nil
}

// ToManyProbe is the condition of a filter through a one-to-many or
// many-to-many relation of table (D156, D180, D107): the table's key in the
// foreign keys of the rows of the relation's source of the WHERE %s, or in
// the join table's owner column joined to the target.
func ToManyProbe(table, source *sqlutil.TableModel, rel sqlutil.ToMany) string {
	if rel.Join != nil {
		return rel.Join.Probe
	}
	return sqlutil.Qualify(table.Name, table.Key) + " IN (SELECT " + sqlutil.Qualify(source.Name, rel.Column) + " FROM " + source.Quoted + "%s)"
}

// sourceLive is the live condition of a soft-deletable table, empty for
// any other.
func sourceLive(table *sqlutil.TableModel) string {
	if !table.SoftDelete {
		return ""
	}
	return table.Quoted + "." + table.AuditQuoted(sqlutil.AuditDeletedAt) + " IS NULL"
}

// RequiresSchemaRuntime reports whether go.mod requires the schema
// runtime: for its fieldcrypt package, which seals and opens a schema's
// Encrypted<T> fields (D85), or its access package, which holds the
// principal a database with per-record access keeps its reads to (D180).
func (o *ORMOutput) RequiresSchemaRuntime() bool {
	return o.HasEncryptedFields || o.Access != nil || o.RowFeatures != nil || o.CrossTables != nil || o.Notifications != nil || len(o.AuditChains) > 0 || o.Share != "" || o.Sharing != nil
}

// IDList is a table's list of ids a row rule may name (#735): its field,
// its Go name and its column qualified by the table. The filter keeps the
// rows whose list holds an id by $n = ANY(column) on Postgres and an EXISTS
// over json_each on SQLite, where the list is a JSON array of the ids'
// text.
type IDList struct {
	Field     string
	GoField   string
	Qualified string
}

// PostgresHolds is the condition of the rows whose list holds the
// parameter $%d.
func (l IDList) PostgresHolds() string {
	return "$%d = ANY(" + l.Qualified + ")"
}

// SQLiteHolds is the condition of the rows whose list holds the parameter
// ?%d.
func (l IDList) SQLiteHolds() string {
	return "EXISTS (SELECT 1 FROM json_each(" + l.Qualified + ") WHERE json_each.value = ?%d)"
}

// attachManyRelations gives each repository the one-to-many relations its
// filter reaches through (D108, D180), each named as a read includes it
// (sqlutil.ToMany), then suffix (go.orm_relation_filter_suffix, D163).
// A relation whose source has no repository is left out.
func attachManyRelations(repositories []Repository, tables []sqlutil.TableModel, suffix string) {
	byType := make(map[string]*sqlutil.TableModel, len(tables))
	for i := range tables {
		byType[tables[i].Type] = &tables[i]
	}
	served := map[string]bool{}
	for _, repo := range repositories {
		served[repo.TypeName] = true
	}
	for i := range repositories {
		repo := &repositories[i]
		table := byType[repo.TypeName]
		if table == nil {
			continue
		}
		for _, rel := range table.ToMany {
			source := byType[rel.Source]
			if source == nil || !served[rel.Source] {
				continue
			}
			repo.ManyRelations = append(repo.ManyRelations, ManyRelation{
				ToMany:     rel,
				GoField:    codegen.ToPascalCase(rel.Name) + suffix,
				Probe:      ToManyProbe(table, source, rel),
				SourceLive: sourceLive(source),
			})
		}
	}
}

// HeldByAccess reports whether the database's repositories keep their
// reads to the caller of the operation (D156, D180): it has an @audience
// table or grants.
func (o *ORMOutput) HeldByAccess() bool {
	return o.Access != nil && o.Access.Held
}

// HasSQLiteAccess reports whether access_sqlite.go is written: a database
// whose repositories keep to a caller (HeldByAccess) and that lists the
// sqlite dialect, whose repositories on SQLite keep to the caller in
// SQLite's words (D182, #611).
func (o *ORMOutput) HasSQLiteAccess() bool {
	return o.HeldByAccess() && o.HasSQLiteRepositories()
}

// SQLiteAudienceContains and SQLiteAudiencePlaceholder are how a read on
// SQLite asks whether an effective audience holds one of a caller's ids,
// and a parameter of one (sqlutil, D182): the TypeScript repositories' and
// the Go ones' on SQLite alike.
func (o *ORMOutput) SQLiteAudienceContains() string    { return sqlutil.SQLiteAudienceContains }
func (o *ORMOutput) SQLiteAudiencePlaceholder() string { return sqlutil.SQLiteAudiencePlaceholder }

// AudienceWrites is what holds a write of an @audience table's rows beside
// each row's own audience: the row it inherits through, and on a table with
// levels (#1324) who changes whom it is shared with.
type AudienceWrites struct {
	// Levels reports whether the table's @audience lists levels.
	Levels bool

	// Parent is the relation the audience is inherited through; nil
	// without one.
	Parent *AudienceParentWrite

	// Shared are the members that say whom a row is shared with, and
	// SharedBy who changes them, as the refusal of another caller words it;
	// none on a table with no levels.
	Shared   []AudienceMember
	SharedBy string

	// Permission is the permission that lets another caller than a row's
	// owner share it; "" for none.
	Permission string
}

// AudienceParentWrite is the relation an audience is inherited through as
// a write names it, and the type whose row the caller must be able to
// write.
type AudienceParentWrite struct {
	AudienceMember
	Type string
}

// AudienceMember is a member a write names: its name in a write (folderId),
// its column as the database names it and qualified by the table, and the
// field or the to-one relation that holds it.
type AudienceMember struct {
	Member, Column, Qualified string
	Field                     *Field
	Relationship              *Relationship
}

// attachAudiences gives each repository of an @audience table with a parent
// or levels what holds its writes (AudienceWrites), and marks each table
// another inherits an audience from (AudienceParent).
func attachAudiences(repositories []Repository) error {
	parents := map[string]bool{}
	for i := range repositories {
		repo := &repositories[i]
		model := repo.Table.Audience
		if model == nil || model.Parent == nil && len(model.Levels) == 0 {
			continue
		}
		writes := &AudienceWrites{Levels: len(model.Levels) > 0}
		if model.Parent != nil {
			member, err := repo.audienceMember(model.Parent.Member)
			if err != nil {
				return err
			}
			if member.Relationship == nil {
				return fmt.Errorf("ormgen: %s inherits its audience through %s, which is no relation", repo.TypeName, model.Parent.Field)
			}
			writes.Parent = &AudienceParentWrite{AudienceMember: member, Type: model.Parent.Type}
			parents[model.Parent.Type] = true
		}
		if model.Sharing != nil {
			for _, name := range model.Sharing.Members {
				member, err := repo.audienceMember(name)
				if err != nil {
					return err
				}
				writes.Shared = append(writes.Shared, member)
			}
			writes.SharedBy, writes.Permission = "its owner", model.Sharing.Permission
			if model.Sharing.Permission != "" {
				writes.SharedBy += ", or a caller with permission " + model.Sharing.Permission + ","
			}
		}
		repo.AudienceWrites = writes
	}
	for i := range repositories {
		repositories[i].AudienceParent = parents[repositories[i].TypeName]
	}
	return nil
}

// audienceMember is the member of a write of the repository's table named
// name, a field or a to-one relation's key (folderId).
func (r *Repository) audienceMember(name string) (AudienceMember, error) {
	for i := range r.Fields {
		if f := &r.Fields[i]; f.Name == name {
			return AudienceMember{Member: name, Column: f.DBName, Qualified: sqlutil.Qualify(r.TableName, f.DBName), Field: f}, nil
		}
	}
	for i := range r.Relationships {
		if rel := &r.Relationships[i]; !rel.IsArray && rel.FieldName+"Id" == name {
			return AudienceMember{Member: name, Column: rel.DBColumnName, Qualified: sqlutil.Qualify(r.TableName, rel.DBColumnName), Relationship: rel}, nil
		}
	}
	return AudienceMember{}, fmt.Errorf("ormgen: the @audience of %s names %s, which its repository writes no member of", r.TypeName, name)
}

// GoField is the member of the table's <Type>Update that sets the member.
func (m AudienceMember) GoField() string {
	if m.Relationship != nil {
		return codegen.ToPascalCase(m.Relationship.FieldName) + "ID"
	}
	return codegen.ToPascalCase(m.Field.Name)
}

// Nullable reports whether an update may clear the member (<GoField>SetNull).
func (m AudienceMember) Nullable() bool {
	if m.Relationship != nil {
		return !m.Relationship.IsRequired
	}
	return !m.Field.IsRequired
}

// IDList reports whether an update may add to the member and take from it
// (<GoField>Add, <GoField>Remove).
func (m AudienceMember) IDList() bool { return m.Field != nil && m.Field.IsIDList }

// HasAudienceLevels reports whether a table's @audience lists levels
// (#1324).
func (o *ORMOutput) HasAudienceLevels() bool { return o.Access != nil && o.Access.Levels }

// HasAudienceParents reports whether a table's rows inherit an audience
// from another row, which a write that names it needs its caller to be able
// to write.
func (o *ORMOutput) HasAudienceParents() bool { return o.Access != nil && o.Access.Parents }

// HoldsRows reports whether the repository asks of one row, by its key,
// whether conditions keep it (rowHolds): a table whose rows others inherit
// from, and one whose own writes ask more than their row's audience.
func (r Repository) HoldsRows() bool { return r.AudienceWrites != nil || r.AudienceParent }

// HasLevels reports whether the table's @audience lists levels (#1324).
func (r Repository) HasLevels() bool { return r.AudienceWrites != nil && r.AudienceWrites.Levels }

// NamesMembers reports whether a write of the table could name the members'
// id among whom a row is shared with (#1360), which the repository refuses
// before the database does: a table with public rows or share links.
func (r Repository) NamesMembers() bool {
	return r.AudienceWrites != nil && r.Table.Audience.Members && len(r.MembersFieldList()) > 0
}

// MembersField is a member of a write that holds principals, and the fields
// of a create and an update that give it.
type MembersField struct {
	Member string
	Fields []string
}

// MembersFieldList are the table's: the lists of the levels, and the owner
// where a write names it.
func (r Repository) MembersFieldList() []MembersField {
	var out []MembersField
	for _, m := range r.AudienceWrites.Shared {
		var fields []string
		switch {
		case m.Relationship != nil:
			fields = []string{codegen.ToPascalCase(m.Relationship.FieldName), m.GoField()}
		case m.IDList():
			fields = []string{m.GoField(), m.GoField() + "Add"}
		case m.Field.IsUUIDScalar:
			fields = []string{m.GoField()}
		default:
			continue
		}
		out = append(out, MembersField{Member: m.Member, Fields: fields})
	}
	return out
}

// MembersFields is the variable that holds the table's MembersFieldList.
func (r Repository) MembersFields() string { return codegen.LowerFirst(r.TypeName) + "MembersFields" }

// AudienceProposes reports whether op, an operation of use, proposes a
// change of the row's fields, which its approval writes: Revisions'
// propose, on a table whose audience asks more of an update than its row's.
func (r Repository) AudienceProposes(use RepositoryUse, op RepositoryOperation) bool {
	return r.AudienceWrites != nil && use.Behavior == "Revisions" && op.Name == "propose"
}

// HasAudienceProposals reports whether an operation of the table proposes
// such a change.
func (r Repository) HasAudienceProposals() bool {
	return slices.ContainsFunc(r.Uses, func(use RepositoryUse) bool {
		return slices.ContainsFunc(use.Operations, func(op RepositoryOperation) bool { return r.AudienceProposes(use, op) })
	})
}
