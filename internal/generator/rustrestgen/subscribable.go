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

// SubscriptionsSSEEnabled reports whether per-route SSE is enabled (default true, #927).
func (o *APIOutput) SubscriptionsSSEEnabled() bool {
	if o == nil || o.Subscriptions == nil {
		return true
	}
	return o.Subscriptions.SSE
}

// HasMultiplexWebSocket reports whether this API mounts a multiplexed WebSocket
// subscription endpoint (#927).
func (o *APIOutput) HasMultiplexWebSocket() bool {
	return o.HasSubscribableEndpoints() && o.MultiplexWebSocketPath() != ""
}

// MultiplexWebSocketPath returns outputs.api.subscriptions.multiplexWebSocket, or "".
func (o *APIOutput) MultiplexWebSocketPath() string {
	if o == nil || o.Subscriptions == nil {
		return ""
	}
	return o.Subscriptions.MultiplexWebSocket
}

// MultiplexMaxSubsPerConnection returns the effective per-socket subscription cap (#927).
func (o *APIOutput) MultiplexMaxSubsPerConnection() int {
	if o == nil {
		return 64
	}
	return o.Subscriptions.EffectiveMaxSubsPerConnection()
}

// SubscriptionsDrainJitterMs returns outputs.api.subscriptions.drainJitterMs, or 0 (#927).
func (o *APIOutput) SubscriptionsDrainJitterMs() int {
	if o == nil || o.Subscriptions == nil || o.Subscriptions.DrainJitterMs < 0 {
		return 0
	}
	return o.Subscriptions.DrainJitterMs
}

// SubscriptionsSingleflightAuthCacheMs returns outputs.api.subscriptions.singleflightAuthCacheMs, or 0 (#927).
func (o *APIOutput) SubscriptionsSingleflightAuthCacheMs() int {
	if o == nil || o.Subscriptions == nil || o.Subscriptions.SingleflightAuthCacheMs < 0 {
		return 0
	}
	return o.Subscriptions.SingleflightAuthCacheMs
}

// SubscriptionsMaxQueueFrames returns outputs.api.subscriptions.maxQueueFrames,
// or 0 for the runtime's default (#927).
func (o *APIOutput) SubscriptionsMaxQueueFrames() int {
	if o == nil {
		return 0
	}
	return o.Subscriptions.EffectiveMaxQueueFrames()
}

// SubscriptionsMaxQueueBytes returns outputs.api.subscriptions.maxQueueBytes,
// or 0 for the runtime's default (#927).
func (o *APIOutput) SubscriptionsMaxQueueBytes() int {
	if o == nil {
		return 0
	}
	return o.Subscriptions.EffectiveMaxQueueBytes()
}

// SubscribableConfigExpr renders the Rust static OperationSubscribable literal
// for this endpoint (#696, #927).
func (e EndpointInfo) SubscribableConfigExpr() string {
	cfg := e.Subscribable
	if cfg == nil {
		return "OperationSubscribable { watches: &[], mode: SubscribableMode::Snapshot, cursor_field: None, max_backfill_rows: 500, retention_window_seconds: 0, max_streams_per_caller: 8, min_interval_ms: 250, max_lifetime_seconds: 300, rerun_interval_seconds: 0 }"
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
			"SubscriptionWatch { table: %s, sql_table: %s, key: %s, by: &[%s], override_permission: %s, audience_scoped: %t }",
			rustString(w.Table),
			rustString(w.SQLTable),
			keyExpr,
			strings.Join(filters, ", "),
			overrideExpr,
			w.AudienceScoped,
		))
	}
	modeExpr := "SubscribableMode::Snapshot"
	if cfg.IsDelta() {
		modeExpr = "SubscribableMode::Delta"
	}
	cursorExpr := "None"
	if cfg.CursorField != "" {
		cursorExpr = fmt.Sprintf("Some(%s)", rustString(cfg.CursorField))
	}
	return fmt.Sprintf(
		"OperationSubscribable { watches: &[%s], mode: %s, cursor_field: %s, max_backfill_rows: %d, retention_window_seconds: %d, max_streams_per_caller: %d, min_interval_ms: %d, max_lifetime_seconds: %d, rerun_interval_seconds: %d }",
		strings.Join(watches, ", "),
		modeExpr,
		cursorExpr,
		cfg.EffectiveMaxBackfillRows(),
		cfg.EffectiveRetentionWindowSeconds(),
		cfg.EffectiveMaxStreamsPerCaller(),
		cfg.EffectiveMinIntervalMs(),
		cfg.EffectiveMaxLifetimeSeconds(),
		cfg.EffectiveRerunIntervalSeconds(),
	)
}
