package apigen

import (
	"fmt"
	"strings"
)

// HasSubscribableEndpoints reports whether any routed handler endpoint carries
// @subscribable (#696), gating the subscribe runtime import, Config.Subscriptions,
// and generated subscribable.go helpers.
func (o *APIOutput) HasSubscribableEndpoints() bool {
	if o == nil {
		return false
	}
	for _, ep := range o.RoutedEndpoints() {
		if ep.Subscribable != nil && !ep.ManualRouteRegistration {
			return true
		}
	}
	return false
}

// SubscribableEndpoints returns every routed non-manual @subscribable endpoint
// in route order.
func (o *APIOutput) SubscribableEndpoints() []EndpointInfo {
	if o == nil {
		return nil
	}
	var out []EndpointInfo
	for _, ep := range o.RoutedEndpoints() {
		if ep.Subscribable != nil && !ep.ManualRouteRegistration {
			out = append(out, ep)
		}
	}
	return out
}

// SubscribableRoutes returns every routed non-manual @subscribable endpoint
// wrapped in routeData so templates have access to both EndpointInfo fields
// and output-derived helpers like TableRequiresCaller.
func (o *APIOutput) SubscribableRoutes() []routeData {
	eps := o.SubscribableEndpoints()
	if len(eps) == 0 {
		return nil
	}
	out := make([]routeData, len(eps))
	for i, ep := range eps {
		out[i] = newRouteData(o, ep)
	}
	return out
}

// HasSubscribablePermissionEndpoints reports whether any @subscribable
// endpoint uses the auth provider's routePermissions middleware.
func (o *APIOutput) HasSubscribablePermissionEndpoints() bool {
	for _, ep := range o.SubscribableEndpoints() {
		if len(ep.RequiredPerms) > 0 && ep.IdentityOperation == "" {
			return true
		}
	}
	return false
}

// HasSubscribableServiceEndpoints reports whether any @subscribable endpoint
// runs serviceauth middlewares during re-authentication.
func (o *APIOutput) HasSubscribableServiceEndpoints() bool {
	if o == nil || !o.HasServiceCallers {
		return false
	}
	return o.HasSubscribableEndpoints()
}

// SubscribableConfigLiteral renders the Go runtimesubscribe.Config struct
// literal for a @subscribable endpoint (#696).
func (e EndpointInfo) SubscribableConfigLiteral() string {
	cfg := e.Subscribable
	if cfg == nil {
		return "runtimesubscribe.Config{}"
	}
	var b strings.Builder
	b.WriteString("runtimesubscribe.Config{\n")
	if len(cfg.ResolvedWatches) > 0 {
		b.WriteString("\tWatches: []runtimesubscribe.Watch{\n")
		for _, w := range cfg.ResolvedWatches {
			fmt.Fprintf(&b, "\t\t{Table: %q, SQLTable: %q", w.Table, w.SQLTable)
			if w.Key != "" {
				fmt.Fprintf(&b, ", Key: %q", w.Key)
			}
			if w.OverridePermission != "" {
				fmt.Fprintf(&b, ", OverridePermission: %q", w.OverridePermission)
			}
			if len(w.By) > 0 {
				b.WriteString(", By: []runtimesubscribe.WatchFilter{")
				for i, f := range w.By {
					if i > 0 {
						b.WriteString(", ")
					}
					if f.Param != "" {
						fmt.Fprintf(&b, "{Column: %q, Param: %q}", f.Column, f.Param)
					} else {
						fmt.Fprintf(&b, "{Column: %q}", f.Column)
					}
				}
				b.WriteString("}")
			}
			b.WriteString("},\n")
		}
		b.WriteString("\t},\n")
	}
	fmt.Fprintf(&b, "\tMaxStreamsPerCaller: %d,\n", cfg.EffectiveMaxStreamsPerCaller())
	fmt.Fprintf(&b, "\tMinInterval:         %d * time.Millisecond,\n", cfg.EffectiveMinIntervalMs())
	fmt.Fprintf(&b, "\tMaxLifetime:         %d * time.Second,\n", cfg.EffectiveMaxLifetimeSeconds())
	b.WriteString("}")
	return b.String()
}
