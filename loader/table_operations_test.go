package loader

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

const trackerAPI = "fixture-tracker-api"

// loadTracker loads fixture-tracker-api and its database.
func loadTracker(t *testing.T) (api, db *ir.Schema) {
	t.Helper()
	services := filepath.Join("..", "internal", "loader", "tsreader", "testdata", "services")
	api, err := LoadService(filepath.Join(services, trackerAPI))
	if err != nil {
		t.Fatalf("LoadService(%s): %v", trackerAPI, err)
	}
	db, err = LoadService(filepath.Join(services, "fixture-tracker-db"))
	if err != nil {
		t.Fatalf("LoadService(fixture-tracker-db): %v", err)
	}
	return api, db
}

func trackerOperation(t *testing.T, schema *ir.Schema, name string) *ir.FieldDef {
	t.Helper()
	for _, set := range schema.OperationSets {
		for _, op := range set.Operations {
			if op.Name == name {
				return op
			}
		}
	}
	t.Fatalf("no operation %s", name)
	return nil
}

// TestTableOperationsAreFilledFromTheirDeclarations: the loader decides
// what each @tableOperation does from its HTTP method and shape, finds its
// table from its views, and reads its path's parameters as the key and the
// row's parents (D106); an operation without the decorator has none.
func TestTableOperationsAreFilledFromTheirDeclarations(t *testing.T) {
	api, _ := loadTracker(t)
	const db = "fixture-tracker-db"
	team := []ir.TableOperationParent{{Param: "teamId", Relation: "team"}}
	issue := []ir.TableOperationParent{{Param: "issueId", Relation: "issue"}}
	want := map[string]*ir.TableOperation{
		"listTeams":        {Kind: "list", Database: db, Type: "Team"},
		"getTeam":          {Kind: "read", Database: db, Type: "Team", Key: "id"},
		"createTeam":       {Kind: "create", Database: db, Type: "Team", Input: "input"},
		"summarizeTeam":    nil,
		"listMembers":      {Kind: "list", Database: db, Type: "Member"},
		"createMember":     {Kind: "create", Database: db, Type: "Member", Input: "input"},
		"getLabel":         {Kind: "read", Database: db, Type: "Label", Key: "id"},
		"createLabel":      {Kind: "create", Database: db, Type: "Label", Input: "input"},
		"mergeLabel":       {Kind: "merge", Database: db, Type: "Label", Key: "id"},
		"listIssues":       {Kind: "list", Database: db, Type: "Issue", Parents: team},
		"getIssue":         {Kind: "read", Database: db, Type: "Issue", Key: "id"},
		"getIssueForGuest": {Kind: "read", Database: db, Type: "Issue", Key: "id"},
		"createIssue":      {Kind: "create", Database: db, Type: "Issue", Parents: team, Input: "input"},
		"updateIssue":      {Kind: "update", Database: db, Type: "Issue", Key: "id", Input: "input"},
		"deleteIssue":      {Kind: "delete", Database: db, Type: "Issue", Key: "id"},
		"listComments":     {Kind: "list", Database: db, Type: "Comment", Parents: issue},
		"createComment":    {Kind: "create", Database: db, Type: "Comment", Parents: issue, Input: "input"},
		"deleteComment":    {Kind: "delete", Database: db, Type: "Comment", Key: "id", Parents: issue},
		// A row rule is kept as the decorator says it (D108).
		"listNotes":  {Kind: "list", Database: db, Type: "Note", By: []string{"owner", "sharedWith"}, OverridePermission: "notes.admin"},
		"getNote":    {Kind: "read", Database: db, Type: "Note", Key: "id", By: []string{"owner", "sharedWith"}, OverridePermission: "notes.admin"},
		"createNote": {Kind: "create", Database: db, Type: "Note", Parents: issue, Input: "input", By: []string{"owner"}},
		"updateNote": {Kind: "update", Database: db, Type: "Note", Key: "id", Input: "input", By: []string{"owner"}},
		"deleteNote": {Kind: "delete", Database: db, Type: "Note", Key: "id", By: []string{"createdBy"}, OverridePermission: "notes.admin"},
		// A rule may name a list of ids, on the row or at a path's end (#735).
		"listWatchedIssues":   {Kind: "list", Database: db, Type: "Issue", By: []string{"watchers"}},
		"getWatchedIssue":     {Kind: "read", Database: db, Type: "Issue", Key: "id", By: []string{"watchers"}},
		"createWatchedIssue":  {Kind: "create", Database: db, Type: "Issue", Parents: team, Input: "input", By: []string{"watchers"}},
		"updateWatchedIssue":  {Kind: "update", Database: db, Type: "Issue", Key: "id", Input: "input", By: []string{"watchers"}},
		"listWatchedComments": {Kind: "list", Database: db, Type: "Comment", By: []string{"issue.watchers"}},
		// Member-list add and remove (#814): both of: "caller" and {member}.
		"watchIssue":         {Kind: "add", Database: db, Type: "Issue", Key: "id", Member: "watchers", Of: "caller"},
		"unwatchIssue":       {Kind: "remove", Database: db, Type: "Issue", Key: "id", Member: "watchers", Of: "caller"},
		"addIssueWatcher":    {Kind: "add", Database: db, Type: "Issue", Key: "id", Member: "watchers", Max: 5, By: []string{"watchers"}, OverridePermission: "issues.write"},
		"removeIssueWatcher": {Kind: "remove", Database: db, Type: "Issue", Key: "id", Member: "watchers", By: []string{"watchers"}, OverridePermission: "issues.write"},
	}
	seen := 0
	for _, set := range api.OperationSets {
		for _, op := range set.Operations {
			expected, ok := want[op.Name]
			if !ok {
				t.Errorf("%s.%s: an operation the test does not expect", set.Name, op.Name)
				continue
			}
			seen++
			if !reflect.DeepEqual(op.TableOperation, expected) {
				t.Errorf("%s.%s: tableOperation %+v, want %+v", set.Name, op.Name, op.TableOperation, expected)
			}
		}
	}
	if seen != len(want) {
		t.Errorf("%d operations, want %d", seen, len(want))
	}

	// The list's filter is held to the view's columns, each with its kind.
	filter := trackerOperation(t, api, "listIssues").Filter
	if filter == nil || filter.Argument != "filter" {
		t.Fatalf("listIssues filter = %+v", filter)
	}
	kinds := map[string]string{}
	for _, field := range filter.Fields {
		kinds[field.Name] = field.Kind + " " + strings.Join(field.Operators, ",")
	}
	wantKinds := map[string]string{
		"status":     "enum eq,ne,in,notIn",
		"priority":   "int eq,ne,in,notIn,gt,gte,lt,lte",
		"title":      "string eq,ne,in,notIn,contains",
		"estimate":   "float eq,ne,in,notIn,gt,gte,lt,lte,isNull",
		"dueOn":      "date eq,ne,in,notIn,gt,gte,lt,lte,isNull",
		"assigneeId": "uuid eq,ne,in,notIn,isNull",
		"createdAt":  "datetime eq,ne,in,notIn,gt,gte,lt,lte",
		// Who created a row filters as any id does (D110).
		"createdBy": "uuid eq,ne,in,notIn",
		// A path filters by its last field's kind (#811), and takes isNull
		// where a row may reach no value: through a relation that may be
		// null, or through a one-to-many one, but not through a required
		// to-one relation to a required field.
		"teamKey":      "string eq,ne,in,notIn,contains",
		"assigneeName": "string eq,ne,in,notIn,contains,isNull",
		"commentBody":  "string eq,ne,in,notIn,contains,isNull",
	}
	if !reflect.DeepEqual(kinds, wantKinds) {
		t.Errorf("listIssues filter kinds = %v, want %v", kinds, wantKinds)
	}
	for _, field := range filter.Fields {
		if field.Path != "" && (field.TypeRef == nil || field.TypeRef.Name == "") {
			t.Errorf("listIssues filter %s: path %s has no type", field.Name, field.Path)
		}
	}
	// It takes groups of which one must hold (#816).
	if !filter.Or {
		t.Error("listIssues filter takes no groups, want { or: true }")
	}
}

// copyOf is a deep copy of a loaded schema, which a case may edit.
func copyOf(t *testing.T, schema *ir.Schema) *ir.Schema {
	t.Helper()
	data, err := json.Marshal(schema)
	if err != nil {
		t.Fatal(err)
	}
	var out ir.Schema
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return &out
}

// TestTableOperationsAreHeldToTheirTable holds a @tableOperation to its
// database, its views, its HTTP method and shape, its path and its guards,
// one case per message (D106).
func TestTableOperationsAreHeldToTheirTable(t *testing.T) {
	loaded, db := loadTracker(t)
	field := func(schema *ir.Schema, typeName, name string) *ir.FieldDef {
		for _, f := range schema.Types[typeName].Fields {
			if f.Name == name {
				return f
			}
		}
		t.Fatalf("%s has no field %s", typeName, name)
		return nil
	}
	uuid := ir.TypeRef{Name: "Identity.UUID"}
	for _, test := range []struct {
		name string
		edit func(schema *ir.Schema, op func(string) *ir.FieldDef)
		want []string
	}{
		{"@requireOwnership", func(_ *ir.Schema, op func(string) *ir.FieldDef) { op("getIssue").RequireOwnership = true },
			[]string{"Issues.getIssue: @requireOwnership asks the implementation to check what the caller owns, and a @tableOperation has none: name the row's members that hold who it is for in @tableOperation({ by: [...] }) (D108), or write the operation by hand"}},
		{"@manualRouteRegistration", func(_ *ir.Schema, op func(string) *ir.FieldDef) { op("getIssue").ManualRouteRegistration = true },
			[]string{"Issues.getIssue: @manualRouteRegistration hands the route to a handler of yours, and @tableOperation to one the build writes: an operation takes one of them"}},
		{"a plain result", func(_ *ir.Schema, op func(string) *ir.FieldDef) { op("getTeam").TypeRef.Name = "TeamSummary" },
			[]string{"Teams.getTeam: its result TeamSummary is a plain type; @tableOperation reads and writes @source views of a table of fixture-tracker-db, and writes no handler for anything else"}},
		{"a result that is no type", func(_ *ir.Schema, op func(string) *ir.FieldDef) { op("getTeam").TypeRef.Name = "string" },
			[]string{"Teams.getTeam: its result is string, which is no type of fixture-tracker-api; @tableOperation serves @source views of a table of fixture-tracker-db"}},
		{"a view of another service", func(schema *ir.Schema, _ func(string) *ir.FieldDef) {
			schema.Types["TeamView"].Source.Target = "other-db.Team"
		},
			[]string{
				"Teams.listTeams: its result TeamView is @source(Team), a type of other-db, not of fixture-tracker-db, the API's database (its authDb, or its one DB dependency)",
				"Teams.getTeam: its result TeamView is @source(Team), a type of other-db, not of fixture-tracker-db, the API's database (its authDb, or its one DB dependency)",
				"Teams.createTeam: its result TeamView is @source(Team), a type of other-db, not of fixture-tracker-db, the API's database (its authDb, or its one DB dependency)",
			}},
		{"views of two tables", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("createTeam").Arguments[0].TypeRef.Name = "CreateMemberInput"
		},
			[]string{"Teams.createTeam: its body CreateMemberInput is @source(Member) and its result TeamView is @source(Team); a @tableOperation reads and writes one table"}},
		{"a plain body", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("createTeam").Arguments[0].TypeRef.Name = "TeamSummary"
		},
			[]string{"Teams.createTeam: its body TeamSummary is a plain type; @tableOperation reads and writes @source views of a table of fixture-tracker-db, and writes no handler for anything else"}},
		{"a PUT without the key", func(_ *ir.Schema, op func(string) *ir.FieldDef) { op("createTeam").HTTPMethod = "PUT" },
			[]string{"Teams.createTeam: a PUT upserts a row of Team, and its path holds no {id}, the table's key"}},
		{"a PUT returning a list", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("updateIssue").HTTPMethod = "PUT"
			op("updateIssue").TypeRef.IsArray = true
		},
			[]string{"Issues.updateIssue: a PUT upserts a row of Issue and answers its view, not a list"}},
		{"a PUT leaving out a required column", func(_ *ir.Schema, op func(string) *ir.FieldDef) { op("updateIssue").HTTPMethod = "PUT" },
			[]string{"Issues.updateIssue: its body UpdateIssueInput leaves out teamId, which Issue requires and gives no default: no request could upsert a row; add it to the view, or name it in the path"}},
		{"a GET of one view without the key", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("getTeam").RestPath = "team"
			op("getTeam").Arguments = nil
		}, []string{"Teams.getTeam: a GET whose result is one view reads a row of Team, and its path holds no {id}, the table's key; a GET that lists rows answers TeamView[]"}},
		{"a GET of a list with the key", func(_ *ir.Schema, op func(string) *ir.FieldDef) { op("getTeam").TypeRef.IsArray = true },
			[]string{"Teams.getTeam: a GET whose result is a list of views lists the rows of Team, and its path holds {id}, one row's key; a GET that reads one row answers one TeamView"}},
		{"a POST with the key", func(_ *ir.Schema, op func(string) *ir.FieldDef) { op("updateIssue").HTTPMethod = "POST" },
			[]string{"Issues.updateIssue: a POST creates a row of Issue, and its path holds {id}, a row's key; an update of that row is a PATCH, and a restore of it a POST whose path ends in /restore"}},
		{"a PATCH without the key", func(_ *ir.Schema, op func(string) *ir.FieldDef) { op("createTeam").HTTPMethod = "PATCH" },
			[]string{"Teams.createTeam: a PATCH updates a row of Team, and its path holds no {id}, the table's key"}},
		{"a DELETE without the key", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("deleteIssue").RestPath = "issues"
			op("deleteIssue").Arguments = nil
		}, []string{"Issues.deleteIssue: a DELETE deletes a row of Issue, and its path holds no {id}, the table's key"}},
		{"a DELETE with a body", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("deleteIssue").Arguments = append(op("deleteIssue").Arguments, &ir.ArgumentDef{Name: "reason", TypeRef: ir.TypeRef{Name: "string"}, Required: true})
		}, []string{"Issues.deleteIssue: argument reason is a body argument, and a delete takes none"}},
		{"a nullable result", func(_ *ir.Schema, op func(string) *ir.FieldDef) { op("getIssue").Required = false },
			[]string{"Issues.getIssue: its result is Nullable; a read answers the row's view, and 404 when the key holds no live row"}},
		{"a path parameter that is no relation's key", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("getIssue").RestPath = "orgs/{orgId}/issues/{id}"
			op("getIssue").Arguments = append(op("getIssue").Arguments, &ir.ArgumentDef{Name: "orgId", TypeRef: uuid, Required: true})
		}, []string{"Issues.getIssue: path parameter orgId names neither Issue's key, id, nor the key of one of its relations (teamId, assigneeId); a path's parameter holds the row to its parent, and nothing says what orgId compares"}},
		{"a parent of another type", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("listIssues").Arguments[0].TypeRef.Name = "string"
		},
			[]string{"Issues.listIssues: path parameter teamId holds string, which is not the type of Team's key, the row Issue.team relates to"}},
		{"a key of another type", func(_ *ir.Schema, op func(string) *ir.FieldDef) { op("getIssue").Arguments[0].TypeRef.Name = "string" },
			[]string{"Issues.getIssue: path parameter id holds string, and Issue's key id holds Identity.UUID"}},
		{"a QueryParam on a list", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("listTeams").Arguments = []*ir.ArgumentDef{{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, IsQuery: true}}
		}, []string{"Teams.listTeams: argument name is a QueryParam, and nothing says what a generated list compares it with; filter by a field with FilterBy, or write the list by hand"}},
		{"a list that is not paged", func(_ *ir.Schema, op func(string) *ir.FieldDef) { op("listTeams").Page = nil },
			[]string{"Teams.listTeams: a generated list is @paginated: it reads a page of Team's rows, never the whole table"}},
		{"a search of a table with no search field", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("listTeams").Arguments = []*ir.ArgumentDef{{Name: "q", TypeRef: ir.TypeRef{Name: "string"}, IsQuery: true, Search: true}}
		}, []string{"Teams.listTeams: argument q is a SearchQuery, and Team has no @searchField for it to search"}},
		{"a sort on a read", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("getTeam").Arguments = append(op("getTeam").Arguments, &ir.ArgumentDef{Name: "sort", TypeRef: ir.TypeRef{Name: "string"}, IsQuery: true, Sort: []string{"name"}})
		}, []string{"Teams.getTeam: argument sort is a SortBy, which orders a list; a read has none"}},
		{"a virtual field of the result", func(schema *ir.Schema, _ func(string) *ir.FieldDef) {
			view := schema.Types["IssueGuestView"]
			view.Fields = append(view.Fields, &ir.FieldDef{Name: "commentCount", TypeRef: ir.TypeRef{Name: "number"}, Required: true, Virtual: true})
		}, []string{"Issues.getIssueForGuest: its result IssueGuestView has the @virtual field commentCount, which no column of Issue holds and no implementation of a @tableOperation fills; leave the field out of the view, or write the operation by hand"}},
		{"a create that sets the generated key", func(schema *ir.Schema, _ func(string) *ir.FieldDef) {
			view := schema.Types["CreateTeamInput"]
			view.Fields = append(view.Fields, &ir.FieldDef{Name: "id", TypeRef: uuid, Required: true})
		}, []string{"Teams.createTeam: its body CreateTeamInput sets id, the key, which Team generates; leave the field out of the view"}},
		{"a create that sets an audit field", func(schema *ir.Schema, _ func(string) *ir.FieldDef) {
			view := schema.Types["CreateIssueInput"]
			view.Fields = append(view.Fields, &ir.FieldDef{Name: "createdBy", TypeRef: uuid})
		}, []string{"Issues.createIssue: its body CreateIssueInput sets createdBy, an audit field, which the repository stamps; leave the field out of the view"}},
		{"a create that sets its path's relation", func(schema *ir.Schema, _ func(string) *ir.FieldDef) {
			view := schema.Types["CreateIssueInput"]
			view.Fields = append(view.Fields, &ir.FieldDef{Name: "teamId", TypeRef: uuid, Required: true})
		}, []string{"Issues.createIssue: its body CreateIssueInput sets teamId, the relation the path's {teamId} sets; leave the field out of the view"}},
		{"a create that leaves out a required column", func(schema *ir.Schema, _ func(string) *ir.FieldDef) {
			view := schema.Types["CreateTeamInput"]
			view.Fields = view.Fields[:1]
		}, []string{"Teams.createTeam: its body CreateTeamInput leaves out name, which Team requires and gives no default: no request could create a row; add it to the view, or name it in the path"}},
		{"a create with no parent in its path", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("createIssue").RestPath = "issues"
			op("createIssue").Arguments = op("createIssue").Arguments[1:]
		}, []string{"Issues.createIssue: its body CreateIssueInput leaves out teamId, which Issue requires and gives no default: no request could create a row; add it to the view, or name it in the path"}},
		{"an update with a required member", func(schema *ir.Schema, _ func(string) *ir.FieldDef) {
			field(schema, "UpdateIssueInput", "title").Required = true
		},
			[]string{"Issues.updateIssue: its body UpdateIssueInput requires title; an update's members are all optional, each one left out leaving its column as it is: write title: Nullable<…>"}},
		{"an update that sets the key", func(schema *ir.Schema, _ func(string) *ir.FieldDef) {
			view := schema.Types["UpdateIssueInput"]
			view.Fields = append(view.Fields, &ir.FieldDef{Name: "id", TypeRef: uuid})
		}, []string{"Issues.updateIssue: its body UpdateIssueInput sets id, the key, which Issue generates; leave the field out of the view"}},
		{"two bodies", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("createTeam").Arguments = append(op("createTeam").Arguments, &ir.ArgumentDef{Name: "note", TypeRef: ir.TypeRef{Name: "string"}, Required: true})
		}, []string{"Teams.createTeam: a create takes one body argument, a @source view of Team, beside its path's parameters, and this takes input, note"}},
		// The row rule (D108).
		{"a row rule on a route with no caller", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("getIssueForGuest").TableOperation.By = []string{"createdBy"}
		}, []string{"Issues.getIssueForGuest: its row rule reaches the rows that name the caller, and the route admits a request with none; guard it with @auth or @requirePermission, or put it in an Authenticated set (D108)"}},
		{"an override permission with no rule", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("getIssue").TableOperation.OverridePermission = "issues.admin"
		}, []string{`Issues.getIssue: its @tableOperation names overridePermission "issues.admin", which lifts a row rule, and names no by; list the row's members that name who may reach it`}},
		{"a rule that names no member", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("getNote").TableOperation.By = []string{"user"}
		}, []string{"Notes.getNote: by names user, which is no member of Note; a row rule names a member that holds a subject (id, issueId, owner, sharedWith, text, createdBy)"}},
		{"a rule that names a member twice", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("getNote").TableOperation.By = []string{"owner", "owner"}
		}, []string{"Notes.getNote: by names owner twice"}},
		{"a rule that names a time", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("getNote").TableOperation.By = []string{"createdAt"}
		}, []string{"Notes.getNote: by names createdAt, which the repository stamps at a write and says nothing of who the row is for; name createdBy, or a member of the row (id, issueId, owner, sharedWith, text, createdBy)"}},
		{"a rule that names who last wrote the row", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("getIssue").TableOperation.By = []string{"updatedBy"}
		}, []string{"Issues.getIssue: by names updatedBy, which the repository stamps at a write and says nothing of who the row is for; name createdBy, or a member of the row (id, teamId, title, body, status, assigneeId, createdBy, watchers)"}},
		{"a rule that names a number", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("getIssue").TableOperation.By = []string{"priority"}
		}, []string{"Issues.getIssue: by names priority, which holds no subject a row rule compares the caller with: text, a UUID, a list of UUIDs, a to-one relation's key or createdBy, none of them secret or a behavior's (id, teamId, title, body, status, assigneeId, createdBy, watchers)"}},
		{"a rule that names a list of ids, and a path that ends at one", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("getIssue").TableOperation.By = []string{"watchers", "createdBy"}
			op("deleteComment").TableOperation.By = []string{"issue.watchers"}
		}, nil},
		{"a create whose rule names the key", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("createNote").TableOperation.By = []string{"id"}
		}, []string{
			"Notes.createNote: by names id, the key of Note, and a create's row rule sets each member it names to the caller: a create names no key",
			"Notes.createNote: its body CreateNoteInput leaves out owner, which Note requires and gives no default: no request could create a row; add it to the view, or name it in the path",
		}},
		{"a create whose rule names its path's relation", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("createNote").TableOperation.By = []string{"owner", "issueId"}
		}, []string{"Notes.createNote: by names issueId, which the path's {issueId} sets, and a create's row rule sets each member it names to the caller: one of them sets it"}},
		{"a create whose body sets a member of its rule", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("createNote").TableOperation.By = []string{"owner", "sharedWith"}
		}, []string{"Notes.createNote: its body CreateNoteInput sets sharedWith, the member its row rule sets to the caller; leave the field out of the view"}},
		{"a create with a rule of createdBy alone sets nothing", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("createIssue").TableOperation.By = []string{"createdBy"}
		}, nil},
		{"members written otherwise", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("getTeam").TableOperation = &ir.TableOperation{Kind: "list", Database: "fixture-tracker-db", Type: "Team"}
		},
			[]string{"Teams.getTeam: its tableOperation says a list of fixture-tracker-db.Team, and its declaration makes it a read of fixture-tracker-db.Team; leave the members out, the loader fills them"}},
	} {
		schema := copyOf(t, loaded)
		test.edit(schema, func(name string) *ir.FieldDef { return trackerOperation(t, schema, name) })
		res := verify.CheckTableOperations(schema, verify.Input{Database: db})
		var got []string
		for _, d := range res.Errors {
			got = append(got, d.Error())
		}
		if !reflect.DeepEqual(got, test.want) {
			t.Errorf("%s:\n got %q\nwant %q", test.name, got, test.want)
		}
	}

	// Without a database, or without the loader having read it.
	schema := copyOf(t, loaded)
	schema.Dependencies = nil
	res := verify.CheckTableOperations(schema, verify.Input{})
	if len(res.Errors) != 1 || !strings.Contains(res.Errors[0].Error(), "connects to none: set its authDb, or give it one DB dependency") {
		t.Errorf("an API with no database: %v", res.Errors)
	}
	res = verify.CheckTableOperations(copyOf(t, loaded), verify.Input{})
	if len(res.Errors) != 1 || !strings.Contains(res.Errors[0].Error(), "which the loader could not read") {
		t.Errorf("a database the loader did not read: %v", res.Errors)
	}
}

// TestACreateNamesTheStateItsRowStartsIn: a create's body may hold the
// field of a Workflow of its table (D109), which the loader records as a
// start, the state the handler moves the new row to by the Workflow's
// transition; an update's body may not, and says where a row changes
// state; and a list of states is refused.
func TestACreateNamesTheStateItsRowStartsIn(t *testing.T) {
	loaded, tracker := loadTracker(t)
	// Issue's status as a Workflow's field, in a copy of the database.
	db := copyOf(t, tracker)
	issue := db.Types["Issue"]
	issue.Behaviors = append(issue.Behaviors, ir.BehaviorRef{Name: "Workflow", Field: "status",
		Config: json.RawMessage(`{"states":["open","started","done"],"transitions":[{"from":"open","to":"started"},{"from":"started","to":"done"}]}`)})
	status := ir.TypeRef{Name: "IssueStatus"}
	check := func(edit func(api *ir.Schema)) (*ir.Schema, []string) {
		api := copyOf(t, loaded)
		// The fixture's update sets status as a plain column's; without
		// it the API is sound over the Workflow.
		update := api.Types["UpdateIssueInput"]
		update.Fields = slices.DeleteFunc(update.Fields, func(f *ir.FieldDef) bool { return f.Name == "status" })
		if edit != nil {
			edit(api)
		}
		var got []string
		for _, d := range verify.CheckTableOperations(api, verify.Input{Database: db}).Errors {
			got = append(got, d.Error())
		}
		return api, got
	}

	api, errs := check(func(api *ir.Schema) {
		create := api.Types["CreateIssueInput"]
		create.Fields = append(create.Fields, &ir.FieldDef{Name: "status", TypeRef: status})
	})
	if len(errs) != 0 {
		t.Fatalf("a create whose body names the starting state: %q", errs)
	}
	if got := trackerOperation(t, api, "createIssue").TableOperation; !slices.Equal(got.Starts, []string{"status"}) || got.Kind != "create" {
		t.Errorf("createIssue's tableOperation = %+v, want its start status", got)
	}
	for _, name := range []string{"updateIssue", "getIssue", "listIssues", "deleteIssue", "createTeam"} {
		if got := trackerOperation(t, api, name).TableOperation; len(got.Starts) != 0 {
			t.Errorf("%s names starts %v", name, got.Starts)
		}
	}

	// Without the body's member a create starts in the initial state, and
	// names no start.
	api, errs = check(nil)
	if len(errs) != 0 || len(trackerOperation(t, api, "createIssue").TableOperation.Starts) != 0 {
		t.Errorf("a create that names no state: %q, %+v", errs, trackerOperation(t, api, "createIssue").TableOperation)
	}

	for _, tc := range []struct {
		name string
		edit func(api *ir.Schema)
		want []string
	}{
		{"an update that sets the state", func(api *ir.Schema) {
			update := api.Types["UpdateIssueInput"]
			update.Fields = append(update.Fields, &ir.FieldDef{Name: "status", TypeRef: status})
		}, []string{"Issues.updateIssue: its body UpdateIssueInput sets status, the state of a Workflow, which a row changes through its transition (issue.status.transition); only a create's body names the state a row starts in; leave the field out of the view"}},
		{"a create that lists states", func(api *ir.Schema) {
			create := api.Types["CreateIssueInput"]
			create.Fields = append(create.Fields, &ir.FieldDef{Name: "status", TypeRef: ir.TypeRef{Name: "IssueStatus", IsArray: true}})
		}, []string{"Issues.createIssue: its body CreateIssueInput holds status as IssueStatus[]; the state a row starts in is one state of Issue.status"}},
	} {
		if _, got := check(tc.edit); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}
}

// TestAnUpdateSetsNoNamedState: an update's body may not hold the relation
// a Workflow binds its named states through (#817), which the Workflow
// vetoes an update of, and says where a row changes it; a create's body
// may, as the named state the row starts in. The fixture's Issue binds its
// assignee here, a stand-in for a table of named states.
func TestAnUpdateSetsNoNamedState(t *testing.T) {
	loaded, tracker := loadTracker(t)
	db := copyOf(t, tracker)
	issue := db.Types["Issue"]
	issue.Behaviors = append(issue.Behaviors, ir.BehaviorRef{Name: "Workflow", Field: "status",
		Config: json.RawMessage(`{"states":["open","started","done"],"transitions":[{"from":"open","to":"started"},{"from":"started","to":"done"}],"named":{"field":"assignee","category":"role"}}`)})
	api := copyOf(t, loaded)
	update := api.Types["UpdateIssueInput"]
	update.Fields = slices.DeleteFunc(update.Fields, func(f *ir.FieldDef) bool { return f.Name == "status" })
	create := api.Types["CreateIssueInput"]
	create.Fields = append(create.Fields, &ir.FieldDef{Name: "assigneeId", TypeRef: ir.TypeRef{Name: "Identity.UUID"}})
	var got []string
	for _, d := range verify.CheckTableOperations(api, verify.Input{Database: db}).Errors {
		got = append(got, d.Error())
	}
	want := []string{"Issues.updateIssue: its body UpdateIssueInput sets assigneeId, the named state of the Workflow on Issue.status, which a row changes through its transition (issue.status.transition) and an update may not set; only a create's body names the state a row starts in; leave the field out of the view"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("errors:\n got %q\nwant %q", got, want)
	}
}

// TestTableOperationsDocumentThemselves: a @tableOperation that declares
// no @docs and no @mcp is given both from its declaration (D111): a title
// from its method's name, a description from its comment, a capability
// from its set and its method, and a visible tool under its name; an
// operation the project writes is given neither.
func TestTableOperationsDocumentThemselves(t *testing.T) {
	api, db := loadTracker(t)
	type documented struct {
		title, description, capability, replay, handle, invocation string
	}
	of := func(schema *ir.Schema, name string) documented {
		op := trackerOperation(t, schema, name)
		var d documented
		if op.Docs != nil {
			d.title, d.description, d.capability, d.replay = op.Docs.Title, op.Docs.Description, op.Docs.Capability, string(op.Docs.ReplayMode)
			if err := ir.ValidateOperationDocs(op.Docs); err != nil {
				t.Errorf("%s: its docs are not valid: %v", name, err)
			}
		}
		if op.MCP != nil {
			d.handle, d.invocation = op.MCP.Handle, op.MCP.Invocation.Key+"="+op.MCP.Invocation.Value
			if op.MCP.Hidden {
				d.handle = "hidden: " + op.MCP.HiddenReason
			}
		}
		return d
	}
	for name, want := range map[string]documented{
		"listTeams":        {"List teams", "The teams, a page at a time.", "teams.list-teams", "read_only", "list_teams", "invocationPolicy=auto"},
		"getTeam":          {"Get team", "One team.", "teams.get-team", "read_only", "get_team", "invocationPolicy=auto"},
		"createTeam":       {"Create team", "A new team; a key another team holds is a conflict.", "teams.create-team", "", "create_team", "invocationPolicy=auto"},
		"getIssueForGuest": {"Get issue for guest", "One issue as anyone sees it: another view of the same table behind another guard.", "issues.get-issue-for-guest", "read_only", "get_issue_for_guest", "invocationPolicy=auto"},
		"updateIssue":      {"Update issue", "Changes the members the body sets.", "issues.update-issue", "", "update_issue", "invocationPolicy=auto"},
		// A @mcp of its own, and no @docs: the tool is the author's, and
		// the docs are still given.
		"deleteNote": {"Delete note", "Deletes a note the caller wrote. It names its own tool and no @docs, which its declaration gives it (D111).", "notes.delete-note", "", "remove_note", "invocationPolicy=auto"},
		// An operation the project writes says its own.
		"summarizeTeam": {},
	} {
		if got := of(api, name); got != want {
			t.Errorf("%s:\n got %+v\nwant %+v", name, got, want)
		}
		if docs := trackerOperation(t, api, name).Docs; docs != nil && (docs.Lifecycle != ir.DocsLifecycleActive || docs.Visibility != ir.DocsVisibilityPublic || docs.MappingStatus != ir.DocsMappingStatusMapped) {
			t.Errorf("%s: docs %+v, want active, public and mapped", name, docs)
		}
	}

	// bare is a copy with every table operation's docs and tool taken off,
	// as the reader left them, for a case to edit and the pass to fill.
	bare := func(edit func(schema *ir.Schema, op func(string) *ir.FieldDef)) *ir.Schema {
		schema := copyOf(t, api)
		for _, set := range schema.OperationSets {
			for _, op := range set.Operations {
				if op.TableOperation != nil {
					op.Docs, op.MCP = nil, nil
				}
			}
		}
		edit(schema, func(name string) *ir.FieldDef { return trackerOperation(t, schema, name) })
		if errs := verify.CheckTableOperations(schema, verify.Input{Database: db}).Errors; len(errs) != 0 {
			t.Fatalf("the edited API does not check: %v", errs)
		}
		return schema
	}

	// A method with no comment says what its kind does to its table.
	schema := bare(func(_ *ir.Schema, op func(string) *ir.FieldDef) {
		for _, name := range []string{"listTeams", "getTeam", "createTeam", "updateIssue", "deleteIssue", "watchIssue", "unwatchIssue", "addIssueWatcher", "removeIssueWatcher"} {
			op(name).Comment = ""
		}
	})
	for name, want := range map[string]string{
		"listTeams":          "Lists the Team rows, a page at a time.",
		"getTeam":            "Reads the Team its key names.",
		"createTeam":         "Creates a Team.",
		"updateIssue":        "Updates the Issue its key names: a member left out stays as it is.",
		"deleteIssue":        "Deletes the Issue its key names.",
		"watchIssue":         "Adds the caller to watchers on the Issue its key names.",
		"unwatchIssue":       "Removes the caller from watchers on the Issue its key names.",
		"addIssueWatcher":    "Adds a member to watchers on the Issue its key names.",
		"removeIssueWatcher": "Removes a member from watchers on the Issue its key names.",
	} {
		if got := of(schema, name).description; got != want {
			t.Errorf("%s with no comment: %q, want %q", name, got, want)
		}
	}

	// What an operation declares is kept: its @docs, its @mcp, a hidden one
	// among them. The other is still given.
	schema = bare(func(_ *ir.Schema, op func(string) *ir.FieldDef) {
		op("getTeam").Docs = &ir.OperationDocs{Title: "A team", Description: "Reads a team.", Capability: "teams.read", Lifecycle: ir.DocsLifecycleDraft, Visibility: ir.DocsVisibilityInternal, MappingStatus: ir.DocsMappingStatusMapped}
		op("createTeam").MCP = &ir.OperationMCP{Handle: "new_team", Invocation: ir.MCPInvocation{Key: "invocationPolicy", Value: "ask"}}
		op("deleteIssue").MCP = &ir.OperationMCP{Hidden: true, HiddenReason: "Deleting is a person's to do."}
	})
	for name, want := range map[string]documented{
		"getTeam":     {"A team", "Reads a team.", "teams.read", "", "get_team", "invocationPolicy=auto"},
		"createTeam":  {"Create team", "A new team; a key another team holds is a conflict.", "teams.create-team", "", "new_team", "invocationPolicy=ask"},
		"deleteIssue": {"Delete issue", "Deletes the issue, which is kept, and answers it as it was.", "issues.delete-issue", "", "hidden: Deleting is a person's to do.", "="},
	} {
		if got := of(schema, name); got != want {
			t.Errorf("%s, declared in part:\n got %+v\nwant %+v", name, got, want)
		}
	}
	if docs := trackerOperation(t, schema, "getTeam").Docs; docs.Lifecycle != ir.DocsLifecycleDraft || docs.Visibility != ir.DocsVisibilityInternal {
		t.Errorf("getTeam's own docs were rewritten: %+v", docs)
	}

	// A name two sets share, or a handle or a title another operation
	// declares, takes its set's before it, so the API's tools stay apart.
	schema = bare(func(_ *ir.Schema, op func(string) *ir.FieldDef) {
		op("listMembers").Name = "listTeams"
		op("getIssue").MCP = &ir.OperationMCP{Handle: "get_team", Invocation: ir.MCPInvocation{Key: "invocationPolicy", Value: "auto"}}
		op("createIssue").Docs = &ir.OperationDocs{Title: "Create member", Description: "x", Capability: "issues.create", Lifecycle: ir.DocsLifecycleActive, Visibility: ir.DocsVisibilityPublic, MappingStatus: ir.DocsMappingStatusMapped}
	})
	named := map[string][2]string{}
	for _, set := range schema.OperationSets {
		for _, op := range set.Operations {
			if op.MCP != nil && op.Docs != nil {
				named[set.Name+"."+op.Name] = [2]string{op.MCP.Handle, op.Docs.Title}
			}
		}
	}
	for owner, want := range map[string][2]string{
		"Teams.listTeams":      {"teams_list_teams", "Teams: list teams"},
		"Members.listTeams":    {"members_list_teams", "Members: list teams"},
		"Teams.getTeam":        {"teams_get_team", "Teams: get team"},
		"Members.createMember": {"members_create_member", "Members: create member"},
		"Teams.createTeam":     {"create_team", "Create team"},
	} {
		if named[owner] != want {
			t.Errorf("%s: handle and title %q, want %q", owner, named[owner], want)
		}
	}
	seen := map[string]string{}
	for owner, name := range named {
		for _, key := range []string{"handle " + name[0], "title " + strings.ToLower(name[1])} {
			if other, twice := seen[key]; twice {
				t.Errorf("%s and %s share the %s", owner, other, key)
			}
			seen[key] = owner
		}
	}

	// An operation only a calling service reaches is no tool of an end
	// user's agent, and neither is one whose payload is encrypted.
	schema = bare(func(schema *ir.Schema, op func(string) *ir.FieldDef) {
		op("createMember").ServiceCallers = &ir.ServiceCallers{Mode: ir.ServiceCallersRequire, From: []string{"billing"}}
		op("createTeam").Encrypted = true
	})
	if got := of(schema, "createMember").handle; got != "hidden: Only the services that @requireService admits call it (D37)." {
		t.Errorf("a service's operation: %q", got)
	}
	if got := of(schema, "createTeam").handle; got != "hidden: Its payload is encrypted, which only the SDK seals." {
		t.Errorf("an encrypted operation: %q", got)
	}
}

// TestAMergeFoldsOneRowIntoAnother: a POST whose path holds the table's
// key and {into}, of a table that implements Mergeable, is a merge (D147),
// which the loader fills with the key and no body; the same route over a
// table that does not implement Mergeable stays a POST with the key, which
// is refused, and a merge with a row rule is refused.
func TestAMergeFoldsOneRowIntoAnother(t *testing.T) {
	loaded, tracker := loadTracker(t)
	uuid := ir.TypeRef{Name: "Identity.UUID"}
	check := func(mergeable bool, by []string) (*ir.FieldDef, []string) {
		db := copyOf(t, tracker)
		db.Types["Team"].Mergeable = mergeable
		api := copyOf(t, loaded)
		op := trackerOperation(t, api, "getTeam")
		op.HTTPMethod, op.RestPath = "POST", "teams/{id}/merge/{into}"
		op.Arguments = append(op.Arguments, &ir.ArgumentDef{Name: "into", TypeRef: uuid, Required: true})
		op.TableOperation = &ir.TableOperation{By: by}
		var got []string
		for _, d := range verify.CheckTableOperations(api, verify.Input{Database: db}).Errors {
			got = append(got, d.Error())
		}
		return op, got
	}
	op, errs := check(true, nil)
	if len(errs) != 0 {
		t.Fatalf("a merge of a Mergeable table: %q", errs)
	}
	if to := op.TableOperation; to.Kind != ir.TableOperationMerge || to.Key != "id" || to.Type != "Team" || to.Input != "" || !to.Writes() {
		t.Errorf("the merge's tableOperation = %+v", to)
	}
	if _, errs := check(false, nil); len(errs) != 1 || !strings.Contains(errs[0], "a POST creates a row of Team, and its path holds {id}") {
		t.Errorf("a merge of a table that does not implement Mergeable: %q", errs)
	}
	if _, errs := check(true, []string{"createdBy"}); len(errs) == 0 || !strings.Contains(strings.Join(errs, "\n"), "it takes no row rule (by) and no parent in its path") {
		t.Errorf("a merge with a row rule: %q", errs)
	}
}

// TestRowRulesBySeatAndOverProjections checks the #681 verifier additions:
// seat:<name> row rules (validation, takeless warning, duplicate, create
// refusal, missing Seats/seat errors) and row rules over keyed projections
// (allowed for read/list on own subject columns, dotted paths and seats
// refused, writes refused).
func TestRowRulesBySeatAndOverProjections(t *testing.T) {
	services := filepath.Join("..", "internal", "loader", "tsreader", "testdata", "services")
	loaded, tracker := loadTracker(t)
	seatsDB, err := LoadService(filepath.Join(services, "fixture-seats-db"))
	if err != nil {
		t.Fatalf("load fixture-seats-db: %v", err)
	}
	seatsAPI, err := LoadService(filepath.Join(services, "fixture-seats-api"))
	if err != nil {
		t.Fatalf("load fixture-seats-api: %v", err)
	}

	// Build a ProblemView and read/list/create @tableOperations on seatsAPI to
	// exercise every seat:<name> verifier branch.
	makeSeatsAPI := func(by []string, method, path string, withInput bool) (*ir.Schema, *verify.Result) {
		api := copyOf(t, seatsAPI)
		if api.Types["ProblemView"] == nil {
			api.Types["ProblemView"] = &ir.TypeDef{
				Name:   "ProblemView",
				Role:   ir.RoleAPIView,
				Source: &ir.SourceRef{Target: "fixture-seats-db.Problem"},
				Fields: []*ir.FieldDef{
					{Name: "id", Required: true, TypeRef: ir.TypeRef{Name: "Identity.UUID"}},
					{Name: "title", Required: true, TypeRef: ir.TypeRef{Name: "string"}},
				},
			}
		}
		if api.Inputs == nil {
			api.Inputs = map[string]*ir.TypeDef{}
		}
		op := &ir.FieldDef{
			Name:           "opProblem",
			HTTPMethod:     method,
			RestPath:       path,
			Auth:           true,
			Required:       true,
			TypeRef:        ir.TypeRef{Name: "ProblemView"},
			TableOperation: &ir.TableOperation{By: by},
		}
		if method == "GET" && strings.Contains(path, "{id}") {
			op.Arguments = []*ir.ArgumentDef{{Name: "id", Required: true, TypeRef: ir.TypeRef{Name: "Identity.UUID"}}}
		} else if method == "GET" {
			op.TypeRef.IsArray = true
			op.Page = &ir.OperationPage{DefaultLimit: 20, MaxLimit: 100}
		}
		if withInput {
			api.Inputs["CreateProblemInput"] = &ir.TypeDef{
				Name:   "CreateProblemInput",
				Role:   ir.RoleAPIInput,
				Source: &ir.SourceRef{Target: "fixture-seats-db.Problem"},
				Fields: []*ir.FieldDef{
					{Name: "title", Required: true, TypeRef: ir.TypeRef{Name: "string"}},
				},
			}
			op.Arguments = []*ir.ArgumentDef{{Name: "input", Required: true, TypeRef: ir.TypeRef{Name: "CreateProblemInput"}}}
		}
		api.OperationSets = append(api.OperationSets, &ir.OperationSet{
			Name:       "ProblemOps",
			Operations: []*ir.FieldDef{op},
		})
		res := verify.CheckTableOperations(api, verify.Input{Database: seatsDB})
		return api, res
	}

	// 1. Valid seat with take permission ("responsible" has take: "problems.take") -> no errors, no warnings.
	api, res := makeSeatsAPI([]string{"seat:responsible"}, "GET", "problems/{id}", false)
	if len(res.Errors) != 0 {
		t.Fatalf("valid seat read errors = %v, want none", res.Errors)
	}
	if len(res.Warnings) != 0 {
		t.Fatalf("seat with take permission warnings = %v, want none", res.Warnings)
	}
	op := api.OperationSets[len(api.OperationSets)-1].Operations[0]
	if op.TableOperation.Kind != ir.TableOperationRead || !reflect.DeepEqual(op.TableOperation.By, []string{"seat:responsible"}) {
		t.Errorf("filled tableOperation = %+v", op.TableOperation)
	}

	// 2. Valid takeless seat ("handles" has no take permission) -> no errors, emits takeless warning.
	_, res = makeSeatsAPI([]string{"seat:handles"}, "GET", "problems", false)
	if len(res.Errors) != 0 {
		t.Fatalf("takeless seat list errors = %v, want none", res.Errors)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0].Error(), "names no take permission") {
		t.Errorf("takeless seat warnings = %v, want take permission warning", res.Warnings)
	}

	// 3. Unknown seat -> error naming the table's seats.
	_, res = makeSeatsAPI([]string{"seat:ghost"}, "GET", "problems/{id}", false)
	if len(res.Errors) != 1 || !strings.Contains(res.Errors[0].Error(), "which is not a seat of Problem's Seats") {
		t.Errorf("unknown seat errors = %v", res.Errors)
	}

	// 4. Duplicate seat -> error.
	_, res = makeSeatsAPI([]string{"seat:responsible", "seat:responsible"}, "GET", "problems/{id}", false)
	if len(res.Errors) != 1 || !strings.Contains(res.Errors[0].Error(), "by names seat:responsible twice") {
		t.Errorf("duplicate seat errors = %v", res.Errors)
	}

	// 5. Seat on create -> refused.
	_, res = makeSeatsAPI([]string{"seat:responsible"}, "POST", "problems", true)
	if len(res.Errors) != 1 || !strings.Contains(res.Errors[0].Error(), "which a seat cannot") {
		t.Errorf("create with seat errors = %v", res.Errors)
	}

	// 6. Seat on a table that does not implement Seats -> refused.
	trackerWithSeat := copyOf(t, loaded)
	trackerOperation(t, trackerWithSeat, "getNote").TableOperation.By = []string{"seat:owner"}
	res = verify.CheckTableOperations(trackerWithSeat, verify.Input{Database: tracker})
	if len(res.Errors) != 1 || !strings.Contains(res.Errors[0].Error(), "a seat of Seats, which Note does not implement") {
		t.Errorf("seat on non-Seats table errors = %v", res.Errors)
	}

	// 7. Row rules over a keyed projection: read and list over own subject columns pass;
	// dotted relation paths and seat:<name> are refused.
	finDB, err := LoadService(filepath.Join(services, "fixture-finances-db"))
	if err != nil {
		t.Fatalf("load fixture-finances-db: %v", err)
	}
	finAPI, err := LoadService(filepath.Join(services, "fixture-finances-api"))
	if err != nil {
		t.Fatalf("load fixture-finances-api: %v", err)
	}
	checkProjectionBy := func(by []string) *verify.Result {
		api := copyOf(t, finAPI)
		set := api.OperationSets[0]
		listOp := set.Operations[0]
		listOp.Auth = true
		listOp.Page = &ir.OperationPage{DefaultLimit: 25, MaxLimit: 100}
		listOp.TableOperation = &ir.TableOperation{By: by, OverridePermission: "transactions.admin"}
		set.Operations = append(set.Operations, &ir.FieldDef{
			Name:           "getTransaction",
			HTTPMethod:     "GET",
			RestPath:       "transactions/{id}",
			Auth:           true,
			Arguments:      []*ir.ArgumentDef{{Name: "id", Required: true, TypeRef: ir.TypeRef{Name: "Identity.UUID"}}},
			TypeRef:        ir.TypeRef{Name: "TransactionView"},
			Required:       true,
			TableOperation: &ir.TableOperation{By: by},
		})
		return verify.CheckTableOperations(api, verify.Input{Database: finDB})
	}
	res = checkProjectionBy([]string{"id"})
	if len(res.Errors) != 0 {
		t.Fatalf("projection read/list with own UUID row rule errors = %v, want none", res.Errors)
	}
	res = checkProjectionBy([]string{"account.id"})
	if len(res.Errors) == 0 || !strings.Contains(res.Errors[0].Error(), "is no relation of TransactionListRow") {
		t.Errorf("projection with dotted path errors = %v, want no-relation error", res.Errors)
	}
	res = checkProjectionBy([]string{"seat:owner"})
	if len(res.Errors) == 0 || !strings.Contains(res.Errors[0].Error(), "a seat of Seats, which TransactionListRow does not implement") {
		t.Errorf("projection with seat errors = %v, want Seats error", res.Errors)
	}
}

// TestTableOperationMemberLists covers #814 member-list add (PUT) and remove
// (DELETE) table operations: IR helpers, MCP policy inheritance, decorator
// parsing, kind inference, of: "caller", {member} path parameter typing, max
// bounds, column eligibility (including effectiveAudience refusal vs
// audienceNamed acceptance), body refusal, and row rules with parents.
func TestTableOperationMemberLists(t *testing.T) {
	// 1. IR helpers: Writes(), EffectiveMax(), OperationSetMCP.PolicyForKind.
	if !(&ir.TableOperation{Kind: ir.TableOperationAdd}).Writes() {
		t.Error("TableOperationAdd.Writes() = false, want true")
	}
	if !(&ir.TableOperation{Kind: ir.TableOperationRemove}).Writes() {
		t.Error("TableOperationRemove.Writes() = false, want true")
	}
	if got := (*ir.TableOperation)(nil).EffectiveMax(); got != ir.DefaultTableOperationMax {
		t.Errorf("nil.EffectiveMax() = %d, want %d", got, ir.DefaultTableOperationMax)
	}
	if got := (&ir.TableOperation{}).EffectiveMax(); got != ir.DefaultTableOperationMax {
		t.Errorf("zero.EffectiveMax() = %d, want %d", got, ir.DefaultTableOperationMax)
	}
	if got := (&ir.TableOperation{Max: 25}).EffectiveMax(); got != 25 {
		t.Errorf("Max=25 EffectiveMax() = %d, want 25", got)
	}
	setMCP := &ir.OperationSetMCP{Default: "auto", Writes: "ask"}
	for _, kind := range []string{ir.TableOperationAdd, ir.TableOperationRemove} {
		if got := setMCP.PolicyForKind(kind); got != "ask" {
			t.Errorf("PolicyForKind(%q) = %q, want ask", kind, got)
		}
	}
	setMCPDefaultOnly := &ir.OperationSetMCP{Default: "auto"}
	for _, kind := range []string{ir.TableOperationAdd, ir.TableOperationRemove} {
		if got := setMCPDefaultOnly.PolicyForKind(kind); got != "auto" {
			t.Errorf("PolicyForKind(%q) without Writes = %q, want auto", kind, got)
		}
	}

	// 2. Decorator parsing via registry.
	reg := registry.New(naming.Naming{})
	dec, ok := reg.Decorator("tableOperation", registry.TargetOperation)
	if !ok {
		t.Fatal("tableOperation decorator not registered")
	}
	for _, tc := range []struct {
		name string
		arg  map[string]any
		want *ir.TableOperation
		err  string
	}{
		{
			name: "member with of caller and max",
			arg:  map[string]any{"member": "watchers", "of": "caller", "max": float64(50)},
			want: &ir.TableOperation{Member: "watchers", Of: "caller", Max: 50},
		},
		{
			name: "member with by and overridePermission",
			arg:  map[string]any{"member": "watchers", "by": []any{"watchers"}, "overridePermission": "issues.admin", "max": 10},
			want: &ir.TableOperation{Member: "watchers", Max: 10, By: []string{"watchers"}, OverridePermission: "issues.admin"},
		},
		{name: "empty member", arg: map[string]any{"member": ""}, err: "member names the table's ID-list column"},
		{name: "blank member", arg: map[string]any{"member": "  "}, err: "member names the table's ID-list column"},
		{name: "non-string member", arg: map[string]any{"member": 42}, err: "member names the table's ID-list column"},
		{name: "invalid of", arg: map[string]any{"member": "watchers", "of": "other"}, err: `of must be "caller"`},
		{name: "of without member", arg: map[string]any{"of": "caller"}, err: "of applies to a member-list operation, and member is not set"},
		{name: "max zero", arg: map[string]any{"member": "watchers", "max": float64(0)}, err: "max must be a positive whole number"},
		{name: "max negative", arg: map[string]any{"member": "watchers", "max": float64(-5)}, err: "max must be a positive whole number"},
		{name: "max fractional", arg: map[string]any{"member": "watchers", "max": float64(1.5)}, err: "max must be a positive whole number"},
		{name: "max string", arg: map[string]any{"member": "watchers", "max": "10"}, err: "max must be a positive whole number"},
		{name: "max without member", arg: map[string]any{"max": float64(10)}, err: "max applies to a member-list operation, and member is not set"},
		{name: "overridePermission without by even with member", arg: map[string]any{"member": "watchers", "overridePermission": "issues.admin"}, err: "overridePermission lifts a row rule"},
		{name: "unknown key", arg: map[string]any{"member": "watchers", "extra": true}, err: "takes by, overridePermission, member, of, max, batch, export and deleted, not extra"},
	} {
		t.Run("decorator/"+tc.name, func(t *testing.T) {
			op := &ir.FieldDef{Name: "testOp"}
			err := dec.Apply(registry.Node{Field: op}, []any{tc.arg}, registry.Site{})
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("Apply() error = %v, want substring %q", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Apply() unexpected error: %v", err)
			}
			if !reflect.DeepEqual(op.TableOperation, tc.want) {
				t.Errorf("TableOperation = %+v, want %+v", op.TableOperation, tc.want)
			}
		})
	}

	// 3. Verifier checks over fixture-tracker-db / fixture-tracker-api.
	loaded, trackerDB := loadTracker(t)
	uuid := ir.TypeRef{Name: "Identity.UUID"}

	checkMemberOp := func(
		dbEdit func(db *ir.Schema),
		op *ir.FieldDef,
	) (*ir.FieldDef, []string) {
		db := copyOf(t, trackerDB)
		if dbEdit != nil {
			dbEdit(db)
		}
		api := copyOf(t, loaded)
		api.OperationSets[0].Operations = append(api.OperationSets[0].Operations, op)
		res := verify.CheckTableOperations(api, verify.Input{Database: db})
		var errs []string
		for _, d := range res.Errors {
			errs = append(errs, d.Error())
		}
		return op, errs
	}

	// Valid PUT + parents + of: "caller" + by + max.
	op, errs := checkMemberOp(nil, &ir.FieldDef{
		Name:       "watchTeamIssue",
		HTTPMethod: "PUT",
		RestPath:   "teams/{teamId}/issues/{id}/watch",
		Auth:       true,
		Required:   true,
		Arguments: []*ir.ArgumentDef{
			{Name: "teamId", TypeRef: uuid, Required: true},
			{Name: "id", TypeRef: uuid, Required: true},
		},
		TypeRef: ir.TypeRef{Name: "WatchedIssueView"},
		TableOperation: &ir.TableOperation{
			Member:             "watchers",
			Of:                 ir.TableOperationOfCaller,
			Max:                20,
			By:                 []string{"createdBy"},
			OverridePermission: "issues.write",
		},
	})
	if len(errs) != 0 {
		t.Fatalf("valid PUT with parent + of:caller + by + max: %v", errs)
	}
	wantParentOp := &ir.TableOperation{
		Kind:               ir.TableOperationAdd,
		Database:           "fixture-tracker-db",
		Type:               "Issue",
		Key:                "id",
		Parents:            []ir.TableOperationParent{{Param: "teamId", Relation: "team"}},
		Member:             "watchers",
		Of:                 ir.TableOperationOfCaller,
		Max:                20,
		By:                 []string{"createdBy"},
		OverridePermission: "issues.write",
	}
	if !reflect.DeepEqual(op.TableOperation, wantParentOp) {
		t.Errorf("filled PUT op = %+v, want %+v", op.TableOperation, wantParentOp)
	}

	// Valid DELETE + parents + {member} + by.
	op, errs = checkMemberOp(nil, &ir.FieldDef{
		Name:       "removeTeamIssueWatcher",
		HTTPMethod: "DELETE",
		RestPath:   "teams/{teamId}/issues/{id}/watchers/{member}",
		Auth:       true,
		Required:   true,
		Arguments: []*ir.ArgumentDef{
			{Name: "teamId", TypeRef: uuid, Required: true},
			{Name: "id", TypeRef: uuid, Required: true},
			{Name: "member", TypeRef: uuid, Required: true},
		},
		TypeRef: ir.TypeRef{Name: "WatchedIssueView"},
		TableOperation: &ir.TableOperation{
			Member: "watchers",
			By:     []string{"watchers"},
		},
	})
	if len(errs) != 0 {
		t.Fatalf("valid DELETE with parent + {member} + by: %v", errs)
	}
	wantRemoveOp := &ir.TableOperation{
		Kind:     ir.TableOperationRemove,
		Database: "fixture-tracker-db",
		Type:     "Issue",
		Key:      "id",
		Parents:  []ir.TableOperationParent{{Param: "teamId", Relation: "team"}},
		Member:   "watchers",
		By:       []string{"watchers"},
	}
	if !reflect.DeepEqual(op.TableOperation, wantRemoveOp) {
		t.Errorf("filled DELETE op = %+v, want %+v", op.TableOperation, wantRemoveOp)
	}

	// Negative verifier cases.
	for _, tc := range []struct {
		name   string
		dbEdit func(db *ir.Schema)
		op     *ir.FieldDef
		want   string
	}{
		{
			name: "GET with member refused",
			op: &ir.FieldDef{
				Name: "badGet", HTTPMethod: "GET", RestPath: "issues/{id}/watchers", Auth: true, Required: true,
				Arguments:      []*ir.ArgumentDef{{Name: "id", TypeRef: uuid, Required: true}},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Member: "watchers", Of: "caller"},
			},
			want: `adds or removes a member of an ID list on PUT or DELETE, not GET`,
		},
		{
			name: "POST with member refused",
			op: &ir.FieldDef{
				Name: "badPost", HTTPMethod: "POST", RestPath: "issues/{id}/watchers", Auth: true, Required: true,
				Arguments:      []*ir.ArgumentDef{{Name: "id", TypeRef: uuid, Required: true}},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Member: "watchers", Of: "caller"},
			},
			want: `adds or removes a member of an ID list on PUT or DELETE, not POST`,
		},
		{
			name: "PATCH with member refused",
			op: &ir.FieldDef{
				Name: "badPatch", HTTPMethod: "PATCH", RestPath: "issues/{id}/watchers", Auth: true, Required: true,
				Arguments:      []*ir.ArgumentDef{{Name: "id", TypeRef: uuid, Required: true}},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Member: "watchers", Of: "caller"},
			},
			want: `adds or removes a member of an ID list on PUT or DELETE, not PATCH`,
		},
		{
			name: "PUT with list result refused",
			op: &ir.FieldDef{
				Name: "badPutList", HTTPMethod: "PUT", RestPath: "issues/{id}/watch", Auth: true, Required: true,
				Arguments:      []*ir.ArgumentDef{{Name: "id", TypeRef: uuid, Required: true}},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView", IsArray: true},
				TableOperation: &ir.TableOperation{Member: "watchers", Of: "caller"},
			},
			want: `adds to Issue.watchers and answers its view, not a list`,
		},
		{
			name: "PUT without key refused",
			op: &ir.FieldDef{
				Name: "badPutNoKey", HTTPMethod: "PUT", RestPath: "issues/watch", Auth: true, Required: true,
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Member: "watchers", Of: "caller"},
			},
			want: `its path holds no {id}, the table's key`,
		},
		{
			name: "DELETE with member and list result refused",
			op: &ir.FieldDef{
				Name: "badDelList", HTTPMethod: "DELETE", RestPath: "issues/{id}/watch", Auth: true, Required: true,
				Arguments:      []*ir.ArgumentDef{{Name: "id", TypeRef: uuid, Required: true}},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView", IsArray: true},
				TableOperation: &ir.TableOperation{Member: "watchers", Of: "caller"},
			},
			want: `removes from Issue.watchers and answers its view, not a list`,
		},
		{
			name: "DELETE with member without key refused",
			op: &ir.FieldDef{
				Name: "badDelNoKey", HTTPMethod: "DELETE", RestPath: "issues/watch", Auth: true, Required: true,
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Member: "watchers", Of: "caller"},
			},
			want: `its path holds no {id}, the table's key`,
		},
		{
			name: "max on DELETE refused",
			op: &ir.FieldDef{
				Name: "badMaxOnDelete", HTTPMethod: "DELETE", RestPath: "issues/{id}/watch", Auth: true, Required: true,
				Arguments:      []*ir.ArgumentDef{{Name: "id", TypeRef: uuid, Required: true}},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Member: "watchers", Of: "caller", Max: 10},
			},
			want: `max applies only to an add (PUT) @tableOperation, not a remove (DELETE)`,
		},
		{
			name: "negative max refused",
			op: &ir.FieldDef{
				Name: "badNegMax", HTTPMethod: "PUT", RestPath: "issues/{id}/watch", Auth: true, Required: true,
				Arguments:      []*ir.ArgumentDef{{Name: "id", TypeRef: uuid, Required: true}},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Member: "watchers", Of: "caller", Max: -1},
			},
			want: `max must be a positive whole number`,
		},
		{
			name: "invalid of refused",
			op: &ir.FieldDef{
				Name: "badOf", HTTPMethod: "PUT", RestPath: "issues/{id}/watch", Auth: true, Required: true,
				Arguments:      []*ir.ArgumentDef{{Name: "id", TypeRef: uuid, Required: true}},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Member: "watchers", Of: "other"},
			},
			want: `of must be "caller"`,
		},
		{
			name: "of without member refused",
			op: &ir.FieldDef{
				Name: "badOfNoMember", HTTPMethod: "GET", RestPath: "issues/{id}", Auth: true, Required: true,
				Arguments:      []*ir.ArgumentDef{{Name: "id", TypeRef: uuid, Required: true}},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Of: "caller"},
			},
			want: `names of "caller" without member`,
		},
		{
			name: "max without member refused",
			op: &ir.FieldDef{
				Name: "badMaxNoMember", HTTPMethod: "GET", RestPath: "issues/{id}", Auth: true, Required: true,
				Arguments:      []*ir.ArgumentDef{{Name: "id", TypeRef: uuid, Required: true}},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Max: 10},
			},
			want: `names max 10 without member`,
		},
		{
			name: "of:caller forbids {member} path param",
			op: &ir.FieldDef{
				Name: "badCallerWithMember", HTTPMethod: "PUT", RestPath: "issues/{id}/watchers/{member}", Auth: true, Required: true,
				Arguments: []*ir.ArgumentDef{
					{Name: "id", TypeRef: uuid, Required: true},
					{Name: "member", TypeRef: uuid, Required: true},
				},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Member: "watchers", Of: "caller"},
			},
			want: `must not hold {member}`,
		},
		{
			name: "of:caller requires authenticated caller",
			op: &ir.FieldDef{
				Name: "badCallerNoAuth", HTTPMethod: "PUT", RestPath: "issues/{id}/watch", Auth: false, Required: true,
				Arguments:      []*ir.ArgumentDef{{Name: "id", TypeRef: uuid, Required: true}},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Member: "watchers", Of: "caller"},
			},
			want: `operates on the caller's subject, and the route admits a request with none`,
		},
		{
			name: "missing {member} path param when of is empty",
			op: &ir.FieldDef{
				Name: "badMissingMember", HTTPMethod: "PUT", RestPath: "issues/{id}/watchers", Auth: true, Required: true,
				Arguments:      []*ir.ArgumentDef{{Name: "id", TypeRef: uuid, Required: true}},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Member: "watchers"},
			},
			want: `requires path parameter {member}`,
		},
		{
			name: "{member} wrong scalar type",
			op: &ir.FieldDef{
				Name: "badMemberType", HTTPMethod: "PUT", RestPath: "issues/{id}/watchers/{member}", Auth: true, Required: true,
				Arguments: []*ir.ArgumentDef{
					{Name: "id", TypeRef: uuid, Required: true},
					{Name: "member", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
				},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Member: "watchers"},
			},
			want: `path parameter member holds string, and Issue.watchers holds elements of Identity.UUID`,
		},
		{
			name: "{member} array type refused",
			op: &ir.FieldDef{
				Name: "badMemberArray", HTTPMethod: "PUT", RestPath: "issues/{id}/watchers/{member}", Auth: true, Required: true,
				Arguments: []*ir.ArgumentDef{
					{Name: "id", TypeRef: uuid, Required: true},
					{Name: "member", TypeRef: ir.TypeRef{Name: "Identity.UUID", IsArray: true}, Required: true},
				},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Member: "watchers"},
			},
			want: `path parameter member holds Identity.UUID[], and Issue.watchers holds elements of Identity.UUID`,
		},
		{
			name: "{member} nullable type refused",
			op: &ir.FieldDef{
				Name: "badMemberNullable", HTTPMethod: "DELETE", RestPath: "issues/{id}/watchers/{member}", Auth: true, Required: true,
				Arguments: []*ir.ArgumentDef{
					{Name: "id", TypeRef: uuid, Required: true},
					{Name: "member", TypeRef: uuid, Required: false},
				},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Member: "watchers"},
			},
			want: `path parameter member holds Nullable<Identity.UUID>, and Issue.watchers holds elements of Identity.UUID`,
		},
		{
			name: "body argument refused on add",
			op: &ir.FieldDef{
				Name: "badAddBody", HTTPMethod: "PUT", RestPath: "issues/{id}/watch", Auth: true, Required: true,
				Arguments: []*ir.ArgumentDef{
					{Name: "id", TypeRef: uuid, Required: true},
					{Name: "note", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
				},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Member: "watchers", Of: "caller"},
			},
			want: `argument note is a body argument, and a add takes none`,
		},
		{
			name: "body argument refused on remove",
			op: &ir.FieldDef{
				Name: "badRemoveBody", HTTPMethod: "DELETE", RestPath: "issues/{id}/watch", Auth: true, Required: true,
				Arguments: []*ir.ArgumentDef{
					{Name: "id", TypeRef: uuid, Required: true},
					{Name: "reason", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
				},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Member: "watchers", Of: "caller"},
			},
			want: `argument reason is a body argument, and a remove takes none`,
		},
		{
			name: "missing column refused",
			op: &ir.FieldDef{
				Name: "badUnknownCol", HTTPMethod: "PUT", RestPath: "issues/{id}/watch", Auth: true, Required: true,
				Arguments:      []*ir.ArgumentDef{{Name: "id", TypeRef: uuid, Required: true}},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Member: "ghosts", Of: "caller"},
			},
			want: `member "ghosts" is no column of Issue`,
		},
		{
			name: "relation column refused",
			op: &ir.FieldDef{
				Name: "badRelCol", HTTPMethod: "PUT", RestPath: "issues/{id}/watch", Auth: true, Required: true,
				Arguments:      []*ir.ArgumentDef{{Name: "id", TypeRef: uuid, Required: true}},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Member: "assigneeId", Of: "caller"},
			},
			want: `member "assigneeId" names a relation of Issue`,
		},
		{
			name: "non-list string column refused",
			op: &ir.FieldDef{
				Name: "badNonList", HTTPMethod: "PUT", RestPath: "issues/{id}/watch", Auth: true, Required: true,
				Arguments:      []*ir.ArgumentDef{{Name: "id", TypeRef: uuid, Required: true}},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Member: "title", Of: "caller"},
			},
			want: `not a native UUID-like ID-list column`,
		},
		{
			name: "string array (non-UUID) refused",
			dbEdit: func(db *ir.Schema) {
				db.Types["Issue"].Fields = append(db.Types["Issue"].Fields, &ir.FieldDef{
					Name: "tags", TypeRef: ir.TypeRef{Name: "string", IsArray: true},
				})
			},
			op: &ir.FieldDef{
				Name: "badStringArray", HTTPMethod: "PUT", RestPath: "issues/{id}/watch", Auth: true, Required: true,
				Arguments:      []*ir.ArgumentDef{{Name: "id", TypeRef: uuid, Required: true}},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Member: "tags", Of: "caller"},
			},
			want: `not a native UUID-like ID-list column`,
		},
		{
			name: "2D UUID array refused",
			dbEdit: func(db *ir.Schema) {
				db.Types["Issue"].Fields = append(db.Types["Issue"].Fields, &ir.FieldDef{
					Name: "matrix", TypeRef: ir.TypeRef{Name: "Identity.UUID", IsArray: true, IsArrayOfArrays: true},
				})
			},
			op: &ir.FieldDef{
				Name: "bad2DArray", HTTPMethod: "PUT", RestPath: "issues/{id}/watch", Auth: true, Required: true,
				Arguments:      []*ir.ArgumentDef{{Name: "id", TypeRef: uuid, Required: true}},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Member: "matrix", Of: "caller"},
			},
			want: `not a native UUID-like ID-list column`,
		},
		{
			name: "jsonField UUID array refused",
			dbEdit: func(db *ir.Schema) {
				db.Types["Issue"].Fields = append(db.Types["Issue"].Fields, &ir.FieldDef{
					Name: "jsonIds", TypeRef: ir.TypeRef{Name: "Identity.UUID", IsArray: true}, JsonField: true,
				})
			},
			op: &ir.FieldDef{
				Name: "badJsonIds", HTTPMethod: "PUT", RestPath: "issues/{id}/watch", Auth: true, Required: true,
				Arguments:      []*ir.ArgumentDef{{Name: "id", TypeRef: uuid, Required: true}},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Member: "jsonIds", Of: "caller"},
			},
			want: `not a native UUID-like ID-list column`,
		},
		{
			name: "key column refused",
			op: &ir.FieldDef{
				Name: "badKeyCol", HTTPMethod: "PUT", RestPath: "issues/{id}/watch", Auth: true, Required: true,
				Arguments:      []*ir.ArgumentDef{{Name: "id", TypeRef: uuid, Required: true}},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Member: "id", Of: "caller"},
			},
			want: `member "id" is the key of Issue`,
		},
		{
			name: "audit column refused",
			op: &ir.FieldDef{
				Name: "badAuditCol", HTTPMethod: "PUT", RestPath: "issues/{id}/watch", Auth: true, Required: true,
				Arguments:      []*ir.ArgumentDef{{Name: "id", TypeRef: uuid, Required: true}},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Member: "createdBy", Of: "caller"},
			},
			want: `member "createdBy" is an audit field of Issue`,
		},
		{
			name: "internal column refused",
			dbEdit: func(db *ir.Schema) {
				db.Types["Issue"].Fields = append(db.Types["Issue"].Fields, &ir.FieldDef{
					Name: "internalIds", TypeRef: ir.TypeRef{Name: "Identity.UUID", IsArray: true}, InternalMetadata: true,
				})
			},
			op: &ir.FieldDef{
				Name: "badInternalCol", HTTPMethod: "PUT", RestPath: "issues/{id}/watch", Auth: true, Required: true,
				Arguments:      []*ir.ArgumentDef{{Name: "id", TypeRef: uuid, Required: true}},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Member: "internalIds", Of: "caller"},
			},
			want: `member "internalIds" is internal metadata of Issue`,
		},
		{
			name: "secret UUID array refused",
			dbEdit: func(db *ir.Schema) {
				db.Types["Issue"].Fields = append(db.Types["Issue"].Fields, &ir.FieldDef{
					Name: "secretIds", TypeRef: ir.TypeRef{Name: "Identity.UUID", IsArray: true}, Secret: true,
				})
			},
			op: &ir.FieldDef{
				Name: "badSecretCol", HTTPMethod: "PUT", RestPath: "issues/{id}/watch", Auth: true, Required: true,
				Arguments:      []*ir.ArgumentDef{{Name: "id", TypeRef: uuid, Required: true}},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Member: "secretIds", Of: "caller"},
			},
			want: `member "secretIds" is @secret`,
		},
		{
			name: "encrypted UUID array refused",
			dbEdit: func(db *ir.Schema) {
				db.Types["Issue"].Fields = append(db.Types["Issue"].Fields, &ir.FieldDef{
					Name: "encryptedIds", TypeRef: ir.TypeRef{Name: "Identity.UUID", IsArray: true}, EncryptedAtRest: true,
				})
			},
			op: &ir.FieldDef{
				Name: "badEncryptedCol", HTTPMethod: "PUT", RestPath: "issues/{id}/watch", Auth: true, Required: true,
				Arguments:      []*ir.ArgumentDef{{Name: "id", TypeRef: uuid, Required: true}},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Member: "encryptedIds", Of: "caller"},
			},
			want: `member "encryptedIds" is encrypted`,
		},
		{
			name: "behavior-owned UUID array refused",
			dbEdit: func(db *ir.Schema) {
				db.Types["Issue"].Fields = append(db.Types["Issue"].Fields, &ir.FieldDef{
					Name:     "ownedIds",
					TypeRef:  ir.TypeRef{Name: "Identity.UUID", IsArray: true},
					Behavior: &ir.FieldBehavior{Use: "seats", Behavior: "Seats", Field: "ownedIds"},
				})
			},
			op: &ir.FieldDef{
				Name: "badOwnedCol", HTTPMethod: "PUT", RestPath: "issues/{id}/watch", Auth: true, Required: true,
				Arguments:      []*ir.ArgumentDef{{Name: "id", TypeRef: uuid, Required: true}},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Member: "ownedIds", Of: "caller"},
			},
			want: `member "ownedIds" is owned by a behavior of Issue`,
		},
		{
			name: "behavior-anchored UUID array refused",
			dbEdit: func(db *ir.Schema) {
				db.Types["Issue"].Behaviors = append(db.Types["Issue"].Behaviors, ir.BehaviorRef{
					Name:  "Seats",
					Field: "watchers",
				})
			},
			op: &ir.FieldDef{
				Name: "badAnchoredCol", HTTPMethod: "PUT", RestPath: "issues/{id}/watch", Auth: true, Required: true,
				Arguments:      []*ir.ArgumentDef{{Name: "id", TypeRef: uuid, Required: true}},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Member: "watchers", Of: "caller"},
			},
			want: `member "watchers" is owned by a behavior of Issue`,
		},
	} {
		t.Run("verify/"+tc.name, func(t *testing.T) {
			_, errs := checkMemberOp(tc.dbEdit, tc.op)
			if len(errs) == 0 || !strings.Contains(strings.Join(errs, "\n"), tc.want) {
				t.Errorf("errors = %q, want substring %q", errs, tc.want)
			}
		})
	}

	// 4. @audience table: audienceNamed is allowed, effectiveAudience is refused!
	services := filepath.Join("..", "internal", "loader", "tsreader", "testdata", "services")
	accessDB, err := LoadService(filepath.Join(services, "fixture-access-db"))
	if err != nil {
		t.Fatalf("load fixture-access-db: %v", err)
	}
	accessAPI, err := LoadService(filepath.Join(services, "fixture-access-api"))
	if err != nil {
		t.Fatalf("load fixture-access-api: %v", err)
	}
	checkAudienceMember := func(member string) []string {
		api := copyOf(t, accessAPI)
		api.OperationSets[0].Operations = append(api.OperationSets[0].Operations, &ir.FieldDef{
			Name:       "shareFolder",
			HTTPMethod: "PUT",
			RestPath:   "folders/{id}/share/{member}",
			Auth:       true,
			Required:   true,
			Arguments: []*ir.ArgumentDef{
				{Name: "id", TypeRef: uuid, Required: true},
				{Name: "member", TypeRef: uuid, Required: true},
			},
			TypeRef:        ir.TypeRef{Name: "FolderView"},
			TableOperation: &ir.TableOperation{Member: member},
		})
		var errs []string
		for _, d := range verify.CheckTableOperations(api, verify.Input{Database: accessDB}).Errors {
			errs = append(errs, d.Error())
		}
		return errs
	}
	if errs := checkAudienceMember(ir.AudienceNamedField); len(errs) != 0 {
		t.Errorf("audienceNamed should be allowed, got errors: %v", errs)
	}
	if errs := checkAudienceMember(ir.EffectiveAudienceField); len(errs) != 1 || !strings.Contains(errs[0], `trigger-maintained`) {
		t.Errorf("effectiveAudience should be refused as trigger-maintained, got: %v", errs)
	}

	// 5. Projection refuses add/remove.
	finDB, err := LoadService(filepath.Join(services, "fixture-finances-db"))
	if err != nil {
		t.Fatalf("load fixture-finances-db: %v", err)
	}
	finAPI, err := LoadService(filepath.Join(services, "fixture-finances-api"))
	if err != nil {
		t.Fatalf("load fixture-finances-api: %v", err)
	}
	projAPI := copyOf(t, finAPI)
	projAPI.OperationSets[0].Operations = append(projAPI.OperationSets[0].Operations, &ir.FieldDef{
		Name:           "addProjMember",
		HTTPMethod:     "PUT",
		RestPath:       "transactions/{id}/watch",
		Auth:           true,
		Required:       true,
		Arguments:      []*ir.ArgumentDef{{Name: "id", TypeRef: uuid, Required: true}},
		TypeRef:        ir.TypeRef{Name: "TransactionView"},
		TableOperation: &ir.TableOperation{Member: "id", Of: "caller"},
	})
	projRes := verify.CheckTableOperations(projAPI, verify.Input{Database: finDB})
	if len(projRes.Errors) == 0 || !strings.Contains(projRes.Errors[0].Error(), "a projection, which is read-only; a add writes a table") {
		t.Errorf("projection add errors = %v, want projection read-only error", projRes.Errors)
	}
}

// TestTableOperationNestedViewsAndPutUpsert verifies the #679 verifier rules:
// nested @source views populate TableOperation.Include (to-one, one-to-many,
// recursive, rejecting cycles, wrong targets, and @computed inside nested
// views), and non-member PUT operations resolve to TableOperationUpsert.
func TestTableOperationNestedViewsAndPutUpsert(t *testing.T) {
	loaded, db := loadTracker(t)
	uuid := ir.TypeRef{Name: "Identity.UUID"}

	// 1. Valid nested view: IssueDetailView includes to-one team (TeamView) and
	// one-to-many comments (CommentWithAuthorView -> author: MemberView).
	api := copyOf(t, loaded)
	api.Types["CommentWithAuthorView"] = &ir.TypeDef{
		Name:   "CommentWithAuthorView",
		Role:   ir.RoleAPIView,
		Source: &ir.SourceRef{Target: "fixture-tracker-db.Comment"},
		Fields: []*ir.FieldDef{
			{Name: "id", Required: true, TypeRef: uuid},
			{Name: "body", Required: true, TypeRef: ir.TypeRef{Name: "string"}},
		},
	}
	api.Types["IssueDetailView"] = &ir.TypeDef{
		Name:   "IssueDetailView",
		Role:   ir.RoleAPIView,
		Source: &ir.SourceRef{Target: "fixture-tracker-db.Issue"},
		Fields: []*ir.FieldDef{
			{Name: "id", Required: true, TypeRef: uuid},
			{Name: "title", Required: true, TypeRef: ir.TypeRef{Name: "string"}},
			{Name: "team", Required: true, TypeRef: ir.TypeRef{Name: "TeamView"}},
			{Name: "comments", Required: true, TypeRef: ir.TypeRef{Name: "CommentWithAuthorView", IsArray: true}},
		},
	}
	getDetail := &ir.FieldDef{
		Name:           "getIssueDetail",
		HTTPMethod:     "GET",
		RestPath:       "issues/{id}/detail",
		Auth:           true,
		Required:       true,
		Arguments:      []*ir.ArgumentDef{{Name: "id", TypeRef: uuid, Required: true}},
		TypeRef:        ir.TypeRef{Name: "IssueDetailView"},
		TableOperation: &ir.TableOperation{},
	}
	putTeam := &ir.FieldDef{
		Name:       "putTeam",
		HTTPMethod: "PUT",
		RestPath:   "teams/{id}",
		Auth:       true,
		Required:   true,
		Arguments: []*ir.ArgumentDef{
			{Name: "id", TypeRef: uuid, Required: true},
			{Name: "input", TypeRef: ir.TypeRef{Name: "CreateTeamInput"}, Required: true},
		},
		TypeRef:        ir.TypeRef{Name: "TeamView"},
		TableOperation: &ir.TableOperation{},
	}
	api.OperationSets[0].Operations = append(api.OperationSets[0].Operations, getDetail, putTeam)
	res := verify.CheckTableOperations(api, verify.Input{Database: db})
	if len(res.Errors) != 0 {
		t.Fatalf("unexpected errors for valid nested view and PUT upsert: %v", res.Errors)
	}
	if putTeam.TableOperation.Kind != ir.TableOperationUpsert || putTeam.TableOperation.Key != "id" || putTeam.TableOperation.Input != "input" {
		t.Errorf("putTeam.TableOperation = %+v, want upsert key=id input=input", putTeam.TableOperation)
	}
	if len(getDetail.TableOperation.Include) != 2 {
		t.Fatalf("getDetail.TableOperation.Include = %+v, want 2 includes", getDetail.TableOperation.Include)
	}
	if got := getDetail.TableOperation.Include[0]; got.Field != "team" || got.Type != "Team" || got.View != "TeamView" || got.Many {
		t.Errorf("include[0] = %+v, want team->Team/TeamView (to-one)", got)
	}
	if got := getDetail.TableOperation.Include[1]; got.Field != "comments" || got.Type != "Comment" || got.View != "CommentWithAuthorView" || !got.Many {
		t.Errorf("include[1] = %+v, want comments->Comment/CommentWithAuthorView (many)", got)
	}

	// 2. Cycle detection: CycleIssueView -> comments -> CycleCommentView -> issue -> CycleIssueView.
	cycAPI := copyOf(t, loaded)
	cycAPI.Types["CycleIssueView"] = &ir.TypeDef{
		Name:   "CycleIssueView",
		Role:   ir.RoleAPIView,
		Source: &ir.SourceRef{Target: "fixture-tracker-db.Issue"},
		Fields: []*ir.FieldDef{
			{Name: "id", Required: true, TypeRef: uuid},
			{Name: "comments", Required: true, TypeRef: ir.TypeRef{Name: "CycleCommentView", IsArray: true}},
		},
	}
	cycAPI.Types["CycleCommentView"] = &ir.TypeDef{
		Name:   "CycleCommentView",
		Role:   ir.RoleAPIView,
		Source: &ir.SourceRef{Target: "fixture-tracker-db.Comment"},
		Fields: []*ir.FieldDef{
			{Name: "id", Required: true, TypeRef: uuid},
			{Name: "issue", Required: true, TypeRef: ir.TypeRef{Name: "CycleIssueView"}},
		},
	}
	cycAPI.OperationSets[0].Operations = append(cycAPI.OperationSets[0].Operations, &ir.FieldDef{
		Name:           "getCycleIssue",
		HTTPMethod:     "GET",
		RestPath:       "cycle-issues/{id}",
		Auth:           true,
		Required:       true,
		Arguments:      []*ir.ArgumentDef{{Name: "id", TypeRef: uuid, Required: true}},
		TypeRef:        ir.TypeRef{Name: "CycleIssueView"},
		TableOperation: &ir.TableOperation{},
	})
	cycRes := verify.CheckTableOperations(cycAPI, verify.Input{Database: db})
	if len(cycRes.Errors) == 0 || !strings.Contains(cycRes.Errors[0].Error(), "cycle") {
		t.Errorf("cyclic nested view errors = %v, want cycle error", cycRes.Errors)
	}

	// 3. Wrong @source target on nested field (team typed as MemberView instead of TeamView).
	badTargetAPI := copyOf(t, loaded)
	badTargetAPI.Types["BadNestedView"] = &ir.TypeDef{
		Name:   "BadNestedView",
		Role:   ir.RoleAPIView,
		Source: &ir.SourceRef{Target: "fixture-tracker-db.Issue"},
		Fields: []*ir.FieldDef{
			{Name: "id", Required: true, TypeRef: uuid},
			{Name: "team", Required: true, TypeRef: ir.TypeRef{Name: "MemberView"}},
		},
	}
	badTargetAPI.OperationSets[0].Operations = append(badTargetAPI.OperationSets[0].Operations, &ir.FieldDef{
		Name:           "getBadNested",
		HTTPMethod:     "GET",
		RestPath:       "bad-nested/{id}",
		Auth:           true,
		Required:       true,
		Arguments:      []*ir.ArgumentDef{{Name: "id", TypeRef: uuid, Required: true}},
		TypeRef:        ir.TypeRef{Name: "BadNestedView"},
		TableOperation: &ir.TableOperation{},
	})
	badTargetRes := verify.CheckTableOperations(badTargetAPI, verify.Input{Database: db})
	if len(badTargetRes.Errors) == 0 || !strings.Contains(badTargetRes.Errors[0].Error(), "Member") {
		t.Errorf("wrong nested target errors = %v, want Member mismatch error", badTargetRes.Errors)
	}

	// 4. PUT on a projection is refused as read-only.
	services := filepath.Join("..", "internal", "loader", "tsreader", "testdata", "services")
	finDB, err := LoadService(filepath.Join(services, "fixture-finances-db"))
	if err != nil {
		t.Fatalf("load fixture-finances-db: %v", err)
	}
	finAPI, err := LoadService(filepath.Join(services, "fixture-finances-api"))
	if err != nil {
		t.Fatalf("load fixture-finances-api: %v", err)
	}
	putProjAPI := copyOf(t, finAPI)
	putProjAPI.OperationSets[0].Operations = append(putProjAPI.OperationSets[0].Operations, &ir.FieldDef{
		Name:       "putProjectionRow",
		HTTPMethod: "PUT",
		RestPath:   "transactions/{id}",
		Auth:       true,
		Required:   true,
		Arguments: []*ir.ArgumentDef{
			{Name: "id", TypeRef: uuid, Required: true},
			{Name: "input", TypeRef: ir.TypeRef{Name: "TransactionView"}, Required: true},
		},
		TypeRef:        ir.TypeRef{Name: "TransactionView"},
		TableOperation: &ir.TableOperation{},
	})
	putProjRes := verify.CheckTableOperations(putProjAPI, verify.Input{Database: finDB})
	if len(putProjRes.Errors) == 0 || !strings.Contains(putProjRes.Errors[0].Error(), "a projection, which is read-only") {
		t.Errorf("PUT on projection errors = %v, want projection read-only error", putProjRes.Errors)
	}
}
