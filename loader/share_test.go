package loader

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/shareops"
	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

const plBuildFixtures = "../internal/loader/tsreader/testdata/services/"

// plBuildDB loads one of the databases of #1360's links, guests and
// mentions, with no warning.
func plBuildDB(t *testing.T, name string) *ir.Schema {
	t.Helper()
	db, err := LoadService(filepath.FromSlash(plBuildFixtures+name), WithWarnings(func(d *verify.Diagnostic) {
		t.Errorf("%s warns: %s", name, d.Msg)
	}))
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func plBuildAPI(t *testing.T) (api, db *ir.Schema) {
	t.Helper()
	db = plBuildDB(t, "fixture-share-db")
	api, err := LoadService(filepath.FromSlash(plBuildFixtures+"fixture-share-api"), WithDependencyLoader(func(string) (*ir.Schema, error) { return db, nil }))
	if err != nil {
		t.Fatal(err)
	}
	return api, db
}

func plBuildFieldNames(td *ir.TypeDef) []string {
	var out []string
	for _, fd := range td.Fields {
		out = append(out, fd.Name)
	}
	return out
}

// A parallel build shares one cached database across the APIs it hydrates.
func TestShareOperationsHydrateSeparateScalars(t *testing.T) {
	db := ir.NewSchema("db", ir.SchemaKindDB)
	const uuid = "Identity.UUID"
	db.Scalars[uuid] = &ir.ScalarDef{Name: uuid, TypeMappings: map[string]string{"go": "database"}}
	db.Types["Page"] = &ir.TypeDef{
		Name: "Page", Audience: &ir.AudienceDef{},
		Fields: []*ir.FieldDef{{Name: "id", Key: true, TypeRef: ir.TypeRef{Name: uuid}}},
	}
	db.Types["Links"] = &ir.TypeDef{Name: "Links", ShareLinks: &ir.ShareLinksDef{}}
	db.Types["Invitations"] = &ir.TypeDef{Name: "Invitations", Invitations: &ir.InvitationsDef{}}
	catalog := registry.CoreScalars()
	for _, set := range []*ir.OperationSet{
		{Name: "PageLinks", ShareLinkOperations: &ir.ShareLinkOperationsConfig{Type: "Page"}},
		{Name: "PageInvitations", InvitationOperations: &ir.InvitationOperationsConfig{Type: "Page"}},
	} {
		t.Run(set.Name, func(t *testing.T) {
			t.Parallel()
			api := ir.NewSchema(set.Name, ir.SchemaKindAPI)
			api.OperationSets = []*ir.OperationSet{set}
			if _, err := shareops.Expand(api, db, &registry.Registry{}); err != nil {
				t.Fatal(err)
			}
			if def := api.Scalars[uuid]; def == nil || def.TypeMappings["go"] != "database" {
				t.Fatalf("missing database mapping before hydration: %+v", def)
			}
			if err := HydrateScalars(api, catalog); err != nil {
				t.Fatal(err)
			}
			if got := api.Scalars[uuid].TypeMappings["go"]; got == "" || got == "database" {
				t.Errorf("API mapping after hydration = %q", got)
			}
			if got := db.Scalars[uuid].TypeMappings["go"]; got != "database" {
				t.Errorf("hydrating the API changed the database mapping to %q", got)
			}
		})
	}
}

// TestPlBuildShareTablesFilled: the classes hold the fields the build fills,
// beside a key; a link's hash is unique; one address has one open
// invitation to a row; and the membership and the user say who is a guest.
func TestPlBuildShareTablesFilled(t *testing.T) {
	for _, name := range []string{"fixture-share-db", "fixture-share-plain-db"} {
		db := plBuildDB(t, name)
		links, invitations := db.ShareLinksTable(), db.InvitationsTable()
		if links == nil || invitations == nil {
			t.Fatalf("%s has no links or no invitations", name)
		}
		if got, want := plBuildFieldNames(links), append([]string{"id"}, ir.ShareLinkFields...); !slices.Equal(got, want) {
			t.Errorf("%s: links hold %v, want %v", name, got, want)
		}
		if got, want := plBuildFieldNames(invitations), append([]string{"id"}, ir.InvitationFields...); !slices.Equal(got, want) {
			t.Errorf("%s: invitations hold %v, want %v", name, got, want)
		}
		hash := slices.IndexFunc(links.Fields, func(fd *ir.FieldDef) bool { return fd.Name == ir.ShareLinkTokenHashField })
		if !links.Fields[hash].Unique {
			t.Errorf("%s: a token's hash is not unique", name)
		}
		if open := invitations.Indexes[0]; !open.Unique || open.Where != "accepted_at IS NULL AND revoked_at IS NULL" {
			t.Errorf("%s: the open invitations' index is %+v", name, open)
		}
		tenants := name == "fixture-share-db"
		for _, td := range []*ir.TypeDef{links, invitations, db.Types["PageMentionedPeople"], db.Types["PageMentions"]} {
			if td.TenantScoped != tenants {
				t.Errorf("%s: %s is tenant-scoped: %v", name, td.Name, td.TenantScoped)
			}
		}
		if tenants {
			members := db.TenantMembersTable()
			if got := members.Fields[len(members.Fields)-1]; got.Name != ir.TenantMemberGuestField || !got.Required || got.Default == nil || *got.Default != "false" {
				t.Errorf("the memberships' guest is %+v", got)
			}
		} else if db.UserTable().User.Guest != "guest" {
			t.Errorf("%s: the User trait names the guest %q", name, db.UserTable().User.Guest)
		}
		if got := plBuildFieldNames(db.Types["PageMentions"]); !slices.Equal(got, ir.MentionQueueFields) {
			t.Errorf("%s: a mention's message holds %v", name, got)
		}
		if got, want := plBuildFieldNames(db.Types["PageMentionedPeople"]), []string{"id", "page", "person", "mentionedAt", "removedAt"}; !slices.Equal(got, want) {
			t.Errorf("%s: the mentioned people hold %v, want %v", name, got, want)
		}
	}
}

// TestPlBuildShareOperations: the sets hold their operations, routed under
// the row, and only the lists are tools; no answer but a create's has a
// token, and none a hash.
func TestPlBuildShareOperations(t *testing.T) {
	api, _ := plBuildAPI(t)
	routes := map[string]string{}
	for _, set := range api.OperationSets {
		if !set.IsShareLinkOperations() && !set.IsInvitationOperations() && !set.IsRowFeatureOperations() {
			continue
		}
		for _, op := range set.Operations {
			tool := "-"
			if op.MCP != nil && !op.MCP.Hidden {
				tool = op.MCP.Handle
			}
			routes[set.Name+"."+op.Name] = op.HTTPMethod + " " + op.RestPath + " " + tool
			if !op.Auth {
				t.Errorf("%s.%s needs no caller", set.Name, op.Name)
			}
		}
	}
	for name, want := range map[string]string{
		"PageLinks.create":       "POST page/{id}/links -",
		"PageLinks.list":         "GET page/{id}/links page_list_links",
		"PageLinks.revoke":       "POST page/{id}/links/{link}/revoke -",
		"PageLinks.accept":       "POST page/links/accept -",
		"PageLinks.opened":       "GET page/links/opened -",
		"PageInvitations.invite": "POST page/{id}/invitations -",
		"PageInvitations.list":   "GET page/{id}/invitations page_list_invitations",
		"PageInvitations.revoke": "POST page/{id}/invitations/{invitation}/revoke -",
		"PageFeatures.mentions":  "GET page/{id}/mentions page_mentions",
		"PageFeatures.access":    "GET page/{id}/access page_access",
		"NoteFeatures.access":    "GET note/{id}/access note_access",
		"NoteLinks.opened":       "GET note/links/opened -",
	} {
		if routes[name] != want {
			t.Errorf("%s = %q, want %q", name, routes[name], want)
		}
	}
	for name, td := range api.Types {
		for _, field := range plBuildFieldNames(td) {
			if strings.Contains(strings.ToLower(field), "hash") && strings.HasPrefix(name, "RowShare") || field == "token" && name != "RowShareLinkCreated" && name != "RowShareLinkAcceptInput" {
				t.Errorf("%s answers %s", name, field)
			}
		}
	}
}

// TestPlBuildOpenToLinks is the whole list of what a link alone reaches in
// the fixture's API: an operation that joins it does so here, on purpose.
func TestPlBuildOpenToLinks(t *testing.T) {
	api, _ := plBuildAPI(t)
	var got []string
	for _, set := range api.OperationSets {
		for _, op := range set.Operations {
			if op.OpenToLinks {
				got = append(got, set.Name+"."+op.Name)
			}
			if op.AdmitsLink() != (op.OpenToLinks || op.Public) {
				t.Errorf("%s.%s: AdmitsLink = %v", set.Name, op.Name, op.AdmitsLink())
			}
		}
	}
	slices.Sort(got)
	want := []string{
		"NoteFeatures.access", "NoteLinks.opened", "Notes.getNote", "Notes.listNotes",
		"PageActions.commentsGetMessage", "PageActions.commentsListEdits", "PageActions.commentsListMessages", "PageActions.commentsListPinned",
		"PageActions.commentsListReactions", "PageActions.commentsPost", "PageActions.commentsReact", "PageActions.commentsView",
		"PageActions.treeAncestors", "PageActions.treeSubtree",
		"PageFeatures.access", "PageFeatures.backlinks", "PageFeatures.references", "PageLinks.opened",
		"Pages.countPages", "Pages.exportPages", "Pages.getPage", "Pages.listPages",
	}
	if !slices.Equal(got, want) {
		t.Errorf("open to a link alone:\n%q\nwant\n%q", got, want)
	}
}

// TestPlBuildShareOperationsRefusals: a set the expansion could not serve
// safely is refused before it is filled.
func TestPlBuildShareOperationsRefusals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(api, db *ir.Schema, links, invitations *ir.OperationSet)
		want   string
	}{
		{"an authored operation", func(_, _ *ir.Schema, links, _ *ir.OperationSet) {
			links.Operations = []*ir.FieldDef{{Name: "extra", TypeRef: ir.TypeRef{Name: "string"}}}
		}, "PageLinks: a @shareLinkOperations class has no members"},
		{"a public set", func(_, _ *ir.Schema, links, _ *ir.OperationSet) {
			links.Auth, links.Public = false, true
		}, "PageLinks: @publicRoute on a @shareLinkOperations class would let anyone decide who may see a row"},
		{"no clause", func(_, _ *ir.Schema, _, invitations *ir.OperationSet) {
			invitations.Auth = false
		}, "PageInvitations: a @invitationOperations class needs @auth or @requirePermission"},
		{"services alone", func(_, _ *ir.Schema, links, _ *ir.OperationSet) {
			links.ServiceCallers = &ir.ServiceCallers{Mode: ir.ServiceCallersRequire}
		}, "PageLinks: @requireService on a @shareLinkOperations class would admit no person"},
		{"a second set", func(api, _ *ir.Schema, links, _ *ir.OperationSet) {
			again := *links
			again.Name = "MoreLinks"
			api.OperationSets = append(api.OperationSets, &again)
		}, "MoreLinks: @shareLinkOperations names Page, which PageLinks names too"},
		{"a table no link opens", func(_, db *ir.Schema, _, _ *ir.OperationSet) {
			db.Types["Page"].Audience.Links = ""
		}, "PageLinks: @shareLinkOperations names Page, which no link opens"},
		{"an invitation to a row whose lists everyone's audience hides", func(_, db *ir.Schema, _, _ *ir.OperationSet) {
			audience := db.Types["Page"].Audience
			audience.Links, audience.Public, audience.InheritFrom = "", false, ""
		}, "PageInvitations: @invitationOperations names Page, whose rows that are for everyone keep no list of whom they name, so a guest invited to one would see nothing: give its @audience links, or public: true"},
		{"an invitation to a row that ignores its lists", func(_, db *ir.Schema, _, _ *ir.OperationSet) {
			db.Types["Page"].Audience.Links = ""
		}, "a row of which that inherits its audience ignores its own lists, so an invitation to one would open nothing"},
		{"a table with no levels", func(_, db *ir.Schema, _, _ *ir.OperationSet) {
			db.Types["Page"].Audience.Levels = nil
		}, "PageInvitations: @invitationOperations names Page, whose rows are shared at no level"},
		{"no invitations", func(_, db *ir.Schema, _, _ *ir.OperationSet) {
			db.Types["Invitation"].Invitations = nil
		}, "PageInvitations: @invitationOperations names Page, and fixture-share-db declares no @invitations class"},
		{"a type the API takes", func(api, _ *ir.Schema, _, _ *ir.OperationSet) {
			api.Types["RowShareLink"] = &ir.TypeDef{Name: "RowShareLink", Role: ir.RoleEmbeddedStruct}
		}, "PageLinks: @shareLinkOperations adds the type RowShareLink"},
		{"a route another operation takes", func(api, _ *ir.Schema, _, _ *ir.OperationSet) {
			for _, set := range api.OperationSets {
				if set.Name == "Site" {
					set.Operations = append(set.Operations, &ir.FieldDef{Name: "elsewhere", HTTPMethod: "POST", RestPath: "page/links/accept", TypeRef: ir.TypeRef{Name: "PageView"}})
				}
			}
		}, "PageLinks: the operation accept it adds is routed at POST /api/page/links/accept, which Site.elsewhere's"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api, db := plBuildAPI(t)
			var links, invitations *ir.OperationSet
			for _, set := range api.OperationSets {
				switch set.Name {
				case "PageLinks":
					links = set
				case "PageInvitations":
					invitations = set
				}
			}
			links.Operations, invitations.Operations = nil, nil
			tc.change(api, db, links, invitations)
			plBuildRefused(t, verify.CheckShareOperations(api, verify.Input{Database: db}), tc.want)
		})
	}
}

func plBuildRefused(t *testing.T, result *verify.Result, want string) {
	t.Helper()
	var got []string
	for _, d := range result.Errors {
		got = append(got, d.Msg)
	}
	if !slices.ContainsFunc(got, func(message string) bool { return strings.Contains(message, want) }) {
		t.Errorf("refused with %q, want %q among them", got, want)
	}
}

// TestPlBuildShareDeclarationRefusals: what a database's declarations of
// links, guests, invitations and mentions may not say.
func TestPlBuildShareDeclarationRefusals(t *testing.T) {
	field := func(td *ir.TypeDef, name string) *ir.FieldDef {
		return td.Fields[slices.IndexFunc(td.Fields, func(fd *ir.FieldDef) bool { return fd.Name == name })]
	}
	for _, tc := range []struct {
		name, fixture string
		change        func(db *ir.Schema)
		want          string
	}{
		{"a parent with no links", "fixture-share-db", func(db *ir.Schema) {
			other := *db.Types["Page"]
			audience := *other.Audience
			audience.Links = ""
			other.Name, other.Audience = "Shelf", &audience
			db.Types["Shelf"] = &other
			parent := field(db.Types["Page"], "parent")
			parent.TypeRef.Name, parent.Relation.Type = "Shelf", "Shelf"
		}, "whose @audience has no links, and this one has links ShareLink"},
		{"a parent with no public rows", "fixture-share-db", func(db *ir.Schema) {
			other := *db.Types["Page"]
			audience := *other.Audience
			audience.Public = false
			other.Name, other.Audience = "Shelf", &audience
			db.Types["Shelf"] = &other
			parent := field(db.Types["Page"], "parent")
			parent.TypeRef.Name, parent.Relation.Type = "Shelf", "Shelf"
		}, "Page's rows may be public while Shelf's may not"},
		{"links that is no table of links", "fixture-share-db", func(db *ir.Schema) {
			db.Types["Page"].Audience.Links = "Board"
		}, "links names Board, which is no @shareLinks class"},
		{"two tables of links", "fixture-share-db", func(db *ir.Schema) {
			db.Types["MoreLinks"] = &ir.TypeDef{Name: "MoreLinks", Role: ir.RoleDBTable, ShareLinks: &ir.ShareLinksDef{}, Fields: db.Types["ShareLink"].Fields}
		}, "@shareLinks marks MoreLinks and ShareLink; a schema has one"},
		{"links with fields of their own", "fixture-share-db", func(db *ir.Schema) {
			db.Types["ShareLink"].Fields = append(db.Types["ShareLink"].Fields, &ir.FieldDef{Name: "note", TypeRef: ir.TypeRef{Name: "string"}})
		}, "@shareLinks on ShareLink: the class declares note"},
		{"invitations to tenants that mark no guest", "fixture-share-db", func(db *ir.Schema) {
			db.TenantMembersTable().TenantMembers.Guests = false
		}, "declare @tenantMembers({ guests: true }) on Member"},
		{"invitations with no users", "fixture-share-plain-db", func(db *ir.Schema) {
			db.Types["Person"].User = nil
		}, "@invitations on Invitation: an invitation is claimed by the user who confirms its address"},
		{"a guest flag that marks nobody", "fixture-share-plain-db", func(db *ir.Schema) {
			db.Types["Person"].User.Guest = ""
		}, "Person.guest: the User trait does not name the field, so it marks no caller a guest"},
		{"a guest that is no flag", "fixture-share-plain-db", func(db *ir.Schema) {
			db.Types["Person"].User.Guest = "name"
		}, "Person.name: the User trait's guest must be a boolean"},
		{"a guest that may be null", "fixture-share-plain-db", func(db *ir.Schema) {
			field(db.Types["Person"], "guest").Required = false
		}, "Person.guest: the User trait's guest must be required and false by default"},
		{"mentions with no document", "fixture-share-db", func(db *ir.Schema) {
			for _, name := range []string{"body", "aside"} {
				field(db.Types["Page"], name).RichText = nil
			}
		}, "@mentions on Page: Page has no RichText field"},
		{"mentions that say no writer", "fixture-share-db", func(db *ir.Schema) {
			field(db.Types["Page"], "updatedBy").Name = "changedBy"
		}, "@mentions on Page: Page declares no updatedBy as an Identity.UUID"},
		{"mentions of no table", "fixture-share-db", func(db *ir.Schema) {
			db.Types["Page"].Mentions.People = "Nobody"
		}, "@mentions on Page: people names Nobody, which is no table"},
		{"mentions on a queue of another role", "fixture-share-db", func(db *ir.Schema) {
			db.Types["Page"].Mentions.Queue = "SearchIndexing"
		}, "@mentions on Page: queue names SearchIndexing"},
		{"mentions with no notifier", "fixture-share-db", func(db *ir.Schema) {
			for _, td := range db.Types {
				td.Notifier = nil
			}
		}, "@mentions on Page: the notifier tells the people a document mentions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := plBuildDB(t, tc.fixture)
			tc.change(db)
			plBuildRefused(t, verify.Run(db, verify.Input{}), tc.want)
		})
	}
}

// TestPlBuildLinkAccessRefusals: @linkAccess() opens nothing it says it
// does beside a clause a link can never pass.
func TestPlBuildLinkAccessRefusals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(op *ir.FieldDef)
		want   string
	}{
		{"a public route", func(op *ir.FieldDef) { op.Auth, op.Public = false, true }, "Pages.countPages: @linkAccess contradicts @publicRoute"},
		{"a permission", func(op *ir.FieldDef) { op.Permissions = []string{"pages.count"} }, "Pages.countPages: @linkAccess contradicts @requirePermission"},
		{"services alone", func(op *ir.FieldDef) { op.ServiceCallers = &ir.ServiceCallers{Mode: ir.ServiceCallersRequire} }, "Pages.countPages: @linkAccess contradicts @requireService"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api, db := plBuildAPI(t)
			for _, set := range api.OperationSets {
				for _, op := range set.Operations {
					if op.Name == "countPages" {
						tc.change(op)
					}
				}
			}
			plBuildRefused(t, verify.Run(api, verify.Input{Database: db}), tc.want)
		})
	}
}
