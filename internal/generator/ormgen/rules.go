package ormgen

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/parable-work/superschematic/internal/generator/behaviorlayout"
	"github.com/parable-work/superschematic/internal/generator/behaviortypes"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// The behaviors of a table that composes them as a table, in the Go ORM
// (D103): a DB type that writes `status: Workflow<{ ... }>` or `implements
// Timers<Ticket, { ... }>` stays a table, and the fields the behavior owns
// are columns of it that its row holds and the inputs of its create, update
// and upsert leave out. rules.go embeds the database's layout document
// (behaviorlayout.Of), which the rules Go module's adapter
// (naming.RulesGoModule) reads to run the behaviors' core inside the
// repository's transaction, and each use's operations hang under a method
// of the table's repository named for the use's member, its field or the
// behavior (db.Order.Status().Transition(ctx, id, params),
// db.Ticket.Timers().FireTimer(ctx, id, params)). A use's sub-tables get no
// repository, a table whose behaviors arm deadlines gets RunDeadline, and
// a table whose writes behaviors hear gets RunChange, which its behavior
// worker's handlers call. Nothing here names a behavior:
// the operations, their parameters and results, the owned fields and the
// sub-tables come from each behavior's declaration, narrowed by its config
// where behaviortypes narrows one.

// Rules is what the ORM writes of the schema's tables whose fields are
// behaviors (D103).
type Rules struct {
	// LayoutJSON is behaviorlayout.Of's document, json.MarshalIndent with
	// two spaces, which rules.go embeds.
	LayoutJSON string
	// Preconditions is a schema one of whose tables' uses has a behavior
	// that takes a command's preconditions, a preconditionSchema in its
	// declaration (D16, D104): rules.go then holds WithPreconditions, and
	// every command a repository of a table that composes behaviors runs
	// through the core presents what it names.
	Preconditions bool
	// CreateBehaviors is a schema one of whose tables' uses has a behavior
	// that takes create parameters (#729): rules.go then holds
	// CreateOptions, which that table's CreateOne takes.
	CreateBehaviors bool
	// Views is a schema one of whose tables' uses has fields each reader
	// reads its own of (#713): rules.go then holds viewOf, which each
	// use's View reads the core's answer through.
	Views bool
	// TenantTables lists the SQL table names of every @tenantScoped table,
	// behavior sub-table, shared table, and queue in the schema (#923) so
	// rules.go wraps the Postgres/SQLite rules store with tenant scoping.
	TenantTables []string
	// Signals is a schema one of whose tables' uses has a behavior that
	// declares signals (registry.EmitsSignals, D77's primitive 2): rules.go
	// then holds OnBehaviorSignals, and each transaction the package begins
	// holds the signals its commands send and reports them once it commits
	// (#1169), as the TypeScript repositories' onBehaviorSignals does.
	Signals bool
}

// BehaviorSignals reports whether the package reports the signals its
// behaviors send (Rules.Signals, #1169).
func (o *ORMOutput) BehaviorSignals() bool {
	return o.Rules != nil && o.Rules.Signals
}

// RepositoryCreateBehavior is a use whose behavior takes create parameters
// (#729): its id, the member a create's Behaviors name it by, and the
// struct of its parameters (FilingRecurrenceCreateParams).
type RepositoryCreateBehavior struct {
	ID     string
	Member string
	Params string
}

// RepositoryUse is a use of a behavior on a table, as the repository
// writes its operations: under a method named for its member, which
// returns a value of an interface of its own (OrderStatusOperations,
// TicketTimersOperations).
type RepositoryUse struct {
	// ID is the use's id, its anchor field's name (status) or the
	// behavior's for an implements use (Timers), and Behavior its
	// registered name (Workflow). Member is the name its operations sit
	// under (status, timers).
	ID       string
	Behavior string
	Member   string
	// GoName is the repository's method its operations hang under, the
	// use's member in Pascal case (Status, Timers).
	GoName string
	// Interface is the operations' interface (OrderStatusOperations), Value
	// the repository's implementation of it (orderStatusOperations) and
	// NoOp the no-op repository's (noOpOrderStatusOperations). Doc is the
	// interface's doc comment.
	Interface string
	Value     string
	NoOp      string
	Doc       string
	// Enums and Structs are the Go types the use's operations name, in the
	// order they are first named: its narrowing's aliases, and each
	// operation's parameters and result and the objects they hold.
	Enums   []GoEnum
	Structs []GoStruct
	// Operations are the use's operations on a row and on the table as a
	// whole (D104), in the declaration's order.
	Operations []RepositoryOperation
	// View are the fields the core's read computes (Comments' unread, each
	// reader's own; Rollups' values; Dependencies' blocked), which the
	// interface's View reads through the core as the caller (the core's
	// read, #713, #812); none for a use whose behavior declares none.
	View []string
	// Precondition is the struct the use's entry of a command's
	// preconditions is (<Type><Member>Precondition, D104), one of Structs,
	// typed from its behavior's preconditionSchema; "" for a use whose
	// behavior takes none.
	Precondition string
}

// RepositoryOperation is one operation of a use as the repository writes
// it: a method of the use's interface that runs it through the core.
type RepositoryOperation struct {
	// Name is the operation's declared name (transition), GoName the
	// method's (Transition) and Doc its declaration's description.
	Name   string
	GoName string
	Doc    string
	// Params is the Go type of its parameters, and Result of its result:
	// a struct the use declares, a type its narrowing names, a Go builtin,
	// or json.RawMessage for a schema with no Go type.
	Params string
	Result string
	// ResultIsStruct is a result the method returns a pointer to.
	ResultIsStruct bool
	// Table is an operation of the table as a whole (D104), a declaration's
	// scope schema: its method takes no key, and runs as a command without
	// a row (rules.RunTableOperation).
	Table bool
	// NeedsWrite is an operation whose caller must be able to write its row
	// (D156, D180), on a held table: one that writes, but for one that asks
	// only to read it (#1360). A caller of any other reaches the row to read.
	NeedsWrite bool
	// Creates is an operation that makes rows of the table (#1360, Tree's
	// copy): on a held table its caller's grants must reach each, as they
	// must a row CreateOne makes.
	Creates bool
	// Level is, on a table whose @audience lists levels (#1324), the level
	// the operation's caller needs on the row; "" on any other table, where
	// NeedsWrite says it.
	Level string
	// AnswersRow is, of an operation of the table as a whole, the member of
	// its answer that names one of the table's rows (Aliased's resolve's
	// row, registry.TableOperationRow), which a database whose reads keep
	// to the caller answers null to a caller who may not read the row
	// (D156); "" for any other.
	AnswersRow string
	// TellsMentions is an operation that writes a document of a table with
	// @mentions (#1348): its answer names the people it added whom the row is
	// closed to (MentionsUnread), which the repository reads after it.
	TellsMentions bool
}

// MethodDoc is the doc comment of the operation's method: its
// declaration's description after its name, or a sentence that names the
// operation when the declaration gives none.
// ViewDoc is the doc comment of the use's View.
func (u RepositoryUse) ViewDoc() string {
	return fmt.Sprintf("View reads the row id names through the behaviors' core as the caller WithBehaviorCaller names (the core's read, #713, #812), in a transaction, and returns the fields %s computes at the read, by name (%s), each as its JSON: a count leaves out the rows the caller does not see. It writes nothing, and returns ErrNotFound when no live row holds id, or the row is one the caller does not see (D156), as GetOne's is.", u.Member, strings.Join(u.View, ", "))
}

func (o RepositoryOperation) MethodDoc() string {
	doc := strings.Join(strings.Fields(o.Doc), " ")
	switch {
	case doc != "":
		return o.GoName + " " + lowerFirstWord(doc)
	case o.Table:
		return fmt.Sprintf("%s runs the operation %s on the table as a whole.", o.GoName, o.Name)
	}
	return fmt.Sprintf("%s runs the operation %s on the row id names.", o.GoName, o.Name)
}

// ResultReturn is the operation's result as its method returns it: a
// pointer to a struct, any other type as it is.
func (o RepositoryOperation) ResultReturn() string {
	if o.ResultIsStruct {
		return "*" + o.Result
	}
	return o.Result
}

// tellsMentions reports whether operation, of a use of behavior on td, writes
// the documents of a table that tells the people they mention (#1348).
func tellsMentions(td *ir.TypeDef, behavior, operation string) bool {
	return td != nil && td.Mentions != nil && behavior == "Collaborative" && (operation == "applyUpdate" || operation == "editDocument")
}

// mentionsUnreadMember is what the result of such an operation has beside
// what its behavior declares.
var mentionsUnreadMember = GoStructMember{
	Name: "MentionsUnread", JSON: "mentionsUnread", Type: "[]string", OmitZero: true,
	Doc: "MentionsUnread are the ids of the people the edit added to those the row's documents mention, who may not read the row and are told nothing: sharing the row with them is the writer's to do. Absent when the edit added nobody, and empty when each of them reads it.",
}

// GoEnum is a named Go type of strings: an alias a narrowing names, such
// as a Workflow's states, with a constant per value.
type GoEnum struct {
	Name    string
	Doc     string
	Members []GoEnumMember
}

// GoEnumMember is one value of a GoEnum and its constant's name,
// <Enum><behaviortypes.MemberName(value)>, as typegen names a behavior's
// enum values.
type GoEnumMember struct {
	Const string
	Value string
}

// GoStruct is a named Go struct an operation's parameters or result is.
type GoStruct struct {
	Name    string
	Doc     string
	Members []GoStructMember
}

// GoStructMember is one member of a GoStruct: its Go name, its JSON key,
// its Go type, its description, whether the JSON may leave it out, and
// whether it uses omitzero (for rules.Optional[T] optional nullable params).
type GoStructMember struct {
	Name     string
	JSON     string
	Type     string
	Doc      string
	Optional bool
	OmitZero bool
}

// Tag is the member's struct tag.
func (m GoStructMember) Tag() string {
	if m.OmitZero {
		return fmt.Sprintf("`json:%q`", m.JSON+",omitzero")
	}
	if m.Optional {
		return fmt.Sprintf("`json:%q`", m.JSON+",omitempty")
	}
	return fmt.Sprintf("`json:%q`", m.JSON)
}

// RepositoryOwnedField is a field a behavior owns on a table (D103), as an
// upsert fills its row's member from what the core's create gives it.
type RepositoryOwnedField struct {
	// Use is the use's id, Behavior its behavior and Name the field's
	// declared name, by which the core names it in a row's owned fields
	// (enteredAt).
	Use      string
	Behavior string
	Name     string
	// Field is the field's IR name (statusEnteredAt), Member its member of
	// types.<Type> (StatusEnteredAt) and GoType its Go type without the
	// pointer a nullable one adds.
	Field  string
	Member string
	GoType string
	// DateTime is a field the core holds as epoch milliseconds, and
	// Pointer a member that is a pointer.
	DateTime bool
	Pointer  bool
}

// CoreOwnColumn is an own column of a table the core reads and writes, as
// the repository writes the core's value of it: Field is its name in the
// layout, which a create's own fields and an update's patch name it by.
type CoreOwnColumn struct {
	Field string
	// Column is the repository's field of it, nil for a to-one relation,
	// Relationship that relation's.
	Column       *Field
	Relationship *Relationship
	// Given is a value a create gives (D147: Aliased's name), which a
	// create's own fields name and no update's patch does.
	Given bool
}

// CoreValue is the core's value of the column's field held at expr, a Go
// expression of its member's value without the pointer a nullable one
// adds: a date-time as epoch milliseconds, any other value as
// encoding/json writes it.
func (c CoreOwnColumn) CoreValue(expr string) string {
	if c.Column != nil && c.Column.IsDateTimeScalar {
		return "time.Time(" + expr + ").UnixMilli()"
	}
	return expr
}

// Present is the condition under which variable's member holds the
// column's field, variable a *types.<Type>, as createColumns writes it: a
// member that is nil when unset is present when it is not, a
// Default<T, "now"> one when it is not zero, and an optional member that is
// no pointer (an optional string's) when it is not its zero value, which
// the insert leaves NULL, so the core reads no value of it either (D104:
// what StateRules requires of a create is what the row then holds); "" for
// a member always present. A to-one relation is the template's.
func (c CoreOwnColumn) Present(variable string) string {
	if c.Column == nil {
		return ""
	}
	f := c.Column
	member := variable + "." + codegen.ToPascalCase(f.Name)
	switch {
	case f.GoPointer() || f.IsArray || f.IsMap || f.OptionalNilCheck:
		return member + " != nil"
	case f.DefaultsToNow && f.IsDateTimeScalar:
		return "!time.Time(" + member + ").IsZero()"
	case !f.IsRequired || f.IsAutoGenerated || f.DefaultsToNow:
		return "!reflect.ValueOf(" + member + ").IsZero()"
	}
	return ""
}

// CoreOwnDefaults reports whether one of the repository's own columns the
// core reads takes a default when its member is "" (CoreOwnColumn's
// EnumDefault), which coreOwn hands the core.
func (r Repository) CoreOwnDefaults() bool {
	for _, c := range r.CoreOwn {
		if c.EnumDefault() != "" {
			return true
		}
	}
	return false
}

// CoreIDListColumns returns the mutable ID-list own columns in the behaviors'
// layout, which coreListOps translates into rules.ListOp entries (#814).
func (r Repository) CoreIDListColumns() []CoreOwnColumn {
	var out []CoreOwnColumn
	for _, c := range r.CoreOwn {
		if !c.Given && c.Column != nil && c.Column.IsIDList {
			out = append(out, c)
		}
	}
	return out
}

// HasCoreIDLists reports whether the behavior-composed repository has any
// mutable ID-list own columns in the behaviors' layout (#814).
func (r Repository) HasCoreIDLists() bool {
	return len(r.CoreIDListColumns()) > 0
}

// EnumDefault is the default the core is handed for the column's field
// when variable's member holds "", as createColumns binds it
// (Field.EnumDefault): an enum's, or an @audience table's audience or
// agent access (D156); "" for a column with none, and a to-one relation.
func (c CoreOwnColumn) EnumDefault() string {
	if c.Column == nil {
		return ""
	}
	return c.Column.EnumDefault
}

// Value is the core's value of the column's field in variable, a
// *types.<Type> whose member holds it (Present): read through the pointer
// a nullable member is.
func (c CoreOwnColumn) Value(variable string) string {
	f := c.Column
	member := variable + "." + codegen.ToPascalCase(f.Name)
	if f.GoPointer() && !f.IsArray && !f.IsMap {
		member = "*" + member
	}
	return c.CoreValue(member)
}

// FieldAt is a field with the variable whose member holds it, which a
// template that writes the field's value reads it from.
type FieldAt struct {
	Field  Field
	Var    string
	Update bool
}

// At is the field held by variable's member.
func (f Field) At(variable string) FieldAt {
	return FieldAt{Field: f, Var: variable}
}

// UpdateMember reads the replacement on an update, where each assigned
// value is held by a pointer regardless of the column's nullability.
func (f Field) UpdateMember() FieldAt {
	return FieldAt{Field: f, Var: "update", Update: true}
}

// Member is the Go expression of the field's member of the variable.
func (a FieldAt) Member() string {
	return a.Var + "." + codegen.ToPascalCase(a.Field.Name)
}

// MemberGoType is the Go type typegen gives the field's member of
// types.<Type>: ValueGoType, behind a pointer when the member is one.
func (f Field) MemberGoType() string {
	value := f.ValueGoType()
	if f.GoPointer() && !f.IsArray && !f.IsMap {
		return "*" + value
	}
	return value
}

// MemberGoType is the Go type typegen gives a to-one relationship's member
// of types.<Type>: its target, behind a pointer when it is optional.
func (r Relationship) MemberGoType() string {
	if r.IsRequired {
		return "types." + r.TargetType
	}
	return "*types." + r.TargetType
}

// CreateRelationships are the to-one relationships <Type>Create holds,
// whose keys a create writes.
func (r Repository) CreateRelationships() []Relationship {
	var out []Relationship
	for _, rel := range r.Relationships {
		if !rel.IsArray {
			out = append(out, rel)
		}
	}
	return out
}

// CreateInput is the input of the repository's creates and upserts: the
// row itself, or <Type>Create for a table whose fields are behaviors
// (D103).
func (r Repository) CreateInput() string {
	if r.HasBehaviors {
		return r.TypeName + "Create"
	}
	return "types." + r.TypeName
}

// HasIfVersion reports whether the repository has UpdateOneIfVersion and
// DeleteOneIfVersion: any table with a _version column, including tables
// that compose behaviors (whose fenced writes route through rules.Execute
// with ExpectedVersion).
func (r Repository) HasIfVersion() bool {
	return r.HasVersion
}

// declaredDefault is a field's @default as the schema writes it, or "".
func declaredDefault(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// UpsertDefault is the Go expression, of the field's value type, of its
// @default, which UpsertMany's update of the row a key holds sets a field
// the input leaves unset to, as the insert leaves the column to it (D104):
// a boolean's, a number's, a string's or an enum member's. It is "" for a
// field with none, or with one no literal gives (now, a list's, a JSON
// value's, a UUID's or a time's), which that update leaves as the row
// holds it.
func (f Field) UpsertDefault() string {
	if !f.HasDefault || f.IsArray || f.IsMap || f.IsUnion || f.IsJSONField || f.DefaultsToNow || codegen.IsDefaultNow(f.IRType, &f.DeclaredDefault) {
		return ""
	}
	raw := strings.TrimSpace(f.DeclaredDefault)
	value := f.ValueGoType()
	switch {
	case f.IsEnum:
		return fmt.Sprintf("%s(%q)", value, f.DeclaredDefault)
	case f.IsBoolLike:
		if raw == "true" || raw == "false" {
			return value + "(" + raw + ")"
		}
	case f.IsDecimal:
		return fmt.Sprintf("%s(%q)", value, raw)
	case f.IsInterval:
		if d, err := time.ParseDuration(raw); err == nil {
			return fmt.Sprintf("%s(%d)", value, int64(d))
		}
	case f.IsIntLike && !f.IsDecimal:
		if _, err := strconv.ParseInt(raw, 10, 64); err == nil {
			return value + "(" + raw + ")"
		}
	case f.IsFloatLike && !f.IsDecimal:
		if _, err := strconv.ParseFloat(raw, 64); err == nil {
			return value + "(" + raw + ")"
		}
	case f.IsStringLike && !f.IsUUIDLike && !f.IsDateTimeLike && !f.IsDateLike:
		return fmt.Sprintf("%s(%q)", value, f.DeclaredDefault)
	}
	return ""
}

// IsDefaultedRequired reports whether f is a required non-pointer field with a
// literal schema Default<T, V> (other than "now"), where Go's zero value cannot
// distinguish an unset field from an explicit zero value (false, 0, "").
func (f Field) IsDefaultedRequired() bool {
	return f.IsRequired && !f.IsPrimaryKey && !f.IsAuditField && !f.IsInternalMetadata &&
		!f.IsAutoGenerated && !f.DefaultsToNow && !f.GoPointer() && f.UpsertDefault() != ""
}

// HasRequiredDefaults reports whether a non-behavior, writable repository has
// at least one required field with a literal schema Default<T, V>, warranting
// a pointer-bearing <Type>CreateInput helper (D79).
func (r Repository) HasRequiredDefaults() bool {
	if r.HasBehaviors || r.Released {
		return false
	}
	for _, f := range r.Fields {
		if f.IsDefaultedRequired() {
			return true
		}
	}
	return false
}

// HasBehaviorCreateDefaults reports whether a behavior-composed repository has
// at least one non-owned create field with a literal schema Default<T, V>,
// warranting a New<Type>Create() constructor (D79).
func (r Repository) HasBehaviorCreateDefaults() bool {
	if !r.HasBehaviors || r.Released {
		return false
	}
	for _, f := range r.Fields {
		if (!f.IsOwned || f.IsGivenAtCreate) && f.IsDefaultedRequired() {
			return true
		}
	}
	return false
}

// UpsertsThroughCore reports whether the repository's upserts update the
// row a key holds through the behaviors' core (D104): a table that
// composes behaviors and has upserts (not NoUpsert). When the upsert's
// update sets a field, its statement locks that row and writes nothing of
// it, and the core's update, as UpdateOne runs it, sets the fields the
// upsert's update sets, so each use's guards hold it.
func (r Repository) UpsertsThroughCore() bool {
	return r.HasBehaviors && !r.NoUpsert
}

// FieldColumn is the column of the field named name, unquoted, or "" when
// the table has no such field.
func (r Repository) FieldColumn(name string) string {
	for _, f := range r.Fields {
		if f.Name == name {
			return f.DBName
		}
	}
	return ""
}

// HasField reports whether the table has the field named name.
func (r Repository) HasField(name string) bool {
	return r.FieldColumn(name) != ""
}

// WireKey is the key the core names the row id holds by, id a Go
// expression of the primary key's type: a UUID's base62 text, any other
// key's text.
func (r Repository) WireKey(id string) string {
	if r.PrimaryKeyIsUUID {
		return id + ".String()"
	}
	return "fmt.Sprint(" + id + ")"
}

// AnswersRows reports whether one of the table's operations of the table
// as a whole answers one of its rows (RepositoryOperation.AnswersRow): in
// a database whose reads keep to the caller (D156), the repository keeps
// such an answer to the caller (keepAnsweredRow).
func (r Repository) AnswersRows() bool {
	for _, use := range r.Uses {
		for _, op := range use.Operations {
			if op.AnswersRow != "" {
				return true
			}
		}
	}
	return false
}

// KeyParse is the function that reads a UUID key from its wire form,
// types.Parse<Scalar>, for a table whose key is a UUID.
func (r Repository) KeyParse() string {
	return "types.Parse" + strings.TrimPrefix(r.PrimaryKeyType, "types.")
}

// PrimaryKey is the repository's primary key field.
func (r Repository) PrimaryKey() Field {
	for _, f := range r.Fields {
		if f.IsPrimaryKey {
			return f
		}
	}
	return Field{}
}

// HasStateFilters reports whether any repository has a field-anchored
// Workflow state column narrowed to its enum (D104), so query.go emits
// StateFilter[T ~string].
func (o *ORMOutput) HasStateFilters() bool {
	return slices.ContainsFunc(o.Repositories, func(r Repository) bool { return len(r.StateEnums) > 0 })
}

// HasDeadlines reports whether a table's behaviors arm deadlines, whose
// repository's RunDeadline interfaces.go declares with the rules module's
// types (D103).
func (o *ORMOutput) HasDeadlines() bool {
	return slices.ContainsFunc(o.Repositories, func(r Repository) bool { return r.DeadlineQueue != "" })
}

// HasChanges reports whether a table's writes are heard through its
// change queue, whose repository's RunChange runs a message of it (D103).
func (o *ORMOutput) HasChanges() bool {
	return slices.ContainsFunc(o.Repositories, func(r Repository) bool { return r.ChangeQueue != "" })
}

// HasEvents reports whether a table's behaviors emit events, its event
// queue's messages, whose repository's RunEvent spends one a worker claimed
// in the transaction its handler runs in (D104).
func (o *ORMOutput) HasEvents() bool {
	return slices.ContainsFunc(o.Repositories, func(r Repository) bool { return r.EventQueue != "" })
}

// HasBehaviorQueues reports whether a table has a behavior queue, a
// deadline queue, a change queue or an event queue, whose repository's
// RunDeadline, RunChange or RunEvent interfaces.go declares with the rules
// module's types (D103, D104).
func (o *ORMOutput) HasBehaviorQueues() bool {
	return slices.ContainsFunc(o.Repositories, func(r Repository) bool {
		return r.DeadlineQueue != "" || r.ChangeQueue != "" || r.EventQueue != ""
	})
}

// OperationsUseRawJSON reports whether an operation of a use of any
// table's takes or returns json.RawMessage, or a use has a View, which
// returns its fields as json.RawMessage: what interfaces.go's no-op
// operations name.
func (o *ORMOutput) OperationsUseRawJSON() bool {
	for _, repo := range o.Repositories {
		for _, use := range repo.Uses {
			if len(use.View) > 0 {
				return true
			}
			for _, op := range use.Operations {
				if strings.Contains(op.Params, "json.RawMessage") || strings.Contains(op.ResultReturn(), "json.RawMessage") {
					return true
				}
			}
		}
	}
	return false
}

// RulesExample is a call of the first operation of the first use of the
// first table whose fields are behaviors, as the README shows one:
// db.Order.Status().Transition(ctx, id, params).
func (o *ORMOutput) RulesExample() string {
	for _, repo := range o.Repositories {
		for _, use := range repo.Uses {
			for _, op := range use.Operations {
				if op.Table {
					continue
				}
				return fmt.Sprintf("db.%s.%s().%s(ctx, id, params)", repo.TypeName, use.GoName, op.GoName)
			}
		}
	}
	return ""
}

// RulesPreconditionExample is the preconditions of the first use whose
// behavior takes one, as the README and WithPreconditions' doc show them:
// rules.Preconditions{"Lease": JobLeasePrecondition{...}}; "" for a schema
// with none.
func (o *ORMOutput) RulesPreconditionExample() string {
	for _, repo := range o.Repositories {
		for _, use := range repo.Uses {
			if use.Precondition != "" {
				return fmt.Sprintf("rules.Preconditions{%q: %s{...}}", use.ID, use.Precondition)
			}
		}
	}
	return ""
}

// repositoryMethods are the exported methods a repository holds itself,
// which a use's method may not take; ListAsOfBy* is checked by its prefix.
var repositoryMethods = []string{
	"GetOne", "GetManyByIDs", "FindOne", "FindMany", "FindPage",
	"CreateOne", "CreateMany", "UpsertOne", "UpsertOneResult", "UpsertMany",
	"UpdateOne", "UpdateOneIfVersion", "UpdateMany", "DeleteOne", "DeleteOneIfVersion",
	"DeleteMany", "HardDeleteOne", "Restore", "RestoreIfVersion", "MergeInto", "GetVersion", "ListVersions", "GetAsOf",
	"PruneHistory", "PruneHistoryFunctionName", "Nearest", "Reencrypt", "RunDeadline", "RunChange", "RunEvent",
}

// repositoryTypeSuffixes are the suffixes of the names the ORM declares for
// each table, after its type's name; repositoryTypePrefixes the prefixes
// before it.
var (
	repositoryTypeSuffixes = []string{
		"Repository", "RepositoryInterface", "Filter", "Update", "Fields", "OrderBy", "OrderByField",
		"GetOptions", "FindOptions", "PageOptions", "Page", "PageKey", "SortField", "Sort", "UniqueKey",
		"AllowedFields", "QuotedFields", "HistoryOptions", "VectorField", "NearestOptions", "Neighbour",
		"FilterConditions", "Create",
	}
	repositoryTypePrefixes = []string{"NoOp", "New", "Parse"}
)

// packageNames are the names the ORM package declares whatever its schema:
// database.go's, transaction.go's, upsert.go's and rules.go's exported
// declarations.
var packageNames = []string{
	"Database", "Tx", "TxInterface", "DatabaseInterface", "ReadOnlyTxInterface", "ReadOnlyDatabaseInterface",
	"NoOpDatabase", "NoOpTx", "TxOptions",
	"IsolationLevel", "UpsertOptions", "UpsertResult", "UpsertStatus", "UpsertInserted", "UpsertUpdated",
	"UpsertUnchanged", "ErrNotFound", "ErrVersionConflict", "ErrNoUserInContext", "RulesLayout",
	"WithBehaviorCaller", "WithPreconditions", "CreateOptions", "BehaviorSignal", "OnBehaviorSignals", "WithUserID", "GetUserID", "HasUserID", "WithCaller", "ParseUserID",
	"Connect", "ConnectWithPool", "ConnectWithPools",
}

// attachRules gives the repositories of the schema's tables that compose
// behaviors as tables what they write of them (D103), and returns the
// layout document rules.go embeds; nil for a schema with no such table. It
// fails for a table whose behaviors no registry declares, and for a use
// whose method or a type its operations name would take a name the
// package already holds.
func attachRules(schema *ir.Schema, repositories []Repository, reg *registry.Registry, models []sqlutil.TableModel) (*Rules, error) {
	var tables []*ir.TypeDef
	for _, repo := range repositories {
		if td := schema.Types[repo.TypeName]; td != nil && len(td.TableBehaviors()) > 0 {
			tables = append(tables, td)
		}
	}
	if len(tables) == 0 {
		return nil, nil
	}
	if reg == nil {
		return nil, fmt.Errorf("ormgen: table %s composes behaviors, and no registry declares them", tables[0].Name)
	}
	layout, err := behaviorlayout.OfTables(schema, reg, models)
	if err != nil {
		return nil, fmt.Errorf("ormgen: %w", err)
	}
	if layout == nil {
		return nil, nil
	}

	// The names the package declares, by what declares them: each table's,
	// then each use's as it adds them.
	names := map[string]string{}
	for _, name := range packageNames {
		names[name] = "the ORM package"
	}
	for _, repo := range repositories {
		for _, suffix := range repositoryTypeSuffixes {
			if suffix == "Create" && schema.Types[repo.TypeName] != nil && len(schema.Types[repo.TypeName].TableBehaviors()) == 0 {
				continue
			}
			names[repo.TypeName+suffix] = "the repository of " + repo.TypeName
		}
		for _, prefix := range repositoryTypePrefixes {
			names[prefix+repo.TypeName+"Repository"] = "the repository of " + repo.TypeName
		}
		names["ReadOnly"+repo.TypeName+"RepositoryInterface"] = "the repository of " + repo.TypeName
		names["New"+repo.TypeName+"SnapshotUpdate"] = "the repository of " + repo.TypeName
		names["Parse"+repo.TypeName+"Sort"] = "the repository of " + repo.TypeName
	}

	// A use whose behavior takes a command's preconditions puts
	// WithPreconditions in the package, which every command of every table
	// that composes behaviors then reads (D104).
	preconditions, views, signals := false, false, false
	for _, table := range layout.Types {
		for _, use := range table.Uses {
			if declaration, ok := reg.Behavior(use.Behavior); ok && len(declaration.PreconditionSchema) > 0 {
				preconditions = true
			}
			if len(use.View) > 0 {
				views = true
			}
			if registry.EmitsSignals(use.Behavior) {
				signals = true
			}
		}
	}
	// The owned fields a behavior narrows to a named enum are typed as the
	// types package's enum of it (D104), as typegen types them.
	stateEnums, err := behaviortypes.FieldEnumsOf(schema, reg, layout)
	if err != nil {
		return nil, fmt.Errorf("ormgen: %w", err)
	}
	for i := range repositories {
		repo := &repositories[i]
		table := layout.Types[repo.TypeName]
		if table == nil {
			continue
		}
		repo.Preconditions = preconditions
		if err := attachTableRules(schema, repo, layout, reg, names, stateEnums[repo.TypeName]); err != nil {
			return nil, err
		}
	}

	encoded, err := json.MarshalIndent(layout, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("ormgen: the behaviors' layout: %w", err)
	}
	creates := false
	for _, repo := range repositories {
		creates = creates || len(repo.CreateBehaviors) > 0
	}
	var tenantTables []string
	if schema.HasTenancy() {
		seen := map[string]bool{}
		for _, name := range sortedTypeNamesOf(schema) {
			td := schema.Types[name]
			if td == nil || !td.TenantScoped {
				continue
			}
			var tbl string
			if td.Queue != nil {
				tbl = sqlutil.QueueTableName(td)
			} else if td.Role == ir.RoleDBTable {
				tbl = sqlutil.TableName(td)
			}
			if tbl != "" && !seen[tbl] {
				seen[tbl] = true
				tenantTables = append(tenantTables, tbl)
			}
		}
		slices.Sort(tenantTables)
	}
	return &Rules{LayoutJSON: string(encoded), Preconditions: preconditions, CreateBehaviors: creates, Views: views, TenantTables: tenantTables, Signals: signals}, nil
}

// attachTableRules gives repo, a table that composes behaviors as a table,
// its uses, its owned fields, its own columns as the core reads them, and
// its deadline queue. names holds the names the package declares, which
// each name a use adds joins.
func attachTableRules(schema *ir.Schema, repo *Repository, layout *behaviorlayout.Layout, reg *registry.Registry, names map[string]string, stateEnums map[string]behaviortypes.Enum) error {
	td := schema.Types[repo.TypeName]
	table := layout.Types[repo.TypeName]
	repo.HasBehaviors = true
	// A sealed encrypted field's optional insert falls back to reflect on
	// a table that composes behaviors (computeImportNeeds ran before).
	for i := range repo.Fields {
		if insertNeedsReflect(repo, &repo.Fields[i]) {
			repo.NeedsReflect = true
		}
	}
	if table.Deadlines != nil {
		repo.DeadlineQueue = table.Deadlines.Queue
		repo.NoUpsert = true
	}
	if table.Changes != nil {
		repo.ChangeQueue = table.Changes.Queue
	}
	if table.Events != nil {
		repo.EventQueue = table.Events.Queue
	}

	for _, column := range table.Own {
		own := CoreOwnColumn{Field: column.Field}
		for i := range repo.Fields {
			if repo.Fields[i].DBName == column.Column {
				own.Column = &repo.Fields[i]
			}
		}
		for i := range repo.Relationships {
			if !repo.Relationships[i].IsArray && repo.Relationships[i].DBColumnName == column.Column {
				own.Relationship = &repo.Relationships[i]
			}
		}
		switch {
		case own.Column == nil && own.Relationship == nil:
			return fmt.Errorf("ormgen: table %s: the behaviors' layout names the own column %s, which the repository does not hold", repo.TypeName, column.Column)
		case own.Column != nil && own.Column.IsEncrypted:
			// An encrypted field's envelope is no value the core reads.
			continue
		case own.Column != nil && (own.Column.IsArray || own.Column.IsMap) && behaviorlayout.ConvertOf(column.Type) == behaviorlayout.ConvertEpochMillis:
			// No adapter converts a list or a map of date-times, which the
			// layout leaves unconverted: the core is given none of it, as of
			// an encrypted field.
			continue
		case own.Column != nil && (column.Convert == behaviorlayout.ConvertEpochMillis) != own.Column.IsDateTimeScalar:
			return fmt.Errorf("ormgen: table %s: the behaviors' layout converts %s as %q, and the repository holds it as a date-time %t", repo.TypeName, column.Field, column.Convert, own.Column.IsDateTimeScalar)
		}
		repo.CoreOwn = append(repo.CoreOwn, own)
	}
	// A value a create gives (D147: Aliased's name) is the create's own
	// member of the anchor's name, which the core hands the use.
	for i := range repo.Fields {
		if repo.Fields[i].IsGivenAtCreate {
			repo.CoreOwn = append(repo.CoreOwn, CoreOwnColumn{Field: repo.Fields[i].Name, Column: &repo.Fields[i], Given: true})
		}
	}

	for _, use := range table.Uses {
		member := use.Member
		if member == "" {
			member = use.ID
		}
		// where names the use in a refusal, and rename what its author
		// renames to move its names: the field, or for an implements use,
		// whose member is the behavior's, the field or type that takes it.
		where, rename := "on field "+use.ID, "rename the field"
		if use.Anchor == "" {
			where, rename = "the table implements", "rename the field or type whose name it takes"
		}
		// A create that writes a sub-table's or a shared table's rows
		// (Numbering's counts, D103's step 4), or another table's
		// (Blueprint's children, D149), is no upsert's insert.
		if len(use.Tables) > 0 || len(use.Shared) > 0 || registry.TableCreatesRows(use.Behavior) {
			repo.NoUpsert = true
		}
		goName := codegen.ToPascalCase(member)
		for _, field := range use.Fields {
			var fd *Field
			for i := range repo.Fields {
				if repo.Fields[i].DBName == field.Column.Column {
					fd = &repo.Fields[i]
				}
			}
			if fd == nil {
				return fmt.Errorf("ormgen: table %s: use %s: behavior %s's field %s is the column %s, which the repository does not hold", repo.TypeName, use.ID, use.Behavior, field.Name, field.Column.Column)
			}
			dateTime := field.Convert == behaviorlayout.ConvertEpochMillis
			if dateTime != fd.IsDateTimeScalar {
				return fmt.Errorf("ormgen: table %s: use %s: the behaviors' layout converts %s as %q, and the repository holds it as a date-time %t", repo.TypeName, use.ID, field.Field, field.Convert, fd.IsDateTimeScalar)
			}
			repo.OwnedFields = append(repo.OwnedFields, RepositoryOwnedField{
				Use:      use.ID,
				Behavior: use.Behavior,
				Name:     field.Name,
				Field:    fd.Name,
				Member:   codegen.ToPascalCase(fd.Name),
				GoType:   fd.ValueGoType(),
				DateTime: dateTime,
				Pointer:  fd.MemberGoType() != fd.ValueGoType(),
			})
			// A field the behavior narrows to an enum (a Workflow's state,
			// a Reconcile's observed state, a Pool member's availability,
			// Payments' and Holds' state) is the types package's enum on
			// the row and on <Type>Filter, which query.go aliases rather
			// than re-declaring it in repository_<table>.go (D104).
			if enum, ok := stateEnums[fd.Name]; ok {
				narrowStateField(repo, fd.Name, enum)
			}
		}

		// A use with no operations and no view (Reactions) puts no member
		// on the repository, as TypeScript's repositories put none (D103):
		// its rules run from the table's change queue, and it has nothing
		// to call. One with a view alone (Rollups, #812) has its View.
		if len(use.Operations) == 0 && len(use.View) == 0 {
			continue
		}
		if slices.Contains(repositoryMethods, goName) || strings.HasPrefix(goName, "ListAsOfBy") {
			return fmt.Errorf("ormgen: table %s: the behavior %s %s would put its operations under the repository's method %s, which the repository holds itself; %s", repo.TypeName, use.Behavior, where, goName, rename)
		}

		ref, _ := td.FieldBehavior(use.ID)
		if use.Anchor == "" {
			for _, implemented := range td.ImplementsBehaviors() {
				if implemented.Name == use.Behavior {
					ref = implemented
				}
			}
		}
		declaration, ok := reg.Behavior(use.Behavior)
		if !ok {
			return fmt.Errorf("ormgen: table %s: use %s: behavior %s is not registered", repo.TypeName, use.ID, use.Behavior)
		}
		base := repo.TypeName + goName
		narrowed, err := behaviortypes.Narrow(declaration, ref.Config, behaviortypes.Target{
			Schema:     schema.Name,
			Base:       base,
			Document:   schema,
			Instance:   td,
			SpecFields: layout.SpecFields,
		})
		if err != nil {
			return fmt.Errorf("ormgen: table %s: use %s: behavior %s: %w", repo.TypeName, use.ID, use.Behavior, err)
		}
		// A narrowing's doc names the type it narrows by its base, which for
		// a use on a table is the type's name and the use's member (an
		// OrderStatus's, a TicketTimers's): its docs name the field instead
		// (Order's status), or the table for a use it implements, whose
		// behavior the doc names after it (Ticket's Timers).
		named := repo.TypeName + "'s " + member
		if use.Anchor == "" {
			named = repo.TypeName + "'s"
		}
		aliases := make([]behaviortypes.Alias, len(narrowed.Aliases))
		for i, alias := range narrowed.Aliases {
			alias.Doc = strings.ReplaceAll(alias.Doc, behaviortypes.An(base)+"'s", named)
			aliases[i] = alias
		}
		b := newGoTypeBuilder(aliases, schema.Scalars)
		ru := RepositoryUse{
			ID:        use.ID,
			Behavior:  use.Behavior,
			Member:    member,
			GoName:    goName,
			Interface: base + "Operations",
			Value:     codegen.LowerFirst(base) + "Operations",
			NoOp:      "noOp" + base + "Operations",
			Doc: fmt.Sprintf("%sOperations are the operations of %s's %s, %s (D103), each run through the behaviors' core on the row whose key it takes, in a transaction.",
				base, repo.TypeName, member, behaviortypes.An(use.Behavior)),
		}
		if slices.ContainsFunc(use.Operations, func(op behaviorlayout.Operation) bool { return op.Table }) {
			// An operation of the table as a whole takes no key (D104).
			ru.Doc = fmt.Sprintf("%sOperations are the operations of %s's %s, %s (D103), each run through the behaviors' core in a transaction: on the row whose key it takes, or on the table as a whole, as a command without a row (D104).",
				base, repo.TypeName, member, behaviortypes.An(use.Behavior))
		}
		if narrowed.CreateParams != nil {
			// The use's create parameters (#729): a struct of the behavior's
			// createParamsSchema, which a create names by the use's member in
			// its CreateOptions' Behaviors.
			name := base + "CreateParams"
			if _, isStruct, err := b.typeOf(narrowed.CreateParams, name,
				fmt.Sprintf("%s are the create parameters %s's %s takes (#729): CreateOptions{Behaviors: map[string]any{%q: %s{...}}}.", name, repo.TypeName, member, member, name)); err != nil {
				return fmt.Errorf("ormgen: table %s: use %s: its create parameters: %w", repo.TypeName, use.ID, err)
			} else if isStruct {
				repo.CreateBehaviors = append(repo.CreateBehaviors, RepositoryCreateBehavior{ID: use.ID, Member: member, Params: name})
			}
		}
		if narrowed.Preconditions != nil {
			// The use's entry of a command's preconditions, by its use id
			// (D16, D104): a struct of the behavior's preconditionSchema.
			name := base + "Precondition"
			precondition, isStruct, err := b.typeOf(narrowed.Preconditions, name,
				fmt.Sprintf("%s is the entry %s's %s takes in the preconditions a command presents (WithPreconditions), by its use id, %s (D16, D104).", name, repo.TypeName, member, use.ID))
			if err != nil {
				return fmt.Errorf("ormgen: table %s: use %s: its precondition: %w", repo.TypeName, use.ID, err)
			}
			if !isStruct {
				return fmt.Errorf("ormgen: table %s: use %s: behavior %s's preconditionSchema is no object of named members, which the ORM writes a struct of", repo.TypeName, use.ID, use.Behavior)
			}
			ru.Precondition = precondition
		}
		for _, op := range use.Operations {
			var doc string
			creates := false
			for _, declared := range declaration.Operations {
				if declared.Name == op.Name {
					doc = declared.Description
					creates = declared.Creates
				}
			}
			repo.CreatesRows = repo.CreatesRows || creates
			opGo := codegen.ToPascalCase(op.Name)
			b.sent = true
			params, _, err := b.typeOf(narrowed.Params[op.Name], base+opGo+"Params",
				fmt.Sprintf("%s are the parameters of %s's %s.", base+opGo+"Params", member, op.Name))
			b.sent = false
			if err != nil {
				return fmt.Errorf("ormgen: table %s: use %s: operation %s's parameters: %w", repo.TypeName, use.ID, op.Name, err)
			}
			result, isStruct, err := b.typeOf(narrowed.Results[op.Name], base+opGo+"Result",
				fmt.Sprintf("%s is what %s's %s returns.", base+opGo+"Result", member, op.Name))
			if err != nil {
				return fmt.Errorf("ormgen: table %s: use %s: operation %s's result: %w", repo.TypeName, use.ID, op.Name, err)
			}
			answersRow := ""
			if op.Table {
				answersRow = registry.TableOperationRow(use.Behavior, op.Name)
			}
			tellsMentions := isStruct && tellsMentions(td, use.Behavior, op.Name)
			if tellsMentions {
				if err := b.addMember(result, mentionsUnreadMember); err != nil {
					return fmt.Errorf("ormgen: table %s: use %s: operation %s's result: %w", repo.TypeName, use.ID, op.Name, err)
				}
			}
			ru.Operations = append(ru.Operations, RepositoryOperation{
				Name:           op.Name,
				GoName:         opGo,
				Doc:            doc,
				Params:         params,
				Result:         result,
				ResultIsStruct: isStruct,
				Table:          op.Table,
				Creates:        creates,
				NeedsWrite:     op.Writes && op.Asks != registry.OperationAsksRead,
				Level:          op.Level,
				AnswersRow:     answersRow,
				TellsMentions:  tellsMentions,
			})
		}
		ru.Enums, ru.Structs = b.enums, b.structs
		ru.View = use.View

		added := []string{ru.Interface}
		for _, e := range ru.Enums {
			added = append(added, e.Name)
			for _, m := range e.Members {
				added = append(added, m.Const)
			}
		}
		for _, s := range ru.Structs {
			added = append(added, s.Name)
		}
		for _, name := range added {
			if owner, taken := names[name]; taken {
				return fmt.Errorf("ormgen: table %s: the behavior %s %s would name %s, which %s already names; %s", repo.TypeName, use.Behavior, where, name, owner, rename)
			}
			names[name] = fmt.Sprintf("the behavior %s on %s.%s", use.Behavior, repo.TypeName, member)
		}
		// An enum query.go aliases from the types package is not declared
		// again with the use's operations.
		ru.Enums = slices.DeleteFunc(ru.Enums, func(e GoEnum) bool {
			return slices.ContainsFunc(repo.StateEnums, func(state GoEnum) bool { return state.Name == e.Name })
		})
		repo.Uses = append(repo.Uses, ru)
	}
	return nil
}

// goTypeBuilder writes the Go types of a use's narrowed schemas: each
// alias the narrowing names, once, and each object as a struct named for
// the path to it.
type goTypeBuilder struct {
	aliases map[string]behaviortypes.Alias
	scalars map[string]*ir.ScalarDef
	order   []string
	enums   []GoEnum
	structs []GoStruct
	named   map[string]bool
	// sent types what a caller sends the core rather than what it answers:
	// a required member that takes null tells one left out from null, so
	// the core refuses the first, as it does TypeScript's (#1360).
	sent bool
}

func newGoTypeBuilder(aliases []behaviortypes.Alias, scalars map[string]*ir.ScalarDef) *goTypeBuilder {
	b := &goTypeBuilder{aliases: map[string]behaviortypes.Alias{}, scalars: scalars, named: map[string]bool{}}
	for _, alias := range aliases {
		b.aliases[alias.Name] = alias
		b.order = append(b.order, alias.Name)
	}
	return b
}

// addMember puts member in the struct named name: in the place of the one
// its behavior declares under the same JSON name, or at the end.
func (b *goTypeBuilder) addMember(name string, member GoStructMember) error {
	for i := range b.structs {
		if b.structs[i].Name != name {
			continue
		}
		members := b.structs[i].Members
		if at := slices.IndexFunc(members, func(m GoStructMember) bool { return m.JSON == member.JSON }); at >= 0 {
			members[at] = member
		} else {
			b.structs[i].Members = append(members, member)
		}
		return nil
	}
	return fmt.Errorf("the use declares no struct %s", name)
}

// typeOf is the Go type of a narrowed schema: an alias its named type; an
// object of named members a struct called name, whose doc is doc; a
// string, an integer, a number and a boolean Go's (a listed enum no alias
// names stays a string); an array a slice; a nullable scalar or struct a
// pointer; and anything else, a union, an object of no named members or
// no schema at all, json.RawMessage. isStruct reports a struct name.
func (b *goTypeBuilder) typeOf(schema any, name, doc string) (goType string, isStruct bool, err error) {
	valueType, isStruct, nullable, err := b.valueTypeOf(schema, name, doc)
	if err != nil {
		return "", false, err
	}
	if nullable && valueType != "json.RawMessage" && !strings.HasPrefix(valueType, "*") && !strings.HasPrefix(valueType, "[]") {
		return "*" + valueType, false, nil
	}
	return valueType, isStruct, nil
}

// valueTypeOf returns the non-null Go value type of a narrowed schema and
// whether the schema also permits null (including two-branch oneOf/anyOf with
// {"type": "null"}).
func (b *goTypeBuilder) valueTypeOf(schema any, name, doc string) (valueType string, isStruct, nullable bool, err error) {
	s, ok := schema.(map[string]any)
	if !ok {
		return "json.RawMessage", false, false, nil
	}
	if ref, ok := s[behaviortypes.RefKey].(string); ok {
		nullable, _ := s["nullable"].(bool)
		named, isStruct, err := b.alias(ref)
		if err != nil {
			return "", false, false, err
		}
		if named == "json.RawMessage" {
			return named, false, false, nil
		}
		return named, isStruct, nullable, nil
	}
	if _, ok := s["const"]; ok {
		return "json.RawMessage", false, false, nil
	}
	if inner, ok := behaviortypes.UnwrapNullableUnion(s); ok {
		innerType, isStruct, _, err := b.valueTypeOf(behaviortypes.WithoutDescription(inner), name, doc)
		if err != nil {
			return "", false, false, err
		}
		if innerType == "json.RawMessage" {
			return innerType, false, false, nil
		}
		return innerType, isStruct, true, nil
	}
	for _, union := range []string{"anyOf", "oneOf", "allOf", "not"} {
		if _, ok := s[union]; ok {
			return "json.RawMessage", false, false, nil
		}
	}
	nullable, kinds := schemaKinds(s)
	if values, ok := s["enum"].([]any); ok && len(kinds) == 0 && len(values) > 0 && !slices.ContainsFunc(values, func(v any) bool { _, text := v.(string); return !text }) {
		// An enum of strings that names no type is a string, as one of type
		// string is (Timers' fireTimer's outcome).
		kinds = []string{"string"}
	}
	if _, ok := s["enum"]; ok {
		if len(kinds) != 1 || kinds[0] != "string" {
			return "json.RawMessage", false, false, nil
		}
	}
	if len(kinds) == 0 {
		if _, ok := s["properties"]; !ok {
			return "json.RawMessage", false, false, nil
		}
		kinds = []string{"object"}
	}
	if len(kinds) > 1 {
		return "json.RawMessage", false, false, nil
	}
	if scalar, ok := s[behaviortypes.ScalarKey].(string); ok && scalar != "" && b.scalars[scalar] != nil {
		switch kinds[0] {
		case "string", "integer", "number", "boolean":
			return "types." + codegen.BuildScalarTokens(scalar).Symbol, false, nullable, nil
		}
	}
	switch kinds[0] {
	case "string":
		return "string", false, nullable, nil
	case "integer":
		return "int64", false, nullable, nil
	case "number":
		return "float64", false, nullable, nil
	case "boolean":
		return "bool", false, nullable, nil
	case "array":
		var items any = true
		if declared, ok := s["items"]; ok {
			items = declared
		}
		elem, _, err := b.typeOf(items, name+"Item", fmt.Sprintf("%s types an item of %s.", name+"Item", name))
		if err != nil {
			return "", false, false, err
		}
		return "[]" + elem, false, nullable, nil
	case "object":
		properties, _ := s["properties"].(map[string]any)
		if len(properties) == 0 {
			return "json.RawMessage", false, false, nil
		}
		if err := b.object(s, properties, name, doc); err != nil {
			return "", false, false, err
		}
		return name, true, nullable, nil
	}
	return "json.RawMessage", false, false, nil
}

// object adds the struct name an object schema is, its members in the
// order of their keys: a required member by value (or pointer if nullable),
// an optional non-nullable member a pointer (or slice / json.RawMessage) with
// omitempty, and an optional nullable member rules.Optional[T] with omitzero
// so explicit null stays distinct from absent, as a required nullable one of
// an operation's parameters is (sent).
func (b *goTypeBuilder) object(s, properties map[string]any, name, doc string) error {
	if err := b.claim(name); err != nil {
		return err
	}
	index := len(b.structs)
	b.structs = append(b.structs, GoStruct{Name: name, Doc: doc})
	required := map[string]bool{}
	if list, ok := s["required"].([]any); ok {
		for _, each := range list {
			if text, ok := each.(string); ok {
				required[text] = true
			}
		}
	}
	var members []GoStructMember
	seen := map[string]string{}
	for _, property := range behaviortypes.SortedKeys(properties) {
		member := behaviortypes.MemberName(property)
		if prev, taken := seen[member]; taken {
			return fmt.Errorf("%s and %s would both be the member %s of %s", prev, property, member, name)
		}
		seen[member] = property
		path := name + member
		valueType, _, nullable, err := b.valueTypeOf(behaviortypes.WithoutDescription(properties[property]), path, fmt.Sprintf("%s types %s.%s.", path, name, property))
		if err != nil {
			return err
		}
		optional := !required[property]
		goType := valueType
		omitZero := false
		switch {
		case (optional || b.sent) && nullable && valueType != "json.RawMessage":
			goType = "rules.Optional[" + valueType + "]"
			omitZero = true
		case (optional || nullable) && !strings.HasPrefix(goType, "*") && !strings.HasPrefix(goType, "[]") && goType != "json.RawMessage":
			goType = "*" + goType
		}
		members = append(members, GoStructMember{
			Name:     member,
			JSON:     property,
			Type:     goType,
			Doc:      memberDoc(member, behaviortypes.DescriptionOf(properties[property])),
			Optional: optional,
			OmitZero: omitZero,
		})
	}
	b.structs[index].Members = members
	return nil
}

// alias adds the type a narrowing names, once: an enum of strings with a
// constant per value, a struct for an object of named members, and for
// anything else no type, json.RawMessage in its place.
func (b *goTypeBuilder) alias(name string) (string, bool, error) {
	alias, ok := b.aliases[name]
	if !ok {
		// A type of the narrowing's own (<Base>Fields, <Base>Patch) that no
		// alias declares.
		return "json.RawMessage", false, nil
	}
	if slices.ContainsFunc(b.enums, func(e GoEnum) bool { return e.Name == name }) {
		return name, false, nil
	}
	if slices.ContainsFunc(b.structs, func(s GoStruct) bool { return s.Name == name }) {
		return name, true, nil
	}
	node, _ := alias.Schema.(map[string]any)
	if values, ok := node["enum"].([]any); ok {
		if err := b.claim(name); err != nil {
			return "", false, err
		}
		enum := GoEnum{Name: name, Doc: name + " is " + lowerFirstWord(alias.Doc)}
		seen := map[string]string{}
		for _, value := range values {
			text, ok := value.(string)
			if !ok {
				return "", false, fmt.Errorf("its schema refers to %s, which is not an enum of strings", name)
			}
			constName := name + behaviortypes.MemberName(text)
			if prev, taken := seen[constName]; taken {
				return "", false, fmt.Errorf("the values %s and %s of %s would both be the constant %s", prev, text, name, constName)
			}
			seen[constName] = text
			enum.Members = append(enum.Members, GoEnumMember{Const: constName, Value: text})
		}
		b.enums = append(b.enums, enum)
		return name, false, nil
	}
	if properties, ok := node["properties"].(map[string]any); ok && len(properties) > 0 {
		doc := name + " is " + lowerFirstWord(alias.Doc)
		if err := b.object(node, properties, name, doc); err != nil {
			return "", false, err
		}
		return name, true, nil
	}
	return "json.RawMessage", false, nil
}

// claim records a type name the use declares, refusing one it already has.
func (b *goTypeBuilder) claim(name string) error {
	if b.named[name] {
		return fmt.Errorf("two of its types would be named %s", name)
	}
	b.named[name] = true
	return nil
}

// schemaKinds reads a schema's type: whether it takes null, and its other
// types.
func schemaKinds(s map[string]any) (nullable bool, kinds []string) {
	switch t := s["type"].(type) {
	case string:
		kinds = []string{t}
	case []any:
		for _, each := range t {
			if name, ok := each.(string); ok {
				kinds = append(kinds, name)
			}
		}
	}
	if i := slices.Index(kinds, "null"); i >= 0 {
		return true, slices.Delete(kinds, i, i+1)
	}
	if nullable, ok := s["nullable"].(bool); ok && nullable {
		return true, kinds
	}
	return false, kinds
}

// memberDoc is a member's doc comment: "<Member> is <description>", or ""
// for a member with no description.
func memberDoc(member, description string) string {
	description = strings.Join(strings.Fields(description), " ")
	if description == "" {
		return ""
	}
	return member + " is " + lowerFirstWord(description)
}

// lowerFirstWord lowers the first letter of a sentence whose first word is
// not an acronym (URL, ID), which reads on after a name.
func lowerFirstWord(text string) string {
	first, size := utf8.DecodeRuneInString(text)
	if size == 0 || !unicode.IsUpper(first) {
		return text
	}
	if next, _ := utf8.DecodeRuneInString(text[size:]); unicode.IsUpper(next) {
		return text
	}
	return string(unicode.ToLower(first)) + text[size:]
}

// docComment is text as a doc comment at indent, wrapped before the 78th
// column: each line "// " and words.
func docComment(indent, text string) string {
	words := strings.Fields(text)
	if len(words) == 0 {
		return ""
	}
	const width = 78
	var lines []string
	line := indent + "//"
	for _, word := range words {
		if len(line)+1+len(word) > width && line != indent+"//" {
			lines = append(lines, line)
			line = indent + "//"
		}
		line += " " + word
	}
	lines = append(lines, line)
	return strings.Join(lines, "\n")
}

// DeadlineMessage is how a repository's RunDeadline reads a message of its
// table's deadline queue (D103): the Go expressions, of deadline, a
// types.<Queue>, of the row's key in the core's form, the use's id, the
// deadline's name, the time it was armed to fall due at as an int64, and
// the payload, which encoding/json writes.
type DeadlineMessage struct {
	RowKey, UseID, Name, At, Payload string
}

// attachDeadlines gives each repository whose table's behaviors arm
// deadlines how its RunDeadline reads a message of the deadline queue,
// from the queue's fields as the loader added them (D103). It fails for a
// table whose queue the schema lacks or whose message lacks a field, which
// the loader makes impossible.
func attachDeadlines(repositories []Repository, queues []Queue) error {
	for i := range repositories {
		repo := &repositories[i]
		if repo.DeadlineQueue == "" {
			continue
		}
		var queue *Queue
		for j := range queues {
			if queues[j].Name == repo.DeadlineQueue {
				queue = &queues[j]
			}
		}
		if queue == nil {
			return fmt.Errorf("ormgen: table %s: its behaviors arm deadlines on the queue %s, which the schema does not declare", repo.TypeName, repo.DeadlineQueue)
		}
		fields := map[string]Field{}
		for _, f := range queue.Fields {
			fields[f.Name] = f
		}
		member := func(name string) (string, Field, error) {
			f, ok := fields[name]
			if !ok {
				return "", Field{}, fmt.Errorf("ormgen: table %s: its deadline queue %s has no field %s", repo.TypeName, queue.Name, name)
			}
			return "deadline." + codegen.ToPascalCase(name), f, nil
		}
		message := &DeadlineMessage{}
		rowKey, f, err := member(behaviorlayout.DeadlineRowKeyField)
		if err != nil {
			return err
		}
		message.RowKey = "fmt.Sprint(" + rowKey + ")"
		if f.IsUUIDScalar {
			message.RowKey = rowKey + ".String()"
		}
		for _, each := range []struct {
			name string
			expr *string
			wrap string
		}{
			{behaviorlayout.DeadlineUseField, &message.UseID, "string"},
			{behaviorlayout.DeadlineNameField, &message.Name, "string"},
			{behaviorlayout.DeadlineAtField, &message.At, "int64"},
			{behaviorlayout.DeadlinePayloadField, &message.Payload, ""},
		} {
			expr, _, err := member(each.name)
			if err != nil {
				return err
			}
			if each.wrap != "" {
				expr = each.wrap + "(" + expr + ")"
			}
			*each.expr = expr
		}
		repo.Deadline = message
	}
	return nil
}

// ChangeMessage is how a repository's RunChange reads a message of its
// table's change queue (D103): the Go expressions, of change, a
// types.<Queue>, of the row's key in the core's form, the write, its time
// as an int64, and the row's images before and after it, which
// encoding/json writes.
type ChangeMessage struct {
	RowKey, Write, At, Before, After string
}

// attachChanges gives each repository whose table's writes behaviors hear
// how its RunChange reads a message of the change queue, from the queue's
// fields as the loader added them (D103). It fails for a table whose queue
// the schema lacks or whose message lacks a field, which the loader makes
// impossible.
func attachChanges(repositories []Repository, queues []Queue) error {
	for i := range repositories {
		repo := &repositories[i]
		if repo.ChangeQueue == "" {
			continue
		}
		var queue *Queue
		for j := range queues {
			if queues[j].Name == repo.ChangeQueue {
				queue = &queues[j]
			}
		}
		if queue == nil {
			return fmt.Errorf("ormgen: table %s: its writes are heard through the queue %s, which the schema does not declare", repo.TypeName, repo.ChangeQueue)
		}
		fields := map[string]Field{}
		for _, f := range queue.Fields {
			fields[f.Name] = f
		}
		member := func(name string) (string, Field, error) {
			f, ok := fields[name]
			if !ok {
				return "", Field{}, fmt.Errorf("ormgen: table %s: its change queue %s has no field %s", repo.TypeName, queue.Name, name)
			}
			return "change." + codegen.ToPascalCase(name), f, nil
		}
		message := &ChangeMessage{}
		rowKey, f, err := member(behaviorlayout.ChangeRowKeyField)
		if err != nil {
			return err
		}
		message.RowKey = "fmt.Sprint(" + rowKey + ")"
		if f.IsUUIDScalar {
			message.RowKey = rowKey + ".String()"
		}
		for _, each := range []struct {
			name string
			expr *string
			wrap string
		}{
			{behaviorlayout.ChangeWriteField, &message.Write, "string"},
			{behaviorlayout.ChangeAtField, &message.At, "int64"},
			{behaviorlayout.ChangeBeforeField, &message.Before, ""},
			{behaviorlayout.ChangeAfterField, &message.After, ""},
		} {
			expr, _, err := member(each.name)
			if err != nil {
				return err
			}
			if each.wrap != "" {
				expr = each.wrap + "(" + expr + ")"
			}
			*each.expr = expr
		}
		repo.Change = message
	}
	return nil
}

// narrowStateField types repo's field name as the types package's enum,
// which query.go aliases with its values' constants (D104).
func narrowStateField(repo *Repository, name string, enum behaviortypes.Enum) {
	for i := range repo.Fields {
		if repo.Fields[i].Name == name {
			repo.Fields[i].StateEnum = enum.Name
			repo.Fields[i].GoType = "types." + enum.Name
		}
	}
	for i := range repo.OrderedMembers {
		if !repo.OrderedMembers[i].IsRelationship && repo.OrderedMembers[i].Field != nil && repo.OrderedMembers[i].Field.Name == name {
			repo.OrderedMembers[i].Field.StateEnum = enum.Name
			repo.OrderedMembers[i].Field.GoType = "types." + enum.Name
		}
	}
	repo.NeedsSQLNull = slices.ContainsFunc(repo.Fields, Field.scansSQLNullString)
	if slices.ContainsFunc(repo.StateEnums, func(e GoEnum) bool { return e.Name == enum.Name }) {
		return
	}
	state := GoEnum{Name: enum.Name, Doc: enum.Doc}
	for _, member := range enum.Members {
		state.Members = append(state.Members, GoEnumMember{Const: enum.Name + member.Name, Value: member.Value})
	}
	repo.StateEnums = append(repo.StateEnums, state)
}
