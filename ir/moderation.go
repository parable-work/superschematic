package ir

import (
	"encoding/json"
	"slices"
	"sort"
)

// Moderation (#931): composable moderation behavior, private structural
// moderation tables (@moderation("reports" | "restrictions" | "audit" |
// "escalations")), and moderation API routes (@moderationOperations).

// OriginModeration marks every field, index, operation, type, and enum the
// loader adds for @moderation tables and @moderationOperations sets, so the
// schema writer emits the decorator instead of the expanded members.
const OriginModeration = "moderation"

// ModerationDef marks a DB class as one of the moderation system's structural
// tables (#931), its part one of [ModerationParts]. The loader fills its fields
// and indexes.
type ModerationDef struct {
	Part string `json:"part" yaml:"part"`
}

// The structural parts of moderation, each declared with @moderation("<part>").
const (
	// ModerationReports holds private open/resolved abuse reports with a unique
	// partial index preventing duplicate open reports per caller on one target.
	ModerationReports = "reports"
	// ModerationRestrictions holds active timeouts and bans checked at the
	// identity seam on every request.
	ModerationRestrictions = "restrictions"
	// ModerationAudit holds the immutable log of moderation decisions and
	// enforcements.
	ModerationAudit = "audit"
	// ModerationEscalations is a @queue table holding durable platform-safety
	// escalations with frozen target snapshots.
	ModerationEscalations = "escalations"
)

// ModerationParts are the accepted arguments to @moderation(...).
var ModerationParts = []string{
	ModerationReports,
	ModerationRestrictions,
	ModerationAudit,
	ModerationEscalations,
}

// ModerationBehaviorName is the registered name of the Moderation behavior.
const ModerationBehaviorName = "Moderation"

// ModerationBehaviorConfig is the parsed config of a table's Moderation
// behavior use, read by loaders and generators.
type ModerationBehaviorConfig struct {
	Reasons             []string `json:"reasons"`
	ModeratorPermission string   `json:"moderatorPermission"`
	EscalatePermission  string   `json:"escalatePermission,omitempty"`
	OwnerPermission     string   `json:"ownerPermission,omitempty"`
	TombstoneField      string   `json:"tombstoneField"`
	AuthorField         string   `json:"authorField"`
}

// EffectiveEscalatePermission returns EscalatePermission, or ModeratorPermission
// when EscalatePermission is unset.
func (c ModerationBehaviorConfig) EffectiveEscalatePermission() string {
	if c.EscalatePermission != "" {
		return c.EscalatePermission
	}
	return c.ModeratorPermission
}

// ModerationConfig returns the parsed Moderation behavior config on td, if td
// implements Moderation.
func (td *TypeDef) ModerationConfig() (*ModerationBehaviorConfig, bool) {
	if td == nil {
		return nil, false
	}
	for _, use := range td.TableBehaviors() {
		if use.Name != ModerationBehaviorName || len(use.Config) == 0 {
			continue
		}
		var cfg ModerationBehaviorConfig
		if err := json.Unmarshal(use.Config, &cfg); err != nil {
			return nil, false
		}
		return &cfg, true
	}
	return nil, false
}

// UsesModeration reports whether schema declares any @moderation structural
// table or any table implementing the Moderation behavior.
func (s *Schema) UsesModeration() bool {
	if s == nil {
		return false
	}
	for _, td := range s.Types {
		if td == nil {
			continue
		}
		if td.Moderation != nil {
			return true
		}
		if _, ok := td.ModerationConfig(); ok {
			return true
		}
	}
	return false
}

// ModerationTable returns the DB class marked @moderation(part), or nil.
func (s *Schema) ModerationTable(part string) *TypeDef {
	if s == nil {
		return nil
	}
	names := make([]string, 0, len(s.Types))
	for name := range s.Types {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		td := s.Types[name]
		if td != nil && td.Moderation != nil && td.Moderation.Part == part {
			return td
		}
	}
	return nil
}

// ModerationTargetTables returns every DB table in schema that implements the
// Moderation behavior, sorted by type name.
func (s *Schema) ModerationTargetTables() []*TypeDef {
	if s == nil {
		return nil
	}
	var out []*TypeDef
	for _, td := range s.Types {
		if td != nil {
			if _, ok := td.ModerationConfig(); ok {
				out = append(out, td)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ModerationTombstone configures tombstone masking on a @tableOperation read or
// list whose @source table implements Moderation (#931).
type ModerationTombstone struct {
	// Field is the view/table field replaced with null/tombstone for
	// non-moderators when moderation_removed_at is set.
	Field string `json:"field" yaml:"field"`
	// ModeratorPermission is the permission whose holder still reads the
	// unmasked content and internal metadata.
	ModeratorPermission string `json:"moderatorPermission" yaml:"moderatorPermission"`
}

// Moderation API routes (@moderationOperations, #931).
const (
	// ModerationQueuePath is GET /api/moderation/queue.
	ModerationQueuePath = "moderation/queue"
	// ModerationActPath is POST /api/moderation/act.
	ModerationActPath = "moderation/act"

	// ModerationOpReport submits an abuse report on a reportable row.
	ModerationOpReport = "report"
	// ModerationOpQueue lists open reports grouped by (target_type, target_id).
	ModerationOpQueue = "moderationQueue"
	// ModerationOpAct performs an atomic moderation action.
	ModerationOpAct = "moderationAct"

	// ModerationDefaultLimit and ModerationMaxLimit bound queue pagination.
	ModerationDefaultLimit = 20
	ModerationMaxLimit     = 100
)

// ModerationOperationKinds are the kinds of operations @moderationOperations
// adds.
var ModerationOperationKinds = []string{
	ModerationOpReport,
	ModerationOpQueue,
	ModerationOpAct,
}

// ModerationActions are the atomic actions POST /api/moderation/act accepts.
var ModerationActions = []string{
	"dismiss",
	"remove",
	"timeout",
	"ban",
	"escalate",
}

// ModerationOperationsConfig is @moderationOperations(Table, { ... }) on an
// operation set (#931).
type ModerationOperationsConfig struct {
	// Table is the reportable table implementing Moderation, by its name in the
	// API's database.
	Table string `json:"table" yaml:"table"`

	// OwnerPermission overrides the table's Moderation ownerPermission when set:
	// a holder may restrict peer moderators or owners.
	OwnerPermission string `json:"ownerPermission,omitempty" yaml:"ownerPermission,omitempty"`
}

// ModerationOperation marks an operation added by @moderationOperations (#931).
type ModerationOperation struct {
	// Database is the API's database holding the target and @moderation tables.
	Database string `json:"database" yaml:"database"`
	// Table is the reportable table type name (e.g. "Post").
	Table string `json:"table" yaml:"table"`
	// Operation is one of [ModerationOperationKinds].
	Operation string `json:"operation" yaml:"operation"`
	// ModeratorPermission is the target table's moderatorPermission.
	ModeratorPermission string `json:"moderatorPermission" yaml:"moderatorPermission"`
	// EscalatePermission is the effective escalatePermission.
	EscalatePermission string `json:"escalatePermission" yaml:"escalatePermission"`
	// OwnerPermission is the effective ownerPermission, if any.
	OwnerPermission string `json:"ownerPermission,omitempty" yaml:"ownerPermission,omitempty"`
	// Reasons are the target table's allowed report reasons.
	Reasons []string `json:"reasons,omitempty" yaml:"reasons,omitempty"`
	// TombstoneField is the target table's tombstone field.
	TombstoneField string `json:"tombstoneField,omitempty" yaml:"tombstoneField,omitempty"`
	// AuthorField is the target table's author field.
	AuthorField string `json:"authorField,omitempty" yaml:"authorField,omitempty"`
	// KeyField is the target table's key field name (e.g. "id").
	KeyField string `json:"keyField,omitempty" yaml:"keyField,omitempty"`
}

// IsModerationOperations reports whether the set is @moderationOperations.
func (s *OperationSet) IsModerationOperations() bool {
	return s != nil && s.ModerationOperations != nil
}

// IsModerationPart reports whether part is one of [ModerationParts].
func IsModerationPart(part string) bool {
	return slices.Contains(ModerationParts, part)
}
