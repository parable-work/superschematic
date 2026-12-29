package rustrestgen

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/rustutil"
	ir "github.com/parable-work/superschematic/ir"
)

// The table operations of a Rust API (D106, D116). An operation marked
// @tableOperation has no method in its namespace's trait: the router's
// handler hands what it decoded to src/tables.rs, which serves it from the
// table's repository in the database's Rust types (the HTTP runtime's
// orm::routes), in one transaction, as the request's caller. The
// operation is carried as data, the runtime's TableOperation, with the
// members of the TypeScript router's.

// TablesFile is the file of an API crate that serves its table operations.
const TablesFile = "tables.rs"

// TableInfo is a table operation as the crate serves it.
type TableInfo struct {
	// Operation names the operation as the loader does, Set.operation.
	Operation string
	// Kind, Database and Type are the loader's: what the operation does,
	// the DB service, and the table.
	Kind     string
	Database string
	Type     string

	// Literal is the operation as src/tables.rs holds it, the runtime's
	// TableOperation in JSON, as a Rust raw string literal.
	Literal string

	// Path are the path parameters, each by the row's member it names and
	// the Args' field that holds it.
	Path []ParamInfo
	// Search is the Args' field of a list's SearchQuery argument, and
	// SearchOptional whether it is an Option; empty without one.
	Search         string
	SearchOptional bool
	// Input is the Args' field of a create's and an update's body.
	Input string
	// Filter are the fields of a list's filter, and FilterField the Args'
	// field that holds them.
	Filter      []FilterFieldInfo
	FilterField string
	// FilterOr is set when the filter takes groups (#816), which the
	// handler hands the runtime with TableRequest::or_group.
	FilterOr bool
}

// List reports whether the operation lists rows, and answers a page.
func (t *TableInfo) List() bool {
	return t.Kind == ir.TableOperationList
}

// Article is the operation's kind with its article: a read, an update, an upsert, an add.
func (t *TableInfo) Article() string {
	if t.Kind == ir.TableOperationUpdate || t.Kind == ir.TableOperationUpsert || t.Kind == ir.TableOperationAdd {
		return "an " + t.Kind
	}
	return "a " + t.Kind
}

// tableStateMoves is one state's allowed targets inside tableStateMachineRule.
type tableStateMoves struct {
	To     []string `json:"to,omitempty"`
	ToNull bool     `json:"toNull,omitempty"`
}

// tableStateMachineRule is the runtime's StateMachineRule for pre-write
// @stateMachine checks on update @tableOperations (D118).
type tableStateMachineRule struct {
	Terminal []string                   `json:"terminal,omitempty"`
	FromNull []string                   `json:"fromNull,omitempty"`
	Moves    map[string]tableStateMoves `json:"moves,omitempty"`
}

// tableInclude is one nested @source view included in a table operation's
// result (D90, #679): its target table, key field (for reveal access logs),
// cardinality, projected fields, reveal rules, and recursive includes.
type tableInclude struct {
	Type      string                  `json:"type"`
	Key       string                  `json:"key,omitempty"`
	Many      bool                    `json:"many,omitempty"`
	View      []string                `json:"view"`
	Decrypted []string                `json:"decrypted,omitempty"`
	Reveal    map[string]string       `json:"reveal,omitempty"`
	Include   map[string]tableInclude `json:"include,omitempty"`
}

// tableOperation is the runtime's TableOperation, the members the
// TypeScript router's literal has.
type tableOperation struct {
	Kind    string   `json:"kind"`
	Type    string   `json:"type"`
	Name    string   `json:"name,omitempty"`
	Key     string   `json:"key,omitempty"`
	Parents []string `json:"parents,omitempty"`
	// Tenant is the row's member that holds a membership's tenant, for an
	// operation over the @tenantMembers table (#1123).
	Tenant string `json:"tenant,omitempty"`
	// Fixed are members of the row and what each must hold, and Own the
	// members of the view only the caller By names sees (#820).
	Fixed map[string]string `json:"fixed,omitempty"`
	Own   []string          `json:"own,omitempty"`
	View  []string          `json:"view"`
	// Include maps relation field names on the result view to nested @source
	// view metadata (D90, #679).
	Include map[string]tableInclude `json:"include,omitempty"`
	// Decrypted are the view's @decrypted members, and Reveal the ones
	// only a holder of a permission sees, by member (D156).
	Decrypted []string          `json:"decrypted,omitempty"`
	Reveal    map[string]string `json:"reveal,omitempty"`
	// Computed are the view's @computed members (#812), each the use and
	// field a behavior computes at a read, by member.
	Computed           map[string]string                `json:"computed,omitempty"`
	Body               []string                         `json:"body,omitempty"`
	Deleted            bool                             `json:"deleted,omitempty"`
	Search             string                           `json:"search,omitempty"`
	Paths              map[string]string                `json:"paths,omitempty"`
	Starts             []string                         `json:"starts,omitempty"`
	Behaviors          bool                             `json:"behaviors,omitempty"`
	Transitions        map[string]tableStateMachineRule `json:"transitions,omitempty"`
	By                 []string                         `json:"by,omitempty"`
	OverridePermission string                           `json:"overridePermission,omitempty"`
	Member             string                           `json:"member,omitempty"`
	Of                 string                           `json:"of,omitempty"`
	Max                int                              `json:"max,omitempty"`
	Tombstone          *ir.ModerationTombstone          `json:"tombstone,omitempty"`
}

// UnservedTable is a table operation the Rust server writes no handler for
// yet (D106, D116), and why: it stays a method of its namespace's trait,
// to be written by hand, and the build warns of it.
type UnservedTable struct {
	Operation string
	Reason    string
}

// tableInfo is the table operation endpoint serves, or nil for any other
// operation, and for one the Rust server writes no handler for yet, with
// why: every kind has a handler today, a merge's (D147) among them. The loader
// fills an operation's TableOperation and refuses what no handler serves;
// IR that did not go through it is refused here, naming the operation,
// since a handler written from half of it would serve something else.
func tableInfo(schema *ir.Schema, databases map[string]*ir.Schema, authDB *ir.Schema, endpoint apigen.EndpointInfo, info EndpointInfo) (*TableInfo, string, error) {
	op := endpoint.TableOperation()
	if op == nil {
		return nil, "", nil
	}
	owner := info.Namespace + "." + info.Name
	refuse := func(format string, args ...any) (*TableInfo, string, error) {
		return nil, "", fmt.Errorf("rustrestgen: %s is a @tableOperation (D106) %s", owner, fmt.Sprintf(format, args...))
	}
	if !slices.Contains(ir.TableOperationKinds, op.Kind) || op.Type == "" || op.Database == "" {
		return refuse("whose kind, table and database are not all set (kind %q, type %q, database %q); the loader fills an operation's tableOperation and checks it, so load the schema before generating", op.Kind, op.Type, op.Database)
	}
	if op.Deleted && (op.Kind != ir.TableOperationList || op.Projection) {
		return refuse("whose %s lists no deleted rows of a table (#1360)", op.Kind)
	}
	if op.Kind == ir.TableOperationMerge {
		if op.Projection {
			return refuse("whose merge is over a projection")
		}
		if len(op.By) > 0 || len(op.Parents) > 0 {
			return refuse("whose merge takes a row rule or a parent, which no merge holds (D147)")
		}
	}
	if op.Projection {
		if op.Kind != ir.TableOperationRead && op.Kind != ir.TableOperationList {
			return refuse("whose %s is over a projection", op.Kind)
		}
	}
	if len(op.Behaviors) > 0 && op.Kind != ir.TableOperationCreate {
		return refuse("whose %s takes create behavior parameters", op.Kind)
	}
	table := &TableInfo{Operation: owner, Kind: op.Kind, Database: op.Database, Type: op.Type}
	// A create that names the state its row starts in (D109) carries the
	// members that name it: the runtime's handler creates the row and
	// makes each Workflow's own transition, through the behaviors' core. A
	// member of the row rule may be a path through the table's relations
	// (D156), which the runtime's handler follows.
	data := tableOperation{
		Kind:               op.Kind,
		Type:               op.Type,
		Name:               info.Name,
		Key:                op.Key,
		Starts:             op.Starts,
		Behaviors:          len(op.Behaviors) > 0,
		By:                 op.By,
		OverridePermission: op.OverridePermission,
		Deleted:            op.Deleted,
		Member:             op.Member,
		Of:                 op.Of,
		Own:                op.Own,
	}
	for _, fixed := range op.Fixed {
		if data.Fixed == nil {
			data.Fixed = map[string]string{}
		}
		data.Fixed[fixed.Member] = fixed.Value
	}
	memberOp := op.Kind == ir.TableOperationAdd || op.Kind == ir.TableOperationRemove
	if memberOp {
		if op.Member == "" {
			return refuse("whose %s names no member field", op.Kind)
		}
		if op.Kind == ir.TableOperationAdd {
			data.Max = op.EffectiveMax()
		}
	}

	pathArg := func(name string) *ParamInfo {
		for i := range info.PathArgs {
			if info.PathArgs[i].Name == name {
				return &info.PathArgs[i]
			}
		}
		return nil
	}
	keyed := op.Kind != ir.TableOperationList && op.Kind != ir.TableOperationCreate
	if keyed {
		arg := pathArg(op.Key)
		if op.Key == "" || arg == nil {
			return refuse("whose route, %s %s, has no path parameter for the key of %s (%q)", info.Method, info.Path, op.Type, op.Key)
		}
		table.Path = append(table.Path, *arg)
	}
	for _, parent := range op.Parents {
		arg := pathArg(parent.Param)
		if parent.Param == "" || arg == nil {
			return refuse("whose route, %s %s, has no path parameter %q, a parent's", info.Method, info.Path, parent.Param)
		}
		data.Parents = append(data.Parents, parent.Param)
		table.Path = append(table.Path, *arg)
	}
	// The membership's tenant, the request's (#1123).
	data.Tenant = op.Tenant
	if op.Kind == ir.TableOperationMerge {
		// The row that stays (D147), by the table's key.
		arg := pathArg(ir.TableOperationInto)
		if arg == nil {
			return refuse("whose route, %s %s, has no path parameter %q for the row it merges into", info.Method, info.Path, ir.TableOperationInto)
		}
		table.Path = append(table.Path, *arg)
	}
	if memberOp && op.Of == "" {
		arg := pathArg(ir.TableOperationMemberParam)
		if arg == nil {
			return refuse("whose route, %s %s, has no path parameter %q for %s", info.Method, info.Path, ir.TableOperationMemberParam, op.Kind)
		}
		table.Path = append(table.Path, *arg)
	}
	if len(info.PathArgs) != len(table.Path) {
		return refuse("whose route, %s %s, has a path parameter that is neither its key, a parent, a member, nor a merge's into", info.Method, info.Path)
	}

	view := schema.Types[endpoint.OutputType]
	if view == nil || view.Source == nil || len(view.Fields) == 0 {
		return refuse("whose result, %s, is no @source view with fields", endpoint.OutputType)
	}
	for _, field := range view.Fields {
		if field == nil {
			continue
		}
		if field.Virtual {
			return refuse("whose result %s has a @virtual field, %s, which no implementation fills", view.Name, field.Name)
		}
		// A @decrypted member is the opened value of its Encrypted<T>
		// column (D85), which the repository's row holds: the repositories
		// open it with the keys the entrypoint gives them. One that names a
		// permission is opened only for a holder of it, and each value
		// opened is recorded in the access log (D156).
		data.View = append(data.View, field.Name)
		if field.Computed != "" {
			// A value a behavior computes at a read (#812), which the
			// handler reads through the use's view as the caller.
			if op.Projection {
				return refuse("whose result %s has a @computed field, %s, over a projection, whose repository runs no behavior", view.Name, field.Name)
			}
			if data.Computed == nil {
				data.Computed = map[string]string{}
			}
			data.Computed[field.Name] = field.Computed
		}
		if field.Decrypted {
			data.Decrypted = append(data.Decrypted, field.Name)
			if field.RevealPermission != "" {
				if data.Reveal == nil {
					data.Reveal = map[string]string{}
				}
				data.Reveal[field.Name] = field.RevealPermission
			}
		}
	}

	db := databases[op.Database]
	if db == nil && authDB != nil && authDB.Name == op.Database {
		db = authDB
	}
	if len(op.Include) > 0 {
		data.Include = buildRustTableIncludes(schema, db, op.Include)
	}

	writesBody := op.Kind == ir.TableOperationCreate || op.Kind == ir.TableOperationUpsert || op.TakesPatch()
	switch {
	case writesBody:
		body := schema.Inputs[endpoint.InputType]
		if body == nil {
			body = schema.Types[endpoint.InputType]
		}
		if info.Input == nil || op.Input == "" || body == nil || body.Source == nil {
			return refuse("whose %s takes no body the router decodes as an input type (input %q)", op.Kind, op.Input)
		}
		for _, field := range body.Fields {
			if field == nil {
				continue
			}
			if op.Kind == ir.TableOperationCreate && len(op.Behaviors) > 0 && field.Name == ir.TableOperationBehaviors && field.Origin == ir.OriginBehavior {
				continue
			}
			data.Body = append(data.Body, field.Name)
		}
		table.Input = "input"
	case info.Input != nil || len(info.BodyArgs) > 0 || op.Input != "":
		return refuse("whose %s takes a body", op.Kind)
	}
	if (op.TakesPatch() || op.Kind == ir.TableOperationUpsert) && len(data.Body) > 0 {
		if db != nil {
			if td := db.Types[op.Type]; td != nil {
				for _, member := range data.Body {
					machine := td.StateMachineOf(member)
					if machine == nil {
						continue
					}
					nullable := false
					for _, f := range td.Fields {
						if f != nil && f.Name == machine.Field {
							nullable = !f.Required
							break
						}
					}
					rule := tableStateMachineRule{
						Terminal: machine.Terminal,
					}
					if nullable {
						rule.FromNull = machine.FromNull
					}
					for _, tr := range machine.Transitions {
						if tr == nil || slices.Contains(machine.Terminal, tr.From) {
							continue
						}
						moves := tableStateMoves{
							To:     tr.To,
							ToNull: tr.ToNull && nullable,
						}
						if len(moves.To) == 0 && !moves.ToNull {
							continue
						}
						if rule.Moves == nil {
							rule.Moves = map[string]tableStateMoves{}
						}
						rule.Moves[tr.From] = moves
					}
					if data.Transitions == nil {
						data.Transitions = map[string]tableStateMachineRule{}
					}
					data.Transitions[member] = rule
				}
			}
		}
	}

	data.Tombstone = op.Tombstone
	if op.Kind == ir.TableOperationList {
		if info.Page == nil {
			return refuse("that lists %s and is not @paginated", op.Type)
		}
		for i, param := range endpoint.ArgQueryParams() {
			if !param.Search {
				return refuse("that lists %s by a query parameter, %s, which nothing compares", op.Type, param.Name)
			}
			for _, arg := range info.QueryArgs {
				if arg.Name == param.Name {
					table.Search = arg.Field
					table.SearchOptional = strings.HasPrefix(arg.RustType, "Option<")
				}
			}
			if table.Search == "" || i > 0 {
				return refuse("whose search argument %s the router decodes into no one field of its arguments", param.Name)
			}
			data.Search = param.Name
		}
		if info.Filter != nil {
			table.Filter, table.FilterField, table.FilterOr = info.Filter.Fields, info.Filter.Field, info.Filter.Or
		}
		// A filter's paths (#811), which the handler reads through the
		// table's relations.
		if filter := endpoint.Operation.Filter; filter != nil {
			for _, field := range filter.Fields {
				if field != nil && field.Path != "" {
					if data.Paths == nil {
						data.Paths = map[string]string{}
					}
					data.Paths[field.Name] = field.Path
				}
			}
		}
	} else if info.Page != nil || info.Filter != nil || len(info.QueryArgs) > 0 {
		return refuse("whose %s takes a page, a filter or a query parameter", op.Kind)
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(data); err != nil {
		return nil, "", err
	}
	table.Literal = rustutil.RawString(strings.TrimSuffix(buf.String(), "\n"))
	return table, "", nil
}

// buildRustTableIncludes translates ir.TableOperationInclude trees into the
// runtime's TableInclude metadata map keyed by relation field name.
func buildRustTableIncludes(schema, db *ir.Schema, includes []ir.TableOperationInclude) map[string]tableInclude {
	if len(includes) == 0 {
		return nil
	}
	out := make(map[string]tableInclude, len(includes))
	for _, inc := range includes {
		entry := tableInclude{
			Type: inc.Type,
			Many: inc.Many,
			Key:  "id",
		}
		if db != nil {
			if td := db.Types[inc.Type]; td != nil {
				for _, f := range td.Fields {
					if f != nil && f.Key {
						entry.Key = f.Name
						break
					}
				}
			}
		}
		if v := schema.Types[inc.View]; v != nil {
			for _, f := range v.Fields {
				if f == nil {
					continue
				}
				entry.View = append(entry.View, f.Name)
				if f.Decrypted {
					entry.Decrypted = append(entry.Decrypted, f.Name)
					if f.RevealPermission != "" {
						if entry.Reveal == nil {
							entry.Reveal = map[string]string{}
						}
						entry.Reveal[f.Name] = f.RevealPermission
					}
				}
			}
		}
		if len(inc.Include) > 0 {
			entry.Include = buildRustTableIncludes(schema, db, inc.Include)
		}
		out[inc.Field] = entry
	}
	return out
}

// sortedSchemaNames are the names of schemas, sorted.
func sortedSchemaNames(schemas map[string]*ir.Schema) []string {
	names := make([]string, 0, len(schemas))
	for name := range schemas {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// HasTableOperations reports whether the router serves an operation
// marked @tableOperation (D106): the crate then has src/tables.rs,
// Implementations holds the Tables its handlers serve them from, and the
// crate depends on the database's Rust types for their repositories.
func (o *APIOutput) HasTableOperations() bool {
	return len(o.TableEndpoints()) > 0
}

// TableEndpoints are the table operations the router serves, in route
// order.
func (o *APIOutput) TableEndpoints() []EndpointInfo {
	var out []EndpointInfo
	for _, endpoint := range o.Endpoints {
		if endpoint.Table != nil {
			out = append(out, endpoint)
		}
	}
	return out
}

// TableDatabase is the DB service the table operations are served from,
// the API's database; empty without one.
func (o *APIOutput) TableDatabase() string {
	for _, endpoint := range o.Endpoints {
		if endpoint.Table != nil {
			return endpoint.Table.Database
		}
	}
	return ""
}

// TablesListPages reports whether a table operation lists rows, and so
// answers the runtime's Page.
func (o *APIOutput) TablesListPages() bool {
	for _, endpoint := range o.TableEndpoints() {
		if endpoint.Table.List() {
			return true
		}
	}
	return false
}

// TablesReadInput reports whether a table operation takes a body.
func (o *APIOutput) TablesReadInput() bool {
	for _, endpoint := range o.TableEndpoints() {
		if endpoint.Table.Input != "" {
			return true
		}
	}
	return false
}

// TablesFilter reports whether a table operation's list takes a filter.
func (o *APIOutput) TablesFilter() bool {
	return len(o.TableFilterShapes()) > 0
}

// TableFilterShapes are the repository filter shapes the table
// operations' filters convert to (Equals, Ordered, Text), sorted, as
// src/tables.rs imports them: only the ones a field uses, since a list
// whose fields are all text, as one of paths may be (#811), uses no other.
func (o *APIOutput) TableFilterShapes() []string {
	var shapes []string
	for _, endpoint := range o.TableEndpoints() {
		for _, field := range endpoint.Table.Filter {
			if !slices.Contains(shapes, field.Shape) {
				shapes = append(shapes, field.Shape)
			}
		}
	}
	slices.Sort(shapes)
	return shapes
}

// TableArgs are the Args structs of the table operations, sorted, as
// src/tables.rs imports them.
func (o *APIOutput) TableArgs() []string {
	var names []string
	for _, endpoint := range append(o.TableEndpoints(), o.TableBatches()...) {
		if endpoint.HasArgs() {
			names = append(names, endpoint.ArgsName)
		}
	}
	slices.Sort(names)
	return names
}

// RouterServed reports whether the router serves the operation itself: a
// behavior operation, which it hands to the behaviors' core (D103), a table
// operation, which it serves from the table's repository (D106), and a
// webhook endpoint's, which the runtime's service runs (#821), among them.
// Its namespace's trait has no method for it.
func (e EndpointInfo) RouterServed() bool {
	return e.Behavior != nil || e.Table != nil || e.Graph != nil || e.RowFeature != nil || e.AccessGrants != nil || e.Share != nil || e.Triage != nil || e.Erasure != nil || e.Moderation != nil || e.WebhookEndpoint != nil || e.BatchOf != nil || e.ExportOf != nil || e.Import != nil
}

// HoldsOperation reports whether src/tables.rs holds the operation's
// definition in a function of its own, which its batch (#819) or its
// importer (#820) names too.
func (e EndpointInfo) HoldsOperation() bool { return e.Batched || e.Imported }

// StartsImport reports whether the route is an importer's start (#820).
func (e EndpointInfo) StartsImport() bool { return e.Import.Starts() }

// checkTableDeps refuses table operations the crate cannot serve: an API
// with no database of its own in Deps, one whose operations are of another
// DB service, and a database whose Rust types are not generated.
func (o *APIOutput) checkTableDeps() error {
	if !o.HasTableOperations() {
		return nil
	}
	db := o.TableDatabase()
	switch {
	case o.Deps == nil || o.Deps.Database == "":
		return fmt.Errorf("rustrestgen: %s has @tableOperation operations over %s (D106), and its Deps hold no database; set its authDb to %s, or depend on it", o.SchemaName, db, db)
	case o.Deps.Database != db:
		return fmt.Errorf("rustrestgen: %s has @tableOperation operations over %s (D106), and its Deps hold %s's pool", o.SchemaName, db, o.Deps.Database)
	case o.Deps.DatabaseTypesCrate == "":
		return fmt.Errorf("rustrestgen: %s has @tableOperation operations over %s (D106), whose repositories are in its Rust types, and %s generates none; enable outputs.types.rust in %s's config", o.SchemaName, db, db, db)
	}
	return nil
}

// TablesInterfacesUse is src/tables.rs's import of the table operations'
// Args structs.
func (o *APIOutput) TablesInterfacesUse() string {
	return rustutil.UseLine("crate::interfaces", o.TableArgs())
}

// checkSQLiteDeps refuses what a Rust server on a SQLite file does not run
// yet (D116), by name: its Deps.db is the file, where the engine is built
// over a Postgres pool. Its identity store runs on the file, on a
// connection of its own, its behaviors run on it, its workers claim on it,
// a @worker's queue and a @behaviorWorker's alike, its derivers run on it
// (D146), and its runtime parts (parties, the inbound path, the agent
// orchestration, the notifier, search, the calendar and grants) are built
// over it (#725).
func (o *APIOutput) checkSQLiteDeps(deps *DepsInfo) error {
	if !deps.SQLite || deps.Database == "" {
		return nil
	}
	return nil
}
