package topcoat

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/generator"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/uimodel"
)

// behaviorPanel is one use of a table's behavior on its item's page (#587,
// D103): a `<section class="ss-panel">` that shows the fields the use
// owns, read-only, its views, and a form per operation of the use that
// writes, for a caller the operation's route admits. It is the generic
// panel: every behavior gets the same one, rendered from the typed shapes
// of the use's fields and operations, as the engine console's generic
// panel was (#435). A panel made for one behavior, Stock's levels or
// Calendar's window say, is a decision still to make.
//
// Comments has no panel: its thread is the item's conversation section
// (conversations.go).
type behaviorPanel struct {
	// Ident names the panel's component and pages: items_stock.
	Ident string
	// Type is the table's type, Use the use's id, Behavior its behavior,
	// Title the panel's heading, the use's id in words, and Slug the path
	// segment its forms post under, below the item's.
	Type     string
	Use      string
	Behavior string
	Title    string
	Slug     string
	// Fields is the views component that renders the fields the use owns
	// as the item's record holds them, empty when the record holds none.
	Fields string
	// Reads are the use's views, and the reads of the use that take no
	// argument but the row; Writes its operations that write.
	Reads  []*panelRead
	Writes []*panelWrite
	// Res is the resource whose item's page shows the panel.
	Res   *pageResource
	pages *pagesModel
}

// With is what the attribute of the panel's page at method and path says
// after its path, as pagesModel.With.
func (p *behaviorPanel) With(method, path string) string { return p.pages.With(method, path) }

// UsesChoices reports whether the panel hands the app's choices to a
// component: its fields', a view's or a form's.
func (p *behaviorPanel) UsesChoices() bool {
	if p.Fields != "" || len(p.Reads) > 0 {
		return true
	}
	for _, w := range p.Writes {
		if w.Form != nil {
			return true
		}
	}
	return false
}

// UnusedParams are the route's values the panel's component reads
// nothing from: each, without a form whose action is the item's path;
// each but the key, with only views, which read the row by it.
func (p *behaviorPanel) UnusedParams() []string {
	if len(p.Writes) > 0 {
		return nil
	}
	var out []string
	for _, param := range p.Res.ItemParams {
		if len(p.Reads) == 0 || param != p.KeyParam() {
			out = append(out, param)
		}
	}
	return out
}

// Contents says what the panel shows, for its component's doc.
func (p *behaviorPanel) Contents() string {
	var parts []string
	if p.Fields != "" {
		parts = append(parts, "the fields "+p.Use+" owns")
	}
	if len(p.Reads) > 0 {
		parts = append(parts, "its views")
	}
	if len(p.Writes) > 0 {
		parts = append(parts, "a form per operation that writes")
	}
	switch len(parts) {
	case 0:
		return "nothing"
	case 1:
		return parts[0]
	}
	return strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
}

// KeyParam is the route parameter that holds the row's key: the item's.
func (p *behaviorPanel) KeyParam() string { return p.Res.Item }

// Shown reports whether the panel always renders: it shows owned fields,
// which the item's read gave. A panel without them renders when the caller
// may read one of its views or run one of its operations.
func (p *behaviorPanel) Shown() bool { return p.Fields != "" }

// Visible is the Rust of whether a panel without fields renders, from its
// views' and forms' locals.
func (p *behaviorPanel) Visible() string {
	var parts []string
	for _, r := range p.Reads {
		parts = append(parts, r.Field+".is_some()")
	}
	for _, w := range p.Writes {
		if w.Form != nil {
			parts = append(parts, w.Field+".is_some()")
		} else {
			parts = append(parts, w.Field)
		}
	}
	if len(parts) == 0 {
		return "false"
	}
	return strings.Join(parts, " || ")
}

// panelRead is a view of a panel: the use's view (#713, #1008), which the
// core computes at a read, or an operation of the use that writes nothing
// and needs no argument but the row, called with none.
type panelRead struct {
	Snake     string // item_behaviors_rollups_view
	Const     string // ITEM_BEHAVIORS_ROLLUPS_VIEW
	Operation string // view, listStockMovements
	Label     string
	Output    string // types::ItemRollupsViewResult
	Record    string // ItemRollupsViewResultRecord
	Detail    string // item_rollups_view_result_detail
	// View marks the use's view, which behaviors::run_view reads; any
	// other is behaviors::run_operation's.
	View bool
	// Field is the panel's local that holds what it read.
	Field    string
	endpoint generator.RustEndpoint
}

// panelWrite is an operation of a panel's use that writes: a form, or a
// button for one without an input, that posts to its page, which calls the
// operation and goes back to the item's page.
type panelWrite struct {
	Snake     string // item_behaviors_stock_receive_stock
	Const     string
	Operation string // receiveStock
	Label     string // Receive stock
	Verb      string // receive-stock
	// Path is the page its form posts to; Field the item component's prop
	// that carries the form as sent after a refusal, and the panel's local
	// of its form (or, for a button, whether the caller may run it).
	Path  string
	Field string
	// Form is the form of its input, nil for an operation without one,
	// and ChoicesFn the references' function that gives it its options
	// (D61), empty when it refers to nothing.
	Form      *form
	ChoicesFn string
	// Preconditions reports whether its input carries the caller's
	// preconditions (D16, D104), which run_operation_with_preconditions
	// hands the core.
	Preconditions bool
	endpoint      generator.RustEndpoint
}

// Run is the behaviors module's function the operation's call runs.
func (w *panelWrite) Run() string {
	if w.Preconditions {
		return "run_operation_with_preconditions"
	}
	return "run_operation"
}

// panelOps sorts the behavior operations of the service's tables that a
// panel serves (#587): each use's view, each read that takes no argument
// but the row, and each operation that writes, of a row, never of the
// table as a whole (D104), which no item's page names. Comments' are its
// thread's (conversations.go). A read that asks for more is left out, and
// logged: the panel calls it with nothing.
func panelOps(api *generator.RustAPI, schemas schemaSet, logf func(format string, args ...any)) (reads, writes []declared, err error) {
	for _, e := range api.AllEndpoints() {
		b := e.Behavior
		if b == nil || b.Table || b.Behavior == "Comments" || e.Manual {
			continue
		}
		op, err := schemas.operation(e)
		if err != nil {
			return nil, nil, err
		}
		d := declared{e, op}
		switch {
		case b.View:
			reads = append(reads, d)
		case b.Writes:
			writes = append(writes, d)
		case schemas.objectType(op.TypeRef.Name) == nil:
			logf("  - topcoat: no panel view for %s.%s: its result is no object\n", e.Namespace, e.Name)
		case asksArguments(schemas, e):
			logf("  - topcoat: no panel view for %s.%s: it asks for arguments, and a panel reads it with none\n", e.Namespace, e.Name)
		default:
			reads = append(reads, d)
		}
	}
	return reads, writes, nil
}

// asksArguments reports whether the operation's input has a required
// field.
func asksArguments(schemas schemaSet, e generator.RustEndpoint) bool {
	if e.Input == nil {
		return false
	}
	name := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(e.Input.RustType, "Option<"), "types::"), ">")
	typeDef := schemas.objectType(name)
	if typeDef == nil {
		return e.Input.Required
	}
	for _, f := range typeDef.Fields {
		if f.Required {
			return true
		}
	}
	return false
}

// panels gives each resource whose item is a row of a table the API serves
// behavior operations of a panel per use of the table's behaviors, but
// Comments', in the order the table lists them. It splits the item's
// record: the fields a use with a panel owns are that panel's, and the
// item's page shows the rest (viewPart).
func (b *pageBuilder) panels(c *crate, reads, writes []declared) error {
	type key struct{ typ, use string }
	byUse := map[key][]declared{}
	var types []string
	for _, d := range append(append([]declared(nil), reads...), writes...) {
		k := key{d.endpoint.Behavior.Type, d.endpoint.Behavior.Use}
		if byUse[k] == nil {
			if !containsString(types, k.typ) {
				types = append(types, k.typ)
			}
		}
		byUse[k] = append(byUse[k], d)
	}
	for _, typ := range types {
		table := b.schemas.objectType(typ)
		r := matchParentResource(b.m, b.schemas, typ)
		if table == nil || r == nil {
			b.logf("  - topcoat: no behavior panels for %s: no item's page shows a row of it\n", typ)
			continue
		}
		vi := -1
		for i := range c.Views {
			if c.Views[i].Record == r.DetailRecord {
				vi = i
			}
		}
		owned := map[string][]viewField{}
		var own []viewField
		paneled := map[string]bool{}
		for _, use := range table.TableBehaviors() {
			if use.Name != "Comments" {
				paneled[use.UseID()] = true
			}
		}
		if vi >= 0 {
			for _, vf := range c.Views[vi].Fields {
				field := uimodel.FieldNamed(table, vf.JSONName)
				if field.Owned() && paneled[field.Behavior.Use] {
					owned[field.Behavior.Use] = append(owned[field.Behavior.Use], vf)
					continue
				}
				own = append(own, vf)
			}
		}
		for _, use := range table.TableBehaviors() {
			id := use.UseID()
			ops := byUse[key{typ, id}]
			if !paneled[id] || len(ops) == 0 && len(owned[id]) == 0 {
				continue
			}
			p, err := b.panel(r, typ, use, ops)
			if err != nil {
				return err
			}
			if fields := owned[id]; len(fields) > 0 {
				p.Fields = componentName(c.Views[vi].TypeName) + "_" + snakeWord(id) + "_fields"
				c.Views[vi].Parts = append(c.Views[vi].Parts, newViewPart(p.Fields, id, fields))
				b.m.importName("views", p.Fields)
			}
			r.Panels = append(r.Panels, p)
		}
		if len(r.Panels) == 0 || vi < 0 || len(own) == len(c.Views[vi].Fields) {
			continue
		}
		// The item's page shows its own fields, and each panel the ones
		// its use owns.
		r.OwnDetail = componentName(c.Views[vi].TypeName) + "_own_detail"
		part := newViewPart(r.OwnDetail, "", own)
		part.Own = true
		c.Views[vi].Parts = append([]viewPart{part}, c.Views[vi].Parts...)
		b.m.importName("views", r.OwnDetail)
	}
	// A detail component no page shows any more is not imported: the item's
	// page of a resource with panels shows its own fields' part, and only
	// the delete page the whole record.
	for _, r := range b.m.Resources {
		if r.OwnDetail == "" {
			continue
		}
		used := false
		for _, other := range b.m.Resources {
			used = used || other.Detail != nil && other.DetailView == r.DetailView && (other.OwnDetail == "" || other.Delete != nil)
		}
		if !used {
			delete(b.m.imports["views"], r.DetailView)
		}
	}
	return nil
}

// panel builds the panel of use on r's item's page from its operations.
func (b *pageBuilder) panel(r *pageResource, typ string, use ir.BehaviorRef, ops []declared) (*behaviorPanel, error) {
	id := use.UseID()
	p := &behaviorPanel{
		Ident:    r.Ident + "_" + snakeWord(id),
		Type:     typ,
		Use:      id,
		Behavior: use.Name,
		Title:    uimodel.Humanize(id),
		Slug:     kebabWord(id),
		Res:      r,
		pages:    b.m,
	}
	// A panel's forms post under the item's path; a segment a page there
	// already takes gets its own.
	for b.routeUnder(r.ItemPath + "/" + p.Slug) {
		p.Slug += "-panel"
	}
	for b.idents[p.Ident+"_panel"] {
		p.Ident += "_use"
	}
	b.idents[p.Ident+"_panel"] = true
	fields := map[string]bool{}
	for _, a := range r.Actions {
		fields[a.Field] = true
	}
	for _, other := range r.Panels {
		for _, w := range other.Writes {
			fields[w.Field] = true
		}
	}
	for _, d := range ops {
		e := d.endpoint
		label := uimodel.Humanize(e.Behavior.Operation)
		if d.op.Docs != nil && d.op.Docs.Title != "" {
			label = d.op.Docs.Title
		}
		if strings.Contains(e.OutputRustType, "types::") {
			b.m.use("types")
		}
		if e.Behavior.Writes && !e.Behavior.View {
			w := &panelWrite{
				Snake:         e.SnakeName(),
				Const:         e.ConstName(),
				Operation:     e.Behavior.Operation,
				Label:         label,
				Verb:          kebabWord(e.Behavior.Operation),
				Preconditions: e.Behavior.Preconditions,
				endpoint:      e,
			}
			w.Path = r.ItemPath + "/" + p.Slug + "/" + w.Verb
			field := "panel_" + snakeWord(id) + "_" + snakeWord(e.Behavior.Operation)
			for base, i := field, 2; fields[field]; i++ {
				field = fmt.Sprintf("%s_%d", base, i)
			}
			fields[field] = true
			w.Field = field
			if e.Input != nil {
				w.Form = b.forms.inputFormOf(d)
				if w.Form == nil {
					b.logf("  - topcoat: no panel form for %s.%s: its input has no form\n", e.Namespace, e.Name)
					continue
				}
				b.m.importName("forms", w.Form.Name)
				b.m.importName("forms", w.Form.Component)
				w.ChoicesFn = b.refs.FormChoices(w.Form.Name)
				if w.ChoicesFn != "" {
					b.m.use("references")
				}
				b.m.use("form", "alone", "pageRefusal", "formErrors")
			}
			b.m.use("seeOther")
			p.Writes = append(p.Writes, w)
			continue
		}
		name := d.op.TypeRef.Name
		rec, ok := b.records[name]
		v, viewed := b.views[name]
		if !ok || !viewed {
			return nil, fmt.Errorf("topcoat: pages: %s's %s %s returns %s, which has no record or no detail", r.Words, id, e.Behavior.Operation, name)
		}
		read := &panelRead{
			Snake:     e.SnakeName(),
			Const:     e.ConstName(),
			Operation: e.Behavior.Operation,
			Label:     label,
			Output:    e.OutputRustType,
			Record:    rec.Name,
			Detail:    v.Detail,
			View:      e.Behavior.View,
			Field:     "read_" + snakeWord(e.Behavior.Operation),
			endpoint:  e,
		}
		if read.View {
			read.Label = p.Title
		}
		b.m.importName("records", rec.Name)
		b.m.importName("views", v.Detail)
		p.Reads = append(p.Reads, read)
	}
	return p, nil
}

// routeUnder reports whether a page's route is path or under it.
func (b *pageBuilder) routeUnder(path string) bool {
	for _, r := range b.m.Resources {
		for _, taken := range []string{r.Path, r.ItemPath} {
			if taken == path || strings.HasPrefix(taken, path+"/") {
				return true
			}
		}
		for _, a := range r.Actions {
			if r.ItemPath+"/"+a.Verb == path {
				return true
			}
		}
	}
	for route := range b.routes {
		if strings.HasPrefix(route, path) {
			return true
		}
	}
	return false
}

func containsString(list []string, s string) bool {
	for _, item := range list {
		if item == s {
			return true
		}
	}
	return false
}

// viewPart is a part of a record's detail (#587): the fields the record's
// type owns, which its item's page shows (Own), or those one use of a
// table's behavior owns, which the use's panel shows read-only.
type viewPart struct {
	Name string
	Own  bool
	// Use is the use whose fields it shows, empty for the own part.
	Use     string
	Fields  []viewField
	Choices bool
	Lets    []string
}

func newViewPart(name, use string, fields []viewField) viewPart {
	part := viewPart{Name: name, Use: use, Fields: fields}
	for _, f := range fields {
		part.Choices = part.Choices || f.choices
	}
	part.Lets = lets(fields, func(f viewField) string { return f.detailLet })
	return part
}

// HasPanels reports whether an item's page shows a behavior panel.
func (m *pagesModel) HasPanels() bool {
	for _, r := range m.Resources {
		if len(r.Panels) > 0 {
			return true
		}
	}
	return false
}

// ItemView is the component the item's page shows the item's record with:
// its own fields' part when panels show the rest, else the whole detail.
func (r *pageResource) ItemView() string {
	if r.OwnDetail != "" {
		return r.OwnDetail
	}
	return r.DetailView
}

// PanelForms are the panels' writes that take a form, whose item component
// takes each as sent after a refusal.
func (r *pageResource) PanelForms() []*panelWrite {
	var out []*panelWrite
	for _, p := range r.Panels {
		for _, w := range p.Writes {
			if w.Form != nil {
				out = append(out, w)
			}
		}
	}
	return out
}

// PanelsRead reports whether a panel shows owned fields from the item's
// record, so the item's page keeps a copy of it for the panel.
func (r *pageResource) PanelsRead() bool {
	for _, p := range r.Panels {
		if p.Fields != "" {
			return true
		}
	}
	return false
}
