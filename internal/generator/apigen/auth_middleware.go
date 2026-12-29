package apigen

import ir "github.com/parable-work/superschematic/ir"

// HasProtectedRoutes reports whether the API has any route that requires an
// authenticated end-user caller.
func (o *APIOutput) HasProtectedRoutes() bool {
	if o.HasAuth {
		return true
	}
	for _, ep := range o.HandlerEndpoints() {
		if ep.RequiresAuth {
			return true
		}
	}
	return false
}

// HasProtectedBehaviorRoutes reports whether the API serves a behavior
// operation whose route requires an authenticated end-user caller.
func (o *APIOutput) HasProtectedBehaviorRoutes() bool {
	for _, ep := range o.HandlerEndpoints() {
		if ep.BehaviorOperation() != nil && ep.RequiresAuth {
			return true
		}
	}
	return false
}

// HasProtectedGeneratedRoutes reports whether the API serves an operation that
// only its generated handler could answer a caller for: a protected behavior
// operation, or one of the webhook endpoints (#821), which are a caller's.
func (o *APIOutput) HasProtectedGeneratedRoutes() bool {
	return o.HasProtectedBehaviorRoutes() || o.HasWebhookEndpoints()
}

// HasOptionalAuthMiddleware reports whether Config accepts an optional
// AuthMiddleware for a non-public, non-user-model API with protected routes.
func (o *APIOutput) HasOptionalAuthMiddleware() bool {
	return !o.AuthWired() && o.HasProtectedRoutes()
}

// ScaffoldsAuthMiddleware reports whether the Go implementation scaffold
// includes an AuthMiddleware constructor: public non-identity APIs and
// non-public, non-user-model APIs with protected behavior routes or webhook
// endpoints.
func (o *APIOutput) ScaffoldsAuthMiddleware() bool {
	return !o.Auth.Identity && (o.IsPublic || o.HasProtectedGeneratedRoutes())
}

// OptionalGroupedManualEndpoints returns the manual endpoints mounted behind
// Config.AuthMiddleware when non-nil on a non-public, non-user-model API.
func (o *APIOutput) OptionalGroupedManualEndpoints() []EndpointInfo {
	if !o.HasOptionalAuthMiddleware() {
		return nil
	}
	var grouped []EndpointInfo
	for _, ep := range o.ManualEndpoints() {
		if ep.RequiresAuth && ep.ServiceCallers == nil {
			grouped = append(grouped, ep)
		}
	}
	return grouped
}

// OptionalUngroupedManualEndpoints returns the manual endpoints mounted
// outside the optional auth group on a non-public, non-user-model API.
func (o *APIOutput) OptionalUngroupedManualEndpoints() []EndpointInfo {
	if !o.HasOptionalAuthMiddleware() {
		return nil
	}
	var ungrouped []EndpointInfo
	for _, ep := range o.ManualEndpoints() {
		if !ep.RequiresAuth || ep.ServiceCallers != nil {
			ungrouped = append(ungrouped, ep)
		}
	}
	return ungrouped
}

// NeedsOptionalAuthHelper reports whether routes.go or mcp.go references
// optionalAuthMiddleware(cfg.AuthMiddleware).
func (o *APIOutput) NeedsOptionalAuthHelper() bool {
	if !o.HasOptionalAuthMiddleware() {
		return false
	}
	for _, ep := range o.HandlerEndpoints() {
		if ep.ServiceCallers != nil && ep.RequiresAuth {
			return true
		}
	}
	for _, ep := range o.RepeatedEndpoints {
		if ep.ExportOf != nil && ep.RequiresAuth {
			return true
		}
	}
	for _, ep := range o.SubscribableEndpoints() {
		if ep.RequiresAuth {
			return true
		}
	}
	if o.MCP != nil {
		for _, tool := range o.MCP.Tools {
			if !tool.Endpoint.RequiresAuth {
				continue
			}
			if tool.ProbeChecked() {
				return true
			}
			if tool.HasServiceClause() && tool.Endpoint.ServiceCallers.Mode != ir.ServiceCallersRequire {
				return true
			}
		}
	}
	return false
}
