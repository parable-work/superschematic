package tswriter

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/parable-work/superschematic/internal/behaviorconfig"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// emitEnum renders an exported string enum, a member's title as a JSDoc
// @title tag after its comment (D48, amended).
func (e *emitter) emitEnum(def *ir.EnumDef) {
	if def.Description != "" {
		e.failf("enum %s: descriptions have no TypeScript authoring form", def.Name)
	}
	e.body.WriteString("\n")
	e.comment("", def.Comment)
	fmt.Fprintf(&e.body, "export enum %s {\n", e.ident(def.Name, "enum"))
	for i, v := range def.Values {
		if v.Description != "" {
			e.failf("enum %s.%s: descriptions have no TypeScript authoring form", def.Name, v.Name)
		}
		if holdsTitleTag(v.Comment) {
			e.failf("enum %s.%s: a comment that holds @title has no TypeScript authoring form: the reader reads the tag only as the member's title", def.Name, v.Name)
		}
		e.comment("  ", v.Comment)
		if v.Title != "" {
			// Validation holds a title to one line without "*/", so the
			// tag's comment holds it. It goes after the comment, so a
			// reread keeps the comment's lines in order.
			fmt.Fprintf(&e.body, "  /** @title %s */\n", v.Title)
		}
		serialized := v.SerializedAs
		if serialized == "" {
			serialized = v.Name
		}
		fmt.Fprintf(&e.body, "  %s = %s", e.ident(v.Name, "enum value"), quote(serialized))
		if i < len(def.Values)-1 {
			e.body.WriteString(",")
		}
		e.body.WriteString("\n")
	}
	e.body.WriteString("}\n")
}

// holdsTitleTag reports whether a member's comment holds the @title tag,
// which the TypeScript reader refuses anywhere in a member's comments but
// as the tag the writer writes (tsreader.titleAt): "@title" with no
// identifier character or "@" before it, and no identifier character or
// "-" after it. "@titles" and "a@title" are comment text.
func holdsTitleTag(comment string) bool {
	const tag = "@title"
	for from := 0; ; {
		i := strings.Index(comment[from:], tag)
		if i < 0 {
			return false
		}
		i += from
		before, _ := utf8.DecodeLastRuneInString(comment[:i])
		after, _ := utf8.DecodeRuneInString(comment[i+len(tag):])
		if (i == 0 || !tagNameRune(before) && before != '@') &&
			(i+len(tag) == len(comment) || !tagNameRune(after) && after != '-') {
			return true
		}
		from = i + 1
	}
}

// tagNameRune reports whether r may continue a JavaScript identifier, as
// far as a JSDoc tag's name is concerned.
func tagNameRune(r rune) bool {
	return r == '_' || r == '$' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

// emitType renders one type definition: an abstract class for table, view,
// trait, and struct roles, or an object type alias for embedded structs in
// DB schemas (a plain class in a DB schema reads back as a table).
func (e *emitter) emitType(def *ir.TypeDef) {
	if def.Description != "" {
		e.failf("type %s: descriptions have no TypeScript authoring form", def.Name)
	}

	switch def.Role {
	case ir.RoleDBTable:
		if e.doc.Kind != "" && e.doc.Kind != ir.SchemaKindDB {
			e.failf("type %s: role DBTable is only expressible in a DB schema (document kind %s)", def.Name, e.doc.Kind)
			return
		}
		e.emitClass(def)
	case ir.RoleEmbeddedStruct:
		if e.doc.Kind == ir.SchemaKindDB && def.Queue == nil {
			e.emitTypeAlias(def)
			return
		}
		e.emitClass(def)
	case ir.RoleAPIView:
		if def.Source == nil {
			e.failf("type %s: role APIView requires a source projection (@source) in TypeScript", def.Name)
			return
		}
		e.emitClass(def)
	case ir.RoleAPIInput:
		// The TypeScript reader gives a class whose name ends in Input this
		// role, and no other.
		if !strings.HasSuffix(def.Name, "Input") {
			e.failf("type %s: role APIInput is only expressible in TypeScript on a class whose name ends in Input", def.Name)
			return
		}
		e.emitClass(def)
	case ir.RoleTrait:
		e.emitClass(def)
	case ir.RoleProjection:
		if e.doc.Kind != "" && e.doc.Kind != ir.SchemaKindDB {
			e.failf("type %s: role Projection is only expressible in a DB schema (document kind %s)", def.Name, e.doc.Kind)
			return
		}
		e.emitProjection(def)
	case ir.RoleQuery:
		if e.doc.Kind != "" && e.doc.Kind != ir.SchemaKindDB {
			e.failf("type %s: role Query is only expressible in a DB schema (document kind %s)", def.Name, e.doc.Kind)
			return
		}
		e.emitQuery(def)
	default:
		e.failf("type %s: role %s has no TypeScript authoring form", def.Name, def.Role)
	}
}

// emitTypeAlias renders an embedded struct as an exported object type alias.
// Aliases carry only plain fields: a name, a type, optionality, and a
// comment.
func (e *emitter) emitTypeAlias(def *ir.TypeDef) {
	owner := "type " + def.Name
	if def.Extends != "" || len(def.Implements) > 0 || def.RawHeritage != nil ||
		def.User != nil || def.UserRole != nil || def.IdempotencyKeys != nil || def.Mergeable ||
		def.IsTrait || def.TraitConfig != nil || def.Source != nil ||
		len(def.Indexes) > 0 || len(def.Checks) > 0 || len(def.RawSQL) > 0 || def.JsonField || def.EnvVars || def.SQLName != "" ||
		def.NotifyChanges != nil ||
		def.DenyUnknownFields || def.StrictJSON || def.AllowUnknownFields || len(def.Behaviors) > 0 || def.Display != nil ||
		len(def.Extensions) > 0 {
		e.failf("%s: embedded structs in a DB schema render as type aliases and cannot carry heritage or decorators", owner)
		return
	}

	e.body.WriteString("\n")
	e.comment("", def.Comment)
	fmt.Fprintf(&e.body, "export type %s = {\n", e.ident(def.Name, "type"))
	for _, fd := range def.Fields {
		fieldOwner := fmt.Sprintf("%s.%s", def.Name, fd.Name)
		e.checkPlainField(fd, fieldOwner)
		e.comment("  ", fd.Comment)
		optional := ""
		if !fd.Required {
			optional = "?"
		}
		expr := e.renderTypeName(fd.TypeRef.Name, fieldOwner)
		if fd.TypeRef.IsMap {
			e.failf("%s: map-typed fields have no TypeScript authoring form", fieldOwner)
		}
		expr += arraySuffix(fd.TypeRef)
		fmt.Fprintf(&e.body, "  readonly %s%s: %s;\n", e.ident(fd.Name, "field"), optional, expr)
	}
	e.body.WriteString("};\n")
}

// checkPlainField rejects field metadata a plain property signature cannot
// carry.
func (e *emitter) checkPlainField(fd *ir.FieldDef, owner string) {
	plain := *fd
	plain.Name = ""
	plain.Comment = ""
	plain.TypeRef = ir.TypeRef{}
	plain.Required = false
	if !isZeroField(&plain) {
		e.failf("%s: only a name, type, optionality, and comment are expressible on this field surface", owner)
	}
}

// emitClass renders an exported abstract class with its decorators,
// heritage, and fields.
func (e *emitter) emitClass(def *ir.TypeDef) {
	e.body.WriteString("\n")
	e.comment("", def.Comment)

	// Class decorators.
	if def.IsTrait || def.Role == ir.RoleTrait {
		if def.TraitConfig != nil {
			e.failf("type %s: configurable trait schemas are not statically readable from TypeScript yet", def.Name)
		}
		fmt.Fprintf(&e.body, "@%s({})\n", e.use("trait"))
	}
	for _, idx := range def.Indexes {
		var options []string
		if idx.Unique {
			options = append(options, "unique: true")
		}
		if idx.NullsNotDistinct {
			options = append(options, "nullsNotDistinct: true")
		}
		for _, opt := range []struct{ key, value string }{
			{"name", idx.Name}, {"method", idx.Method}, {"ops", idx.Ops}, {"where", idx.Where},
		} {
			if opt.value != "" {
				options = append(options, opt.key+": "+quote(opt.value))
			}
		}
		if len(idx.Include) > 0 {
			options = append(options, "include: "+stringListLiteral(idx.Include))
		}
		if idx.IncludeDeleted {
			options = append(options, "includeDeleted: true")
		}
		if idx.Concurrently != nil {
			options = append(options, fmt.Sprintf("concurrently: %t", *idx.Concurrently))
		}
		for _, opt := range []struct {
			key   string
			value *int
		}{{"m", idx.M}, {"efConstruction", idx.EFConstruction}, {"lists", idx.Lists}} {
			if opt.value != nil {
				options = append(options, fmt.Sprintf("%s: %d", opt.key, *opt.value))
			}
		}
		opts := ""
		switch {
		case len(options) == 1 && idx.Unique:
			opts = ", true"
		case len(options) > 0:
			opts = ", { " + strings.Join(options, ", ") + " }"
		}
		fmt.Fprintf(&e.body, "@%s<%s>(%s%s)\n", e.use("index"), def.Name, idx.KeyLabel(), opts)
	}
	for _, raw := range def.RawSQL {
		fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("rawSql"), rawSQLArgs(raw))
	}
	if def.SQLName != "" {
		fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("table"), quote(def.SQLName))
	}
	if def.Source != nil {
		e.emitSourceDecorator(def)
	}
	if def.JsonField {
		fmt.Fprintf(&e.body, "@%s\n", e.use("jsonField"))
	}
	if def.DenyUnknownFields {
		fmt.Fprintf(&e.body, "@%s\n", e.use("denyUnknownFields"))
	}
	if def.StrictJSON {
		fmt.Fprintf(&e.body, "@%s\n", e.use("strictJSON"))
	}
	if def.AllowUnknownFields {
		fmt.Fprintf(&e.body, "@%s\n", e.use("allowUnknownFields"))
	}
	if def.Versioned {
		fmt.Fprintf(&e.body, "@%s%s\n", e.use("versioned"), versionedConfigArgs(def.VersionedConfig))
	}
	if def.Optimistic {
		fmt.Fprintf(&e.body, "@%s\n", e.use("optimistic"))
	}
	if def.Queue != nil {
		fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("queue"), queueArgs(def.Queue))
	}
	if def.Agents != nil {
		// One of the agent orchestration's tables (D158), whose part's
		// fields the loader adds again on reading it back.
		fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("agents"), quote(def.Agents.Part))
	}
	if def.Imports != nil {
		fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("imports"), quote(def.Imports.Part))
	}
	if def.MCPTasks != nil {
		fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("mcpTasks"), quote(def.MCPTasks.Part))
	}
	if def.MCPEvents != nil {
		e.importSymbol("@superschematic/db", "mcpEvents")
		args := quote(def.MCPEvents.Part)
		if def.MCPEvents.Endpoints {
			args += ", { endpoints: true }"
		}
		fmt.Fprintf(&e.body, "@mcpEvents(%s)\n", args)
	}
	for _, change := range def.EnqueueOnChange {
		// The queue may be declared in another file of the schema.
		e.recordHeritageImports(change.Queue)
		fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("enqueueOnChange"), renderEnqueueOnChangeArgs(change))
	}
	if def.NotifyChanges != nil {
		if len(def.NotifyChanges.By) > 0 {
			by := make([]string, len(def.NotifyChanges.By))
			for i, col := range def.NotifyChanges.By {
				by[i] = quote(col)
			}
			fmt.Fprintf(&e.body, "@%s<%s>({ by: [%s] })\n", e.use("notifyChanges"), def.Name, strings.Join(by, ", "))
		} else {
			fmt.Fprintf(&e.body, "@%s()\n", e.use("notifyChanges"))
		}
	}
	for _, machine := range def.StateMachines {
		fmt.Fprintf(&e.body, "@%s<%s>(%s)\n", e.use("stateMachine"), def.Name, e.stateMachineArgs(def, machine))
	}
	for _, fence := range def.Fences {
		fmt.Fprintf(&e.body, "@%s<%s>(%s)\n", e.use("fenced"), def.Name, fencedArgs(fence))
	}
	for _, check := range def.Checks {
		if check != nil && check.From == "" && check.InheritedFrom == "" {
			fmt.Fprintf(&e.body, "@%s<%s>(%s)\n", e.use("check"), def.Name, e.checkArgs(def, check))
		}
	}
	if len(def.SeedRoles) > 0 {
		fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("seedRoles"), seedRolesArgs(def.SeedRoles))
	}
	if def.SeedRows != nil {
		fmt.Fprintf(&e.body, "@%s<%s>(%s)\n", e.use("seedRows"), def.Name, seedRowsArgs(def.SeedRows))
	}
	if def.VersionGraph != nil {
		fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("versionGraph"), e.versionGraphArgs(def.VersionGraph))
	}
	if def.GraphMember != nil {
		fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("graphMember"), e.graphMemberArgs(def.GraphMember))
	}
	if def.EnvVars {
		fmt.Fprintf(&e.body, "@%s\n", e.use("envVars"))
	}
	e.emitTableFeatureDecorators(def)
	// A use anchored on a field is written as that field's type, below
	// (D103).
	for _, ref := range def.TypeBehaviors() {
		e.emitBehavior(def.Name, ref)
	}
	if def.Display != nil {
		fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("display"), displayArgs(def.Display))
	}
	e.emitStackDeclarations(def)
	e.emitTaskDeclarations(def)
	e.emitExtensionDecorators("", def.Extensions, registry.TargetType, "type "+def.Name)

	// A class with no fields of its own, such as each class of a Stack
	// schema, closes on its line, as the @job and @worker classes do.
	uses := def.FieldBehaviors()
	if len(uses) == 0 && !slices.ContainsFunc(def.Fields, func(fd *ir.FieldDef) bool { return fd.InheritedFrom == "" && !fd.Owned() }) {
		fmt.Fprintf(&e.body, "export abstract class %s%s {}\n", e.ident(def.Name, "type"), e.heritageClause(def))
		return
	}
	fmt.Fprintf(&e.body, "export abstract class %s%s {\n", e.ident(def.Name, "type"), e.heritageClause(def))

	first := true
	for _, fd := range def.Fields {
		if fd.InheritedFrom != "" || fd.Owned() {
			// Pre-flattened heritage fields re-flatten from the base class,
			// and a behavior's fields from the use that adds them (D103).
			continue
		}
		fieldOwner := fmt.Sprintf("%s.%s", def.Name, fd.Name)
		e.checkStructField(fd, fieldOwner)
		if !first {
			e.body.WriteString("\n")
		}
		first = false
		e.comment("  ", fd.Comment)
		for _, dec := range e.fieldDecorators(fd, fieldOwner) {
			fmt.Fprintf(&e.body, "  @%s\n", dec)
		}
		fmt.Fprintf(&e.body, "  %s: %s;\n", e.ident(fd.Name, "field"), e.fieldTypeExpr(fd, fieldOwner, structField))
	}
	for _, ref := range uses {
		if !first {
			e.body.WriteString("\n")
		}
		first = false
		fmt.Fprintf(&e.body, "  %s: %s;\n", e.ident(ref.Field, "field"), e.behaviorFieldType(def.Name, ref))
	}
	e.body.WriteString("}\n")
}

// renderEnqueueOnChangeArgs extends enqueueOnChangeArgs with
// backfillOnWhenChange without modifying writer.go.
func renderEnqueueOnChangeArgs(def *ir.EnqueueOnChange) string {
	args := enqueueOnChangeArgs(def)
	if !def.BackfillOnWhenChange {
		return args
	}
	if def.Of != "" {
		marker := ", of: " + quote(def.Of)
		if i := strings.LastIndex(args, marker); i >= 0 {
			return args[:i] + ", backfillOnWhenChange: true" + args[i:]
		}
	}
	return strings.TrimSuffix(args, " }") + ", backfillOnWhenChange: true }"
}

// behaviorFieldPackage declares each behavior's field type, under the
// behavior's name, as the reader knows it (tsreader's behaviorCarrier).
const behaviorFieldPackage = "@superschematic/db"

// behaviorFieldType renders a use anchored on a field as the field's type
// (D103), `Workflow<{ states: ["draft", "paid"]; ... }>`: the behavior's
// field type with its config as a type argument of literal types, which
// the reader reads back to the same config. The loader adds the
// behavior's fields after the walk, wherever the anchor sits among the
// class's own, so it is written after them.
func (e *emitter) behaviorFieldType(typeName string, ref ir.BehaviorRef) string {
	owner := fmt.Sprintf("%s.%s", typeName, ref.Field)
	if !identifierPattern.MatchString(ref.Name) {
		e.failf("%s: behavior %s has no field type in %s, so the use has no TypeScript authoring form", owner, ref.Name, behaviorFieldPackage)
		return ref.Name
	}
	carrier := ref.Name
	if e.declares(carrier) {
		alias := carrier + "Field"
		for i := 2; e.declares(alias); i++ {
			alias = fmt.Sprintf("%sField%d", carrier, i)
		}
		carrier = e.useAs(behaviorFieldPackage, ref.Name, alias)
	} else {
		e.importSymbol(naming.Active().Specifier(behaviorFieldPackage), carrier)
	}
	config, err := behaviorconfig.Value(ref)
	if err != nil {
		e.failf("%s: behavior %s config: %v", owner, ref.Name, err)
	}
	if e.valueFromCreate(ref.Name) {
		// A value a create gives is typed by the field, a name, before
		// its config, which it leaves out when it sets nothing (D147).
		if len(ref.Config) == 0 {
			return carrier + "<string>"
		}
		return carrier + "<string, " + literalType(config) + ">"
	}
	return carrier + "<" + literalType(config) + ">"
}

// literalType renders a decoded JSON value as the TypeScript literal type
// that stands for it: an object as an object type of its members, keys
// sorted, a list as a tuple, and a string, a number, a boolean or null as
// its literal type.
func literalType(value any) string {
	switch v := value.(type) {
	case map[string]any:
		if len(v) == 0 {
			return "{}"
		}
		parts := make([]string, 0, len(v))
		for _, key := range slices.Sorted(maps.Keys(v)) {
			parts = append(parts, propertyName(key)+": "+literalType(v[key]))
		}
		return "{ " + strings.Join(parts, "; ") + " }"
	case []any:
		parts := make([]string, len(v))
		for i, item := range v {
			parts[i] = literalType(item)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	}
	return valueLiteral(value)
}

// emitBehavior renders one @behavior(name, config?) line. Several render in
// list order, which is the source order the walker reads them back in.
func (e *emitter) emitBehavior(typeName string, ref ir.BehaviorRef) {
	if len(ref.Config) == 0 {
		fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("behavior"), quote(ref.Name))
		return
	}
	config, err := behaviorconfig.Value(ref)
	if err != nil {
		e.failf("type %s: behavior %s config: %v", typeName, ref.Name, err)
		return
	}
	fmt.Fprintf(&e.body, "@%s(%s, %s)\n", e.use("behavior"), quote(ref.Name), valueLiteral(config))
}

// displayArgs renders @display's argument with its members in the IR's
// order, and states and transitions by key.
func displayArgs(d *ir.TypeDisplay) string {
	var parts []string
	text := func(key, value string) {
		if value != "" {
			parts = append(parts, key+": "+quote(value))
		}
	}
	text("noun", d.Noun)
	text("plural", d.Plural)
	text("titleField", d.TitleField)
	text("createLabel", d.CreateLabel)
	text("icon", d.Icon)
	if len(d.SummaryFields) > 0 {
		names := make([]string, len(d.SummaryFields))
		for i, name := range d.SummaryFields {
			names[i] = quote(name)
		}
		parts = append(parts, "summaryFields: ["+strings.Join(names, ", ")+"]")
	}
	if len(d.States) > 0 {
		states := make([]string, 0, len(d.States))
		for _, name := range slices.Sorted(maps.Keys(d.States)) {
			state := d.States[name]
			var members []string
			if state.Label != "" {
				members = append(members, "label: "+quote(state.Label))
			}
			if state.ActiveForm != "" {
				members = append(members, "activeForm: "+quote(state.ActiveForm))
			}
			if state.Tone != "" {
				members = append(members, "tone: "+quote(string(state.Tone)))
			}
			states = append(states, propertyName(name)+": { "+strings.Join(members, ", ")+" }")
		}
		parts = append(parts, "states: { "+strings.Join(states, ", ")+" }")
	}
	if len(d.Transitions) > 0 {
		froms := make([]string, 0, len(d.Transitions))
		for _, from := range slices.Sorted(maps.Keys(d.Transitions)) {
			tos := make([]string, 0, len(d.Transitions[from]))
			for _, to := range slices.Sorted(maps.Keys(d.Transitions[from])) {
				tos = append(tos, propertyName(to)+": "+quote(d.Transitions[from][to]))
			}
			froms = append(froms, propertyName(from)+": { "+strings.Join(tos, ", ")+" }")
		}
		parts = append(parts, "transitions: { "+strings.Join(froms, ", ")+" }")
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

func versionedConfigArgs(cfg *ir.VersionedConfig) string {
	if cfg == nil || (cfg.RetentionDays == nil && cfg.PartitionBy == "" && len(cfg.PruneKeepReferencedBy) == 0 && len(cfg.Exclude) == 0) {
		return ""
	}
	parts := []string{}
	if cfg.RetentionDays != nil {
		parts = append(parts, fmt.Sprintf("retentionDays: %d", *cfg.RetentionDays))
	}
	if cfg.PartitionBy != "" {
		parts = append(parts, fmt.Sprintf("partitionBy: %s", quote(cfg.PartitionBy)))
	}
	if pins := cfg.PruneKeepReferencedBy; len(pins) > 0 {
		refs := make([]string, 0, len(pins))
		for _, pin := range pins {
			refs = append(refs, fmt.Sprintf("{ table: %s, keyColumn: %s, versionColumn: %s }",
				quote(pin.Table), quote(pin.KeyColumn), quote(pin.VersionColumn)))
		}
		// One reference keeps the single-object form, so declarations written
		// before the list form round-trip byte-identical.
		if len(refs) == 1 {
			parts = append(parts, "pruneKeepReferencedBy: "+refs[0])
		} else {
			parts = append(parts, "pruneKeepReferencedBy: ["+strings.Join(refs, ", ")+"]")
		}
	}
	if len(cfg.Exclude) > 0 {
		names := make([]string, 0, len(cfg.Exclude))
		for _, name := range cfg.Exclude {
			names = append(names, quote(name))
		}
		parts = append(parts, "exclude: ["+strings.Join(names, ", ")+"]")
	}
	return fmt.Sprintf("({ %s })", strings.Join(parts, ", "))
}

// versionGraphArgs renders the @versionGraph config, or nothing for the
// zero config. enqueueOnCommit and enqueueOnRelease name classes as values,
// imported when a sibling file declares them.
func (e *emitter) versionGraphArgs(cfg *ir.VersionGraphConfig) string {
	var parts []string
	if cfg.Name != "" {
		parts = append(parts, "name: "+quote(cfg.Name))
	}
	if cfg.SchemaEpoch != 0 {
		parts = append(parts, fmt.Sprintf("schemaEpoch: %d", cfg.SchemaEpoch))
	}
	if len(cfg.Epochs) > 0 {
		parts = append(parts, "epochs: "+e.graphEpochsLiteral(cfg.Epochs))
	}
	if cfg.SnapshotEvery != nil {
		parts = append(parts, fmt.Sprintf("snapshotEvery: %d", *cfg.SnapshotEvery))
	}
	if cfg.EnqueueOnCommit != "" {
		e.recordHeritageImports(cfg.EnqueueOnCommit)
		parts = append(parts, "enqueueOnCommit: "+cfg.EnqueueOnCommit)
	}
	if cfg.EnqueueOnRelease != "" {
		e.recordHeritageImports(cfg.EnqueueOnRelease)
		parts = append(parts, "enqueueOnRelease: "+cfg.EnqueueOnRelease)
	}
	if receipts := cfg.Receipts; receipts != nil {
		members := []string{"table: " + quote(receipts.Table)}
		if receipts.RecordRefusals {
			members = append(members, "recordRefusals: true")
		}
		if receipts.SigningKeyEnv != "" {
			members = append(members, "signingKeyEnv: "+quote(receipts.SigningKeyEnv))
		}
		parts = append(parts, "receipts: { "+strings.Join(members, ", ")+" }")
	}
	if len(parts) == 0 {
		return ""
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

// graphEpochsLiteral renders a graph's epoch steps, which are authored as
// the JSON they marshal to.
func (e *emitter) graphEpochsLiteral(steps []ir.GraphEpochStep) string {
	var value any
	data, err := json.Marshal(steps)
	if err == nil {
		err = json.Unmarshal(data, &value)
	}
	if err != nil {
		e.failf("@versionGraph epochs hold a value that is not JSON: %v", err)
	}
	return valueLiteral(value)
}

// graphMemberArgs renders the @graphMember config. graph and parent.of name
// classes as values, imported when a sibling file declares them.
func (e *emitter) graphMemberArgs(cfg *ir.GraphMemberConfig) string {
	e.recordHeritageImports(cfg.Graph)
	parts := []string{"graph: " + cfg.Graph}
	if p := cfg.Parent; p != nil {
		e.recordHeritageImports(p.Of)
		parts = append(parts, fmt.Sprintf("parent: { key: %s, of: %s }", quote(p.Key), p.Of))
	}
	if cfg.Order != "" {
		parts = append(parts, "order: "+quote(cfg.Order))
	}
	if cfg.Singleton {
		parts = append(parts, "singleton: true")
	}
	if cfg.Released {
		parts = append(parts, "released: true")
	}
	if cfg.ConflictUnit != "" {
		parts = append(parts, "conflictUnit: "+quote(cfg.ConflictUnit))
	}
	if len(cfg.ConflictGroups) > 0 {
		names := slices.Sorted(maps.Keys(cfg.ConflictGroups))
		groups := make([]string, 0, len(names))
		for _, name := range names {
			fields := make([]string, 0, len(cfg.ConflictGroups[name]))
			for _, field := range cfg.ConflictGroups[name] {
				fields = append(fields, quote(field))
			}
			groups = append(groups, fmt.Sprintf("%s: [%s]", name, strings.Join(fields, ", ")))
		}
		parts = append(parts, "conflictGroups: { "+strings.Join(groups, ", ")+" }")
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

// heritageClause renders " extends Base implements A, B" from RawHeritage
// (which preserves type arguments as written), falling back to the resolved
// Extends and Implements names. The user model's traits, which RawHeritage
// leaves out, lead the implements list.
func (e *emitter) heritageClause(def *ir.TypeDef) string {
	extends := def.Extends
	implements := make([]string, 0, len(def.Implements))
	for _, tr := range def.Implements {
		if len(tr.ConfigArgs) > 0 {
			e.failf("type %s: trait config arguments are not statically readable from TypeScript yet", def.Name)
		}
		implements = append(implements, tr.Name)
	}
	if def.RawHeritage != nil {
		if def.RawHeritage.Extends != "" {
			extends = def.RawHeritage.Extends
		}
		if len(def.RawHeritage.Implements) > 0 {
			implements = def.RawHeritage.Implements
		}
	}
	// A behavior the table implements (D103) comes after extends and
	// before the traits.
	implements = append(append(append(e.implementedBehaviors(def), e.implementedBundles(def)...), e.identityTraits(def)...), implements...)
	// Resolved names drive the imports; the raw text is what renders.
	e.recordHeritageImports(def.Extends)
	for _, tr := range def.Implements {
		e.recordHeritageImports(tr.Name)
	}

	var b strings.Builder
	if extends != "" {
		b.WriteString(" extends " + extends)
	}
	if len(implements) > 0 {
		b.WriteString(" implements " + strings.Join(implements, ", "))
	}
	return b.String()
}

// implementedBehaviors renders the behaviors a table implements (D103),
// `Timers<Ticket, { deadlines: { ... } }>`: the behavior's carrier from
// @superschematic/db, the table itself and its config as a type literal,
// which the reader reads back to the same config.
func (e *emitter) implementedBehaviors(def *ir.TypeDef) []string {
	var out []string
	for _, ref := range def.ImplementsBehaviors() {
		owner := fmt.Sprintf("type %s implements %s", def.Name, ref.Name)
		if !identifierPattern.MatchString(ref.Name) {
			e.failf("%s: behavior %s has no carrier in %s, so the use has no TypeScript authoring form", owner, ref.Name, behaviorFieldPackage)
			continue
		}
		carrier := ref.Name
		if e.declares(carrier) {
			alias := carrier + "Behavior"
			for i := 2; e.declares(alias); i++ {
				alias = fmt.Sprintf("%sBehavior%d", carrier, i)
			}
			carrier = e.useAs(behaviorFieldPackage, ref.Name, alias)
		} else {
			e.importSymbol(naming.Active().Specifier(behaviorFieldPackage), carrier)
		}
		config, err := behaviorconfig.Value(ref)
		if err != nil {
			e.failf("%s: config: %v", owner, err)
		}
		out = append(out, fmt.Sprintf("%s<%s, %s>", carrier, e.ident(def.Name, "type"), literalType(config)))
	}
	return out
}

// implementedBundles renders the bundles a table implements (D103, step
// 5), `Reservation<Booking, { resource: "room"; ... }>`: the bundle's alias
// from @superschematic/db, the table itself and its settings as a type
// literal, which the reader reads back to the same settings and parts. A
// bundle that takes no settings, the empty object, is written with {}.
func (e *emitter) implementedBundles(def *ir.TypeDef) []string {
	var out []string
	for _, ref := range def.Bundles {
		owner := fmt.Sprintf("type %s implements the bundle %s", def.Name, ref.Name)
		if !identifierPattern.MatchString(ref.Name) {
			e.failf("%s: the bundle has no alias in %s, so it has no TypeScript authoring form", owner, behaviorFieldPackage)
			continue
		}
		alias := ref.Name
		if e.declares(alias) {
			renamed := alias + "Bundle"
			for i := 2; e.declares(renamed); i++ {
				renamed = fmt.Sprintf("%sBundle%d", alias, i)
			}
			alias = e.useAs(behaviorFieldPackage, ref.Name, renamed)
		} else {
			e.importSymbol(naming.Active().Specifier(behaviorFieldPackage), alias)
		}
		settings := any(map[string]any{})
		if len(ref.Settings) > 0 {
			if err := json.Unmarshal(ref.Settings, &settings); err != nil {
				e.failf("%s: settings: %v", owner, err)
			}
		}
		out = append(out, fmt.Sprintf("%s<%s, %s>", alias, e.ident(def.Name, "type"), literalType(settings)))
	}
	return out
}

// identityTraits renders the core traits a table carries: the user
// model's (D50), User<{ login: "email"; name: "displayName" }> and
// UserRole, IdempotencyKeys (D140), and Mergeable (D147).
func (e *emitter) identityTraits(def *ir.TypeDef) []string {
	var out []string
	if user := def.User; user != nil {
		members := []string{"login: " + quote(user.Login)}
		if user.Name != "" {
			members = append(members, "name: "+quote(user.Name))
		}
		if user.Guest != "" {
			members = append(members, "guest: "+quote(user.Guest))
		}
		for _, o := range []struct {
			key    string
			naming *ir.IdentityTableNaming
		}{
			{"session", user.Session}, {"credential", user.Credential}, {"apiKey", user.APIKey},
			{"oauthClient", user.OAuthClient}, {"oauthGrant", user.OAuthGrant},
			{"oauthCode", user.OAuthCode}, {"oauthToken", user.OAuthToken},
			{"externalIdentity", user.ExternalIdentity},
		} {
			if lit := identityTableNamingLiteral(o.naming); lit != "" {
				members = append(members, o.key+": "+lit)
			}
		}
		out = append(out, fmt.Sprintf("%s<{ %s }>", e.useCoreTrait("User"), strings.Join(members, "; ")))
	}
	if role := def.UserRole; role != nil {
		var members []string
		if role.Review != nil {
			members = append(members, "review: { permission: "+quote(role.Review.Permission)+" }")
		}
		if g := identityTableNamingLiteral(role.Grant); g != "" {
			members = append(members, "grant: "+g)
		}
		if p := identityTableNamingLiteral(role.Proposal); p != "" {
			members = append(members, "proposal: "+p)
		}
		if len(members) > 0 {
			out = append(out, fmt.Sprintf("%s<{ %s }>", e.useCoreTrait("UserRole"), strings.Join(members, "; ")))
		} else {
			out = append(out, e.useCoreTrait("UserRole"))
		}
	}
	if def.IdempotencyKeys != nil {
		out = append(out, e.useCoreTrait(ir.IdempotencyKeysTraitName))
	}
	if def.Mergeable {
		out = append(out, e.useCoreTrait("Mergeable"))
	}
	return out
}

// identityTableNamingLiteral renders { table: "..."; columns: { ... } } for
// User / UserRole table naming overrides (#661), or "" when empty.
func identityTableNamingLiteral(n *ir.IdentityTableNaming) string {
	if n == nil || (n.Table == "" && len(n.Columns) == 0) {
		return ""
	}
	var parts []string
	if n.Table != "" {
		parts = append(parts, "table: "+quote(n.Table))
	}
	if len(n.Columns) > 0 {
		keys := slices.Sorted(maps.Keys(n.Columns))
		var cols []string
		for _, k := range keys {
			cols = append(cols, k+": "+quote(n.Columns[k]))
		}
		parts = append(parts, "columns: { "+strings.Join(cols, "; ")+" }")
	}
	return "{ " + strings.Join(parts, "; ") + " }"
}

// useCoreTrait records the import of a user model trait and returns the
// name the file refers to it by: the trait's own, or an alias when the
// service declares a definition of that name, as a table named User does.
// The reader knows the trait by its import, so an alias reads the same.
func (e *emitter) useCoreTrait(symbol string) string {
	if !e.declares(symbol) {
		return e.use(symbol)
	}
	alias := symbol + "Trait"
	for i := 2; e.declares(alias); i++ {
		alias = fmt.Sprintf("%sTrait%d", symbol, i)
	}
	return e.useAs(symbolPackages[symbol], symbol, alias)
}

// declares reports whether the document or a sibling file of the service
// declares a definition of the given name.
func (e *emitter) declares(name string) bool {
	_, inDoc := e.doc.Types[name]
	_, isEnum := e.doc.Enums[name]
	_, isUnion := e.doc.Unions[name]
	_, inService := e.ctx.DefLocations[name]
	return inDoc || isEnum || isUnion || inService
}

// recordHeritageImports records the relative import a heritage target
// declared in a sibling file needs.
func (e *emitter) recordHeritageImports(name string) {
	if name == "" {
		return
	}
	if _, local := e.doc.Types[name]; local {
		return
	}
	if base, ok := e.ctx.DefLocations[name]; ok && base != e.ctx.Base {
		e.importRelative(relativeModule(e.ctx.Base, base), name)
	}
}

// emitSourceDecorator renders @source(Target), importing the target when it
// lives in another service.
func (e *emitter) emitSourceDecorator(def *ir.TypeDef) {
	target := def.Source.Target
	if local, ok := e.localSourceTarget(target); ok {
		e.recordHeritageImports(local)
		fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("source"), local)
		return
	}
	i := strings.LastIndex(target, ".")
	service, name := target[:i], target[i+1:]
	for _, imp := range e.doc.Imports {
		if serviceNameForPackage(imp.Package) == service {
			e.importSymbol(imp.Package, name)
			fmt.Fprintf(&e.body, "@%s(%s)\n", e.use("source"), name)
			return
		}
	}
	e.failf("type %s: @source target %q is not covered by the document's imports", def.Name, target)
}

// fieldDecorators returns the rendered decorator names for a struct field.
// JsonField, Secret, AutoGenerate, and the relation forms render as type
// wrappers instead.
func (e *emitter) fieldDecorators(fd *ir.FieldDef, owner string) []string {
	var out []string
	if fd.Title != "" {
		out = append(out, e.useAs("@superschematic/schema", "docs", "schemaDocs")+fmt.Sprintf("({ title: %s })", quote(fd.Title)))
	}
	if fd.Purpose != "" {
		out = append(out, e.use("purpose")+fmt.Sprintf("(%s)", quote(fd.Purpose)))
	}
	if fd.Icon != "" {
		out = append(out, e.useAs("@superschematic/schema", "icon", "schemaIcon")+fmt.Sprintf("(%s)", quote(fd.Icon)))
	}
	if members := fieldDisplayMembers(fd.Display); members != "" {
		out = append(out, e.use("display")+"({ "+members+" })")
	}
	if fd.Key {
		out = append(out, e.use("key"))
	}
	if fd.Unique {
		out = append(out, e.use("unique"))
	}
	if fd.SearchField {
		out = append(out, e.use("searchField"))
	}
	if fd.BlindIndex {
		out = append(out, e.use("blindIndex"))
	}
	if fd.UIHidden {
		out = append(out, e.use("uiHidden"))
	}
	if fd.UIControl != "" {
		out = append(out, e.use("uiControl")+fmt.Sprintf("(%s)", quote(fd.UIControl)))
	}
	if fd.Virtual {
		out = append(out, e.use("virtual"))
	}
	if fd.Decrypted {
		// Reveal is its own permission when the field names one (D156).
		if fd.RevealPermission != "" {
			out = append(out, e.use("decrypted")+"({ permission: "+quote(fd.RevealPermission)+" })")
		} else {
			out = append(out, e.use("decrypted"))
		}
	}
	if fd.Computed != "" {
		out = append(out, e.use("computed")+fmt.Sprintf("(%s)", quote(fd.Computed)))
	}
	if fd.SQLName != "" {
		out = append(out, e.use("column")+fmt.Sprintf("(%s)", quote(fd.SQLName)))
	}
	if fd.SourceMustProject {
		out = append(out, e.use("sourceMustProject"))
	}
	if fd.Halfvec {
		out = append(out, e.use("halfvec"))
	}
	if fd.TemporalFormat != "" {
		out = append(out, e.use("temporalFormat")+fmt.Sprintf("(%s)", quote(fd.TemporalFormat)))
	}
	if fd.WriteNull {
		out = append(out, e.use("writeNull"))
	}
	if fd.OmitEmpty {
		out = append(out, e.use("omitEmpty"))
	}
	if fd.OrderedKeys {
		out = append(out, e.use("orderedKeys"))
	}
	if fd.ConflictUnit != "" {
		out = append(out, e.use("conflictUnit")+fmt.Sprintf("(%s)", quote(fd.ConflictUnit)))
	}
	out = append(out, e.extensionDecorators(fd.Extensions, registry.TargetField, owner)...)
	return out
}

// fieldDisplayMembers is a field's @display argument's members (D48,
// amended), in the IR's order: multiline, then currency, a code or
// { field }; empty for a display that declares neither.
func fieldDisplayMembers(display *ir.FieldDisplay) string {
	if display == nil {
		return ""
	}
	var members []string
	if display.Multiline != nil {
		members = append(members, fmt.Sprintf("multiline: %t", *display.Multiline))
	}
	if c := display.Currency; c != nil {
		if c.Code != "" {
			members = append(members, "currency: "+quote(c.Code))
		} else {
			members = append(members, "currency: { field: "+quote(c.Field)+" }")
		}
	}
	return strings.Join(members, ", ")
}

// checkStructField rejects FieldDef metadata that has no authoring form on a
// data-class property.
func (e *emitter) checkStructField(fd *ir.FieldDef, owner string) {
	rest := *fd
	rest.Name = ""
	rest.Comment = ""
	rest.TypeRef = ir.TypeRef{}
	rest.Required = false
	rest.Title, rest.Purpose, rest.Icon = "", "", ""
	if fieldDisplayMembers(rest.Display) != "" {
		rest.Display = nil
	}
	rest.Default = nil
	rest.ValidateMin, rest.ValidateMax = nil, nil
	rest.ValidateUploadMaxBytes = nil
	rest.FileUpload = nil
	rest.RichText = nil
	rest.ValidateMinLength, rest.ValidateMaxLength = nil, nil
	rest.ValidateListMin, rest.ValidateListMax = nil, nil
	rest.ValidatePattern = ""
	rest.ValidatePrecision, rest.ValidateScale, rest.ValidateDimensions = nil, nil, nil
	rest.Key, rest.Unique, rest.AutoGenerated, rest.UUIDVersion = false, false, false, 0
	rest.SearchField, rest.JsonField, rest.Secret, rest.Runtime = false, false, false, false
	rest.RequiredNull = false
	rest.UIHidden, rest.Virtual, rest.Encrypted = false, false, false
	rest.EncryptedAtRest, rest.BlindIndex, rest.Decrypted, rest.SQLName = false, false, false, ""
	if fd.Decrypted {
		rest.RevealPermission = ""
	}
	rest.Computed = ""
	rest.UIControl = ""
	rest.SourceMustProject = false
	rest.Halfvec = false
	rest.TemporalFormat = ""
	rest.WriteNull, rest.OmitEmpty, rest.OrderedKeys = false, false, false
	rest.ConflictUnit = ""
	rest.Relation = nil
	rest.References = nil
	rest.HasMany, rest.ManyToMany = false, false
	rest.Extensions = nil
	if !isZeroField(&rest) {
		e.failf("%s: carries metadata with no TypeScript authoring form on a data field", owner)
	}
}

// isZeroField reports whether a FieldDef has been fully cleared.
func isZeroField(fd *ir.FieldDef) bool {
	return reflect.DeepEqual(fd, &ir.FieldDef{})
}

// rawSQLArgs renders @rawSql's options object, its SQL as template literals
// when they span lines (D83).
func rawSQLArgs(raw ir.RawSQLDef) string {
	sql := func(s string) string {
		if strings.Contains(s, "\n") && !strings.ContainsAny(s, "`\\") && !strings.Contains(s, "${") {
			return "`" + s + "`"
		}
		return quote(s)
	}
	parts := []string{"id: " + quote(raw.ID), "up: " + sql(raw.Up)}
	if raw.Down != "" {
		parts = append(parts, "down: "+sql(raw.Down))
	}
	if raw.After != "" {
		parts = append(parts, "after: "+quote(raw.After))
	}
	if len(raw.Dialects) > 0 {
		dialects := make([]string, len(raw.Dialects))
		for i, d := range raw.Dialects {
			dialects[i] = quote(d)
		}
		parts = append(parts, "dialects: ["+strings.Join(dialects, ", ")+"]")
	}
	if len(raw.Reads) > 0 {
		reads := make([]string, len(raw.Reads))
		for i, r := range raw.Reads {
			reads[i] = quote(r)
		}
		parts = append(parts, "reads: ["+strings.Join(reads, ", ")+"]")
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

// emitVariant renders a variant union (D149) as the alias the reader reads
// it from: `export type StepResult = Variant<"kind", { verify:
// VerifyResult; review: ReviewResult }>`, its arms in the union's types'
// order, so the members read back in the same order.
func (e *emitter) emitVariant(def *ir.UnionDef) {
	if def.Description != "" {
		e.failf("union %s: descriptions have no TypeScript authoring form", def.Name)
	}
	var arms []string
	for _, arm := range def.ArmList() {
		key := arm.Value
		if !identifierRe.MatchString(key) {
			key = quote(key)
		}
		arms = append(arms, key+": "+e.ident(arm.Type, "union member"))
	}
	e.body.WriteString("\n")
	e.comment("", def.Comment)
	fmt.Fprintf(&e.body, "export type %s = %s<%s, { %s }>;\n", e.ident(def.Name, "union"), e.use("Variant"), quote(def.By), strings.Join(arms, "; "))
}
