package apigen

import (
	"fmt"
	"strconv"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// PageInfo is an endpoint's @paginated (D60): the operation pages its list
// by an opaque cursor, takes the query parameters cursor and limit, and
// answers {items, next} in data.
type PageInfo struct {
	// DefaultLimit is the limit a request without one gets.
	DefaultLimit int
	// MaxLimit is the largest limit a request may send.
	MaxLimit int
	// Operation names the operation as the loader does, Set.operation, for
	// a generator's messages.
	Operation string
	// Sort is the operation's sort argument (D60, amended), which the
	// servers read with the page; nil for a page without one.
	Sort *PageSort
}

// PageSort is a paged operation's sort argument as a server reads it (D60,
// amended): its query parameter, the fields it sorts by, by their JSON
// names, and @paginated's defaultSort. The router reads it with the page,
// hands it to the implementation in the page request, and binds the
// page's next cursor to it.
type PageSort struct {
	Param   string
	Fields  []string
	Default string
}

// Values are the values the sort's parameter takes (ir.SortValues).
func (s *PageSort) Values() []string {
	return ir.SortValues(s.Fields)
}

// The page's query parameters (D60), as every writer names them.
const (
	PageCursorParam = "cursor"
	PageLimitParam  = "limit"
)

// PageCursorDescription, PageLimitDescription and PageNextDescription
// describe the page's two parameters and its next in the OpenAPI document
// and the tool documents.
const (
	PageCursorDescription = "The `next` of the previous page; absent for the first page."
	PageNextDescription   = "The cursor of the next page, to send as cursor; null after the last page."
)

// PageSortDescription describes a single-field paged operation's sort argument
// (D60, amended) in the OpenAPI document and the tool documents.
const PageSortDescription = "The order of the page: a field, or - and a field for descending; ties break by id. A cursor holds the sort it was returned under."

// SortOpenAPIDescription describes a sort parameter in OpenAPI and tool schemas
// (D60, amended), distinguishing single-field vs multi-field and paged vs unpaged.
func SortOpenAPIDescription(sort *SortParam) string {
	if sort == nil {
		return PageSortDescription
	}
	if len(sort.Fields) == 1 {
		if !sort.Unpaged {
			return PageSortDescription
		}
		return "The order of the list: a field, or - and a field for descending."
	}
	fields := make([]string, len(sort.Fields))
	for i, field := range sort.Fields {
		fields[i] = "`" + field + "`"
	}
	allowed := strings.Join(fields, ", ")
	if !sort.Unpaged {
		return fmt.Sprintf("The order of the page: one or more comma-separated sort terms (`field` ascending or `-field` descending; allowed fields: %s), with no duplicate fields; ties break by id. A cursor holds the sort it was returned under.", allowed)
	}
	return fmt.Sprintf("The order of the list: one or more comma-separated sort terms (`field` ascending or `-field` descending; allowed fields: %s), with no duplicate fields.", allowed)
}

// PageLimitDescription is the description of a page's limit.
func PageLimitDescription(page *PageInfo) string {
	return fmt.Sprintf("The most items the page holds: 1 to %d, %d when absent.", page.MaxLimit, page.DefaultLimit)
}

// sortInfo is the endpoint's sort, nil for an operation without SortBy.
func sortInfo(op *ir.FieldDef) *PageSort {
	arg := ir.SortArgument(op)
	if arg == nil {
		return nil
	}
	var defaultSort string
	if op.Page != nil {
		defaultSort = op.Page.DefaultSort
	} else if arg.Default != nil {
		defaultSort = *arg.Default
	}
	return &PageSort{Param: arg.Name, Fields: arg.Sort, Default: defaultSort}
}

// pageInfo is the endpoint's page, nil for an operation without one.
func pageInfo(set *ir.OperationSet, op *ir.FieldDef) *PageInfo {
	if op.Page == nil {
		return nil
	}
	page := &PageInfo{DefaultLimit: op.Page.DefaultLimit, MaxLimit: op.Page.MaxLimit, Operation: set.Name + "." + op.Name}
	if sort := sortInfo(op); sort != nil {
		page.Sort = sort
	}
	return page
}

// goSortLiteral formats a sort expression as a Go paging.Sort literal.
func goSortLiteral(text string) string {
	terms, ok := ir.ParseSort(text)
	if !ok || len(terms) == 0 {
		return "paging.Sort{}"
	}
	if len(terms) == 1 {
		sort := "paging.Sort{Field: " + strconv.Quote(terms[0].Field)
		if terms[0].Desc {
			sort += ", Desc: true"
		}
		return sort + "}"
	}
	parts := make([]string, len(terms))
	for i, term := range terms {
		lit := "paging.SortTerm{Field: " + strconv.Quote(term.Field)
		if term.Desc {
			lit += ", Desc: true"
		}
		parts[i] = lit + "}"
	}
	return "paging.SortOf(" + strings.Join(parts, ", ") + ")"
}

// GoSpec is the sort's paging.SortSpec as a Go literal.
func (s *PageSort) GoSpec() string {
	fields := make([]string, len(s.Fields))
	for i, field := range s.Fields {
		fields[i] = strconv.Quote(field)
	}
	if s.Default == "" {
		return fmt.Sprintf("paging.SortSpec{Param: %s, Fields: []string{%s}}",
			strconv.Quote(s.Param), strings.Join(fields, ", "))
	}
	return fmt.Sprintf("paging.SortSpec{Param: %s, Fields: []string{%s}, Default: %s}",
		strconv.Quote(s.Param), strings.Join(fields, ", "), goSortLiteral(s.Default))
}

// GoSpec is the page's paging.Spec as a Go literal, the route's reader's
// argument: paging.Spec{DefaultLimit: 2, MaxLimit: 5}, and with a sort,
// Sort: &paging.SortSpec{Param: "sort", Fields: []string{"name", "sku"},
// Default: paging.Sort{Field: "name"}}.
func (p *PageInfo) GoSpec() string {
	spec := fmt.Sprintf("paging.Spec{DefaultLimit: %d, MaxLimit: %d", p.DefaultLimit, p.MaxLimit)
	if p.Sort != nil {
		spec += ", Sort: &" + p.Sort.GoSpec()
	}
	return spec + "}"
}

// UnpagedSort returns the endpoint's standalone sort when the endpoint has
// SortBy without @paginated, and nil otherwise.
func (e EndpointInfo) UnpagedSort() *PageSort {
	if e.Page == nil && e.Sort != nil {
		return e.Sort
	}
	return nil
}

// ArgQueryParams are the endpoint's query parameters the implementation
// takes as its arguments: every one but the sort (D60, amended), which it
// takes in the page request or as a standalone paging.Sort parameter.
func (e EndpointInfo) ArgQueryParams() []Param {
	if e.Sort == nil {
		return e.QueryParams
	}
	params := make([]Param, 0, len(e.QueryParams))
	for _, param := range e.QueryParams {
		if param.Sort == nil {
			params = append(params, param)
		}
	}
	return params
}

// GoResultType is what the endpoint's Go implementation method returns
// beside its error: the HTTP runtime's paging.Page of the list's element
// for a paged operation (D60), the map for a map, the list for any other
// list, and a pointer to the output otherwise.
func (e EndpointInfo) GoResultType() string {
	switch {
	case e.FileDownload != nil:
		// The file (D81), the API package's alias of the runtime's.
		return "*FileDownload"
	case e.Page != nil:
		return "paging.Page[" + e.OutputGoType + "]"
	case e.OutputIsMap:
		return e.OutputGoMapType()
	case e.OutputIsArray:
		return e.OutputGoListType()
	}
	return "*" + e.OutputGoType
}

// GoImplResultType is GoResultType as the implementation package, which
// imports the API package as api, writes it.
func (e EndpointInfo) GoImplResultType() string {
	if e.FileDownload != nil {
		return "*api.FileDownload"
	}
	return e.GoResultType()
}

// FileSpecLiteral is the endpoint's FileDownload as the API package's
// FileSpec (D141): the media type, and each member the schema writes
// beside it.
func (e EndpointInfo) FileSpecLiteral() string {
	download := e.FileDownload
	members := []string{"ContentType: " + strconv.Quote(download.ContentType)}
	if len(download.ContentTypes) > 0 {
		members = append(members, "ContentTypes: "+goStringList(download.ContentTypes))
	}
	if download.Filename != "" {
		members = append(members, "Filename: "+strconv.Quote(download.Filename))
	}
	if download.DispositionOrDefault() != ir.FileDispositionAttachment {
		members = append(members, "Disposition: "+strconv.Quote(download.Disposition))
	}
	if download.CacheControl != "" {
		members = append(members, "CacheControl: "+strconv.Quote(download.CacheControl))
	}
	if download.Sandbox != nil {
		members = append(members, "Sandbox: true")
		if len(download.Sandbox.Allow) > 0 {
			members = append(members, "SandboxAllow: "+goStringList(download.Sandbox.Allow))
		}
	}
	return "FileSpec{" + strings.Join(members, ", ") + "}"
}

// goStringList is values as a Go []string literal.
func goStringList(values []string) string {
	quoted := make([]string, len(values))
	for i, value := range values {
		quoted[i] = strconv.Quote(value)
	}
	return "[]string{" + strings.Join(quoted, ", ") + "}"
}

// HasFileDownloads reports whether an endpoint's result is a FileDownload
// (D81): response.go then aliases the runtime's FileDownload.
func (o *APIOutput) HasFileDownloads() bool {
	for _, endpoint := range o.Endpoints {
		if endpoint.FileDownload != nil {
			return true
		}
	}
	return false
}

// GoZeroResult is the result a Go method of GoResultType returns beside an
// error: the empty page for a paged operation, nil otherwise.
func (e EndpointInfo) GoZeroResult() string {
	if e.Page != nil {
		return e.GoResultType() + "{}"
	}
	return "nil"
}

// HasPagedEndpoints reports whether an endpoint of the output pages.
func (o *APIOutput) HasPagedEndpoints() bool {
	for _, endpoint := range o.Endpoints {
		if endpoint.Page != nil {
			return true
		}
	}
	return false
}

// HasUnpagedSortedEndpoints reports whether an endpoint declares SortBy
// without @paginated.
func (o *APIOutput) HasUnpagedSortedEndpoints() bool {
	for _, endpoint := range o.Endpoints {
		if endpoint.Page == nil && endpoint.Sort != nil {
			return true
		}
	}
	return false
}

// HasPagingImport reports whether interfaces.go or implementation.go needs
// the paging package import (for paged endpoints or unpaged sorted lists).
func (o *APIOutput) HasPagingImport() bool {
	return o.HasPagedEndpoints() || o.HasUnpagedSortedEndpoints()
}

// pageOpenAPIParameters are a paged endpoint's two query parameters in the
// OpenAPI document, after its own: the cursor, of the unpadded base64url
// alphabet, and the limit with its bounds and default.
func pageOpenAPIParameters(page *PageInfo) []map[string]interface{} {
	return []map[string]interface{}{
		{
			"name":        PageCursorParam,
			"in":          "query",
			"required":    false,
			"description": PageCursorDescription,
			"schema": map[string]interface{}{
				"type":      "string",
				"minLength": 1,
				"maxLength": ir.PageCursorMaxLength,
				"pattern":   ir.PageCursorPattern,
			},
		},
		{
			"name":        PageLimitParam,
			"in":          "query",
			"required":    false,
			"description": PageLimitDescription(page),
			"schema": map[string]interface{}{
				"type":    "integer",
				"minimum": 1,
				"maximum": page.MaxLimit,
				"default": page.DefaultLimit,
			},
		},
	}
}

// pageOpenAPISchema is the page a paged endpoint's data holds, written
// inline so no name can collide with a schema type: its items, the list
// the operation returns, and next, null after the last page.
func pageOpenAPISchema(items map[string]interface{}) map[string]interface{} {
	return map[string]interface{}{
		"type":     "object",
		"required": []string{"items", "next"},
		"properties": map[string]interface{}{
			"items": items,
			"next": map[string]interface{}{
				"type":        "string",
				"nullable":    true,
				"description": PageNextDescription,
			},
		},
	}
}
