// Package rustsdkgen generates Rust SDK code from API schema definitions.
package rustsdkgen

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"text/template"
	"unicode"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/rustapigen"
	"github.com/parable-work/superschematic/internal/generator/rustutil"
	"github.com/parable-work/superschematic/internal/generator/toolsutil"
	ir "github.com/parable-work/superschematic/ir"
)

//go:embed templates/*.tmpl
var templatesFS embed.FS

// SDKOutput contains all generated Rust SDK metadata.
type SDKOutput struct {
	SchemaName          string
	CrateName           string
	TypesCrate          string
	TypesCrateModule    string
	TypesDependencyPath string
	SDKStructName       string
	Namespaces          []NamespaceInfo
	HasInputSchemas     bool
	InputSchemasJSON    string
	HasAuth             bool
	HasPushDevices      bool
	// HasFilteredEndpoints reports whether an operation takes a filter
	// (D106); src/runtime.rs then carries Equals, Ordered and Text, the
	// shapes of a field's filter, with check_query_list_item for an in's
	// and a notIn's values, and src/lib.rs exports the shapes.
	HasFilteredEndpoints bool
	// HasFilterGroups reports whether a filter takes groups (#816);
	// src/runtime.rs then carries the checks of its groups.
	HasFilterGroups bool
	// ChecksQueryListItems reports whether a list query parameter's items
	// are sent as text; src/runtime.rs then carries check_query_list_item.
	ChecksQueryListItems bool
	// HasDecimalArgRules reports whether an endpoint argument declares
	// precision/scale rules; src/runtime.rs then carries check_decimal_digits.
	HasDecimalArgRules bool
	// HasPathParams reports whether an endpoint's path takes a value;
	// src/runtime.rs then carries path_segment, which encodes it.
	HasPathParams bool
	Timestamp     string
	Version       string
	// ValidatesMapValues reports whether a map argument's values are
	// validated (ScalarArg.ValueSchema); src/runtime.rs then carries
	// validate_map_values.
	ValidatesMapValues bool
	// HasPagedEndpoints reports whether an operation pages its list (D60);
	// src/runtime.rs then carries Page and Pager, and src/lib.rs exports
	// them.
	HasPagedEndpoints bool
	// HasExports reports whether an operation is an export (#820);
	// src/runtime.rs then carries ExportRows, and src/lib.rs exports it.
	HasExports bool
	// HasShareLinks gates ClientConfig.share_link, for an API some of whose
	// operations a share link alone reaches (#1360).
	HasShareLinks bool
	// HasSubscribableEndpoints reports whether any operation carries
	// @subscribable (#696); src/subscribe.rs then provides SubscribeOptions
	// and SubscriptionStream.
	HasSubscribableEndpoints bool
	// MultiplexWebSocketPath is outputs.api.subscriptions.multiplexWebSocket (#927).
	MultiplexWebSocketPath string
	// HasFileDownloads reports whether an operation answers a FileDownload
	// (D81); src/runtime.rs then carries FileDownload and
	// filename_from_content_disposition, src/client.rs carries request_file,
	// and src/lib.rs exports FileDownload.
	HasFileDownloads bool
	// ChecksUnions reports whether an argument or an input field holds a
	// union the types crate validates (ScalarArg.UnionValidator,
	// EndpointInfo.InputUnionFields); src/runtime.rs then carries
	// check_union_value.
	ChecksUnions bool
	// MCPDispatch adds src/tool_dispatch.rs, a typed call for each tool of
	// tools/schema.json by its name, for an MCP server written in Rust
	// that serves the SDK's tools (outputs.sdk.rust.mcpDispatch). The
	// client then carries the request-body shaper the dispatch sends a
	// call's body through. The build sets it after Generate.
	MCPDispatch bool
	// HasEncryptedEndpoints reports whether an operation encrypts its request
	// body; Cargo.toml then depends on aes-gcm, base64, rand, rsa and sha2,
	// src/runtime.rs carries the encryption types and helper, and src/lib.rs
	// exports them.
	HasEncryptedEndpoints bool
	// HasOperationTimeouts reports whether an operation may take longer than
	// the client's 30 seconds (EndpointInfo.ClientTimeout), which gates the
	// client's with_operation_timeout.
	HasOperationTimeouts bool
	// HasIdempotentEndpoints reports whether an operation carries @idempotent
	// (D140); Cargo.toml then depends on rand and src/runtime.rs carries
	// idempotency_key.
	HasIdempotentEndpoints bool
	// HasIdempotentUploads reports whether one of them takes a multipart
	// body: an @importer's start (#820).
	HasIdempotentUploads bool
}

// NamespaceInfo represents a namespace with its endpoints.
type NamespaceInfo struct {
	Name           string
	ModuleName     string
	StructName     string
	FieldName      string
	IsScopedNS     bool
	ScopeParamName string
	ScopeFieldName string
	Endpoints      []EndpointInfo
	// Members are the namespace's fields that hold the operations of a
	// table's behavior uses (D103), one per use: order.status. Their
	// endpoints are not in Endpoints.
	Members []MemberInfo
}

// MemberInfo is a namespace's field holding the operations of one
// behavior use (D103), a struct of its own in the namespace's module.
type MemberInfo struct {
	// FieldName is the field, the use's name in snake_case
	// (payment_status).
	FieldName string
	// StructName is the field's struct (ShipmentPaymentStatusOperations).
	StructName string
	// Use, Type and Behavior are the use's id, its table and its
	// behavior.
	Use, Type, Behavior string
	// Endpoints are the use's operations, each method named for its
	// operation (transition).
	Endpoints []EndpointInfo
	// Client is the namespace constructor's argument to the member's:
	// client.clone(), or client itself for the last member of a namespace
	// that keeps no client of its own (KeepsClient).
	Client string
}

// KeepsClient reports whether the namespace's struct holds the client: it
// has methods of its own. One whose every operation is a behavior's hands
// the client to its members alone.
func (ns NamespaceInfo) KeepsClient() bool {
	return len(ns.Endpoints) > 0 || ns.IsScopedNS
}

// AllEndpoints returns the namespace's own endpoints and then each
// member's.
func (ns NamespaceInfo) AllEndpoints() []EndpointInfo {
	out := append([]EndpointInfo(nil), ns.Endpoints...)
	for _, member := range ns.Members {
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

// MemberData is the template's data for a member's struct: the namespace
// with the member's struct and endpoints as its own, unscoped, since a
// member takes no scope.
func (d namespaceTemplateData) MemberData(member MemberInfo) namespaceTemplateData {
	ns := d.Namespace
	ns.StructName = member.StructName
	ns.Endpoints = member.Endpoints
	ns.Members = nil
	ns.IsScopedNS, ns.ScopeParamName, ns.ScopeFieldName = false, "", ""
	return namespaceTemplateData{SDK: d.SDK, Namespace: ns}
}

// EndpointInfo represents a single API endpoint for the Rust SDK.
type EndpointInfo struct {
	MethodName string
	// RouteConstPrefix names the operation's two constants in the
	// namespace's module, <prefix>_HTTP_METHOD and <prefix>_PATH_TEMPLATE:
	// the operation's name in upper snake case (GET_GRID), which is the
	// method's name for every operation but a behavior's, whose method is
	// named for its member. A caller that sends an operation's request
	// itself, through HttpClient::request_json, reads the route from them.
	RouteConstPrefix string
	// OperationID is the operation's OpenAPI operation id, the handler's
	// name, which the tool documents name the operation by.
	OperationID string
	// PathTemplate is the operation's path as the schema declares it, a
	// {name} placeholder for each parameter. PathFormat is made from it:
	// with PathArgs, the inside of a format! string literal, a {} for each
	// placeholder and the text between them escaped; without, the path.
	PathTemplate           string
	HTTPMethod             string
	PathFormat             string
	PathArgs               []string
	PathQueryBindings      []PathQueryBinding
	InputType              string
	InputSchemaName        string
	InputChecks            []string // sentences of the input type's @check declarations
	OutputType             string
	OutputRustType         string
	HasInput               bool
	RequiresAuth           bool
	PathParams             []PathParam
	QueryParams            []QueryParam
	ScalarArgs             []ScalarArg
	HasScalarArgs          bool
	ScalarInputStructName  string
	QueryStructName        string
	HasQueryParams         bool
	HasRequiredQueryParams bool
	Description            string
	Encrypted              bool
	HasEncryptedBody       bool
	HasFileUpload          bool
	FileUploadFields       []FileUploadField
	FilesStructName        string
	// Idempotent marks an @idempotent operation (D140): its method sends an
	// Idempotency-Key, the one its options name or a UUID it makes, on
	// every send of the call. The loader refuses @idempotent on an
	// @httpBinaryStream result, so an operation is never both.
	Idempotent bool
	// ClientTimeout is how many seconds the client waits for an attempt when
	// neither the call's options nor ClientConfig say it
	// (apigen.EndpointInfo.ClientTimeout), 0 for its default.
	ClientTimeout int

	// BinaryStreamContentType is the media type an @httpBinaryStream
	// operation streams its success body as (D167), "" for every other:
	// the method returns runtime::BinaryStream, not the declared result.
	BinaryStreamContentType string
	// Export marks an export (#820): the method returns runtime::ExportRows,
	// which yields the rows the stream's lines hold.
	Export bool
	// FileDownload marks an operation whose result is FileDownload<C> (D81):
	// the method returns runtime::FileDownload, not the JSON envelope.
	FileDownload bool

	// Filter is the operation's FilterBy (D106), nil for an operation
	// without one. Its method takes the filter typed, FilterStructName
	// (ListPartsFilter) with a member per field in FilterFields, as the
	// query struct's field named for the argument, FilterFieldName
	// (QueryParam.FilterFields), and writes it in the bracket form;
	// <method>_all sends it with every page, since a cursor carries no
	// filter. The query struct derives Default when no field of it is
	// required (QueryDerivesDefault), so a caller sets the filter alone.
	Filter           *apigen.FilterInfo
	FilterStructName string
	FilterFieldName  string
	FilterFields     []FilterField
	// Sort is the operation's SortBy (D60, amended), nil for an operation
	// without one. Its method takes the sort typed, SortStructName
	// (ListItemsSort) holding one or more SortTermEnumName
	// (ListItemsSortTerm) values, serialized as comma-separated wire text.
	Sort             *apigen.PageSort
	SortTermEnumName string
	SortStructName   string
	SortTerms        []SortTerm
	// SupportsListAll marks limit/offset-paginated list endpoints that emit
	// an auto-paginating `{method}_all` variant. Requires a schema-declared
	// max on the `limit` query param so the generated page size matches the
	// server's clamp (a mismatched hand-picked constant silently truncates).
	SupportsListAll bool
	ListAllPageSize int
	// ValidatesMapValues reports whether a map argument's values are
	// validated (ScalarArg.ValueSchema), every failure reported at once.
	ValidatesMapValues bool
	// InputUnionFields are the input type's fields that hold a union the
	// types crate validates; WriteSDKWithTools sets them.
	InputUnionFields []InputUnionField

	inputFields []apigen.Param
	// Page is a paged operation's @paginated (D60), nil for every other.
	// Its method takes cursor and limit, the last fields of its query
	// struct, and returns runtime::Page<PageItemRustType>, OutputRustType;
	// AllMethodName, <method>_all, returns a runtime::Pager that yields
	// every item, asking for each page with the last one's next. The query
	// struct derives Default when no field of it is required
	// (QueryDerivesDefault).
	Page                *apigen.PageInfo
	PageItemRustType    string
	AllMethodName       string
	QueryDerivesDefault bool

	// Subscribable marks a @subscribable GET operation (#696), whose
	// SubscribeMethodName (subscribe_<method>) returns SubscriptionStream.
	Subscribable        bool
	SubscribeMethodName string
	// SubscribeRustType is the type SubscriptionStream yields: the output
	// type, but the row type of a delta subscription of a list or a page
	// (SubscribeDecodesRow), each of whose item frames carries one row (#927).
	SubscribeRustType   string
	SubscribeDecodesRow bool
}

// PathParam represents a path parameter.
type PathParam struct {
	Name     string
	RustName string
	RustType string
}

// PathQueryBinding represents a path placeholder whose value comes from the
// query struct (a QueryParam<> operation argument embedded in the @rest path).
type PathQueryBinding struct {
	Name     string
	RustName string
	Required bool
}

// FilterField is one field of an operation's typed filter (D106).
type FilterField struct {
	// Name is the item's field, by its JSON name, as the wire names it in
	// filter[<name>]; RustName is the filter struct's member.
	Name     string
	RustName string
	// RustType is the member's type, the shape its operators give around
	// the type a query parameter of the field's type has:
	// runtime::Ordered<types::GenericInt64>.
	RustType string
	// Nullable reports whether the field takes isNull; the method refuses
	// an is_null on one that does not, as the route would.
	Nullable bool
}

// SortTerm is one allowed sort term of an operation's typed sort (D60, amended).
type SortTerm struct {
	// Variant is the Rust enum variant (NameAsc, NameDesc).
	Variant string
	// Wire is the wire query token ("name", "-name").
	Wire string
	// Field is the wire field name ("name").
	Field string
}

// QueryParam represents a query string parameter.
type QueryParam struct {
	Name     string
	RustName string
	RustType string
	Required bool
	// FilterFields marks the operation's filter (D106), the query struct's
	// field named for the FilterBy argument: RustType is the filter's
	// struct, and these are its members, each written in the bracket form
	// rather than as one value.
	FilterFields []FilterField
	// FilterGroups is set when the filter takes groups (#816), which the
	// method writes under filter[or][n].
	FilterGroups bool
	// IsSort marks the operation's typed sort parameter (D60, amended):
	// RustType is the sort struct, omitted when empty and serialized via
	// Display as comma-separated wire terms.
	IsSort bool
	// IsArray marks a list parameter (QueryParam<T[]>), sent as one
	// comma-separated value (?name=a,b). An empty list is left out, the
	// route refusing a present empty value, and a required one is refused.
	IsArray bool
	// ItemIsText marks a list whose items are not numbers or booleans, so
	// one may be empty or hold a comma or surrounding space, which the
	// comma-separated value cannot carry.
	ItemIsText bool
	ir.ValueRules
	// EmptyIsAbsent marks a parameter whose empty value is left out, as
	// the route reads it: a paged operation's cursor (D60), which an empty
	// one would otherwise send for the first page.
	EmptyIsAbsent bool
}

// ChecksItems reports whether the SDK checks each item of a list parameter
// before the request: that the comma-separated value carries a text item
// as it is, and the argument's rules, which the route checks per item.
func (p QueryParam) ChecksItems() bool {
	return p.IsArray && (p.ItemIsText || p.HasValue())
}

// ChecksListMin reports whether listMin bounds a value the SDK sends. A
// list is sent only with at least one item, so a minimum of one bounds
// nothing.
func (p QueryParam) ChecksListMin() bool {
	if p.ValidateListMin == nil {
		return false
	}
	return !p.IsArray || *p.ValidateListMin > 1
}

// ScalarArg represents a scalar input argument for an endpoint.
type ScalarArg struct {
	Name     string
	RustName string
	RustType string
	Required bool
	IsArray  bool
	ir.ValueRules
	// IsMap marks a map argument (Record<string, T>; with IsArray,
	// Record<string, T[]>), a HashMap of its values as the route takes it,
	// sent as a JSON object. ValueSchema names the schema each value is
	// validated against, at name[key] and, for a list value, each element at
	// name[key][i]: the route's own, the map's additionalProperties in the
	// API's OpenAPI document. It is "" when the document has none.
	IsMap       bool
	ValueSchema string
	// UnionValidator is the types crate's validate_<union> when the
	// argument's type is a union it validates, alone, in a list or in a
	// map, and ""
	// otherwise; WriteSDKWithTools sets it from the types crate's
	// validators.rs. The argument is validated as the member the union
	// picks, its errors at the argument's paths, as the route reports them.
	UnionValidator string
	// ArrayDepth is the argument's list levels: 0, 1 or 2.
	ArrayDepth int

	typeName string
}

// InputUnionField is a field of an operation's input type that holds a
// union the types crate validates: its value, at each list level, is
// validated as the member the union picks, its errors at the field's paths.
type InputUnionField struct {
	Name       string
	Validator  string
	ArrayDepth int
	IsMap      bool
}

// NeedsRegex reports whether this namespace emits Regex-based validation.
func (ns NamespaceInfo) NeedsRegex() bool {
	for _, endpoint := range ns.AllEndpoints() {
		if endpoint.NeedsRegex() {
			return true
		}
	}
	return false
}

// NeedsRegex reports whether this endpoint emits Regex-based validation.
func (endpoint EndpointInfo) NeedsRegex() bool {
	for _, param := range endpoint.QueryParams {
		if param.ValidatePattern != "" {
			return true
		}
	}
	for _, arg := range endpoint.ScalarArgs {
		if arg.NeedsRegex() {
			return true
		}
	}
	return false
}

// NeedsRegex reports whether this scalar arg emits Regex-based validation.
// A map's values are validated against their schema in src/runtime.rs.
func (arg ScalarArg) NeedsRegex() bool {
	return !arg.IsArray && !arg.IsMap && arg.ValidatePattern != ""
}

// ListMinIsOne reports whether listMin only refuses an empty list, which
// the namespace template checks with is_empty() (clippy::len_zero).
func (arg ScalarArg) ListMinIsOne() bool {
	return arg.ValidateListMin != nil && *arg.ValidateListMin == 1
}

// NeedsGeneratedValidation reports whether the namespace template emits scalar validation for this arg.
// A map's values are validated against their schema instead (ValueSchema).
func (arg ScalarArg) NeedsGeneratedValidation() bool {
	if arg.IsMap {
		return false
	}
	if arg.IsArray {
		return arg.HasList() || arg.HasDecimal() || arg.HasDimensions()
	}
	return arg.Any()
}

// FileUploadField represents file upload field metadata.
type FileUploadField struct {
	Name     string
	RustName string
	Required bool
}

// IsToolUnavailable reports whether an error indicates a missing external tool.
func IsToolUnavailable(err error) bool {
	return codegen.IsToolUnavailable(err)
}

// SDKStructName is the struct of the Rust SDK of the API service named
// service, which its new builds from a ClientConfig: shop-api's is
// ShopApiSdk.
func SDKStructName(service string) string {
	return toRustTypeName(service) + "Sdk"
}

// Generate generates Rust SDK metadata from API output.
func Generate(apiOutput *apigen.APIOutput, crateName, typesCrate string, clock codegen.Clock) (*SDKOutput, error) {
	if apiOutput == nil || len(apiOutput.Endpoints) == 0 {
		return nil, nil
	}
	names := apiOutput.Naming.OrDefault()
	if crateName == "" {
		crateName = names.RustSDKCrate(apiOutput.SchemaName)
	}
	if typesCrate == "" {
		typesCrate = names.RustTypesCrate(apiOutput.SchemaName)
	}

	hasPushDevices := apiOutput.Deps.Wiring != nil && apiOutput.Deps.Wiring.PushDevices
	output := &SDKOutput{
		SchemaName:       apiOutput.SchemaName,
		CrateName:        crateName,
		TypesCrate:       typesCrate,
		TypesCrateModule: rustutil.CrateNameToModulePath(typesCrate),
		SDKStructName:    SDKStructName(apiOutput.SchemaName),
		HasAuth:          apiOutput.HasAuth,
		HasPushDevices:   hasPushDevices,
		HasPathParams:    hasPushDevices,
		Timestamp:        clock.RFC3339(),
		Version:          "1.0.0",
	}

	inputSchemasJSON, mapValueSchemas, err := extractInputSchemasForValidation(apiOutput)
	if err != nil {
		return nil, fmt.Errorf("extract input validation schemas: %w", err)
	}
	output.HasInputSchemas = inputSchemasJSON != ""
	output.InputSchemasJSON = inputSchemasJSON

	namespaceMap := make(map[string]*NamespaceInfo)
	// Each namespace's API endpoints, and the converted endpoints of its
	// behavior operations by handler, which its members hold (D103).
	apiEndpoints := make(map[string][]apigen.EndpointInfo)
	behaviorEndpoints := make(map[string]EndpointInfo)
	for _, endpoint := range apiOutput.Endpoints {
		if endpoint.IsWebhook {
			continue
		}
		nsName := endpoint.Namespace
		if nsName == "" {
			nsName = "root"
		}

		ns, ok := namespaceMap[nsName]
		if !ok {
			ns = &NamespaceInfo{
				Name:       nsName,
				ModuleName: toRustModuleName(nsName),
				StructName: toRustTypeName(nsName) + "Namespace",
				FieldName:  toRustFieldName(nsName),
			}
			namespaceMap[nsName] = ns
		}

		if endpoint.IsScopedEndpoint {
			ns.IsScopedNS = true
			ns.ScopeParamName = endpoint.ScopeParamName
			ns.ScopeFieldName = toRustFieldName(endpoint.ScopeParamName)
		}

		converted := convertEndpoint(endpoint, ns.IsScopedNS, ns.ScopeParamName, mapValueSchemas)
		apiEndpoints[nsName] = append(apiEndpoints[nsName], endpoint)
		if endpoint.Operation != nil && endpoint.Operation.OpenToLinks {
			output.HasShareLinks = true
		}
		marker := endpoint.BehaviorOperation()
		if marker != nil {
			// A behavior operation is a method of its use's member, named
			// for the operation (D103).
			converted.MethodName = toRustMethodName(codegen.ToSnakeCase(marker.Operation))
		}
		for _, arg := range converted.ScalarArgs {
			if arg.ValidatePrecision != nil {
				output.HasDecimalArgRules = true
			}
		}
		for _, param := range converted.QueryParams {
			if param.ItemIsText {
				output.ChecksQueryListItems = true
			}
			if param.ValidatePrecision != nil {
				output.HasDecimalArgRules = true
			}
		}
		if converted.ValidatesMapValues {
			output.ValidatesMapValues = true
		}
		if len(converted.PathArgs) > 0 {
			output.HasPathParams = true
		}
		if converted.Page != nil {
			output.HasPagedEndpoints = true
		}
		if converted.Export {
			output.HasExports = true
		}
		if converted.Subscribable {
			output.HasSubscribableEndpoints = true
		}
		if converted.FileDownload {
			output.HasFileDownloads = true
		}
		if converted.Filter != nil {
			output.HasFilteredEndpoints = true
			output.HasFilterGroups = output.HasFilterGroups || converted.Filter.Or
		}
		if converted.HasEncryptedBody {
			output.HasEncryptedEndpoints = true
		}
		if converted.ClientTimeout > 0 {
			output.HasOperationTimeouts = true
		}
		if converted.Idempotent {
			output.HasIdempotentEndpoints = true
			output.HasIdempotentUploads = output.HasIdempotentUploads || len(converted.FileUploadFields) > 0
		}
		if marker != nil {
			behaviorEndpoints[endpoint.HandlerName] = converted
			continue
		}
		ns.Endpoints = append(ns.Endpoints, converted)
	}
	if apiOutput.HasMultiplexWebSocket() {
		output.MultiplexWebSocketPath = apiOutput.MultiplexWebSocketPath()
	}

	// Each namespace's behavior uses become its members (D103), checked
	// against its own operations.
	for _, nsName := range slices.Sorted(maps.Keys(apiEndpoints)) {
		endpoints := apiEndpoints[nsName]
		members, err := toolsutil.BehaviorMembers(nsName, endpoints)
		if err != nil {
			return nil, err
		}
		for _, member := range members {
			info := MemberInfo{
				FieldName:  toRustFieldName(codegen.ToSnakeCase(member.Use)),
				StructName: toRustTypeName(nsName) + codegen.ToPascalCase(member.Use) + "Operations",
				Use:        member.Use, Type: member.Type, Behavior: member.Behavior,
			}
			for _, ep := range member.Endpoints {
				info.Endpoints = append(info.Endpoints, behaviorEndpoints[ep.HandlerName])
			}
			namespaceMap[nsName].Members = append(namespaceMap[nsName].Members, info)
		}
	}
	for _, ns := range namespaceMap {
		for i := range ns.Members {
			ns.Members[i].Client = "client.clone()"
			if i == len(ns.Members)-1 && !ns.KeepsClient() {
				ns.Members[i].Client = "client"
			}
		}
	}

	namespaces := make([]NamespaceInfo, 0, len(namespaceMap))
	for _, ns := range namespaceMap {
		sort.Slice(ns.Endpoints, func(i, j int) bool {
			return ns.Endpoints[i].MethodName < ns.Endpoints[j].MethodName
		})
		namespaces = append(namespaces, *ns)
	}
	sort.Slice(namespaces, func(i, j int) bool {
		return namespaces[i].Name < namespaces[j].Name
	})
	output.Namespaces = namespaces

	return output, nil
}

const openAPISchemaRefPrefix = "#/components/schemas/"

// extractInputSchemasForValidation returns, as one JSON object, the OpenAPI
// schemas the SDK validates with before a request: each input type's, and
// each map argument's value schema (the additionalProperties of its request
// body property) under mapValueSchemaName, with every component they
// reference. It returns "" when there is none, and the names of the map
// value schemas it holds.
func extractInputSchemasForValidation(apiOutput *apigen.APIOutput) (string, map[string]bool, error) {
	if apiOutput == nil || len(apiOutput.Endpoints) == 0 {
		return "", nil, nil
	}

	inputTypes := make(map[string]struct{})
	hasMapArgs := false
	for _, endpoint := range apiOutput.Endpoints {
		// File upload endpoints split payload fields and files separately.
		// Skip strict input-schema validation to avoid requiring file placeholders.
		// The SDK has no method for a webhook, so nothing validates its input.
		if endpoint.HasFileUpload || endpoint.IsWebhook {
			continue
		}
		for _, arg := range endpoint.BodyArgs {
			hasMapArgs = hasMapArgs || arg.IsMap
		}
		if !endpoint.HasInput || strings.TrimSpace(endpoint.InputType) == "" {
			continue
		}
		inputTypes[endpoint.InputType] = struct{}{}
	}
	if len(inputTypes) == 0 && !hasMapArgs {
		return "", nil, nil
	}

	if strings.TrimSpace(apiOutput.OpenAPISpecRaw) == "" {
		return "", nil, nil
	}

	var openapi struct {
		Paths      map[string]map[string]json.RawMessage `json:"paths"`
		Components struct {
			Schemas map[string]json.RawMessage `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal([]byte(apiOutput.OpenAPISpecRaw), &openapi); err != nil {
		return "", nil, fmt.Errorf("parse OpenAPI spec: %w", err)
	}

	includedSchemas := make(map[string]json.RawMessage)
	visited := make(map[string]struct{})

	var includeRefs func(name string, rawSchema json.RawMessage) error
	includeSchema := func(schemaName string) error {
		schemaName = strings.TrimSpace(schemaName)
		if schemaName == "" {
			return nil
		}
		if _, seen := visited[schemaName]; seen {
			return nil
		}
		visited[schemaName] = struct{}{}

		rawSchema, ok := openapi.Components.Schemas[schemaName]
		if !ok {
			return fmt.Errorf("missing OpenAPI schema %q", schemaName)
		}
		includedSchemas[schemaName] = rawSchema
		return includeRefs(schemaName, rawSchema)
	}
	includeRefs = func(name string, rawSchema json.RawMessage) error {
		refSchemas, err := collectSchemaRefs(rawSchema)
		if err != nil {
			return fmt.Errorf("collect refs for schema %q: %w", name, err)
		}
		for _, refSchema := range refSchemas {
			if err := includeSchema(refSchema); err != nil {
				return err
			}
		}
		return nil
	}

	inputNames := slices.Sorted(maps.Keys(inputTypes))

	for _, inputName := range inputNames {
		if err := includeSchema(inputName); err != nil {
			return "", nil, err
		}
	}

	mapValueSchemas := make(map[string]bool)
	for _, endpoint := range apiOutput.Endpoints {
		if endpoint.HasFileUpload || endpoint.IsWebhook {
			continue
		}
		for _, arg := range endpoint.BodyArgs {
			if !arg.IsMap {
				continue
			}
			valueSchema, err := requestBodyMapValueSchema(openapi.Paths, endpoint, arg.Name)
			if err != nil {
				return "", nil, err
			}
			if valueSchema == nil {
				continue
			}
			name := mapValueSchemaName(endpoint, arg.Name)
			includedSchemas[name] = valueSchema
			mapValueSchemas[name] = true
			if err := includeRefs(name, valueSchema); err != nil {
				return "", nil, err
			}
		}
	}

	if len(includedSchemas) == 0 {
		return "", nil, nil
	}

	serialized, err := json.Marshal(includedSchemas)
	if err != nil {
		return "", nil, fmt.Errorf("serialize input schemas: %w", err)
	}

	return string(serialized), mapValueSchemas, nil
}

// mapValueSchemaName is the name of a map argument's value schema among the
// SDK's validation schemas: the operation's id and the argument's name,
// which no component name can be.
func mapValueSchemaName(endpoint apigen.EndpointInfo, argName string) string {
	return endpoint.HandlerName + "." + argName
}

// requestBodyMapValueSchema is the value schema of the map argument argName
// of endpoint in the OpenAPI paths: the additionalProperties of its
// property in the JSON request body, which the route validates each value
// against. It is nil when the document has none.
func requestBodyMapValueSchema(paths map[string]map[string]json.RawMessage, endpoint apigen.EndpointInfo, argName string) (json.RawMessage, error) {
	rawOperation, ok := paths[endpoint.Path][strings.ToLower(endpoint.Method)]
	if !ok {
		return nil, nil
	}
	var operation struct {
		RequestBody struct {
			Content map[string]struct {
				Schema struct {
					Properties map[string]struct {
						AdditionalProperties json.RawMessage `json:"additionalProperties"`
					} `json:"properties"`
				} `json:"schema"`
			} `json:"content"`
		} `json:"requestBody"`
	}
	if err := json.Unmarshal(rawOperation, &operation); err != nil {
		return nil, fmt.Errorf("parse OpenAPI operation %s %s: %w", endpoint.Method, endpoint.Path, err)
	}
	valueSchema := operation.RequestBody.Content["application/json"].Schema.Properties[argName].AdditionalProperties
	if len(valueSchema) == 0 {
		return nil, nil
	}
	return valueSchema, nil
}

func collectSchemaRefs(rawSchema json.RawMessage) ([]string, error) {
	var node interface{}
	if err := json.Unmarshal(rawSchema, &node); err != nil {
		return nil, err
	}

	refs := make(map[string]struct{})
	collectSchemaRefsFromNode(node, refs)

	refNames := make([]string, 0, len(refs))
	for refName := range refs {
		refNames = append(refNames, refName)
	}
	sort.Strings(refNames)
	return refNames, nil
}

func collectSchemaRefsFromNode(node interface{}, refs map[string]struct{}) {
	switch typed := node.(type) {
	case map[string]interface{}:
		if rawRef, ok := typed["$ref"].(string); ok {
			if schemaName, ok := schemaNameFromRef(rawRef); ok {
				refs[schemaName] = struct{}{}
			}
		}
		for _, child := range typed {
			collectSchemaRefsFromNode(child, refs)
		}
	case []interface{}:
		for _, child := range typed {
			collectSchemaRefsFromNode(child, refs)
		}
	}
}

func schemaNameFromRef(reference string) (string, bool) {
	if !strings.HasPrefix(reference, openAPISchemaRefPrefix) {
		return "", false
	}
	schemaName := strings.TrimSpace(strings.TrimPrefix(reference, openAPISchemaRefPrefix))
	if schemaName == "" {
		return "", false
	}
	return schemaName, true
}

func convertEndpoint(ep apigen.EndpointInfo, isScopedNS bool, scopeParamName string, mapValueSchemas map[string]bool) EndpointInfo {
	pathFormat, pathArgs, pathQueryBindings := convertPathToRustFormat(ep, isScopedNS, scopeParamName)

	pathParams := make([]PathParam, 0, len(ep.PathParams))
	for _, param := range ep.PathParams {
		if isScopedNS && param.Name == scopeParamName {
			continue
		}
		pathParams = append(pathParams, PathParam{
			Name:     param.Name,
			RustName: toRustFieldName(param.Name),
			RustType: mapURLParamToRust(param.Type),
		})
	}

	methodPrefix := toRustTypeName(ep.Name)
	queryParams := make([]QueryParam, 0, len(ep.QueryParams))
	hasRequiredQueryParams := false
	for _, param := range ep.QueryParams {
		rustType := mapURLParamToRust(param.Type)
		if param.Sort != nil {
			rustType = methodPrefix + "Sort"
		} else if param.IsArray {
			rustType = "Vec<" + rustType + ">"
		}
		queryParams = append(queryParams, QueryParam{
			Name:       param.Name,
			RustName:   toRustFieldName(param.Name),
			RustType:   rustType,
			Required:   param.Required,
			IsArray:    param.IsArray,
			ItemIsText: param.IsArray && sendsText(param),
			ValueRules: runtimeRules(param.ValueRules),
			IsSort:     param.Sort != nil,
		})
		if param.Required {
			hasRequiredQueryParams = true
		}
	}
	// The filter (D106) is the query struct's field after the operation's
	// own and before a page's cursor and limit.
	var filterFields []FilterField
	if ep.Filter != nil {
		filterFields = convertFilterFields(ep.Filter)
		queryParams = append(queryParams, QueryParam{
			Name:         ep.Filter.Argument,
			RustName:     toRustFieldName(ep.Filter.Argument),
			RustType:     methodPrefix + "Filter",
			FilterFields: filterFields,
			FilterGroups: ep.Filter.Or,
		})
	}
	if ep.Page != nil {
		queryParams = append(queryParams, pageQueryParams(ep.Page)...)
	}

	// A map argument is a HashMap of its values, each a Vec for a map of
	// lists, as the route takes it (bodyargs.Map, bodyargs.MapOfLists).
	scalarArgs := make([]ScalarArg, 0, len(ep.ScalarArgs))
	validatesMapValues := false
	for _, arg := range ep.ScalarArgs {
		rustType := qualifyType(arg.Type)
		isArray := arg.IsArray
		if isArray {
			rustType = rustListType(rustType, arg.ArrayDepth())
		}
		valueSchema := ""
		if arg.IsMap {
			rustType = "std::collections::HashMap<String, " + rustType + ">"
			if name := mapValueSchemaName(ep, arg.Name); mapValueSchemas[name] {
				valueSchema = name
				validatesMapValues = true
			}
		}
		if !arg.Required {
			rustType = rustutil.WrapOptionalType(rustType)
		}
		scalarArgs = append(scalarArgs, ScalarArg{
			Name:        arg.Name,
			RustName:    toRustFieldName(arg.Name),
			RustType:    rustType,
			Required:    arg.Required,
			IsArray:     isArray,
			ValueRules:  runtimeRules(arg.ValueRules),
			IsMap:       arg.IsMap,
			ValueSchema: valueSchema,
			ArrayDepth:  arg.ArrayDepth(),
			typeName:    arg.Type,
		})
	}

	fileUploadFields := make([]FileUploadField, 0, len(ep.FileUploadFields))
	for _, field := range ep.FileUploadFields {
		fileUploadFields = append(fileUploadFields, FileUploadField{
			Name:     field.Name,
			RustName: toRustFieldName(field.Name),
			Required: field.Required,
		})
	}

	methodHTTP := strings.ToUpper(ep.Method)
	hasEncryptedBody := ep.Encrypted && apigen.EncryptedBodyMethod(methodHTTP)
	supportsListAll, listAllPageSize := listAllPagination(ep, pathParams, pathQueryBindings, queryParams, scalarArgs, hasRequiredQueryParams)

	converted := EndpointInfo{
		MethodName:             toRustMethodName(ep.Name),
		OperationID:            ep.HandlerName,
		RouteConstPrefix:       strings.ToUpper(strings.TrimPrefix(toRustMethodName(ep.Name), "r#")),
		PathTemplate:           ep.Path,
		HTTPMethod:             methodHTTP,
		PathFormat:             pathFormat,
		PathArgs:               pathArgs,
		PathQueryBindings:      pathQueryBindings,
		InputType:              qualifyType(ep.InputType),
		InputChecks:            ep.InputChecks,
		InputSchemaName:        ep.InputType,
		OutputType:             ep.OutputType,
		OutputRustType:         outputType(ep.OutputType, ep.OutputArrayDepth(), ep.OutputIsMap, ep.OutputNullable),
		HasInput:               ep.HasInput,
		RequiresAuth:           ep.RequiresAuth,
		PathParams:             pathParams,
		QueryParams:            queryParams,
		ScalarArgs:             scalarArgs,
		HasScalarArgs:          len(scalarArgs) > 0,
		ValidatesMapValues:     validatesMapValues,
		inputFields:            ep.InputTypeFields,
		ScalarInputStructName:  methodPrefix + "Input",
		QueryStructName:        methodPrefix + "QueryParams",
		HasQueryParams:         len(queryParams) > 0,
		HasRequiredQueryParams: hasRequiredQueryParams,
		Description:            ep.Description,
		Encrypted:              ep.Encrypted,
		HasEncryptedBody:       hasEncryptedBody,
		HasFileUpload:          ep.HasFileUpload,
		FileUploadFields:       fileUploadFields,
		FilesStructName:        methodPrefix + "Files",
		Idempotent:             ep.Idempotent != nil,
		ClientTimeout:          ep.ClientTimeout(),
		Filter:                 ep.Filter,
		FilterFields:           filterFields,
		SupportsListAll:        supportsListAll,
		ListAllPageSize:        listAllPageSize,
	}
	if ep.BinaryStream != nil {
		// The stream (D167), unread, not the declared result.
		converted.BinaryStreamContentType = ep.BinaryStream.ContentType
		converted.OutputRustType = "runtime::BinaryStream"
		if ep.Exports() {
			converted.Export = true
			converted.OutputRustType = "runtime::ExportRows<" + outputType(ep.OutputType, 0, false, false) + ">"
		}
	}
	if ep.FileDownload != nil {
		converted.FileDownload = true
		converted.OutputRustType = "runtime::FileDownload"
	}
	if ep.Filter != nil {
		converted.FilterStructName = methodPrefix + "Filter"
		converted.FilterFieldName = toRustFieldName(ep.Filter.Argument)
		converted.QueryDerivesDefault = !hasRequiredQueryParams
	}
	if ep.Sort != nil {
		converted.Sort = ep.Sort
		converted.SortTermEnumName = methodPrefix + "SortTerm"
		converted.SortStructName = methodPrefix + "Sort"
		converted.SortTerms = convertSortTerms(ep.Sort)
		converted.QueryDerivesDefault = !hasRequiredQueryParams
	}
	if ep.Page != nil {
		converted.Page = ep.Page
		converted.PageItemRustType = outputType(ep.OutputType, ep.OutputArrayDepth()-1, false, false)
		converted.OutputRustType = "runtime::Page<" + converted.PageItemRustType + ">"
		converted.AllMethodName = converted.MethodName + "_all"
		converted.QueryDerivesDefault = !hasRequiredQueryParams
	}
	if ep.Subscribable != nil {
		converted.Subscribable = true
		converted.SubscribeMethodName = "subscribe_" + converted.MethodName
		converted.SubscribeRustType = converted.OutputRustType
		if ep.Subscribable.IsDelta() && (ep.Page != nil || (ep.OutputArrayDepth() == 1 && !ep.OutputIsMap)) {
			converted.SubscribeRustType = outputType(ep.OutputType, ep.OutputArrayDepth()-1, false, false)
			converted.SubscribeDecodesRow = true
		}
	}
	return converted
}

// convertSortTerms returns the ascending and descending Rust enum terms for
// each field in an operation's SortBy, preserving field order.
func convertSortTerms(sort *apigen.PageSort) []SortTerm {
	terms := make([]SortTerm, 0, len(sort.Fields)*2)
	for _, field := range sort.Fields {
		base := toRustTypeName(field)
		terms = append(terms,
			SortTerm{Variant: base + "Asc", Wire: field, Field: field},
			SortTerm{Variant: base + "Desc", Wire: "-" + field, Field: field},
		)
	}
	return terms
}

// convertFilterFields are the members of an operation's typed filter
// (D106), in FilterBy's order: each the shape its operators give
// (runtime::Equals, runtime::Ordered or runtime::Text) around the type a
// query parameter of the field's type has in this SDK.
func convertFilterFields(filter *apigen.FilterInfo) []FilterField {
	fields := make([]FilterField, len(filter.Fields))
	for i, field := range filter.Fields {
		fields[i] = FilterField{
			Name:     field.Name,
			RustName: toRustFieldName(field.Name),
			RustType: "runtime::" + field.Shape() + "<" + mapURLParamToRust(field.Value.Type) + ">",
			Nullable: field.Nullable(),
		}
	}
	return fields
}

// pageQueryParams are a paged operation's two query parameters (D60),
// after its own and as optional as they are: cursor, the next of the page
// before, and limit, the most items the page holds. Each is checked before
// the request by the bounds the route reads it with, which reads an empty
// cursor as none: an empty one is left out, the first page.
func pageQueryParams(page *apigen.PageInfo) []QueryParam {
	maxLength := ir.PageCursorMaxLength
	minLimit, maxLimit := 1.0, float64(page.MaxLimit)
	return []QueryParam{
		{
			Name:              apigen.PageCursorParam,
			RustName:          toRustFieldName(apigen.PageCursorParam),
			RustType:          "String",
			ValidateMaxLength: &maxLength,
			ValidatePattern:   ir.PageCursorPattern,
			EmptyIsAbsent:     true,
		},
		{
			Name:        apigen.PageLimitParam,
			RustName:    toRustFieldName(apigen.PageLimitParam),
			RustType:    "i64",
			ValidateMin: &minLimit,
			ValidateMax: &maxLimit,
		},
	}
}

// listAllPagination decides whether an endpoint gets an auto-paginating
// `{method}_all` variant and returns the page size to generate. Eligible
// endpoints are plain GET-style lists: array output, optional-only query
// params including f64 `limit`/`offset`, and a schema-declared max on
// `limit` (the server's page-size clamp). Anything with a body, path
// params, or encryption keeps only the single-page method, and a
// @paginated operation gets the cursor-following `{method}_all` instead.
// A filter (D106) is a field of the query struct, which either `_all`
// sends with every page.
func listAllPagination(
	ep apigen.EndpointInfo,
	pathParams []PathParam,
	pathQueryBindings []PathQueryBinding,
	queryParams []QueryParam,
	scalarArgs []ScalarArg,
	hasRequiredQueryParams bool,
) (bool, int) {
	// A paged operation (D60) has its own <method>_all, which follows the
	// page's next, and its limit is the page's, not an offset's.
	if ep.Page != nil {
		return false, 0
	}
	// It gathers the pages into one Vec, which a map or a list that may be
	// null (an Option) is not.
	if !ep.OutputIsArray || ep.OutputIsMap || ep.OutputNullable || ep.HasInput || ep.HasFileUpload || ep.Encrypted {
		return false, 0
	}
	if len(pathParams) > 0 || len(pathQueryBindings) > 0 || len(scalarArgs) > 0 || hasRequiredQueryParams {
		return false, 0
	}

	var limitMax *float64
	hasOffset := false
	for _, param := range queryParams {
		switch param.Name {
		case "limit":
			if param.RustType != "f64" {
				return false, 0
			}
			limitMax = param.ValidateMax
		case "offset":
			if param.RustType != "f64" {
				return false, 0
			}
			hasOffset = true
		}
	}
	if limitMax == nil || !hasOffset {
		return false, 0
	}
	pageSize := int(*limitMax)
	if pageSize < 1 {
		return false, 0
	}
	return true, pageSize
}

// outputType is the Rust type of a response: the qualified output type in
// arrayDepth Vec levels, in a HashMap of String keys when isMap, as a map
// argument is, and in an Option when nullable, None for null.
func outputType(typeName string, arrayDepth int, isMap, nullable bool) string {
	base := qualifyType(typeName)
	if base == "" {
		base = "serde_json::Value"
	}
	rustType := rustListType(base, arrayDepth)
	if isMap {
		rustType = "std::collections::HashMap<String, " + rustType + ">"
	}
	if nullable {
		rustType = "Option<" + rustType + ">"
	}
	return rustType
}

// rustListType wraps a Rust element type in depth Vec levels: "T",
// "Vec<T>" or "Vec<Vec<T>>".
func rustListType(elem string, depth int) string {
	return codegen.WrapArray(elem, depth, func(inner string) string { return "Vec<" + inner + ">" })
}

var pathParamPattern = regexp.MustCompile(`\{([a-zA-Z0-9_]+)\}`)

// convertPathToRustFormat converts an /api/... path with {param} placeholders
// into the inside of a Rust format! string literal plus its argument
// expressions; a path with no placeholder is returned as it is. Placeholders are
// bound, in order of preference, to: the namespace scope field (`self.<name>`),
// a generated method path parameter, or a query-struct field (operations
// declared with QueryParam<> arguments embed the same values in the @rest
// path). Query-bound placeholders are returned so the template can
// destructure the query struct into locals before building the path.
func convertPathToRustFormat(ep apigen.EndpointInfo, isScopedNS bool, scopeParamName string) (string, []string, []PathQueryBinding) {
	matches := pathParamPattern.FindAllStringSubmatch(ep.Path, -1)
	if len(matches) == 0 {
		return ep.Path, nil, nil
	}

	pathParamNames := make(map[string]struct{}, len(ep.PathParams))
	for _, param := range ep.PathParams {
		pathParamNames[param.Name] = struct{}{}
	}
	queryParamRequired := make(map[string]bool, len(ep.QueryParams))
	for _, param := range ep.QueryParams {
		queryParamRequired[param.Name] = param.Required
	}

	// The path's text between its placeholders is schema text: each piece
	// is written as format! reads it as text (rustutil.EscapeFormat).
	var format strings.Builder
	rest := ep.Path
	args := make([]string, 0, len(matches))
	var queryBindings []PathQueryBinding
	for _, match := range matches {
		paramName := match[1]
		if at := strings.Index(rest, "{"+paramName+"}"); at >= 0 {
			format.WriteString(rustutil.EscapeFormat(rest[:at]) + "{}")
			rest = rest[at+len(paramName)+2:]
		}
		rustName := toRustFieldName(paramName)

		if isScopedNS && paramName == scopeParamName {
			args = append(args, "self."+rustName)
			continue
		}
		if _, isPathParam := pathParamNames[paramName]; !isPathParam {
			if required, isQueryParam := queryParamRequired[paramName]; isQueryParam {
				queryBindings = append(queryBindings, PathQueryBinding{
					Name:     paramName,
					RustName: rustName,
					Required: required,
				})
			}
		}
		args = append(args, rustName)
	}

	format.WriteString(rustutil.EscapeFormat(rest))
	return format.String(), args, queryBindings
}

// WriteSDKWithTools writes the generated Rust SDK crate and optional tool calling artifacts.
func WriteSDKWithTools(output *SDKOutput, apiOutput *apigen.APIOutput, outputDir, typesDir string, clock codegen.Clock) error {
	if output == nil {
		return nil
	}

	srcDir := filepath.Join(outputDir, "src")
	namespacesDir := filepath.Join(srcDir, "namespaces")
	dirs := []string{srcDir, namespacesDir}
	if apiOutput != nil {
		dirs = append(dirs, filepath.Join(outputDir, "tools"))
	}
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("failed to create directory %s: %w", dir, err)
		}
	}

	output.TypesDependencyPath = rustapigen.ResolveTypesDependencyPath(outputDir, typesDir)
	if err := annotateUnionValidators(output, apiOutput, typesDir); err != nil {
		return err
	}

	files := []struct {
		templateName string
		outputPath   string
		label        string
	}{
		{"cargo.tmpl", filepath.Join(outputDir, "Cargo.toml"), "Cargo.toml"},
		{"lib.tmpl", filepath.Join(srcDir, "lib.rs"), "src/lib.rs"},
		{"errors.tmpl", filepath.Join(srcDir, "errors.rs"), "src/errors.rs"},
		{"runtime.tmpl", filepath.Join(srcDir, "runtime.rs"), "src/runtime.rs"},
		{"client.tmpl", filepath.Join(srcDir, "client.rs"), "src/client.rs"},
		{"sdk.tmpl", filepath.Join(srcDir, "sdk.rs"), "src/sdk.rs"},
		{"namespace-mod.tmpl", filepath.Join(namespacesDir, "mod.rs"), "src/namespaces/mod.rs"},
		{"readme.tmpl", filepath.Join(outputDir, "README.md"), "README.md"},
	}
	for _, file := range files {
		if err := generateFile(file.templateName, file.outputPath, output); err != nil {
			return fmt.Errorf("failed to generate %s: %w", file.label, err)
		}
	}
	if output.HasSubscribableEndpoints {
		if err := generateFile("subscribe.tmpl", filepath.Join(srcDir, "subscribe.rs"), output); err != nil {
			return fmt.Errorf("failed to generate src/subscribe.rs: %w", err)
		}
	}

	for _, ns := range output.Namespaces {
		namespaceOutput := namespaceTemplateData{
			SDK:       output,
			Namespace: ns,
		}

		path := filepath.Join(namespacesDir, ns.ModuleName+".rs")
		if err := generateFile("namespace.tmpl", path, namespaceOutput); err != nil {
			return fmt.Errorf("failed to generate namespace %s: %w", ns.Name, err)
		}
	}

	if apiOutput != nil {
		toolsOutput, err := GenerateTools(output, apiOutput, clock)
		if err != nil {
			return fmt.Errorf("failed to generate tools metadata: %w", err)
		}
		if toolsOutput != nil && len(toolsOutput.Tools) > 0 {
			if err := toolsutil.WriteDocuments(
				filepath.Join(outputDir, "tools"),
				toolsOutput,
				[]toolsutil.Document{
					toolsutil.OpenAIDocument,
					toolsutil.AnthropicDocument,
					toolsutil.SchemaDocument,
					toolsutil.MCPAuditDocument,
				},
			); err != nil {
				return err
			}
		}
		if output.MCPDispatch {
			if toolsOutput == nil {
				toolsOutput = &ToolsOutput{}
			}
			dispatch, err := buildToolDispatch(output, apiOutput, toolsOutput)
			if err != nil {
				return err
			}
			if err := generateFile("tool-dispatch.tmpl", filepath.Join(srcDir, "tool_dispatch.rs"), dispatch); err != nil {
				return fmt.Errorf("failed to generate src/tool_dispatch.rs: %w", err)
			}
		}
	} else if output.MCPDispatch {
		return fmt.Errorf("the tool dispatch of %s needs the API its tools are read from", output.SchemaName)
	}

	return nil
}

func generateFile(templateName, outputPath string, data interface{}, customFuncs ...template.FuncMap) error {
	funcs := templateFuncs()
	if len(customFuncs) > 0 && customFuncs[0] != nil {
		funcs = codegen.MergeTemplateFuncs(funcs, customFuncs[0])
	}

	return codegen.GenerateFile(
		codegen.NewFileConfig(templatesFS, templateName, outputPath, data, funcs),
	)
}

// sendsText reports whether a parameter's value is text on the wire: not a
// number or a boolean, whose text never is empty or holds a comma or
// surrounding space.
func sendsText(param apigen.Param) bool {
	return !param.IsInt && !param.IsFloat && !param.IsBool &&
		param.Type != codegen.PrimitiveNumber && param.Type != codegen.PrimitiveBoolean
}

// runtimeRules drops a zero list minimum: a Rust collection length is
// unsigned, so the check is always true and `len() < 0` draws a compiler
// warning. A positive minimum is kept.
func runtimeRules(rules ir.ValueRules) ir.ValueRules {
	if rules.ValidateListMin != nil && *rules.ValidateListMin == 0 {
		rules.ValidateListMin = nil
	}
	return rules
}

func templateFuncs() template.FuncMap {
	return rustapigen.TemplateFuncs(template.FuncMap{
		"join":                strings.Join,
		"behavior_member_doc": toolsutil.BehaviorMemberDoc,
		// rustDoc writes doc text after a method's "    /// ", each line
		// after the first on a "    /// " line of its own (rustutil.DocText).
		"rustDoc": func(s string) string {
			return strings.ReplaceAll(rustutil.DocText(s), "\n", "\n    /// ")
		},
		// float64Lit renders a schema validate bound as a Rust f64 literal.
		// Go's default float formatting drops the fraction for integral
		// values ("250"), which fails to compile against an f64 operand.
		"float64Lit": func(value *float64) string {
			if value == nil {
				return "0.0"
			}
			formatted := strconv.FormatFloat(*value, 'f', -1, 64)
			if !strings.ContainsAny(formatted, ".eE") {
				formatted += ".0"
			}
			return formatted
		},
	})
}

func qualifyType(typeName string) string {
	if mapped, ok := rustutil.PrimitiveToRustType(typeName); ok {
		return mapped
	}

	if typeName == "" {
		return ""
	}
	symbol := codegen.BuildScalarTokens(typeName).Symbol
	if symbol == "" {
		symbol = typeName
	}
	return "types::" + symbol
}

func mapURLParamToRust(typeName string) string {
	mapped := qualifyType(typeName)
	if mapped == "" {
		return "String"
	}
	return mapped
}

func toRustTypeName(name string) string {
	normalized := codegen.ToSnakeCase(strings.TrimSpace(name))
	if normalized == "" {
		return "Value"
	}

	var cleaned strings.Builder
	for _, r := range normalized {
		switch {
		case unicode.IsLetter(r), unicode.IsDigit(r):
			cleaned.WriteRune(unicode.ToLower(r))
		default:
			cleaned.WriteRune('_')
		}
	}
	normalized = rustutil.CollapseUnderscores(strings.Trim(cleaned.String(), "_"))
	if normalized == "" {
		return "Value"
	}

	parts := strings.Split(normalized, "_")
	var b strings.Builder
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}

		wroteFirst := false
		for _, r := range part {
			if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
				continue
			}
			if !wroteFirst {
				if unicode.IsDigit(r) {
					b.WriteRune('N')
				}
				b.WriteRune(unicode.ToUpper(r))
				wroteFirst = true
				continue
			}
			b.WriteRune(unicode.ToLower(r))
		}
	}

	result := b.String()
	if result == "" {
		return "Value"
	}
	if result[0] >= '0' && result[0] <= '9' {
		return "N" + result
	}
	return result
}

func toRustMethodName(name string) string {
	return toRustIdentifier(name, "call")
}

func toRustFieldName(name string) string {
	return toRustIdentifier(name, "value")
}

func toRustModuleName(name string) string {
	return toRustIdentifier(name, "root")
}

func toRustIdentifier(name, fallback string) string {
	return rustutil.Identifier(name, fallback)
}

// FormatSDK runs cargo fmt on the generated Rust SDK crate.
func FormatSDK(outputDir string) error {
	if err := codegen.RunTool(outputDir, "cargo", "fmt"); err != nil {
		return fmt.Errorf("format rust sdk files with cargo fmt: %w", err)
	}
	return nil
}

// CompileSDK validates generated Rust SDK code with cargo check.
func CompileSDK(outputDir string) error {
	if err := codegen.RunTool(outputDir, "cargo", "check"); err != nil {
		return fmt.Errorf("rust sdk compilation failed: %w", err)
	}
	return nil
}

// HasUnionArgs reports whether an argument holds a union the types crate
// validates (ScalarArg.UnionValidator).
func (e EndpointInfo) HasUnionArgs() bool {
	for _, arg := range e.ScalarArgs {
		if arg.UnionValidator != "" {
			return true
		}
	}
	return false
}

// unionValidatorPattern finds the union validators of a types crate's
// validators.rs: pub fn validate_<union>(value: &Value) -> ValidationErrors.
var unionValidatorPattern = regexp.MustCompile(`(?m)^pub fn (validate_[a-z0-9_]+)\(value: &Value\) -> ValidationErrors \{`)

// annotateUnionValidators sets the validator of each argument and input
// field whose type is a union (apiOutput.TypeUnions) that the types crate
// in typesDir validates, read from its validators.rs. A types crate
// without one, or a union it does not validate, leaves them unchecked.
func annotateUnionValidators(output *SDKOutput, apiOutput *apigen.APIOutput, typesDir string) error {
	if apiOutput == nil || len(apiOutput.TypeUnions) == 0 || typesDir == "" {
		return nil
	}
	source, err := os.ReadFile(filepath.Join(typesDir, "src", "validators.rs"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the types crate's validators: %w", err)
	}
	validators := map[string]bool{}
	for _, match := range unionValidatorPattern.FindAllStringSubmatch(string(source), -1) {
		validators[match[1]] = true
	}
	validatorOf := func(typeName string) string {
		if _, ok := apiOutput.TypeUnions[typeName]; !ok {
			return ""
		}
		if fn := "validate_" + codegen.ToSnakeCase(typeName); validators[fn] {
			return fn
		}
		return ""
	}
	var containsUnion func(typeName string, seen map[string]bool) bool
	containsUnion = func(typeName string, seen map[string]bool) bool {
		if _, ok := apiOutput.TypeUnions[typeName]; ok {
			return true
		}
		if seen[typeName] {
			return false
		}
		seen[typeName] = true
		for _, field := range apiOutput.TypeFields[typeName] {
			if containsUnion(field.Type, seen) {
				return true
			}
		}
		return false
	}
	objectValidatorOf := func(typeName string) string {
		if _, isUnion := apiOutput.TypeUnions[typeName]; isUnion {
			return ""
		}
		if !containsUnion(typeName, map[string]bool{}) {
			return ""
		}
		if fn := "validate_" + codegen.ToSnakeCase(typeName); validators[fn] {
			return fn
		}
		return ""
	}
	// Every endpoint, the members' included.
	var endpoints []*EndpointInfo
	for n := range output.Namespaces {
		ns := &output.Namespaces[n]
		for e := range ns.Endpoints {
			endpoints = append(endpoints, &ns.Endpoints[e])
		}
		for m := range ns.Members {
			for e := range ns.Members[m].Endpoints {
				endpoints = append(endpoints, &ns.Members[m].Endpoints[e])
			}
		}
	}
	for _, endpoint := range endpoints {
		for a := range endpoint.ScalarArgs {
			arg := &endpoint.ScalarArgs[a]
			fn := validatorOf(arg.typeName)
			if fn == "" {
				fn = objectValidatorOf(arg.typeName)
			}
			if arg.UnionValidator = fn; arg.UnionValidator != "" {
				output.ChecksUnions = true
			}
		}
		endpoint.InputUnionFields = nil
		hasDirectVariant := false
		for _, field := range endpoint.inputFields {
			if fn := validatorOf(field.Type); fn != "" {
				endpoint.InputUnionFields = append(endpoint.InputUnionFields, InputUnionField{Name: field.Name, Validator: fn, ArrayDepth: field.ArrayDepth(), IsMap: field.IsMap})
				output.ChecksUnions = true
			} else if _, isUnion := apiOutput.TypeUnions[field.Type]; isUnion {
				// A variant union field's validator takes its sibling beside it,
				// so validate the containing input type as a whole below.
				hasDirectVariant = true
			} else if fn := objectValidatorOf(field.Type); fn != "" {
				endpoint.InputUnionFields = append(endpoint.InputUnionFields, InputUnionField{Name: field.Name, Validator: fn, ArrayDepth: field.ArrayDepth(), IsMap: field.IsMap})
				output.ChecksUnions = true
			}
		}
		if hasDirectVariant && endpoint.InputSchemaName != "" {
			if fn := "validate_" + codegen.ToSnakeCase(endpoint.InputSchemaName); validators[fn] {
				endpoint.InputUnionFields = append(endpoint.InputUnionFields, InputUnionField{Name: "", Validator: fn})
				output.ChecksUnions = true
			}
		}
	}
	return nil
}
