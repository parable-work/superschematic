package verify

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/behaviorlayout"
	"github.com/parable-work/superschematic/internal/generator/behaviortypes"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/loader/behaviorops"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// BehaviorOperationsMessage words a refusal of set's own form.
func BehaviorOperationsMessage(set *ir.OperationSet, problem OperationsProblem) string {
	switch problem {
	case OperationsMember:
		typeName := ""
		if set.BehaviorOperations != nil {
			typeName = set.BehaviorOperations.Type
		}
		return fmt.Sprintf("%s: a @behaviorOperations class has no members: the loader adds one operation for each operation of each behavior %s composes, and the generated server runs it", set.Name, typeName)
	case OperationsAuthenticated:
		return fmt.Sprintf("%s: a @behaviorOperations class does not extend Authenticated: write @auth on the class", set.Name)
	case OperationsEncrypted:
		return fmt.Sprintf("%s: a @behaviorOperations class is not Encrypted: its routes' bodies are its behaviors' parameters, which the generated handlers read as plain JSON", set.Name)
	}
	return ""
}

// SetClauseMessage words the refusal of decorator (@auth,
// @requirePermission or @publicRoute) on the class of set, which is
// none of @behaviorOperations, @graphOperations, @rowFeatureOperations
// and @triageOperations: on every other set the user clause is each
// operation's (D103, D138, #723, #746).
func SetClauseMessage(set *ir.OperationSet, decorator string) string {
	if decorator == "@auth" {
		return fmt.Sprintf("%s: @auth on a class applies only to a @behaviorOperations, @graphOperations, @rowFeatureOperations, @triageOperations, @accessGrantsOperations, @shareLinkOperations, @invitationOperations or @webhookEndpointOperations set; extend Authenticated, or put @auth on each method of %s", set.Name, set.Name)
	}
	return fmt.Sprintf("%s: %s on a class applies only to a @behaviorOperations, @graphOperations, @rowFeatureOperations, @triageOperations, @accessGrantsOperations, @shareLinkOperations, @invitationOperations or @webhookEndpointOperations set; put it on each method of %s", set.Name, decorator, set.Name)
}

// CheckBehaviorOperations runs the checks of the API's @behaviorOperations
// sets alone (checkBehaviorOperations), which Run runs among the rest. The
// loader runs it before it fills the sets (behaviorops.Expand), which it
// runs before Run, so the operations it adds meet every check an authored
// operation meets; when it fails, the pass runs over the sets as written
// and reports its findings among the rest.
func CheckBehaviorOperations(schema *ir.Schema, in Input) *Result {
	r := &Result{}
	checkBehaviorOperations(schema, in, r)
	return r
}

// checkBehaviorOperations validates the API's @behaviorOperations sets
// (D103) and the set-level user clause, before the loader fills them:
// each set's own form; the clause on no other set; the API's database
// (in.Database), the table the set names and the behaviors on its fields;
// one set per table; and the names and MCP handles the expansion adds.
// Everything the expansion relies on is checked here, so the expansion
// itself cannot fail. Run runs it again after the expansion, which it
// does not refuse: an operation the expansion added is the set's own, and
// a name whose definition it added is its own.
func checkBehaviorOperations(schema *ir.Schema, in Input, r *Result) {
	var sets []*ir.OperationSet
	for _, set := range schema.OperationSets {
		if set == nil {
			continue
		}
		if set.IsBehaviorOperations() {
			sets = append(sets, set)
			continue
		}
		if set.TakesSetClause() || set.IsModerationOperations() || set.IsMCPEvents() {
			// These sets check their own class clauses.
			continue
		}
		if set.Auth {
			r.errorf("", "%s", SetClauseMessage(set, "@auth"))
		}
		if len(set.Permissions) > 0 {
			r.errorf("", "%s", SetClauseMessage(set, "@requirePermission"))
		}
		if set.Public {
			r.errorf("", "%s", SetClauseMessage(set, "@publicRoute"))
		}
	}
	if len(sets) == 0 {
		return
	}
	if schema.Kind != ir.SchemaKindAPI {
		for _, set := range sets {
			r.errorf("", "%s: @behaviorOperations is only allowed in an API schema (this schema has kind %s)", set.Name, schema.Kind)
		}
		return
	}
	var formed []*ir.OperationSet
	for _, set := range sets {
		failed := len(r.Errors)
		// A batch of a behavior operation is the set's own too (#819).
		checkOperationClass(set, BehaviorOperationsMessage, func(op *ir.FieldDef) bool {
			return op.BehaviorOperation != nil || op.BatchOperation != nil
		}, r)
		checkPublicOperationSet(set, r)
		if set.BehaviorOperations.MCP != nil {
			checkBehaviorOperationsMCPStructure(set, in.registry(), r)
		}
		if len(r.Errors) == failed {
			formed = append(formed, set)
		}
	}
	if len(formed) == 0 {
		return
	}
	db, ok := apiDatabase(schema, formed, "@behaviorOperations", "behaviors", func(set *ir.OperationSet) (string, string) {
		return set.Name, set.BehaviorOperations.Type
	}, r)
	if !ok {
		return
	}
	reg := in.registry()
	planner := behaviorops.NewPlanner(in.Database, reg)
	served := map[string]*ir.OperationSet{}
	var planned []operationPlan
	for _, set := range formed {
		typeName := set.BehaviorOperations.Type
		if !importedFromDatabase(schema, db, set.Name, "@behaviorOperations", typeName, tableImport, r) {
			continue
		}
		if in.Database == nil {
			// The loader reads the database for an API with such a set;
			// without it, the table cannot be checked.
			continue
		}
		td, ok := behaviorOperationsTable(set, in.Database, reg, r)
		if !ok {
			continue
		}
		if other := served[typeName]; other != nil {
			r.errorf("", "%s: @behaviorOperations names %s, which %s names too: an API serves a table's behavior operations from one set", set.Name, typeName, other.Name)
			continue
		}
		served[typeName] = set
		if set.BehaviorOperations.MCP != nil && !checkBehaviorOperationsMCPTargets(set, td, reg, r) {
			continue
		}
		plan, err := planner.PlanSet(set)
		if err != nil {
			r.errorf("", "%s: @behaviorOperations(%s): %v", set.Name, typeName, err)
			continue
		}
		planned = append(planned, operationPlan{set: set, decorator: "@behaviorOperations(" + typeName + ")", Plan: plan.Expansion()})
		warnQueuesUnrun(schema, set, td, in.Database, reg, r)
		warnListensUnrun(schema, set, td, in.Database, reg, r)
		warnOverrideCovered(set, td, r)
	}
	checkOrderedOperations(schema, planned, ir.OriginBehavior, (*ir.OperationSet).IsBehaviorOperations, r)
}

// operationRoute is the method and path the generated servers route op of
// the namespace at, as apigen builds them: an explicit @rest path below
// /api, or /api/<namespace>/<operation> and a segment for each argument a
// path takes. It reports false for an operation that names no method.
func operationRoute(schema *ir.Schema, namespace string, op *ir.FieldDef) (string, string, bool) {
	method := strings.ToUpper(op.HTTPMethod)
	if method == "" {
		return "", "", false
	}
	if op.RestPath != "" {
		return method, "/api/" + strings.Trim(op.RestPath, "/"), true
	}
	parts := []string{"api"}
	if namespace != "" && namespace != "root" {
		parts = append(parts, namespace)
	}
	parts = append(parts, codegen.ToKebabCase(op.Name))
	for _, arg := range op.Arguments {
		if arg != nil && !arg.IsQuery && pathLike(schema, arg.TypeRef) {
			parts = append(parts, "{"+arg.Name+"}")
		}
	}
	return method, "/" + strings.Join(parts, "/"), true
}

// pathLike reports whether an argument of type ref travels in the path of
// an operation with no @rest path, as apigen's isPathParamType says: a
// scalar that is a path, a UUID, an id or an integer, or a string.
func pathLike(schema *ir.Schema, ref ir.TypeRef) bool {
	if ref.IsArray || ref.IsMap {
		return false
	}
	if def := schema.Scalars[ref.Name]; def != nil {
		traits := codegen.BuildScalarTraits(def, codegen.BuildScalarTokens(ref.Name), def.TypeMappings["go"])
		return traits.IsPathLike || traits.IsUUIDLike || traits.IsIDLike || traits.IsIntegerLike
	}
	return codegen.LanguagePrimitiveTraits(ref.Name).IsPathLike
}

// routesMatch reports whether two routes' paths reach one request: as many
// segments, each pair the same text or one a {parameter}.
func routesMatch(a, b string) bool {
	as, bs := strings.Split(strings.Trim(a, "/"), "/"), strings.Split(strings.Trim(b, "/"), "/")
	if len(as) != len(bs) {
		return false
	}
	for i := range as {
		if as[i] != bs[i] && !isPathParameter(as[i]) && !isPathParameter(bs[i]) {
			return false
		}
	}
	return true
}

// isPathParameter reports whether a path segment is a {parameter}.
func isPathParameter(segment string) bool {
	return len(segment) > 2 && strings.HasPrefix(segment, "{") && strings.HasSuffix(segment, "}")
}

// warnQueuesUnrun warns when set serves td, whose behaviors keep
// deadlines, whose writes are heard (its change queue's marker names who
// hears them) or whose behaviors emit events (its event queue's, each
// behavior with its kinds, D104), and the API declares no
// @behaviorWorker of td to run them (D103). It is a warning, not a
// refusal: another API over the database
// may run them, and a table whose queues nothing runs is the author's to
// choose, whose messages wait; the docs and the agent skill say why not to.
func warnQueuesUnrun(schema *ir.Schema, set *ir.OperationSet, td *ir.TypeDef, db *ir.Schema, reg *registry.Registry, r *Result) {
	var kept []string
	if arming := armingBehaviors(td, reg); len(arming) > 0 {
		kept = append(kept, "deadlines ("+strings.Join(arming, ", ")+")")
	}
	if queue := db.BehaviorQueueOf(td.Name, ir.BehaviorQueueChanges); queue != nil {
		var who []string
		if hearing := queue.BehaviorQueue.Behaviors; len(hearing) > 0 {
			who = append(who, strings.Join(hearing, ", "))
		}
		if heardBy := queue.BehaviorQueue.HeardBy; len(heardBy) > 0 {
			who = append(who, "heard by "+strings.Join(heardBy, ", "))
		}
		kept = append(kept, "changes ("+strings.Join(who, "; ")+")")
	}
	decisions := "D103"
	if queue := db.BehaviorQueueOf(td.Name, ir.BehaviorQueueEvents); queue != nil {
		var who []string
		for _, name := range queue.BehaviorQueue.Behaviors {
			behavior, ok := reg.Behavior(name)
			if !ok {
				continue
			}
			kinds := make([]string, 0, len(behavior.Events))
			for _, event := range behavior.Events {
				kinds = append(kinds, event.Kind)
			}
			kinds = append(kinds, registry.TableEventKinds(name)...)
			who = append(who, name+": "+strings.Join(kinds, ", "))
		}
		kept = append(kept, "events ("+strings.Join(who, "; ")+")")
		decisions = "D103, D104"
	}
	if len(kept) == 0 || behaviorWorkerOf(schema, td.Name) {
		return
	}
	r.warnf("", "%s: %s's behaviors keep %s for a worker to run, and %s declares no @behaviorWorker(%s): nothing runs them until a worker does; declare one on this API or another over %s (%s)", set.Name, td.Name, joinAnd(kept), schema.Name, td.Name, db.Name, decisions)
}

// warnListensUnrun warns when set serves td, whose uses hear another
// table's writes through a relation of it (registry.BehaviorListens:
// Reactions' allTerminal and anyTerminal), and the API declares no
// @behaviorWorker of that table, whose change queue carries those writes
// (D103): td's rules over it do not run until a worker of that table does.
// It names each such table once, with its links, and is a warning for the
// reasons warnQueuesUnrun's is. A table td hears through a relation of its
// own is warnQueuesUnrun's.
func warnListensUnrun(schema *ir.Schema, set *ir.OperationSet, td *ir.TypeDef, db *ir.Schema, reg *registry.Registry, r *Result) {
	var heard []string
	behaviors := map[string][]string{}
	links := map[string][]string{}
	for _, ref := range td.TableBehaviors() {
		for _, listen := range reg.BehaviorListens(ref.Name, ref.Config) {
			if listen.Type == td.Name || db.BehaviorQueueOf(listen.Type, ir.BehaviorQueueChanges) == nil {
				continue
			}
			if !slices.Contains(heard, listen.Type) {
				heard = append(heard, listen.Type)
			}
			if !slices.Contains(behaviors[listen.Type], ref.Name) {
				behaviors[listen.Type] = append(behaviors[listen.Type], ref.Name)
			}
			if link := listen.Type + "." + listen.Link; !slices.Contains(links[listen.Type], link) {
				links[listen.Type] = append(links[listen.Type], link)
			}
		}
	}
	for _, other := range heard {
		if behaviorWorkerOf(schema, other) {
			continue
		}
		r.warnf("", "%s: %s's %s hear %s's writes through %s, which %s's change queue carries, and %s declares no @behaviorWorker(%s): %s's rules over %s do not run until a worker of %s does; declare one on this API or another over %s (D103)",
			set.Name, td.Name, strings.Join(behaviors[other], ", "), other, strings.Join(links[other], ", "), other, schema.Name, other, td.Name, other, other, db.Name)
	}
}

// behaviorWorkerOf reports whether schema declares a @behaviorWorker of
// the table typeName.
func behaviorWorkerOf(schema *ir.Schema, typeName string) bool {
	for _, worker := range schema.Workers {
		if worker != nil && worker.BehaviorWorker != nil && worker.BehaviorWorker.Type == typeName {
			return true
		}
	}
	return false
}

// armingBehaviors are the behaviors of td's table uses that arm deadlines,
// each once, in list order.
func armingBehaviors(td *ir.TypeDef, reg *registry.Registry) []string {
	var out []string
	for _, ref := range td.TableBehaviors() {
		if b, ok := reg.Behavior(ref.Name); ok && registry.TableArmsDeadlines(ref.Name, b.ArmsDeadlines, ref.Config) && !slices.Contains(out, ref.Name) {
			out = append(out, ref.Name)
		}
	}
	return out
}

// behaviorOperationsTable returns the table set names, a table of db that
// composes a behavior, by implements or on a field, keyed by one field,
// refusing the set when it is not. An operation of a use that runs on the
// schema or a namespace as a whole, not on a row (Lease's expireHolder),
// is one a command without a row would run, which the core does not take
// yet: the set leaves it out and the build warns of it, once per set, use
// and operation (D103, D104).
func behaviorOperationsTable(set *ir.OperationSet, db *ir.Schema, reg *registry.Registry, r *Result) (*ir.TypeDef, bool) {
	typeName := set.BehaviorOperations.Type
	td := db.Types[typeName]
	switch {
	case td == nil:
		r.errorf("", "%s: @behaviorOperations names %s, which %s does not declare", set.Name, typeName, db.Name)
		return nil, false
	case td.Role != ir.RoleDBTable || td.JsonField:
		r.errorf("", "%s: @behaviorOperations names %s, which is not a table of %s: a set serves a table one of whose fields is a behavior (D103)", set.Name, typeName, db.Name)
		return nil, false
	case len(td.TableBehaviors()) == 0:
		r.errorf("", "%s: @behaviorOperations names %s, a table of %s that composes no behavior; a set serves a table that does, such as status: Workflow<{ ... }> or implements Timers<%s, { ... }> (D103)", set.Name, typeName, db.Name, typeName)
		return nil, false
	}
	var keys []string
	for _, fd := range td.Fields {
		if fd.Key {
			keys = append(keys, fd.Name)
		}
	}
	switch {
	case len(keys) == 0:
		r.errorf("", "%s: @behaviorOperations names %s, which has no @key field: its operations' routes address a row by its key", set.Name, typeName)
		return nil, false
	case len(keys) > 1:
		r.errorf("", "%s: @behaviorOperations names %s, whose key is %d fields (%s): its operations' routes address a row by one", set.Name, typeName, len(keys), strings.Join(keys, ", "))
		return nil, false
	}
	ok := true
	// The uses whose behaviors take a precondition, whose entries every
	// operation's input presents in its preconditions member (D104).
	var preconditioned []string
	for _, ref := range td.TableBehaviors() {
		if declaration, registered := reg.Behavior(ref.Name); registered && behaviorops.TakesPreconditions(declaration) {
			preconditioned = append(preconditioned, ref.UseID())
		}
	}
	for _, ref := range td.TableBehaviors() {
		declaration, registered := reg.Behavior(ref.Name)
		if !registered {
			// The database's own load refuses it.
			ok = false
			continue
		}
		if len(preconditioned) > 0 {
			for _, op := range declaration.Operations {
				if takesParameter(op.ParamsSchema, behaviorops.PreconditionsMember) {
					r.errorf("", "%s: %s's %s is %s, whose operation %s takes a parameter %s, the member every behavior operation's input on %s presents the caller's preconditions in, since its uses %s take one (D16, D104): rename the parameter, or serve the table's operations from code of the project's own", set.Name, typeName, ref.UseID(), behaviortypes.An(ref.Name), op.Name, behaviorops.PreconditionsMember, typeName, strings.Join(preconditioned, ", "))
					ok = false
				}
			}
		}
		for _, op := range declaration.Operations {
			if !behaviorops.Serves(op) {
				r.warnf("", "%s: %s's %s is %s, whose operation %s runs on a namespace as a whole: @behaviorOperations serves the operations a behavior runs on a row or on its table, and leaves %s out (D103, D104)", set.Name, typeName, ref.UseID(), behaviortypes.An(ref.Name), op.Name, op.Name)
				continue
			}
			if why := registry.TableLeavesOut(ref.Name, op.Name); why != "" {
				r.warnf("", "%s: %s's %s is %s, whose operation %s a table leaves out: %s, and @behaviorOperations leaves it out (D104)", set.Name, typeName, ref.UseID(), behaviortypes.An(ref.Name), op.Name, why)
			}
		}
	}
	return td, ok
}

// takesParameter reports whether an operation's paramsSchema declares the
// property name.
func takesParameter(paramsSchema json.RawMessage, name string) bool {
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if json.Unmarshal(paramsSchema, &schema) != nil {
		return false
	}
	_, ok := schema.Properties[name]
	return ok
}

// setNamespace is the namespace the generators put a set's operations in,
// as apigen names it (codegen.OperationNamespace): its name without a Queries,
// Mutations, Operations or Actions suffix, in kebab case; root for Query
// and Mutation.
func setNamespace(set string) string {
	if set == "Query" || set == "Mutation" {
		return "root"
	}
	name := set
	for _, suffix := range []string{"Queries", "Mutations", "Operations", "Actions"} {
		name = strings.TrimSuffix(name, suffix)
	}
	if name == "" {
		name = set
	}
	return codegen.ToKebabCase(name)
}

// checkBehaviorOperationsMCPStructure validates the structural and policy
// invariants of set.BehaviorOperations.MCP (for both TS and JSON/YAML forms).
func checkBehaviorOperationsMCPStructure(set *ir.OperationSet, reg *registry.Registry, r *Result) {
	mcp := set.BehaviorOperations.MCP
	policy := reg.ToolInvocationPolicy()
	checkRule := func(path string, hidden bool, reason, inv, writeInv string, allowWrite bool) {
		if hidden {
			if strings.TrimSpace(reason) == "" {
				r.errorf("", "%s: @behaviorOperations %s: hidden: true requires a non-empty reason", set.Name, path)
			}
			if inv != "" || writeInv != "" {
				r.errorf("", "%s: @behaviorOperations %s: hidden: true cannot be combined with invocationPolicy or writeInvocationPolicy", set.Name, path)
			}
		} else if reason != "" {
			r.errorf("", "%s: @behaviorOperations %s: reason applies only when hidden is true", set.Name, path)
		}
		if inv != "" {
			if err := policy.CheckValue(inv); err != nil {
				r.errorf("", "%s: @behaviorOperations %s.invocationPolicy: %v", set.Name, path, err)
			}
		}
		if writeInv != "" {
			if !allowWrite {
				r.errorf("", "%s: @behaviorOperations %s does not take writeInvocationPolicy; use invocationPolicy on an individual operation", set.Name, path)
			} else if err := policy.CheckValue(writeInv); err != nil {
				r.errorf("", "%s: @behaviorOperations %s.writeInvocationPolicy: %v", set.Name, path, err)
			}
		}
	}
	checkRule("mcp", mcp.Hidden, mcp.Reason, mcp.InvocationPolicy, mcp.WriteInvocationPolicy, true)
	for _, use := range slices.Sorted(maps.Keys(mcp.Behaviors)) {
		rule := mcp.Behaviors[use]
		if rule == nil {
			continue
		}
		checkRule("mcp.behaviors."+use, rule.Hidden, rule.Reason, rule.InvocationPolicy, rule.WriteInvocationPolicy, true)
	}
	for _, opKey := range slices.Sorted(maps.Keys(mcp.Operations)) {
		rule := mcp.Operations[opKey]
		if rule == nil {
			continue
		}
		checkRule("mcp.operations."+opKey, rule.Hidden, rule.Reason, rule.InvocationPolicy, rule.WriteInvocationPolicy, false)
	}
}

// checkBehaviorOperationsMCPTargets checks that every behavior use and
// operation named in set.BehaviorOperations.MCP exists on td and is served by
// the set, and that no two operation keys alias the same operation.
func checkBehaviorOperationsMCPTargets(set *ir.OperationSet, td *ir.TypeDef, reg *registry.Registry, r *Result) bool {
	mcp := set.BehaviorOperations.MCP
	uses := map[string]bool{}
	var useList []string
	// canonical maps both "<use>.<op>" and expanded OperationName(use, op) to "<use>.<op>".
	canonical := map[string]string{}
	var canonicalList []string
	for _, ref := range td.TableBehaviors() {
		use := behaviorlayout.UseMember(ref)
		if !uses[use] {
			uses[use] = true
			useList = append(useList, use)
		}
		decl, ok := reg.Behavior(ref.Name)
		if !ok {
			continue
		}
		for _, op := range decl.Operations {
			if !behaviorops.Serves(op) || registry.TableLeavesOut(ref.Name, op.Name) != "" {
				continue
			}
			dotted := use + "." + op.Name
			expanded := behaviorops.OperationName(use, op.Name)
			canonical[dotted] = dotted
			canonical[expanded] = dotted
			canonicalList = append(canonicalList, dotted)
		}
		if behaviorops.HasView(decl) {
			dotted := use + "." + behaviorops.ViewOperation
			expanded := behaviorops.OperationName(use, behaviorops.ViewOperation)
			canonical[dotted] = dotted
			canonical[expanded] = dotted
			canonicalList = append(canonicalList, dotted)
		}
	}
	slices.Sort(useList)
	slices.Sort(canonicalList)
	ok := true
	for _, use := range slices.Sorted(maps.Keys(mcp.Behaviors)) {
		if !uses[use] {
			r.errorf("", "%s: @behaviorOperations(%s) mcp.behaviors names %q, which is not a behavior of %s (have: %s)", set.Name, td.Name, use, td.Name, strings.Join(useList, ", "))
			ok = false
		}
	}
	seenOp := map[string]string{}
	for _, key := range slices.Sorted(maps.Keys(mcp.Operations)) {
		target, exists := canonical[key]
		if !exists {
			r.errorf("", "%s: @behaviorOperations(%s) mcp.operations names %q, which is not a served operation of %s (have: %s)", set.Name, td.Name, key, td.Name, strings.Join(canonicalList, ", "))
			ok = false
			continue
		}
		if prev, dup := seenOp[target]; dup {
			r.errorf("", "%s: @behaviorOperations(%s) mcp.operations names %q and %q, which both refer to %s", set.Name, td.Name, prev, key, target)
			ok = false
			continue
		}
		seenOp[target] = key
	}
	return ok
}
