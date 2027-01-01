// Package graphops adds a version graph's operations to an API
// (D138, #592). An API marks a class with no members
// @graphOperations(Root, { ... }), from @superschematic/api, naming a
// @versionGraph table of its database:
//
//	@graphOperations(Recipe, { permissions: { release: ["recipes.release"] }, by: ["createdBy"] })
//	@requirePermission(["recipes.write"])
//	export abstract class RecipeOperations {}
//
// Once the set passes its checks (verify.CheckGraphOperations), and before
// the rest of the verification pass, the loader fills it here with one
// operation for each operation of the graph the set serves, in the order
// of ir.GraphOperationNames, each routed under the root's plural and its
// key (POST recipes/{id}/refs, named branch, PUT
// recipes/{id}/refs/{ref}/edits, named save), taking the root's key, the
// ref or the commit its path names and an input of the operation's body
// and returning its result, with generated @docs and an @mcp handle
// (recipe_branch), or a hidden @mcp when the set's @requireService admits
// only calling services (D37), the set's clause as its own, with the
// permissions the set names for the operation in place of the class's, and
// the marker ir.FieldDef.GraphOperation. The input and result types, and
// the enums they name, are the graph's: a ref, a commit and a release as
// the generated facade returns them, and a row and an edit of each member
// typed from the member's content fields, the ones the facade's typed
// upsert writes. Each is named from the graph's name (RecipeGraphRef,
// RecipeGraphStepRow). So every check the pass makes of an authored
// operation holds for these, and the OpenAPI document, the SDKs, the
// permission catalog and the tool documents read them as any other; only a
// server whose generator writes graph handlers routes them to one, and
// any other keeps each a method of the implementation's interface.
package graphops

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/graphdesc"
	"github.com/parable-work/superschematic/internal/generator/graphroutes"
	"github.com/parable-work/superschematic/internal/loader/opsexpand"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// The scalars an added type names beside the graph's own.
const (
	int64Scalar    = "Generic.Int64"
	jsonScalar     = "Generic.JSON"
	dateTimeScalar = "Temporal.DateTime"
)

// The path parameters an operation's route names beside the root's key.
const (
	RefParam    = "ref"
	CommitParam = "commit"
	KindParam   = "kind"
	EntityParam = "key"
)

// PathParams are the path parameters the routes name beside the root's
// key, which the root's key may not be named as.
var PathParams = []string{RefParam, CommitParam, KindParam, EntityParam}

// TreeMembers are the members of a tree beside its kinds' rows, which no
// member's tree member may be named as.
var TreeMembers = []string{"contentHash", "findings"}

// Prefix is the name every type and enum the expansion adds for the graph
// named graph starts with (RecipeGraph).
func Prefix(graph string) string {
	return graph + "Graph"
}

// TypeName is the name of the type or enum the expansion adds for the
// graph named graph under suffix (RecipeGraphRef).
func TypeName(graph, suffix string) string {
	return Prefix(graph) + suffix
}

// RowType, RowInputType and RowEditsType name a member's row, the value an
// upsert writes of it and its edits (RecipeGraphStepRow,
// RecipeGraphStepRowInput, RecipeGraphStepRowEdits).
func RowType(graph, member string) string { return Prefix(graph) + member + "Row" }

// RowInputType is the name of the value an upsert of member writes.
func RowInputType(graph, member string) string { return RowType(graph, member) + "Input" }

// RowEditsType is the name of member's edits.
func RowEditsType(graph, member string) string { return RowType(graph, member) + "Edits" }

// Member is one member kind of a set's graph as the routes serve it, and
// Relation a field of one that holds a to-one relation's key
// (graphroutes, which the TypeScript server's router reads too).
type (
	Member   = graphroutes.Member
	Relation = graphroutes.Relation
)

// TreeMember is the member of a tree and of a graph's edits that holds
// the rows of the member type typeName, as the generated facade names it
// (step, lineItem).
func TreeMember(typeName string) string {
	return graphroutes.TreeMember(typeName)
}

// RootPath is the route every operation of the root's graph sits under,
// below the API's prefix: the root's plural and its key (recipes/{id}).
func RootPath(root, key string) string {
	return codegen.ToPlural(codegen.ToKebabCase(root)) + "/{" + key + "}"
}

// route is where one operation is served: its method and its path below
// RootPath.
type route struct {
	method, path string
}

// routes are the operations' routes, by operation.
var routes = map[string]route{
	ir.GraphOpBranch:        {"POST", "/refs"},
	ir.GraphOpSave:          {"PUT", "/refs/{" + RefParam + "}/edits"},
	ir.GraphOpArrange:       {"POST", "/refs/{" + RefParam + "}/arrange"},
	ir.GraphOpCommit:        {"POST", "/refs/{" + RefParam + "}/commit"},
	ir.GraphOpSeal:          {"POST", "/refs/{" + RefParam + "}/seal"},
	ir.GraphOpMerge:         {"POST", "/refs/{" + RefParam + "}/merge"},
	ir.GraphOpRebase:        {"POST", "/refs/{" + RefParam + "}/rebase"},
	ir.GraphOpRevert:        {"POST", "/refs/{" + RefParam + "}/revert"},
	ir.GraphOpDiscard:       {"POST", "/refs/{" + RefParam + "}/discard"},
	ir.GraphOpRef:           {"GET", "/refs/{" + RefParam + "}"},
	ir.GraphOpHistory:       {"GET", "/refs/{" + RefParam + "}/history"},
	ir.GraphOpCompose:       {"GET", "/refs/{" + RefParam + "}/tree"},
	ir.GraphOpRelease:       {"POST", "/release"},
	ir.GraphOpReleased:      {"GET", "/released"},
	ir.GraphOpMaterialize:   {"GET", "/commits/{" + CommitParam + "}"},
	ir.GraphOpDiff:          {"GET", "/diff"},
	ir.GraphOpEntityHistory: {"GET", "/entities/{" + KindParam + "}/{" + EntityParam + "}/history"},
}

// RestPath is the route of the graph operation op of root, below the
// API's prefix (recipes/{id}/refs/{ref}/edits).
func RestPath(root, key, op string) string {
	return RootPath(root, key) + routes[op].path
}

// Method is the HTTP method of the graph operation op.
func Method(op string) string {
	return routes[op].method
}

// Handle is the MCP handle of the graph's op (recipe_entity_history).
func Handle(graph, op string) string {
	return codegen.ToSnakeCase(graph) + "_" + codegen.ToSnakeCase(op)
}

// Capability is the @docs capability of the graph's op
// (recipe.graph.entity-history).
func Capability(graph, op string) string {
	return codegen.ToKebabCase(graph) + ".graph." + codegen.ToKebabCase(op)
}

// Title is the @docs title of the graph's op (Recipe graph: entity
// history).
func Title(graph, op string) string {
	return graph + " graph: " + strings.ReplaceAll(codegen.ToKebabCase(op), "-", " ")
}

// RequireServiceToolReason is the @mcp hidden reason of an operation the
// expansion adds to set, a set whose @requireService admits only calling
// services: no end user's agent can call its tool (D37).
func RequireServiceToolReason(set string) string {
	return opsexpand.RequireServiceToolReason(set)
}

// descriptions say what each operation does, as its comment, its @docs
// description and its tool's.
var descriptions = map[string]string{
	ir.GraphOpBranch:        "Creates a change set of the ref from names, or of the root's primary line without one, which it creates, named main, for a root that has none. The change set starts at the commit base names, or at the branched ref's head without one.",
	ir.GraphOpSave:          "Applies edits to a change set at version: each kind's upserts, then its deletes, then its unsets.",
	ir.GraphOpArrange:       "Puts one parent's children of a kind in the order keys gives, on a change set at version.",
	ir.GraphOpCommit:        "Commits a change set at version: a commit with a patch for each entity it changed.",
	ir.GraphOpSeal:          "Commits a change set at version when it has changes, and seals it: the ref then refuses writes.",
	ir.GraphOpMerge:         "Merges the change set's head into the ref into names, or into its parent, at that ref's version. With conflicts left after resolutions it answers them and writes nothing.",
	ir.GraphOpRebase:        "Moves a change set at version onto its parent's head. With conflicts left after resolutions it answers them and writes nothing.",
	ir.GraphOpRevert:        "Writes the rows that make a change set at version compose to the tree of toCommit, and commits them.",
	ir.GraphOpDiscard:       "Discards a ref at version, which frees its name.",
	ir.GraphOpRef:           "Reads a ref of the root, a change set or the primary line a change set names as its parent: its head and the version a write through it takes.",
	ir.GraphOpHistory:       "Lists the commits a ref wrote, newest first.",
	ir.GraphOpCompose:       "Reads a ref's tree: its base commit's tree with the ref's own rows laid over it, with its content hash and the problems found in it.",
	ir.GraphOpRelease:       "Points the root's release at a tagged commit, at the pointer's version: 0 for the root's first release.",
	ir.GraphOpReleased:      "Reads the root's release pointer and the tree of the commit it names.",
	ir.GraphOpMaterialize:   "Reads a commit's tree.",
	ir.GraphOpDiff:          "Lists the entities the trees of two commits differ on.",
	ir.GraphOpEntityHistory: "Lists the commits of the root's primary line that changed one entity, newest first, each with what it did to it and the entity's row as of it.",
}

// Reads reports whether the graph operation op writes nothing: its route
// is a GET.
func Reads(op string) bool {
	return routes[op].method == "GET"
}

// Owned reports whether the graph operation op writes a change set, which
// a set's row rule keeps to the ref's creator (D138).
func Owned(op string) bool {
	return slices.Contains(ir.GraphOperationsOwned, op)
}

// Permissions are the permissions the operation op of set needs: the list
// the set's permissions names for it, or the class's @requirePermission.
func Permissions(set *ir.OperationSet, op string) []string {
	if own, ok := set.GraphOperations.Permissions[op]; ok {
		return slices.Clone(own)
	}
	return slices.Clone(set.Permissions)
}

// Added is a type or an enum the expansion adds for one set: its kind
// ("type" or "enum"), its name, and what it is of the graph.
type Added = opsexpand.Added

// Plan is what the expansion adds for one @graphOperations set: its
// operations, and the types and enums they take and return, in the order
// they are first named.
type Plan struct {
	// Graph is the graph's name, and Root and Key its root type and the
	// root's key field.
	Graph string
	Root  string
	Key   string
	// Members are the graph's member kinds, in descriptor order.
	Members []Member
	opsexpand.Plan
}

// Offers reports whether the graph can run op at all: arrange places the
// rows of a kind whose order is a string key, which a graph with no such
// kind has none of.
func Offers(members []Member, op string) bool {
	if op != ir.GraphOpArrange {
		return true
	}
	return slices.ContainsFunc(members, func(m Member) bool { return m.Ordered })
}

// PlanSet works out what the expansion adds for set, a @graphOperations
// set whose root db, the API's database, declares. It assumes the root is
// one (verify.CheckGraphOperations): a @versionGraph table of db keyed by
// one field. It leaves out arrange for a graph none of whose kinds orders
// by a string key, unless the set lists it, which the checks refuse. It
// fails when the graph's descriptor cannot be read, or two of the names
// it adds are one.
func PlanSet(set *ir.OperationSet, db *ir.Schema, reg *registry.Registry) (*Plan, error) {
	cfg := set.GraphOperations
	g, err := graphroutes.Graph(db, cfg.Type)
	if err != nil {
		return nil, fmt.Errorf("graphops: %s: %w", set.Name, err)
	}
	key := graphroutes.KeyField(g.Root)
	if key == nil {
		return nil, fmt.Errorf("graphops: %s: %s has no @key field", set.Name, g.Root.Name)
	}
	p := &Plan{Graph: g.Name, Root: g.Root.Name, Key: key.Name, Members: graphroutes.Members(db, g)}
	b := &builder{
		Builder: opsexpand.NewBuilder(&p.Plan, ir.OriginGraphOperations),
		plan:    p, db: db, graph: g, id: key.TypeRef.Name, actor: key.TypeRef.Name,
	}
	b.EnumMember = enumMember
	b.Conflict = func(name, taken, what string) {
		if b.err == nil {
			b.err = fmt.Errorf("the %s graph would add two things named %s (%s; %s): rename the member type or the enum", b.plan.Graph, name, taken, what)
		}
	}
	if ref := db.Types[g.Name+"Ref"]; ref != nil {
		// The ids of the graph's own rows and the actor of its writes, as
		// the graph's ref table holds them.
		for _, fd := range ref.Fields {
			switch fd.Name {
			case "id":
				b.id = fd.TypeRef.Name
			case "createdBy":
				b.actor = fd.TypeRef.Name
			}
		}
	}
	b.UseScalar(key.TypeRef.Name)
	policy := reg.ToolInvocationPolicy()
	for _, op := range ir.GraphOperationNames {
		if !cfg.Serves(op) || (len(cfg.Operations) == 0 && !Offers(p.Members, op)) {
			continue
		}
		p.Operations = append(p.Operations, b.operationOf(set, key, op, policy))
	}
	if b.err != nil {
		return nil, fmt.Errorf("graphops: %s: %w", set.Name, b.err)
	}
	return p, nil
}

// operationOf is the operation the expansion adds for op, named by it and
// marked with it.
func (b *builder) operationOf(set *ir.OperationSet, key *ir.FieldDef, op string, policy registry.ToolInvocationPolicy) *ir.FieldDef {
	cfg := set.GraphOperations
	graph, root := b.plan.Graph, b.plan.Root
	permissions := Permissions(set, op)
	out := &ir.FieldDef{
		Name:       op,
		Comment:    descriptions[op],
		Required:   true,
		HTTPMethod: Method(op),
		RestPath:   RestPath(root, key.Name, op),
		Arguments: []*ir.ArgumentDef{{
			Name:     key.Name,
			Comment:  "The key of the " + root + " row whose graph the operation runs on.",
			TypeRef:  ir.TypeRef{Name: key.TypeRef.Name},
			Required: true,
		}},
		Auth:        set.Auth,
		Permissions: permissions,
		Public:      set.Public,
		Docs: &ir.OperationDocs{
			Title:         Title(graph, op),
			Description:   descriptions[op],
			Capability:    Capability(graph, op),
			Lifecycle:     ir.DocsLifecycleActive,
			Visibility:    ir.DocsVisibilityPublic,
			MappingStatus: ir.DocsMappingStatusMapped,
		},
		MCP: &ir.OperationMCP{
			Handle:     Handle(graph, op),
			Invocation: ir.MCPInvocation{Key: policy.Key, Value: policy.Default},
		},
		Origin: ir.OriginGraphOperations,
		GraphOperation: &ir.GraphOperation{
			Database:  b.db.Name,
			Graph:     graph,
			Type:      root,
			Key:       key.Name,
			Operation: op,
		},
	}
	if Owned(op) && len(cfg.By) > 0 {
		out.GraphOperation.By = slices.Clone(cfg.By)
		out.GraphOperation.OverridePermission = cfg.OverridePermission
	}
	if callers := ir.EffectiveServiceCallers(set, out); callers != nil && callers.Mode == ir.ServiceCallersRequire {
		// Only a calling service reaches the route, so no end user's agent
		// can call the tool: the tool documents leave it out, and the
		// record says why, as @mcp({ hidden: true, reason }) would (D37).
		out.MCP = opsexpand.HideForServiceCallers(set.Name)
	}
	if Reads(op) {
		out.Docs.ReplayMode = ir.DocsReplayModeReadOnly
	}
	path := func(name, comment, typeName string) {
		b.UseScalar(typeName)
		out.Arguments = append(out.Arguments, &ir.ArgumentDef{Name: name, Comment: comment, TypeRef: ir.TypeRef{Name: typeName}, Required: true})
	}
	query := func(name, comment, typeName string) {
		b.UseScalar(typeName)
		out.Arguments = append(out.Arguments, &ir.ArgumentDef{Name: name, Comment: comment, TypeRef: ir.TypeRef{Name: typeName}, Required: true, IsQuery: true})
	}
	input := func(fields ...*ir.FieldDef) {
		name := TypeName(graph, codegen.ToPascalCase(op)+"Input")
		b.AddType(name, fmt.Sprintf("The body of the %s graph's %s.", graph, op), ir.RoleAPIInput, fields...)
		out.Arguments = append(out.Arguments, &ir.ArgumentDef{Name: ir.GraphInputArgument, TypeRef: ir.TypeRef{Name: name}, Required: true})
	}
	refParam := func(what string) {
		path(RefParam, what, b.id)
	}
	version := b.Field("version", int64Scalar, true, "The ref's version as the caller read it: a write at another version is refused with version_conflict.")
	switch op {
	case ir.GraphOpBranch:
		input(
			b.Field("from", b.id, false, "The ref to branch: a ref of this root. Absent, the root's primary line."),
			b.Field("name", "string", true, "The change set's name, which no live ref of the root holds."),
			b.Field("base", b.id, false, "The commit the change set starts at: a commit of this root, so a merge of the change set is three-way against it. Absent, the head of the ref branched."),
		)
		out.TypeRef = b.ref()
	case ir.GraphOpSave:
		refParam("The change set to write.")
		input(version, b.FieldOf("edits", b.edits(), true, "The edits, per kind."))
		out.TypeRef = b.saveResult()
	case ir.GraphOpArrange:
		refParam("The change set to write.")
		keys := b.Field("keys", b.id, true, "The entity keys of every live child of the parent in the ref's tree, in the order wanted.")
		keys.TypeRef.IsArray = true
		input(
			version,
			b.FieldOf("kind", b.kindEnum(), true, "The kind whose rows to place: one whose order is a string key."),
			b.Field("parent", b.id, false, "The parent's entity key. Absent, the rows of the kind that have no parent."),
			keys,
		)
		out.TypeRef = b.saveResult()
	case ir.GraphOpCommit:
		refParam("The change set to commit.")
		input(
			version,
			b.Field("message", "string", false, "The commit's message."),
			b.Field("tag", "boolean", false, "Tags the commit, which takes the root's next sequence: a release names a tagged commit."),
		)
		out.TypeRef = b.commitResult()
	case ir.GraphOpSeal:
		refParam("The change set to seal.")
		input(version)
		out.TypeRef = b.commitResult()
	case ir.GraphOpMerge:
		refParam("The change set to merge: the source.")
		resolutions := b.FieldOf("resolutions", b.resolution(), false, "What settles each conflict an earlier call answered.")
		resolutions.TypeRef.IsArray = true
		input(
			b.Field("into", b.id, false, "The ref to merge into: a ref of this root. Absent, the source's parent."),
			b.Field("version", int64Scalar, true, "The version of the ref merged into, as the caller read it."),
			resolutions,
			b.Field("message", "string", false, "The merge commit's message."),
			b.Field("tag", "boolean", false, "Tags the merge commit, which takes the root's next sequence."),
		)
		out.TypeRef = b.mergeResult()
	case ir.GraphOpRebase:
		refParam("The change set to move onto its parent's head.")
		resolutions := b.FieldOf("resolutions", b.resolution(), false, "What settles each conflict an earlier call answered.")
		resolutions.TypeRef.IsArray = true
		input(version, resolutions)
		out.TypeRef = b.mergeResult()
	case ir.GraphOpRevert:
		refParam("The change set to write.")
		input(version, b.Field("toCommit", b.id, true, "The commit whose tree the change set is to compose to."))
		out.TypeRef = b.commitResult()
	case ir.GraphOpDiscard:
		refParam("The ref to discard.")
		input(version)
		out.TypeRef = ir.TypeRef{Name: "boolean"}
	case ir.GraphOpRef:
		refParam("The ref to read.")
		out.TypeRef = b.ref()
	case ir.GraphOpHistory:
		refParam("The ref whose commits to list.")
		out.TypeRef = b.commit()
		out.TypeRef.IsArray = true
	case ir.GraphOpCompose:
		refParam("The ref whose tree to read.")
		out.TypeRef = b.tree()
	case ir.GraphOpRelease:
		input(
			b.Field("commit", b.id, true, "The commit to release: a tagged commit of this root."),
			b.Field("version", int64Scalar, true, "The release pointer's version as the caller read it: 0 for the root's first release."),
		)
		out.TypeRef = b.release()
	case ir.GraphOpReleased:
		out.TypeRef = b.released()
	case ir.GraphOpMaterialize:
		path(CommitParam, "The commit whose tree to read.", b.id)
		out.TypeRef = b.tree()
	case ir.GraphOpDiff:
		query("from", "The earlier commit.", b.id)
		query("to", "The later commit.", b.id)
		out.TypeRef = b.change()
		out.TypeRef.IsArray = true
	case ir.GraphOpEntityHistory:
		path(KindParam, "The entity's kind, as the graph names it: "+strings.Join(b.kinds(), ", ")+".", "string")
		path(EntityParam, "The entity's key.", b.id)
		out.TypeRef = b.entityChange()
		out.TypeRef.IsArray = true
	}
	return out
}

// Expand fills each @graphOperations set of api with the operations of
// its root's graph, read from db, the API's database, and adds the types
// and enums they take and return (D138). It assumes the sets passed
// verify.CheckGraphOperations, and does nothing for an API without such a
// set. It returns the scalar names the added types use, so the caller can
// hydrate any api did not hold; one only db declares is copied from it.
// It may run again on its own output.
func Expand(api, db *ir.Schema, reg *registry.Registry) ([]string, error) {
	return opsexpand.Expand(api, db, (*ir.OperationSet).IsGraphOperations, func(set *ir.OperationSet) (*Plan, error) {
		return PlanSet(set, db, reg)
	})
}

// builder adds the types and enums of one set's operations to its plan,
// each once.
type builder struct {
	opsexpand.Builder
	plan  *Plan
	db    *ir.Schema
	graph graphdesc.Graph
	// id is the scalar of the graph's own ids (a ref's, a commit's, an
	// entity's key), and actor that of who wrote a row.
	id, actor string
	err       error
}

// enumMember is the member name of an enum value: its words in Pascal
// case (step, line_item and ADD are Step, LineItem and Add).
func enumMember(value string) string {
	return codegen.ToPascalCase(strings.ToLower(value))
}

func (b *builder) name(suffix string) string { return TypeName(b.plan.Graph, suffix) }

// kinds are the graph's kinds, in descriptor order.
func (b *builder) kinds() []string {
	out := make([]string, 0, len(b.plan.Members))
	for _, m := range b.plan.Members {
		out = append(out, m.Kind)
	}
	return out
}

// kindEnum is the enum of the graph's kinds.
func (b *builder) kindEnum() ir.TypeRef {
	return b.AddEnum(b.name("Kind"), fmt.Sprintf("A kind of the %s graph's entities, as its descriptor names it.", b.plan.Graph), b.kinds()...)
}

// ref is the view of a ref the facade returns.
func (b *builder) ref() ir.TypeRef {
	g := b.plan.Graph
	return b.AddType(b.name("Ref"), fmt.Sprintf("A line of the %s graph: a primary line when parent is absent, else a change set.", g), ir.RoleEmbeddedStruct,
		b.Field("id", b.id, true, "The ref's id."),
		b.Field("root", b.id, true, "The root the ref belongs to."),
		b.Field("parent", b.id, false, "The ref a change set branched from; absent for a primary line."),
		b.Field("base", b.id, false, "The commit a change set's rows are laid over; absent for none."),
		b.Field("head", b.id, false, "The ref's last commit; absent before its first."),
		b.Field("name", "string", true, "The ref's name, which one live ref of the root holds."),
		b.Field("sealed", "boolean", true, "True once the ref is sealed: it refuses writes."),
		b.Field("discarded", "boolean", true, "True once the ref is discarded."),
		b.Field("version", int64Scalar, true, "The ref's version, which each write through it takes and moves."),
	)
}

// commit is the view of a commit the facade returns.
func (b *builder) commit() ir.TypeRef {
	g := b.plan.Graph
	return b.AddType(b.name("Commit"), fmt.Sprintf("A commit of the %s graph: the exact row versions one ref sealed.", g), ir.RoleEmbeddedStruct,
		b.Field("id", b.id, true, "The commit's id."),
		b.Field("root", b.id, true, "The root the commit belongs to."),
		b.Field("ref", b.id, true, "The ref that wrote the commit."),
		b.Field("parent", b.id, false, "The commit before it; absent for a commit with none."),
		b.Field("message", "string", true, "The commit's message, empty for none."),
		b.Field("schemaEpoch", int64Scalar, true, "The schema epoch the commit was written at."),
		b.Field("contentHash", "string", true, "The hash of the content of the commit's tree."),
		b.Field("sequence", int64Scalar, false, "The root's sequence the commit took when it was tagged; absent for an untagged commit."),
		b.Field("createdAt", dateTimeScalar, true, "When the commit was written."),
		b.Field("createdBy", b.actor, true, "Who wrote the commit."),
		b.Field("snapshot", "boolean", true, "True when the commit's whole tree is stored."),
	)
}

// release is the view of a release pointer the facade returns.
func (b *builder) release() ir.TypeRef {
	g := b.plan.Graph
	return b.AddType(b.name("Release"), fmt.Sprintf("The released commit of one root of the %s graph.", g), ir.RoleEmbeddedStruct,
		b.Field("id", b.id, true, "The pointer's id."),
		b.Field("root", b.id, true, "The root the pointer belongs to."),
		b.Field("commit", b.id, true, "The released commit."),
		b.Field("version", int64Scalar, true, "The pointer's version, which a release takes and moves."),
	)
}

// finding is a problem compose found in a ref's tree.
func (b *builder) finding() ir.TypeRef {
	g := b.plan.Graph
	return b.AddType(b.name("Finding"), fmt.Sprintf("A problem in a tree of the %s graph, such as a row whose parent is absent.", g), ir.RoleEmbeddedStruct,
		b.Field("code", "string", true, "What is wrong: missing_parent, duplicate_entity_key, singleton, parent_cycle or order_out_of_range."),
		b.Field("kind", "string", true, "The kind of the entity the finding is about."),
		b.Field("entityKey", b.id, false, "The entity the finding is about; absent for a finding about a whole kind."),
		b.Field("message", "string", true, "The finding, in words."),
	)
}

// content are the row members of member's content fields, each typed for
// the API: a scalar and a primitive as the member holds it, an enum of
// the database as a copy of it, a to-one relation as its key under
// <field>Id, and any other type as JSON.
func (b *builder) content(member graphdesc.Member, described graphdesc.Kind) []*ir.FieldDef {
	var out []*ir.FieldDef
	for _, fd := range graphroutes.ContentFields(b.db, member, described) {
		field := &ir.FieldDef{
			Name:       fd.Name,
			Comment:    fd.Comment,
			TypeRef:    fd.TypeRef,
			Required:   fd.Required,
			ValueRules: fd.Element(),
			Origin:     ir.OriginGraphOperations,
		}
		name := fd.TypeRef.Name
		switch target := graphroutes.RelationTarget(b.db, fd); {
		case target != nil:
			key := graphroutes.KeyField(target)
			field.Name = graphroutes.RelationMember(fd.Name)
			field.TypeRef = ir.TypeRef{Name: key.TypeRef.Name}
			if field.Comment == "" {
				field.Comment = fmt.Sprintf("The key of the %s the row's %s is.", target.Name, fd.Name)
			}
			b.UseScalar(key.TypeRef.Name)
		case b.db.Enums[name] != nil:
			declared := b.db.Enums[name]
			copied := b.name(name)
			if b.ClaimFor("enum", copied, "A copy of the enum "+name) {
				ed := &ir.EnumDef{Name: copied, Comment: declared.Comment, Origin: ir.OriginGraphOperations}
				ed.Values = append(ed.Values, declared.Values...)
				b.plan.Enums = append(b.plan.Enums, ed)
			}
			field.TypeRef.Name = copied
		case name == "string", name == "number", name == "boolean":
		case b.db.Scalars[name] != nil:
			b.UseScalar(name)
		default:
			// A struct of the database, which the API does not declare.
			field.TypeRef = ir.TypeRef{Name: jsonScalar}
			field.ValueRules = ir.ValueRules{}
			b.UseScalar(jsonScalar)
		}
		out = append(out, field)
	}
	return out
}

// rows adds each member's row type, and returns one list member per kind,
// in descriptor order.
func (b *builder) rows() []*ir.FieldDef {
	g := b.plan.Graph
	var out []*ir.FieldDef
	for i, member := range b.graph.Members {
		typeName := member.Type.Name
		fields := []*ir.FieldDef{b.Field("entityKey", b.id, true, "The entity's key, which its rows on every ref hold.")}
		fields = append(fields, b.content(member, b.graph.Descriptor.Kinds[i])...)
		ref := b.AddType(RowType(g, typeName), fmt.Sprintf("A %s of the %s graph: the content of one entity in a tree.", typeName, g), ir.RoleEmbeddedStruct, fields...)
		ref.IsArray = true
		out = append(out, b.FieldOf(TreeMember(typeName), ref, true, fmt.Sprintf("The tree's %s rows, ordered by their order and then by entity key.", typeName)))
	}
	return out
}

// tree is a tree of the graph: each kind's rows, its content hash and the
// problems found in it.
func (b *builder) tree() ir.TypeRef {
	g := b.plan.Graph
	findings := b.FieldOf("findings", b.finding(), true, "The problems found in a ref's tree; none for a commit's.")
	findings.TypeRef.IsArray = true
	fields := append(b.rows(),
		b.Field("contentHash", "string", true, "The hash of the tree's content."),
		findings,
	)
	return b.AddType(b.name("Tree"), fmt.Sprintf("A tree of the %s graph: the live rows of each kind.", g), ir.RoleEmbeddedStruct, fields...)
}

// saved are the rows a save or an arrange wrote, per kind.
func (b *builder) saved() ir.TypeRef {
	g := b.plan.Graph
	return b.AddType(b.name("Rows"), fmt.Sprintf("Rows of the %s graph, per kind.", g), ir.RoleEmbeddedStruct, b.rows()...)
}

// edits are the edits a save applies, per kind: each kind's upserts,
// deletes and unsets.
func (b *builder) edits() ir.TypeRef {
	g := b.plan.Graph
	var fields []*ir.FieldDef
	for i, member := range b.graph.Members {
		typeName := member.Type.Name
		content := []*ir.FieldDef{b.Field("entityKey", b.id, false, "The entity to write; absent, the row is a new entity, whose key the database makes.")}
		content = append(content, b.content(member, b.graph.Descriptor.Kinds[i])...)
		upsert := b.AddType(RowInputType(g, typeName), fmt.Sprintf("A %s an upsert writes on a ref of the %s graph.", typeName, g), ir.RoleAPIInput, content...)
		upsert.IsArray = true
		del := b.Field("delete", b.id, false, "The entities to delete on the ref, by key.")
		del.TypeRef.IsArray = true
		unset := b.Field("unset", b.id, false, "The entities whose row on the ref to remove, by key, so the ref reads each through its base again.")
		unset.TypeRef.IsArray = true
		edits := b.AddType(RowEditsType(g, typeName), fmt.Sprintf("The edits of the %s rows of a ref of the %s graph: its upserts, then its deletes, then its unsets.", typeName, g), ir.RoleAPIInput,
			b.FieldOf("upsert", upsert, false, "The rows to write as the ref's own, each found by its entity key."),
			del,
			unset,
		)
		fields = append(fields, b.FieldOf(TreeMember(typeName), edits, false, fmt.Sprintf("The edits of the ref's %s rows.", typeName)))
	}
	return b.AddType(b.name("Edits"), fmt.Sprintf("The edits a save applies to a ref of the %s graph, per kind.", g), ir.RoleAPIInput, fields...)
}

// saveResult is what a save and an arrange return.
func (b *builder) saveResult() ir.TypeRef {
	g := b.plan.Graph
	return b.AddType(b.name("SaveResult"), fmt.Sprintf("A ref of the %s graph at its new version, and the rows written.", g), ir.RoleEmbeddedStruct,
		b.FieldOf("ref", b.ref(), true, "The ref at its new version."),
		b.FieldOf("saved", b.saved(), true, "The rows written, per kind: a save's upserts in edit order, an arrange's in the order wanted."),
	)
}

// commitResult is what a commit, a seal and a revert return.
func (b *builder) commitResult() ir.TypeRef {
	g := b.plan.Graph
	return b.AddType(b.name("CommitResult"), fmt.Sprintf("A ref of the %s graph at its new version, and the commit written.", g), ir.RoleEmbeddedStruct,
		b.FieldOf("ref", b.ref(), true, "The ref at its new version."),
		b.FieldOf("commit", b.commit(), false, "The commit written; absent when there was nothing to commit."),
	)
}

// conflict is one unit both sides of a merge changed differently.
func (b *builder) conflict() ir.TypeRef {
	g := b.plan.Graph
	fields := b.Field("fields", "string", false, "The members of a group, or of a whole entity of a kind that is one unit, that the two sides hold differently.")
	fields.TypeRef.IsArray = true
	return b.AddType(b.name("Conflict"), fmt.Sprintf("One unit both sides of a merge of the %s graph changed differently, or an edit against a delete (path \"\").", g), ir.RoleEmbeddedStruct,
		b.FieldOf("kind", b.kindEnum(), true, "The entity's kind."),
		b.Field("entityKey", b.id, true, "The entity's key."),
		b.Field("path", "string", true, "The unit, named as the row names it: a member of the row (/title), an entry of a keyed member (/timings/bake), or a group of members the graph declares (/rating); empty for the whole entity."),
		b.Field("base", "string", false, "The unit's value in the merge base, as JSON text; absent where it is absent. A group's is the object of its members, and the whole entity's its row."),
		b.Field("ours", "string", false, "The unit's value on the side merged into, as JSON text; absent where it is absent."),
		b.Field("theirs", "string", false, "The unit's value on the side merged, as JSON text; absent where it is absent."),
		fields,
		b.Field("oursAuthor", b.actor, false, "Who wrote our side's row, when the kind names its author."),
		b.Field("theirsAuthor", b.actor, false, "Who wrote their side's row, when the kind names its author."),
	)
}

// resolution settles one conflict.
func (b *builder) resolution() ir.TypeRef {
	g := b.plan.Graph
	take := b.AddEnum(b.name("Take"), fmt.Sprintf("The side of a merge of the %s graph a resolution takes a unit from.", g), "base", "ours", "theirs")
	return b.AddType(b.name("Resolution"), fmt.Sprintf("Settles the conflict at path of one entity of the %s graph: take the unit from one side, or give its value.", g), ir.RoleAPIInput,
		b.FieldOf("kind", b.kindEnum(), true, "The entity's kind."),
		b.Field("entityKey", b.id, true, "The entity's key."),
		b.Field("path", "string", true, "The conflict's path, as the conflict gave it."),
		b.FieldOf("take", take, false, "The side to take the unit from; one of take and value. The whole entity takes a side."),
		b.Field("value", "string", false, "The unit's value, as JSON text (\"null\" is a value); one of take and value. A group's is an object of each of its members."),
	)
}

// mergeResult is what a merge and a rebase return.
func (b *builder) mergeResult() ir.TypeRef {
	g := b.plan.Graph
	conflicts := b.FieldOf("conflicts", b.conflict(), true, "The conflicts left; when there is one, nothing was written.")
	conflicts.TypeRef.IsArray = true
	return b.AddType(b.name("MergeResult"), fmt.Sprintf("The target of a merge of the %s graph, or the change set a rebase moved, and the commit written.", g), ir.RoleEmbeddedStruct,
		b.FieldOf("ref", b.ref(), true, "The ref written, at its new version; as it was when conflicts are left."),
		b.FieldOf("commit", b.commit(), false, "The commit written; absent when conflicts are left."),
		conflicts,
	)
}

// operationEnum is the enum of what a commit did to an entity.
func (b *builder) operationEnum() ir.TypeRef {
	return b.AddEnum(b.name("ChangeOperation"), fmt.Sprintf("What a change of the %s graph did to an entity.", b.plan.Graph), "ADD", "UPDATE", "DELETE")
}

// change is one entity two commits differ on.
func (b *builder) change() ir.TypeRef {
	g := b.plan.Graph
	return b.AddType(b.name("Change"), fmt.Sprintf("One entity two commits of the %s graph differ on.", g), ir.RoleEmbeddedStruct,
		b.FieldOf("kind", b.kindEnum(), true, "The entity's kind."),
		b.Field("entityKey", b.id, true, "The entity's key."),
		b.FieldOf("operation", b.operationEnum(), true, "What the later tree did to the entity."),
		b.Field("row", "string", false, "The entity's canonical row in the later tree, as JSON text; absent for a DELETE."),
	)
}

// entityChange is one commit that changed an entity.
func (b *builder) entityChange() ir.TypeRef {
	g := b.plan.Graph
	b.UseScalar(jsonScalar)
	return b.AddType(b.name("EntityChange"), fmt.Sprintf("One commit of the %s graph's primary line that changed an entity, what it did to it, and the entity's row as of it.", g), ir.RoleEmbeddedStruct,
		b.FieldOf("commit", b.commit(), true, "The commit."),
		b.FieldOf("operation", b.operationEnum(), true, "What the commit did to the entity."),
		b.Field("row", jsonScalar, false, "The entity's row as of the commit, as a tree of the commit holds it: the row type of the entity's kind, with its entity key and its content members. Absent for a DELETE."),
	)
}

// released is a root's release pointer and the released tree.
func (b *builder) released() ir.TypeRef {
	g := b.plan.Graph
	return b.AddType(b.name("Released"), fmt.Sprintf("A root's release pointer of the %s graph and the tree of the commit it names.", g), ir.RoleEmbeddedStruct,
		b.FieldOf("release", b.release(), true, "The release pointer."),
		b.FieldOf("tree", b.tree(), true, "The released tree."),
	)
}

// AddedNames are the names of every type and enum plan adds, sorted.
func AddedNames(plan *Plan) []string {
	out := make([]string, 0, len(plan.Added))
	for _, a := range plan.Added {
		out = append(out, a.Name)
	}
	sort.Strings(out)
	return out
}
