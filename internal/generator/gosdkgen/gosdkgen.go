// Package gosdkgen generates Go SDK code from API schema definitions.
package gosdkgen

import (
	"embed"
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

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/goutil"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sdkgen"
	"github.com/parable-work/superschematic/internal/generator/toolsutil"
	"github.com/parable-work/superschematic/internal/profile"
	ir "github.com/parable-work/superschematic/ir"
)

//go:embed templates/*.tmpl
var templatesFS embed.FS

// SetReplacePaths sets the go.mod replace directive paths, relative to the
// output directory, for the HTTP runtime and the modules it requires from
// a checkout, the schema runtime and the schema IR, which an SDK with a
// filtered endpoint reaches (D106). An unset path emits no directive, so
// the module resolves the published runtime.
func SetReplacePaths(output *SDKOutput, paths naming.LocalPaths, outputDir string) error {
	for _, replace := range []struct {
		name, target string
		rel          *string
	}{
		{"http runtime", paths.HTTPRuntimeGo, &output.HTTPRuntimeReplacePath},
		{"schema runtime", paths.SchemaRuntimeGo, &output.SchemaRuntimeReplacePath},
		{"schema IR", paths.SchemaIR, &output.SchemaIRReplacePath},
	} {
		rel, err := naming.RelPath(outputDir, replace.target)
		if err != nil {
			return fmt.Errorf("%s replace path: %w", replace.name, err)
		}
		*replace.rel = rel
	}
	return nil
}

// RuntimeReplaces are the go.mod replace directives of the runtime modules
// an SDK with a filtered endpoint reaches (D106), for the paths
// SetReplacePaths set: the HTTP runtime, and the schema runtime and the
// schema IR it requires, which a replaced checkout's own go.mod does not
// replace for the SDK. A module the types module's go.mod already
// replaces (TypeModuleReplaces) is left to that directive. An SDK without
// a filtered endpoint has none.
func (o *SDKOutput) RuntimeReplaces() []ModuleReplace {
	if !o.HasFilteredEndpoints {
		return nil
	}
	replaced := map[string]bool{}
	for _, replace := range o.TypeModuleReplaces {
		replaced[replace.Module] = true
	}
	var replaces []ModuleReplace
	for _, replace := range []ModuleReplace{
		{o.Naming.HTTPRuntimeGoModule, o.HTTPRuntimeReplacePath},
		{o.Naming.SchemaRuntimeGoModule, o.SchemaRuntimeReplacePath},
		{o.Naming.SchemaIRGoModule, o.SchemaIRReplacePath},
	} {
		if replace.RelPath != "" && !replaced[replace.Module] {
			replaces = append(replaces, replace)
		}
	}
	return replaces
}

// SetReleasePins keeps the pins (naming.Naming.ReleasePins) of the runtime
// modules the SDK reaches: the scalar library and the schema IR through its
// types module and, when an endpoint takes filters, the HTTP runtime and
// the schema runtime it builds on. go.mod requires those it requires at
// their pins and replaces every version of each pinned module with its
// pin.
func SetReleasePins(output *SDKOutput, pins naming.Pins) {
	n := output.Naming
	modules := []string{n.ScalarGoModule, n.SchemaIRGoModule}
	if output.HasFilteredEndpoints {
		modules = append(modules, n.HTTPRuntimeGoModule, n.SchemaRuntimeGoModule)
	}
	output.Pins = pins.Of(modules...)
}

// SDKOutput contains all generated Go SDK metadata.
type SDKOutput struct {
	SchemaName             string
	ModulePath             string
	PackageName            string
	TypesModule            string
	TypesReplacePath       string
	TypeModuleReplaces     []ModuleReplace
	HTTPRuntimeReplacePath string // set by SetReplacePaths; empty omits the directive
	// SchemaRuntimeReplacePath and SchemaIRReplacePath are the paths of the
	// modules the HTTP runtime requires, set by SetReplacePaths; empty
	// omits the directive (RuntimeReplaces).
	SchemaRuntimeReplacePath string
	SchemaIRReplacePath      string
	Pins                     naming.Pins // set by SetReleasePins; empty pins nothing
	SDKStructName            string
	Namespaces               []NamespaceInfo
	HasPushDevices           bool
	HasAuth                  bool
	Runtime                  RuntimeSurface
	Timestamp                string
	Version                  string
	Naming                   naming.Naming

	// IndirectModules are the Go types modules TypesModule imports,
	// directly or through one another, sorted; the dispatch layer sets them
	// before WriteSDK. go.mod requires them as indirect, and
	// TypeModuleReplaces, copied from the types module's go.mod, replaces
	// them.
	IndirectModules []string

	// ValidatesListElements reports whether a namespace validates the
	// elements of an array-of-arrays argument, a map argument or a list
	// query parameter whose type may carry its own validation (not a Go
	// primitive); namespaces/validation.go then carries the
	// validateListElement helper those checks call.
	ValidatesListElements bool
	// ValidatesUnionArgs reports whether an endpoint takes an argument
	// whose type is a union, alone or in a list (ScalarArg.UnionWrapper);
	// namespaces/validation.go then carries appendUnionValidationErrors.
	ValidatesUnionArgs bool
	// HasQueryLists reports whether an endpoint takes a list query
	// parameter; runtime/runtime.go then carries AddQueryList.
	HasQueryLists bool
	// ChecksQueryListItems reports whether a list query parameter's items
	// are sent as text; namespaces/validation.go then carries the
	// checkQueryListItem helper.
	ChecksQueryListItems bool
	// HasDecimalArgRules reports whether an endpoint argument declares
	// precision/scale rules; namespaces/validation.go then carries
	// checkDecimalDigits.
	HasDecimalArgRules bool
	// QueryPatterns are the distinct patterns of the query parameters,
	// sorted. namespaces/validation.go declares a variable for each
	// (goutil.PatternVar), which compiles it once for every namespace.
	QueryPatterns []string
	// HasVectorArgRules reports whether an endpoint argument declares
	// dimensions rules; namespaces/validation.go then carries
	// checkVectorDimensions.
	HasVectorArgRules bool
	// HasPathParams reports whether an endpoint's path takes a value;
	// namespaces/common.go then carries the pathSegment helper that
	// encodes it.
	HasPathParams bool
	// HasPagedEndpoints reports whether an endpoint pages its list
	// (@paginated, D60); runtime/runtime.go then carries PageRequest, Page
	// and AllItems, and namespaces/validation.go pageLimitErrors.
	HasPagedEndpoints bool
	// HasExports reports whether an endpoint is an export (#820): the
	// runtime package then holds ExportRows, which reads one.
	HasExports bool
	// HasShareLinks reports whether a share link alone reaches an endpoint
	// (#1360), which gates SDKConfig.ShareLink.
	HasShareLinks bool
	// HasOperationTimeouts reports whether an endpoint may take longer than
	// the client's 30 seconds (EndpointInfo.ClientTimeout); runtime/runtime.go
	// then carries WithOperationTimeout, and the client reads it.
	HasOperationTimeouts bool
	// HasSubscribableEndpoints reports whether an endpoint carries
	// @subscribable (#696); the SDK then defines SubscribeOptions and
	// DoSubscribe for SSE live subscriptions.
	HasSubscribableEndpoints bool
	// MultiplexWebSocketPath is outputs.api.subscriptions.multiplexWebSocket (#927).
	MultiplexWebSocketPath string
	// HasSortedEndpoints reports whether a paged endpoint takes a sort
	// (SortBy, D60 amended), which the README's paged lists then name.
	HasSortedEndpoints bool
	// HasFilteredEndpoints reports whether an endpoint takes a filter
	// (FilterBy, D106): its namespace then imports the HTTP runtime's
	// filterparse, whose typed filters the method takes and whose Query
	// writes the bracket form, so go.mod requires the HTTP runtime;
	// namespaces/common.go carries filterMember, and the README names the
	// filters.
	HasFilteredEndpoints bool
}

// ModuleReplace describes a go.mod replace directive needed by generated SDK modules.
type ModuleReplace struct {
	Module  string
	RelPath string
}

// RuntimeSurface describes runtime/client feature switches for templates.
type RuntimeSurface struct {
	HasAuth              bool
	SupportsTokenStorage bool
	SupportsTokenRefresh bool
	SupportsInterceptors bool
}

// NamespaceInfo represents a namespace with its endpoints.
type NamespaceInfo struct {
	Name             string
	StructName       string
	FieldName        string
	IsScopedNS       bool
	ScopeParamName   string
	ScopeFieldName   string
	ScopeFieldGoName string
	RequiresTypes    bool
	NeedsURLPkg      bool
	NeedsRuntimePkg  bool
	NeedsFmtPkg      bool
	NeedsStringsPkg  bool
	Endpoints        []EndpointInfo
	// Members are the namespace's fields that hold the operations of a
	// table's behavior uses (D103), one per use: OrderNamespace.Status.
	// Their endpoints are not in Endpoints.
	Members []MemberInfo
}

// MemberInfo is a namespace's field holding the operations of one
// behavior use (D103), a struct of its own in the namespace's file.
type MemberInfo struct {
	// FieldName is the field, the use's name in PascalCase
	// (PaymentStatus).
	FieldName string
	// StructName is the field's struct (ShipmentPaymentStatusOperations).
	StructName string
	// Use, Type and Behavior are the use's id, its table and its
	// behavior.
	Use, Type, Behavior string
	// Endpoints are the use's operations, each method named for its
	// operation (Transition).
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

// endpoints calls visit with each endpoint of the namespace, its members'
// included, to change it in place.
func (n *NamespaceInfo) endpoints(visit func(*EndpointInfo)) {
	for i := range n.Endpoints {
		visit(&n.Endpoints[i])
	}
	for m := range n.Members {
		for i := range n.Members[m].Endpoints {
			visit(&n.Members[m].Endpoints[i])
		}
	}
}

// namespaceTemplateData is the data namespace.tmpl renders a namespace's
// file from.
type namespaceTemplateData struct {
	SDK              *SDKOutput
	Namespace        NamespaceInfo
	NeedsFmt         bool
	NeedsURL         bool
	NeedsRuntime     bool
	NeedsTypes       bool
	NeedsStrings     bool
	NeedsTime        bool
	NeedsFilterparse bool
	NeedsJSON        bool
	NeedsIter        bool
}

// MemberData is the template's data for a member's struct: the namespace
// with the member's struct and endpoints as its own, unscoped, since a
// member takes no scope.
func (d namespaceTemplateData) MemberData(member MemberInfo) namespaceTemplateData {
	ns := d.Namespace
	ns.StructName = member.StructName
	ns.Endpoints = member.Endpoints
	ns.Members = nil
	ns.IsScopedNS, ns.ScopeParamName, ns.ScopeFieldName, ns.ScopeFieldGoName = false, "", "", ""
	d.Namespace = ns
	return d
}

// EndpointInfo represents a single API endpoint for the Go SDK.
type EndpointInfo struct {
	// OperationID is the API endpoint's handler name, the operation id the
	// tool documents name the operation by.
	OperationID              string
	MethodName               string
	HTTPMethod               string
	PathFormat               string
	PathArgs                 []string
	InputType                string
	OutputType               string
	OutputGoType             string
	OutputUnionWrapperGoType string
	IsUnionOutput            bool
	HasInput                 bool
	RequiresAuth             bool
	PathParams               []PathParam
	QueryParams              []QueryParam
	ScalarArgs               []ScalarArg
	HasScalarArgs            bool
	ScalarInputStructName    string
	QueryStructName          string
	HasQueryParams           bool
	Description              string
	Encrypted                bool
	HasEncryptedBody         bool
	HasFileUpload            bool
	FileUploadFields         []FileUploadField
	FilesStructName          string
	// Filter is the endpoint's FilterBy (D106), nil when it takes none.
	// The query struct then holds a *FilterStructName under FilterGoName,
	// whose members are FilterFields, and the method writes it into the
	// request's query as the bracket form.
	Filter           *apigen.FilterInfo
	FilterStructName string
	FilterGoName     string
	FilterFields     []FilterField
	// Sort is the endpoint's SortBy (D60, amended), paged or unpaged, nil
	// when the endpoint does not sort. The query struct holds SortTypeName
	// under SortGoName instead of a raw *string query parameter.
	Sort             *apigen.PageSort
	SortTypeName     string
	SortTermTypeName string
	SortGoName       string
	SortTerms        []SortTerm
	// FileDownload marks a FileDownload result (D81): the method returns
	// the runtime's DownloadedFile, the bytes and the filename.
	FileDownload bool
	// BinaryStreamContentType is the media type an @httpBinaryStream
	// operation streams its success body as (D167), "" for every other:
	// the method returns *runtime.BinaryStream, not OutputType.
	BinaryStreamContentType string
	// ExportGoType is the row an export yields (#820), "" for every other:
	// the method returns an iterator of them, over the stream the
	// unexported StreamMethodName opens.
	ExportGoType string
	// Idempotent marks an @idempotent operation (D140): the method sends
	// an Idempotency-Key, the one its context carries
	// (runtime.WithIdempotencyKey) or a UUID it makes.
	Idempotent bool
	// ClientTimeout is how many seconds the client waits for an attempt when
	// SDKConfig does not say it (apigen.EndpointInfo.ClientTimeout), 0 for its
	// default.
	ClientTimeout int

	// OutputArrayDepth is the number of list levels of the response: 0, 1
	// for a list, 2 for a list of lists. For a map it is the list levels
	// of a value.
	OutputArrayDepth int
	// OutputIsMap marks a map response, map[string] of the output at
	// OutputArrayDepth (Record<string, T> or Record<string, T[]>).
	OutputIsMap bool
	// OutputNullable marks a response that may be null (Nullable<T>). One
	// union value then decodes through a pointer to its wrapper, and null
	// returns nil.
	OutputNullable bool
	// OutputUnionGoType is the union a union response holds (types.X),
	// each element of a list of it decoded through its wrapper.
	OutputUnionGoType string

	// Page is the endpoint's @paginated (D60), nil when it does not page.
	// The method then takes a runtime.PageRequest after its arguments and
	// returns a runtime.Page of ItemGoType (OutputGoType), and
	// AllMethodName yields the items of every page in turn.
	Page          *apigen.PageInfo
	ItemGoType    string
	AllMethodName string

	// Subscribable carries the endpoint's @subscribable configuration (#696)
	// and SubscribeMethodName is the generated Subscribe<Method> iterator name.
	Subscribable        *ir.SubscribableConfig
	SubscribeMethodName string
	// SubscribeGoType is the type the subscribe iterator yields: the
	// output type, but the row type of a delta subscription of a list or a
	// page, each of whose item frames carries one row (#927).
	SubscribeGoType string
	// SubscribeDecodesRow marks a delta subscription of a list or a page:
	// the iterator yields one row per item frame.
	SubscribeDecodesRow bool
}

// InputGoType is the type of the method's input parameter: the input
// type, else the struct that holds the scalar arguments, else "" when the
// method takes no input. The method's parameter list and the tools'
// method-argument binding both read it.
func (e EndpointInfo) InputGoType() string {
	switch {
	case e.HasInput:
		return e.InputType
	case e.HasScalarArgs:
		return e.ScalarInputStructName
	}
	return ""
}

// PathParam represents a path parameter.
type PathParam struct {
	Name   string
	GoName string
	GoType string
}

// QueryParam represents a query string parameter.
type QueryParam struct {
	Name     string
	GoName   string
	GoType   string
	Required bool
	Pointer  bool

	ir.ValueRules

	// IsArray marks a list parameter (QueryParam<T[]>), typed []T as the
	// Go route takes it and sent as one comma-separated value. An empty
	// list is left out, the route refusing a present empty value, and an
	// item is checked at name[i]: against the argument's rules, and,
	// unless IsGoPrimitive, by its own validation.
	IsArray       bool
	IsGoPrimitive bool
	// ItemIsText marks a list whose items are not numbers or booleans, so
	// one may be empty or hold a comma or surrounding space, which the
	// comma-separated value cannot carry.
	ItemIsText bool
}

// outsidePart is the Go condition that is true for a set text value that the
// parameter's Validate leaves out of its enum.
func outsidePart(p QueryParam, value string) string {
	terms := []string{value + ` != ""`}
	for _, member := range p.ValidateIn {
		terms = append(terms, fmt.Sprintf("%s != %q", value, member))
	}
	return strings.Join(terms, " && ")
}

// HasItemRules reports whether an item of a list parameter has a check
// beyond checkQueryListItem: a length or pattern rule on its text, a range
// rule on its number, or its own validation.
func (p QueryParam) HasItemRules() bool {
	if !p.IsArray {
		return false
	}
	if p.ItemIsText {
		return p.HasText() || p.HasDecimal() || !p.IsGoPrimitive
	}
	return p.HasRange()
}

// ChecksItems reports whether the SDK checks each item of a list
// parameter before the request.
func (p QueryParam) ChecksItems() bool {
	return p.IsArray && (p.ItemIsText || p.HasItemRules())
}

// ChecksListMin reports whether a list parameter's listMin bounds a list
// the SDK sends: one of at least one item, as an empty list is left out.
func (p QueryParam) ChecksListMin() bool {
	return p.IsArray && p.ValidateListMin != nil && *p.ValidateListMin > 1
}

// ValidatesWhenSet reports whether the SDK checks the parameter's value
// when the query struct is not nil.
func (p QueryParam) ValidatesWhenSet() bool {
	if p.IsArray {
		return p.ChecksListMin() || p.ValidateListMax != nil || p.ChecksItems()
	}
	return p.HasValue()
}

// Validates reports whether the SDK checks the parameter before the
// request: its value, or, for a required list, that it has an item.
func (p QueryParam) Validates() bool {
	return p.ValidatesWhenSet() || (p.IsArray && p.Required)
}

// ScalarArg represents a scalar input argument for an endpoint.
type ScalarArg struct {
	Name     string
	GoName   string
	GoType   string
	Required bool
	Pointer  bool
	IsArray  bool

	ir.ValueRules

	// IsArrayOfArrays marks a T[][] argument ([][]T; IsArray is also set).
	// Each inner list is checked for nil and, unless IsGoPrimitive, each
	// element runs its own validation.
	IsArrayOfArrays bool
	IsGoPrimitive   bool
	// IsMap marks a map argument (Record<string, T>, map[string]T; with
	// IsArray, Record<string, T[]>, map[string][]T), typed as the Go route
	// takes it. A list value is checked for nil at name[key] and, unless
	// IsGoPrimitive, each value or list element runs its own validation at
	// name[key] or name[key][i].
	IsMap bool

	// UnionWrapper is the types package's <Union>Wrapper when the
	// argument's type is a union, alone or in a list or a map, and ""
	// otherwise; WriteSDK sets it from the types module. A union is an
	// interface with no Validate of its own, so each value is validated
	// through the wrapper, as the member it holds, its errors nested under
	// the value's path, as the route reports them.
	UnionWrapper string

	// typeName is the argument's schema type, which WriteSDK looks up
	// among the types module's unions.
	typeName string
}

// ValidatesMapValues reports whether the argument is a map whose values the
// SDK checks: a list value for nil, a value or element for its own
// validation.
func (a ScalarArg) ValidatesMapValues() bool {
	return a.IsMap && (a.IsArray || !a.IsGoPrimitive)
}

// FileUploadField represents file upload field metadata.
type FileUploadField struct {
	Name     string
	GoName   string
	Required bool
}

// SortTerm is one typed sort term constant (e.g. CatalogListItemsSortNameAsc = "name").
type SortTerm struct {
	ConstName string
	Value     string
}

func sortTypeName(sort *apigen.PageSort, prefix string) string {
	if sort == nil {
		return ""
	}
	return prefix + "Sort"
}

func sortTermTypeName(sort *apigen.PageSort, prefix string) string {
	if sort == nil {
		return ""
	}
	return prefix + "SortTerm"
}

func sortGoName(sort *apigen.PageSort) string {
	if sort == nil {
		return ""
	}
	return goutil.GoPublicIdentifier(sort.Param)
}

func sortTerms(sort *apigen.PageSort, prefix string) []SortTerm {
	if sort == nil {
		return nil
	}
	terms := make([]SortTerm, 0, len(sort.Fields)*2)
	for _, field := range sort.Fields {
		ident := goutil.GoPublicIdentifier(field)
		terms = append(terms,
			SortTerm{ConstName: prefix + "Sort" + ident + "Asc", Value: field},
			SortTerm{ConstName: prefix + "Sort" + ident + "Desc", Value: "-" + field},
		)
	}
	return terms
}

// FilterField is one member of a filter's struct (D106): the field's
// filter, a filterparse.Equals, Ordered or Text as the field's operators
// say, of the Go type an item of a list query parameter of the field's
// type has.
type FilterField struct {
	// Name is the item's field, by its JSON name, and GoName the member.
	Name   string
	GoName string
	// ValueGoType is the Go type of one value of the field, as
	// queryListElemGoType gives an item of a query list of its type, which
	// a filter's value is read as: int64, float64 or bool, string for the
	// string primitive, and otherwise the enum's or the scalar's type in
	// the types package (types.OrderStatus, types.IdentityUUID), as the Go
	// server's filter holds it.
	ValueGoType string
	// GoType is the member's type, without its pointer:
	// filterparse.Ordered[int64].
	GoType string
}

// filterStructName is the struct of an endpoint's filter, named as its
// query struct is: the namespace, the method and Filter
// (CatalogListPartsFilter); "" without a filter.
func filterStructName(filter *apigen.FilterInfo, prefix string) string {
	if filter == nil {
		return ""
	}
	return prefix + "Filter"
}

// filterGoName is the query struct's member that holds the filter, the
// argument's name (Filter); "" without a filter.
func filterGoName(filter *apigen.FilterInfo) string {
	if filter == nil {
		return ""
	}
	return goutil.GoPublicIdentifier(filter.Argument)
}

// filterFields are the members of an endpoint's filter struct, a member
// per field a caller may filter by, in FilterBy's order.
func filterFields(filter *apigen.FilterInfo, scalarSymbols map[string]string) []FilterField {
	if filter == nil {
		return nil
	}
	fields := make([]FilterField, len(filter.Fields))
	for i, field := range filter.Fields {
		value := queryListElemGoType(field.Value.Param, scalarSymbols)
		fields[i] = FilterField{
			Name:        field.Name,
			GoName:      goutil.GoPublicIdentifier(field.Name),
			ValueGoType: value,
			GoType:      "filterparse." + field.Shape() + "[" + value + "]",
		}
	}
	return fields
}

// ClientTypeName is the root client type of a service's Go SDK, which its
// New returns: ShopApiSDK for shop-api.
func ClientTypeName(schemaName string) string {
	return goutil.GoPublicIdentifier(schemaName) + "SDK"
}

// Generate generates Go SDK metadata from API output.
func Generate(apiOutput *apigen.APIOutput, modulePath, packageName string, clock codegen.Clock) (*SDKOutput, error) {
	if apiOutput == nil || len(apiOutput.Endpoints) == 0 {
		return nil, nil
	}
	names := apiOutput.Naming.OrDefault()
	if modulePath == "" {
		modulePath = names.GoSDKModule(apiOutput.SchemaName)
	}
	if packageName == "" {
		packageName = "sdk"
	}

	// Any operation that needs a caller gives the SDK its token methods,
	// public API or not, as in the TypeScript SDK.
	hasAuth := apiOutput.HasAuth
	output := &SDKOutput{
		SchemaName:     apiOutput.SchemaName,
		ModulePath:     modulePath,
		PackageName:    packageName,
		TypesModule:    apiOutput.TypesModule,
		SDKStructName:  ClientTypeName(apiOutput.SchemaName),
		HasAuth:        hasAuth,
		HasPushDevices: apiOutput.Deps.Wiring != nil && apiOutput.Deps.Wiring.PushDevices,
		Naming:         names,
		Runtime: RuntimeSurface{
			HasAuth:              hasAuth,
			SupportsTokenStorage: true,
			SupportsTokenRefresh: hasAuth,
			SupportsInterceptors: true,
		},
		Timestamp: clock.RFC3339(),
		Version:   "1.0.0",
	}

	symbols := scalarSymbols(apiOutput.Scalars)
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
				StructName: goutil.GoPublicIdentifier(nsName) + "Namespace",
				FieldName:  goutil.GoPrivateIdentifier(nsName),
			}
			namespaceMap[nsName] = ns
		}
		if endpoint.IsScopedEndpoint {
			ns.IsScopedNS = true
			ns.ScopeParamName = endpoint.ScopeParamName
			ns.ScopeFieldName = goutil.GoPrivateIdentifier(endpoint.ScopeParamName)
			ns.ScopeFieldGoName = goutil.GoPublicIdentifier(endpoint.ScopeParamName)
		}

		// A behavior operation is a method of its use's member, named for
		// the operation, its structs prefixed by the member's (D103).
		apiEndpoints[nsName] = append(apiEndpoints[nsName], endpoint)
		marker := endpoint.BehaviorOperation()
		prefix := goutil.GoPublicIdentifier(nsName)
		if marker != nil {
			prefix += codegen.ToPascalCase(marker.Use)
		}
		converted := convertEndpoint(endpoint, ns.IsScopedNS, ns.ScopeParamName, prefix, symbols)
		if marker != nil {
			converted.MethodName = codegen.ToPascalCase(marker.Operation)
		}
		if endpointUsesTypes(converted) {
			ns.RequiresTypes = true
		}
		for _, arg := range converted.ScalarArgs {
			if (arg.IsArrayOfArrays || arg.IsMap) && !arg.IsGoPrimitive {
				output.ValidatesListElements = true
			}
		}
		for _, arg := range converted.ScalarArgs {
			if arg.ValidatePrecision != nil {
				output.HasDecimalArgRules = true
			}
			if arg.ValidateDimensions != nil {
				output.HasVectorArgRules = true
			}
		}
		for _, param := range converted.QueryParams {
			output.QueryPatterns = append(output.QueryPatterns, param.ValidatePattern)
			if param.ValidatePrecision != nil {
				output.HasDecimalArgRules = true
			}
			if param.ValidateDimensions != nil {
				output.HasVectorArgRules = true
			}
			if !param.IsArray {
				continue
			}
			output.HasQueryLists = true
			if !param.IsGoPrimitive {
				output.ValidatesListElements = true
			}
			if param.ItemIsText {
				output.ChecksQueryListItems = true
			}
		}
		if endpoint.Operation != nil && endpoint.Operation.OpenToLinks {
			output.HasShareLinks = true
		}
		if converted.Page != nil {
			output.HasPagedEndpoints = true
		}
		if converted.ExportGoType != "" {
			output.HasExports = true
		}
		if converted.ClientTimeout > 0 {
			output.HasOperationTimeouts = true
		}
		if converted.Subscribable != nil {
			output.HasSubscribableEndpoints = true
		}
		if converted.Sort != nil {
			output.HasSortedEndpoints = true
		}
		if converted.Filter != nil {
			output.HasFilteredEndpoints = true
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
				FieldName:  codegen.ToPascalCase(member.Use),
				StructName: goutil.GoPublicIdentifier(nsName) + codegen.ToPascalCase(member.Use) + "Operations",
				Use:        member.Use, Type: member.Type, Behavior: member.Behavior,
			}
			for _, ep := range member.Endpoints {
				info.Endpoints = append(info.Endpoints, behaviorEndpoints[ep.HandlerName])
			}
			namespaceMap[nsName].Members = append(namespaceMap[nsName].Members, info)
		}
	}

	namespaces := make([]NamespaceInfo, 0, len(namespaceMap))
	for _, ns := range namespaceMap {
		sort.Slice(ns.Endpoints, func(i, j int) bool {
			return ns.Endpoints[i].MethodName < ns.Endpoints[j].MethodName
		})
		for _, ep := range ns.AllEndpoints() {
			if ep.HasQueryParams || (ep.HasScalarArgs && ep.HTTPMethod == "GET") || ep.Page != nil {
				ns.NeedsURLPkg = true
			}
			if ep.HasFileUpload || ep.HasEncryptedBody || len(ep.QueryParams) > 0 || ep.Page != nil {
				ns.NeedsRuntimePkg = true
			} else if ep.HasScalarArgs && ep.HTTPMethod == "GET" {
				// runtime.AddQueryParam is only called for non-array scalar args;
				// array args use strings.Join (comma-separated format).
				for _, arg := range ep.ScalarArgs {
					if !arg.IsArray {
						ns.NeedsRuntimePkg = true
						break
					}
				}
			}
			if len(ep.PathArgs) > 0 {
				ns.NeedsFmtPkg = true
				output.HasPathParams = true
			}
			if ep.HasScalarArgs && ep.HTTPMethod == "GET" {
				for _, arg := range ep.ScalarArgs {
					if arg.IsArray {
						ns.NeedsStringsPkg = true
						ns.NeedsFmtPkg = true
						break
					}
				}
			}
		}
		namespaces = append(namespaces, *ns)
	}
	sort.Slice(namespaces, func(i, j int) bool {
		return namespaces[i].Name < namespaces[j].Name
	})
	output.Namespaces = namespaces
	output.QueryPatterns = goutil.DistinctPatterns(output.QueryPatterns)

	return output, nil
}

func convertEndpoint(ep apigen.EndpointInfo, isScopedNS bool, scopeParamName string, nsPrefix string, scalarSymbols map[string]string) EndpointInfo {
	sdkPath := ep.Path
	sdkHTTPMethod := ep.Method
	pathFormat, pathArgs := convertPathToGoFormat(sdkPath, isScopedNS, scopeParamName)

	pathParams := make([]PathParam, 0, len(ep.PathParams))
	for _, param := range ep.PathParams {
		if isScopedNS && param.Name == scopeParamName {
			continue
		}
		pathParams = append(pathParams, PathParam{
			Name:   param.Name,
			GoName: goutil.GoPublicIdentifier(param.Name),
			GoType: mapScalarToGo(param),
		})
	}

	queryParams := make([]QueryParam, 0, len(ep.QueryParams))
	for _, param := range ep.QueryParams {
		if param.Sort != nil {
			continue
		}
		queryParam := QueryParam{
			Name:       param.Name,
			GoName:     goutil.GoPublicIdentifier(param.Name),
			GoType:     mapScalarToGo(param),
			Required:   param.Required,
			Pointer:    !param.Required,
			ValueRules: param.ValueRules,
		}
		if param.IsArray {
			elemType := queryListElemGoType(param, scalarSymbols)
			queryParam.GoType = "[]" + elemType
			queryParam.Pointer = false // slices are nil-able, no pointer needed
			queryParam.IsArray = true
			queryParam.IsGoPrimitive = !strings.HasPrefix(elemType, "types.")
			queryParam.ItemIsText = elemType != "int64" && elemType != "float64" && elemType != "bool"
		}
		queryParams = append(queryParams, queryParam)
	}
	pathArgs = qualifyGoPathArgs(pathArgs, pathParams, queryParams)

	scalarArgs := make([]ScalarArg, 0, len(ep.ScalarArgs))
	for _, arg := range ep.ScalarArgs {
		goType := qualifyType(arg.Type, scalarSymbols)
		isArray := arg.IsArray
		pointer := !arg.Required
		if isArray {
			goType = goListType(goType, arg.ArrayDepth())
			pointer = false // slices are nil-able, no pointer needed
		}
		if arg.IsMap {
			goType = "map[string]" + goType
			pointer = false // maps are nil-able, no pointer needed
		}
		scalarArgs = append(scalarArgs, ScalarArg{
			Name:            arg.Name,
			GoName:          goutil.GoPublicIdentifier(arg.Name),
			GoType:          goType,
			Required:        arg.Required,
			Pointer:         pointer,
			IsArray:         isArray,
			ValueRules:      arg.ValueRules,
			IsArrayOfArrays: arg.IsArrayOfArrays,
			IsGoPrimitive:   arg.IsGoPrimitive(),
			IsMap:           arg.IsMap,
			typeName:        normalizeTypeName(arg.Type),
		})
	}

	fileUploadFields := make([]FileUploadField, 0, len(ep.FileUploadFields))
	for _, field := range ep.FileUploadFields {
		fileUploadFields = append(fileUploadFields, FileUploadField{
			Name:     field.Name,
			GoName:   goutil.GoPublicIdentifier(field.Name),
			Required: field.Required,
		})
	}

	methodName := goutil.GoPublicIdentifier(ep.Name)
	hasEncryptedBody := ep.Encrypted && apigen.EncryptedBodyMethod(sdkHTTPMethod)

	// A paged operation's list is one level (D60): its method returns a
	// page of the list's items.
	outputGoType := outputType(ep.OutputType, ep.OutputArrayDepth(), ep.OutputIsMap, scalarSymbols)
	var itemGoType, allMethodName string
	if ep.Page != nil {
		itemGoType = qualifyType(ep.OutputType, scalarSymbols)
		outputGoType = "runtime.Page[" + itemGoType + "]"
		allMethodName = methodName + "All"
	}
	if ep.FileDownload != nil {
		// The file (D81), not a JSON value.
		outputGoType = "*runtime.DownloadedFile"
	}
	binaryStreamContentType := ""
	if ep.BinaryStream != nil {
		// The stream (D167), unread, not the declared result.
		outputGoType = "*runtime.BinaryStream"
		binaryStreamContentType = ep.BinaryStream.ContentType
	}
	exportGoType := ""
	if ep.Exports() {
		exportGoType = qualifyType(ep.OutputType, scalarSymbols)
	}

	var subscribeMethodName, subscribeGoType string
	var subscribeDecodesRow bool
	if ep.Subscribable != nil {
		subscribeMethodName = "Subscribe" + methodName
		subscribeGoType = outputGoType
		if ep.Subscribable.IsDelta() && (ep.Page != nil || (ep.OutputArrayDepth() == 1 && !ep.OutputIsMap)) {
			subscribeGoType = qualifyType(ep.OutputType, scalarSymbols)
			subscribeDecodesRow = true
		}
	}

	return EndpointInfo{
		OperationID:             ep.HandlerName,
		MethodName:              methodName,
		HTTPMethod:              strings.ToUpper(sdkHTTPMethod),
		PathFormat:              pathFormat,
		PathArgs:                pathArgs,
		InputType:               qualifyType(ep.InputType, scalarSymbols),
		OutputType:              ep.OutputType,
		OutputGoType:            outputGoType,
		FileDownload:            ep.FileDownload != nil,
		BinaryStreamContentType: binaryStreamContentType,
		ExportGoType:            exportGoType,
		Idempotent:              ep.Idempotent != nil,
		ClientTimeout:           ep.ClientTimeout(),
		OutputArrayDepth:        ep.OutputArrayDepth(),
		OutputIsMap:             ep.OutputIsMap,
		OutputNullable:          ep.OutputNullable,
		HasInput:                ep.HasInput,
		RequiresAuth:            ep.RequiresAuth,
		PathParams:              pathParams,
		QueryParams:             queryParams,
		ScalarArgs:              scalarArgs,
		HasScalarArgs:           len(scalarArgs) > 0,
		ScalarInputStructName:   nsPrefix + methodName + "Input",
		QueryStructName:         nsPrefix + methodName + "QueryParams",
		// The query struct holds the query parameters, the sort (D60) and the filter (D106).
		HasQueryParams:      len(queryParams) > 0 || ep.Filter != nil || ep.Sort != nil,
		Description:         ep.Description,
		Encrypted:           ep.Encrypted,
		HasEncryptedBody:    hasEncryptedBody,
		HasFileUpload:       ep.HasFileUpload,
		FileUploadFields:    fileUploadFields,
		FilesStructName:     nsPrefix + methodName + "Files",
		Filter:              ep.Filter,
		FilterStructName:    filterStructName(ep.Filter, nsPrefix+methodName),
		FilterGoName:        filterGoName(ep.Filter),
		FilterFields:        filterFields(ep.Filter, scalarSymbols),
		Sort:                ep.Sort,
		SortTypeName:        sortTypeName(ep.Sort, nsPrefix+methodName),
		SortTermTypeName:    sortTermTypeName(ep.Sort, nsPrefix+methodName),
		SortGoName:          sortGoName(ep.Sort),
		SortTerms:           sortTerms(ep.Sort, nsPrefix+methodName),
		Page:                ep.Page,
		ItemGoType:          itemGoType,
		AllMethodName:       allMethodName,
		Subscribable:        ep.Subscribable,
		SubscribeMethodName: subscribeMethodName,
		SubscribeGoType:     subscribeGoType,
		SubscribeDecodesRow: subscribeDecodesRow,
	}
}

// outputType is the Go type of a response: the qualified output type in
// arrayDepth slice levels, in a map[string] when isMap.
func outputType(typeName string, arrayDepth int, isMap bool, scalarSymbols map[string]string) string {
	return goMapOrListType(qualifyType(typeName, scalarSymbols), arrayDepth, isMap)
}

// goMapOrListType is goListType of elem, in a map[string] when isMap.
func goMapOrListType(elem string, depth int, isMap bool) string {
	listType := goListType(elem, depth)
	if isMap {
		return "map[string]" + listType
	}
	return listType
}

// goListType wraps a Go element type in depth slice levels: "T", "[]T" or
// "[][]T".
func goListType(elem string, depth int) string {
	return codegen.WrapArray(elem, depth, func(inner string) string { return "[]" + inner })
}

var pathParamPattern = regexp.MustCompile(`\{([a-zA-Z0-9_]+)\}`)

func convertPathToGoFormat(path string, isScopedNS bool, scopeParamName string) (string, []string) {
	matches := pathParamPattern.FindAllStringSubmatch(path, -1)
	if len(matches) == 0 {
		return path, nil
	}

	// The format is a fmt format: a % of the path is doubled, so it is
	// sent as itself rather than read as a verb (#1223).
	pathFormat := strings.ReplaceAll(path, "%", "%%")
	args := make([]string, 0, len(matches))
	for _, match := range matches {
		paramName := match[1]
		pathFormat = strings.Replace(pathFormat, "{"+paramName+"}", "%v", 1)

		if isScopedNS && paramName == scopeParamName {
			args = append(args, "n."+goutil.GoPrivateIdentifier(paramName))
			continue
		}
		args = append(args, goutil.GoPublicIdentifier(paramName))
	}

	return pathFormat, args
}

func qualifyGoPathArgs(args []string, pathParams []PathParam, queryParams []QueryParam) []string {
	pathParamNames := make(map[string]struct{}, len(pathParams))
	for _, param := range pathParams {
		pathParamNames[param.GoName] = struct{}{}
	}
	queryParamNames := make(map[string]QueryParam, len(queryParams))
	for _, param := range queryParams {
		queryParamNames[param.GoName] = param
	}

	qualified := make([]string, len(args))
	for i, arg := range args {
		if strings.HasPrefix(arg, "n.") {
			qualified[i] = arg
			continue
		}
		if _, ok := pathParamNames[arg]; ok {
			qualified[i] = arg
			continue
		}
		if param, ok := queryParamNames[arg]; ok {
			if param.Pointer {
				qualified[i] = "*query." + arg
			} else {
				qualified[i] = "query." + arg
			}
			continue
		}
		qualified[i] = arg
	}
	return qualified
}

// WriteSDK writes the generated Go SDK to files.
func WriteSDK(output *SDKOutput, outputDir, typesDir string, clock codegen.Clock) error {
	return WriteSDKWithTools(output, nil, outputDir, typesDir, clock)
}

// WriteSDKWithTools writes the generated Go SDK and optional tool artifacts to files.
func WriteSDKWithTools(output *SDKOutput, apiOutput *apigen.APIOutput, outputDir, typesDir string, clock codegen.Clock) error {
	return WriteSDKWithToolsProfiled(output, apiOutput, outputDir, typesDir, clock, nil, false)
}

// WriteSDKWithToolsProfiled writes the generated Go SDK and optional tool artifacts with shared codegen profiling.
func WriteSDKWithToolsProfiled(output *SDKOutput, apiOutput *apigen.APIOutput, outputDir, typesDir string, clock codegen.Clock, prof *profile.Profiler, skipFormat bool, phasePrefixes ...string) error {
	dirs := []string{
		outputDir,
		filepath.Join(outputDir, "namespaces"),
		filepath.Join(outputDir, "runtime"),
	}
	if apiOutput != nil && len(apiOutput.Endpoints) > 0 {
		dirs = append(dirs, filepath.Join(outputDir, "tools"))
	}
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("failed to create directory %s: %w", dir, err)
		}
	}

	output.TypesReplacePath = ""
	output.TypeModuleReplaces = nil
	if typesDir != "" {
		relPath, err := filepath.Rel(outputDir, typesDir)
		if err == nil {
			output.TypesReplacePath = filepath.ToSlash(relPath)
		}
		replaces, err := typeModuleReplacesFromGoMod(typesDir, outputDir, output.TypesModule)
		if err != nil {
			return fmt.Errorf("failed to read type module replaces from %s: %w", typesDir, err)
		}
		output.TypeModuleReplaces = replaces

		unionTypes, err := loadUnionTypeNames(typesDir)
		if err != nil {
			return fmt.Errorf("failed to read union metadata from %s: %w", typesDir, err)
		}
		if len(unionTypes) > 0 {
			for namespaceIndex := range output.Namespaces {
				output.Namespaces[namespaceIndex].endpoints(func(endpoint *EndpointInfo) {
					for argIndex := range endpoint.ScalarArgs {
						arg := &endpoint.ScalarArgs[argIndex]
						if _, ok := unionTypes[arg.typeName]; ok {
							arg.UnionWrapper = "types." + arg.typeName + "Wrapper"
							output.ValidatesUnionArgs = true
						}
					}
					outputType := normalizeTypeName(endpoint.OutputType)
					if _, ok := unionTypes[outputType]; !ok || endpoint.BinaryStreamContentType != "" {
						return
					}
					endpoint.IsUnionOutput = true
					endpoint.OutputUnionGoType = "types." + outputType
					wrapper := endpoint.OutputUnionGoType + "Wrapper"
					if endpoint.Page != nil {
						// A page of a union decodes each item through its
						// wrapper, since a union is an interface, and
						// returns the page of the items the wrappers hold.
						endpoint.OutputUnionWrapperGoType = "runtime.Page[" + wrapper + "]"
					} else if endpoint.OutputNullable && !endpoint.OutputIsMap && endpoint.OutputArrayDepth == 0 {
						// One union value that may be null decodes
						// through a pointer to its wrapper, nil for null.
						endpoint.OutputUnionWrapperGoType = "*" + wrapper
					} else {
						// A list, a list of lists, a map or a map of
						// lists of a union decodes each element through
						// its wrapper, as a page's items are, and returns
						// the values the wrappers hold, at the same list
						// levels and keys.
						endpoint.OutputUnionWrapperGoType = goMapOrListType(wrapper, endpoint.OutputArrayDepth, endpoint.OutputIsMap)
					}
				})
			}
		}
	}

	customFuncs := customTemplateFuncs()
	renderer := codegen.NewFileGenerator(
		templatesFS,
		customFuncs,
		codegen.WithProfiler(prof, phasePrefixes...),
		codegen.WithSkipFormat(skipFormat),
	)
	if err := generateFile(renderer, "module.tmpl", filepath.Join(outputDir, "go.mod"), output, customFuncs); err != nil {
		return fmt.Errorf("failed to generate go.mod: %w", err)
	}
	if err := generateFile(renderer, "types.tmpl", filepath.Join(outputDir, "types.go"), output, customFuncs); err != nil {
		return fmt.Errorf("failed to generate types.go: %w", err)
	}
	if err := generateFile(renderer, "runtime.tmpl", filepath.Join(outputDir, "runtime", "runtime.go"), output, customFuncs); err != nil {
		return fmt.Errorf("failed to generate runtime/runtime.go: %w", err)
	}
	if err := generateFile(renderer, "errors.tmpl", filepath.Join(outputDir, "errors.go"), output, customFuncs); err != nil {
		return fmt.Errorf("failed to generate errors.go: %w", err)
	}
	if err := generateFile(renderer, "client.tmpl", filepath.Join(outputDir, "client.go"), output, customFuncs); err != nil {
		return fmt.Errorf("failed to generate client.go: %w", err)
	}
	if output.HasSubscribableEndpoints {
		if err := generateFile(renderer, "subscribe.tmpl", filepath.Join(outputDir, "subscribe.go"), output, customFuncs); err != nil {
			return fmt.Errorf("failed to generate subscribe.go: %w", err)
		}
	}
	if err := generateFile(renderer, "sdk.tmpl", filepath.Join(outputDir, "sdk.go"), output, customFuncs); err != nil {
		return fmt.Errorf("failed to generate sdk.go: %w", err)
	}
	if err := generateFile(renderer, "readme.tmpl", filepath.Join(outputDir, "README.md"), output, customFuncs); err != nil {
		return fmt.Errorf("failed to generate README.md: %w", err)
	}

	validationPath := filepath.Join(outputDir, "namespaces", "validation.go")
	if err := generateFile(renderer, "validation.tmpl", validationPath, output, customFuncs); err != nil {
		return fmt.Errorf("failed to generate namespaces/validation.go: %w", err)
	}

	commonPath := filepath.Join(outputDir, "namespaces", "common.go")
	if err := generateFile(renderer, "namespaces_common.tmpl", commonPath, output, customFuncs); err != nil {
		return fmt.Errorf("failed to generate namespaces/common.go: %w", err)
	}

	for _, ns := range output.Namespaces {
		needsFmt, needsURL, needsRuntime, needsTypes, needsStrings, needsFilterparse := namespaceImportFlags(ns)
		namespaceOutput := namespaceTemplateData{
			SDK:              output,
			Namespace:        ns,
			NeedsFmt:         needsFmt,
			NeedsURL:         needsURL,
			NeedsRuntime:     needsRuntime,
			NeedsTypes:       needsTypes,
			NeedsStrings:     needsStrings,
			NeedsTime:        namespaceTimesOut(ns),
			NeedsFilterparse: needsFilterparse,
			NeedsJSON:        needsFilterparse || namespaceSorts(ns) || namespaceSubscribable(ns),
			NeedsIter:        namespacePages(ns) || namespaceSubscribable(ns) || namespaceExports(ns),
		}
		namespacePath := filepath.Join(outputDir, "namespaces", strings.ToLower(ns.Name)+".go")
		if err := generateFile(renderer, "namespace.tmpl", namespacePath, namespaceOutput, customFuncs); err != nil {
			return fmt.Errorf("failed to generate namespace %s: %w", ns.Name, err)
		}
	}

	if apiOutput != nil && len(apiOutput.Endpoints) > 0 {
		typescriptSDKOutput, err := sdkgen.Generate(apiOutput, nil, clock)
		if err != nil {
			return fmt.Errorf("failed to derive shared tools metadata: %w", err)
		}
		toolsOutput, err := sdkgen.GenerateTools(typescriptSDKOutput, apiOutput, clock)
		if err != nil {
			return fmt.Errorf("failed to generate tools metadata: %w", err)
		}

		if toolsOutput != nil && len(toolsOutput.Tools) > 0 {
			toolsOutput.SchemaName = output.SchemaName
			toolsOutput.SDKClassName = output.SDKStructName
			fitToolBindingsToGoMethods(toolsOutput, output)

			if err := toolsutil.WriteDocuments(
				filepath.Join(outputDir, "tools"),
				toolsOutput,
				[]toolsutil.Document{
					toolsutil.OpenAIDocument,
					toolsutil.AnthropicDocument,
					toolsutil.SchemaDocument,
					toolsutil.MCPAuditDocument,
					toolsutil.MCPBindingDocument,
				},
				codegen.WithProfiler(prof, suffixProfilePrefixes(phasePrefixes, "tools")...),
				codegen.WithSkipFormat(skipFormat),
			); err != nil {
				return err
			}
		}
	}

	return nil
}

// fitToolBindingsToGoMethods fits the method-argument binding, which
// sdkgen builds from the TypeScript SDK, to the Go SDK's methods. A
// TypeScript method takes an operation's scalar arguments one by one, and
// its binding names them kind "scalar". A Go method takes them in one
// struct, the type InputGoType names, so the Go binding names that method
// argument kind "input", and positions it, and every method argument after
// it, by the Go method's parameter order: one position per method
// argument.
func fitToolBindingsToGoMethods(tools *sdkgen.ToolsOutput, output *SDKOutput) {
	inputs := map[string]bool{}
	for _, ns := range output.Namespaces {
		for _, ep := range ns.AllEndpoints() {
			inputs[ep.OperationID] = ep.InputGoType() != ""
		}
	}
	fit := func(tool *sdkgen.ToolDefinition) {
		methodArgs := make([]sdkgen.MCPMethodArgumentBinding, len(tool.MCPBinding.MethodArgs))
		for i, methodArg := range tool.MCPBinding.MethodArgs {
			methodArg.Position = i
			if methodArg.Target == "input" && inputs[tool.OperationID] {
				methodArg.Kind = "input"
			}
			methodArgs[i] = methodArg
		}
		tool.MCPBinding.MethodArgs = methodArgs
	}
	for i := range tools.Tools {
		fit(&tools.Tools[i])
	}
	for i := range tools.VisibleTools {
		fit(&tools.VisibleTools[i])
	}
	for n := range tools.Namespaces {
		for i := range tools.Namespaces[n].Tools {
			fit(&tools.Namespaces[n].Tools[i])
		}
	}
}

func suffixProfilePrefixes(phasePrefixes []string, suffix string) []string {
	if len(phasePrefixes) == 0 {
		return []string{"codegen." + suffix}
	}
	suffixed := make([]string, 0, len(phasePrefixes))
	for _, prefix := range phasePrefixes {
		prefix = strings.TrimSpace(prefix)
		if prefix == "" {
			prefix = "codegen"
		}
		suffixed = append(suffixed, prefix+"."+suffix)
	}
	return suffixed
}

func typeModuleReplacesFromGoMod(typesDir, sdkOutputDir, typesModule string) ([]ModuleReplace, error) {
	seen := map[string]struct{}{}
	if typesModule != "" {
		seen[typesModule] = struct{}{}
	}

	replaces, err := collectReplacesFromDir(typesDir, sdkOutputDir, seen)
	if err != nil {
		return nil, err
	}

	// Transitively collect replace directives from replaced modules so that
	// deeply-nested local dependencies (e.g. schema-ir -> ptr) are resolved
	// in the SDK's go.mod where Go does not propagate replaces.
	for i := 0; i < len(replaces); i++ {
		absDir := replaces[i].RelPath
		if !filepath.IsAbs(absDir) {
			absDir = filepath.Join(sdkOutputDir, absDir)
		}
		transitive, err := collectReplacesFromDir(filepath.Clean(absDir), sdkOutputDir, seen)
		if err != nil {
			continue
		}
		replaces = append(replaces, transitive...)
	}

	if len(replaces) == 0 {
		return nil, nil
	}

	sort.Slice(replaces, func(i, j int) bool {
		return replaces[i].Module < replaces[j].Module
	})

	return replaces, nil
}

// collectReplacesFromDir reads go.mod in dir and returns local replace
// directives re-relativized to sdkOutputDir, skipping modules already in seen.
func collectReplacesFromDir(dir, sdkOutputDir string, seen map[string]struct{}) ([]ModuleReplace, error) {
	goModBytes, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read go.mod in %s: %w", dir, err)
	}

	var replaces []ModuleReplace
	for _, line := range strings.Split(string(goModBytes), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "replace ") || !strings.Contains(line, "=>") {
			continue
		}

		parts := strings.SplitN(line, "=>", 2)
		if len(parts) != 2 {
			continue
		}

		modulePart := strings.TrimSpace(strings.TrimPrefix(parts[0], "replace "))
		moduleFields := strings.Fields(modulePart)
		if len(moduleFields) == 0 {
			continue
		}
		module := moduleFields[0]
		if _, exists := seen[module]; exists {
			continue
		}

		targetFields := strings.Fields(strings.TrimSpace(parts[1]))
		if len(targetFields) == 0 {
			continue
		}
		replacePath := targetFields[0]
		if !strings.HasPrefix(replacePath, ".") && !filepath.IsAbs(replacePath) {
			continue
		}

		targetDir := replacePath
		if !filepath.IsAbs(replacePath) {
			targetDir = filepath.Join(dir, replacePath)
		}

		relPath, err := filepath.Rel(sdkOutputDir, filepath.Clean(targetDir))
		if err != nil {
			continue
		}

		replaces = append(replaces, ModuleReplace{
			Module:  module,
			RelPath: filepath.ToSlash(relPath),
		})
		seen[module] = struct{}{}
	}

	return replaces, nil
}

func customTemplateFuncs() template.FuncMap {
	return template.FuncMap{
		"join": strings.Join,
		// elementCheck validates one element of an argument's list of lists
		// or map, expr, at the argument's name and pathFormat: by its own
		// validation through a pointer, so an object type's Validate
		// qualifies, or, for a union, as the member its wrapper holds, a
		// nil one required, as the route reports it.
		"elementCheck": func(arg ScalarArg, pathFormat, pathArgs, expr string) string {
			path := "fmt.Sprintf(" + strconv.Quote(arg.Name+pathFormat) + ", " + pathArgs + ")"
			if arg.UnionWrapper != "" {
				return "appendUnionValidationErrors(validationErrors, " + path + ", " + expr + " == nil, " + arg.UnionWrapper + "{Value: " + expr + "})"
			}
			return "validateListElement(validationErrors, " + path + ", &" + expr + ")"
		},
		"behavior_member_phrase": toolsutil.BehaviorMemberPhrase,
		"docLine": func(value, fallback string) string {
			// One line of a // comment: no line break, and no NUL, which
			// Go source cannot hold (#1223).
			oneLine := func(text string) string {
				return strings.Join(strings.Fields(goutil.CommentSource(text)), " ")
			}
			if normalized := oneLine(value); normalized != "" {
				return normalized
			}
			return oneLine(fallback)
		},
		"hasQueryParamValidation": func(params []QueryParam) bool {
			for _, param := range params {
				if param.Validates() {
					return true
				}
			}
			return false
		},
		"hasQueryParamValidationWhenSet": func(params []QueryParam) bool {
			for _, param := range params {
				if param.ValidatesWhenSet() {
					return true
				}
			}
			return false
		},
		"escapeGoString": goutil.EscapeString,
		"patternVar":     goutil.PatternVar,
		"outsidePart":    outsidePart,
	}
}

func generateFile(generator *codegen.FileGenerator, templateName, outputPath string, data interface{}, customFuncs template.FuncMap) error {
	return generator.GenerateFile(
		codegen.NewGoFileConfig(templatesFS, templateName, outputPath, data, customFuncs),
	)
}

// scalarSymbols maps each scalar the API schema declares, by canonical name
// ("Identity.UserID"), to the name its generated Go types package declares
// for it ("IdentityUserID"). typegen and apigen derive that name the same
// way, from codegen.BuildScalarTokens.
func scalarSymbols(scalars map[string]apigen.ScalarJSONSchemaInfo) map[string]string {
	symbols := make(map[string]string, len(scalars))
	for name, info := range scalars {
		if info.CanonicalName == "" {
			continue // the string, number and boolean primitives
		}
		symbol := strings.TrimSpace(codegen.BuildScalarTokens(name).Symbol)
		if symbol == "" {
			symbol = name
		}
		symbols[name] = symbol
	}
	return symbols
}

// qualifyType returns the Go type expression for a schema type name
// (goutil.QualifiedType), and string for none. A scalar resolves to the name
// its types package declares; the last segment of its canonical name
// ("UserID") is not declared there.
func qualifyType(typeName string, scalarSymbols map[string]string) string {
	if typeName == "" {
		return "string"
	}
	return goutil.QualifiedType("types", typeName, func(name string) bool {
		_, ok := scalarSymbols[name]
		return ok
	})
}

func normalizeTypeName(typeName string) string {
	if typeName == "" {
		return typeName
	}
	if idx := strings.LastIndex(typeName, "."); idx >= 0 && idx+1 < len(typeName) {
		return typeName[idx+1:]
	}
	return typeName
}

// mapScalarToGo maps a path or query parameter to its Go SDK type, keeping
// the parameter's JSON shape: an integer scalar is int64, a number float64,
// a boolean bool, anything else a string. The URL encoding formats the value
// later; a tool call's JSON arguments decode into these fields first, so a
// numeric argument needs a numeric field.
func mapScalarToGo(param apigen.Param) string {
	switch {
	case param.IsInt:
		return "int64"
	case param.IsFloat || param.Type == codegen.PrimitiveNumber:
		return "float64"
	case param.IsBool || param.Type == codegen.PrimitiveBoolean:
		return "bool"
	default:
		return "string"
	}
}

// queryListElemGoType maps the element of a list query parameter to the Go
// type the Go route decodes it to: int64, float64 or bool as
// mapScalarToGo, string for the string primitive, and otherwise the enum's
// or the scalar's type in the types package, whose own validation the SDK
// runs on each item.
func queryListElemGoType(param apigen.Param, scalarSymbols map[string]string) string {
	if goType := mapScalarToGo(param); goType != "string" || param.IsString {
		return goType
	}
	return qualifyType(param.Type, scalarSymbols)
}

func namespaceImportFlags(ns NamespaceInfo) (needsFmt, needsURL, needsRuntime, needsTypes, needsStrings, needsFilterparse bool) {
	needsTypes = ns.RequiresTypes
	for _, ep := range ns.AllEndpoints() {
		if len(ep.PathArgs) > 0 {
			needsFmt = true
		}
		if ep.IsUnionOutput {
			needsFmt = true
		}
		if ep.HasFileUpload {
			needsRuntime = true
			for _, f := range ep.FileUploadFields {
				if f.Required {
					needsFmt = true
				}
			}
		}
		if ep.HasQueryParams || (ep.HasScalarArgs && ep.HTTPMethod == "GET") {
			needsURL = true
			for _, arg := range ep.ScalarArgs {
				if arg.IsArray {
					needsStrings = true
					needsFmt = true
				} else {
					// Non-array scalar args on GET use runtime.AddQueryParam.
					needsRuntime = true
				}
			}
			if len(ep.QueryParams) > 0 {
				needsRuntime = true
			}
			for _, param := range ep.QueryParams {
				if param.ChecksItems() {
					// Each item is checked at name[i] (fmt.Sprintf), a
					// text item as fmt.Sprint formats it.
					needsFmt = true
				}
			}
		}
		if ep.HasEncryptedBody || ep.FileDownload || ep.BinaryStreamContentType != "" || ep.Idempotent || ep.ClientTimeout > 0 {
			needsRuntime = true
		}
		if ep.HasInput || ep.HasScalarArgs {
			needsTypes = true
		}
		for _, arg := range ep.ScalarArgs {
			if arg.IsArrayOfArrays || arg.ValidatesMapValues() || (arg.UnionWrapper != "" && arg.IsArray) {
				// The inner-list and map value checks name the index or
				// the key: fmt.Sprintf.
				needsFmt = true
			}
		}
		if ep.Filter != nil {
			// The filter's struct holds filterparse's typed filters and
			// reads a tool call's JSON, naming a refused member
			// (fmt.Errorf).
			needsFilterparse = true
			needsFmt = true
		}
		if ep.Sort != nil {
			needsStrings = true
			needsURL = true
			needsRuntime = true
		}
		if ep.Page != nil {
			// The page request is sent in the query, and the page and its
			// iterator are the runtime's.
			needsURL = true
			needsRuntime = true
		}
		if ep.Subscribable != nil {
			needsFmt = true
			needsRuntime = true
		}
	}
	return
}

// namespaceTimesOut reports whether an endpoint of the namespace says how
// long the client waits for it (EndpointInfo.ClientTimeout), whose method
// imports time.
func namespaceTimesOut(ns NamespaceInfo) bool {
	for _, ep := range ns.AllEndpoints() {
		if ep.ClientTimeout > 0 {
			return true
		}
	}
	return false
}

// namespaceSubscribable reports whether any endpoint in ns carries @subscribable (#696).
func namespaceSubscribable(ns NamespaceInfo) bool {
	for _, ep := range ns.AllEndpoints() {
		if ep.Subscribable != nil {
			return true
		}
	}
	return false
}

// namespaceSorts reports whether an endpoint of the namespace takes a typed
// sort (SortBy, D60 amended), whose JSON methods import encoding/json.
func namespaceSorts(ns NamespaceInfo) bool {
	for _, ep := range ns.AllEndpoints() {
		if ep.Sort != nil {
			return true
		}
	}
	return false
}

// namespacePages reports whether an endpoint of the namespace pages its
// list (D60), whose <Method>All returns an iter.Seq2.
func namespacePages(ns NamespaceInfo) bool {
	for _, ep := range ns.AllEndpoints() {
		if ep.Page != nil {
			return true
		}
	}
	return false
}

// namespaceExports reports whether an endpoint of the namespace is an export
// (#820), whose method returns an iter.Seq2.
func namespaceExports(ns NamespaceInfo) bool {
	return slices.ContainsFunc(ns.AllEndpoints(), func(ep EndpointInfo) bool { return ep.ExportGoType != "" })
}

// StreamMethodName is the unexported method that opens an export's stream.
func (e EndpointInfo) StreamMethodName() string {
	return "open" + e.MethodName
}

func endpointUsesTypes(endpoint EndpointInfo) bool {
	if endpointHasValidationConstraints(endpoint) {
		return true
	}
	if strings.Contains(endpoint.InputType, "types.") {
		return true
	}
	if strings.Contains(endpoint.OutputGoType, "types.") || strings.Contains(endpoint.ExportGoType, "types.") {
		return true
	}
	for _, arg := range endpoint.ScalarArgs {
		if strings.Contains(arg.GoType, "types.") {
			return true
		}
	}
	for _, param := range endpoint.QueryParams {
		if strings.Contains(param.GoType, "types.") {
			return true
		}
	}
	for _, field := range endpoint.FilterFields {
		if strings.Contains(field.ValueGoType, "types.") {
			return true
		}
	}
	return false
}

func endpointHasValidationConstraints(endpoint EndpointInfo) bool {
	for _, queryParam := range endpoint.QueryParams {
		if queryParam.Validates() {
			return true
		}
	}
	for _, scalarArg := range endpoint.ScalarArgs {
		if scalarArgHasValidationConstraints(scalarArg) {
			return true
		}
	}
	return false
}

func scalarArgHasValidationConstraints(arg ScalarArg) bool {
	return arg.Any()
}

func loadUnionTypeNames(typesDir string) (map[string]struct{}, error) {
	unionsPath := filepath.Join(typesDir, "unions.go")
	content, err := os.ReadFile(unionsPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read unions.go: %w", err)
	}

	interfacePattern := regexp.MustCompile(`(?m)^type\s+([A-Za-z0-9_]+)\s+interface\s+\{`)
	wrapperPattern := regexp.MustCompile(`(?m)^type\s+([A-Za-z0-9_]+)Wrapper\s+struct\s+\{`)

	interfaces := interfacePattern.FindAllStringSubmatch(string(content), -1)
	wrappers := wrapperPattern.FindAllStringSubmatch(string(content), -1)
	if len(interfaces) == 0 || len(wrappers) == 0 {
		return nil, nil
	}

	wrapperSet := make(map[string]struct{}, len(wrappers))
	for _, match := range wrappers {
		if len(match) < 2 {
			continue
		}
		wrapperSet[match[1]] = struct{}{}
	}

	unionTypes := make(map[string]struct{})
	for _, match := range interfaces {
		if len(match) < 2 {
			continue
		}
		unionTypeName := match[1]
		if _, ok := wrapperSet[unionTypeName]; ok {
			unionTypes[unionTypeName] = struct{}{}
		}
	}
	if len(unionTypes) == 0 {
		return nil, nil
	}

	return unionTypes, nil
}
