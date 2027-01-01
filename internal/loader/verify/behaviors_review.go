package verify

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// Check the relationships that the individual item schemas cannot express.
func (checks *behaviorChecks) checkChecklistConfig(td *ir.TypeDef, ref ir.BehaviorRef, uses map[string]registry.Behavior, r *Result) {
	var config struct {
		Status   *string
		Items    map[string]struct{ ResetOn []string }
		Gates    map[string][]string
		FrozenIn []string
	}
	if json.Unmarshal(ref.Config, &config) != nil {
		return
	}
	fail := func(format string, args ...any) {
		r.errorf(td.Owner, "type %s: behavior %s config: %s", td.Name, ref.Name, fmt.Sprintf(format, args...))
	}
	workflow, why := flowOf(td, config.Status)
	if why != "" {
		fail("%s", why)
		return
	}
	for _, state := range config.FrozenIn {
		if !workflow.has(state) {
			fail("unknown Workflow state %q", state)
			return
		}
	}
	for _, state := range slices.Sorted(maps.Keys(config.Gates)) {
		if !workflow.has(state) {
			fail("unknown Workflow state %q", state)
			return
		}
		if state == workflow.initial {
			fail("a checklist cannot gate the initial state")
			return
		}
		for _, item := range config.Gates[state] {
			if _, ok := config.Items[item]; !ok {
				fail("gate %q names unknown item %q", state, item)
				return
			}
		}
	}
	fields := checks.tableFieldsOf(td, uses)
	for _, name := range slices.Sorted(maps.Keys(config.Items)) {
		for _, field := range config.Items[name].ResetOn {
			class, _, column, fd := fields.classify(field, false)
			if class != fieldOwn || unread(column, fd) != "" {
				fail("item %q: resetOn must name a readable own field of %s, got %q", name, td.Name, field)
				return
			}
		}
	}
}

// A reviewer and its sources must share a database. Only an empty Evidence
// configuration on a source table gives its rows an incarnation identifier.
func checkEvidenceConfig(schema *ir.Schema, td *ir.TypeDef, ref ir.BehaviorRef, r *Result) {
	var config struct {
		Status               *string
		Schemas, GatedStates []string
		ReviewPermission     string
	}
	if len(ref.Config) == 0 || json.Unmarshal(ref.Config, &config) != nil {
		return
	}
	if config.Schemas == nil && config.GatedStates == nil && config.ReviewPermission == "" && config.Status == nil {
		return
	}
	fail := func(format string, args ...any) {
		r.errorf(td.Owner, "type %s: behavior %s config: %s", td.Name, ref.Name, fmt.Sprintf(format, args...))
	}
	if len(config.Schemas) == 0 || len(config.GatedStates) == 0 || config.ReviewPermission == "" {
		fail("a review needs schemas, gatedStates and reviewPermission together")
		return
	}
	workflow, why := flowOf(td, config.Status)
	if why != "" {
		fail("%s", why)
		return
	}
	for _, state := range config.GatedStates {
		if !workflow.has(state) || state == workflow.initial {
			fail("gated state %q must be a non-initial Workflow state", state)
			return
		}
	}
	for _, name := range config.Schemas {
		if name == td.Name {
			fail("a review needs a separate source type")
			return
		}
		source := schema.Types[name]
		if source == nil || source.Role != ir.RoleDBTable || source.JsonField || !slices.ContainsFunc(source.TableBehaviors(), isEvidenceSource) {
			fail("source %q must be a table in %s implementing Evidence with an empty config", name, schema.Name)
			return
		}
	}
}

func isEvidenceSource(ref ir.BehaviorRef) bool {
	if ref.Name != "Evidence" || ref.UseID() != "Evidence" {
		return false
	}
	var source map[string]json.RawMessage
	return len(ref.Config) == 0 || (json.Unmarshal(ref.Config, &source) == nil && len(source) == 0)
}
