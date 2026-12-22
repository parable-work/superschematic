package tsrestgen

import (
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
)

// BatchRoute is a batch (#819) as the router mounts it: the runtime's
// batchOperation, over the handler of the operation it runs for each id.
type BatchRoute struct {
	// Of is the endpoint of that operation, a table's (D106) or a
	// behavior's (D103).
	Of *EndpointInfo
	// Key is the path parameter of Of that names the row.
	Key string
}

// Literal is the runtime's BatchOperation. A key that is a UUID names one
// row in each of its spellings. A behavior's operation opens no
// transaction, so the batch opens a savepoint for its row.
func (r *BatchRoute) Literal() string {
	literal := fmt.Sprintf("operation: %s, key: %s", tsString(r.Of.Name), tsString(r.Key))
	if slices.ContainsFunc(r.Of.PathParams, func(p ParamInfo) bool { return p.Name == r.Key && p.Kind == "uuid" }) {
		literal += ", uuid: true"
	}
	if r.Of.Behavior != nil {
		literal += ", savepoint: true"
	}
	return "{ " + literal + " }"
}

// ExportRoute is an export (#820) as the router mounts it: the runtime's
// exportOperation, over the handler of the list it reads a page at a time.
type ExportRoute struct {
	Of *EndpointInfo
}

// repeatedEndpoint is a batch or an export as the router mounts it. Its
// types are rendered by a builder of their own, as a table operation's
// (tableEndpoint): the implementation has no method for it, and the router
// imports the validators of its input alone.
func (b *builder) repeatedEndpoint(ep apigen.EndpointInfo) (EndpointInfo, error) {
	own := newBuilder(b.schema, b.opts)
	endpoint, err := own.endpoint(ep)
	if err != nil {
		return endpoint, err
	}
	for pkg, symbols := range own.validatorImports {
		for symbol := range symbols {
			b.addImport(b.validatorImports, pkg, symbol)
		}
	}
	if op := ep.Operation.BatchOperation; op != nil {
		endpoint.Batch = &BatchRoute{Key: op.Key}
	} else {
		// The route reads the list's own filter and sort.
		endpoint.Export = &ExportRoute{}
		endpoint.Filter, endpoint.Sort = nil, nil
	}
	return endpoint, nil
}

// bindRepeated gives each batch and export the endpoint of the operation it
// runs, which names holds by their keys.
func (o *APIOutput) bindRepeated(names map[string]string) error {
	of := map[string]*EndpointInfo{}
	for i := range o.Endpoints {
		of[o.Endpoints[i].Key] = &o.Endpoints[i]
	}
	for i := range o.Endpoints {
		endpoint := &o.Endpoints[i]
		if endpoint.Batch == nil && endpoint.Export == nil {
			continue
		}
		held, ok := of[names[endpoint.Key]]
		switch {
		case !ok:
			return fmt.Errorf("tsrestgen: %s.%s repeats an operation the API does not serve", endpoint.Namespace, endpoint.Name)
		case endpoint.Batch != nil && held.Table == nil && held.Behavior == nil:
			return fmt.Errorf("tsrestgen: %s.%s is a batch of %s, which is no table's and no behavior's operation", endpoint.Namespace, endpoint.Name, held.Name)
		case endpoint.Export != nil && (held.Table == nil || held.Page == nil):
			return fmt.Errorf("tsrestgen: %s.%s is an export of %s, which is no list of a table", endpoint.Namespace, endpoint.Name, held.Name)
		}
		if endpoint.Batch != nil {
			endpoint.Batch.Of = held
		} else {
			endpoint.Export.Of = held
		}
	}
	return nil
}

// MountedEndpoints are Endpoints in the order the router mounts them, the
// batches and exports before the rest: it matches its routes in that order,
// and GET issues/export-issues is GET issues/{id} too.
func (o *APIOutput) MountedEndpoints() []EndpointInfo {
	var repeated, rest []EndpointInfo
	for _, endpoint := range o.Endpoints {
		if endpoint.Batch != nil || endpoint.Export != nil {
			repeated = append(repeated, endpoint)
		} else {
			rest = append(rest, endpoint)
		}
	}
	return append(repeated, rest...)
}

// HasBatches reports whether the router serves a batch (#819).
func (o *APIOutput) HasBatches() bool {
	return slices.ContainsFunc(o.Endpoints, func(e EndpointInfo) bool { return e.Batch != nil })
}

// HasExports reports whether the router serves an export (#820).
func (o *APIOutput) HasExports() bool {
	return slices.ContainsFunc(o.Endpoints, func(e EndpointInfo) bool { return e.Export != nil })
}

// BatchSummary names the operations the router's batches run, as its header
// says them: "updateIssue and deleteIssue".
func (o *APIOutput) BatchSummary() string {
	var names []string
	for _, endpoint := range o.Endpoints {
		if endpoint.Batch != nil {
			names = append(names, endpoint.Batch.Of.Name)
		}
	}
	return listOf(names)
}

// ExportSummary names the lists the router's exports read.
func (o *APIOutput) ExportSummary() string {
	var names []string
	for _, endpoint := range o.Endpoints {
		if endpoint.Export != nil {
			names = append(names, endpoint.Export.Of.Name)
		}
	}
	return listOf(names)
}

func listOf(names []string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}
