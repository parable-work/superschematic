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

// BehaviorOperationsProblem is a refusal of a @behaviorOperations set's
// own form (D103) that the TypeScript reader reports at its node and the
// pass for every form.
type BehaviorOperationsProblem int

const (
	// BehaviorOperationsMember is a member of the class, or an authored
	// operation in the set: the loader adds the set's operations.
	BehaviorOperationsMember BehaviorOperationsProblem = iota
	// BehaviorOperationsAuthenticated is an Authenticated base, which the
	// IR keeps only on the operations, so only the TypeScript reader sees
	// it.
	BehaviorOperationsAuthenticated
	// BehaviorOperationsEncrypted is an Encrypted base.
	BehaviorOperationsEncrypted
)

// BehaviorOperationsMessage words a refusal of set's own form.
func BehaviorOperationsMessage(set *ir.OperationSet, problem BehaviorOperationsProblem) string {
	switch problem {
	case BehaviorOperationsMember:
		typeName := ""
		if set.BehaviorOperations != nil {
			typeName = set.BehaviorOperations.Type
		}
		return fmt.Sprintf("%s: a @behaviorOperations class has no members: the loader adds one operation for each operation of each behavior %s composes, and the generated server runs it", set.Name, typeName)
	case BehaviorOperationsAuthenticated:
		return fmt.Sprintf("%s: a @behaviorOperations class does not extend Authenticated: write @auth on the class", set.Name)
	case BehaviorOperationsEncrypted:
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
		if set.IsGraphOperations() || set.IsRowFeatureOperations() || set.IsTriageOperations() || set.IsAccessGrantsOperations() || set.IsShareLinkOperations() || set.IsInvitationOperations() || set.IsErasureOperations() || set.IsModerationOperations() || set.IsWebhookEndpointOperations() || set.IsImporter() || set.IsMCPEvents() {
			// A @graphOperations set takes the clause too (D138), and so
			// does a @rowFeatureOperations set (#723): their own checks
			// hold it (checkGraphOperations, checkRowFeatureOperations),
			// and so does a @triageOperations set's (#746).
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
		if set.Encrypted {
			r.errorf("", "%s", BehaviorOperationsMessage(set, BehaviorOperationsEncrypted))
		}
		for _, op := range set.Operations {
			// An operation the expansion added is the set's own; any other
			// was authored. A batch of one is the set's too (#819).
			if op.BehaviorOperation == nil && op.BatchOperation == nil {
				r.errorf("", "%s", BehaviorOperationsMessage(set, BehaviorOperationsMember))
				break
			}
		}
		if set.Public {
			// Every operation the expansion adds is the set's @publicRoute,
			// which takes no service clause from its set
			// (ir.EffectiveServiceCallers): the class's would reach no route.
			switch {
			case set.Auth:
				r.errorf("", "%s: @publicRoute contradicts @auth on the class: a public route needs no caller", set.Name)
			case len(set.Permissions) > 0:
				r.errorf("", "%s: @publicRoute contradicts @requirePermission on the class: a public route needs no caller", set.Name)
			case set.ServiceCallers != nil:
				r.errorf("", "%s: @publicRoute contradicts @%s on the class: a public route needs no caller", set.Name, serviceClauseDecorator(set.ServiceCallers.Mode))
			}
		}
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
	db, ok := behaviorOperationsDatabase(schema, formed, r)
	if !ok {
		return
	}
	reg := in.registry()
	planner := behaviorops.NewPlanner(in.Database, reg)
	served := map[string]*ir.OperationSet{}
	var planned []plannedSet
	for _, set := range formed {
		typeName := set.BehaviorOperations.Type
		if !tableImportedFrom(schema, set, db, r) {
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
		planned = append(planned, plannedSet{set: set, td: td, plan: plan})
		warnQueuesUnrun(schema, set, td, in.Database, reg, r)
		warnListensUnrun(schema, set, td, in.Database, reg, r)
		warnOverrideCovered(set, td, r)
	}
	checkBehaviorOperationNames(schema, planned, r)
	checkTableRoutes(schema, planned, r)
}

// checkTableRoutes refuses an operation of the table as a whole the
// expansion adds (D104), routed at POST <type>/<member>/<op> with no key,
// whose method another operation of the API shares and whose path that
// operation's matches, a {parameter} read as any one segment on either
// side: which of the two a request reaches would be the router's
// precedence to decide, which differs among the generated servers. The
// API's own operations and every set's added ones are held to it.
func checkTableRoutes(schema *ir.Schema, planned []plannedSet, r *Result) {
	type route struct {
		owner, method, path string
	}
	var routes []route
	for _, set := range schema.OperationSets {
		if set == nil || set.IsBehaviorOperations() {
			continue
		}
		namespace := setNamespace(set.Name)
		for _, op := range set.Operations {
			if op == nil {
				continue
			}
			if method, path, ok := operationRoute(schema, namespace, op); ok {
				routes = append(routes, route{owner: set.Name + "." + op.Name, method: method, path: path})
			}
		}
	}
	for _, p := range planned {
		for _, op := range p.plan.Operations {
			routes = append(routes, route{owner: p.set.Name + "." + op.Name, method: op.HTTPMethod, path: "/api/" + op.RestPath})
		}
	}
	for _, p := range planned {
		for _, op := range p.plan.Operations {
			if !op.BehaviorOperation.Table {
				continue
			}
			owner, path := p.set.Name+"."+op.Name, "/api/"+op.RestPath
			for _, other := range routes {
				if other.owner == owner || other.method != op.HTTPMethod || !routesMatch(path, other.path) {
					continue
				}
				set, name, _ := strings.Cut(other.owner, ".")
				r.errorf("", "%s: the operation %s it adds is routed at POST %s, which %s.%s's POST %s also matches: rename one, or serve the table's operations from code of the project's own (D104)", p.set.Name, op.Name, path, set, name, other.path)
			}
		}
	}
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

// plannedSet is a set whose table passed its checks, and what the
// expansion adds for it.
type plannedSet struct {
	set  *ir.OperationSet
	td   *ir.TypeDef
	plan *behaviorops.Plan
}

// behaviorOperationsDatabase returns the API's database
// (ir.Schema.Database), refusing each set when the API connects to none,
// or to several DB dependencies and names no authDb.
func behaviorOperationsDatabase(schema *ir.Schema, sets []*ir.OperationSet, r *Result) (string, bool) {
	db, _, ok := schema.Database()
	if ok {
		return db, true
	}
	var deps int
	for _, dep := range schema.Dependencies {
		if dep.Kind == ir.SchemaKindDB {
			deps++
		}
	}
	for _, set := range sets {
		typeName := set.BehaviorOperations.Type
		if deps > 1 {
			r.errorf("", "%s: @behaviorOperations(%s) runs %s's behaviors on the API's database, and %s names %d DB dependencies and no authDb: set its authDb to the one that declares %s", set.Name, typeName, typeName, schema.Name, deps, typeName)
			continue
		}
		r.errorf("", "%s: @behaviorOperations(%s) runs %s's behaviors on the API's database, and %s connects to none: set its authDb, or give it one DB dependency, the DB service that declares %s", set.Name, typeName, typeName, schema.Name, typeName)
	}
	return "", false
}

// tableImportedFrom reports whether the API imports set's table from db, its
// database, refusing the set when it does not.
func tableImportedFrom(schema *ir.Schema, set *ir.OperationSet, db string, r *Result) bool {
	typeName := set.BehaviorOperations.Type
	from := ""
	for _, imp := range schema.Imports {
		for _, name := range imp.Types {
			if name != typeName {
				continue
			}
			service := imp.Package
			if i := strings.LastIndex(service, "/"); i >= 0 {
				service = service[i+1:]
			}
			if service == db {
				return true
			}
			if from == "" {
				from = service
			}
		}
	}
	if from == "" {
		r.errorf("", "%s: @behaviorOperations names %s, which %s does not import; import it from %s, its database", set.Name, typeName, schema.Name, db)
		return false
	}
	r.errorf("", "%s: @behaviorOperations names %s, which %s imports from %s, not from %s, its database (its authDb, or its one DB dependency)", set.Name, typeName, schema.Name, from, db)
	return false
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

// checkBehaviorOperationNames refuses a type or an enum the expansion adds
// whose name the API already declares or imports, or that two sets' uses
// add; an operation it adds whose name another operation of its namespace
// takes, which every generator names its handler, its method and its tool
// by; and an MCP handle longer than @mcp accepts, or one another tool
// takes. A definition or an operation the expansion added is its own.
func checkBehaviorOperationNames(schema *ir.Schema, planned []plannedSet, r *Result) {
	// The operations of the API's other sets, by namespace and name, and
	// the handles of their visible tools, each with the operation that
	// takes it; the planned operations join them as they are checked.
	operations, handles := map[string]string{}, map[string]string{}
	for _, set := range schema.OperationSets {
		if set == nil || set.IsBehaviorOperations() {
			continue
		}
		namespace := setNamespace(set.Name)
		for _, op := range set.Operations {
			if op == nil {
				continue
			}
			operations[namespace+"."+op.Name] = set.Name + "." + op.Name
			if op.MCP != nil && !op.MCP.Hidden && op.MCP.Handle != "" {
				handles[op.MCP.Handle] = set.Name + "." + op.Name
			}
		}
	}
	imported := map[string]bool{}
	for _, imp := range schema.Imports {
		for _, name := range imp.Types {
			imported[name] = true
		}
	}
	declared := func(name string) bool {
		if imported[name] {
			return true
		}
		if td := schema.Types[name]; td != nil {
			return td.Origin != ir.OriginBehavior
		}
		if ed := schema.Enums[name]; ed != nil {
			return ed.Origin != ir.OriginBehavior
		}
		return schema.Unions[name] != nil || schema.Scalars[name] != nil
	}
	added := map[string]bool{}
	for _, p := range planned {
		typeName := p.set.BehaviorOperations.Type
		for _, a := range p.plan.Added {
			if declared(a.Name) || added[a.Name] {
				r.errorf("", "%s: @behaviorOperations(%s) adds the %s %s, for %s's %s %s, and %s already declares or imports one of that name; rename it", p.set.Name, typeName, a.Kind, a.Name, typeName, a.Use, a.Operation, schema.Name)
			}
			added[a.Name] = true
		}
		namespace := setNamespace(p.set.Name)
		for _, op := range p.plan.Operations {
			marker := op.BehaviorOperation
			owner := p.set.Name + "." + op.Name
			if other, taken := operations[namespace+"."+op.Name]; taken {
				r.errorf("", "%s: @behaviorOperations(%s) adds the operation %s, for %s's %s %s, to the namespace %s, where %s takes that name; rename that operation, or name the set for another namespace", p.set.Name, typeName, op.Name, typeName, marker.Use, marker.Operation, namespace, other)
			}
			operations[namespace+"."+op.Name] = owner
			handle := op.MCP.Handle
			if handle == "" {
				// A hidden tool, of a set that admits only services.
				continue
			}
			if len(handle) > ir.MCPHandleMaxLength {
				r.errorf("", "%s: the MCP handle of %s's %s %s, %q, is longer than %d characters (D11)", p.set.Name, typeName, marker.Use, marker.Operation, handle, ir.MCPHandleMaxLength)
			}
			if other, taken := handles[handle]; taken {
				r.errorf("", "%s: @behaviorOperations(%s) adds the MCP tool %q, for %s's %s %s, and %s's @mcp takes that handle; rename that handle (D11)", p.set.Name, typeName, handle, typeName, marker.Use, marker.Operation, other)
			}
			handles[handle] = owner
		}
	}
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
