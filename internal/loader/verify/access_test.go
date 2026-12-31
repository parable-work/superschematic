package verify

import (
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/access"
	ir "github.com/parable-work/superschematic/ir"
)

// accessSchema is a DB schema of folders and documents that hold an
// audience (D156): a folder's owner is its owner field, and a document
// inherits its folder's audience, its owner createdBy. A note holds none.
// The input lists postgres alone.
func accessSchema() (*ir.Schema, Input) {
	schema := ir.NewSchema("docs-db", ir.SchemaKindDB)
	for name, sqlType := range map[string]string{"Identity.UUID": "UUID", "Temporal.DateTime": "TIMESTAMPTZ", "Crypto.SHA256": "TEXT"} {
		schema.Scalars[name] = &ir.ScalarDef{Name: name, TypeMappings: map[string]string{"sql": sqlType}}
	}
	id := func() *ir.FieldDef {
		return &ir.FieldDef{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true}
	}
	uuid := func(name string) *ir.FieldDef {
		return &ir.FieldDef{Name: name, TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true}
	}
	schema.Types["Folder"] = &ir.TypeDef{Name: "Folder", Role: ir.RoleDBTable, Audience: &ir.AudienceDef{Owner: "owner"}, Fields: []*ir.FieldDef{
		id(), uuid("owner"),
	}}
	schema.Types["Document"] = &ir.TypeDef{Name: "Document", Role: ir.RoleDBTable, Audience: &ir.AudienceDef{InheritFrom: "folder", Agents: ir.AgentsReadOnly}, Fields: []*ir.FieldDef{
		id(),
		{Name: "folder", TypeRef: ir.TypeRef{Name: "Folder"}, Relation: &ir.RelationDef{Type: "Folder", OnDelete: "SET NULL"}},
		uuid("createdBy"),
	}}
	schema.Types["Note"] = &ir.TypeDef{Name: "Note", Role: ir.RoleDBTable, Fields: []*ir.FieldDef{id(), uuid("author")}}
	return schema, Input{Dialects: []string{"postgres"}}
}

// checked is the access findings of schema once the expansion ran, as the
// loader runs them.
func checked(schema *ir.Schema, in Input) []string {
	access.Expand(schema)
	r := &Result{}
	checkAccess(schema, in, r)
	var out []string
	for _, err := range r.Errors {
		out = append(out, err.Error())
	}
	return out
}

func TestAudienceDeclarationsHoldToTheirTables(t *testing.T) {
	schema, in := accessSchema()
	if got := checked(schema, in); len(got) != 0 {
		t.Fatalf("a sound schema has findings: %v", got)
	}
	// On SQLite the TypeScript, Go and Rust repositories serve it (D182,
	// #611).
	for _, langs := range [][]string{{"typescript"}, {"go", "typescript"}, {"go"}, {"go", "typescript", "rust"}, {"rust"}} {
		if got := checked(schema, Input{Dialects: []string{"postgres", "sqlite"}, TypesLanguages: langs}); len(got) != 0 {
			t.Fatalf("a schema whose %v types read it on SQLite has findings: %v", langs, got)
		}
	}
	// The grants and the access log run on SQLite in TypeScript, Go and
	// Rust (#611).
	grants, _ := accessSchema()
	grants.Types["Folder"].Audience, grants.Types["Note"].Audience, grants.Types["Document"].Audience = nil, nil, nil
	grants.Types["Grant"] = &ir.TypeDef{Name: "Grant", Role: ir.RoleDBTable, AccessGrants: &ir.AccessGrantsDef{}}
	grants.Types["Log"] = &ir.TypeDef{Name: "Log", Role: ir.RoleDBTable, AccessLog: &ir.AccessLogDef{}}
	for _, langs := range [][]string{{"typescript"}, {"go", "typescript"}, {"go"}, {"rust"}} {
		if got := checked(grants, Input{Dialects: []string{"sqlite", "postgres"}, TypesLanguages: langs}); len(got) != 0 {
			t.Fatalf("grants and an access log read on SQLite by %v have findings: %v", langs, got)
		}
	}
	// On Postgres every language serves them (D180, D181).
	if got := checked(grants, Input{Dialects: []string{"postgres"}, TypesLanguages: []string{"go", "typescript", "rust"}}); len(got) != 0 {
		t.Fatalf("grants and an access log on Postgres have findings: %v", got)
	}
	for _, tc := range []struct {
		name string
		edit func(*ir.Schema, *Input)
		want string
	}{
		// Python's types have no repositories to keep the rows to it.
		{"the sqlite dialect with Python's types", func(_ *ir.Schema, in *Input) {
			in.Dialects, in.TypesLanguages = []string{"sqlite"}, []string{"python"}
		}, "on SQLite only the TypeScript, Go, Rust repositories serve @audience so far (D182)"},
		{"an owner that is no field", func(s *ir.Schema, _ *Input) { s.Types["Folder"].Audience.Owner = "keeper" }, "owner keeper is no field of Folder"},
		{"an owner that holds no id", func(s *ir.Schema, _ *Input) {
			s.Types["Folder"].Fields = append(s.Types["Folder"].Fields, &ir.FieldDef{Name: "label", TypeRef: ir.TypeRef{Name: "string"}})
			s.Types["Folder"].Audience.Owner = "label"
		}, "owner label is string"},
		{"no owner and no createdBy", func(s *ir.Schema, _ *Input) { s.Types["Note"].Audience = &ir.AudienceDef{} }, "its owner is createdBy, which Note does not declare"},
		{"inheritFrom that is no relation", func(s *ir.Schema, _ *Input) { s.Types["Document"].Audience.InheritFrom = "createdBy" }, "inheritFrom createdBy is no to-one relation"},
		{"inheritFrom a table with no audience", func(s *ir.Schema, _ *Input) { s.Types["Folder"].Audience = nil }, "which is no @audience table"},
		{"a queue that is no @queue class", func(s *ir.Schema, _ *Input) { s.Types["Document"].Audience.Queue = "Note" }, "queue names Note, which is no @queue class of docs-db"},
		{"a queue that declares fields", func(s *ir.Schema, _ *Input) {
			s.Types["Resolving"] = &ir.TypeDef{Name: "Resolving", Queue: &ir.QueueDef{}, Fields: []*ir.FieldDef{{Name: "folder", TypeRef: ir.TypeRef{Name: "string"}}}}
			s.Types["Document"].Audience.Queue = "Resolving"
		}, "queue names Resolving, which declares fields of its own"},
		{"a column the table declares", func(s *ir.Schema, _ *Input) {
			s.Types["Folder"].Fields = append(s.Types["Folder"].Fields, &ir.FieldDef{Name: ir.AudienceField, TypeRef: ir.TypeRef{Name: "string"}})
		}, "declares audience, a column @audience adds"},
		// Levels (#1324).
		{"a parent of other levels", func(s *ir.Schema, _ *Input) {
			s.Types["Folder"].Audience.Levels = []string{ir.LevelRead, ir.LevelEdit}
			s.Types["Document"].Audience.Levels = ir.AudienceLevels
		}, "whose @audience lists the levels read, edit, and this one lists the levels read, comment, edit"},
		{"a parent of no levels", func(s *ir.Schema, _ *Input) {
			s.Types["Document"].Audience.Levels = ir.AudienceLevels
		}, "whose @audience lists no levels, and this one lists the levels read, comment, edit"},
		{"a level's column the table declares", func(s *ir.Schema, _ *Input) {
			leveled(s)
			s.Types["Folder"].Fields = append(s.Types["Folder"].Fields, &ir.FieldDef{Name: ir.NamedField(ir.LevelEdit), TypeRef: ir.TypeRef{Name: "string"}})
		}, "declares audienceEdit, a column @audience adds"},
		{"an operation level of a behavior the table lacks", func(s *ir.Schema, _ *Input) {
			leveled(s)
			s.Types["Folder"].Audience.OperationLevels = map[string]string{"Revisions.propose": ir.LevelEdit}
		}, "operationLevels names Revisions.propose, and Folder composes no such behavior"},
		{"an operation level of no operation", func(s *ir.Schema, _ *Input) {
			leveled(s)
			s.Types["Folder"].Audience.OperationLevels = map[string]string{"Comments.shout": ir.LevelEdit}
		}, "operationLevels names Comments.shout, and Comments declares no operation shout"},
		{"an operation that writes at read", func(s *ir.Schema, _ *Input) {
			leveled(s)
			s.Types["Folder"].Audience.OperationLevels = map[string]string{"Comments.post": ir.LevelRead}
		}, "operationLevels gives Comments.post the level read, and it writes"},
		{"grants on the sqlite dialect with Python's types", func(s *ir.Schema, in *Input) {
			s.Types["Grant"] = &ir.TypeDef{Name: "Grant", Role: ir.RoleDBTable, AccessGrants: &ir.AccessGrantsDef{}}
			s.Types["Folder"].Audience, s.Types["Note"].Audience, s.Types["Document"].Audience = nil, nil, nil
			in.Dialects, in.TypesLanguages = []string{"postgres", "sqlite"}, []string{"go", "typescript", "rust", "python"}
		}, "@accessGrants on Grant: docs-db lists the sqlite dialect and enables the Python types, whose"},
		{"an access log on the sqlite dialect with Python's types", func(s *ir.Schema, in *Input) {
			s.Types["Log"] = &ir.TypeDef{Name: "Log", Role: ir.RoleDBTable, AccessLog: &ir.AccessLogDef{}}
			s.Types["Folder"].Audience, s.Types["Note"].Audience, s.Types["Document"].Audience = nil, nil, nil
			in.Dialects, in.TypesLanguages = []string{"sqlite"}, []string{"python"}
		}, "@accessLog on Log: docs-db lists the sqlite dialect and enables the Python types"},
		{"two grants tables", func(s *ir.Schema, _ *Input) {
			s.Types["GrantA"] = &ir.TypeDef{Name: "GrantA", Role: ir.RoleDBTable, AccessGrants: &ir.AccessGrantsDef{}}
			s.Types["GrantB"] = &ir.TypeDef{Name: "GrantB", Role: ir.RoleDBTable, AccessGrants: &ir.AccessGrantsDef{}}
		}, "@accessGrants marks GrantA and GrantB; a schema has one"},
		{"a log that declares a field", func(s *ir.Schema, _ *Input) {
			s.Types["Log"] = &ir.TypeDef{Name: "Log", Role: ir.RoleDBTable, AccessLog: &ir.AccessLogDef{}, Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
			}}
		}, "the class declares id, and the build fills its fields"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			schema, in := accessSchema()
			tc.edit(schema, &in)
			got := checked(schema, in)
			if !containsFinding(got, tc.want) {
				t.Errorf("findings %v hold no %q", got, tc.want)
			}
		})
	}
}

// leveled gives the schema's audiences every level, and Folder comments.
func leveled(s *ir.Schema) {
	s.Types["Folder"].Audience.Levels = ir.AudienceLevels
	s.Types["Document"].Audience.Levels = ir.AudienceLevels
	s.Types["Folder"].Behaviors = append(s.Types["Folder"].Behaviors, ir.BehaviorRef{Name: "Comments", Implements: true})
}

// TestAudienceLevelsExpansion: levels add the level everyone holds, read
// unless a write says otherwise, and each later level's named and resolved
// lists, with an index over each resolved one (#1324).
func TestAudienceLevelsExpansion(t *testing.T) {
	schema, in := accessSchema()
	leveled(schema)
	schema.Types["Folder"].Audience.SharePermission = "docs.share"
	schema.Types["Folder"].Audience.OperationLevels = map[string]string{"Comments.pin": ir.LevelEdit}
	if got := checked(schema, in); len(got) != 0 {
		t.Fatalf("a sound schema with levels has findings: %v", got)
	}
	for _, table := range []string{"Folder", "Document"} {
		td := schema.Types[table]
		for _, name := range []string{"audienceEveryone", "audienceComment", "effectiveComment", "audienceEdit", "effectiveEdit"} {
			if fd := fieldNamed(td, name); fd == nil || fd.Origin != ir.OriginAccess {
				t.Errorf("%s has no %s of the expansion's: %+v", table, name, fd)
			}
		}
		if fd := fieldNamed(td, ir.AudienceEveryoneField); fd == nil || fd.Default == nil || *fd.Default != ir.LevelRead {
			t.Errorf("%s.audienceEveryone does not default to read: %+v", table, fd)
		}
		for _, name := range []string{"effective_comment", "effective_edit"} {
			if !slices.ContainsFunc(td.Indexes, func(idx ir.IndexDef) bool { return idx.Name == name && idx.Method == ir.IndexMethodGIN }) {
				t.Errorf("%s has no GIN index %s: %+v", table, name, td.Indexes)
			}
		}
	}
	fields := len(schema.Types["Folder"].Fields)
	access.Expand(schema)
	if after := len(schema.Types["Folder"].Fields); after != fields {
		t.Errorf("a second expansion took Folder from %d fields to %d", fields, after)
	}
}

func containsFinding(findings []string, want string) bool {
	for _, f := range findings {
		if strings.Contains(f, want) {
			return true
		}
	}
	return false
}

// TestAudienceExpansionAddsItsColumns: the expansion adds the five
// columns, with the defaults the declaration gives, and fills an empty
// @accessGrants and @accessLog class (D156).
func TestAudienceExpansionAddsItsColumns(t *testing.T) {
	schema, _ := accessSchema()
	schema.Types["Grant"] = &ir.TypeDef{Name: "Grant", Role: ir.RoleDBTable, AccessGrants: &ir.AccessGrantsDef{}}
	schema.Types["Log"] = &ir.TypeDef{Name: "Log", Role: ir.RoleDBTable, AccessLog: &ir.AccessLogDef{}}
	access.Expand(schema)
	defaults := map[string]map[string]string{
		"Folder":   {ir.AudienceField: ir.AudienceEveryone, ir.AgentAccessField: ir.AgentsFollowRole},
		"Document": {ir.AudienceField: ir.AudienceInherit, ir.AgentAccessField: ir.AgentsReadOnly},
	}
	for table, want := range defaults {
		td := schema.Types[table]
		for _, name := range ir.AudienceFields {
			fd := fieldNamed(td, name)
			if fd == nil || fd.Origin != ir.OriginAccess {
				t.Fatalf("%s has no %s of the expansion's: %+v", table, name, fd)
			}
			if value, ok := want[name]; ok && (fd.Default == nil || *fd.Default != value) {
				t.Errorf("%s.%s defaults to %v, want %s", table, name, fd.Default, value)
			}
		}
	}
	for _, name := range []string{ir.AccessGrantHolderField, ir.AccessGrantRoleField, ir.AccessGrantTargetIDField, ir.AccessGrantEndsAtField, ir.AccessGrantTokenHashField} {
		if fieldNamed(schema.Types["Grant"], name) == nil {
			t.Errorf("Grant has no %s", name)
		}
	}
	for _, name := range []string{ir.AccessLogKindField, ir.AccessLogPrincipalField, ir.AccessLogActingForField, ir.AccessLogFieldField} {
		if fieldNamed(schema.Types["Log"], name) == nil {
			t.Errorf("Log has no %s", name)
		}
	}
	// The expansion is idempotent: a second run adds nothing.
	before, indexes := len(schema.Types["Folder"].Fields), len(schema.Types["Folder"].Indexes)
	access.Expand(schema)
	if after := len(schema.Types["Folder"].Fields); after != before {
		t.Errorf("a second expansion took Folder from %d fields to %d", before, after)
	}
	if after := len(schema.Types["Folder"].Indexes); after != indexes {
		t.Errorf("a second expansion took Folder from %d indexes to %d", indexes, after)
	}
	// Each @audience table has a GIN index over its effective audience.
	for _, table := range []string{"Folder", "Document"} {
		var found bool
		for _, idx := range schema.Types[table].Indexes {
			found = found || (idx.Name == access.AudienceIndexName && idx.Method == ir.IndexMethodGIN && idx.Origin == ir.OriginAccess &&
				len(idx.Keys) == 1 && idx.OverFields(ir.EffectiveAudienceField))
		}
		if !found {
			t.Errorf("%s has no GIN index over its effective audience: %+v", table, schema.Types[table].Indexes)
		}
	}
}

// TestAudienceQueueExpansion: the queue an @audience names that declares
// no fields gets the message's, one ready message per parent and table
// at a time, and the table that names it an index over its inheritFrom
// and its key (#734).
func TestAudienceQueueExpansion(t *testing.T) {
	schema, in := accessSchema()
	schema.Types["Resolving"] = &ir.TypeDef{Name: "Resolving", Queue: &ir.QueueDef{}}
	schema.Types["Document"].Audience.Queue = "Resolving"
	if got := checked(schema, in); len(got) != 0 {
		t.Fatalf("a sound schema has findings: %v", got)
	}
	q := schema.Types["Resolving"]
	if len(q.Fields) != 2 || q.Fields[0].Name != ir.AudienceResolveTableField || q.Fields[1].Name != ir.AudienceResolveParentField {
		t.Fatalf("the queue's fields are %+v", q.Fields)
	}
	if strings.Join(q.Queue.Keys, ",") != "childTable,parentKey" || q.Queue.OnDuplicate != ir.QueueOnDuplicateSkip || !q.Queue.Serialize {
		t.Errorf("the queue is %+v", q.Queue)
	}
	var parent bool
	for _, idx := range schema.Types["Document"].Indexes {
		parent = parent || (idx.Name == access.AudienceParentIndexName && strings.Join(idx.Reads(), ",") == "folder,id")
	}
	if !parent {
		t.Errorf("Document has no index over its folder and its key: %+v", schema.Types["Document"].Indexes)
	}
	// On SQLite and D1 too, in every language that serves @audience there
	// (#734): the cascade enqueues on SQLite as on Postgres, and the worker
	// resolves a batch a statement, which D1 runs without a transaction.
	for _, dialects := range [][]string{{"postgres", "sqlite"}, {"sqlite"}, {"sqlite", "postgres"}} {
		for _, langs := range [][]string{{"typescript"}, {"go"}, {"rust"}, {"go", "typescript", "rust"}} {
			schema, _ := accessSchema()
			schema.Types["Resolving"] = &ir.TypeDef{Name: "Resolving", Queue: &ir.QueueDef{}}
			schema.Types["Document"].Audience.Queue = "Resolving"
			if got := checked(schema, Input{Dialects: dialects, TypesLanguages: langs}); len(got) != 0 {
				t.Errorf("a queue on %v read by %v has findings: %v", dialects, langs, got)
			}
		}
	}
}

// TestTeamMembersRelationExpansion: fillTeamMembers makes team a required
// to-one relation to the @team table with ON DELETE CASCADE and SQL column
// "team", and ExpandExternal wires the same relation so @source(TeamMember)
// views accept teamId (#809).
func TestTeamMembersRelationExpansion(t *testing.T) {
	schema, in := accessSchema()
	schema.Types["Team"] = &ir.TypeDef{
		Name: "Team",
		Role: ir.RoleDBTable,
		Team: &ir.TeamDef{},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
			{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	schema.Types["TeamMember"] = &ir.TypeDef{
		Name:        "TeamMember",
		Role:        ir.RoleDBTable,
		TeamMembers: &ir.TeamMembersDef{},
	}
	if got := checked(schema, in); len(got) != 0 {
		t.Fatalf("a sound @team/@teamMembers schema has findings: %v", got)
	}
	teamField := fieldNamed(schema.Types["TeamMember"], ir.TeamMemberTeamField)
	if teamField == nil || teamField.Relation == nil {
		t.Fatalf("TeamMember.team is not a relation: %+v", teamField)
	}
	if teamField.TypeRef.Name != "Team" || teamField.Relation.Type != "Team" || teamField.Relation.OnDelete != "CASCADE" || teamField.SQLName != "team" || !teamField.Required {
		t.Errorf("TeamMember.team = %+v, want required CASCADE relation to Team with SQLName=team", teamField)
	}

	// ExpandExternal with the loaded DB wires TeamMember.team as a relation and
	// lets @source(TeamMember) views expose teamId.
	externals := map[string]*ir.TypeDef{
		"docs-db.TeamMember": {Name: "TeamMember", TeamMembers: &ir.TeamMembersDef{}},
	}
	access.ExpandExternal(externals, schema)
	extTeam := fieldNamed(externals["docs-db.TeamMember"], ir.TeamMemberTeamField)
	if extTeam == nil || extTeam.Relation == nil || extTeam.Relation.Type != "Team" || extTeam.SQLName != "team" {
		t.Fatalf("external TeamMember.team = %+v, want relation to Team", extTeam)
	}
	if _, ok := ir.RelationKey(externals["docs-db.TeamMember"], &ir.FieldDef{Name: "teamId", TypeRef: ir.TypeRef{Name: "Identity.UUID"}}); !ok {
		t.Errorf("ir.RelationKey did not recognize teamId on expanded external TeamMember")
	}
}
