package rustrestgen

import (
	"fmt"
	"strings"
)

// HasSubscribableEndpoints reports whether any routed non-manual endpoint in
// the Rust REST API carries @subscribable (#696).
func (o *APIOutput) HasSubscribableEndpoints() bool {
	if o == nil {
		return false
	}
	for _, ep := range o.Endpoints {
		if ep.Subscribable != nil {
			return true
		}
	}
	return false
}

// SubscribableEndpoints returns every routed endpoint carrying @subscribable
// in route order.
func (o *APIOutput) SubscribableEndpoints() []EndpointInfo {
	if o == nil {
		return nil
	}
	var out []EndpointInfo
	for _, ep := range o.Endpoints {
		if ep.Subscribable != nil {
			out = append(out, ep)
		}
	}
	return out
}

// SubscribableConstName is the static constant name holding this endpoint's
// OperationSubscribable descriptor.
func (e EndpointInfo) SubscribableConstName() string {
	return "SUBSCRIBABLE_" + strings.ToUpper(e.SnakeName())
}

// SubscribableConfigExpr renders the Rust static OperationSubscribable literal
// for this endpoint (#696).
func (e EndpointInfo) SubscribableConfigExpr() string {
	cfg := e.Subscribable
	if cfg == nil {
		return "OperationSubscribable { watches: &[], max_streams_per_caller: 8, min_interval_ms: 250, max_lifetime_seconds: 300 }"
	}
	var watches []string
	for _, w := range cfg.ResolvedWatches {
		keyExpr := "None"
		if w.Key != "" {
			keyExpr = fmt.Sprintf("Some(%s)", rustString(w.Key))
		}
		overrideExpr := "None"
		if w.OverridePermission != "" {
			overrideExpr = fmt.Sprintf("Some(%s)", rustString(w.OverridePermission))
		}
		var filters []string
		for _, f := range w.By {
			paramExpr := "None"
			if f.Param != "" {
				paramExpr = fmt.Sprintf("Some(%s)", rustString(f.Param))
			}
			filters = append(filters, fmt.Sprintf("SubscriptionWatchFilter { column: %s, param: %s }", rustString(f.Column), paramExpr))
		}
		watches = append(watches, fmt.Sprintf(
			"SubscriptionWatch { table: %s, sql_table: %s, key: %s, by: &[%s], override_permission: %s }",
			rustString(w.Table),
			rustString(w.SQLTable),
			keyExpr,
			strings.Join(filters, ", "),
			overrideExpr,
		))
	}
	return fmt.Sprintf(
		"OperationSubscribable { watches: &[%s], max_streams_per_caller: %d, min_interval_ms: %d, max_lifetime_seconds: %d }",
		strings.Join(watches, ", "),
		cfg.EffectiveMaxStreamsPerCaller(),
		cfg.EffectiveMinIntervalMs(),
		cfg.EffectiveMaxLifetimeSeconds(),
	)
}
