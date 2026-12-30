package ir

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// MCP Events extension (SEP-3415, io.modelcontextprotocol/events).
//
// An API publishes asynchronous event feeds over MCP via @mcpEvents(Table) +
// @mcpEvent({...}) on an operation set class (projecting DB @event occurrences
// through a @source(Table) view and typed filter input), or via
// @subscribable({ mode: "delta", mcpEvent: { name, modes? } }).
//
// Delivery modes default to ["poll", "push"]. "webhook" (Standard Webhooks) is
// explicitly opt-in and requires DB backing parts @mcpEvents("subscriptions"),
// @queue() @mcpEvents("deliveries"), and outputs.sql.encryption so client
// signing secrets are stored encrypted at rest.

// MCP Event delivery modes (SEP-3415).
const (
	MCPEventModePoll    = "poll"
	MCPEventModePush    = "push"
	MCPEventModeWebhook = "webhook"

	// MCPEventNameMaxLength is the longest event name accepted by @mcpEvent.
	MCPEventNameMaxLength = 64

	// DefaultMCPEventRetentionSeconds is the default retention window (24h)
	// for buffered event log entries used by events/poll.
	DefaultMCPEventRetentionSeconds = 86400
	// DefaultMCPEventWebhookMaxTTLSeconds is the default upper bound (24h) on
	// renewable webhook subscription TTLs negotiated via events/subscribe.
	DefaultMCPEventWebhookMaxTTLSeconds = 86400
)

// AllMCPEventModes lists every delivery mode defined by SEP-3415.
var AllMCPEventModes = []string{MCPEventModePoll, MCPEventModePush, MCPEventModeWebhook}

// DefaultMCPEventModes are the delivery modes enabled when modes is omitted.
var DefaultMCPEventModes = []string{MCPEventModePoll, MCPEventModePush}

// MCPEventNamePattern matches SEP-3415 event type identifiers such as
// "ticket.assigned", "order_created", or "invoice-paid".
var MCPEventNamePattern = regexp.MustCompile(`^[a-z][a-z0-9]*(?:[._-][a-z0-9]+)*$`)

// MCPEventsDef marks a DB class that is one of the MCP Events extension's
// backing tables (@mcpEvents("<part>")).
type MCPEventsDef struct {
	Part string `json:"part" yaml:"part" jsonschema:"enum=log,enum=subscriptions,enum=deliveries"`

	// Endpoints is @mcpEvents("subscriptions", { endpoints: true }) (#821):
	// the table also keeps the webhook endpoints an API registers over REST
	// (@webhookEndpointOperations). The loader adds their columns to it, and
	// an index to the deliveries for an endpoint's log. False on every other
	// part.
	Endpoints bool `json:"endpoints,omitempty" yaml:"endpoints,omitempty"`
}

// DB backing parts for @mcpEvents("<part>").
const (
	// MCPEventsPartLog is the append-only event log table backing events/poll
	// and cursor catch-up.
	MCPEventsPartLog = "log"
	// MCPEventsPartSubscriptions is the opt-in webhook subscriptions table
	// (holding encrypted Standard Webhooks signing secrets and TTLs).
	MCPEventsPartSubscriptions = "subscriptions"
	// MCPEventsPartDeliveries is the opt-in transactional @queue draining
	// outbound Standard Webhooks POST deliveries.
	MCPEventsPartDeliveries = "deliveries"
)

// AllMCPEventsParts lists every valid @mcpEvents("<part>") name.
var AllMCPEventsParts = []string{MCPEventsPartLog, MCPEventsPartSubscriptions, MCPEventsPartDeliveries}

// OriginMCPEvents marks fields and indexes added by the loader to @mcpEvents classes.
const OriginMCPEvents = "mcpEvents"

// IsMCPEventsPart reports whether part is a valid @mcpEvents DB part name.
func IsMCPEventsPart(part string) bool {
	return slices.Contains(AllMCPEventsParts, part)
}

// MCPEventsSetConfig is @mcpEvents(Table) on an API operation set class:
// methods in the set carrying @mcpEvent project DB @event occurrences on Table
// into SEP-3415 MCP events.
type MCPEventsSetConfig struct {
	// Table is the DB table class name whose @event declarations this set projects.
	Table string `json:"table" yaml:"table"`
}

// MCPEventConfig is @mcpEvent({...}) on a method of an @mcpEvents class.
type MCPEventConfig struct {
	// Name is the SEP-3415 wire event type name (e.g. "ticket.assigned").
	Name string `json:"name" yaml:"name"`

	// Event is the DB @event kind on the enclosing @mcpEvents(Table) (e.g. "ticket.assigned").
	Event string `json:"event" yaml:"event"`

	// Description is a human- and agent-readable description of the event.
	Description string `json:"description,omitempty" yaml:"description,omitempty"`

	// Modes lists enabled delivery modes: subset of ["poll", "push", "webhook"].
	// Empty defaults to DefaultMCPEventModes (["poll", "push"]).
	Modes []string `json:"modes,omitempty" yaml:"modes,omitempty"`

	// RetentionSeconds bounds how long occurrences are retained for events/poll.
	// Nil means DefaultMCPEventRetentionSeconds.
	RetentionSeconds *int `json:"retentionSeconds,omitempty" yaml:"retentionSeconds,omitempty" jsonschema:"minimum=1"`

	// WebhookMaxTTLSeconds caps the TTL a client may request in events/subscribe.
	// Valid only when "webhook" is enabled in Modes. Nil means DefaultMCPEventWebhookMaxTTLSeconds.
	WebhookMaxTTLSeconds *int `json:"webhookMaxTtlSeconds,omitempty" yaml:"webhookMaxTtlSeconds,omitempty" jsonschema:"minimum=60"`
}

// EffectiveModes returns the configured delivery modes or DefaultMCPEventModes.
func (c *MCPEventConfig) EffectiveModes() []string {
	if c == nil || len(c.Modes) == 0 {
		return slices.Clone(DefaultMCPEventModes)
	}
	return slices.Clone(c.Modes)
}

// HasMode reports whether mode is enabled on c.
func (c *MCPEventConfig) HasMode(mode string) bool {
	return slices.Contains(c.EffectiveModes(), mode)
}

// EffectiveRetentionSeconds returns RetentionSeconds or DefaultMCPEventRetentionSeconds.
func (c *MCPEventConfig) EffectiveRetentionSeconds() int {
	if c != nil && c.RetentionSeconds != nil {
		return *c.RetentionSeconds
	}
	return DefaultMCPEventRetentionSeconds
}

// EffectiveWebhookMaxTTLSeconds returns WebhookMaxTTLSeconds or DefaultMCPEventWebhookMaxTTLSeconds.
func (c *MCPEventConfig) EffectiveWebhookMaxTTLSeconds() int {
	if c != nil && c.WebhookMaxTTLSeconds != nil {
		return *c.WebhookMaxTTLSeconds
	}
	return DefaultMCPEventWebhookMaxTTLSeconds
}

// ValidateMCPEventName validates a SEP-3415 event type name.
func ValidateMCPEventName(name string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("event name must be non-empty")
	}
	if len(name) > MCPEventNameMaxLength {
		return fmt.Errorf("event name %q must be at most %d characters", name, MCPEventNameMaxLength)
	}
	if !MCPEventNamePattern.MatchString(name) {
		return fmt.Errorf("event name %q must start with a lowercase letter and contain only lowercase letters, digits, dots, underscores, or hyphens", name)
	}
	return nil
}

// ValidateMCPEventConfig validates an authored @mcpEvent configuration.
func ValidateMCPEventConfig(cfg *MCPEventConfig) error {
	if cfg == nil {
		return nil
	}
	if err := ValidateMCPEventName(cfg.Name); err != nil {
		return err
	}
	if strings.TrimSpace(cfg.Event) == "" {
		return fmt.Errorf("event kind must be non-empty")
	}
	seen := map[string]bool{}
	hasWebhook := false
	for _, mode := range cfg.Modes {
		if !slices.Contains(AllMCPEventModes, mode) {
			return fmt.Errorf("mode %q must be one of %q, %q, %q", mode, MCPEventModePoll, MCPEventModePush, MCPEventModeWebhook)
		}
		if seen[mode] {
			return fmt.Errorf("mode %q is listed twice", mode)
		}
		seen[mode] = true
		if mode == MCPEventModeWebhook {
			hasWebhook = true
		}
	}
	if cfg.RetentionSeconds != nil && *cfg.RetentionSeconds < 1 {
		return fmt.Errorf("retentionSeconds must be >= 1, got %d", *cfg.RetentionSeconds)
	}
	if cfg.WebhookMaxTTLSeconds != nil {
		if !hasWebhook {
			return fmt.Errorf("webhookMaxTtlSeconds is only valid when %q is listed in modes", MCPEventModeWebhook)
		}
		if *cfg.WebhookMaxTTLSeconds < 60 {
			return fmt.Errorf("webhookMaxTtlSeconds must be >= 60, got %d", *cfg.WebhookMaxTTLSeconds)
		}
	}
	return nil
}

// SubscribableMCPEventConfig projects a @subscribable({ mode: "delta" }) GET
// read operation into an MCP Event (SEP-3415) supporting poll and/or push.
type SubscribableMCPEventConfig struct {
	// Name is the SEP-3415 wire event type name (e.g. "orders.changed").
	Name string `json:"name" yaml:"name"`

	// Description optionally overrides the operation's @docs description.
	Description string `json:"description,omitempty" yaml:"description,omitempty"`

	// Modes lists enabled delivery modes (subset of ["poll", "push"]).
	// Empty defaults to ["poll", "push"].
	Modes []string `json:"modes,omitempty" yaml:"modes,omitempty"`
}

// EffectiveModes returns the configured modes or DefaultMCPEventModes.
func (c *SubscribableMCPEventConfig) EffectiveModes() []string {
	if c == nil || len(c.Modes) == 0 {
		return slices.Clone(DefaultMCPEventModes)
	}
	return slices.Clone(c.Modes)
}

// ValidateSubscribableMCPEventConfig validates a @subscribable mcpEvent projection.
func ValidateSubscribableMCPEventConfig(cfg *SubscribableMCPEventConfig) error {
	if cfg == nil {
		return nil
	}
	if err := ValidateMCPEventName(cfg.Name); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, mode := range cfg.Modes {
		if mode != MCPEventModePoll && mode != MCPEventModePush {
			return fmt.Errorf("subscribable mcpEvent mode %q must be %q or %q (use @mcpEvents/@mcpEvent for opt-in webhook delivery)", mode, MCPEventModePoll, MCPEventModePush)
		}
		if seen[mode] {
			return fmt.Errorf("subscribable mcpEvent mode %q is listed twice", mode)
		}
		seen[mode] = true
	}
	return nil
}

// UsesMCPEvents reports whether a DB schema declares any @mcpEvents backing class.
func (s *Schema) UsesMCPEvents() bool {
	if s == nil {
		return false
	}
	names := slices.Sorted(maps.Keys(s.Types))
	for _, name := range names {
		if td := s.Types[name]; td != nil && td.MCPEvents != nil {
			return true
		}
	}
	return false
}

// UsesMCPEventWebhooks reports whether a DB schema declares webhook backing
// parts (@mcpEvents("subscriptions") or @mcpEvents("deliveries")).
func (s *Schema) UsesMCPEventWebhooks() bool {
	return s.MCPEventsPart(MCPEventsPartSubscriptions) != nil || s.MCPEventsPart(MCPEventsPartDeliveries) != nil
}

// MCPEventsPart returns the DB class declaring @mcpEvents(part), or nil.
func (s *Schema) MCPEventsPart(part string) *TypeDef {
	if s == nil {
		return nil
	}
	names := slices.Sorted(maps.Keys(s.Types))
	for _, name := range names {
		if td := s.Types[name]; td != nil && td.MCPEvents != nil && td.MCPEvents.Part == part {
			return td
		}
	}
	return nil
}

// HasMCPEventOperations reports whether an API schema declares any @mcpEvent
// or @subscribable({ mcpEvent }) projection.
func (s *Schema) HasMCPEventOperations() bool {
	if s == nil {
		return false
	}
	for _, set := range s.OperationSets {
		if set == nil {
			continue
		}
		for _, op := range set.Operations {
			if op == nil {
				continue
			}
			if op.MCPEvent != nil || (op.Subscribable != nil && op.Subscribable.MCPEvent != nil) {
				return true
			}
		}
	}
	return false
}

// HasMCPEventWebhookOperations reports whether an API schema declares any
// @mcpEvent with opt-in "webhook" delivery mode.
func (s *Schema) HasMCPEventWebhookOperations() bool {
	if s == nil {
		return false
	}
	for _, set := range s.OperationSets {
		if set == nil {
			continue
		}
		for _, op := range set.Operations {
			if op != nil && op.MCPEvent != nil && op.MCPEvent.HasMode(MCPEventModeWebhook) {
				return true
			}
		}
	}
	return false
}
