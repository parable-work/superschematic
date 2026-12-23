package tsuigen

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sdkgen"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/internal/goldentest"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

const (
	fixtureService = "fixture-ui-api"
	// fixtureDatabase is fixture-ui-api's database: its users and the
	// table its @tableOperations serve.
	fixtureDatabase = "fixture-ui-db"
)

var fixtureClock = codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))

// fixture is a fixture API and its database, by name, and what load
// builds of them: the API's schema, its routes, its SDK and the notes its
// models' build wrote, with the package Generate built.
type fixture struct {
	service  string
	database string
	schema   *ir.Schema
	deps     map[string]*ir.Schema
	api      *apigen.APIOutput
	sdk      *sdkgen.SDKOutput
	pkg      *Package
	notes    []string
}

// loadFixture builds fixture-ui-api's SDK and its form and record models,
// after edits to its schema.
func loadFixture(t *testing.T, edits ...func(*ir.Schema)) fixture {
	t.Helper()
	return fixture{service: fixtureService, database: fixtureDatabase}.load(t, edits...)
}

// serviceDir is a fixture's directory: this package's own, or the loader's.
func serviceDir(name string) string {
	own := filepath.Join("testdata", "services", name)
	if _, err := os.Stat(own); err == nil {
		return own
	}
	return filepath.Join("..", "..", "loader", "tsreader", "testdata", "services", name)
}

// load builds the SDK and the form and record models of the fixture API
// f names, whose database is the fixture f names, after edits to the
// API's schema.
func (f fixture) load(t *testing.T, edits ...func(*ir.Schema)) fixture {
	t.Helper()
	schema, err := loader.LoadService(serviceDir(f.service))
	if err != nil {
		t.Fatalf("load %s: %v", f.service, err)
	}
	db, err := loader.LoadService(serviceDir(f.database))
	if err != nil {
		t.Fatalf("load %s: %v", f.database, err)
	}
	deps := map[string]*ir.Schema{f.database: db}
	for _, edit := range edits {
		edit(schema)
	}
	api, err := apigen.Generate(schema, apigen.Options{Provider: sessionauth.Provider{}, SchemaName: f.service, Clock: fixtureClock})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	tsOutput, err := tsgen.Generate(schema, tsgen.Options{SchemaName: f.service, Clock: fixtureClock, Dependencies: deps})
	if err != nil {
		t.Fatalf("tsgen.Generate: %v", err)
	}
	sdk, err := sdkgen.Generate(api, tsgen.ParseableTypeNames(tsOutput), fixtureClock)
	if err != nil {
		t.Fatalf("sdkgen.Generate: %v", err)
	}
	f.schema, f.deps, f.api, f.sdk = schema, deps, api, sdk
	f.pkg, err = Generate(Options{Schema: schema, Dependencies: deps, API: api, SDK: sdk, Naming: naming.Default(), Note: func(note string) { f.notes = append(f.notes, note) }})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	return f
}

// TestGolden pins every file the package writes for fixture-ui-api.
// Regenerate with: go test ./internal/generator/tsuigen -run TestGolden -update
func TestGolden(t *testing.T) {
	f := loadFixture(t)
	dir := t.TempDir()
	if err := f.pkg.Write(dir); err != nil {
		t.Fatal(err)
	}
	golden := filepath.Join("testdata", "golden", fixtureService)
	got := treeOf(t, dir)
	if goldentest.Updating() {
		if err := os.RemoveAll(golden); err != nil {
			t.Fatal(err)
		}
		for name, data := range got {
			path := filepath.Join(golden, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, data, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return
	}
	want := treeOf(t, golden)
	for name, data := range got {
		if !bytes.Equal(data, want[name]) {
			t.Errorf("%s differs from its golden (run with -update to accept)", name)
		}
	}
	for name := range want {
		if _, ok := got[name]; !ok {
			t.Errorf("%s is in the golden but was not written", name)
		}
	}
}

// treeOf reads every file under dir by its path relative to dir.
func treeOf(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if strings.Contains(path, "node_modules") {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		out[filepath.ToSlash(rel)] = data
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func sortedNotes(notes []string) []string {
	out := append([]string(nil), notes...)
	sort.Strings(out)
	return out
}

// TestTheNotesSayWhatHasNoModel: an operation whose argument is named as
// one of its input's fields has no form, an amount whose currency field
// its record does not hold shows as a number, and a reference that does
// not resolve offers no choices; the notes say each, and the fixture as it
// is draws none.
func TestTheNotesSayWhatHasNoModel(t *testing.T) {
	if notes := loadFixture(t).notes; len(notes) != 0 {
		t.Errorf("the fixture draws notes: %q", notes)
	}
	f := loadFixture(t, func(schema *ir.Schema) {
		for _, set := range schema.OperationSets {
			for _, op := range set.Operations {
				if op.Name == "placeOrder" {
					op.RestPath = "orders/{email}"
					op.Arguments = append([]*ir.ArgumentDef{{Name: "email", TypeRef: ir.TypeRef{Name: "string"}, Required: true}}, op.Arguments...)
				}
			}
		}
		for _, field := range schema.Types["Order"].Fields {
			if field.Name == "currency" {
				field.UIHidden = true
			}
		}
		for _, field := range schema.Types["OrderLineInput"].Fields {
			if field.Name == "productId" {
				field.References = &ir.ReferenceDef{Type: "Product", Options: "listNothing"}
			}
		}
	})
	want := []string{
		"Order.total shows as a number: its currency field currency is not in its record",
		"OrderLineInput.productId refers to an item the models ignore: options listNothing",
		"no form for order.placeOrder: argument email and its input's field email share a form field's name",
	}
	got := sortedNotes(f.notes)
	if len(got) != len(want) {
		t.Fatalf("notes %q, want %d", got, len(want))
	}
	for i := range want {
		if !strings.HasPrefix(got[i], want[i]) {
			t.Errorf("note %q, want it to begin %q", got[i], want[i])
		}
	}
	for _, op := range f.pkg.Operations {
		if op.Tool == "order.placeOrder" {
			t.Error("an operation whose argument shares its input's field's name has a form")
		}
	}
}

// TestACallTakesTheMethodsArguments writes each kind of SDK call: a path
// argument, a body argument, the input and its files, and a query of the
// list's own and the page's.
func TestACallTakesTheMethodsArguments(t *testing.T) {
	f := loadFixture(t)
	calls := map[string]string{}
	for _, op := range f.pkg.Operations {
		calls[op.Tool] = op.Submit
	}
	for tool, want := range map[string]string{
		"order.cancelOrder":    "sdk.order.cancelOrder(v.args.orderId as never, v.args.reason as never, signal)",
		"order.placeOrder":     "sdk.order.placeOrder(v.input as never, signal)",
		"profile.uploadAvatar": "sdk.profile.uploadAvatar(v.input as never, v.files as never, signal)",
		"product.listProducts": "sdk.product.listProducts({ ...v.query, q: v.args.q, ids: v.args.ids } as never, signal)",
		"product.getProduct":   "sdk.product.getProduct(v.args.productId as never, signal)",
	} {
		if !strings.HasSuffix(calls[tool], "=> "+want) {
			t.Errorf("%s: %s, want it to call %s", tool, calls[tool], want)
		}
	}
}

// operationNamed is the schema's operation named name, and its set.
func operationNamed(t *testing.T, schema *ir.Schema, name string) (*ir.OperationSet, *ir.FieldDef) {
	t.Helper()
	for _, set := range schema.OperationSets {
		for _, op := range set.Operations {
			if op.Name == name {
				return set, op
			}
		}
	}
	t.Fatalf("no operation %s", name)
	return nil, nil
}

// TestAResourceIsItsTablesOperations: the fixture's ticket operations are
// one resource, by the kinds the loader gave them: a list with its page,
// sort, filters and search, a detail, a create, an edit, and a delete, an
// add and a remove as actions on an item, and its Rollups' view (#713,
// #1008), which reads and so is no action; GET auth/me is the source of
// the caller's permissions.
func TestAResourceIsItsTablesOperations(t *testing.T) {
	f := loadFixture(t)
	if f.pkg.Permissions != "accountMeOperation" {
		t.Errorf("permissions %q, want accountMeOperation", f.pkg.Permissions)
	}
	if len(f.pkg.Resources) != 1 {
		t.Fatalf("resources %d, want 1", len(f.pkg.Resources))
	}
	r := f.pkg.Resources[0]
	if r.Const != "ticketResource" || r.Table != "Ticket" || r.Noun != "Ticket" || r.Key != "id" || len(r.Parents) != 0 {
		t.Errorf("resource %+v", r)
	}
	if r.Read != "ticketGetTicketOperation" || r.Create != "ticketCreateTicketOperation" || r.Update != "ticketUpdateTicketOperation" {
		t.Errorf("read %s, create %s, update %s", r.Read, r.Create, r.Update)
	}
	l := r.List
	if l == nil || l.Operation != "ticketListTicketsOperation" || !l.Paged || l.DefaultLimit != 2 || l.MaxLimit != 10 ||
		l.SortParam != "sort" || l.DefaultSort != "title" || l.FilterParam != "filter" || len(l.FilterFields) != 4 || l.Search != "q" {
		t.Errorf("list %+v", l)
	}
	var actions []string
	for _, a := range r.Actions {
		actions = append(actions, a.Operation+" "+a.Kind+" "+a.Scope)
	}
	want := []string{
		"ticketDeleteTicketOperation delete item",
		"ticketWatchTicketOperation add item",
		"ticketUnwatchTicketOperation remove item",
	}
	if strings.Join(actions, "|") != strings.Join(want, "|") {
		t.Errorf("actions %q, want %q", actions, want)
	}
	if len(r.Views) != 1 || r.Views[0] != (View{Operation: "ticketBehaviorsRollupsViewOperation", Use: "Rollups", Label: "Rollups"}) {
		t.Errorf("views %+v, want the Rollups view", r.Views)
	}
}

// TestABehaviorsViewIsAReadOnlyViewOfItsTable: every view a
// @behaviorOperations set serves (the IR's BehaviorOperation.View, which
// Rollups, Dependencies, Blueprint, Revisions and Derived give) is a view
// of its table's resource, labeled by its use, and never an action, even
// on a table no @tableOperations serve, whose resource the view alone
// makes and whose key the view gives.
func TestABehaviorsViewIsAReadOnlyViewOfItsTable(t *testing.T) {
	f := loadFixture(t, func(schema *ir.Schema) {
		set, _ := operationNamed(t, schema, "listTickets")
		id := &ir.ArgumentDef{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true}
		blocked := &ir.FieldDef{
			Name: "dependenciesView", HTTPMethod: "GET", RestPath: "tickets/{id}/dependencies/view", Required: true,
			TypeRef: ir.TypeRef{Name: "TicketView"}, Arguments: []*ir.ArgumentDef{id},
			BehaviorOperation: &ir.BehaviorOperation{Type: "Ticket", Key: "id", Use: "Dependencies", Operation: "view", View: true},
		}
		taskID := &ir.ArgumentDef{Name: "taskId", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true}
		lease := &ir.FieldDef{
			Name: "leaseView", HTTPMethod: "GET", RestPath: "tasks/{taskId}/lease/view", Required: true,
			TypeRef: ir.TypeRef{Name: "TicketView"}, Arguments: []*ir.ArgumentDef{taskID},
			BehaviorOperation: &ir.BehaviorOperation{Type: "Task", Key: "taskId", Use: "Lease", Operation: "view", View: true},
		}
		set.Operations = append(set.Operations, blocked, lease)
	})
	byTable := map[string]*Resource{}
	for _, r := range f.pkg.Resources {
		byTable[r.Table] = r
	}
	ticket := byTable["Ticket"]
	var uses []string
	for _, v := range ticket.Views {
		uses = append(uses, v.Use+" "+v.Label)
	}
	if strings.Join(uses, "|") != "Rollups Rollups|Dependencies Dependencies" {
		t.Errorf("Ticket's views %q", uses)
	}
	for _, a := range ticket.Actions {
		if a.Kind == actionBehavior {
			t.Errorf("a view is an action: %+v", a)
		}
	}
	task := byTable["Task"]
	if task == nil || task.Key != "taskId" || len(task.Views) != 1 || task.Views[0].Operation != "ticketLeaseViewOperation" || len(task.Actions) != 0 {
		t.Fatalf("Task's resource %+v", task)
	}
	note := "the resource Task has no list and no detail: its views show none of its items"
	if !slices.Contains(f.notes, note) {
		t.Errorf("notes %q lack %q", f.notes, note)
	}
}

// TestAResourcesOtherOperationsAreItsActionsOrNoted: a behavior operation
// of the table that writes is an action, on an item or, for one of the
// table as a whole, on the table; a second list is an operation model
// alone, which a note says; and an API without GET auth/me has no source
// of the caller's permissions.
func TestAResourcesOtherOperationsAreItsActionsOrNoted(t *testing.T) {
	f := loadFixture(t, func(schema *ir.Schema) {
		set, list := operationNamed(t, schema, "listTickets")
		second := *list
		second.Name, second.RestPath, second.MCP = "listOpenTickets", "tickets/open", nil
		id := &ir.ArgumentDef{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true}
		closeTicket := &ir.FieldDef{
			Name: "closeTicket", HTTPMethod: "POST", RestPath: "tickets/{id}/close", Required: true,
			TypeRef: ir.TypeRef{Name: "TicketView"}, Permissions: []string{"tickets.write"}, Arguments: []*ir.ArgumentDef{id},
			BehaviorOperation: &ir.BehaviorOperation{Type: "Ticket", Key: "id", Use: "status", Operation: "close", Writes: true},
		}
		archive := &ir.FieldDef{
			Name: "archiveClosed", HTTPMethod: "POST", RestPath: "tickets/archive", Required: true,
			TypeRef: ir.TypeRef{Name: "boolean"}, Permissions: []string{"tickets.write"},
			BehaviorOperation: &ir.BehaviorOperation{Type: "Ticket", Key: "id", Use: "status", Operation: "archive", Writes: true, Table: true},
		}
		set.Operations = append(set.Operations, &second, closeTicket, archive)
		var sets []*ir.OperationSet
		for _, s := range schema.OperationSets {
			if !s.IsIdentityRoutes() {
				sets = append(sets, s)
			}
		}
		schema.OperationSets = sets
	})
	if f.pkg.Permissions != "" {
		t.Errorf("permissions %q without GET auth/me", f.pkg.Permissions)
	}
	r := f.pkg.Resources[0]
	var actions []string
	for _, a := range r.Actions {
		actions = append(actions, a.Operation+" "+a.Kind+" "+a.Scope)
	}
	for _, want := range []string{"ticketStatusCloseOperation behavior item", "ticketStatusArchiveOperation behavior table"} {
		if !slices.Contains(actions, want) {
			t.Errorf("actions %q lack %q", actions, want)
		}
	}
	note := "the resource Ticket's list is ticketListTicketsOperation: ticket.listOpenTickets is an operation model alone"
	if !slices.Contains(f.notes, note) {
		t.Errorf("notes %q lack %q", f.notes, note)
	}
}

// TestASubscribableListReadsThroughTheLiveClient: the fixture's ticket list
// is @subscribable, so its list reads through the SDK's live client (#698)
// with the arguments and the query its submit sends; a list that is not
// has no live read, and neither does a package whose SDK has no live
// client.
func TestASubscribableListReadsThroughTheLiveClient(t *testing.T) {
	f := loadFixture(t)
	if f.pkg.LiveClass != "FixtureUiApiLive" || f.pkg.LivePackage != "@schemas/fixture-ui-api-sdk/live" {
		t.Errorf("live client %q from %q", f.pkg.LiveClass, f.pkg.LivePackage)
	}
	l := f.pkg.Resources[0].List
	want := "(live: FixtureUiApiLive, v: OperationValue) => live.ticket.listTickets({ ...v.query, q: v.args.q } as never)"
	if l == nil || l.Live != want {
		t.Errorf("live read %q, want %q", l.Live, want)
	}
	f = loadFixture(t, func(schema *ir.Schema) {
		_, list := operationNamed(t, schema, "listTickets")
		list.Subscribable = nil
	})
	if f.pkg.LiveClass != "" || f.pkg.Resources[0].List.Live != "" {
		t.Errorf("a list that is not @subscribable reads through %q: %q", f.pkg.LiveClass, f.pkg.Resources[0].List.Live)
	}
}

// TestAReferenceFilterOffersItsChoices: a list filters by a field that
// names an item of another list (RefersTo, D61), whose filter control
// offers the items that list's options operation gives, as a form's
// control of the same field does; a field that names nothing offers none.
func TestAReferenceFilterOffersItsChoices(t *testing.T) {
	f := loadFixture(t)
	l := f.pkg.Resources[0].List
	var product, title string
	for _, literal := range l.FilterFields {
		switch {
		case strings.Contains(literal, "name: 'productId'"):
			product = literal
		case strings.Contains(literal, "name: 'title'"):
			title = literal
		}
	}
	if !strings.Contains(product, "choices: productListProductsChoices") {
		t.Errorf("the product filter %q offers no choices", product)
	}
	if title == "" || strings.Contains(title, "choices") {
		t.Errorf("the title filter %q", title)
	}
}

// TestTheUserModelsOperationsAreTheIdentityModel: an API that serves
// @userSessions and @userAdministration (D50) has an identity model, each
// of the user model's operations the pages take by what it does, in a
// fixed order; an API that serves neither has none.
func TestTheUserModelsOperationsAreTheIdentityModel(t *testing.T) {
	f := loadFixture(t)
	got := map[string]string{}
	var order []string
	for _, e := range f.pkg.Identity {
		got[e.Key] = e.Operation
		order = append(order, e.Key)
	}
	for key, want := range map[string]string{
		"login":           "accountLoginOperation",
		"logout":          "accountLogoutOperation",
		"me":              "accountMeOperation",
		"register":        "accountRegisterOperation",
		"changePassword":  "accountChangePasswordOperation",
		"listSessions":    "accountListSessionsOperation",
		"createApiKey":    "accountCreateApiKeyOperation",
		"listUsers":       "adminListUsersOperation",
		"grantRole":       "adminGrantRoleOperation",
		"deleteRole":      "adminDeleteRoleOperation",
		"listUserApiKeys": "adminListUserApiKeysOperation",
		// OAuth's consent and connected apps (#695), email confirmation
		// (#815) and reviewed role edits (#625).
		"getOAuthRequest":       "accountGetOAuthRequestOperation",
		"approveOAuthRequest":   "accountApproveOAuthRequestOperation",
		"denyOAuthRequest":      "accountDenyOAuthRequestOperation",
		"listOAuthGrants":       "accountListOAuthGrantsOperation",
		"revokeOAuthGrant":      "accountRevokeOAuthGrantOperation",
		"sendEmailConfirmation": "accountSendEmailConfirmationOperation",
		"confirmEmail":          "accountConfirmEmailOperation",
		"listUserOAuthGrants":   "adminListUserOAuthGrantsOperation",
		"revokeUserOAuthGrant":  "adminRevokeUserOAuthGrantOperation",
		"listRoleProposals":     "adminListRoleProposalsOperation",
		"approveRoleProposal":   "adminApproveRoleProposalOperation",
		"denyRoleProposal":      "adminDenyRoleProposalOperation",
	} {
		if got[key] != want {
			t.Errorf("identity.%s is %q, want %q", key, got[key], want)
		}
	}
	if _, ok := got["capabilities"]; ok {
		t.Error("the identity model holds capabilities, which no page takes")
	}
	if len(order) < 2 || order[0] != "login" || order[1] != "logout" {
		t.Errorf("identity keys %q, want login and logout first", order)
	}
	f = loadFixture(t, func(schema *ir.Schema) {
		var sets []*ir.OperationSet
		for _, s := range schema.OperationSets {
			if !s.IsIdentityRoutes() {
				sets = append(sets, s)
			}
		}
		schema.OperationSets = sets
	})
	if len(f.pkg.Identity) != 0 {
		t.Errorf("an API without the user model's routes has an identity model: %v", f.pkg.Identity)
	}
}

// TestPtRoutesAResourceTakesNoDeletedRows: a list of a table's deleted rows
// and a restore of one (#1360) are operation models alone, noted: the
// items a resource lists, shows and acts on are live, and its list is the
// live rows' whichever the schema declares first.
func TestPtRoutesAResourceTakesNoDeletedRows(t *testing.T) {
	f := fixture{service: "fixture-pt-routes-api", database: "fixture-pt-routes-db"}.load(t, func(schema *ir.Schema) {
		set, _ := operationNamed(t, schema, "listDeletedFolders")
		slices.SortStableFunc(set.Operations, func(a, b *ir.FieldDef) int {
			first := func(op *ir.FieldDef) int {
				if op.Name == "listDeletedFolders" {
					return 0
				}
				return 1
			}
			return first(a) - first(b)
		})
	})
	i := slices.IndexFunc(f.pkg.Resources, func(r *Resource) bool { return r.Table == "Folder" })
	if i < 0 {
		t.Fatal("no resource Folder")
	}
	r := f.pkg.Resources[i]
	if r.List == nil || r.List.Operation != "foldersListFoldersOperation" {
		t.Errorf("the resource's list is %+v, want foldersListFoldersOperation", r.List)
	}
	if len(r.Parents) != 0 {
		t.Errorf("the resource's parents are %q, those of its deleted rows' operations", r.Parents)
	}
	for _, a := range r.Actions {
		if strings.Contains(a.Operation, "Restore") {
			t.Errorf("the resource has the action %+v, on an item it does not show", a)
		}
	}
	for _, name := range []string{"listDeletedFolders", "restoreFolder"} {
		note := "the resource Folder shows its live rows: folders." + name + ", over its deleted ones, is an operation model alone"
		if !slices.Contains(f.notes, note) {
			t.Errorf("notes %q lack %q", f.notes, note)
		}
	}
}
