package rustrestgen

import (
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	ir "github.com/parable-work/superschematic/ir"
)

// A batch (#819) runs an operation of a table (D106) or of a behavior (D103)
// once for each id of its request, and an export (#820) streams every row
// of a table's list. The loader adds both as operations of their own
// (internal/loader/batchops), and the router's handler of each runs what
// serves the operation it repeats: src/tables.rs, or src/behaviors.rs.

// repeats is the name of the operation the endpoint is a batch or an export
// of, in its own namespace; empty for every other.
func repeats(endpoint apigen.EndpointInfo) string {
	switch op := endpoint.Operation; {
	case op == nil || endpoint.ManualRouteRegistration:
		return ""
	case op.BatchOperation != nil:
		return op.BatchOperation.Operation
	case op.ExportOperation != nil:
		return op.ExportOperation.Operation
	}
	return ""
}

// repeated binds the endpoint, a batch or an export, to the one it repeats,
// among the mounted ones: info.BatchOf or info.ExportOf. It binds neither
// when no handler of the crate serves that operation, whose batch or export
// is then the implementation's to write as it is.
func (o *APIOutput) repeated(endpoint apigen.EndpointInfo, info *EndpointInfo) error {
	name := repeats(endpoint)
	at := slices.IndexFunc(o.Endpoints, func(e EndpointInfo) bool { return e.Namespace == info.Namespace && e.Name == name })
	if at < 0 || o.Endpoints[at].Table == nil && o.Endpoints[at].Behavior == nil {
		return nil
	}
	of := o.Endpoints[at]
	if batch := endpoint.Operation.BatchOperation; batch != nil {
		info.BatchOf, info.BatchKey = &of, batch.Key
		o.Endpoints[at].Batched = true
		return nil
	}
	if of.Page == nil || of.Table == nil {
		return fmt.Errorf("rustrestgen: %s.%s exports %s, which is no paged list of a table", info.Namespace, info.Name, name)
	}
	// An export reads the list's arguments, but its page, which it asks for
	// itself.
	info.ExportOf, info.ArgsName, info.PathArgs = &of, of.ArgsName, of.PathArgs
	return nil
}

// TakesRawInput reports whether the handler hands on the body as it was
// sent, beside its decoded input: an update tells by it a member the request
// left out from one it sent as null.
func (e EndpointInfo) TakesRawInput() bool {
	if e.BatchOf != nil {
		return e.BatchOf.TakesRawInput()
	}
	if e.WebhookEndpoint != nil {
		return e.WebhookEndpoint.Operation == ir.WebhookEndpointOpUpdate
	}
	return e.Table != nil && e.Table.Input != ""
}

// BatchParents are the arguments of a table's batch, beside its ids, that
// the operation's path names: the rows' parents.
func (e EndpointInfo) BatchParents() []ParamInfo {
	var out []ParamInfo
	for _, arg := range e.BatchOf.Table.Path {
		if arg.Name != e.BatchKey {
			out = append(out, arg)
		}
	}
	return out
}

// TableBatches are the batches of the table operations the router serves,
// in route order.
func (o *APIOutput) TableBatches() []EndpointInfo {
	var out []EndpointInfo
	for _, endpoint := range o.Endpoints {
		if endpoint.BatchOf != nil && endpoint.BatchOf.Table != nil {
			out = append(out, endpoint)
		}
	}
	return out
}

// HasBehaviorBatches reports whether the router serves a batch of a
// behavior operation: src/behaviors.rs then has run_batch.
func (o *APIOutput) HasBehaviorBatches() bool {
	return slices.ContainsFunc(o.Endpoints, func(e EndpointInfo) bool { return e.BatchOf != nil && e.BatchOf.Behavior != nil })
}

// HasMoreThanAPage reports whether the Args of a paged list hold more than
// its page.
func (e EndpointInfo) HasMoreThanAPage() bool {
	return len(e.PathArgs) > 0 || len(e.QueryArgs) > 0 || e.Filter != nil
}

// BatchCall is the handler's run of a behavior operation's batch:
// behaviors::run_batch with what BehaviorCall gives run_operation, the row's
// key aside, and whether the input carries the caller's preconditions, when
// an operation of the API takes them.
func (e EndpointInfo) BatchCall(runtime string, preconditions bool) string {
	b := e.BatchOf.Behavior
	params := "&Value::Object(Default::default())"
	if e.BatchOf.Input != nil {
		params = "&args.input.input"
	}
	args := []string{
		"&state.implementations.behaviors",
		"&ctx",
		rustString(b.Type),
		rustString(b.Use),
		rustString(b.Operation),
		params,
	}
	if preconditions {
		args = append(args, fmt.Sprint(b.Preconditions))
	}
	args = append(args, "batch")
	lines := []string{
		"    let batch = " + runtime + "::batch::Batch::new(" + rustString(e.BatchOf.Name) + ", &args.input.ids, &args.input.on_error);",
		"    let result = match batch {",
		"        Ok(batch) => {",
		"            behaviors::run_batch::<_, " + e.BatchOf.OutputRustType + ">(",
	}
	for _, arg := range args {
		lines = append(lines, "                "+arg+",")
	}
	return strings.Join(append(lines,
		"            )",
		"            .await",
		"        }",
		"        Err(err) => Err(err),",
		"    };",
	), "\n")
}
