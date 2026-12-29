package tsreader

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// walker converts the AST of a service's schema files into the v2 Schema IR.
// One walker walks one service; it shares the service program's checker.
type walker struct {
	checker     *typeChecker
	packages    *packageIndex
	schema      *ir.Schema
	cfg         *SchemaConfig
	sp          *serviceProgram
	servicePath string

	// reg answers which packages are authoring packages, which decorators
	// exist for which target and what each schema kind permits. The walker
	// keeps no copy of any of it.
	reg *registry.Registry

	// classFields memoizes flattened field lists per class declaration so
	// heritage chains and @source targets resolve once.
	classFields map[*astNode][]*ir.FieldDef

	// classUses holds, beside classFields, the behaviors each class
	// declaration composes on its own fields (D103), in field order.
	classUses map[*astNode][]fieldUse

	// classImplements holds, beside classFields, the behaviors each class
	// declaration implements (D103), in the order of its implements
	// clause.
	classImplements map[*astNode][]fieldUse

	// classBundles holds, beside classFields, the bundles each class
	// declaration implements (D103, step 5), in the order of its
	// implements clause, each with the parts its settings were substituted
	// into.
	classBundles map[*astNode][]bundleUse

	// imports accumulates cross-service named imports: package -> symbols.
	imports map[string]map[string]bool

	// externals collects the qualified names cross-service references use,
	// fed to Validate as known externals.
	externals map[string]bool

	// importSites collects every package import occurrence with its source
	// location, for the format-agnostic verification pass.
	importSites []verify.ImportSite

	// capabilityUses collects every core decorator and type wrapper the
	// service's own sources write, with its location, for the registry's
	// capability profile (verify.Input.CapabilityUses). It stays empty when
	// the registry has no profile. capabilityUseSeen holds the sites
	// recorded, since a class's fields are resolved once for the class and
	// once for each class that extends it.
	capabilityUses    []verify.CapabilityUse
	capabilityUseSeen map[string]bool

	// externalTypes collects the flattened definitions of cross-service
	// @source targets (keyed by service-qualified name), resolved through
	// the compiler for the verification pass.
	externalTypes map[string]*ir.TypeDef

	// externalEnums collects compiler-resolved dependency enums used by local
	// fields so composite defaults can validate serialized enum values.
	externalEnums map[string]*ir.EnumDef

	// externalUnions collects compiler-resolved dependency variant unions used
	// by local fields or operations so checkVariants can verify them at load
	// time (D149). externalUnionOwners tracks the declaring package of each
	// entry to detect bare-name collisions across dependencies.
	externalUnions      map[string]*ir.UnionDef
	externalUnionOwners map[string]string

	// relationTargets holds the class declaration each Relation field names,
	// so applySource can flatten the types an @source target relates to.
	relationTargets map[*ir.FieldDef]*astNode

	// suppressRecording disables import recording while resolving a foreign
	// class's fields (an @source target): only this schema's own references
	// belong in Imports.
	suppressRecording bool

	// foreignClass is set while resolving the fields of a class another
	// service declares (a cross-service @source target): its decorators
	// answer to that service's kind, which that service's own load checks,
	// so a DB table's or a projection's @column passes here (D90).
	foreignClass bool

	// identityTables records the class node of each type that takes a user
	// model trait and stands where one may, for the base-class check once
	// every file is walked (finishIdentityTraits).
	identityTables map[string]*astNode

	// environments counts the @environment classes walked so far. The
	// files are walked in path order and a file's statements in source
	// order, so the count numbers each class in declaration order
	// (EnvironmentDecl.Order), which the decorator's handler cannot see.
	environments int

	errs SchemaErrorList
}

func newWalker(sp *serviceProgram, cfg *SchemaConfig, schema *ir.Schema, packages *packageIndex, reg *registry.Registry) *walker {
	return &walker{
		checker:             sp.checker(),
		packages:            packages,
		schema:              schema,
		cfg:                 cfg,
		sp:                  sp,
		servicePath:         sp.servicePath,
		reg:                 reg,
		classFields:         make(map[*astNode][]*ir.FieldDef),
		classUses:           make(map[*astNode][]fieldUse),
		classImplements:     make(map[*astNode][]fieldUse),
		classBundles:        make(map[*astNode][]bundleUse),
		imports:             make(map[string]map[string]bool),
		externals:           make(map[string]bool),
		externalTypes:       make(map[string]*ir.TypeDef),
		externalEnums:       make(map[string]*ir.EnumDef),
		externalUnions:      make(map[string]*ir.UnionDef),
		externalUnionOwners: make(map[string]string),

		relationTargets: make(map[*ir.FieldDef]*astNode),

		identityTables: make(map[string]*astNode),
	}
}

// typeComment is the comment of a declaration: a class, an interface, a
// type alias or an enum. It is leadingComment (D100), or under the naming
// file's type_comments = "leading" every comment of the declaration's
// leading trivia as written (leadingTriviaComment). A member's comment is
// leadingComment under either value.
func (w *walker) typeComment(node *astNode) string {
	if w.reg != nil && w.reg.Naming().TypeComments == registry.TypeCommentsLeading {
		return w.remarks(leadingTriviaComment(leadingTrivia(node)))
	}
	return w.remarks(leadingComment(node))
}

// memberComment is the comment of a field, a method or a member of an
// interface: leadingComment, under the naming file's private_remarks.
func (w *walker) memberComment(node *astNode) string {
	return w.remarks(leadingComment(node))
}

// memberTitle is the package's memberTitle, its comment under the naming
// file's private_remarks.
func (w *walker) memberTitle(node *astNode) (title, comment string, err error) {
	title, comment, err = memberTitle(node)
	return title, w.remarks(comment), err
}

// remarks is comment as the naming file's private_remarks reads it: as
// written (default), or without its @privateRemarks sections under
// "drop".
func (w *walker) remarks(comment string) string {
	if w.reg != nil && w.reg.Naming().PrivateRemarks == registry.PrivateRemarksDrop {
		return withoutPrivateRemarks(comment)
	}
	return comment
}

// addErr records a schema error and keeps walking, so authors see every
// mistake in one pass.
func (w *walker) addErr(serr *SchemaError) {
	if serr != nil {
		w.errs = append(w.errs, serr)
	}
}

// walkFile walks the top-level statements of one schema file.
func (w *walker) walkFile(file *astSourceFile) {
	for _, stmt := range file.Statements.Nodes {
		switch stmt.Kind {
		case kindImportDeclaration:
			w.checkImportDeclaration(stmt)
		case kindClassDeclaration:
			if isExported(stmt) {
				w.walkClass(stmt)
			}
		case kindEnumDeclaration:
			if isExported(stmt) {
				w.walkEnum(stmt)
			}
		case kindTypeAliasDeclaration:
			if isExported(stmt) {
				w.walkTypeAlias(stmt)
			}
		case kindVariableStatement:
			// Service sentinel constants; evaluated on demand.
		case kindInterfaceDeclaration:
			w.addErr(errorAtNode(stmt, "interfaces are not schema declarations; use an exported class"))
		}
	}
}

func isExported(node *astNode) bool {
	return hasSyntacticModifier(node, modifierFlagsExport)
}

// decoratorRef is one parsed decorator: its resolved identity and the raw
// argument expressions when it was invoked as a call.
type decoratorRef struct {
	id   symbolIdentity
	args []*astNode
	node *astNode
}

// kindSpec returns the registry's rules for this service's kind. An
// unregistered kind yields the zero spec: no operation sets, no @source
// role, embedded structs.
func (w *walker) kindSpec() registry.KindSpec {
	spec, _ := w.reg.Kind(string(w.cfg.Kind))
	return spec
}

// isAuthoring reports whether the identity was declared in a schema
// authoring package (Naming.AuthoringPackages plus every registered
// decorator's packages).
func (w *walker) isAuthoring(id symbolIdentity) bool {
	return w.reg.IsAuthoringPackage(id.pkg)
}

// siteOf converts a node's location into the registry's Site.
func (w *walker) siteOf(node *astNode) registry.Site {
	file, line, col := locationOfNode(node)
	return registry.Site{File: file, Line: line, Col: col}
}

// recordCapabilityUse records one core decorator or type wrapper written at
// node, for the registry's capability profile. It records nothing when the
// registry has no profile, and nothing for a node outside the service's
// directory: a class another service declares, which the walker resolves
// for a @source view or a relation, is held to the profile by that
// service's own load.
func (w *walker) recordCapabilityUse(use verify.CapabilityUse, node *astNode) {
	if w.reg == nil {
		return
	}
	if _, profiled := w.reg.CapabilityProfile(); !profiled {
		return
	}
	use.File, use.Line, use.Col = locationOfNode(node)
	if !strings.HasPrefix(use.File, w.servicePath+"/") {
		return
	}
	key := fmt.Sprintf("%s:%d:%d:%v:%v", use.File, use.Line, use.Col, use.Decorators, use.TypeWrappers)
	if w.capabilityUseSeen[key] {
		return
	}
	if w.capabilityUseSeen == nil {
		w.capabilityUseSeen = map[string]bool{}
	}
	w.capabilityUseSeen[key] = true
	w.capabilityUses = append(w.capabilityUses, use)
}

// recordTypeWrapperUse records the type wrapper name written at node.
func (w *walker) recordTypeWrapperUse(name string, node *astNode) {
	w.recordCapabilityUse(verify.CapabilityUse{TypeWrappers: []string{name}}, node)
}

// applyDecorator dispatches one decorator through the registry: the (name,
// target) lookup plus the declaring-package check replace the walker's old
// switch and its default arm; the kind gate reproduces the per-decorator kind
// messages; arguments are evaluated statically and handed to Apply. The
// returned diagnostic is nil when the decorator applied cleanly. Decorators
// registered without Apply are markers the walker reads itself.
func (w *walker) applyDecorator(d decoratorRef, target registry.DecoratorTarget, node registry.Node) *SchemaError {
	spec, ok := w.reg.Decorator(d.id.name, target)
	if !ok || !spec.DeclaredIn(d.id.pkg) {
		return errorAtNode(d.node, "decorator @%s is not valid on %s", d.id.name, target)
	}
	// An extension's decorator is outside a capability profile.
	if spec.Extension == "" {
		w.recordCapabilityUse(verify.CapabilityUse{Decorators: []string{spec.Name}}, d.node)
	}
	kind := string(w.cfg.Kind)
	if !spec.AllowsKind(kind) && !w.foreignClass {
		return errorAtNode(d.node, "%s", spec.KindError(kind))
	}
	if spec.Apply == nil {
		return nil
	}
	typeArgNodes := decoratorTypeArgs(d)
	args := make([]any, 0, spec.TypeArgs()+len(d.args))
	if n := spec.TypeArgs(); n > 0 {
		if len(typeArgNodes) != n {
			return errorAtNode(d.node, "@%s takes exactly %d type argument(s) naming a schema class", d.id.name, n)
		}
		for _, typeArg := range typeArgNodes {
			name, serr := w.classTypeArg(d, typeArg, spec.TypeArgAliases())
			if serr != nil {
				return serr
			}
			args = append(args, name)
		}
	} else {
		typeArgNodes = nil
	}
	for _, arg := range d.args {
		v, serr := w.evaluateExpression(arg)
		if serr != nil {
			return serr
		}
		args = append(args, v)
	}
	if err := spec.ValidateArgs(args); err != nil {
		return errorAtNode(d.node, "%s", err)
	}
	if err := spec.Apply(node, args, w.siteOf(d.node)); err != nil {
		var argErr *registry.ArgError
		if errors.As(err, &argErr) && argErr.Index >= 0 {
			// Apply counts the resolved type arguments first.
			if argErr.Index < len(typeArgNodes) {
				return errorAtNode(typeArgNodes[argErr.Index], "%s", argErr.Msg)
			}
			if i := argErr.Index - len(typeArgNodes); i < len(d.args) {
				return errorAtNode(d.args[i], "%s", argErr.Msg)
			}
		}
		return errorAtNode(d.node, "%s", err)
	}
	w.recordHandles(spec, args[len(typeArgNodes):])
	return nil
}

// recordHandles records the service handles in a decorator's evaluated
// arguments (D41). A handle under one of the spec's identity paths only
// names its service, so the schema keeps just the sentinel it was imported
// from; any other references its service (ir.Schema.References).
func (w *walker) recordHandles(spec registry.DecoratorSpec, args []any) {
	if w.schema == nil || w.suppressRecording {
		return
	}
	for _, arg := range args {
		visitHandles(arg, "", func(at string, handle serviceHandle) {
			if !underIdentityPath(spec.Identities, at) {
				w.schema.AddReference(ir.ServiceRef{Name: handle.name, Kind: ir.SchemaKind(handle.kind), Import: handle.importAlias})
				return
			}
			if handle.sentinel != "" && (handle.importAlias != "" || handle.name != w.schema.Name) && !slices.Contains(w.schema.IdentitySentinels, handle.sentinel) {
				w.schema.IdentitySentinels = append(w.schema.IdentitySentinels, handle.sentinel)
			}
		})
	}
}

// visitHandles calls visit with each service handle in an evaluated
// argument and the dot-separated object keys that lead to it; a list adds
// no key.
func visitHandles(value any, at string, visit func(at string, handle serviceHandle)) {
	switch v := value.(type) {
	case serviceHandle:
		visit(at, v)
	case []any:
		for _, element := range v {
			visitHandles(element, at, visit)
		}
	case map[string]any:
		for key, element := range v {
			next := key
			if at != "" {
				next = at + "." + key
			}
			visitHandles(element, next, visit)
		}
	}
}

// underIdentityPath reports whether at is one of the identity paths or lies
// under one ("" covers every path).
func underIdentityPath(paths []string, at string) bool {
	for _, p := range paths {
		if p == "" || at == p || strings.HasPrefix(at, p+".") {
			return true
		}
	}
	return false
}

// decoratorTypeArgs returns the type arguments of a decorator call
// (@projection<Source>(...)), or nil when it has none.
func decoratorTypeArgs(d decoratorRef) []*astNode {
	expr := d.node.AsDecorator().Expression
	if expr.Kind != kindCallExpression {
		return nil
	}
	if typeArgs := expr.AsCallExpression().TypeArguments; typeArgs != nil {
		return typeArgs.Nodes
	}
	return nil
}

// classTypeArg resolves one decorator type argument to the name of the
// schema class it references, or of an object type alias when aliases
// says the decorator takes one (@query's params and row, D86).
func (w *walker) classTypeArg(d decoratorRef, typeArg *astNode, aliases bool) (string, *SchemaError) {
	if typeArg.Kind != kindTypeReference {
		return "", errorAtNode(typeArg, "the @%s type argument must name a schema class", d.id.name)
	}
	id, ok := w.identityOf(typeArg.AsTypeReferenceNode().TypeName)
	if ok && id.decl != nil && aliases && id.decl.Kind == kindTypeAliasDeclaration {
		return id.name, nil
	}
	if !ok || id.decl == nil || id.decl.Kind != kindClassDeclaration {
		return "", errorAtNode(typeArg, "cannot resolve the @%s type argument %q to a schema class", d.id.name, w.nodeText(typeArg))
	}
	if file := getSourceFileOfNode(id.decl); w.kindSpec().AllowsOperationSets && id.pkg != "" && file != nil && !strings.HasPrefix(file.FileName(), w.servicePath+"/") {
		// A table of the API's database (@importer<Contact>), as the class
		// argument of @behaviorOperations is recorded.
		w.recordImportSymbol(id.pkg, id.name)
	}
	return id.name, nil
}

// versionedConfigFromDecorator reads @versioned({ ... }?). A nil config means
// the bare marker form was used and generators should keep default behavior.
func (w *walker) versionedConfigFromDecorator(d decoratorRef) (*ir.VersionedConfig, *SchemaError) {
	if len(d.args) == 0 {
		return nil, nil
	}
	if len(d.args) != 1 {
		return nil, errorAtNode(d.node, "@versioned takes at most one config object")
	}
	v, serr := w.evaluateExpression(d.args[0])
	if serr != nil {
		return nil, serr
	}
	cfg, ok := v.(map[string]any)
	if !ok {
		return nil, errorAtNode(d.node, "@versioned config must be an object literal")
	}

	out := &ir.VersionedConfig{}
	for _, key := range slices.Sorted(maps.Keys(cfg)) {
		value := cfg[key]
		switch key {
		case "retentionDays":
			f, ok := value.(float64)
			if !ok {
				return nil, errorAtNode(d.node, "@versioned retentionDays must be a number literal")
			}
			days, ok := safeIntegerLiteral(f)
			if !ok {
				return nil, errorAtNode(d.node, "@versioned retentionDays must be an integer literal, got %s", formatLiteral(f))
			}
			n := int(days)
			out.RetentionDays = &n
		case "partitionBy":
			s, ok := value.(string)
			if !ok {
				return nil, errorAtNode(d.node, "@versioned partitionBy must be a string literal")
			}
			out.PartitionBy = s
		case "pruneKeepReferencedBy":
			// One reference or a list of them: a versioned table can be pinned
			// by several independent readers of its historical rows.
			refs, ok := value.([]any)
			if !ok {
				refs = []any{value}
			}
			for _, entry := range refs {
				ref, ok := entry.(map[string]any)
				if !ok {
					return nil, errorAtNode(d.node, "@versioned pruneKeepReferencedBy must be an object literal or an array of them")
				}
				pin := &ir.PruneReference{}
				for _, refKey := range slices.Sorted(maps.Keys(ref)) {
					s, ok := ref[refKey].(string)
					if !ok {
						return nil, errorAtNode(d.node, "@versioned pruneKeepReferencedBy %s must be a string literal", refKey)
					}
					switch refKey {
					case "table":
						pin.Table = s
					case "keyColumn":
						pin.KeyColumn = s
					case "versionColumn":
						pin.VersionColumn = s
					default:
						return nil, errorAtNode(d.node, "@versioned pruneKeepReferencedBy has unknown key %q", refKey)
					}
				}
				out.PruneKeepReferencedBy = append(out.PruneKeepReferencedBy, pin)
			}
		case "exclude":
			names, ok := value.([]any)
			if !ok {
				return nil, errorAtNode(d.node, "@versioned exclude must be an array of field names")
			}
			for _, entry := range names {
				name, ok := entry.(string)
				if !ok {
					return nil, errorAtNode(d.node, "@versioned exclude must be an array of string literals")
				}
				out.Exclude = append(out.Exclude, name)
			}
		default:
			return nil, errorAtNode(d.node, "@versioned config has unknown key %q", key)
		}
	}
	return out, nil
}

// versionGraphFromDecorator reads @versionGraph({ name?, schemaEpoch?,
// snapshotEvery? }?). The bare and empty forms give the zero config: the
// graph takes the root's name, epoch 0 and the default snapshot interval.
func (w *walker) versionGraphFromDecorator(d decoratorRef) (*ir.VersionGraphConfig, *SchemaError) {
	out := &ir.VersionGraphConfig{}
	if len(d.args) == 0 {
		return out, nil
	}
	if len(d.args) != 1 {
		return nil, errorAtNode(d.node, "@versionGraph takes at most one config object")
	}
	// enqueueOnCommit and enqueueOnRelease name schema classes as values,
	// which an expression's value cannot hold: they are read from the
	// literal's own properties, and the rest of it evaluated.
	arg := d.args[0]
	if arg.Kind == kindObjectLiteralExpression {
		rest := map[string]any{}
		serr := w.eachProperty(arg, func(key string, value *astNode) *SchemaError {
			switch key {
			case "enqueueOnCommit", "enqueueOnRelease":
				name, serr := w.classReference(d, value)
				if serr != nil {
					return serr
				}
				if key == "enqueueOnCommit" {
					out.EnqueueOnCommit = name
				} else {
					out.EnqueueOnRelease = name
				}
			default:
				v, serr := w.evaluateExpression(value)
				if serr != nil {
					return serr
				}
				rest[key] = v
			}
			return nil
		})
		if serr != nil {
			return nil, serr
		}
		return out, w.versionGraphScalars(d, out, rest)
	}
	v, serr := w.evaluateExpression(d.args[0])
	if serr != nil {
		return nil, serr
	}
	cfg, ok := v.(map[string]any)
	if !ok {
		return nil, errorAtNode(d.node, "@versionGraph config must be an object literal")
	}
	if serr := w.versionGraphScalars(d, out, cfg); serr != nil {
		return nil, serr
	}
	return out, nil
}

// versionGraphScalars reads the members of a @versionGraph config that are
// plain values into out.
func (w *walker) versionGraphScalars(d decoratorRef, out *ir.VersionGraphConfig, cfg map[string]any) *SchemaError {
	for _, key := range slices.Sorted(maps.Keys(cfg)) {
		value := cfg[key]
		switch key {
		case "name":
			s, ok := value.(string)
			if !ok {
				return errorAtNode(d.node, "@versionGraph name must be a string literal")
			}
			out.Name = s
		case "schemaEpoch":
			f, ok := value.(float64)
			if !ok || f != float64(int64(f)) {
				return errorAtNode(d.node, "@versionGraph schemaEpoch must be an integer literal")
			}
			out.SchemaEpoch = int64(f)
		case "snapshotEvery":
			f, ok := value.(float64)
			if !ok || f != float64(int64(f)) {
				return errorAtNode(d.node, "@versionGraph snapshotEvery must be an integer literal")
			}
			n := int64(f)
			out.SnapshotEvery = &n
		case "enqueueOnCommit", "enqueueOnRelease":
			return errorAtNode(d.node, "@versionGraph %s names a @queue class in the config's object literal", key)
		case "receipts":
			obj, ok := value.(map[string]any)
			if !ok {
				return errorAtNode(d.node, "@versionGraph receipts must be an object literal")
			}
			rc := &ir.DecisionReceiptsConfig{}
			for _, rk := range slices.Sorted(maps.Keys(obj)) {
				rv := obj[rk]
				switch rk {
				case "table":
					s, ok := rv.(string)
					if !ok || s == "" {
						return errorAtNode(d.node, "@versionGraph receipts.table must be a non-empty string")
					}
					rc.Table = s
				case "recordRefusals":
					b, ok := rv.(bool)
					if !ok {
						return errorAtNode(d.node, "@versionGraph receipts.recordRefusals must be a boolean")
					}
					rc.RecordRefusals = b
				case "signingKeyEnv":
					s, ok := rv.(string)
					if !ok || s == "" {
						return errorAtNode(d.node, "@versionGraph receipts.signingKeyEnv must be a non-empty string")
					}
					rc.SigningKeyEnv = s
				default:
					return errorAtNode(d.node, "@versionGraph receipts has unknown key %q", rk)
				}
			}
			if rc.Table == "" {
				return errorAtNode(d.node, "@versionGraph receipts requires table")
			}
			out.Receipts = rc
		default:
			return errorAtNode(d.node, "@versionGraph config has unknown key %q", key)
		}
	}
	return nil
}

// graphMemberFromDecorator reads @graphMember({ graph, parent?, order?,
// singleton?, released?, conflictUnit?, conflictGroups? }). graph and
// parent.of name schema classes as values. The
// object literal is walked here rather than evaluated whole, so each bad
// property is reported at its value; see the registration in
// registry/core_decorators.go for why the decorator has no Apply.
func (w *walker) graphMemberFromDecorator(d decoratorRef) (*ir.GraphMemberConfig, *SchemaError) {
	if len(d.args) != 1 || d.args[0].Kind != kindObjectLiteralExpression {
		return nil, errorAtNode(d.node, "@graphMember takes one config object literal")
	}
	out := &ir.GraphMemberConfig{}
	serr := w.eachProperty(d.args[0], func(key string, value *astNode) *SchemaError {
		switch key {
		case "graph":
			name, serr := w.classReference(d, value)
			out.Graph = name
			return serr
		case "parent":
			parent, serr := w.graphParent(d, value)
			out.Parent = parent
			return serr
		case "order":
			v, serr := w.evaluateExpression(value)
			if serr != nil {
				return serr
			}
			s, ok := v.(string)
			if !ok {
				return errorAtNode(value, "@graphMember order must be a string literal naming a field")
			}
			out.Order = s
		case "singleton":
			v, serr := w.evaluateExpression(value)
			if serr != nil {
				return serr
			}
			b, ok := v.(bool)
			if !ok {
				return errorAtNode(value, "@graphMember singleton must be a boolean literal")
			}
			out.Singleton = b
		case "released":
			v, serr := w.evaluateExpression(value)
			if serr != nil {
				return serr
			}
			b, ok := v.(bool)
			if !ok {
				return errorAtNode(value, "@graphMember released must be a boolean literal")
			}
			out.Released = b
		case "conflictUnit":
			v, serr := w.evaluateExpression(value)
			if serr != nil {
				return serr
			}
			s, ok := v.(string)
			if !ok {
				return errorAtNode(value, "@graphMember conflictUnit must be the string literal %q", ir.ConflictUnitMember)
			}
			out.ConflictUnit = s
		case "conflictGroups":
			groups, serr := w.conflictGroups(value)
			out.ConflictGroups = groups
			return serr
		default:
			return errorAtNode(value, "@graphMember config has unknown key %q", key)
		}
		return nil
	})
	if serr != nil {
		return nil, serr
	}
	if out.Graph == "" {
		return nil, errorAtNode(d.node, "@graphMember requires graph, the @versionGraph root class")
	}
	return out, nil
}

// conflictGroups reads the conflictGroups: { <group>: [<field>, ...] }
// object of @graphMember.
func (w *walker) conflictGroups(node *astNode) (map[string][]string, *SchemaError) {
	if node.Kind != kindObjectLiteralExpression {
		return nil, errorAtNode(node, "@graphMember conflictGroups must be an object literal of field name lists, one per group")
	}
	out := map[string][]string{}
	serr := w.eachProperty(node, func(group string, value *astNode) *SchemaError {
		v, serr := w.evaluateExpression(value)
		if serr != nil {
			return serr
		}
		list, ok := v.([]any)
		if !ok {
			return errorAtNode(value, "@graphMember conflictGroups %s must be a list of string literals naming fields", group)
		}
		fields := make([]string, 0, len(list))
		for _, item := range list {
			name, ok := item.(string)
			if !ok {
				return errorAtNode(value, "@graphMember conflictGroups %s must be a list of string literals naming fields", group)
			}
			fields = append(fields, name)
		}
		if _, ok := out[group]; ok {
			return errorAtNode(value, "@graphMember conflictGroups names the group %s twice", group)
		}
		out[group] = fields
		return nil
	})
	if serr != nil {
		return nil, serr
	}
	return out, nil
}

// graphParent reads the parent: { key, of } object of @graphMember.
func (w *walker) graphParent(d decoratorRef, node *astNode) (*ir.GraphParent, *SchemaError) {
	if node.Kind != kindObjectLiteralExpression {
		return nil, errorAtNode(node, "@graphMember parent must be an object literal { key, of }")
	}
	out := &ir.GraphParent{}
	serr := w.eachProperty(node, func(key string, value *astNode) *SchemaError {
		switch key {
		case "key":
			v, serr := w.evaluateExpression(value)
			if serr != nil {
				return serr
			}
			s, ok := v.(string)
			if !ok {
				return errorAtNode(value, "@graphMember parent key must be a string literal naming a field")
			}
			out.Key = s
		case "of":
			name, serr := w.classReference(d, value)
			out.Of = name
			return serr
		default:
			return errorAtNode(value, "@graphMember parent has unknown key %q", key)
		}
		return nil
	})
	if serr != nil {
		return nil, serr
	}
	if out.Key == "" || out.Of == "" {
		return nil, errorAtNode(node, "@graphMember parent requires both key and of")
	}
	return out, nil
}

// eachProperty calls fn for each plain property assignment of an object
// literal, in source order.
func (w *walker) eachProperty(node *astNode, fn func(key string, value *astNode) *SchemaError) *SchemaError {
	props := node.AsObjectLiteralExpression().Properties
	if props == nil {
		return nil
	}
	for _, p := range props.Nodes {
		if p.Kind != kindPropertyAssignment {
			return errorAtNode(p, "object arguments must use plain property assignments")
		}
		key, serr := w.evaluatePropertyName(p.Name(), 0)
		if serr != nil {
			return serr
		}
		if serr := fn(key, p.AsPropertyAssignment().Initializer); serr != nil {
			return serr
		}
	}
	return nil
}

// classReference resolves a @graphMember property that names a schema class
// as a value (graph: Recipe) to the class name. Unlike a class the argument
// evaluator reads (evaluateClass), it records no import: whether the class
// belongs to this schema is a verification rule.
func (w *walker) classReference(d decoratorRef, node *astNode) (string, *SchemaError) {
	if node.Kind != kindIdentifier && node.Kind != kindPropertyAccessExpression {
		return "", errorAtNode(node, "@%s expects a schema class here", d.id.name)
	}
	id, ok := w.classIdentity(node)
	if !ok {
		return "", errorAtNode(node, "cannot resolve %q in @%s to a schema class", w.nodeText(node), d.id.name)
	}
	return id.name, nil
}

// classIdentity resolves a name used as a value (an identifier or property
// access) to the identity of the class it names. ok is false when the name
// does not resolve or resolves to anything but a class declaration. The
// argument evaluator, @graphMember and @source all resolve a class this way.
func (w *walker) classIdentity(node *astNode) (symbolIdentity, bool) {
	id, ok := w.identityOf(node)
	if !ok || id.decl == nil || id.decl.Kind != kindClassDeclaration {
		return symbolIdentity{}, false
	}
	return id, true
}

// decoratorsOf parses and identity-resolves a node's decorators. Decorators
// that do not originate from an authoring package are schema errors.
func (w *walker) decoratorsOf(node *astNode) []decoratorRef {
	var out []decoratorRef
	for _, d := range node.Decorators() {
		expr := d.AsDecorator().Expression
		target := expr
		var args []*astNode
		if expr.Kind == kindCallExpression {
			call := expr.AsCallExpression()
			target = call.Expression
			if call.Arguments != nil {
				args = call.Arguments.Nodes
			}
		}
		id, ok := w.identityOf(target)
		if !ok {
			w.addErr(errorAtNode(d, "cannot resolve decorator"))
			continue
		}
		if !w.isAuthoring(id) {
			origin := "a toolchain package"
			if scope := w.reg.Naming().AuthoringScope(); scope != "" {
				origin = "a " + scope + " toolchain package"
			}
			w.addErr(errorAtNode(d, "decorator @%s does not come from %s", id.name, origin))
			continue
		}
		out = append(out, decoratorRef{id: id, args: args, node: d})
	}
	return out
}

// findDecorators returns every decorator of the given name, in source order.
func findDecorators(decorators []decoratorRef, name string) []decoratorRef {
	var out []decoratorRef
	for _, d := range decorators {
		if d.id.name == name {
			out = append(out, d)
		}
	}
	return out
}

// hasMemoryStoreDecorator reports whether a class carries @channel or
// @key from the memory store's authoring package (D75).
func hasMemoryStoreDecorator(decorators []decoratorRef) bool {
	for _, d := range decorators {
		if registry.IsMemoryStoreDecorator(d.id.pkg, d.id.name) {
			return true
		}
	}
	return false
}

func findDecorator(decorators []decoratorRef, name string) *decoratorRef {
	for i := range decorators {
		if decorators[i].id.name == name {
			return &decorators[i]
		}
	}
	return nil
}

// walkClass dispatches an exported class declaration to its role-specific
// walk based on its decorators, members, and the service kind.
func (w *walker) walkClass(node *astNode) {
	name := node.Name().Text()
	decorators := w.decoratorsOf(node)

	// A user model route set (D50), a table's behavior operations (D103)
	// and a version graph's operations (D138) are each a class with no
	// methods that the loader fills.
	routes := identityRoutesDecorator(decorators)
	if routes == nil {
		routes = behaviorOperationsDecorator(decorators)
	}
	if routes == nil {
		routes = graphOperationsDecorator(decorators)
	}
	if routes == nil {
		routes = rowFeatureOperationsDecorator(decorators)
	}
	if routes == nil {
		routes = triageOperationsDecorator(decorators)
	}
	if routes == nil {
		routes = accessGrantsOperationsDecorator(decorators)
	}
	if routes == nil {
		routes = shareOperationsDecorator(decorators)
	}
	if routes == nil {
		routes = erasureOperationsDecorator(decorators)
	}
	if routes == nil {
		routes = moderationOperationsDecorator(decorators)
	}
	if routes == nil {
		routes = webhookEndpointOperationsDecorator(decorators)
	}
	if routes == nil {
		routes = importerDecorator(decorators)
	}
	if classHasMethods(node) || routes != nil {
		if !w.kindSpec().AllowsOperationSets {
			if routes != nil {
				w.addErr(errorAtNode(routes.node, "@%s is only allowed in an API schema (this service is kind %s)", routes.id.name, w.cfg.Kind))
				return
			}
			w.addErr(errorAtNode(node, "operation sets (classes with methods) are only allowed in API schemas (this service is kind %s)", w.cfg.Kind))
			return
		}
		w.walkOperationSet(node, name, decorators)
		return
	}

	w.walkStructClass(node, name, decorators)
}

func classHasMethods(node *astNode) bool {
	for _, m := range node.AsClassDeclaration().Members.Nodes {
		if m.Kind == kindMethodDeclaration {
			return true
		}
	}
	return false
}

// structRole determines the TypeDef role for a plain (non-operation) class:
// @trait and @source pick the role directly, the "Input" suffix marks API
// inputs, and the kind's StructRole covers the rest.
func (w *walker) structRole(name string, decorators []decoratorRef) ir.Role {
	if findDecorator(decorators, "trait") != nil {
		return ir.RoleTrait
	}
	spec := w.kindSpec()
	if findDecorator(decorators, "source") != nil {
		if spec.SourceProjectionRole != "" {
			return spec.SourceProjectionRole
		}
		// The kind does not allow @source; the decorator loop reports it.
		return ir.RoleAPIView
	}
	if strings.HasSuffix(name, "Input") {
		return ir.RoleAPIInput
	}
	if spec.StructRole != "" {
		return spec.StructRole
	}
	return ir.RoleEmbeddedStruct
}

// walkStructClass walks a data-shaped class into a TypeDef.
func (w *walker) walkStructClass(node *astNode, name string, decorators []decoratorRef) {
	file := getSourceFileOfNode(node)
	td := &ir.TypeDef{
		Name:    name,
		Owner:   w.sp.relPath(file.FileName()),
		Comment: w.typeComment(node),
		Role:    w.structRole(name, decorators),
	}
	td.IsTrait = td.Role == ir.RoleTrait
	if td.IsTrait {
		w.applyTraitConfig(node, td)
	}

	// Kind gates are reported before the heritage and field walks so a
	// misplaced @source is the first thing an author sees for the class.
	kind := string(w.cfg.Kind)
	kindRejected := make(map[*astNode]bool)
	for _, d := range decorators {
		spec, ok := w.reg.Decorator(d.id.name, registry.TargetType)
		if ok && spec.DeclaredIn(d.id.pkg) && !spec.AllowsKind(kind) {
			kindRejected[d.node] = true
			w.addErr(errorAtNode(d.node, "%s", spec.KindError(kind)))
		}
	}
	// Markers the walker reads itself, ahead of field resolution so a bad
	// @versioned config is reported even when a field fails to resolve.
	if findDecorator(decorators, "envVars") != nil {
		td.EnvVars = true
	}
	if versioned := findDecorator(decorators, "versioned"); versioned != nil {
		td.Versioned = true
		if cfg, serr := w.versionedConfigFromDecorator(*versioned); serr != nil {
			w.addErr(serr)
		} else {
			td.VersionedConfig = cfg
		}
	}
	if graph := findDecorator(decorators, "versionGraph"); graph != nil {
		if cfg, serr := w.versionGraphFromDecorator(*graph); serr != nil {
			w.addErr(serr)
		} else {
			td.VersionGraph = cfg
		}
	}
	if members := findDecorators(decorators, "graphMember"); len(members) > 1 {
		w.addErr(errorAtNode(members[1].node, "a type belongs to at most one version graph: @graphMember appears %d times", len(members)))
	} else if len(members) == 1 {
		if cfg, serr := w.graphMemberFromDecorator(members[0]); serr != nil {
			w.addErr(serr)
		} else {
			td.GraphMember = cfg
		}
	}

	w.applyHeritage(node, td)

	fields, ok := w.resolveClassFieldDefs(node)
	if !ok {
		return
	}
	td.Fields = fields

	for _, d := range decorators {
		if kindRejected[d.node] {
			continue
		}
		w.addErr(w.applyDecorator(d, registry.TargetType, registry.Node{Schema: w.schema, Type: td}))
	}
	// The checks of a base class or trait of another service come before
	// the class's own.
	if checks := w.foreignChecks(node); len(checks) > 0 {
		td.Checks = append(checks, td.Checks...)
	}
	if td.Environment != nil {
		w.environments++
		td.Environment.Order = w.environments
	}

	if src := findDecorator(decorators, "source"); src != nil {
		w.applySource(td, src)
	}

	// After the decorators, which settle the role and @jsonField.
	w.checkIdentityTraitPlacement(node, td)
	w.applyFieldBehaviors(node, td)

	// A @job class declares a job of the API, which @job's Apply recorded
	// in Schema.Jobs: it is no type (D52). A @worker class is no type
	// either: @worker's Apply recorded it in Schema.Workers (D53), as
	// @behaviorWorker's recorded its own (D103), nor is
	// a @deriver class: @deriver's Apply recorded it in Schema.Derivers
	// (D74), nor an @app class: @app's Apply recorded it in Schema.Apps
	// (D78). Nor is an @channel or @key class of a MemoryStore schema,
	// which their Apply recorded in Schema.MemoryStoreDeclarations (D75).
	if findDecorator(decorators, "job") != nil || findDecorator(decorators, "worker") != nil || findDecorator(decorators, "behaviorWorker") != nil || findDecorator(decorators, "deriver") != nil || findDecorator(decorators, "app") != nil || findDecorator(decorators, "classificationPolicy") != nil || hasMemoryStoreDecorator(decorators) {
		return
	}

	if _, exists := w.schema.Types[name]; exists {
		w.addErr(errorAtNode(node, "duplicate type %q", name))
		return
	}
	w.schema.Types[name] = td
}

// applyHeritage records raw heritage and flattening metadata (Extends and
// Implements) on the TypeDef. Field flattening itself happens in
// resolveClassFieldDefs.
func (w *walker) applyHeritage(node *astNode, td *ir.TypeDef) {
	raw := &ir.RawHeritage{}
	for _, clause := range heritageClauses(node) {
		hc := clause.AsHeritageClause()
		for _, t := range hc.Types.Nodes {
			text := w.nodeText(t)
			ewta := t.AsExpressionWithTypeArguments()
			if hc.Token == kindExtendsKeyword {
				raw.Extends = text
				id, ok := w.identityOf(ewta.Expression)
				if !ok {
					w.addErr(errorAtNode(t, "cannot resolve base class %q", text))
					continue
				}
				td.Extends = id.name
			} else {
				// A behavior a table implements is a use, read with the
				// class's fields (resolveClassFieldDefs), not a TraitRef,
				// and RawHeritage leaves it out (D103).
				if _, _, carrier := w.implementsCarrier(t); carrier {
					continue
				}
				// So is a bundle a table implements, which the reader
				// reads into its parts (D103, step 5).
				if _, bundle := w.bundleAliasOf(t); bundle {
					continue
				}
				// The user model's traits are core IR, not TraitRefs, and
				// RawHeritage leaves them out (users.go).
				if trait, core := w.identityTraitEntry(t); core {
					w.applyIdentityTrait(td, trait, t)
					continue
				}
				// Mergeable is core IR too (mergeable.go, D147).
				if w.mergeableEntry(t) {
					w.applyMergeable(td, t)
					continue
				}
				raw.Implements = append(raw.Implements, text)
				id, typeArgs, ok := w.traitHeritageTarget(t, true)
				if !ok {
					continue
				}
				if !td.EnvVars && w.traitCarrierIsPartial(t) {
					w.addErr(errorAtNode(t, "Trait<Partial<%s>> is valid only on an @envVars class", id.name))
					continue
				}
				ref := ir.TraitRef{Name: id.name}
				if len(typeArgs) > 0 {
					if len(typeArgs) > 1 {
						w.addErr(errorAtNode(t, "trait %s takes at most one Config type argument", id.name))
					} else if cfgArgs, serr := w.traitConfigArgs(typeArgs[0]); serr != nil {
						w.addErr(serr)
					} else {
						ref.ConfigArgs = cfgArgs
					}
				}
				td.Implements = append(td.Implements, ref)
			}
		}
	}
	if raw.Extends != "" || len(raw.Implements) > 0 {
		td.RawHeritage = raw
	}
}

// traitHeritageTarget resolves one implements-clause entry to the trait it
// names, returning the trait identity and its type arguments. Errors are
// reported only when report is true, so the heritage-recording pass and the
// field-flattening pass do not double-report the same clause.
//
// Two authoring forms exist. Marker and config-only traits have no members,
// so TypeScript accepts implementing them directly: `implements Reviewed` or
// `implements Tagged<{...}>`. Field-bearing traits cannot be implemented
// directly -- TypeScript demands implementers re-declare every member
// (TS2720), which contradicts trait flattening -- so they are named through
// the Trait<T> heritage carrier from @superschematic/schema: `implements
// Trait<SoftDeletable>`. The carrier erases to an empty object type for the
// compiler; here it unwraps to its type argument.
func (w *walker) traitHeritageTarget(t *astNode, report bool) (symbolIdentity, []*astNode, bool) {
	fail := func(node *astNode, format string, args ...any) (symbolIdentity, []*astNode, bool) {
		if report {
			w.addErr(errorAtNode(node, format, args...))
		}
		return symbolIdentity{}, nil, false
	}

	ewta := t.AsExpressionWithTypeArguments()
	id, ok := w.identityOf(ewta.Expression)
	if !ok {
		return fail(t, "cannot resolve implemented trait %q", w.nodeText(t))
	}
	var typeArgs []*astNode
	if args := ewta.TypeArguments; args != nil {
		typeArgs = args.Nodes
	}
	if !id.is("@superschematic/schema", "Trait") {
		return id, typeArgs, true
	}

	if len(typeArgs) != 1 {
		return fail(t, "Trait<T> takes exactly one trait type argument")
	}
	inner, _ := w.unwrapPartial(typeArgs[0])
	if inner.Kind != kindTypeReference {
		return fail(inner, "the Trait<T> argument must name a trait class")
	}
	ref := inner.AsTypeReferenceNode()
	id, ok = w.identityOf(ref.TypeName)
	if !ok {
		return fail(inner, "cannot resolve implemented trait %q", w.nodeText(inner))
	}
	if ref.TypeArguments != nil {
		return id, ref.TypeArguments.Nodes, true
	}
	return id, nil, true
}

// unwrapPartial returns X for TypeScript's built-in Partial<X>, and true. Any
// other node comes back unchanged, with false. An @envVars class names
// Trait<Partial<X>> to compose the class X with every field optional (D120).
func (w *walker) unwrapPartial(node *astNode) (*astNode, bool) {
	if node.Kind != kindTypeReference {
		return node, false
	}
	ref := node.AsTypeReferenceNode()
	if ref.TypeArguments == nil || len(ref.TypeArguments.Nodes) != 1 {
		return node, false
	}
	id, ok := w.identityOf(ref.TypeName)
	if !ok || id.pkg != "" || id.name != "Partial" || id.decl == nil || id.decl.Kind != kindTypeAliasDeclaration {
		return node, false
	}
	return ref.TypeArguments.Nodes[0], true
}

// traitCarrierIsPartial reports whether an implements entry is
// Trait<Partial<X>>.
func (w *walker) traitCarrierIsPartial(t *astNode) bool {
	ewta := t.AsExpressionWithTypeArguments()
	id, ok := w.identityOf(ewta.Expression)
	if !ok || !id.is("@superschematic/schema", "Trait") || ewta.TypeArguments == nil || len(ewta.TypeArguments.Nodes) != 1 {
		return false
	}
	_, partial := w.unwrapPartial(ewta.TypeArguments.Nodes[0])
	return partial
}

// applyTraitConfig captures a configurable trait's Config schema from its
// generic type parameter: `@trait class T<Config extends Shape>` records the
// flattened fields of Shape as the trait's TraitConfig. A trait without a
// type parameter is a marker or field-bearing trait and carries none.
func (w *walker) applyTraitConfig(node *astNode, td *ir.TypeDef) {
	tps := node.AsClassDeclaration().TypeParameters
	if tps == nil || len(tps.Nodes) == 0 {
		return
	}
	if len(tps.Nodes) > 1 {
		w.addErr(errorAtNode(node, "traits declare at most one Config type parameter"))
		return
	}
	tp := tps.Nodes[0].AsTypeParameterDeclaration()
	if tp.Constraint == nil {
		w.addErr(errorAtNode(tps.Nodes[0], "the trait Config type parameter must declare an extends constraint"))
		return
	}
	fields, ok := w.traitConfigFields(tp.Constraint)
	if !ok {
		return
	}
	td.TraitConfig = &ir.TraitConfigSchema{Fields: fields}
}

// traitConfigFields resolves a trait Config constraint to its field schema.
// The constraint is either the open TraitConfig shape from @superschematic/schema (no
// declared fields: any configuration is accepted), a schema class, an
// object-shaped type alias, or an inline object type.
func (w *walker) traitConfigFields(constraint *astNode) ([]*ir.FieldDef, bool) {
	switch constraint.Kind {
	case kindTypeLiteral:
		return w.fieldsFromTypeLiteral(constraint)

	case kindTypeReference:
		id, ok := w.identityOf(constraint.AsTypeReferenceNode().TypeName)
		if !ok {
			w.addErr(errorAtNode(constraint, "cannot resolve trait Config constraint"))
			return nil, false
		}
		if id.is("@superschematic/schema", "TraitConfig") {
			return nil, true
		}
		if id.decl != nil && id.decl.Kind == kindClassDeclaration {
			return w.resolveClassFieldDefs(id.decl)
		}
		if id.decl != nil && id.decl.Kind == kindTypeAliasDeclaration {
			alias := id.decl.AsTypeAliasDeclaration()
			if alias.Type.Kind == kindTypeLiteral {
				return w.fieldsFromTypeLiteral(alias.Type)
			}
		}
	}
	w.addErr(errorAtNode(constraint, "the trait Config constraint must be an object shape (a schema class, object type alias, or inline object type)"))
	return nil, false
}

// fieldsFromTypeLiteral converts an inline object type's property signatures
// into FieldDefs.
func (w *walker) fieldsFromTypeLiteral(node *astNode) ([]*ir.FieldDef, bool) {
	var fields []*ir.FieldDef
	ok := true
	for _, m := range node.AsTypeLiteralNode().Members.Nodes {
		if m.Kind != kindPropertySignature {
			w.addErr(errorAtNode(m, "object types may only contain property signatures"))
			ok = false
			continue
		}
		sig := m.AsPropertySignatureDeclaration()
		if sig.Type == nil {
			w.addErr(errorAtNode(m, "schema fields must have an explicit type annotation"))
			ok = false
			continue
		}
		info, serr := w.resolveTypeNode(sig.Type)
		if serr != nil {
			w.addErr(serr)
			ok = false
			continue
		}
		w.recordReference(info)
		optional := sig.PostfixToken != nil && sig.PostfixToken.Kind == kindQuestionToken
		fields = append(fields, &ir.FieldDef{
			Name:     m.Name().Text(),
			Comment:  w.memberComment(m),
			TypeRef:  info.ref,
			Required: !info.nullable && !optional,
			// RequiredNull (D130) has no value type.
			RequiredNull: info.requiredNull,
		})
	}
	return fields, ok
}

// traitConfigArgs reads the Config type argument supplied on an implements
// clause (`implements Tagged<{ channel: "email" }>`): an object type whose
// properties are literal types, resolved through the checker.
func (w *walker) traitConfigArgs(node *astNode) (map[string]any, *SchemaError) {
	t := w.checker.GetTypeFromTypeNode(node)
	if t == nil {
		return nil, errorAtNode(node, "cannot resolve trait config argument")
	}
	args := make(map[string]any)
	for _, prop := range w.checker.GetPropertiesOfType(t) {
		pt := w.checker.GetTypeOfSymbol(prop)
		v, ok := literalValue(pt)
		if !ok {
			return nil, errorAtNode(node, "trait config values must be literals (key %q)", prop.Name)
		}
		args[prop.Name] = v
	}
	return args, nil
}

func heritageClauses(node *astNode) []*astNode {
	clauses := node.AsClassDeclaration().HeritageClauses
	if clauses == nil {
		return nil
	}
	return clauses.Nodes
}

// resolveClassFieldDefs returns the flattened fields of a class: base-class
// and trait fields first (with InheritedFrom set to the declaring type), then
// the class's own properties. A property whose type is a behavior is no
// field: its use goes to classUses (behaviorFieldOf). Results are memoized;
// heritage must stay within classes the program can see.
func (w *walker) resolveClassFieldDefs(node *astNode) ([]*ir.FieldDef, bool) {
	if fields, ok := w.classFields[node]; ok {
		return fields, true
	}
	// Pre-seed to break cycles; a cyclic extends chain is caught by the
	// compiler as a semantic diagnostic before the walk.
	w.classFields[node] = nil

	var fields []*ir.FieldDef
	var implemented []fieldUse
	var bundled []bundleUse
	ok := true

	for _, clause := range heritageClauses(node) {
		hc := clause.AsHeritageClause()
		for _, t := range hc.Types.Nodes {
			var id symbolIdentity
			var idOK bool
			if hc.Token == kindExtendsKeyword {
				id, idOK = w.identityOf(t.AsExpressionWithTypeArguments().Expression)
			} else {
				// A behavior the table implements carries no fields: its
				// use is the class's (D103).
				if behavior, carrierID, carrier := w.implementsCarrier(t); carrier {
					use, serr := w.behaviorImplementsOf(node, t, behavior, carrierID)
					if serr != nil {
						w.addErr(serr)
						ok = false
						continue
					}
					implemented = append(implemented, use)
					continue
				}
				// Nor does a bundle: its parts are the class's uses, read
				// with its settings substituted (D103, step 5).
				if bundleID, bundle := w.bundleAliasOf(t); bundle {
					use, serr := w.bundleImplementsOf(node, t, bundleID)
					if serr != nil {
						w.addErr(serr)
						ok = false
						continue
					}
					bundled = append(bundled, use)
					continue
				}
				// The user model's traits carry no fields.
				if _, core := w.identityTraitEntry(t); core {
					continue
				}
				// Nor does Mergeable (D147).
				if w.mergeableEntry(t) {
					continue
				}
				// Implements entries may name the trait through the
				// Trait<T> heritage carrier; unwrap to the trait class.
				// Errors were already reported by applyHeritage.
				id, _, idOK = w.traitHeritageTarget(t, false)
			}
			if !idOK {
				ok = false
				continue
			}
			// API operation-set marker bases carry no fields.
			if id.is("@superschematic/api", "Authenticated") || id.is("@superschematic/api", "Encrypted") {
				w.addErr(errorAtNode(t, "%s is an operation-set base and cannot be extended by a data type", id.name))
				ok = false
				continue
			}
			if id.decl == nil || id.decl.Kind != kindClassDeclaration {
				w.addErr(errorAtNode(t, "heritage target %q is not a class declaration", id.name))
				ok = false
				continue
			}
			// Foreign bases are TypeScript extends sugar: their fields are
			// flattened into this type, so every type those fields reference
			// is a dependency of this schema's generated code and is recorded
			// like an own reference. Only an @source target suppresses
			// recording; its fields are projected, not copied.
			baseFields, baseOK := w.resolveClassFieldDefs(id.decl)
			if !baseOK {
				ok = false
				continue
			}
			if serr := w.inheritedBehaviorField(className(node), t, id.decl, id.name); serr != nil {
				w.addErr(serr)
				ok = false
				continue
			}
			if serr := w.inheritedBehaviorImplements(className(node), t, id.decl, id.name); serr != nil {
				w.addErr(serr)
				ok = false
				continue
			}
			// Trait<Partial<X>> composes X's fields, each one optional.
			optional := hc.Token != kindExtendsKeyword && w.traitCarrierIsPartial(t)
			for _, bf := range baseFields {
				inherited := *bf
				if inherited.InheritedFrom == "" {
					inherited.InheritedFrom = id.name
				}
				if optional {
					inherited.Required = false
				}
				if decl := w.relationTargets[bf]; decl != nil {
					w.relationTargets[&inherited] = decl
				}
				fields = append(fields, &inherited)
			}
		}
	}

	var uses []fieldUse
	for _, m := range node.AsClassDeclaration().Members.Nodes {
		if m.Kind != kindPropertyDeclaration {
			w.addErr(errorAtNode(m, "only property declarations are allowed on data types"))
			ok = false
			continue
		}
		if use, handled, serr := w.behaviorFieldOf(className(node), m); handled {
			if serr != nil {
				w.addErr(serr)
				ok = false
				continue
			}
			uses = append(uses, use)
			continue
		}
		fd, serr := w.fieldFromProperty(m)
		if serr != nil {
			w.addErr(serr)
			ok = false
			continue
		}
		fields = append(fields, fd)
	}

	w.classFields[node] = fields
	w.classUses[node] = uses
	w.classImplements[node] = implemented
	w.classBundles[node] = bundled
	return fields, ok
}

// className is a class declaration's name, for an error; a class the walk
// reads is named.
func className(node *astNode) string {
	if name := node.Name(); name != nil {
		return name.Text()
	}
	return "(anonymous class)"
}

// fieldFromProperty converts a property declaration into a FieldDef.
func (w *walker) fieldFromProperty(member *astNode) (*ir.FieldDef, *SchemaError) {
	prop := member.AsPropertyDeclaration()
	if prop.Type == nil {
		return nil, errorAtNode(member, "schema fields must have an explicit type annotation")
	}

	info, serr := w.resolveTypeNode(prop.Type)
	if serr != nil {
		return nil, serr
	}
	w.recordReference(info)

	optional := prop.PostfixToken != nil && prop.PostfixToken.Kind == kindQuestionToken
	platformDefault := ""
	if info.platformDefault {
		platformDefault = info.ref.Name
	}
	fd := &ir.FieldDef{
		Name:            member.Name().Text(),
		Comment:         w.memberComment(member),
		TypeRef:         info.ref,
		Required:        !info.nullable && !optional,
		Default:         info.defaultValue,
		PlatformDefault: platformDefault,
		AutoGenerated:   info.autoGenerated,
		UUIDVersion:     info.uuidVersion,
		JsonField:       info.jsonField,
		HasMany:         info.hasMany,
		ManyToMany:      info.manyToMany,
		Secret:          info.secret || info.encryptedAtRest,
		Runtime:         info.runtime,
		RequiredNull:    info.requiredNull,
		Encrypted:       info.encrypted,
		EncryptedAtRest: info.encryptedAtRest,
	}
	if info.link != nil {
		link := *info.link
		if info.relation {
			link.Type = info.ref.Name
		}
		fd.Relation = &link
		if info.relation && info.decl != nil && info.decl.Kind == kindClassDeclaration {
			w.relationTargets[fd] = info.decl
		}
	}
	if info.search {
		return nil, errorAtNode(prop.Type, "SearchQuery marks an operation's argument; a field is no search")
	}
	if info.sortBy != nil {
		return nil, errorAtNode(prop.Type, "SortBy marks an operation's argument; a field is no sort")
	}
	if info.filterBy != nil {
		return nil, errorAtNode(prop.Type, "FilterBy marks an operation's argument; a field is no filter")
	}
	if info.fileDownload != nil {
		return nil, errorAtNode(prop.Type, "FileDownload marks an operation's result; a field that is a file is FileUpload")
	}
	fd.FileUpload = info.fileUpload
	fd.RichText = info.richText
	fd.References = info.references
	applyValidateConfig(info.validate, fd)

	for _, d := range w.decoratorsOf(member) {
		if serr := w.applyDecorator(d, registry.TargetField, registry.Node{Schema: w.schema, Field: fd}); serr != nil {
			return nil, serr
		}
	}
	return fd, nil
}

// applyValidateConfig maps the Validate<T, C> config keys onto FieldDef
// validation fields.
func applyValidateConfig(cfg map[string]any, fd *ir.FieldDef) {
	if cfg == nil {
		return
	}
	if v, ok := cfg["min"].(float64); ok {
		fd.ValidateMin = &v
	}
	if v, ok := cfg["max"].(float64); ok {
		fd.ValidateMax = &v
	}
	if v, ok := cfg["uploadMaxBytes"].(int64); ok {
		fd.ValidateUploadMaxBytes = &v
	}
	if v, ok := cfg["minLength"].(int); ok {
		fd.ValidateMinLength = &v
	}
	if v, ok := cfg["maxLength"].(int); ok {
		fd.ValidateMaxLength = &v
	}
	if v, ok := cfg["listMin"].(int); ok {
		fd.ValidateListMin = &v
	}
	if v, ok := cfg["listMax"].(int); ok {
		fd.ValidateListMax = &v
	}
	if v, ok := cfg["pattern"].(string); ok {
		fd.ValidatePattern = v
	}
	if v, ok := cfg["precision"].(int); ok {
		fd.ValidatePrecision = &v
	}
	if v, ok := cfg["scale"].(int); ok {
		fd.ValidateScale = &v
	}
	if v, ok := cfg["dimensions"].(int); ok {
		fd.ValidateDimensions = &v
	}
	if v, ok := cfg["in"].([]string); ok {
		fd.ValidateIn = v
	}
}

// externalFieldDecorators are the decorators of a cross-service @source
// target that add fields its own load adds, which applySource applies to
// the external type so the loader's ExpandExternal passes add them too.
var externalFieldDecorators = map[string]bool{
	"audience":     true,
	"accessGrants": true,
	"accessLog":    true,
	"shareLinks":   true,
	"invitations":  true,
	"team":         true,
	"teamMembers":  true,
	// The tenant and its memberships (#1123): tenancy.ExpandExternal
	// fills the API's copy of a @tenantMembers class as the database's
	// load fills its own.
	"tenant":            true,
	"tenantMembers":     true,
	"notifier":          true,
	"channelIdentities": true,
	"mcpTasks":          true,
	"mcpEvents":         true,
}

// applySource resolves @source(Target): the cross-layer projection linkage.
// The walk records the SourceRef and the resolved (flattened) source type;
// the structural verification -- assignability, the @virtual requirement,
// the @sourceMustProject warning -- is the format-agnostic validation
// pass's job. The target is a class named as a value, but the argument
// evaluator does not read it: the flattening needs the class's declaration,
// and a cross-service target is never recorded as an import.
func (w *walker) applySource(td *ir.TypeDef, src *decoratorRef) {
	if len(src.args) != 1 {
		w.addErr(errorAtNode(src.node, "@source takes exactly one type argument"))
		return
	}
	id, ok := w.classIdentity(src.args[0])
	if !ok {
		w.addErr(errorAtNode(src.node, "@source target must be a schema class"))
		return
	}

	targetService := w.cfg.Name
	declFile := getSourceFileOfNode(id.decl)
	external := declFile != nil && !strings.HasPrefix(declFile.FileName(), w.servicePath+"/")
	if external {
		if id.pkg == "" {
			w.addErr(errorAtNode(src.node, "@source target %q is declared outside any named package", id.name))
			return
		}
		targetService = serviceNameForPackage(id.pkg)
		// @source is compile-time lineage only: do not record the target into
		// schema.Imports / generated package dependencies. TypeScript already
		// resolves the authoring import; ExternalTypes + SourceRef carry
		// verification data.
	}

	prevSuppress, prevForeign := w.suppressRecording, w.foreignClass
	w.suppressRecording, w.foreignClass = true, external
	sourceFields, _ := w.resolveClassFieldDefs(id.decl)
	w.suppressRecording, w.foreignClass = prevSuppress, prevForeign

	target := targetService + "." + id.name
	if external {
		var uses []ir.BehaviorRef
		for _, use := range w.classImplements[id.decl] {
			uses = append(uses, use.ref)
		}
		for _, use := range w.classUses[id.decl] {
			uses = append(uses, use.ref)
		}
		// A bundle's parts are the table's uses (D103, step 5).
		for _, use := range w.classBundles[id.decl] {
			uses = append(uses, use.parts...)
		}
		ext := &ir.TypeDef{Name: id.name, Fields: sourceFields, Behaviors: uses}
		// A table's @audience adds columns a view may read, and the
		// @accessGrants and @accessLog classes all their fields (D156), and
		// a notifier class or the channel identities theirs (D153), which
		// the loader adds to the external type as the table's own load
		// does.
		w.suppressRecording, w.foreignClass = true, true
		for _, d := range w.decoratorsOf(id.decl) {
			if externalFieldDecorators[d.id.name] {
				if serr := w.applyDecorator(d, registry.TargetType, registry.Node{Type: ext}); serr != nil {
					w.addErr(serr)
				}
			}
		}
		w.suppressRecording, w.foreignClass = prevSuppress, prevForeign
		// Its checks, which a view that holds their fields takes
		// (verify.InheritChecks).
		ext.Checks = w.declaredChecks(id.decl, map[*astNode]bool{})
		w.externalTypes[target] = ext
		w.flattenRelatedTypes(targetService, sourceFields)
		if ext.TeamMembers != nil {
			w.flattenExternalTeamType(targetService, id.pkg, declFile)
		}
	}

	sourceByName := make(map[string]*ir.FieldDef, len(sourceFields))
	for _, f := range sourceFields {
		sourceByName[f.Name] = f
	}

	ref := &ir.SourceRef{Target: target}
	viewNames := make(map[string]bool, len(td.Fields))
	for _, f := range td.Fields {
		viewNames[f.Name] = true
		if f.Virtual {
			ref.Virtual = append(ref.Virtual, f.Name)
		}
	}
	for _, f := range sourceFields {
		if !viewNames[f.Name] {
			ref.OmittedFromSource = append(ref.OmittedFromSource, f.Name)
		}
	}
	td.Source = ref
}

// flattenRelatedTypes records, beside a cross-service @source target in
// externalTypes, the flattened type each of its single Relation fields
// names, as service.Type. A field <r>Id of the projection reads r's key,
// and the verification pass holds its type to the related type's id
// (D61, amended). The related type is read for that alone, so it records
// nothing of the schema's (resolveDetached).
func (w *walker) flattenRelatedTypes(service string, sourceFields []*ir.FieldDef) {
	for _, f := range sourceFields {
		if f.Relation == nil || f.HasMany || f.ManyToMany || f.TypeRef.IsArray || f.TypeRef.IsMap {
			continue
		}
		decl := w.relationTargets[f]
		if decl == nil || decl.Name() == nil {
			continue
		}
		name := decl.Name().Text()
		related := service + "." + name
		if _, done := w.externalTypes[related]; done {
			continue
		}
		w.externalTypes[related] = &ir.TypeDef{Name: name, Fields: w.resolveDetached(decl)}
	}
}

// flattenExternalTeamType records the @team table of a cross-service
// @teamMembers target's package in externalTypes so access.ExpandExternal can
// wire TeamMember.team as a relation even when the API has no loaded database
// dependency (e.g. a hand-written route with @source(TeamMember), #809).
func (w *walker) flattenExternalTeamType(service, pkg string, declFile *astSourceFile) {
	scan := func(file *astSourceFile) bool {
		if file == nil {
			return false
		}
		for _, stmt := range file.Statements.Nodes {
			if stmt.Kind != kindClassDeclaration || !isExported(stmt) || stmt.Name() == nil {
				continue
			}
			isTeam := false
			for _, d := range w.decoratorsOf(stmt) {
				if d.id.name == "team" {
					isTeam = true
					break
				}
			}
			if !isTeam {
				continue
			}
			name := stmt.Name().Text()
			key := service + "." + name
			if existing, ok := w.externalTypes[key]; ok {
				if existing.Team == nil {
					existing.Team = &ir.TeamDef{}
				}
				return true
			}
			w.externalTypes[key] = &ir.TypeDef{
				Name:   name,
				Team:   &ir.TeamDef{},
				Fields: w.resolveDetached(stmt),
			}
			return true
		}
		return false
	}
	if scan(declFile) || w.sp == nil || w.sp.corsa == nil {
		return
	}
	for _, file := range w.sp.corsa.sourceFiles() {
		if file == declFile {
			continue
		}
		if pkg != "" && w.packages.nameForFile(file.FileName()) != pkg {
			continue
		}
		if scan(file) {
			return
		}
	}
}

// resolveDetached resolves the fields of a dependency's class that the
// verification pass reads and the schema does not use, recording nothing
// of the schema's: no import (suppressRecording), no scalar its fields
// hold, no dependency enum and no error. A scalar or an enum that one of
// the schema's own fields holds is recorded when that field is resolved,
// before or after: the classes resolved here are not memoized, so a class
// of the schema that extends one resolves its fields, and records them,
// again.
func (w *walker) resolveDetached(decl *astNode) []*ir.FieldDef {
	classes := make(map[*astNode]bool, len(w.classFields))
	for node := range w.classFields {
		classes[node] = true
	}
	scalars := make(map[string]bool, len(w.schema.Scalars))
	for name := range w.schema.Scalars {
		scalars[name] = true
	}
	enums := make(map[string]bool, len(w.externalEnums))
	for name := range w.externalEnums {
		enums[name] = true
	}
	unions := make(map[string]bool, len(w.externalUnions))
	for name := range w.externalUnions {
		unions[name] = true
	}
	errs := len(w.errs)
	prevSuppress := w.suppressRecording
	w.suppressRecording = true

	fields, _ := w.resolveClassFieldDefs(decl)

	w.suppressRecording = prevSuppress
	w.errs = w.errs[:errs]
	for node := range w.classFields {
		if !classes[node] {
			delete(w.classFields, node)
			delete(w.classUses, node)
			delete(w.classImplements, node)
			delete(w.classBundles, node)
		}
	}
	for name := range w.schema.Scalars {
		if !scalars[name] {
			delete(w.schema.Scalars, name)
		}
	}
	for name := range w.externalEnums {
		if !enums[name] {
			delete(w.externalEnums, name)
		}
	}
	for name := range w.externalUnions {
		if !unions[name] {
			delete(w.externalUnions, name)
			delete(w.externalUnionOwners, name)
		}
	}
	return fields
}

// walkEnum converts an exported enum declaration into an EnumDef. Only
// string-valued enums are schema enums. A member's JSDoc @title is its
// title (memberTitle).
func (w *walker) walkEnum(node *astNode) {
	enum := node.AsEnumDeclaration()
	name := node.Name().Text()
	def := &ir.EnumDef{
		Name:    name,
		Owner:   w.cfg.Name,
		Comment: w.typeComment(node),
	}
	for _, m := range enum.Members.Nodes {
		member := m.AsEnumMember()
		valueName := m.Name().Text()
		value := ir.EnumValueDef{Name: valueName}
		var err error
		if value.Title, value.Comment, err = w.memberTitle(m); err != nil {
			w.addErr(errorAtNode(m, "enum %s member %s: %v", name, valueName, err))
		}
		if member.Initializer != nil {
			if member.Initializer.Kind != kindStringLiteral {
				w.addErr(errorAtNode(m, "enum values must be string literals"))
				continue
			}
			if s := member.Initializer.Text(); s != valueName {
				value.SerializedAs = s
			}
		}
		def.Values = append(def.Values, value)
	}
	if _, exists := w.schema.Enums[name]; exists {
		w.addErr(errorAtNode(node, "duplicate enum %q", name))
		return
	}
	w.schema.Enums[name] = def
}

// walkTypeAlias converts an exported object-shaped type alias into an
// EmbeddedStruct TypeDef, and an alias of Variant<By, Arms> into a variant
// union (walkVariantAlias, D149). Other alias forms are not schema
// declarations.
func (w *walker) walkTypeAlias(node *astNode) {
	alias := node.AsTypeAliasDeclaration()
	name := node.Name().Text()
	if w.variantAlias(alias.Type) {
		w.walkVariantAlias(node)
		return
	}
	// A bundle a project declares is no type: a table that implements it
	// reads its parts (D103, step 5).
	if w.isBundleMarker(alias.Type) {
		return
	}
	if alias.Type.Kind != kindTypeLiteral {
		w.addErr(errorAtNode(node, "type aliases must be object shapes or a Variant<By, Arms>; use an enum or class for other forms"))
		return
	}
	file := getSourceFileOfNode(node)
	td := &ir.TypeDef{
		Name:    name,
		Owner:   w.sp.relPath(file.FileName()),
		Comment: w.typeComment(node),
		Role:    ir.RoleEmbeddedStruct,
	}
	for _, m := range alias.Type.AsTypeLiteralNode().Members.Nodes {
		if m.Kind != kindPropertySignature {
			w.addErr(errorAtNode(m, "object type aliases may only contain property signatures"))
			continue
		}
		sig := m.AsPropertySignatureDeclaration()
		if sig.Type == nil {
			w.addErr(errorAtNode(m, "schema fields must have an explicit type annotation"))
			continue
		}
		info, serr := w.resolveTypeNode(sig.Type)
		if serr != nil {
			w.addErr(serr)
			continue
		}
		w.recordReference(info)
		if info.search {
			w.addErr(errorAtNode(sig.Type, "SearchQuery marks an operation's argument; a field is no search"))
			continue
		}
		if info.sortBy != nil {
			w.addErr(errorAtNode(sig.Type, "SortBy marks an operation's argument; a field is no sort"))
			continue
		}
		if info.filterBy != nil {
			w.addErr(errorAtNode(sig.Type, "FilterBy marks an operation's argument; a field is no filter"))
			continue
		}
		optional := sig.PostfixToken != nil && sig.PostfixToken.Kind == kindQuestionToken
		td.Fields = append(td.Fields, &ir.FieldDef{
			Name:       m.Name().Text(),
			Comment:    w.memberComment(m),
			TypeRef:    info.ref,
			Required:   !info.nullable && !optional,
			References: info.references,
			// RequiredNull (D130) has no value type.
			RequiredNull: info.requiredNull,
		})
	}
	if _, exists := w.schema.Types[name]; exists {
		w.addErr(errorAtNode(node, "duplicate type %q", name))
		return
	}
	w.schema.Types[name] = td
}

// walkOperationSet converts a class with methods into an OperationSet.
func (w *walker) walkOperationSet(node *astNode, name string, decorators []decoratorRef) {
	set := &ir.OperationSet{
		Name:    name,
		Comment: w.typeComment(node),
	}

	auth := false
	var bases identityRoutesBases
	for _, clause := range heritageClauses(node) {
		hc := clause.AsHeritageClause()
		for _, t := range hc.Types.Nodes {
			id, ok := w.identityOf(t.AsExpressionWithTypeArguments().Expression)
			if !ok {
				w.addErr(errorAtNode(t, "cannot resolve operation-set base"))
				continue
			}
			switch {
			case id.is("@superschematic/api", "Authenticated"):
				auth = true
				bases.authenticated = t
			case id.is("@superschematic/api", "Encrypted"):
				set.Encrypted = true
				bases.encrypted = t
			default:
				if trait, core := identityTrait(id); core {
					w.addErr(errorAtNode(t, "%s: the %s trait is only allowed on a DB table of a DB schema (an operation set is not one)", name, trait))
					continue
				}
				w.addErr(errorAtNode(t, "operation sets may only extend Authenticated or Encrypted from @superschematic/api"))
			}
		}
	}

	for _, d := range decorators {
		w.addErr(w.applyDecorator(d, registry.TargetOperationSet, registry.Node{Schema: w.schema, OperationSet: set}))
	}

	if set.IsBehaviorOperations() {
		w.checkBehaviorOperationsClass(node, set, bases)
		// No operations, as the data forms write it; the loader adds them.
		set.Operations = []*ir.FieldDef{}
		w.schema.OperationSets = append(w.schema.OperationSets, set)
		return
	}
	if set.IsGraphOperations() {
		w.checkGraphOperationsClass(node, set, bases)
		// No operations, as the data forms write it; the loader adds them.
		set.Operations = []*ir.FieldDef{}
		w.schema.OperationSets = append(w.schema.OperationSets, set)
		return
	}
	if set.IsRowFeatureOperations() {
		w.checkRowFeatureOperationsClass(node, set, bases)
		// No operations, as the data forms write it; the loader adds them.
		set.Operations = []*ir.FieldDef{}
		w.schema.OperationSets = append(w.schema.OperationSets, set)
		return
	}
	if set.IsTriageOperations() {
		w.checkTriageOperationsClass(node, set, bases)
		// No operations, as the data forms write it; the loader adds them.
		set.Operations = []*ir.FieldDef{}
		w.schema.OperationSets = append(w.schema.OperationSets, set)
		return
	}
	if set.IsAccessGrantsOperations() {
		w.checkAccessGrantsOperationsClass(node, set, bases)
		// No operations, as the data forms write it; the loader adds it.
		set.Operations = []*ir.FieldDef{}
		w.schema.OperationSets = append(w.schema.OperationSets, set)
		return
	}
	if set.IsShareLinkOperations() || set.IsInvitationOperations() {
		w.checkShareOperationsClass(node, set, bases)
		// No operations, as the data forms write it; the loader adds them.
		set.Operations = []*ir.FieldDef{}
		w.schema.OperationSets = append(w.schema.OperationSets, set)
		return
	}
	if set.IsErasureOperations() {
		w.checkErasureOperationsClass(node, set, bases)
		set.Operations = []*ir.FieldDef{}
		w.schema.OperationSets = append(w.schema.OperationSets, set)
		return
	}
	if set.IsModerationOperations() {
		w.checkModerationOperationsClass(node, set, bases)
		// No operations, as the data forms write it; the loader adds them.
		set.Operations = []*ir.FieldDef{}
		w.schema.OperationSets = append(w.schema.OperationSets, set)
		return
	}
	if set.IsWebhookEndpointOperations() {
		w.checkWebhookEndpointOperationsClass(node, set, bases)
		// No operations, as the data forms write it; the loader adds them.
		set.Operations = []*ir.FieldDef{}
		w.schema.OperationSets = append(w.schema.OperationSets, set)
		return
	}
	if set.IsImporter() {
		w.checkImporterClass(node, set, bases)
		// No operations, as the data forms write it; the loader adds them.
		set.Operations = []*ir.FieldDef{}
		w.schema.OperationSets = append(w.schema.OperationSets, set)
		return
	}
	// The class-level @auth, @requirePermission and @publicRoute are a
	// @behaviorOperations set's and a @graphOperations set's alone (D103,
	// D138).
	w.checkSetClause(set, decorators)

	if set.IsIdentityRoutes() {
		w.checkIdentityRoutesClass(node, set, decorators, bases)
		// No operations, as the data forms write it; the loader adds them.
		set.Operations = []*ir.FieldDef{}
		w.schema.OperationSets = append(w.schema.OperationSets, set)
		return
	}

	for _, m := range node.AsClassDeclaration().Members.Nodes {
		if m.Kind != kindMethodDeclaration {
			w.addErr(errorAtNode(m, "operation sets may only contain methods"))
			continue
		}
		op, opDecorators, serr := w.operationFromMethod(name, m)
		if serr != nil {
			w.addErr(serr)
			continue
		}
		// @publicRoute opens its route: the set's Authenticated does not reach
		// it, and a caller decorator on the same method contradicts it.
		if conflict := verify.PublicRouteConflict(op); conflict != "" {
			w.addErr(errorAtNode(m, "@publicRoute contradicts %s on %s: a public route needs no caller", conflict, op.Name))
		}
		if !op.Public {
			op.Auth = op.Auth || auth
		}
		// The service clause that reaches the operation, its own or its
		// set's, is refused at the method's own @requireService or
		// @allowService, or at the method when it takes the set's.
		if conflict, ok := verify.ServiceCallersConflict(set, op); ok {
			at := m
			if own := findDecorator(opDecorators, strings.TrimPrefix(conflict.Rule, "@")); own != nil && !conflict.FromSet {
				at = own.node
			}
			w.addErr(errorAtNode(at, "%s", conflict.On(op.Name)))
		}
		set.Operations = append(set.Operations, op)
	}

	w.schema.OperationSets = append(w.schema.OperationSets, set)
}

// operationFromMethod converts one method declaration into an operation
// FieldDef, and returns the method's decorators for diagnostics that point
// at one of them. Every operation carries its HTTP method explicitly via
// @rest; there is no Queries-versus-Mutations inference in v2.
func (w *walker) operationFromMethod(setName string, m *astNode) (*ir.FieldDef, []decoratorRef, *SchemaError) {
	method := m.AsMethodDeclaration()
	if method.Type == nil {
		return nil, nil, errorAtNode(m, "operations must declare an explicit return type")
	}
	info, serr := w.resolveTypeNode(method.Type)
	if serr != nil {
		return nil, nil, serr
	}
	if info.requiredNull {
		return nil, nil, errorAtNode(m, "RequiredNull is only valid on object fields")
	}
	w.recordReference(info)

	if info.search {
		return nil, nil, errorAtNode(method.Type, "SearchQuery marks an operation's argument, not its result")
	}
	if info.encryptedAtRest {
		return nil, nil, errorAtNode(method.Type, "Encrypted<T> marks a stored field of a DB table; a request or a response carries the value itself, and EncryptedField<T> encrypts a request body")
	}
	if info.sortBy != nil {
		return nil, nil, errorAtNode(method.Type, "SortBy marks an operation's argument, not its result")
	}
	if info.filterBy != nil {
		return nil, nil, errorAtNode(method.Type, "FilterBy marks an operation's argument, not its result")
	}
	if info.richText != nil {
		return nil, nil, errorAtNode(method.Type, "RichText marks a field that holds a document; answer an object type with the field")
	}
	if info.fileUpload != nil {
		return nil, nil, errorAtNode(method.Type, "FileUpload marks a field of an input type; a result that is a file is FileDownload")
	}
	// A reference on the result is the loader's refusal, in every form.
	op := &ir.FieldDef{
		Name:       m.Name().Text(),
		Comment:    w.memberComment(m),
		TypeRef:    info.ref,
		Required:   !info.nullable,
		Encrypted:  info.encrypted,
		References: info.references,
		// A FileDownload result (D81) names no JSON type.
		FileDownload: info.fileDownload,
	}

	decorators := w.decoratorsOf(m)
	for _, d := range decorators {
		serr := w.applyDecorator(d, registry.TargetOperation, registry.Node{Schema: w.schema, Field: op})
		if serr == nil {
			continue
		}
		// The middleware trio records its error and keeps the operation, so
		// a missing @rest on the same method is still reported.
		if spec, ok := w.reg.Decorator(d.id.name, registry.TargetOperation); ok && spec.RecordsErrors() {
			w.addErr(serr)
			continue
		}
		return nil, nil, serr
	}

	if op.HTTPMethod == "" && !op.ManualRouteRegistration && op.MCPEvent == nil {
		return nil, nil, errorAtNode(m, "operation %s needs @rest(method, path?) or @manualRouteRegistration", op.Name)
	}

	if method.Parameters != nil {
		for _, p := range method.Parameters.Nodes {
			filter, serr := w.filterFromParameter(setName, op, p)
			if serr != nil {
				return nil, nil, serr
			}
			if filter != nil {
				// A filter is no query parameter of one value (D106): the
				// operation holds it, beside its arguments.
				if op.Filter != nil {
					return nil, nil, errorAtNode(p.AsParameterDeclaration().Type, "%s.%s: has two filter arguments, %s and %s; an operation takes one FilterBy",
						setName, op.Name, op.Filter.Argument, filter.Argument)
				}
				op.Filter = filter
				continue
			}
			arg, sortItem, serr := w.argumentFromParameter(p)
			if serr != nil {
				return nil, nil, serr
			}
			// Only this form names the item a sort sorts, so this check is
			// the reader's; the loader holds the fields to the result's item.
			if sortItem != "" && sortItem != op.TypeRef.Name {
				return nil, nil, errorAtNode(p.AsParameterDeclaration().Type, "%s.%s: SortBy<%s, …> sorts %s, and %s lists %s",
					setName, op.Name, sortItem, sortItem, op.Name, op.TypeRef.Name)
			}
			op.Arguments = append(op.Arguments, arg)
		}
	}
	return op, decorators, nil
}

// filterFromParameter reads a parameter declared FilterBy<Item, Fields>
// (D106), or FilterBy<Item, Fields, Paths, Options> (#811, #816), as the
// operation's filter, its paths after its fields, or returns nil for any other
// parameter. Only this form names the item a filter filters, so the check
// that the operation lists it is the reader's; the loader holds the fields
// to the item.
func (w *walker) filterFromParameter(setName string, op *ir.FieldDef, p *astNode) (*ir.OperationFilter, *SchemaError) {
	param := p.AsParameterDeclaration()
	if param.Type == nil || !w.isFilterBy(param.Type) {
		return nil, nil
	}
	info, serr := w.resolveTypeNode(param.Type)
	if serr != nil {
		return nil, serr
	}
	if info.filterBy == nil {
		return nil, nil
	}
	if info.filterItem != op.TypeRef.Name {
		return nil, errorAtNode(param.Type, "%s.%s: FilterBy<%s, …> filters %s, and %s lists %s",
			setName, op.Name, info.filterItem, info.filterItem, op.Name, op.TypeRef.Name)
	}
	if param.QuestionToken != nil {
		return nil, errorAtNode(p, "%s.%s: FilterBy is optional already; write the argument without ?", setName, op.Name)
	}
	filter := &ir.OperationFilter{Argument: strings.TrimPrefix(p.Name().Text(), "_"), Fields: []*ir.FilterField{}}
	for _, name := range info.filterBy {
		filter.Fields = append(filter.Fields, &ir.FilterField{Name: name})
	}
	for _, path := range info.filterPaths {
		filter.Fields = append(filter.Fields, &ir.FilterField{Name: path.Name, Path: path.Path})
	}
	filter.Or = info.filterOr
	return filter, nil
}

// isFilterBy reports whether a type expression is FilterBy<…> itself, the
// only form a filter is written in: one inside Nullable, QueryParam,
// Validate or a list is refused where it resolves.
func (w *walker) isFilterBy(node *astNode) bool {
	if node.Kind != kindTypeReference {
		return false
	}
	id, ok := w.identityOf(node.AsTypeReferenceNode().TypeName)
	return ok && w.isAuthoring(id) && id.name == "FilterBy"
}

// argumentFromParameter converts one method parameter into an ArgumentDef,
// and names the item of its SortBy, empty for any other argument. Older
// schema files may prefix intentionally-unused stub parameters with "_";
// keep stripping that prefix so they load the same as the preferred names.
func (w *walker) argumentFromParameter(p *astNode) (*ir.ArgumentDef, string, *SchemaError) {
	param := p.AsParameterDeclaration()
	if param.Type == nil {
		return nil, "", errorAtNode(p, "operation parameters must have an explicit type annotation")
	}
	info, serr := w.resolveTypeNode(param.Type)
	if serr != nil {
		return nil, "", serr
	}
	if info.platformDefault {
		return nil, "", errorAtNode(p, "PlatformDefault<T> is only valid on object fields")
	}
	if info.requiredNull {
		return nil, "", errorAtNode(p, "RequiredNull is only valid on object fields")
	}
	if info.encryptedAtRest {
		return nil, "", errorAtNode(p, "Encrypted<T> marks a stored field of a DB table; an argument carries the value itself, and EncryptedField<T> encrypts a request body")
	}
	if info.richText != nil {
		return nil, "", errorAtNode(p, "RichText marks a field that holds a document; take it as a field of the operation's input type")
	}
	if info.link != nil && !info.relation {
		return nil, "", errorAtNode(p, "ForeignKey marks a column of a DB table; an argument that names a row is a RefersTo<T, Target>")
	}
	if info.fileUpload != nil {
		return nil, "", errorAtNode(p, "FileUpload is a field of the operation's input type, which travels as multipart/form-data; an argument is no file")
	}
	if info.fileDownload != nil {
		return nil, "", errorAtNode(p, "FileDownload marks an operation's result, not an argument")
	}
	if info.filterBy != nil {
		return nil, "", errorAtNode(p, "FilterBy is written on the argument itself, filter: FilterBy<Item, Fields>: it takes no Nullable, QueryParam, Validate or list around it")
	}
	w.recordReference(info)

	arg := &ir.ArgumentDef{
		Name:       strings.TrimPrefix(p.Name().Text(), "_"),
		TypeRef:    info.ref,
		Required:   !info.nullable && param.QuestionToken == nil,
		Default:    info.defaultValue,
		IsQuery:    info.queryParam,
		Encrypted:  info.encrypted,
		References: info.references,
		Search:     info.search,
		Sort:       info.sortBy,
	}
	if info.validate != nil {
		fd := &ir.FieldDef{}
		applyValidateConfig(info.validate, fd)
		if fd.ValidateUploadMaxBytes != nil {
			return nil, "", errorAtNode(p, "Validate uploadMaxBytes is only valid on object fields")
		}
		arg.ValueRules = fd.ValueRules
	}
	return arg, info.sortItem, nil
}

// recordReference records cross-service imports and known-external names off
// a resolved type reference.
func (w *walker) recordReference(info *typeInfo) {
	if w.suppressRecording || info == nil || info.importPkg == "" {
		return
	}
	w.recordImportSymbol(info.importPkg, info.importedName)
	w.externals[info.ref.Name] = true
}

func (w *walker) recordImportSymbol(pkg, symbol string) {
	if w.imports[pkg] == nil {
		w.imports[pkg] = make(map[string]bool)
	}
	w.imports[pkg][symbol] = true
	w.externals[serviceNameForPackage(pkg)+"."+symbol] = true
}

// finishImports converts the accumulated cross-service references into the
// schema's named Imports, sorted for determinism.
func (w *walker) finishImports() {
	pkgs := slices.Sorted(maps.Keys(w.imports))
	for _, pkg := range pkgs {
		symbols := make([]string, 0, len(w.imports[pkg]))
		for s := range w.imports[pkg] {
			symbols = append(symbols, s)
		}
		sort.Strings(symbols)
		w.schema.Imports = append(w.schema.Imports, ir.Import{Package: pkg, Types: symbols})
	}
}

// nodeText renders a node's source text as written.
func (w *walker) nodeText(node *astNode) string {
	file := getSourceFileOfNode(node)
	if file == nil {
		return ""
	}
	text := file.Text()
	start := skipTrivia(text, node.Pos())
	end := node.End()
	if start > end || end > len(text) {
		return ""
	}
	return strings.TrimSpace(text[start:end])
}
