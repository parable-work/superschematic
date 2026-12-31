package pysdkgen

import (
	"embed"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"text/template"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/patterndialect"
	"github.com/parable-work/superschematic/internal/generator/pygen"
	"github.com/parable-work/superschematic/internal/generator/toolsutil"
	ir "github.com/parable-work/superschematic/ir"
)

var pythonKeywords = map[string]struct{}{
	"false": {}, "none": {}, "true": {}, "and": {}, "as": {}, "assert": {},
	"async": {}, "await": {}, "break": {}, "class": {}, "continue": {}, "def": {},
	"del": {}, "elif": {}, "else": {}, "except": {}, "finally": {}, "for": {},
	"from": {}, "global": {}, "if": {}, "import": {}, "in": {}, "is": {},
	"lambda": {}, "nonlocal": {}, "not": {}, "or": {}, "pass": {}, "raise": {},
	"return": {}, "try": {}, "while": {}, "with": {}, "yield": {}, "match": {},
	"case": {},
}

var (
	nonIdentifierPattern = regexp.MustCompile(`[^a-zA-Z0-9_]+`)
	segmentPattern       = regexp.MustCompile(`[^a-zA-Z0-9]+`)
	camelBoundaryPattern = regexp.MustCompile(`([a-z0-9])([A-Z])`)
)

//go:embed templates/*.tmpl
var templatesFS embed.FS

// SDKOutput contains all generated Python SDK metadata.
type SDKOutput struct {
	SchemaName     string
	Author         string // manifest author, from Naming.PackageAuthor
	PackageName    string
	TypesPackage   string
	SDKClassName   string
	Namespaces     []NamespaceInfo
	HasAuth        bool
	HasPushDevices bool
	HasPathParams  bool // Gates path_segment in client.py, which encodes a path parameter value.
	// HasFilteredEndpoints gates FilterField and filter_query_params in
	// client.py, which write an operation's typed filter in the bracket
	// form (D106).
	HasFilteredEndpoints bool
	// HasExports gates export_rows in client.py, which reads an export
	// (#820).
	HasExports bool
	// HasUnsetArgs gates the Unset type and its UNSET sentinel in client.py
	// and __init__.py, the default of an argument that keeps null
	// (ScalarArg.KeepsNull).
	HasUnsetArgs bool
	// HasPagedEndpoints gates page.py, its Page model, and the export of
	// Page from __init__.py, for an operation that pages (D60).
	HasPagedEndpoints bool
	// HasSubscribableEndpoints gates SubscribeOptions and SyncHTTPClient.subscribe
	// for @subscribable GET read operations (#696).
	HasSubscribableEndpoints bool
	// HasShareLinks gates ClientConfig.share_link, for an API some of whose
	// operations a share link alone reaches (#1360).
	HasShareLinks bool
	// HasOperationTimeouts gates operation_timeout_seconds of
	// SyncHTTPClient.request, for an operation that may take longer than the
	// client's 30 seconds (EndpointInfo.ClientTimeout).
	HasOperationTimeouts bool
	// MultiplexWebSocketPath is outputs.api.subscriptions.multiplexWebSocket (#927).
	MultiplexWebSocketPath string
	// RaisesReaderErrors is python.sdk_response_errors = "reader": a
	// response value its output type cannot read raises the reader's own
	// error, not SDKError.
	RaisesReaderErrors bool
	Timestamp          string
	Version            string
}

// NamespaceInfo represents a namespace with its endpoints for the Python SDK.
type NamespaceInfo struct {
	Name                string
	ModuleName          string
	ClassName           string
	AccessorName        string
	IsScopedNS          bool
	ScopeParamName      string
	ScopeParamType      string
	scopeParamOriginal  string
	Endpoints           []EndpointInfo
	Imports             []string
	HasAuth             bool
	HasEncryptedPayload bool
	// HasFilteredEndpoints gates the imports of FilterField and
	// filter_query_params, for an operation that takes a filter (D106).
	HasFilteredEndpoints bool
	// HasSortedEndpoints gates Literal, Sequence, Union for typed SortBy aliases (D60, amended).
	HasSortedEndpoints bool
	// HasExports gates the Iterator import, for an export (#820).
	HasExports bool
	// HasBinaryStream gates the BinaryStream import, for an
	// @httpBinaryStream operation (D167).
	HasBinaryStream bool

	// HasListOfListsArgs gates the _validate_list_of_lists_argument helper
	// and HasListOfListsModelOutput the _coerce_list_of_lists_response
	// helper of the namespace class.
	HasListOfListsArgs        bool
	HasListOfListsModelOutput bool
	// HasMapModelOutput gates the _coerce_map_response helper, for a map
	// response of a model or a union (EndpointInfo.OutputIsMap): it reads
	// each value at data[key], and data that is not a map raises SDKError.
	HasMapModelOutput bool
	// HasMapArgs gates the _validate_map_argument helper, for a map body
	// argument (ScalarArg.IsMap).
	HasMapArgs bool
	// HasQueryLists gates the _validate_query_list, _query_list_value and
	// _query_list_item helpers of the namespace class, and their Enum
	// import, for a list query parameter.
	HasQueryLists bool
	// HasDigitArgRules gates the _validate_digit_rules helper of the
	// namespace class, for decimal precision/scale and vector dimensions
	// on operation arguments (D84).
	HasDigitArgRules bool
	// HasMemberRules gates the _validate_member helper of the namespace
	// class, for a query parameter that may hold a part of its enum.
	HasMemberRules bool
	// HasPathParams gates the path_segment import, for an endpoint whose
	// path takes a value.
	HasPathParams bool
	// HasUnsetArgs gates the UNSET and Unset imports, for an argument that
	// keeps null (ScalarArg.KeepsNull).
	HasUnsetArgs bool
	// JSONValueTypes are the types of the values of the namespace's
	// JSON-valued body arguments (ScalarArg.IsAnyJSON, IsStructuredJSON),
	// sorted. They gate _JSON_VALUE_TYPES: _validate_scalar_argument
	// refuses None as one of them, and reports a failure inside one at the
	// argument's path.
	JSONValueTypes []string
	// HasPagedEndpoints gates the imports of Page, Iterator and SDKError and
	// the _coerce_page helper, for an operation that pages (D60).
	HasPagedEndpoints bool
	// HasSubscribableEndpoints gates Iterator and SubscribeOptions imports
	// for @subscribable operations (#696).
	HasSubscribableEndpoints bool
	// HasIdempotentEndpoints gates the import of uuid, for the key a
	// method of an @idempotent operation makes (D140).
	HasIdempotentEndpoints bool
	// PageType is the name the namespace gives the SDK's Page: Page, or
	// SDKPage when the namespace imports a schema type named Page, which
	// would rebind the name for a type checker, as the TypeScript SDK
	// names it.
	PageType string
	// UnionOutputTypes are the unions the namespace's operations answer
	// with (EndpointInfo.OutputIsUnion), sorted. They gate
	// _UNION_OUTPUT_TYPES and _union_reader: the types package's alias of
	// a union has no from_dict_non_strict, so _coerce_response reads one
	// through a pydantic TypeAdapter of it.
	UnionOutputTypes []string
	// UnionArgumentTypes are the unions the namespace's arguments hold,
	// alone or in a list or a map, sorted. They gate
	// _UNION_ARGUMENT_TYPES and _validate_union_argument: a union argument
	// is read as the member the union picks, as a union response is, and
	// checked by the member's rules.
	UnionArgumentTypes []string
	// Members are the namespace's properties that hold the operations of
	// a table's behavior uses (D103), one per use: sdk.order.status.
	// Their endpoints are not in Endpoints.
	Members []MemberInfo
}

// MemberInfo is a namespace's property holding the operations of one
// behavior use (D103), a class of its own in the namespace's module.
type MemberInfo struct {
	// FieldName is the property, the use's name in snake_case
	// (payment_status).
	FieldName string
	// ClassName is the property's class (ShipmentPaymentStatusOperations).
	ClassName string
	// Use, Type and Behavior are the use's id, its table and its
	// behavior.
	Use, Type, Behavior string
	// Doc is the class's and the property's docstring: "The operations
	// of Order's status, a Workflow (D103)."
	Doc string
	// Endpoints are the use's operations, each method named for its
	// operation (transition).
	Endpoints []EndpointInfo
}

// AllEndpoints returns the namespace's own endpoints and then each
// member's.
func (n NamespaceInfo) AllEndpoints() []EndpointInfo {
	out := append([]EndpointInfo(nil), n.Endpoints...)
	for _, member := range n.Members {
		out = append(out, member.Endpoints...)
	}
	return out
}

// namespaceTemplateData is the data namespace.tmpl renders a namespace's
// module from.
type namespaceTemplateData struct {
	SDK       *SDKOutput
	Namespace NamespaceInfo
}

// FilterMaxGroups is the most groups a filter's or may list (#816), which
// a filter's type that takes groups documents.
func (namespaceTemplateData) FilterMaxGroups() int { return ir.FilterMaxGroups }

// MemberData is the template's data for a member's class: the namespace
// with the member's class and endpoints as its own, unscoped, since a
// member takes no scope. It keeps the namespace's helpers, which its
// methods call.
func (d namespaceTemplateData) MemberData(member MemberInfo) namespaceTemplateData {
	ns := d.Namespace
	ns.ClassName = member.ClassName
	ns.Endpoints = member.Endpoints
	ns.Members = nil
	ns.IsScopedNS, ns.ScopeParamName, ns.ScopeParamType = false, "", ""
	return namespaceTemplateData{SDK: d.SDK, Namespace: ns}
}

// EndpointInfo represents a single API endpoint for the Python SDK.
type EndpointInfo struct {
	MethodName string
	HTTPMethod string
	// PathTemplate is the inside of the string literal the method's path
	// is: an f-string when PathIsFString, a {path_segment(name)} for each
	// path parameter, and the path's text escaped (pygen.Escape,
	// pygen.EscapeFString).
	PathTemplate         string
	PathIsFString        bool
	Description          string
	InputType            string
	OutputTypeHint       string
	OutputModelName      string // Bare type name when output is an importable model or union; empty otherwise.
	OutputIsArray        bool
	HasInput             bool
	InputRequired        bool
	RequiresAuth         bool
	PathParams           []PathParam
	QueryParams          []QueryParam
	HasQueryParams       bool
	ScalarArgs           []ScalarArg
	HasScalarArgs        bool
	HasRequestBody       bool
	HasEncryptedBody     bool
	HasFileUpload        bool
	HasRequiredFileField bool
	FileUploadFields     []FileUploadField
	FilesTypeName        string
	MultipartStripKeys   []string
	MethodParams         []MethodParam
	// Filter is the operation's FilterBy (D106), nil for an operation
	// without one. Its method takes the filter typed, by keyword alone
	// under the argument's name: FilterTypeName (ListPartsFilter), a
	// TypedDict with a member per field in FilterFields, each a value, for
	// equality, or the field's operators. FilterFieldsName names the
	// module's tuple of the fields (_LIST_PARTS_FILTER_FIELDS), by which
	// filter_query_params writes the filter in the bracket form;
	// <method>_all sends it with every page, since a cursor carries none.
	Filter           *apigen.FilterInfo
	FilterTypeName   string
	FilterFieldsName string
	FilterFields     []FilterField
	// Sort is the operation's SortBy (D60, amended), paged or unpaged.
	Sort             *apigen.PageSort
	SortTermTypeName string
	SortTypeName     string
	SortTermLiterals string
	// FileDownload marks a FileDownload result (D81): the method returns
	// the client's DownloadedFile, the bytes and the filename.
	FileDownload bool
	// BinaryStreamContentType is the media type an @httpBinaryStream
	// operation streams its success body as (D167), "" for every other:
	// the method returns the client's BinaryStream, unread.
	BinaryStreamContentType string
	// Export marks an export (#820): the method yields the rows the
	// stream's lines hold.
	Export bool
	// Idempotent marks an @idempotent operation (D140): the method takes
	// idempotency_key and sends it as Idempotency-Key, or a UUID it makes.
	Idempotent bool
	// ClientTimeout is how many seconds the client waits for an attempt when
	// neither the call nor ClientConfig says it
	// (apigen.EndpointInfo.ClientTimeout), 0 for its default.
	ClientTimeout int

	// OutputIsArrayOfArrays marks a T[][] response; OutputIsArray is also
	// set.
	OutputIsArrayOfArrays bool
	// OutputIsMap marks a map response (dict[str, T], or, with
	// OutputIsArray, dict[str, list[T]]), coerced value by value.
	OutputIsMap bool

	// OutputIsUnion marks a response of a union (apigen.APIOutput.TypeUnions),
	// OutputModelName, which the SDK reads as the member the union's alias
	// picks, at each list level and in a page's items.
	OutputIsUnion bool

	// Paged marks an operation that pages its list (D60): the method takes
	// cursor and limit, the last of its query parameters, and returns
	// Page[ItemTypeHint], OutputTypeHint; AllMethodName, <method>_all,
	// yields every item, asking for each page with the last one's next.
	Paged         bool
	ItemTypeHint  string
	AllMethodName string

	// Subscribable carries @subscribable configuration (#696) and
	// SubscribeMethodName is subscribe_<method>.
	Subscribable        bool
	SubscribeMethodName string
	// SubscribeDecodesRow marks a delta subscription of a list or a page
	// (#927): each item frame carries one row, so subscribe_<method>
	// yields rows of SubscribeRowTypeHint, not the whole result.
	SubscribeDecodesRow  bool
	SubscribeRowTypeHint string
}

// PathParam represents a URL path parameter mapped to a Python identifier.
type PathParam struct {
	Name   string
	PyName string
	PyType string
}

// FilterField is one field of an operation's typed filter (D106).
type FilterField struct {
	// Name is the item's field, by its JSON name, as the wire names it in
	// filter[<name>]; PyName is the filter's member.
	Name   string
	PyName string
	// PyType is the type of one value of the field, as a query parameter
	// of its type has it; each value is validated as it before the request.
	PyType string
	// OperatorsTypeName names the TypedDict of the field's operators
	// (ListPartsFilterQuantity), and Operators are its members.
	OperatorsTypeName string
	Operators         []FilterOperator
}

// OperatorKeys is the tuple of the field's operators, as the filter names
// them, as a Python literal: ("eq", "ne", "in", "not_in", "is_null").
func (f FilterField) OperatorKeys() string {
	keys := make([]string, len(f.Operators))
	for i, operator := range f.Operators {
		keys[i] = strconv.Quote(operator.Key)
	}
	if len(keys) == 1 {
		return "(" + keys[0] + ",)"
	}
	return "(" + strings.Join(keys, ", ") + ")"
}

// FilterOperator is one operator of a filter's field: Key is the member
// of the field's operators, the wire's name but not_in for notIn and
// is_null for isNull, as the SDK names a member in snake_case, and PyType
// the type of its value.
type FilterOperator struct {
	Key    string
	PyType string
}

// QueryParam represents a query string parameter mapped to a Python identifier.
type QueryParam struct {
	Name     string
	PyName   string
	PyType   string // Full type including the list[] wrapper when IsArray is true
	Required bool

	// IsArray marks a list parameter (QueryParam<T[]>), typed list[T] and
	// sent as one comma-separated value, the form the Go route reads; an
	// empty list is left out. PyElementType is T, as which each item is
	// validated at name[i].
	IsArray       bool
	PyElementType string

	ir.ValueRules

	// EmptyIsAbsent marks a parameter whose empty value is left out, as
	// the route reads it: a paged operation's cursor (D60), which an empty
	// one would otherwise send for the first page.
	EmptyIsAbsent bool

	// Paging marks a paged operation's sort (D60, amended), cursor and
	// limit, and an operation's filter (D106), which its method takes by
	// keyword alone, after its own query parameters: a list that gains a
	// sort or a filter keeps its callers' arguments.
	Paging bool

	// FilterFieldsName marks the operation's filter (D106), the keyword
	// named for the FilterBy argument: PyType is the filter's TypedDict,
	// and this the module's tuple of its fields, by which the filter is
	// written in the bracket form rather than as one value.
	FilterFieldsName string
	// FilterGroups is set when the filter takes groups (#816), which
	// filter_query_params then writes under filter[or][n].
	FilterGroups bool

	// IsSort marks the operation's typed sort parameter (D60, amended):
	// accepts a single sort term literal or a sequence of sort terms,
	// serialized as comma-separated wire text.
	IsSort bool
}

// ScalarArg represents a scalar input argument for an endpoint.
type ScalarArg struct {
	Name          string
	PyName        string
	PyType        string // Full type including the list[] and dict[str, ] wrappers
	PyElementType string // Element type for per-element validation (only set when IsArray or IsMap is true)
	Required      bool
	IsArray       bool

	// IsArrayOfArrays marks a T[][] argument (PyType list[list[T]];
	// IsArray is also set): each inner list must be a list, and each
	// element is validated as PyElementType.
	IsArrayOfArrays bool

	ir.ValueRules

	// IsMap marks a map body argument (apigen.Param.IsMap), typed
	// dict[str, T], or dict[str, list[T]] with IsArray, as the Go route
	// decodes it (bodyargs.Map, bodyargs.MapOfLists). It is sent as a JSON
	// object of its validated values: each value, or each element of a
	// value, is validated as PyElementType at name[key] or name[key][i].
	IsMap bool

	// KeepsNull marks an optional single Generic.JSON body argument, whose
	// null is a value apart from absent (apigen.BodyArg.KeepNull). Its
	// default is UNSET: left out, it is not sent, and None sends null.
	KeepsNull bool

	// IsAnyJSON marks a Generic.JSON body argument (apigen.BodyArg.AnyJSON),
	// alone or in a list. Each value is any JSON value but null, typed as
	// the types package's alias of the scalar (GenericJSON) and sent as
	// that value. None is refused where null is not a value: a required
	// one and a list element.
	IsAnyJSON bool

	// IsStructuredJSON marks a body argument of a JSON object or array
	// scalar (apigen.BodyArg.StructuredJSON; Generic.StringMap,
	// Embedding.Vector), alone or in a list. Each value is typed as the
	// types package's alias of the scalar (GenericStringMap,
	// EmbeddingVector), which reads JSON text into the object or array it
	// holds, and is sent as validated, so the route gets the object or
	// array. None is refused as a required one and a list element.
	IsStructuredJSON bool
}

// isJSONValue reports whether each value of the argument is a JSON value
// typed as the types package's alias of its scalar.
func (a ScalarArg) isJSONValue() bool {
	return a.IsAnyJSON || a.IsStructuredJSON
}

// valueType is the Python type of one value of the argument: the element
// type of a list or a map, and the argument's type otherwise.
func (a ScalarArg) valueType() string {
	if a.IsArray || a.IsMap {
		return a.PyElementType
	}
	return a.PyType
}

// FileUploadField represents file upload field metadata for the Python SDK.
type FileUploadField struct {
	Name     string
	PyName   string
	Required bool
}

// MethodParam represents a single parameter declaration in a generated Python method signature.
type MethodParam struct {
	// Name is the parameter's Python name, which a paged operation's
	// <method>_all passes on by keyword.
	Name        string
	Declaration string

	// KeywordsFollow marks the first keyword-only parameter: the method
	// writes * before it.
	KeywordsFollow bool
}

// ToolUnavailableError is codegen's: an external tool missing from PATH,
// which codegen.IsToolUnavailable recognises.
type ToolUnavailableError = codegen.ToolUnavailableError

// IsToolUnavailable reports whether an error indicates a missing external tool.
func IsToolUnavailable(err error) bool {
	return codegen.IsToolUnavailable(err)
}

// Generate maps API output metadata to Python SDK metadata.
func Generate(apiOutput *apigen.APIOutput, packageName, typesPackage string, clock codegen.Clock) (*SDKOutput, error) {
	if apiOutput == nil || len(apiOutput.Endpoints) == 0 {
		return nil, nil
	}
	names := apiOutput.Naming.OrDefault()
	resolvedPackageName := resolvePythonSDKPackageName(packageName, apiOutput.SchemaName, names)
	resolvedTypesPackage := resolvePythonTypesPackageName(typesPackage, apiOutput.SchemaName, names)

	output := &SDKOutput{
		SchemaName:         apiOutput.SchemaName,
		PackageName:        resolvedPackageName,
		TypesPackage:       resolvedTypesPackage,
		SDKClassName:       toPythonClassName(apiOutput.SchemaName) + "SDK",
		Author:             names.PackageAuthor,
		Namespaces:         nil,
		HasAuth:            apiOutput.HasAuth,
		HasPushDevices:     apiOutput.Deps.Wiring != nil && apiOutput.Deps.Wiring.PushDevices,
		RaisesReaderErrors: names.Python.RaisesSDKReaderErrors(),
		Timestamp:          clock.RFC3339(),
		Version:            "1.0.0",
	}

	namespaceMap := make(map[string]*NamespaceInfo)
	importsByNamespace := make(map[string]map[string]struct{})
	jsonTypesByNamespace := make(map[string]map[string]struct{})
	unionsByNamespace := make(map[string]map[string]struct{})
	unionArgsByNamespace := make(map[string]map[string]struct{})
	// Each namespace's API endpoints, and the converted endpoints of its
	// behavior operations by handler, which its members hold (D103).
	apiEndpoints := make(map[string][]apigen.EndpointInfo)
	behaviorEndpoints := make(map[string]EndpointInfo)

	output.HasShareLinks = apiOutput.OpensToLinks()
	for _, endpoint := range apiOutput.Endpoints {
		if endpoint.IsWebhook {
			continue
		}
		namespaceName := endpoint.Namespace
		if namespaceName == "" {
			namespaceName = "root"
		}

		namespace, exists := namespaceMap[namespaceName]
		if !exists {
			namespace = &NamespaceInfo{
				Name:         namespaceName,
				ModuleName:   toPythonIdentifier(namespaceName),
				ClassName:    toPythonClassName(namespaceName) + "Namespace",
				AccessorName: toPythonIdentifier(namespaceName),
				Endpoints:    []EndpointInfo{},
				Imports:      []string{},
			}
			namespaceMap[namespaceName] = namespace
			importsByNamespace[namespaceName] = make(map[string]struct{})
			jsonTypesByNamespace[namespaceName] = make(map[string]struct{})
			unionsByNamespace[namespaceName] = make(map[string]struct{})
			unionArgsByNamespace[namespaceName] = make(map[string]struct{})
		}

		if endpoint.IsScopedEndpoint {
			namespace.IsScopedNS = true
			if namespace.scopeParamOriginal == "" {
				namespace.scopeParamOriginal = endpoint.ScopeParamName
			}
			namespace.ScopeParamName = toPythonIdentifier(namespace.scopeParamOriginal)
			if namespace.ScopeParamType == "" {
				namespace.ScopeParamType = pythonParamType(findPathParam(endpoint.PathParams, namespace.scopeParamOriginal))
			}
			if namespace.ScopeParamType == "" {
				namespace.ScopeParamType = "str"
			}
		}

		converted := convertEndpoint(endpoint, namespace.IsScopedNS, namespace.scopeParamOriginal)
		if _, isUnion := apiOutput.TypeUnions[endpoint.OutputType]; isUnion && converted.OutputModelName != "" {
			converted.OutputIsUnion = true
			unionsByNamespace[namespaceName][converted.OutputModelName] = struct{}{}
		}
		apiEndpoints[namespaceName] = append(apiEndpoints[namespaceName], endpoint)
		if marker := endpoint.BehaviorOperation(); marker != nil {
			// A behavior operation is a method of its use's member, named
			// for the operation (D103).
			converted.MethodName = toPythonIdentifier(codegen.ToSnakeCase(marker.Operation))
			behaviorEndpoints[endpoint.HandlerName] = converted
		} else {
			namespace.Endpoints = append(namespace.Endpoints, converted)
		}

		if endpoint.RequiresAuth {
			namespace.HasAuth = true
			output.HasAuth = true
		}
		if converted.HasEncryptedBody {
			namespace.HasEncryptedPayload = true
		}
		if converted.Filter != nil {
			namespace.HasFilteredEndpoints = true
			output.HasFilteredEndpoints = true
		}
		if converted.Sort != nil {
			namespace.HasSortedEndpoints = true
		}
		if converted.Export {
			namespace.HasExports = true
			output.HasExports = true
		} else if converted.BinaryStreamContentType != "" {
			namespace.HasBinaryStream = true
		}
		for _, arg := range endpoint.ScalarArgs {
			if _, isUnion := apiOutput.TypeUnions[arg.Type]; isUnion {
				unionArgsByNamespace[namespaceName][arg.Type] = struct{}{}
			}
		}
		for _, arg := range converted.ScalarArgs {
			if arg.IsArrayOfArrays {
				namespace.HasListOfListsArgs = true
			}
			if arg.IsMap {
				namespace.HasMapArgs = true
			}
			if arg.KeepsNull {
				namespace.HasUnsetArgs = true
				output.HasUnsetArgs = true
			}
			if arg.isJSONValue() {
				importsByNamespace[namespaceName][arg.valueType()] = struct{}{}
				jsonTypesByNamespace[namespaceName][arg.valueType()] = struct{}{}
			}
			if arg.ValidatePrecision != nil || arg.ValidateDimensions != nil {
				namespace.HasDigitArgRules = true
			}
		}
		for _, param := range converted.QueryParams {
			if param.IsArray {
				namespace.HasQueryLists = true
			}
			if param.ValidatePrecision != nil || param.ValidateDimensions != nil {
				namespace.HasDigitArgRules = true
			}
			if param.HasIn() {
				namespace.HasMemberRules = true
			}
		}
		if converted.PathIsFString {
			namespace.HasPathParams = true
			output.HasPathParams = true
		}
		if converted.OutputIsArrayOfArrays && converted.OutputModelName != "" {
			namespace.HasListOfListsModelOutput = true
		}
		if converted.OutputIsMap && converted.OutputModelName != "" {
			namespace.HasMapModelOutput = true
		}
		if converted.Paged {
			namespace.HasPagedEndpoints = true
			output.HasPagedEndpoints = true
		}
		if converted.Subscribable {
			namespace.HasSubscribableEndpoints = true
			output.HasSubscribableEndpoints = true
		}
		if converted.Idempotent {
			namespace.HasIdempotentEndpoints = true
		}
		if converted.ClientTimeout > 0 {
			output.HasOperationTimeouts = true
		}

		collectNamespaceImports(importsByNamespace[namespaceName], endpoint)
	}
	if apiOutput.HasMultiplexWebSocket() {
		output.MultiplexWebSocketPath = apiOutput.MultiplexWebSocketPath()
	}

	// Each namespace's behavior uses become its members (D103), checked
	// against its own operations.
	for _, name := range slices.Sorted(maps.Keys(apiEndpoints)) {
		endpoints := apiEndpoints[name]
		members, err := toolsutil.BehaviorMembers(name, endpoints)
		if err != nil {
			return nil, err
		}
		for _, member := range members {
			info := MemberInfo{
				FieldName: toPythonIdentifier(codegen.ToSnakeCase(member.Use)),
				ClassName: toPythonClassName(name) + codegen.ToPascalCase(member.Use) + "Operations",
				Use:       member.Use, Type: member.Type, Behavior: member.Behavior,
				Doc: toolsutil.BehaviorMemberDoc(member.Type, member.Use, member.Behavior),
			}
			for _, ep := range member.Endpoints {
				info.Endpoints = append(info.Endpoints, behaviorEndpoints[ep.HandlerName])
			}
			namespaceMap[name].Members = append(namespaceMap[name].Members, info)
		}
	}

	for name, importSet := range importsByNamespace {
		namespaceMap[name].Imports = slices.Sorted(maps.Keys(importSet))
	}
	for _, namespace := range namespaceMap {
		setPageType(namespace)
	}
	for name, jsonTypes := range jsonTypesByNamespace {
		if len(jsonTypes) > 0 {
			namespaceMap[name].JSONValueTypes = slices.Sorted(maps.Keys(jsonTypes))
		}
	}
	for name, unions := range unionsByNamespace {
		if len(unions) > 0 {
			namespaceMap[name].UnionOutputTypes = slices.Sorted(maps.Keys(unions))
		}
	}
	for name, unions := range unionArgsByNamespace {
		if len(unions) > 0 {
			namespaceMap[name].UnionArgumentTypes = slices.Sorted(maps.Keys(unions))
		}
	}

	namespaces := make([]NamespaceInfo, 0, len(namespaceMap))
	for _, namespace := range namespaceMap {
		sort.Slice(namespace.Endpoints, func(i, j int) bool {
			return namespace.Endpoints[i].MethodName < namespace.Endpoints[j].MethodName
		})
		namespaces = append(namespaces, *namespace)
	}
	sort.Slice(namespaces, func(i, j int) bool {
		return namespaces[i].Name < namespaces[j].Name
	})
	output.Namespaces = namespaces

	return output, nil
}

func collectNamespaceImports(target map[string]struct{}, endpoint apigen.EndpointInfo) {
	if endpoint.InputType != "" && shouldImportIRType(endpoint.InputType) {
		target[endpoint.InputType] = struct{}{}
	}
	if endpoint.OutputType != "" && shouldImportIRType(endpoint.OutputType) {
		target[endpoint.OutputType] = struct{}{}
	}
	if outputIsJSONValue(endpoint) {
		target[pythonJSONType(endpoint.OutputType)] = struct{}{}
	}
	params := [][]apigen.Param{endpoint.PathParams, endpoint.QueryParams, endpoint.ScalarArgs}
	if endpoint.Filter != nil {
		// A filter's values are typed as query parameters of their fields'
		// types are (D106).
		values := make([]apigen.Param, len(endpoint.Filter.Fields))
		for i, field := range endpoint.Filter.Fields {
			values[i] = field.Value.Param
		}
		params = append(params, values)
	}
	for _, params := range params {
		for _, param := range params {
			if param.Type != "" && !isPythonBuiltinType(pythonParamType(param)) {
				target[param.Type] = struct{}{}
			}
		}
	}
}

func convertEndpoint(endpoint apigen.EndpointInfo, isScopedNS bool, scopeParamOriginal string) EndpointInfo {
	pathParams := make([]PathParam, 0, len(endpoint.PathParams))
	for _, param := range endpoint.PathParams {
		if isScopedNS && param.Name == scopeParamOriginal {
			continue
		}
		pathParams = append(pathParams, PathParam{
			Name:   param.Name,
			PyName: toPythonIdentifier(param.Name),
			PyType: pythonParamType(param),
		})
	}

	sortTermTypeName := toPythonClassName(endpoint.Name) + "SortTerm"
	sortTypeName := toPythonClassName(endpoint.Name) + "Sort"
	var sortTermLiterals string
	if endpoint.Sort != nil {
		values := endpoint.Sort.Values()
		quoted := make([]string, len(values))
		for i, v := range values {
			quoted[i] = pygen.Quote(v)
		}
		sortTermLiterals = strings.Join(quoted, ", ")
	}
	queryParams := make([]QueryParam, 0, len(endpoint.QueryParams))
	for _, param := range endpoint.QueryParams {
		pyElementType := ""
		pyType := pythonParamType(param)
		if param.Sort != nil {
			pyType = sortTypeName
		} else if param.IsArray {
			pyElementType = pyType
			pyType = pythonListType(pyType, 1)
		}
		queryParams = append(queryParams, QueryParam{
			Name:          param.Name,
			PyName:        toPythonIdentifier(param.Name),
			PyType:        pyType,
			Required:      param.Required,
			IsArray:       param.IsArray,
			PyElementType: pyElementType,
			ValueRules:    param.ValueRules,
			Paging:        param.Sort != nil,
			IsSort:        param.Sort != nil,
		})
	}
	// The filter (D106) is a keyword after the operation's own query
	// parameters and its sort, before a page's cursor and limit.
	filterTypeName := toPythonClassName(endpoint.Name) + "Filter"
	filterFieldsName := "_" + strings.ToUpper(codegen.ToSnakeCase(filterTypeName)) + "_FIELDS"
	var filterFields []FilterField
	if endpoint.Filter != nil {
		filterFields = convertFilterFields(endpoint.Filter, filterTypeName)
		queryParams = append(queryParams, QueryParam{
			Name:             endpoint.Filter.Argument,
			PyName:           toPythonIdentifier(endpoint.Filter.Argument),
			PyType:           filterTypeName,
			Paging:           true,
			FilterFieldsName: filterFieldsName,
			FilterGroups:     endpoint.Filter.Or,
		})
	}
	if endpoint.Page != nil {
		queryParams = append(queryParams, pageQueryParams(endpoint.Page)...)
	}

	keepsNull := map[string]bool{}
	anyJSON := map[string]bool{}
	structuredJSON := map[string]bool{}
	for _, arg := range endpoint.BodyArgs {
		keepsNull[arg.Name] = arg.KeepNull
		anyJSON[arg.Name] = arg.AnyJSON
		structuredJSON[arg.Name] = arg.StructuredJSON != ""
	}
	// The SDK sends the scalar arguments where the route reads them: in the
	// body for every method but GET, where a Generic.JSON one is any JSON
	// value and a JSON object or array scalar one that object or array. In
	// the query string of a GET each stays the parameter's text. A map,
	// which only a body carries, is a dict of its values, each a list for a
	// map of lists.
	inBody := endpoint.ArgumentsInBody()
	scalarArgs := make([]ScalarArg, 0, len(endpoint.ScalarArgs))
	for _, arg := range endpoint.ScalarArgs {
		pyElementType := ""
		pyType := pythonParamType(arg)
		isAnyJSON := inBody && anyJSON[arg.Name]
		isStructuredJSON := inBody && structuredJSON[arg.Name]
		if isAnyJSON || isStructuredJSON {
			pyType = pythonJSONType(arg.Type)
		}
		if arg.IsArray || arg.IsMap {
			pyElementType = pyType
			pyType = pythonListType(pyType, arg.ArrayDepth())
		}
		if arg.IsMap {
			pyType = "dict[str, " + pyType + "]"
		}
		scalarArgs = append(scalarArgs, ScalarArg{
			Name:             arg.Name,
			PyName:           toPythonIdentifier(arg.Name),
			PyType:           pyType,
			PyElementType:    pyElementType,
			Required:         arg.Required,
			IsArray:          arg.IsArray,
			IsArrayOfArrays:  arg.IsArrayOfArrays,
			IsMap:            arg.IsMap,
			ValueRules:       arg.ValueRules,
			KeepsNull:        keepsNull[arg.Name],
			IsAnyJSON:        isAnyJSON,
			IsStructuredJSON: isStructuredJSON,
		})
	}

	fileFields := make([]FileUploadField, 0, len(endpoint.FileUploadFields))
	multipartStripKeys := make([]string, 0, len(endpoint.FileUploadFields)*2)
	seenStripKeys := map[string]struct{}{}
	for _, field := range endpoint.FileUploadFields {
		pythonFieldName := toPythonIdentifier(field.Name)
		fileFields = append(fileFields, FileUploadField{
			Name:     field.Name,
			PyName:   pythonFieldName,
			Required: field.Required,
		})
		for _, stripKey := range []string{field.Name, pythonFieldName} {
			if _, exists := seenStripKeys[stripKey]; exists {
				continue
			}
			seenStripKeys[stripKey] = struct{}{}
			multipartStripKeys = append(multipartStripKeys, stripKey)
		}
	}
	sort.Strings(multipartStripKeys)

	sdkPath := endpoint.Path
	sdkHTTPMethod := endpoint.Method
	pathTemplate, pathIsFString := convertPathToPythonTemplate(sdkPath, endpoint.PathParams, isScopedNS, scopeParamOriginal)
	hasEncryptedBody := endpoint.Encrypted && apigen.EncryptedBodyMethod(sdkHTTPMethod)
	// Endpoints with an explicit input object can require a JSON body even on GET
	// (for example, GET /api/users/events with UserEventsSearchInput).
	// Scalar-arg-only GET endpoints still use query parameters.
	hasRequestBody := endpoint.HasInput || (inBody && len(scalarArgs) > 0)
	hasFileUpload := endpoint.HasFileUpload && len(fileFields) > 0

	hasRequiredFileField := false
	for _, f := range fileFields {
		if f.Required {
			hasRequiredFileField = true
			break
		}
	}

	converted := EndpointInfo{
		MethodName:           toPythonIdentifier(endpoint.Name),
		HTTPMethod:           strings.ToUpper(sdkHTTPMethod),
		PathTemplate:         pathTemplate,
		PathIsFString:        pathIsFString,
		Description:          endpoint.Description,
		InputType:            endpoint.InputType,
		OutputTypeHint:       pythonOutputType(endpoint),
		OutputModelName:      outputModelName(endpoint.OutputType),
		OutputIsArray:        endpoint.OutputIsArray,
		HasInput:             endpoint.HasInput,
		InputRequired:        endpoint.InputRequired,
		RequiresAuth:         endpoint.RequiresAuth,
		PathParams:           pathParams,
		QueryParams:          queryParams,
		HasQueryParams:       len(queryParams) > 0,
		ScalarArgs:           scalarArgs,
		HasScalarArgs:        len(scalarArgs) > 0,
		HasRequestBody:       hasRequestBody,
		HasEncryptedBody:     hasEncryptedBody,
		HasFileUpload:        hasFileUpload,
		HasRequiredFileField: hasRequiredFileField,
		FileUploadFields:     fileFields,
		FilesTypeName:        toPythonClassName(endpoint.Name) + "Files",
		MultipartStripKeys:   multipartStripKeys,
		MethodParams:         buildMethodParams(pathParams, endpoint.HasInput, endpoint.InputType, scalarArgs, queryParams, hasFileUpload, hasRequiredFileField, toPythonClassName(endpoint.Name)+"Files", hasEncryptedBody, endpoint.Idempotent != nil),
		Idempotent:           endpoint.Idempotent != nil,
		ClientTimeout:        endpoint.ClientTimeout(),

		OutputIsArrayOfArrays: endpoint.OutputIsArrayOfArrays,
		OutputIsMap:           endpoint.OutputIsMap,
	}

	if converted.OutputTypeHint == "" {
		converted.OutputTypeHint = "Any"
	}
	if endpoint.FileDownload != nil {
		converted.FileDownload = true
		converted.OutputTypeHint = "DownloadedFile"
	}
	if endpoint.BinaryStream != nil {
		converted.BinaryStreamContentType = endpoint.BinaryStream.ContentType
		if endpoint.Exports() {
			converted.Export = true
			converted.OutputTypeHint = "Iterator[" + pythonPageItemType(endpoint) + "]"
		} else {
			converted.OutputTypeHint = "BinaryStream"
		}
	}
	if endpoint.Filter != nil {
		converted.Filter = endpoint.Filter
		converted.FilterTypeName = filterTypeName
		converted.FilterFieldsName = filterFieldsName
		converted.FilterFields = filterFields
	}
	if endpoint.Sort != nil {
		converted.Sort = endpoint.Sort
		converted.SortTermTypeName = sortTermTypeName
		converted.SortTypeName = sortTypeName
		converted.SortTermLiterals = sortTermLiterals
	}
	if endpoint.Page != nil {
		converted.Paged = true
		converted.ItemTypeHint = pythonPageItemType(endpoint)
		converted.OutputTypeHint = "Page[" + converted.ItemTypeHint + "]"
		converted.AllMethodName = converted.MethodName + "_all"
	}
	if endpoint.Subscribable != nil {
		converted.Subscribable = true
		converted.SubscribeMethodName = "subscribe_" + converted.MethodName
		if endpoint.Subscribable.IsDelta() && (endpoint.Page != nil || (endpoint.OutputArrayDepth() == 1 && !endpoint.OutputIsMap)) {
			converted.SubscribeDecodesRow = true
			converted.SubscribeRowTypeHint = pythonPageItemType(endpoint)
		}
	}

	return converted
}

// setPageType names the SDK's Page in a namespace that pages (D60): Page,
// or SDKPage when the namespace imports a schema type named Page, and
// each paged method's return type with it.
func setPageType(namespace *NamespaceInfo) {
	if !namespace.HasPagedEndpoints {
		return
	}
	namespace.PageType = "Page"
	if slices.Contains(namespace.Imports, "Page") {
		namespace.PageType = "SDKPage"
	}
	for i := range namespace.Endpoints {
		if endpoint := &namespace.Endpoints[i]; endpoint.Paged {
			endpoint.OutputTypeHint = namespace.PageType + "[" + endpoint.ItemTypeHint + "]"
		}
	}
}

// filterOperatorKey is the member of a field's operators for a wire
// operator: the wire's name, but not_in for notIn and is_null for isNull,
// as the SDK names a member in snake_case. in stays in: a member of a
// TypedDict is a string.
func filterOperatorKey(op string) string {
	switch op {
	case ir.FilterOpNotIn:
		return "not_in"
	case ir.FilterOpIsNull:
		return "is_null"
	}
	return op
}

// convertFilterFields are the members of an operation's typed filter
// (D106), in FilterBy's order: each field's value type, as a query
// parameter of its type has it, and the TypedDict of its operators, named
// for the filter and the field. eq, ne and the comparisons take a value,
// in and not_in a list of them, contains text and is_null a bool.
func convertFilterFields(filter *apigen.FilterInfo, filterTypeName string) []FilterField {
	fields := make([]FilterField, len(filter.Fields))
	for i, field := range filter.Fields {
		pyType := pythonParamType(field.Value.Param)
		operators := make([]FilterOperator, len(field.Operators))
		for j, op := range field.Operators {
			operandType := pyType
			switch op {
			case ir.FilterOpIn, ir.FilterOpNotIn:
				operandType = pythonListType(pyType, 1)
			case ir.FilterOpContains:
				operandType = "str"
			case ir.FilterOpIsNull:
				operandType = "bool"
			}
			operators[j] = FilterOperator{Key: filterOperatorKey(op), PyType: operandType}
		}
		fields[i] = FilterField{
			Name:              field.Name,
			PyName:            toPythonIdentifier(field.Name),
			PyType:            pyType,
			OperatorsTypeName: filterTypeName + toPythonClassName(field.Name),
			Operators:         operators,
		}
	}
	return fields
}

// pageQueryParams are a paged operation's two query parameters (D60),
// after its own and as optional as they are, and by keyword alone, as its
// sort is: cursor, the next of the page before, and limit, the most items
// the page holds. Each is checked before the request by the bounds the
// route reads it with, so a cursor or limit the route would refuse fails
// at its name; the route reads an empty cursor as none, so an empty one is
// left out, the first page.
func pageQueryParams(page *apigen.PageInfo) []QueryParam {
	maxLength := ir.PageCursorMaxLength
	minLimit, maxLimit := 1.0, float64(page.MaxLimit)
	return []QueryParam{
		{
			Name:              apigen.PageCursorParam,
			PyName:            apigen.PageCursorParam,
			PyType:            "str",
			ValidateMaxLength: &maxLength,
			ValidatePattern:   ir.PageCursorPattern,
			EmptyIsAbsent:     true,
			Paging:            true,
		},
		{
			Name:        apigen.PageLimitParam,
			PyName:      apigen.PageLimitParam,
			PyType:      "int",
			ValidateMin: &minLimit,
			ValidateMax: &maxLimit,
			Paging:      true,
		},
	}
}

// pythonPageItemType is the Python type of one item of a paged
// operation's list (D60): its output type without the list level the page
// holds it in.
func pythonPageItemType(endpoint apigen.EndpointInfo) string {
	depth := endpoint.OutputArrayDepth() - 1
	if outputIsJSONValue(endpoint) {
		return pythonListType(pythonJSONType(endpoint.OutputType), depth)
	}
	if hint := mapIRTypeToPythonTypeRef(endpoint.OutputType, depth); hint != "" {
		return hint
	}
	return "Any"
}

func buildMethodParams(
	pathParams []PathParam,
	hasInput bool,
	inputType string,
	scalarArgs []ScalarArg,
	queryParams []QueryParam,
	hasFileUpload bool,
	hasRequiredFileField bool,
	filesTypeName string,
	hasEncryptedBody bool,
	idempotent bool,
) []MethodParam {
	methodParams := make([]MethodParam, 0, len(pathParams)+len(scalarArgs)+len(queryParams)+6)

	for _, param := range pathParams {
		methodParams = append(methodParams, MethodParam{
			Name:        param.PyName,
			Declaration: fmt.Sprintf("%s: %s", param.PyName, param.PyType),
		})
	}

	if hasInput {
		methodParams = append(methodParams, MethodParam{
			Name:        "input_data",
			Declaration: fmt.Sprintf("input_data: %s", inputType),
		})
	}

	if hasFileUpload && hasRequiredFileField {
		methodParams = append(methodParams, MethodParam{
			Name:        "files",
			Declaration: fmt.Sprintf("files: %s", filesTypeName),
		})
	}

	for _, arg := range scalarArgs {
		if !arg.Required {
			continue
		}
		methodParams = append(methodParams, MethodParam{
			Name:        arg.PyName,
			Declaration: fmt.Sprintf("%s: %s", arg.PyName, arg.PyType),
		})
	}

	for _, param := range queryParams {
		if !param.Required {
			continue
		}
		methodParams = append(methodParams, MethodParam{
			Name:        param.PyName,
			Declaration: fmt.Sprintf("%s: %s", param.PyName, param.PyType),
		})
	}

	if hasFileUpload && !hasRequiredFileField {
		methodParams = append(methodParams, MethodParam{
			Name:        "files",
			Declaration: fmt.Sprintf("files: %s | None = None", filesTypeName),
		})
	}

	for _, arg := range scalarArgs {
		if arg.Required {
			continue
		}
		declaration := fmt.Sprintf("%s: %s | None = None", arg.PyName, arg.PyType)
		if arg.KeepsNull {
			declaration = fmt.Sprintf("%s: %s | None | Unset = UNSET", arg.PyName, arg.PyType)
		}
		methodParams = append(methodParams, MethodParam{Name: arg.PyName, Declaration: declaration})
	}

	// A paged operation's sort, cursor and limit, and an operation's filter
	// (D106), follow its own optional query parameters, by keyword alone
	// (D60, amended).
	keywords := false
	for _, paging := range []bool{false, true} {
		for _, param := range queryParams {
			if param.Required || param.Paging != paging {
				continue
			}
			methodParams = append(methodParams, MethodParam{
				Name:           param.PyName,
				Declaration:    fmt.Sprintf("%s: %s | None = None", param.PyName, param.PyType),
				KeywordsFollow: paging && !keywords,
			})
			keywords = keywords || paging
		}
	}

	if hasEncryptedBody {
		methodParams = append(methodParams, MethodParam{
			Name:        "options",
			Declaration: "options: EncryptedRequestOptions | None = None",
		})
	}

	if idempotent {
		// The Idempotency-Key of the call (D140): a UUID when left out.
		methodParams = append(methodParams, MethodParam{
			Name:        "idempotency_key",
			Declaration: "idempotency_key: str | None = None",
		})
	}

	methodParams = append(methodParams, MethodParam{
		Name:        "timeout_seconds",
		Declaration: "timeout_seconds: float | None = None",
	})

	methodParams = append(methodParams, MethodParam{
		Name:        "extra_headers",
		Declaration: "extra_headers: Mapping[str, str] | None = None",
	})

	return methodParams
}

// convertPathToPythonTemplate converts path with parameters to the body of
// a Python f-string. Each value goes through path_segment (client.py), which
// writes it as one percent-encoded path segment.
func convertPathToPythonTemplate(path string, pathParams []apigen.PathParam, isScopedNS bool, scopeParamOriginal string) (string, bool) {
	replacements := make(map[string]string, len(pathParams))
	for _, param := range pathParams {
		replacementName := toPythonIdentifier(param.Name)
		if isScopedNS && param.Name == scopeParamOriginal {
			replacementName = "self._" + replacementName
		}
		replacements["{"+param.Name+"}"] = "{path_segment(" + replacementName + ")}"
	}
	matches := pythonPathPlaceholder.FindAllStringIndex(path, -1)
	isFString := false
	for _, m := range matches {
		if _, ok := replacements[path[m[0]:m[1]]]; ok {
			isFString = true
		}
	}
	if !isFString {
		return pygen.Escape(path), false
	}
	// The text between the placeholders is schema text, written as the
	// f-string reads it as text (pygen.EscapeFString).
	var b strings.Builder
	at := 0
	for _, m := range matches {
		replacement, ok := replacements[path[m[0]:m[1]]]
		if !ok {
			continue
		}
		b.WriteString(pygen.EscapeFString(path[at:m[0]]) + replacement)
		at = m[1]
	}
	b.WriteString(pygen.EscapeFString(path[at:]))
	return b.String(), true
}

// pythonPathPlaceholder matches a {name} placeholder of an operation's path.
var pythonPathPlaceholder = regexp.MustCompile(`\{[^{}/]+\}`)

func resolvePythonTypesPackageName(configuredPackageName, schemaName string, names naming.Naming) string {
	packageName := strings.ReplaceAll(strings.TrimSpace(configuredPackageName), "-", "_")
	if packageName != "" {
		return packageName
	}
	return names.PythonTypesModule(strings.ReplaceAll(schemaName, "-", "_"))
}

func resolvePythonSDKPackageName(configuredPackageName, schemaName string, names naming.Naming) string {
	packageName := strings.ReplaceAll(strings.TrimSpace(configuredPackageName), "-", "_")
	if packageName != "" {
		return packageName
	}
	return names.PythonSDKModule(strings.ReplaceAll(schemaName, "-", "_"))
}

// pythonParamType maps a path parameter, query parameter or scalar
// argument (the element type of a list one) to its Python type from
// apigen's parse flags, which follow the scalar's schema definition, so
// the SDK sends the value the Go route parses: a scalar the route parses
// as an integer is int, as a float float, as a boolean bool, and a UUID,
// date-time or string one str. An enum, an object type, a string-backed
// scalar and a Param without flags map by name (mapIRTypeToPython).
func pythonParamType(param apigen.Param) string {
	switch {
	case param.IsInt:
		return "int"
	case param.IsFloat:
		return "float"
	case param.IsBool:
		return "bool"
	case param.IsString, param.IsUUID, param.IsDateTime:
		return "str"
	default:
		return mapIRTypeToPython(param.Type)
	}
}

// pythonJSONType is the Python type of a value of a scalar whose value is a
// JSON value: the types package's alias of the scalar, which pygen gives a
// field of it. GenericJSON (Generic.JSON, any JSON value) is
// Annotated[Any, ...], so a dict, a list, a str, a number and a bool are
// values, and its validator refuses what JSON cannot hold.
// GenericStringMap and EmbeddingVector (a JSON object or array scalar) are
// the dict or list, and read JSON text into the value it holds.
func pythonJSONType(typeName string) string {
	return codegen.BuildScalarTokens(typeName).Symbol
}

// outputIsJSONValue reports whether the endpoint's output is a scalar whose
// value is a JSON value (apigen.EndpointInfo.OutputAnyJSON,
// OutputStructuredJSON).
func outputIsJSONValue(endpoint apigen.EndpointInfo) bool {
	return endpoint.OutputAnyJSON || endpoint.OutputStructuredJSON != ""
}

// pythonOutputType is the Python type hint of the endpoint's response, in
// its list levels, in a dict[str, ...] for a map, and with "| None" when the
// response may be null. A JSON-valued scalar is the types package's alias
// of it (pythonJSONType), as an argument of it is: the response is the JSON
// value as decoded, which no model coerces.
func pythonOutputType(endpoint apigen.EndpointInfo) string {
	var hint string
	if outputIsJSONValue(endpoint) {
		hint = pythonListType(pythonJSONType(endpoint.OutputType), endpoint.OutputArrayDepth())
	} else {
		hint = mapIRTypeToPythonTypeRef(endpoint.OutputType, endpoint.OutputArrayDepth())
	}
	if hint == "" {
		return ""
	}
	if endpoint.OutputIsMap {
		hint = "dict[str, " + hint + "]"
	}
	if endpoint.OutputNullable {
		hint += " | None"
	}
	return hint
}

// mapIRTypeToPython maps a schema type name to a Python type by name
// alone: a builtin to its Python type, a scalar to the type its name
// suggests (codegen.GuessScalarTraits), and an enum or object type to
// itself. A parameter maps through pythonParamType instead.
func mapIRTypeToPython(typeName string) string {
	switch typeName {
	case codegen.PrimitiveString:
		return "str"
	case codegen.PrimitiveNumber:
		return "float"
	case codegen.PrimitiveBoolean:
		return "bool"
	default:
		if !strings.Contains(typeName, ".") {
			return typeName
		}
		traits := codegen.GuessScalarTraits(typeName)
		switch {
		case traits.IsIntegerLike:
			return "int"
		case traits.IsFloatLike:
			return "float"
		case traits.IsBooleanLike:
			return "bool"
		default:
			return "str"
		}
	}
}

// mapIRTypeToPythonTypeRef is the Python type hint of a response: the
// mapped output type in arrayDepth list levels.
func mapIRTypeToPythonTypeRef(typeName string, arrayDepth int) string {
	base := mapIRTypeToPython(typeName)
	if base == "" {
		return ""
	}
	return pythonListType(base, arrayDepth)
}

// pythonListType wraps a Python element type in depth list levels: "T",
// "list[T]" or "list[list[T]]".
func pythonListType(elem string, depth int) string {
	return codegen.WrapArray(elem, depth, func(inner string) string { return "list[" + inner + "]" })
}

// outputModelName returns the bare IR type name for endpoint outputs the
// type library exposes by name, Pydantic models and union aliases among
// them, and the empty string for primitives and void responses. namespace.tmpl
// passes it to _coerce_response, which reads a model with from_dict_non_strict
// and a union (EndpointInfo.OutputIsUnion) through a TypeAdapter of its alias,
// and returns an enum's values as decoded.
func outputModelName(typeName string) string {
	if !shouldImportIRType(typeName) {
		return ""
	}
	return typeName
}

func shouldImportIRType(typeName string) bool {
	return typeName != "" && !isPythonBuiltinType(mapIRTypeToPython(typeName))
}

// isPythonBuiltinType reports whether pyType is a Python builtin, which the
// SDK does not import from the types package.
func isPythonBuiltinType(pyType string) bool {
	switch pyType {
	case "str", "int", "float", "bool":
		return true
	default:
		return false
	}
}

// findPathParam returns the path parameter named name, or the zero Param.
func findPathParam(pathParams []apigen.PathParam, name string) apigen.PathParam {
	for _, pathParam := range pathParams {
		if pathParam.Name == name {
			return pathParam
		}
	}
	return apigen.PathParam{}
}

func toPythonIdentifier(name string) string {
	if strings.TrimSpace(name) == "" {
		return "value"
	}

	normalized := camelBoundaryPattern.ReplaceAllString(name, "${1}_${2}")
	normalized = nonIdentifierPattern.ReplaceAllString(normalized, "_")
	normalized = strings.Trim(normalized, "_")
	normalized = strings.ToLower(normalized)
	if normalized == "" {
		normalized = "value"
	}
	if normalized[0] >= '0' && normalized[0] <= '9' {
		normalized = "v_" + normalized
	}
	if _, isKeyword := pythonKeywords[normalized]; isKeyword {
		return normalized + "_"
	}
	return normalized
}

func toPythonClassName(name string) string {
	if strings.TrimSpace(name) == "" {
		return "Value"
	}

	normalized := camelBoundaryPattern.ReplaceAllString(name, "${1}_${2}")
	parts := segmentPattern.Split(normalized, -1)

	var builder strings.Builder
	for _, part := range parts {
		if part == "" {
			continue
		}
		lower := strings.ToLower(part)
		builder.WriteString(strings.ToUpper(lower[:1]))
		if len(lower) > 1 {
			builder.WriteString(lower[1:])
		}
	}

	if builder.Len() == 0 {
		return "Value"
	}

	return builder.String()
}

// WriteSDK writes generated Python SDK files.
func WriteSDK(output *SDKOutput, outputDir string) error {
	if output == nil {
		return nil
	}

	packageDir := filepath.Join(outputDir, output.PackageName)
	namespacesDir := filepath.Join(packageDir, "namespaces")
	for _, dir := range []string{outputDir, packageDir, namespacesDir} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("failed to create directory %s: %w", dir, err)
		}
	}

	if err := generateFile("pyproject.tmpl", filepath.Join(outputDir, "pyproject.toml"), output); err != nil {
		return fmt.Errorf("failed to generate pyproject.toml: %w", err)
	}
	if err := generateFile("setup.tmpl", filepath.Join(outputDir, "setup.py"), output); err != nil {
		return fmt.Errorf("failed to generate setup.py: %w", err)
	}
	if err := generateFile("readme.tmpl", filepath.Join(outputDir, "README.md"), output); err != nil {
		return fmt.Errorf("failed to generate README.md: %w", err)
	}
	if err := generateFile("package_init.tmpl", filepath.Join(packageDir, "__init__.py"), output); err != nil {
		return fmt.Errorf("failed to generate package __init__.py: %w", err)
	}
	if err := generateFile("errors.tmpl", filepath.Join(packageDir, "errors.py"), output); err != nil {
		return fmt.Errorf("failed to generate errors.py: %w", err)
	}
	if err := generateFile("client.tmpl", filepath.Join(packageDir, "client.py"), output); err != nil {
		return fmt.Errorf("failed to generate client.py: %w", err)
	}
	if err := generateFile("sdk.tmpl", filepath.Join(packageDir, "sdk.py"), output); err != nil {
		return fmt.Errorf("failed to generate sdk.py: %w", err)
	}
	if err := generateFile("namespaces_init.tmpl", filepath.Join(namespacesDir, "__init__.py"), output); err != nil {
		return fmt.Errorf("failed to generate namespaces __init__.py: %w", err)
	}
	if output.HasPagedEndpoints {
		if err := generateFile("page.tmpl", filepath.Join(packageDir, "page.py"), output); err != nil {
			return fmt.Errorf("failed to generate page.py: %w", err)
		}
	}

	for _, namespace := range output.Namespaces {
		namespaceOutput := namespaceTemplateData{
			SDK:       output,
			Namespace: namespace,
		}

		outputPath := filepath.Join(namespacesDir, namespace.ModuleName+".py")
		if err := generateFile("namespace.tmpl", outputPath, namespaceOutput); err != nil {
			return fmt.Errorf("failed to generate namespace %s: %w", namespace.Name, err)
		}
	}

	if err := os.WriteFile(filepath.Join(packageDir, "py.typed"), []byte(""), 0644); err != nil {
		return fmt.Errorf("failed to create py.typed marker: %w", err)
	}

	return nil
}

func generateFile(templateName, outputPath string, data interface{}) error {
	// A schema pattern is RE2's syntax: the SDK holds it rewritten so re
	// matches what RE2 matches (patterndialect).
	funcs := template.FuncMap{"pythonPattern": patterndialect.Python, "pyString": pygen.Quote}
	return codegen.GenerateFile(codegen.NewFileConfig(templatesFS, templateName, outputPath, data, funcs))
}

// FormatSDK runs ruff format on the generated Python SDK files.
func FormatSDK(outputDir string) error {
	if err := codegen.RunTool(outputDir, "ruff", "format", outputDir); err != nil {
		return fmt.Errorf("format python sdk with ruff: %w", err)
	}

	return nil
}

// CompileSDK validates generated Python SDK code for syntax and imports.
func CompileSDK(outputDir string) error {
	python, err := findCompatiblePython()
	if err != nil {
		return err
	}

	if err := codegen.RunTool(outputDir, python, "-m", "compileall", "-q", outputDir); err != nil {
		return fmt.Errorf("python syntax validation failed: %w", err)
	}

	packageDirs, err := discoverPythonPackageDirs(outputDir)
	if err != nil {
		return fmt.Errorf("discover generated python sdk packages: %w", err)
	}
	if len(packageDirs) == 0 {
		return nil
	}

	for _, packageDir := range packageDirs {
		moduleName := filepath.Base(packageDir)
		if err := codegen.RunTool(
			outputDir,
			python,
			"-c",
			fmt.Sprintf(
				"import importlib; import sys; sys.path.insert(0, %q); importlib.import_module(%q)",
				outputDir,
				moduleName,
			),
		); err != nil {
			return fmt.Errorf("python import smoke test failed for %s: %w", moduleName, err)
		}
	}

	return nil
}

// minPythonMajor and minPythonMinor must match requires-python in templates/pyproject.tmpl.
const (
	minPythonMajor = 3
	minPythonMinor = 12
)

// findCompatiblePython locates a python binary on PATH whose version satisfies
// the SDK's requires-python. It prefers explicitly-versioned binaries
// (python3.13, python3.12) and falls back to plain python3 / python only if
// their version meets the minimum. Returns ToolUnavailableError when no
// compatible interpreter is available, so callers can downgrade to a warning
// in local environments where a stale system python (e.g. macOS 3.9) is on
// PATH ahead of a newer one.
func findCompatiblePython() (string, error) {
	candidates := []string{"python3.13", "python3.12", "python3", "python"}

	var firstFound string
	for _, name := range candidates {
		path, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		if firstFound == "" {
			firstFound = path
		}
		ok, vErr := pythonMeetsMinimum(path)
		if vErr != nil {
			continue
		}
		if ok {
			return path, nil
		}
	}

	if firstFound != "" {
		return "", &ToolUnavailableError{
			Tool: "python3",
			Err:  fmt.Errorf("no python>=%d.%d on PATH (found %s)", minPythonMajor, minPythonMinor, firstFound),
		}
	}
	return "", &ToolUnavailableError{
		Tool: "python3",
		Err:  &exec.Error{Name: "python3", Err: exec.ErrNotFound},
	}
}

var pythonVersionPattern = regexp.MustCompile(`Python\s+(\d+)\.(\d+)`)

func pythonMeetsMinimum(binary string) (bool, error) {
	out, err := exec.Command(binary, "--version").CombinedOutput()
	if err != nil {
		return false, err
	}
	match := pythonVersionPattern.FindStringSubmatch(string(out))
	if len(match) != 3 {
		return false, fmt.Errorf("unrecognized python version output: %q", strings.TrimSpace(string(out)))
	}
	major, err := strconv.Atoi(match[1])
	if err != nil {
		return false, fmt.Errorf("parse python major version %q: %w", match[1], err)
	}
	minor, err := strconv.Atoi(match[2])
	if err != nil {
		return false, fmt.Errorf("parse python minor version %q: %w", match[2], err)
	}
	if major > minPythonMajor {
		return true, nil
	}
	if major == minPythonMajor && minor >= minPythonMinor {
		return true, nil
	}
	return false, nil
}

func discoverPythonPackageDirs(outputDir string) ([]string, error) {
	entries, err := os.ReadDir(outputDir)
	if err != nil {
		return nil, err
	}

	packages := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		initFile := filepath.Join(outputDir, entry.Name(), "__init__.py")
		if _, err := os.Stat(initFile); err == nil {
			packages = append(packages, filepath.Join(outputDir, entry.Name()))
		}
	}

	return packages, nil
}
