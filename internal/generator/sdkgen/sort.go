package sdkgen

import (
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
)

// A sorted endpoint's typed sort in the TypeScript SDK (SortBy, D60 amended).
// The method takes either one sort term ('-placedAt') or an ordered array of
// terms (['-placedAt', 'id']), and client.ts's withSort joins an array with
// commas on the wire.

// sortTypePrefix is the PascalCase prefix for an endpoint's exported sort
// types (<Namespace><Operation>, e.g. CatalogListItems).
func sortTypePrefix(ep apigen.EndpointInfo) string {
	if ep.Sort == nil {
		return ""
	}
	ns := ep.Namespace
	if ns == "" {
		ns = "root"
	}
	return tsutil.ToClassName(ns) + codegen.ToPascalCase(ep.Name)
}

func sortTermTypeName(ep apigen.EndpointInfo) string {
	prefix := sortTypePrefix(ep)
	if prefix == "" {
		return ""
	}
	return prefix + "SortTerm"
}

func sortTypeName(ep apigen.EndpointInfo) string {
	prefix := sortTypePrefix(ep)
	if prefix == "" {
		return ""
	}
	return prefix + "Sort"
}

// SortParam is the member of the method's query object that holds the sort:
// the argument's name in camelCase.
func (e EndpointInfo) SortParam() string {
	if e.Sort == nil {
		return ""
	}
	return tsutil.ToCamelCase(e.Sort.Param)
}

// SortTermUnion renders the TypeScript string literal union of all allowed
// sort terms, e.g. "'name' | '-name' | 'sku' | '-sku'".
func (e EndpointInfo) SortTermUnion() string {
	if e.Sort == nil {
		return "string"
	}
	values := e.Sort.Values()
	parts := make([]string, len(values))
	for i, v := range values {
		parts[i] = tsutil.Quote(v)
	}
	return strings.Join(parts, " | ")
}

// SortedEndpoints are the namespace's endpoints that declare SortBy (paged or
// unpaged), whose sort types its file declares and index.ts re-exports.
func (n NamespaceInfo) SortedEndpoints() []EndpointInfo {
	var out []EndpointInfo
	for _, endpoint := range n.AllEndpoints() {
		if endpoint.Sort != nil {
			out = append(out, endpoint)
		}
	}
	return out
}
