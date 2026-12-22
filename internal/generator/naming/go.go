package naming

import (
	"fmt"
	"regexp"
	"slices"
)

// goSuffixRE is the form of a suffix of an exported Go name.
var goSuffixRE = regexp.MustCompile(`^[A-Z][A-Za-z0-9]*$`)

// GoConfig is the [go] table of superschematic.toml: shapes of the
// generated Go types and ORM beyond the core's. Its defaults are the
// core's output. A project whose hand-written Go code another compiler's
// output shaped sets it, so that code compiles and behaves the same
// against the core's output.
type GoConfig struct {
	// LimitConstants is "off" (default) or "on". "on" writes, beside each
	// type, an untyped constant for each limit a field declares with
	// Validate<T, {...}>, at the bound Validate checks: the field's limit
	// merged with its scalar's (D160). A module that aliases a
	// dependency's type aliases its constants too. It also writes
	// argument_limits.go: a constant for each limit an operation argument
	// declares, at the bound the router checks, named
	// <Namespace><Operation><Argument><Kind>.
	LimitConstants string `toml:"limit_constants"`

	// OptionalZero is "omit" (default) or "keep" (D161). "omit" is the
	// core's rule (D21): an optional number or string is a value tagged
	// omitempty, and so is an integer scalar or a boolean with a default.
	// "keep" makes a Go type keep every value a payload states: each
	// field whose value type would drop an explicit zero, or read an
	// explicit null as its default, is a pointer instead, and a pointer
	// with a default starts at a pointer to it. The types, the ORM and the
	// env loaders follow it (codegen.GoOptionalShapes).
	OptionalZero string `toml:"optional_zero"`

	// ValidateJSONScalars is "on" (default) or "off": whether a type's
	// Validate hands the values of a field of a JSON-like scalar
	// (codegen.ScalarTraits.IsJSONLike) to the scalar's validators. "on" is
	// the core's rule: superscalar checks each value of a JSON-object scalar
	// (Generic.StringMap, Geo.Location, any scalar whose json_schema
	// mapping is "object") on its Go value and, at decode, on its JSON.
	// "off" checks none of its values, at decode or in Validate: Validate
	// reports a required field that holds no value, and the field's own
	// Validate<> list bounds, as it does for Generic.JSON.
	ValidateJSONScalars string `toml:"validate_json_scalars"`

	// DecodeStateFields is "on" (default) or "off": whether a generated
	// struct carries the unexported fields in which UnmarshalJSON records
	// what Validate reports and the field's Go value cannot show
	// (jsonObjects, durations, requiredStrings). "off" gives each struct
	// exported fields only, so code that reads every field through reflect
	// can call Interface on each; Validate then checks the Go values alone.
	DecodeStateFields string `toml:"decode_state_fields"`

	// JSONListNullElements is "refuse" (default) or "keep": what
	// UnmarshalJSON does with a null element of a list of a scalar that
	// holds any JSON value (Generic.JSON). "refuse" is the core's rule
	// (D12): a list element is never null. "keep" decodes it as the JSON
	// null token, GenericJSON("null"), which the list writes back as null.
	// A list of any other element type refuses a null element under either
	// value.
	JSONListNullElements string `toml:"json_list_null_elements"`

	// ListNullElements is "refuse" (default) or "zero": what UnmarshalJSON
	// does with a null element of any list field. "refuse" is the core's
	// rule (D12): a list element is never null, so the decode fails and
	// names the element. "zero" leaves the element to encoding/json, which
	// decodes it as the element type's zero value, as a project whose Go
	// code another compiler's output shaped expects; an element type whose
	// own UnmarshalJSON refuses null (a @strictJSON type, a union) still
	// refuses it. A list whose null elements json_list_null_elements =
	// "keep" keeps keeps them under either value.
	ListNullElements string `toml:"list_null_elements"`

	// OptionalJSONNull is "value" (default) or "absent": what a generated
	// struct reads JSON null as in an optional single Generic.JSON field, a
	// *GenericJSON. "value" reads it as a pointer to the JSON null token,
	// apart from an absent key, and writes it back as null. "absent" reads
	// it as nil, which the field's omitempty leaves out on write, as
	// [rust] optional_json_null = "absent" does for the Rust types.
	OptionalJSONNull string `toml:"optional_json_null"`

	// EnvNumberScalars is "parse" (default) or "strconv" (D162): how the
	// Go env loader reads the variable of a number scalar, such as
	// Network.Port. "parse" hands the text to the types package's
	// Parse<Scalar>. "strconv" trims it and reads it with strconv, refuses
	// a float that is not finite, and leaves the scalar's rules to
	// Validate, so a types package with no Parse function for a number
	// scalar needs none.
	EnvNumberScalars string `toml:"env_number_scalars"`

	// ORMRelationFilterSuffix ends the name of the member of a Go ORM
	// filter that keeps the rows whose to-one relation points at a row
	// another filter finds (D90): "" (default) names it after the
	// relation, Vendor; "Where" names it VendorWhere (D163). It holds
	// ASCII letters and digits and starts with an upper-case letter, so
	// the member stays an exported Go name.
	ORMRelationFilterSuffix string `toml:"orm_relation_filter_suffix"`

	// ORMDefaultSelection is "all" (default) or "own" (D164): the fields
	// the Go ORM reads of a relation selected without a nested selection.
	// "all" reads the target's All, whose relations read their All in
	// turn, as deep as the schema goes. "own" writes <Type>Fields.Own, the
	// type's columns with each to-one relation an id-only stub, and reads
	// the target's Own, so a default read is one level deep.
	ORMDefaultSelection string `toml:"orm_default_selection"`

	// ORMFindTotal is "unless_skipped" (default) or "with_total": when the
	// Go ORM's FindMany counts the rows it matches, and what it does with
	// no Limit. "unless_skipped" is the core's rule (D89): FindMany sends a
	// SELECT COUNT(*) unless the options set SkipCount, whose total is then
	// -1, and a read with no Limit reads the first 100 rows. "with_total"
	// gives each <Type>FindOptions WithTotal: FindMany counts only when it
	// is set, SkipCount has no effect, and a read without it sends one
	// statement whose total is the number of rows it returns. A read with
	// no Limit and no WithTotal reads DefaultFindLimit + 1 rows and returns
	// ErrDefaultLimitExceeded and no rows when more than DefaultFindLimit
	// match; with WithTotal it returns the first DefaultFindLimit rows and
	// the total. A history list read with no Limit refuses the same way.
	ORMFindTotal string `toml:"orm_find_total"`

	// ORMUUIDIn is "placeholders" (default) or "array": how a Go ORM
	// filter's In and NotIn on a UUID column, a UUID field's or a to-one
	// relation's foreign key, bind their ids on Postgres. "placeholders"
	// binds each id as a parameter of its own, col IN ($1, $2, ...), as the
	// TypeScript and Rust repositories do. "array" binds them as one uuid[]
	// parameter, col = ANY($1::uuid[]), and NotIn as (col =
	// ANY($1::uuid[])) IS NOT TRUE, so a statement's parameters do not grow
	// with the ids. Either keeps the same rows, and an empty or nil list
	// adds no condition. SQLite binds each id under either value.
	ORMUUIDIn string `toml:"orm_uuid_in"`

	// ORMUpserts is "on" (default) or "off": whether the Go ORM's
	// repositories have upserts. "off" leaves UpsertOne, UpsertOneResult
	// and UpsertMany out of every table's repository, its interface and
	// its no-op repository, and the code only they run, so the package
	// compiles in less time; a project whose Go code calls no upsert, as
	// one another compiler's output shaped calls none, sets it. The rest
	// of the ORM is the same under either value.
	ORMUpserts string `toml:"orm_upserts"`

	// ORMFindPage is "on" (default) or "off": whether the Go ORM's
	// repositories and projections have FindPage, the keyset page read.
	// "off" leaves FindPage out of every one, its interface and its no-op
	// repository, and the code only it runs (the Parse<Type>Sort parser and
	// the page key's argument), so the package compiles in less time; the
	// sort, page and page key types stay. FindMany, with its OrderBy,
	// Limit and Offset, is the same under either value.
	ORMFindPage string `toml:"orm_find_page"`

	// ORMQueryPackage is "off" (default) or "on". "on"
	// writes the Go ORM's filters, sorts, pages and search helpers
	// (query.go and search.go) to a package of their own, query/, and
	// gives the ORM's package an alias of each exported name, so callers
	// do not change. The Go compiler holds a whole package in memory, so
	// the ORM's package then compiles with less memory. The ORM calls the
	// filters' clause builders by exported functions. A database keeps one
	// package under "on" when the ORM's package must reach inside its
	// filters: its reads keep to an access scope, it has encrypted fields
	// (the filters carry the scope and the keys, which only the ORM's
	// package may set), it lists the sqlite dialect, its orm_find_page is
	// "on", or a table implements Seats. So one project-wide value fits
	// databases that differ.
	ORMQueryPackage string `toml:"orm_query_package"`

	// EnumTextMethods is "off" (default) or "on" (D165). "on" gives a Go
	// enum whose members' comments carry a `title:` or an `action:` line
	// the methods Title() and Action(), which return the member's line, or
	// "" for a member without one. The comments keep the lines.
	EnumTextMethods string `toml:"enum_text_methods"`

	// EnumsPackage is "off" (default) or "on". "on" declares the schema's
	// own enums in a package of the Go types module that has no cgo,
	// <module>/enums, so a Go program that needs only the enums links no
	// scalar archive. The package imports the standard library and the
	// scalar library's validation package (ScalarGoValidationPackage),
	// nothing else. The types package declares each enum and each member
	// as an alias of the package's, so code that names them through the
	// types package compiles unchanged. The key needs a scalar library
	// whose Go module has that validation package, with no cgo, and whose
	// own ValidationError is an alias of the package's.
	EnumsPackage string `toml:"enums_package"`

	// EnumJSON is "strict" (default) or "lenient": what a Go enum's JSON
	// decoding takes. "strict" is the core's rule (D31, amended): the
	// enum's UnmarshalJSON refuses a string that is not one of its members,
	// and "", as every other language's decoder refuses it. "lenient"
	// writes no UnmarshalJSON, so encoding/json decodes the enum as the
	// string it is: any JSON string is its value, null leaves it as it
	// was, and any other JSON value is a *json.UnmarshalTypeError. The
	// strict decoders (FromJSON, FromYAML) follow it, as they decode
	// through encoding/json. Validate still refuses a value that is not a
	// member, and the enum's other methods do not change.
	EnumJSON string `toml:"enum_json"`

	// RequiredEnumOmitZero is "on" (default) or "off": whether a required
	// enum field's json tag has omitzero (D202). "on" leaves an unset
	// required enum, the Go zero value "", out of the JSON. "off" tags it
	// with neither omitzero nor omitempty, so "" is written as "", and the
	// enum's UnmarshalJSON reads "" as the unset value, so a value Go writes
	// decodes again; it still refuses any other string that is not a
	// member, and Validate reports "" in a required field as required.
	RequiredEnumOmitZero string `toml:"required_enum_omitzero"`
	// TaggedUnionDecode is "structural" (default) or "tag": how a
	// generated discriminated union's wrapper UnmarshalJSON picks its
	// member. "structural" takes the member the discriminator names when
	// the payload reads under it, its scalars checked by their validators
	// (D31, amended), as the TypeScript, Rust and Python unions pick it.
	// "tag" takes the member the discriminator names and decodes it with
	// json.Unmarshal into the member's type, as the member decodes on its
	// own; the wrapper's Validate then reports the member's errors.
	TaggedUnionDecode string `toml:"tagged_union_decode"`

	// UnionMemberPick is "read" (default) or "decode": how a generated
	// union with no discriminator, whose members its payload's keys and tag
	// values pick, picks its member in its wrapper's UnmarshalJSON. "read"
	// takes the first candidate the payload reads under (D31, amended): its
	// required fields present and not null, each field of its kind, its
	// scalars checked by their validators, as the TypeScript, Rust and
	// Python unions pick it. "decode" takes the first candidate the payload
	// decodes into with json.Unmarshal, as the member decodes on its own,
	// so a payload that leaves out a required field, at any depth, still
	// picks its member, and the wrapper's Validate names each missing field.
	// The candidates are the same under either value: the members whose
	// fields include every payload key and whose tag values the payload
	// does not contradict, then the members whose tags it allows. A
	// discriminated union picks by tagged_union_decode.
	UnionMemberPick string `toml:"union_member_pick"`

	// ScalarErrors is "rule" (default), "core" or "both": the error the Go
	// types' Validate reports for a scalar value that breaks the scalar's
	// own length, pattern or range. "rule" names the rule, as every other
	// validator names it (D14): {pattern, "invalid format"},
	// {minLength, "must be at least N characters"}. "core" reports the
	// scalar library's own errors whenever its Validate refuses the value,
	// with the library's text; the rule's error stays for a value the
	// library accepts and the rule refuses. "both" reports the library's
	// errors when it refuses the value, then the error of every rule the
	// value breaks, in rule order.
	ScalarErrors string `toml:"scalar_errors"`

	// RequiredKeysMethod is "" (default) or an exported Go identifier. Set,
	// it gives each Go struct of the types package, object and input types
	// alike, the method func (*T) <RequiredKeysMethod>() []string, which
	// returns the JSON keys the schema requires on T and gives no
	// @default, in field order, the row's _version among them, so code that
	// checks a payload for an absent or null required key can ask the type
	// which keys those are. The name may not be one of the methods the
	// types package already writes on its structs (RequiredKeysReserved).
	RequiredKeysMethod string `toml:"required_keys_method"`

	// ProjectionCapture is the [go.projection_capture] table (D168). Unset,
	// the Go types write no capture functions.
	ProjectionCapture GoProjectionCapture `toml:"projection_capture"`
}

// GoProjectionCapture is the [go.projection_capture] table: two functions
// the Go types package of a DB schema writes, in projection_capture.go,
// for the @projection views that read exactly one setting, Setting, and
// no optional setting, and that are in Pool when it is set (D168).
// Queries names the function that returns each view's SELECT by the
// relation a reader queries. UUIDColumns names the function that returns
// the columns of each of those views whose Postgres type is uuid. A
// caller sets Setting with set_config(name, value, true) in a
// transaction and runs a query to capture what the view serves under that
// value. Empty Queries writes neither function.
type GoProjectionCapture struct {
	Queries     string `toml:"queries"`
	UUIDColumns string `toml:"uuid_columns"`
	Setting     string `toml:"setting"`
	Pool        string `toml:"pool"`
}

var (
	// captureSettingRE is the form of a setting a projection reads:
	// lowercase identifiers joined by dots.
	captureSettingRE = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$`)
	// capturePoolRE is the form of a projection's pool.
	capturePoolRE = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
)

// Enabled reports whether the table names the capture functions.
func (c GoProjectionCapture) Enabled() bool { return c.Queries != "" }

// check refuses a table that is half set or names a function, a setting
// or a pool in a form the generated code cannot use.
func (c GoProjectionCapture) check() error {
	if c == (GoProjectionCapture{}) {
		return nil
	}
	for _, kv := range [][2]string{{"queries", c.Queries}, {"uuid_columns", c.UUIDColumns}, {"setting", c.Setting}} {
		if kv[1] == "" {
			return fmt.Errorf("go.projection_capture.%s is empty: set queries, uuid_columns and setting together, or leave the table out", kv[0])
		}
	}
	for _, kv := range [][2]string{{"queries", c.Queries}, {"uuid_columns", c.UUIDColumns}} {
		if !goIdentifierRE.MatchString(kv[1]) {
			return fmt.Errorf("go.projection_capture.%s %q is not an exported Go identifier", kv[0], kv[1])
		}
	}
	if c.Queries == c.UUIDColumns {
		return fmt.Errorf("go.projection_capture.queries and uuid_columns are both %q: give the two functions different names", c.Queries)
	}
	if !captureSettingRE.MatchString(c.Setting) {
		return fmt.Errorf("go.projection_capture.setting %q is not a setting a projection reads: use two or more lowercase identifiers joined by dots", c.Setting)
	}
	if c.Pool != "" && !capturePoolRE.MatchString(c.Pool) {
		return fmt.Errorf("go.projection_capture.pool %q is not a projection pool: use a snake_case identifier, or leave it out", c.Pool)
	}
	return nil
}

// The values of the [go] keys.
const (
	GoOn           = "on"
	GoOff          = "off"
	GoOptionalOmit = "omit"
	GoOptionalKeep = "keep"
	GoEnvParse     = "parse"
	GoEnvStrconv   = "strconv"
	GoSelectAll    = "all"
	GoSelectOwn    = "own"

	GoFindTotalUnlessSkipped = "unless_skipped"
	GoFindTotalWithTotal     = "with_total"

	GoEnumJSONStrict         = "strict"
	GoEnumJSONLenient        = "lenient"
	GoJSONListNullRefuse     = "refuse"
	GoJSONListNullKeep       = "keep"
	GoListNullRefuse         = "refuse"
	GoORMUUIDInPlaceholders  = "placeholders"
	GoORMUUIDInArray         = "array"
	GoORMUpsertsOn           = "on"
	GoORMUpsertsOff          = "off"
	GoORMFindPageOn          = "on"
	GoORMFindPageOff         = "off"
	GoListNullZero           = "zero"
	GoOptionalJSONNullValue  = "value"
	GoOptionalJSONNullAbsent = "absent"
	GoTaggedUnionStructural  = "structural"
	GoTaggedUnionTag         = "tag"
	GoUnionMemberPickRead    = "read"
	GoUnionMemberPickDecode  = "decode"
	GoScalarErrorsRule       = "rule"
	GoScalarErrorsCore       = "core"
	GoScalarErrorsBoth       = "both"
)

func defaultGoConfig() GoConfig {
	return GoConfig{
		LimitConstants: GoOff,
		OptionalZero:   GoOptionalOmit,

		ValidateJSONScalars:  GoOn,
		DecodeStateFields:    GoOn,
		JSONListNullElements: GoJSONListNullRefuse,
		ListNullElements:     GoListNullRefuse,
		OptionalJSONNull:     GoOptionalJSONNullValue,

		EnvNumberScalars:     GoEnvParse,
		ORMDefaultSelection:  GoSelectAll,
		ORMFindTotal:         GoFindTotalUnlessSkipped,
		ORMUUIDIn:            GoORMUUIDInPlaceholders,
		ORMUpserts:           GoORMUpsertsOn,
		ORMFindPage:          GoORMFindPageOn,
		ORMQueryPackage:      GoOff,
		EnumTextMethods:      GoOff,
		EnumsPackage:         GoOff,
		EnumJSON:             GoEnumJSONStrict,
		RequiredEnumOmitZero: GoOn,
		TaggedUnionDecode:    GoTaggedUnionStructural,
		UnionMemberPick:      GoUnionMemberPickRead,
		ScalarErrors:         GoScalarErrorsRule,
	}
}

// fill gives each empty key its default.
func (c *GoConfig) fill(d GoConfig, fill func(dst *string, def string)) {
	fill(&c.LimitConstants, d.LimitConstants)
	fill(&c.OptionalZero, d.OptionalZero)
	fill(&c.ValidateJSONScalars, d.ValidateJSONScalars)
	fill(&c.DecodeStateFields, d.DecodeStateFields)
	fill(&c.JSONListNullElements, d.JSONListNullElements)
	fill(&c.ListNullElements, d.ListNullElements)
	fill(&c.OptionalJSONNull, d.OptionalJSONNull)
	fill(&c.EnvNumberScalars, d.EnvNumberScalars)
	fill(&c.ORMDefaultSelection, d.ORMDefaultSelection)
	fill(&c.ORMFindTotal, d.ORMFindTotal)
	fill(&c.ORMUUIDIn, d.ORMUUIDIn)
	fill(&c.ORMUpserts, d.ORMUpserts)
	fill(&c.ORMFindPage, d.ORMFindPage)
	fill(&c.ORMQueryPackage, d.ORMQueryPackage)
	fill(&c.EnumTextMethods, d.EnumTextMethods)
	fill(&c.EnumsPackage, d.EnumsPackage)
	fill(&c.EnumJSON, d.EnumJSON)
	fill(&c.RequiredEnumOmitZero, d.RequiredEnumOmitZero)
	fill(&c.TaggedUnionDecode, d.TaggedUnionDecode)
	fill(&c.UnionMemberPick, d.UnionMemberPick)
	fill(&c.ScalarErrors, d.ScalarErrors)
}

// check refuses a value the [go] table does not take.
func (c GoConfig) check() error {
	for _, kv := range [][2]string{{"limit_constants", c.LimitConstants}, {"enum_text_methods", c.EnumTextMethods}, {"enums_package", c.EnumsPackage}, {"required_enum_omitzero", c.RequiredEnumOmitZero}, {"orm_query_package", c.ORMQueryPackage}} {
		if kv[1] != "" && kv[1] != GoOn && kv[1] != GoOff {
			return fmt.Errorf("go.%s is %q: use %q or %q", kv[0], kv[1], GoOn, GoOff)
		}
	}
	if c.OptionalZero != "" && c.OptionalZero != GoOptionalOmit && c.OptionalZero != GoOptionalKeep {
		return fmt.Errorf("go.optional_zero is %q: use %q or %q", c.OptionalZero, GoOptionalOmit, GoOptionalKeep)
	}
	for _, kv := range [][2]string{{"validate_json_scalars", c.ValidateJSONScalars}, {"decode_state_fields", c.DecodeStateFields}} {
		if kv[1] != "" && kv[1] != GoOn && kv[1] != GoOff {
			return fmt.Errorf("go.%s is %q: use %q or %q", kv[0], kv[1], GoOn, GoOff)
		}
	}
	if c.JSONListNullElements != "" && c.JSONListNullElements != GoJSONListNullRefuse && c.JSONListNullElements != GoJSONListNullKeep {
		return fmt.Errorf("go.json_list_null_elements is %q: use %q or %q", c.JSONListNullElements, GoJSONListNullRefuse, GoJSONListNullKeep)
	}
	if c.ListNullElements != "" && c.ListNullElements != GoListNullRefuse && c.ListNullElements != GoListNullZero {
		return fmt.Errorf("go.list_null_elements is %q: use %q or %q", c.ListNullElements, GoListNullRefuse, GoListNullZero)
	}
	if c.OptionalJSONNull != "" && c.OptionalJSONNull != GoOptionalJSONNullValue && c.OptionalJSONNull != GoOptionalJSONNullAbsent {
		return fmt.Errorf("go.optional_json_null is %q: use %q or %q", c.OptionalJSONNull, GoOptionalJSONNullValue, GoOptionalJSONNullAbsent)
	}
	if c.EnvNumberScalars != "" && c.EnvNumberScalars != GoEnvParse && c.EnvNumberScalars != GoEnvStrconv {
		return fmt.Errorf("go.env_number_scalars is %q: use %q or %q", c.EnvNumberScalars, GoEnvParse, GoEnvStrconv)
	}
	if c.ORMDefaultSelection != "" && c.ORMDefaultSelection != GoSelectAll && c.ORMDefaultSelection != GoSelectOwn {
		return fmt.Errorf("go.orm_default_selection is %q: use %q or %q", c.ORMDefaultSelection, GoSelectAll, GoSelectOwn)
	}
	if c.ORMFindPage != "" && c.ORMFindPage != GoORMFindPageOn && c.ORMFindPage != GoORMFindPageOff {
		return fmt.Errorf("go.orm_find_page is %q: use %q or %q", c.ORMFindPage, GoORMFindPageOn, GoORMFindPageOff)
	}
	if c.ORMUpserts != "" && c.ORMUpserts != GoORMUpsertsOn && c.ORMUpserts != GoORMUpsertsOff {
		return fmt.Errorf("go.orm_upserts is %q: use %q or %q", c.ORMUpserts, GoORMUpsertsOn, GoORMUpsertsOff)
	}
	if c.ORMUUIDIn != "" && c.ORMUUIDIn != GoORMUUIDInPlaceholders && c.ORMUUIDIn != GoORMUUIDInArray {
		return fmt.Errorf("go.orm_uuid_in is %q: use %q or %q", c.ORMUUIDIn, GoORMUUIDInPlaceholders, GoORMUUIDInArray)
	}
	if c.ORMFindTotal != "" && c.ORMFindTotal != GoFindTotalUnlessSkipped && c.ORMFindTotal != GoFindTotalWithTotal {
		return fmt.Errorf("go.orm_find_total is %q: use %q or %q", c.ORMFindTotal, GoFindTotalUnlessSkipped, GoFindTotalWithTotal)
	}
	if c.EnumJSON != "" && c.EnumJSON != GoEnumJSONStrict && c.EnumJSON != GoEnumJSONLenient {
		return fmt.Errorf("go.enum_json is %q: use %q or %q", c.EnumJSON, GoEnumJSONStrict, GoEnumJSONLenient)
	}
	if c.ORMRelationFilterSuffix != "" && !goSuffixRE.MatchString(c.ORMRelationFilterSuffix) {
		return fmt.Errorf("go.orm_relation_filter_suffix is %q: use ASCII letters and digits, starting with an upper-case letter, or leave it out", c.ORMRelationFilterSuffix)
	}
	if c.TaggedUnionDecode != "" && c.TaggedUnionDecode != GoTaggedUnionStructural && c.TaggedUnionDecode != GoTaggedUnionTag {
		return fmt.Errorf("go.tagged_union_decode is %q: use %q or %q", c.TaggedUnionDecode, GoTaggedUnionStructural, GoTaggedUnionTag)
	}
	if c.UnionMemberPick != "" && c.UnionMemberPick != GoUnionMemberPickRead && c.UnionMemberPick != GoUnionMemberPickDecode {
		return fmt.Errorf("go.union_member_pick is %q: use %q or %q", c.UnionMemberPick, GoUnionMemberPickRead, GoUnionMemberPickDecode)
	}
	if c.ScalarErrors != "" && c.ScalarErrors != GoScalarErrorsRule && c.ScalarErrors != GoScalarErrorsCore && c.ScalarErrors != GoScalarErrorsBoth {
		return fmt.Errorf("go.scalar_errors is %q: use %q, %q or %q", c.ScalarErrors, GoScalarErrorsRule, GoScalarErrorsCore, GoScalarErrorsBoth)
	}
	if name := c.RequiredKeysMethod; name != "" {
		if !goIdentifierRE.MatchString(name) {
			return fmt.Errorf("go.required_keys_method is %q: use an exported Go identifier, such as \"RequiredKeys\", or leave it out", name)
		}
		if slices.Contains(RequiredKeysReserved, name) {
			return fmt.Errorf("go.required_keys_method is %q: the Go types already write a method of that name on their structs; pick another name", name)
		}
	}
	return c.ProjectionCapture.check()
}

// RequiredKeysReserved are the exported methods the Go types package
// writes on a struct of its own, which go.required_keys_method may not
// name. An input type's To<Output> conversion and a field's name, which
// depend on the schema, are refused when the types are generated.
var RequiredKeysReserved = []string{
	"FromJSON", "FromJSONNonStrict", "FromMap", "FromMapStrict", "FromYAML", "FromYAMLNonStrict",
	"JSONFieldNames", "MarshalJSON", "MaskSecrets", "ToMap", "UnmarshalJSON", "Validate", "VariantFields",
}

// WritesRequiredKeysMethod reports whether required_keys_method names a
// method.
func (c GoConfig) WritesRequiredKeysMethod() bool { return c.RequiredKeysMethod != "" }

// WritesLimitConstants reports whether limit_constants is "on".
func (c GoConfig) WritesLimitConstants() bool { return c.LimitConstants == GoOn }

// KeepsOptionalZero reports whether optional_zero is "keep".
func (c GoConfig) KeepsOptionalZero() bool { return c.OptionalZero == GoOptionalKeep }

// ValidatesJSONScalars reports whether validate_json_scalars is "on".
func (c GoConfig) ValidatesJSONScalars() bool { return c.ValidateJSONScalars != GoOff }

// WritesDecodeStateFields reports whether decode_state_fields is "on".
func (c GoConfig) WritesDecodeStateFields() bool { return c.DecodeStateFields != GoOff }

// WritesQueryPackage reports whether orm_query_package is "on".
func (c GoConfig) WritesQueryPackage() bool { return c.ORMQueryPackage == GoOn }

// OmitsFindPage reports whether orm_find_page is "off".
func (c GoConfig) OmitsFindPage() bool { return c.ORMFindPage == GoORMFindPageOff }

// OmitsUpserts reports whether orm_upserts is "off".
func (c GoConfig) OmitsUpserts() bool { return c.ORMUpserts == GoORMUpsertsOff }

// BindsUUIDSetsAsArray reports whether orm_uuid_in is "array".
func (c GoConfig) BindsUUIDSetsAsArray() bool { return c.ORMUUIDIn == GoORMUUIDInArray }

// ZeroesNullListElements reports whether list_null_elements is "zero".
func (c GoConfig) ZeroesNullListElements() bool {
	return c.ListNullElements == GoListNullZero
}

// KeepsNullJSONListElements reports whether json_list_null_elements is
// "keep".
func (c GoConfig) KeepsNullJSONListElements() bool {
	return c.JSONListNullElements == GoJSONListNullKeep
}

// ReadsOptionalJSONNullAsAbsent reports whether optional_json_null is
// "absent".
func (c GoConfig) ReadsOptionalJSONNullAsAbsent() bool {
	return c.OptionalJSONNull == GoOptionalJSONNullAbsent
}

// ParsesEnvNumbersWithStrconv reports whether env_number_scalars is
// "strconv".
func (c GoConfig) ParsesEnvNumbersWithStrconv() bool { return c.EnvNumberScalars == GoEnvStrconv }

// ReadsOwnByDefault reports whether orm_default_selection is "own".
func (c GoConfig) ReadsOwnByDefault() bool { return c.ORMDefaultSelection == GoSelectOwn }

// CountsOnlyWithTotal reports whether orm_find_total is "with_total".
func (c GoConfig) CountsOnlyWithTotal() bool { return c.ORMFindTotal == GoFindTotalWithTotal }

// WritesEnumTextMethods reports whether enum_text_methods is "on".
func (c GoConfig) WritesEnumTextMethods() bool { return c.EnumTextMethods == GoOn }

// WritesEnumsPackage reports whether enums_package is "on".
func (c GoConfig) WritesEnumsPackage() bool { return c.EnumsPackage == GoOn }

// DecodesEnumsLeniently reports whether enum_json is "lenient".
func (c GoConfig) DecodesEnumsLeniently() bool { return c.EnumJSON == GoEnumJSONLenient }

// OmitsUnsetRequiredEnums reports whether required_enum_omitzero is "on",
// its default, which an unfilled table also holds.
func (c GoConfig) OmitsUnsetRequiredEnums() bool { return c.RequiredEnumOmitZero != GoOff }

// ReportsCoreScalarErrors reports whether scalar_errors is "core" or "both":
// the scalar library's errors are reported whenever it refuses a value.
func (c GoConfig) ReportsCoreScalarErrors() bool {
	return c.ScalarErrors == GoScalarErrorsCore || c.ScalarErrors == GoScalarErrorsBoth
}

// DecodesTaggedUnionsByTag reports whether tagged_union_decode is "tag".
func (c GoConfig) DecodesTaggedUnionsByTag() bool { return c.TaggedUnionDecode == GoTaggedUnionTag }

// PicksUnionMembersByDecode reports whether union_member_pick is "decode".
func (c GoConfig) PicksUnionMembersByDecode() bool {
	return c.UnionMemberPick == GoUnionMemberPickDecode
}

// ScalarGoValidationPackage is the import path of the scalar library's
// validation package, which the enums package of go.enums_package takes
// ValidationError from: the package validation of ScalarGoModule.
func (n Naming) ScalarGoValidationPackage() string {
	return n.ScalarGoModule + "/validation"
}
