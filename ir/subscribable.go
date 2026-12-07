package ir

import (
	"fmt"
	"slices"
	"sort"
)

// The channel and default limits of @subscribable read operations (#696, #927).
const (
	// SubscriptionNotifyChannel is the Postgres LISTEN/NOTIFY channel every
	// @notifyChanges trigger notifies and every subscribable server listens on.
	SubscriptionNotifyChannel = "superschematic_changes"

	// SubscribableModeSnapshot emits full view payloads whenever the canonical
	// result changes (#696).
	SubscribableModeSnapshot = "snapshot"

	// SubscribableModeDelta emits cursor-based row/item diffs with overlap-safe
	// eose and gone redaction frames (#927).
	SubscribableModeDelta = "delta"

	// DefaultSubscribableMaxStreamsPerCaller is the default maximum number of
	// concurrent SSE streams one caller may hold open on one server.
	DefaultSubscribableMaxStreamsPerCaller = 8

	// DefaultSubscribableMinIntervalMs is the default minimum interval in
	// milliseconds between re-executions of one subscription stream.
	DefaultSubscribableMinIntervalMs = 250

	// DefaultSubscribableMaxLifetimeSeconds is the default maximum lifetime
	// in seconds of one SSE stream before asking the client to reconnect.
	DefaultSubscribableMaxLifetimeSeconds = 300

	// DefaultSubscribableMaxBackfillRows is the default cap on historical rows
	// returned during backfill before emitting eose (#927).
	DefaultSubscribableMaxBackfillRows = 500

	// DefaultSubscribableMaxSubsPerConnection is the default maximum number of
	// active subscriptions multiplexed over a single WebSocket connection (#927).
	DefaultSubscribableMaxSubsPerConnection = 64
)

// NotifyChangesDef is @notifyChanges on a DB table (#696): sqlgen emits a
// Postgres trigger that sends a pg_notify message on
// [SubscriptionNotifyChannel] after each insert, update, or delete, carrying
// only the table name, row key, and any listed By columns (never the row body).
type NotifyChangesDef struct {
	// By lists the table's fields or to-one relation keys (such as "userId",
	// "assigneeId", or "createdBy") included in the notice's `by` object so
	// narrowed subscriptions wake only on matching rows.
	By []string `json:"by,omitempty" yaml:"by,omitempty"`
}

// SubscribableConfig is @subscribable on an API GET read operation (#696, #927).
// When a caller sends Accept: text/event-stream (or opens a multiplexed
// WebSocket subscription), the server runs the operation as the authenticated
// caller initially and on each matching database change notice.
type SubscribableConfig struct {
	// Watches lists explicit DB table class names declared as
	// @subscribable({ watches: [Order, LineItem] }). Empty when derived from
	// @tableOperation or the result view's @source.
	Watches []string `json:"watches,omitempty" yaml:"watches,omitempty"`

	// Mode selects "snapshot" (default, #696) or "delta" (cursor-based row/item
	// diffs with overlap-safe eose and gone redaction frames, #927).
	Mode string `json:"mode,omitempty" yaml:"mode,omitempty" jsonschema:"enum=snapshot,enum=delta"`

	// CursorField is the monotonic catch-up cursor field (e.g. "updatedAt"),
	// required when Mode is "delta" (#927).
	CursorField string `json:"cursorField,omitempty" yaml:"cursorField,omitempty"`

	// MaxBackfillRows caps the number of rows emitted during backfill before
	// eose (#927). Nil means [DefaultSubscribableMaxBackfillRows].
	MaxBackfillRows *int `json:"maxBackfillRows,omitempty" yaml:"maxBackfillRows,omitempty" jsonschema:"minimum=1"`

	// RetentionWindowSeconds bounds how old a resume cursor may be before the
	// server emits reset("cursor_expired") instead of partial deltas (#927).
	// Nil means no retention window cutoff.
	RetentionWindowSeconds *int `json:"retentionWindowSeconds,omitempty" yaml:"retentionWindowSeconds,omitempty" jsonschema:"minimum=1"`

	// MaxStreamsPerCaller caps concurrent open subscription streams per caller.
	// Nil means [DefaultSubscribableMaxStreamsPerCaller].
	MaxStreamsPerCaller *int `json:"maxStreamsPerCaller,omitempty" yaml:"maxStreamsPerCaller,omitempty" jsonschema:"minimum=1"`

	// MinIntervalMs coalesces bursts of change notices into at most one
	// re-execution per interval in milliseconds. Nil means
	// [DefaultSubscribableMinIntervalMs]; 0 disables throttling.
	MinIntervalMs *int `json:"minIntervalMs,omitempty" yaml:"minIntervalMs,omitempty" jsonschema:"minimum=0"`

	// MaxLifetimeSeconds caps how long one SSE stream stays open before
	// emitting a reconnect event and closing cleanly. Nil means
	// [DefaultSubscribableMaxLifetimeSeconds].
	MaxLifetimeSeconds *int `json:"maxLifetimeSeconds,omitempty" yaml:"maxLifetimeSeconds,omitempty" jsonschema:"minimum=1"`

	// MCPEvent optionally projects this delta @subscribable GET read into an
	// MCP Event (SEP-3415) over events/list, events/poll, and events/stream.
	MCPEvent *SubscribableMCPEventConfig `json:"mcpEvent,omitempty" yaml:"mcpEvent,omitempty"`

	// ResolvedWatches are the loader-resolved database table watches filled by
	// verification from @tableOperation, @source, or explicit Watches against
	// the API's database. Data forms leave this out.
	ResolvedWatches []SubscriptionWatch `json:"-" yaml:"-"`
}

// SubscriptionWatch is one resolved database table watch for a @subscribable
// operation (#696), populated by verification from the API's database.
type SubscriptionWatch struct {
	// Table is the DB table's schema type name (e.g. "Order").
	Table string `json:"table" yaml:"table"`

	// SQLTable is the Postgres table name carried in pg_notify notices
	// (e.g. "order" or @table override).
	SQLTable string `json:"sqlTable" yaml:"sqlTable"`

	// Key is the path parameter name that narrows notices to one row's key
	// (for a single-row @tableOperation read), or empty for list / whole-table
	// watches.
	Key string `json:"key,omitempty" yaml:"key,omitempty"`

	// By narrows notices by column values carried in the notice's `by` object.
	// Each entry matches one SQL column against either a path parameter (Param
	// non-empty, ANDed) or the authenticated caller's subject (Param empty,
	// ORed across caller entries and bypassed when the caller holds
	// OverridePermission).
	By []SubscriptionWatchFilter `json:"by,omitempty" yaml:"by,omitempty"`

	// OverridePermission is the @tableOperation row rule's override permission,
	// whose holder bypasses caller-scoped By filters.
	OverridePermission string `json:"overridePermission,omitempty" yaml:"overridePermission,omitempty"`

	// AudienceScoped is true when the watched table declares @audience (D156, #927),
	// requiring per-subscriber visibility filtering and gone redaction on fan-out.
	AudienceScoped bool `json:"audienceScoped,omitempty" yaml:"audienceScoped,omitempty"`
}

// SubscriptionWatchFilter matches one SQL column in a pg_notify notice's `by`
// object against either a route path parameter or the authenticated caller's
// subject.
type SubscriptionWatchFilter struct {
	// Column is the SQL column name carried in the notice's `by` object.
	Column string `json:"column" yaml:"column"`

	// Param is the path parameter name holding the expected value, or empty
	// when the expected value is the authenticated caller's subject.
	Param string `json:"param,omitempty" yaml:"param,omitempty"`
}

// EffectiveMode returns Mode when set, else [SubscribableModeSnapshot].
func (c *SubscribableConfig) EffectiveMode() string {
	if c != nil && c.Mode != "" {
		return c.Mode
	}
	return SubscribableModeSnapshot
}

// IsDelta reports whether the subscription uses delta mode (#927).
func (c *SubscribableConfig) IsDelta() bool {
	return c != nil && c.Mode == SubscribableModeDelta
}

// EffectiveMaxBackfillRows returns MaxBackfillRows when set, else
// [DefaultSubscribableMaxBackfillRows].
func (c *SubscribableConfig) EffectiveMaxBackfillRows() int {
	if c != nil && c.MaxBackfillRows != nil {
		return *c.MaxBackfillRows
	}
	return DefaultSubscribableMaxBackfillRows
}

// EffectiveRetentionWindowSeconds returns RetentionWindowSeconds when set, else 0.
func (c *SubscribableConfig) EffectiveRetentionWindowSeconds() int {
	if c != nil && c.RetentionWindowSeconds != nil {
		return *c.RetentionWindowSeconds
	}
	return 0
}

// EffectiveMaxStreamsPerCaller returns MaxStreamsPerCaller when set, else
// [DefaultSubscribableMaxStreamsPerCaller].
func (c *SubscribableConfig) EffectiveMaxStreamsPerCaller() int {
	if c != nil && c.MaxStreamsPerCaller != nil {
		return *c.MaxStreamsPerCaller
	}
	return DefaultSubscribableMaxStreamsPerCaller
}

// EffectiveMinIntervalMs returns MinIntervalMs when set, else
// [DefaultSubscribableMinIntervalMs].
func (c *SubscribableConfig) EffectiveMinIntervalMs() int {
	if c != nil && c.MinIntervalMs != nil {
		return *c.MinIntervalMs
	}
	return DefaultSubscribableMinIntervalMs
}

// EffectiveMaxLifetimeSeconds returns MaxLifetimeSeconds when set, else
// [DefaultSubscribableMaxLifetimeSeconds].
func (c *SubscribableConfig) EffectiveMaxLifetimeSeconds() int {
	if c != nil && c.MaxLifetimeSeconds != nil {
		return *c.MaxLifetimeSeconds
	}
	return DefaultSubscribableMaxLifetimeSeconds
}

// ValidateSubscribableConfig validates the mode, cursor, limit fields and
// explicit Watches names of a @subscribable configuration (#696, #927).
func ValidateSubscribableConfig(owner string, cfg *SubscribableConfig) []error {
	if cfg == nil {
		return nil
	}
	var errs []error
	if cfg.Mode != "" && cfg.Mode != SubscribableModeSnapshot && cfg.Mode != SubscribableModeDelta {
		errs = append(errs, fmt.Errorf("%s: @subscribable mode must be %q or %q, not %q", owner, SubscribableModeSnapshot, SubscribableModeDelta, cfg.Mode))
	}
	if cfg.Mode == SubscribableModeDelta && cfg.CursorField == "" {
		errs = append(errs, fmt.Errorf("%s: @subscribable mode %q requires cursorField", owner, SubscribableModeDelta))
	}
	if cfg.Mode == SubscribableModeSnapshot && cfg.CursorField != "" {
		errs = append(errs, fmt.Errorf("%s: @subscribable cursorField %q is only valid when mode is %q", owner, cfg.CursorField, SubscribableModeDelta))
	}
	if cfg.MaxBackfillRows != nil && *cfg.MaxBackfillRows < 1 {
		errs = append(errs, fmt.Errorf("%s: @subscribable maxBackfillRows must be at least 1, not %d", owner, *cfg.MaxBackfillRows))
	}
	if cfg.RetentionWindowSeconds != nil && *cfg.RetentionWindowSeconds < 1 {
		errs = append(errs, fmt.Errorf("%s: @subscribable retentionWindowSeconds must be at least 1, not %d", owner, *cfg.RetentionWindowSeconds))
	}
	if cfg.MaxStreamsPerCaller != nil && *cfg.MaxStreamsPerCaller < 1 {
		errs = append(errs, fmt.Errorf("%s: @subscribable maxStreamsPerCaller must be at least 1, not %d", owner, *cfg.MaxStreamsPerCaller))
	}
	if cfg.MinIntervalMs != nil && *cfg.MinIntervalMs < 0 {
		errs = append(errs, fmt.Errorf("%s: @subscribable minIntervalMs must be at least 0, not %d", owner, *cfg.MinIntervalMs))
	}
	if cfg.MaxLifetimeSeconds != nil && *cfg.MaxLifetimeSeconds < 1 {
		errs = append(errs, fmt.Errorf("%s: @subscribable maxLifetimeSeconds must be at least 1, not %d", owner, *cfg.MaxLifetimeSeconds))
	}
	if cfg.MCPEvent != nil {
		if cfg.EffectiveMode() != SubscribableModeDelta {
			errs = append(errs, fmt.Errorf("%s: @subscribable mcpEvent requires mode %q", owner, SubscribableModeDelta))
		}
		if err := ValidateSubscribableMCPEventConfig(cfg.MCPEvent); err != nil {
			errs = append(errs, fmt.Errorf("%s: @subscribable %v", owner, err))
		}
	}
	seen := make(map[string]bool, len(cfg.Watches))
	for _, w := range cfg.Watches {
		if w == "" {
			errs = append(errs, fmt.Errorf("%s: @subscribable watches cannot contain an empty table name", owner))
			continue
		}
		if seen[w] {
			errs = append(errs, fmt.Errorf("%s: @subscribable watches names %s twice", owner, w))
			continue
		}
		seen[w] = true
	}
	return errs
}

// HasSubscribableOperations reports whether any operation of the schema is
// marked @subscribable.
func (s *Schema) HasSubscribableOperations() bool {
	if s == nil {
		return false
	}
	for _, set := range s.OperationSets {
		if set == nil {
			continue
		}
		for _, op := range set.Operations {
			if op != nil && op.Subscribable != nil {
				return true
			}
		}
	}
	return false
}

// SubscribableOperations returns every @subscribable operation of the schema
// in operation-set and declaration order.
func (s *Schema) SubscribableOperations() []*FieldDef {
	if s == nil {
		return nil
	}
	var out []*FieldDef
	for _, set := range s.OperationSets {
		if set == nil {
			continue
		}
		for _, op := range set.Operations {
			if op != nil && op.Subscribable != nil {
				out = append(out, op)
			}
		}
	}
	return out
}

// MaxSubscribableLifetimeSeconds returns the largest effective
// maxLifetimeSeconds across all @subscribable operations of the schema, or 0
// when the schema has none.
func (s *Schema) MaxSubscribableLifetimeSeconds() int {
	maxLifetime := 0
	for _, op := range s.SubscribableOperations() {
		if lifetime := op.Subscribable.EffectiveMaxLifetimeSeconds(); lifetime > maxLifetime {
			maxLifetime = lifetime
		}
	}
	return maxLifetime
}

// NotifyChangesTables returns every DB table of the schema that declares
// @notifyChanges, sorted by type name.
func (s *Schema) NotifyChangesTables() []*TypeDef {
	if s == nil {
		return nil
	}
	var out []*TypeDef
	for _, td := range s.Types {
		if td != nil && td.Role == RoleDBTable && td.NotifyChanges != nil {
			out = append(out, td)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// HasNotifyBy reports whether a table's @notifyChanges declares member in By.
func (n *NotifyChangesDef) HasBy(member string) bool {
	if n == nil {
		return false
	}
	return slices.Contains(n.By, member)
}
