package apigen

import (
	"fmt"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// SubscriptionsConfig carries outputs.api.subscriptions into the API, server,
// and SDK generators (#927).
type SubscriptionsConfig struct {
	// SSE enables per-route Server-Sent Events (default true).
	SSE bool

	// MultiplexWebSocket is the optional single-socket multiplexed WebSocket
	// endpoint path (for example "/api/subscriptions"). Empty disables it.
	MultiplexWebSocket string

	// MaxSubsPerConnection caps active subscriptions on one multiplexed socket.
	MaxSubsPerConnection int

	// DrainJitterMs spreads server_draining close frames uniformly on SIGTERM.
	DrainJitterMs int

	// SingleflightAuthCacheMs enables short-TTL singleflight coalescing on hot
	// auth/team lookups when > 0 (default 0 = disabled).
	SingleflightAuthCacheMs int

	// MaxQueueFrames and MaxQueueBytes bound what a stream or a
	// multiplexed socket holds that its client has not read yet, before
	// the server ends it with closed("slow_consumer"). 0 keeps the
	// runtime's default.
	MaxQueueFrames int
	MaxQueueBytes  int
}

// EffectiveMaxQueueFrames returns MaxQueueFrames, or 0 for the runtime's default.
func (c *SubscriptionsConfig) EffectiveMaxQueueFrames() int {
	if c == nil || c.MaxQueueFrames < 0 {
		return 0
	}
	return c.MaxQueueFrames
}

// EffectiveMaxQueueBytes returns MaxQueueBytes, or 0 for the runtime's default.
func (c *SubscriptionsConfig) EffectiveMaxQueueBytes() int {
	if c == nil || c.MaxQueueBytes < 0 {
		return 0
	}
	return c.MaxQueueBytes
}

// EffectiveSSE reports whether per-route SSE is enabled (default true when nil).
func (c *SubscriptionsConfig) EffectiveSSE() bool {
	if c == nil {
		return true
	}
	return c.SSE
}

// EffectiveMaxSubsPerConnection returns MaxSubsPerConnection or 64.
func (c *SubscriptionsConfig) EffectiveMaxSubsPerConnection() int {
	if c != nil && c.MaxSubsPerConnection > 0 {
		return c.MaxSubsPerConnection
	}
	return ir.DefaultSubscribableMaxSubsPerConnection
}

// SubscriptionSettings is outputs.api.subscriptions as an API output reads
// it (#927). The APIOutput of apigen, tsrestgen and rustrestgen each embed
// it, so their templates and the server planner read the settings through
// one set of accessors.
type SubscriptionSettings struct {
	// Subscriptions carries outputs.api.subscriptions (#927), nil when unset.
	Subscriptions *SubscriptionsConfig
}

// SubscriptionsSSEEnabled reports whether per-route SSE is enabled (default true).
func (s SubscriptionSettings) SubscriptionsSSEEnabled() bool {
	return s.Subscriptions.EffectiveSSE()
}

// MultiplexWebSocketPath returns outputs.api.subscriptions.multiplexWebSocket, or "".
func (s SubscriptionSettings) MultiplexWebSocketPath() string {
	if s.Subscriptions == nil {
		return ""
	}
	return s.Subscriptions.MultiplexWebSocket
}

// MultiplexMaxSubsPerConnection returns the effective per-socket subscription cap.
func (s SubscriptionSettings) MultiplexMaxSubsPerConnection() int {
	return s.Subscriptions.EffectiveMaxSubsPerConnection()
}

// SubscriptionsDrainJitterMs returns outputs.api.subscriptions.drainJitterMs, or 0.
func (s SubscriptionSettings) SubscriptionsDrainJitterMs() int {
	if s.Subscriptions == nil || s.Subscriptions.DrainJitterMs < 0 {
		return 0
	}
	return s.Subscriptions.DrainJitterMs
}

// SubscriptionsSingleflightAuthCacheMs returns
// outputs.api.subscriptions.singleflightAuthCacheMs, or 0.
func (s SubscriptionSettings) SubscriptionsSingleflightAuthCacheMs() int {
	if s.Subscriptions == nil || s.Subscriptions.SingleflightAuthCacheMs < 0 {
		return 0
	}
	return s.Subscriptions.SingleflightAuthCacheMs
}

// SubscriptionsMaxQueueFrames returns outputs.api.subscriptions.maxQueueFrames,
// or 0 for the runtime's default.
func (s SubscriptionSettings) SubscriptionsMaxQueueFrames() int {
	return s.Subscriptions.EffectiveMaxQueueFrames()
}

// SubscriptionsMaxQueueBytes returns outputs.api.subscriptions.maxQueueBytes,
// or 0 for the runtime's default.
func (s SubscriptionSettings) SubscriptionsMaxQueueBytes() int {
	return s.Subscriptions.EffectiveMaxQueueBytes()
}

// HasSubscriptionQueueLimits reports whether the API sets either
// slow-consumer bound (#927).
func (s SubscriptionSettings) HasSubscriptionQueueLimits() bool {
	return s.SubscriptionsMaxQueueFrames() > 0 || s.SubscriptionsMaxQueueBytes() > 0
}

// HasMultiplexWebSocket reports whether this API mounts a multiplexed WebSocket
// subscription endpoint (#927).
func (o *APIOutput) HasMultiplexWebSocket() bool {
	return o.HasSubscribableEndpoints() && o.MultiplexWebSocketPath() != ""
}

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
// literal for a @subscribable endpoint (#696, #927).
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
			if w.AudienceScoped {
				b.WriteString(", AudienceScoped: true")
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
	if cfg.IsDelta() {
		fmt.Fprintf(&b, "\tMode:                runtimesubscribe.ModeDelta,\n")
		if cfg.CursorField != "" {
			fmt.Fprintf(&b, "\tCursorField:         %q,\n", cfg.CursorField)
		}
		fmt.Fprintf(&b, "\tMaxBackfillRows:     %d,\n", cfg.EffectiveMaxBackfillRows())
	}
	if cfg.RetentionWindowSeconds != nil && *cfg.RetentionWindowSeconds > 0 {
		fmt.Fprintf(&b, "\tRetentionWindow:     %d * time.Second,\n", *cfg.RetentionWindowSeconds)
	}
	fmt.Fprintf(&b, "\tMaxStreamsPerCaller: %d,\n", cfg.EffectiveMaxStreamsPerCaller())
	fmt.Fprintf(&b, "\tMinInterval:         %d * time.Millisecond,\n", cfg.EffectiveMinIntervalMs())
	fmt.Fprintf(&b, "\tMaxLifetime:         %d * time.Second,\n", cfg.EffectiveMaxLifetimeSeconds())
	if rerun := cfg.EffectiveRerunIntervalSeconds(); rerun > 0 {
		fmt.Fprintf(&b, "\tRerunInterval:       %d * time.Second,\n", rerun)
	}
	b.WriteString("}")
	return b.String()
}
