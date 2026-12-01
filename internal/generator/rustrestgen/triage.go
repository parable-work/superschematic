package rustrestgen

import (
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/rustutil"
	ir "github.com/parable-work/superschematic/ir"
)

// The inbound path's triage in a Rust API (#746, D157). The operations the
// loader adds for a @triageOperations set have no methods in their namespace's
// trait: the router's handlers call src/triage.rs, which runs each operation
// through the inbound path (`Implementations.inbound`) as the request's caller
// and answers it as the API's wire types.

// TriageFile is the file of an API crate that serves its triage operations.
const TriageFile = "triage.rs"

// SettleCall renders the triage_routes::triage_settle_onto call as rustfmt lays it out.
func (t *TriageInfo) SettleCall() string {
	args := []string{"inbound", "principal.as_ref()", rustString(t.Party), "&id", "&party", "&trust"}
	joined := strings.Join(args, ", ")
	call := "    triage_routes::triage_settle_onto(" + joined + ")"
	if len(joined) <= 60 && len(call) <= 100 {
		if len(call+".await") <= 100 {
			return call + ".await"
		}
		return call + "\n        .await"
	}
	return rustCall("    ", "triage_routes::triage_settle_onto", args, ".await")
}

// TriageInfo is one triage operation as the crate serves it.
type TriageInfo struct {
	Database     string
	Messages     string
	Party        string
	Operation    string
	MessageField string
	ChannelField string
}

// triageInfo is the triage operation endpoint serves, nil for every other.
// info must hold its arguments (builder.params). IR the loader did not fill is
// an error that names the operation.
func triageInfo(endpoint apigen.EndpointInfo, info EndpointInfo) (*TriageInfo, error) {
	op := endpoint.TriageOperation()
	if op == nil {
		return nil, nil
	}
	owner := info.Namespace + "." + info.Name
	if !slices.Contains(ir.TriageOperationNames, op.Operation) || op.Database == "" || op.Messages == "" || op.Party == "" {
		return nil, fmt.Errorf("rustrestgen: %s serves triage (#746) and its marker is not whole (database %q, messages %q, party %q, operation %q); the loader fills it, so load the schema before generating", owner, op.Database, op.Messages, op.Party, op.Operation)
	}
	out := &TriageInfo{
		Database:  op.Database,
		Messages:  op.Messages,
		Party:     op.Party,
		Operation: op.Operation,
	}
	if op.Operation == ir.TriageOpList {
		for _, arg := range info.QueryArgs {
			if arg.Name == ir.TriageChannelArgument {
				out.ChannelField = arg.Field
			}
		}
		if out.ChannelField == "" {
			return nil, fmt.Errorf("rustrestgen: %s lists held triage messages (#746), and its query has no %s argument; the loader adds it", owner, ir.TriageChannelArgument)
		}
	} else {
		for _, arg := range info.PathArgs {
			if arg.Name == ir.TriageMessageParam {
				out.MessageField = arg.Field
			}
		}
		if out.MessageField == "" {
			return nil, fmt.Errorf("rustrestgen: %s serves triage %s (#746), and its path has no %s parameter; the loader adds it", owner, op.Operation, ir.TriageMessageParam)
		}
	}
	return out, nil
}

// HasTriageOperations reports whether the router serves the inbound path's
// triage (#746): the crate then has src/triage.rs and Implementations holds
// the Inbound its handlers run on.
func (o *APIOutput) HasTriageOperations() bool {
	return len(o.TriageEndpoints()) > 0
}

// TriageEndpoints are the triage routes the router serves, in route order.
func (o *APIOutput) TriageEndpoints() []EndpointInfo {
	var out []EndpointInfo
	for _, endpoint := range o.Endpoints {
		if endpoint.Triage != nil {
			out = append(out, endpoint)
		}
	}
	return out
}

// TriageDatabase is the DB service whose inbound path the triage operations
// run through; empty without one.
func (o *APIOutput) TriageDatabase() string {
	for _, endpoint := range o.TriageEndpoints() {
		return endpoint.Triage.Database
	}
	return ""
}

// TriageInterfacesUse is src/triage.rs's import of the triage routes' Args
// structs, sorted and wrapped as rustfmt formats it.
func (o *APIOutput) TriageInterfacesUse() string {
	var names []string
	for _, endpoint := range o.TriageEndpoints() {
		if endpoint.HasArgs() {
			names = append(names, endpoint.ArgsName)
		}
	}
	return rustutil.UseLine("crate::interfaces", names)
}

// checkTriageDeps refuses triage operations the crate cannot serve: an API
// with no database of its own in Deps, one whose triage is of another DB
// service, or a database whose wiring holds no inbound path.
func (o *APIOutput) checkTriageDeps() error {
	if !o.HasTriageOperations() {
		return nil
	}
	db := o.TriageDatabase()
	switch {
	case o.Deps == nil || o.Deps.Database == "":
		return fmt.Errorf("rustrestgen: %s serves triage of %s (#746), and its Deps hold no database; depend on %s", o.SchemaName, db, db)
	case o.Deps.Database != db:
		return fmt.Errorf("rustrestgen: %s serves triage of %s (#746), and its Deps hold %s's", o.SchemaName, db, o.Deps.Database)
	case o.Deps.Wiring == nil || !o.Deps.Wiring.Inbound:
		return fmt.Errorf("rustrestgen: %s serves the inbound path's triage (@triageOperations on %s), which runs through Deps.inbound, and its Deps.Wiring holds no inbound path (#746)", o.SchemaName, db)
	}
	return nil
}
