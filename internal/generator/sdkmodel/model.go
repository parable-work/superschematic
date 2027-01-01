// Package sdkmodel groups the operations shared by the four client SDKs.
// Emitters choose their own method names, imports and target types.
package sdkmodel

import (
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/toolsutil"
)

// Features are the capabilities needed by a namespace or the entire SDK.
// A behavior member contributes to the same flags as an ordinary method.
type Features struct {
	Auth, EncryptedBody, ShareLinks                    bool
	Filter, Sort, Page, Subscribe, Timeout             bool
	Upload, Download, Export, BinaryStream, Idempotent bool
}

func (f *Features) include(ep *apigen.EndpointInfo) {
	f.Auth = f.Auth || ep.RequiresAuth
	f.EncryptedBody = f.EncryptedBody || ep.HasEncryptedBody()
	f.ShareLinks = f.ShareLinks || ep.Operation != nil && ep.Operation.OpenToLinks
	f.Filter = f.Filter || ep.Filter != nil
	f.Sort = f.Sort || ep.Sort != nil
	f.Page = f.Page || ep.Page != nil
	f.Subscribe = f.Subscribe || ep.Subscribable != nil
	f.Timeout = f.Timeout || ep.ClientTimeout() > 0
	f.Upload = f.Upload || ep.HasFileUpload
	f.Download = f.Download || ep.FileDownload != nil
	f.Export = f.Export || ep.Exports()
	f.BinaryStream = f.BinaryStream || ep.BinaryStream != nil && !ep.Exports()
	f.Idempotent = f.Idempotent || ep.Idempotent != nil
}

// Plan describes the client-visible part of an API.
type Plan struct {
	Namespaces []Namespace
	Features
	MultiplexWebSocketPath string
}

// Namespace holds ordinary methods separately from the operations of a
// behavior use. Scope is resolved before converting any of its methods.
type Namespace struct {
	Name   string
	Scoped bool
	Scope  apigen.PathParam
	Features
	Methods []apigen.EndpointInfo
	Members []toolsutil.BehaviorMember
}

// Group skips incoming webhooks, checks member names and returns namespaces
// in name order, without changing the API's endpoint order.
func Group(api *apigen.APIOutput) (*Plan, error) {
	plan := &Plan{}
	if api == nil {
		return plan, nil
	}
	plan.Auth = api.HasAuth
	if api.HasMultiplexWebSocket() {
		plan.MultiplexWebSocketPath = api.MultiplexWebSocketPath()
	}
	groups := make(map[string]*Namespace)
	for i := range api.Endpoints {
		ep := &api.Endpoints[i]
		if ep.IsWebhook {
			continue
		}
		name := ep.Namespace
		if strings.TrimSpace(name) == "" {
			name = "root"
		}
		ns := groups[name]
		if ns == nil {
			ns = &Namespace{Name: name}
			groups[name] = ns
		}
		if ep.IsScopedEndpoint && !ns.Scoped {
			ns.Scoped = true
			ns.Scope.Name = ep.ScopeParamName
			for _, param := range ep.PathParams {
				if param.Name == ep.ScopeParamName {
					ns.Scope = param
					break
				}
			}
		}
		plan.include(ep)
		ns.include(ep)
		ns.Methods = append(ns.Methods, *ep)
	}
	for _, name := range slices.Sorted(maps.Keys(groups)) {
		ns := groups[name]
		members, err := toolsutil.BehaviorMembers(name, ns.Methods)
		if err != nil {
			return nil, err
		}
		ns.Members = members
		ns.Methods = slices.DeleteFunc(ns.Methods, func(e apigen.EndpointInfo) bool { return e.BehaviorOperation() != nil })
		plan.Namespaces = append(plan.Namespaces, *ns)
	}
	return plan, nil
}

// Convert orders ordinary methods by their generated names. Behavior
// members and their operations retain declaration order (D103).
func Convert[E, M any](ns Namespace, convert func(apigen.EndpointInfo) E, name func(*E) string, member func(toolsutil.BehaviorMember, []E) M) ([]E, []M) {
	methods := func(endpoints []apigen.EndpointInfo) []E {
		out := make([]E, len(endpoints))
		for i, ep := range endpoints {
			out[i] = convert(ep)
		}
		return out
	}
	flat := methods(ns.Methods)
	sort.SliceStable(flat, func(i, j int) bool { return name(&flat[i]) < name(&flat[j]) })
	var members []M
	for _, m := range ns.Members {
		members = append(members, member(m, methods(m.Endpoints)))
	}
	return flat, members
}
