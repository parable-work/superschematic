package rustrestgen

import (
	"fmt"
	"slices"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	ir "github.com/parable-work/superschematic/ir"
)

// ModerationFile is the file of an API crate that serves @moderationOperations (#931).
const ModerationFile = "moderation.rs"

// ModerationInfo is one @moderationOperations route as the Rust crate serves it.
type ModerationInfo struct {
	Database  string
	Target    string
	Operation string
	// TargetIDField is the Rust field name of the path parameter on report routes.
	TargetIDField string
	// TargetTypeField is the Rust field name of the queue's targetType.
	TargetTypeField string
}

func moderationInfo(endpoint apigen.EndpointInfo, info EndpointInfo) (*ModerationInfo, error) {
	op := endpoint.ModerationOperation()
	if op == nil {
		return nil, nil
	}
	owner := endpoint.Namespace + "." + endpoint.Name
	if !slices.Contains(ir.ModerationOperationKinds, op.Operation) || op.Database == "" || op.Table == "" {
		return nil, fmt.Errorf("rustrestgen: %s serves moderation (#931) and its marker is not whole (database %q, table %q, operation %q); load the schema before generating", owner, op.Database, op.Table, op.Operation)
	}
	out := &ModerationInfo{
		Database:  op.Database,
		Target:    op.Table,
		Operation: op.Operation,
	}
	if op.Operation == ir.ModerationOpReport && len(info.PathArgs) > 0 {
		out.TargetIDField = info.PathArgs[0].Field
	}
	if op.Operation == ir.ModerationOpQueue {
		i := slices.IndexFunc(info.QueryArgs, func(arg ParamInfo) bool { return arg.Name == "targetType" })
		if i < 0 || info.Page == nil {
			return nil, fmt.Errorf("rustrestgen: %s lists the moderation queue (#931) and is not a page by targetType; load the schema before generating", owner)
		}
		out.TargetTypeField = info.QueryArgs[i].Field
	}
	return out, nil
}

// HasModerationOperations reports whether the router serves @moderationOperations routes (#931).
func (o *APIOutput) HasModerationOperations() bool {
	return len(o.ModerationEndpoints()) > 0
}

// ModerationEndpoints are the moderation routes the router serves, in route order.
func (o *APIOutput) ModerationEndpoints() []EndpointInfo {
	var out []EndpointInfo
	for _, endpoint := range o.Endpoints {
		if endpoint.Moderation != nil {
			out = append(out, endpoint)
		}
	}
	return out
}

// ModerationInterfacesUse is src/moderation.rs's import of the moderation routes' Args types.
func (o *APIOutput) ModerationInterfacesUse() string {
	names := make([]string, 0, len(o.ModerationEndpoints()))
	for _, ep := range o.ModerationEndpoints() {
		if ep.HasArgs() {
			names = append(names, ep.ArgsName)
		}
	}
	slices.Sort(names)
	names = slices.Compact(names)
	if len(names) == 0 {
		return ""
	}
	return "use crate::interfaces::{" + joinStrings(names, ", ") + "};"
}

func joinStrings(xs []string, sep string) string {
	out := ""
	for i, s := range xs {
		if i > 0 {
			out += sep
		}
		out += s
	}
	return out
}
