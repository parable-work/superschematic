package tsuigen

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sdkgen"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/uimodel"
)

// A resource is a table an API serves through its @tableOperations
// (D106), and its @behaviorOperations' (D103): the models of its list,
// its detail, its create and edit forms and its actions, which the views
// of react.tsx render. The operations' kinds are the loader's
// (ir.TableOperation.Kind), so a resource reads no REST path:
//
//   - a list is the resource's list, with its page, its sort, its filters
//     and its search;
//   - a read is its detail, a create its new form, and an update (or,
//     without one, an upsert) its edit form;
//   - a delete, a merge, an add and a remove are actions on an item, and
//     so is each behavior operation that writes: on an item, or on the
//     table for one of the table as a whole (D104);
//   - a use's view operation (#713, #1008), which reads the fields the
//     behaviors' core computes at a read (registry.ComputedAtRead:
//     Rollups' values, Dependencies' blocked, Revisions'
//     pendingProposals), is a read-only view of an item, which its detail
//     shows beside the item's own fields.
//
// One operation takes each of the list, the detail, the new form and the
// edit form, the first the schema declares; a note names the others,
// which keep their operation models.

// Resource is the model of one table's views.
type Resource struct {
	// Const is the model's name, <table>Resource; Table the table's name
	// in its database; Noun what names one of its items.
	Const string
	Table string
	Noun  string
	// Key is the table's key field, which an item's operations take in
	// their path, empty when no operation of the resource takes one.
	Key string
	// Parents are the path parameters beside the key that hold the rows
	// to a related row (teams/{teamId}/issues), which a view is given.
	Parents []string
	// List is the list's model, nil without one; Read, Create and Update
	// are the operation models of the detail, the new form and the edit
	// form, each empty without one.
	List   *List
	Read   string
	Create string
	Update string
	// Actions are the resource's other operations.
	Actions []Action
	// Views are its behaviors' views of an item, in the order the API
	// serves them.
	Views []View
}

// View is one use's view of a resource's item: its operation model, the
// use's id on the table, and the label its part of the detail takes.
type View struct {
	Operation string
	Use       string
	Label     string
}

// List is a resource's list: its operation, and the page, the sort, the
// filters and the search it takes.
type List struct {
	Operation string
	// Paged marks a @paginated list, which DefaultLimit and MaxLimit bound.
	Paged        bool
	DefaultLimit int
	MaxLimit     int
	// SortParam is the member of the SDK method's query that holds the
	// sort, empty for a list that does not sort; SortFields the fields it
	// sorts by; DefaultSort @paginated's defaultSort.
	SortParam   string
	SortFields  []string
	DefaultSort string
	// FilterParam is the member of the query that holds the filter, empty
	// for a list without one; FilterFields its fields' literals.
	FilterParam  string
	FilterFields []string
	// Search is the argument that holds the search text, empty for none.
	Search string
	// Live is the TypeScript of the list's read through the SDK's live
	// client (#698), empty for a list the live client does not read.
	Live string
}

// Action is one action of a resource: its operation model, its kind, and
// whether it acts on an item or on the table.
type Action struct {
	Operation string
	Kind      string
	Scope     string
}

// The kinds of an action a resource's views show.
const (
	actionDelete   = "delete"
	actionMerge    = "merge"
	actionAdd      = "add"
	actionRemove   = "remove"
	actionBehavior = "behavior"
)

// permissions finds the operation that answers the caller's permissions,
// GET auth/me of @userSessions (D50), when the API serves it and it has a
// model.
func (g *generator) permissions() {
	for _, set := range g.opts.Schema.OperationSets {
		if set == nil {
			continue
		}
		for _, op := range set.Operations {
			if op == nil || op.IdentityOperation != ir.IdentityOpMe {
				continue
			}
			if m, ok := g.modeled[op]; ok {
				g.pkg.Permissions = m.op.Const
				return
			}
		}
	}
}

// resources builds a resource of each table the API's @tableOperations
// and @behaviorOperations serve.
func (g *generator) resources() error {
	byTable := map[string]*Resource{}
	resourceOf := func(table string) (*Resource, error) {
		if r, ok := byTable[table]; ok {
			return r, nil
		}
		r := &Resource{Const: codegen.LowerFirst(typeIdent(table)) + "Resource", Table: table, Noun: uimodel.Humanize(table)}
		if err := g.claim(r.Const, "the resource "+table); err != nil {
			return nil, err
		}
		byTable[table] = r
		g.pkg.Resources = append(g.pkg.Resources, r)
		return r, nil
	}
	for _, set := range g.opts.Schema.OperationSets {
		if set == nil {
			continue
		}
		for _, op := range set.Operations {
			if op == nil || (op.TableOperation == nil && op.BehaviorOperation == nil) {
				continue
			}
			m, ok := g.modeled[op]
			if !ok {
				// Its notes say why it has no model.
				continue
			}
			if top := op.TableOperation; top != nil && top.Kind != "" && top.Type != "" {
				r, err := resourceOf(top.Type)
				if err != nil {
					return err
				}
				g.tableOperation(r, op, m)
				continue
			}
			if bop := op.BehaviorOperation; bop != nil && bop.Type != "" && bop.View {
				// A view reads; it is shown, never taken, so it is
				// no action.
				r, err := resourceOf(bop.Type)
				if err != nil {
					return err
				}
				if r.Key == "" {
					r.Key = bop.Key
				}
				r.Views = append(r.Views, View{Operation: m.op.Const, Use: bop.Use, Label: uimodel.Humanize(bop.Use)})
				continue
			}
			if bop := op.BehaviorOperation; bop != nil && bop.Type != "" && bop.Writes {
				r, err := resourceOf(bop.Type)
				if err != nil {
					return err
				}
				if r.Key == "" && !bop.Table {
					r.Key = bop.Key
				}
				scope := "item"
				if bop.Table {
					scope = "table"
				}
				r.Actions = append(r.Actions, Action{Operation: m.op.Const, Kind: actionBehavior, Scope: scope})
			}
		}
	}
	for _, r := range g.pkg.Resources {
		if r.List == nil && r.Read == "" {
			g.note(fmt.Sprintf("the resource %s has no list and no detail: its views show none of its items", r.Table))
		}
	}
	return nil
}

// tableOperation adds the table operation op, whose model is m, to r.
func (g *generator) tableOperation(r *Resource, op *ir.FieldDef, m modeled) {
	top := op.TableOperation
	if top.Deleted || top.Kind == ir.TableOperationRestore {
		// A resource's items are live rows, which its detail and its
		// actions take: a deleted one has none, and is no item to restore
		// (#1360).
		g.note(fmt.Sprintf("the resource %s shows its live rows: %s, over its deleted ones, is an operation model alone", r.Table, m.op.Tool))
		return
	}
	if top.Key != "" && r.Key == "" {
		r.Key = top.Key
	}
	for _, parent := range top.Parents {
		if !slices.Contains(r.Parents, parent.Param) {
			r.Parents = append(r.Parents, parent.Param)
		}
	}
	if rec := g.schemas.ObjectType(op.TypeRef.Name); rec != nil && rec.Display != nil && rec.Display.Noun != "" && (top.Kind == ir.TableOperationList || top.Kind == ir.TableOperationRead) {
		r.Noun = rec.Display.Noun
	}
	taken := func(slot *string, what string) {
		if *slot != "" {
			g.note(fmt.Sprintf("the resource %s's %s is %s: %s is an operation model alone", r.Table, what, *slot, m.op.Tool))
			return
		}
		*slot = m.op.Const
	}
	switch top.Kind {
	case ir.TableOperationList:
		if r.List != nil {
			g.note(fmt.Sprintf("the resource %s's list is %s: %s is an operation model alone", r.Table, r.List.Operation, m.op.Tool))
			return
		}
		r.List = g.listOf(op, m)
	case ir.TableOperationRead:
		taken(&r.Read, "detail")
	case ir.TableOperationCreate:
		taken(&r.Create, "new form")
	case ir.TableOperationUpdate:
		taken(&r.Update, "edit form")
	case ir.TableOperationUpsert:
		// An upsert edits an item where the table has no update.
		if r.Update == "" {
			r.Update = m.op.Const
		}
	case ir.TableOperationDelete:
		r.Actions = append(r.Actions, Action{Operation: m.op.Const, Kind: actionDelete, Scope: "item"})
	case ir.TableOperationMerge:
		r.Actions = append(r.Actions, Action{Operation: m.op.Const, Kind: actionMerge, Scope: "item"})
	case ir.TableOperationAdd:
		r.Actions = append(r.Actions, Action{Operation: m.op.Const, Kind: actionAdd, Scope: "item"})
	case ir.TableOperationRemove:
		r.Actions = append(r.Actions, Action{Operation: m.op.Const, Kind: actionRemove, Scope: "item"})
	}
}

// listOf is the list model of the list op, whose model is m: its page,
// its sort and filters as the SDK's method takes them, and its search.
func (g *generator) listOf(op *ir.FieldDef, m modeled) *List {
	l := &List{Operation: m.op.Const}
	if page := op.Page; page != nil {
		l.Paged = true
		l.DefaultLimit, l.MaxLimit = page.DefaultLimit, page.MaxLimit
		if l.MaxLimit == 0 {
			l.MaxLimit = ir.DefaultPageMaxLimit
		}
		if l.DefaultLimit == 0 {
			l.DefaultLimit = min(ir.DefaultPageLimit, l.MaxLimit)
		}
		l.DefaultSort = page.DefaultSort
	}
	if m.ep.Sort != nil {
		l.SortParam = m.ep.SortParam()
		l.SortFields = append([]string(nil), m.ep.Sort.Fields...)
	}
	for _, arg := range op.Arguments {
		if arg != nil && arg.Search {
			l.Search = arg.Name
		}
	}
	l.Live = g.liveList(m)
	if op.Filter != nil && m.ep.Filter != nil {
		l.FilterParam = m.ep.FilterParam()
		var item *uimodel.Record
		if typeDef := g.schemas.ObjectType(op.TypeRef.Name); typeDef != nil {
			item = g.recordBuilder.RecordOf(typeDef)
		}
		for _, field := range op.Filter.Fields {
			if field != nil {
				l.FilterFields = append(l.FilterFields, g.filterFieldLiteral(field, item))
			}
		}
	}
	return l
}

// liveList is the TypeScript of the read of the list m models through the
// SDK's live client (#698), with the arguments and the query its submit
// sends, or "" when the live client does not read it: the operation is
// not @subscribable, or is one the live client leaves to the SDK (a delta
// subscription of a page, a member's method). A list that reads through
// it stays current without a refetch.
func (g *generator) liveList(m modeled) string {
	live := g.opts.SDK.Live
	if live == nil || m.ep.Member != "" || m.ep.HasInput || m.ep.HasFileUpload {
		return ""
	}
	reads := func(ns sdkgen.LiveNamespace) bool {
		return ns.Name == m.ns.Name && slices.ContainsFunc(ns.Reads, func(r sdkgen.LiveRead) bool { return r.Name == m.ep.Name })
	}
	if !slices.ContainsFunc(live.Namespaces, reads) {
		return ""
	}
	g.pkg.LiveClass = live.ClassName
	g.pkg.LivePackage = g.pkg.SDKPackage + "/live"
	target, args := methodCall("live", m.ns, m.ep, m.op.values, "", "", "v.query")
	return fmt.Sprintf("(live: %s, v: OperationValue) => %s(%s)", live.ClassName, target, strings.Join(args, ", "))
}

// filterFieldLiteral writes one field a list filters by: its name, its
// label, its kind, its operators, an enum's options, and, for the item's
// own field that names an item of another list (RefersTo, D61), where its
// choices come from, as a form's control of the field takes them.
func (g *generator) filterFieldLiteral(field *ir.FilterField, item *uimodel.Record) string {
	label := uimodel.Humanize(field.Name)
	var own *uimodel.RecordField
	if item != nil && field.Path == "" {
		for _, f := range item.Fields {
			if f.Def.Name == field.Name {
				label, own = f.Label, f
			}
		}
	}
	props := []string{
		"name: " + tsutil.Quote(field.Name),
		"label: " + tsutil.Quote(label),
		"kind: " + tsutil.Quote(field.Kind),
		"operators: " + stringListLiteral(field.Operators),
	}
	if field.Kind == ir.FilterKindEnum && field.TypeRef != nil {
		if enum := g.schemas.Enum(field.TypeRef.Name); enum != nil {
			props = append(props, "options: "+g.enum(enum).Const)
		}
	}
	if own != nil {
		holder := item.Type.Name + "." + own.Def.Name
		ref, err := uimodel.FieldReference(g.opts.Schema, g.opts.Dependencies, item.Type, own.Def)
		if err != nil {
			g.note(fmt.Sprintf("%s refers to an item the models ignore: %v", holder, err))
		} else if ref != nil {
			if c := g.choiceOf(holder, ref); c != nil {
				props = append(props, "choices: "+c.Const)
			}
		}
	}
	return "{ " + strings.Join(props, ", ") + " }"
}

// ListLiteral is the list as its TypeScript literal, at indent.
func (r *Resource) ListLiteral(indent string) string {
	l := r.List
	var b strings.Builder
	line := func(format string, args ...any) {
		b.WriteString(indent + "  " + fmt.Sprintf(format, args...) + "\n")
	}
	b.WriteString("{\n")
	line("operation: %s,", l.Operation)
	if l.Paged {
		line("page: { defaultLimit: %s, maxLimit: %s },", strconv.Itoa(l.DefaultLimit), strconv.Itoa(l.MaxLimit))
	}
	if l.SortParam != "" {
		sortDefault := ""
		if l.DefaultSort != "" {
			sortDefault = ", default: " + tsutil.Quote(l.DefaultSort)
		}
		line("sort: { param: %s, fields: %s%s },", tsutil.Quote(l.SortParam), stringListLiteral(l.SortFields), sortDefault)
	}
	if l.FilterParam != "" {
		line("filter: {")
		line("  param: %s,", tsutil.Quote(l.FilterParam))
		line("  fields: %s,", fieldLines(indent+"    ", l.FilterFields))
		line("},")
	}
	if l.Search != "" {
		line("search: %s,", tsutil.Quote(l.Search))
	}
	if l.Live != "" {
		line("live: %s,", l.Live)
	}
	b.WriteString(indent + "}")
	return b.String()
}

// ViewLiterals are the views as TypeScript literals.
func (r *Resource) ViewLiterals() []string {
	out := make([]string, len(r.Views))
	for i, v := range r.Views {
		out[i] = fmt.Sprintf("{ operation: %s, use: %s, label: %s }", v.Operation, tsutil.Quote(v.Use), tsutil.Quote(v.Label))
	}
	return out
}

// ActionLiterals are the actions as TypeScript literals.
func (r *Resource) ActionLiterals() []string {
	out := make([]string, len(r.Actions))
	for i, a := range r.Actions {
		out[i] = fmt.Sprintf("{ operation: %s, kind: %s, scope: %s }", a.Operation, tsutil.Quote(a.Kind), tsutil.Quote(a.Scope))
	}
	return out
}
