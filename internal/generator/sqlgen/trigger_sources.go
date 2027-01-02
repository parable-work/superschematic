package sqlgen

import "fmt"

// TriggerDefinition is a declaration that generates a trigger and its
// function. A declaration may lower to several row triggers on SQLite.
type TriggerDefinition interface {
	FunctionSQL() string
	Trigger() Trigger
}

// TriggerSource carries a declaration's origin alongside the declaration.
// The erasure helper occupies its own place before the fences, even for a
// service with no fences. Only that entry has a nil Definition.
type TriggerSource struct {
	Origin     string
	Definition TriggerDefinition
	Helper     *ErasureFenceHelper
}

// TriggerOrder selects the order already recorded in migration model hashes.
type TriggerOrder int

const (
	PostgresTriggerOrder TriggerOrder = iota
	SQLiteTriggerOrder
)

// TriggerSources lists the standalone trigger declarations. History,
// optimistic tables and the behavior wake table build their triggers as
// part of the table or a group sharing functions.
func (d *DDLOutput) TriggerSources(order TriggerOrder) []TriggerSource {
	var sources []TriggerSource
	add := func(origin string, def TriggerDefinition) {
		sources = append(sources, TriggerSource{Origin: origin, Definition: def})
	}
	for i := range d.EnqueueTriggers {
		add(d.EnqueueTriggers[i].Origin, &d.EnqueueTriggers[i])
	}
	for i := range d.SubscriptionTriggers {
		add(d.SubscriptionTriggers[i].Origin, &d.SubscriptionTriggers[i])
	}
	for i := range d.ChangeTriggers {
		add(d.ChangeTriggers[i].Origin, &d.ChangeTriggers[i])
	}
	for i := range d.TargetChangeTriggers {
		add(d.TargetChangeTriggers[i].Origin, &d.TargetChangeTriggers[i])
	}
	for i := range d.StateGuards {
		add(d.StateGuards[i].Origin, &d.StateGuards[i])
	}
	for i := range d.Fences {
		add(d.Fences[i].Origin, &d.Fences[i])
	}
	if h := d.ErasureFenceHelper; h != nil {
		sources = append(sources, TriggerSource{Origin: h.Origin, Helper: h})
	}
	for i := range d.ErasureFenceTriggers {
		add(d.ErasureFenceTriggers[i].Origin, &d.ErasureFenceTriggers[i])
	}
	for i := range d.AudienceTriggers {
		add(d.AudienceTriggers[i].Origin, &d.AudienceTriggers[i])
	}
	for i := range d.AudienceCascades {
		add(d.AudienceCascades[i].Origin, &d.AudienceCascades[i])
	}
	for i := range d.TeamMemberChecks {
		add(d.TeamMemberChecks[i].Origin, &d.TeamMemberChecks[i])
	}
	for i := range d.TeamMemberClears {
		add(d.TeamMemberClears[i].Origin, &d.TeamMemberClears[i])
	}
	for i := range d.DirectoryGuards {
		add(d.DirectoryGuards[i].Origin, &d.DirectoryGuards[i])
	}
	for i := range d.AuditImmutabilities {
		add(d.AuditImmutabilities[i].Origin, &d.AuditImmutabilities[i])
	}
	// SQLite historically emits search before references and attachments.
	search := func() {
		for i := range d.SearchTriggers {
			add(d.SearchTriggers[i].Origin, &d.SearchTriggers[i])
		}
		for i := range d.SearchChildTriggers {
			add(d.SearchChildTriggers[i].Origin, &d.SearchChildTriggers[i])
		}
	}
	if order == SQLiteTriggerOrder {
		search()
	}
	for i := range d.ReferencesClears {
		add(d.ReferencesClears[i].Origin, &d.ReferencesClears[i])
	}
	for i := range d.AttachmentsReleases {
		add(d.AttachmentsReleases[i].Origin, &d.AttachmentsReleases[i])
	}
	for i := range d.ReferencesDocuments {
		add(d.ReferencesDocuments[i].Origin, &d.ReferencesDocuments[i])
	}
	for i := range d.MentionsTriggers {
		add(d.MentionsTriggers[i].Origin, &d.MentionsTriggers[i])
	}
	if order != SQLiteTriggerOrder {
		search()
	}
	return sources
}

// SQLiteTriggers lowers a declaration, retaining the full set of audience
// levels for a cascade from a borrowed table. A new declaration must
// provide a SQLite form or be explicitly skipped here.
func (s TriggerSource) SQLiteTriggers(resolved []AudienceTrigger, quote func(string) string) ([]SQLiteTrigger, error) {
	if s.Helper != nil {
		return nil, nil // SQLite inlines the fence check.
	}
	switch d := s.Definition.(type) {
	case *SubscriptionTrigger:
		return nil, nil // pg_notify
	case *AudienceCascade:
		t, err := d.SQLiteTrigger(resolved, quote)
		if err != nil {
			return nil, err
		}
		return []SQLiteTrigger{t}, nil
	case interface {
		SQLiteTrigger(func(string) string) SQLiteTrigger
	}:
		return []SQLiteTrigger{d.SQLiteTrigger(quote)}, nil
	case interface {
		SQLiteTriggers(func(string) string) []SQLiteTrigger
	}:
		return d.SQLiteTriggers(quote), nil
	default:
		return nil, fmt.Errorf("sqlgen: missing SQLite lowering for %T", d)
	}
}
