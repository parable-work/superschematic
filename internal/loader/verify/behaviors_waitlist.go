package verify

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

type waitlistConfig struct {
	Claimant string
	Offered  string
	Accepted string
	Released string
}

// A queue promises one real unit. Check the related Stock table as well as
// the Holds and Workflow configuration on the claim before generating code.
func (checks *behaviorChecks) waitlistProblem(td *ir.TypeDef, ref ir.BehaviorRef, uses map[string]registry.Behavior) string {
	schema := checks.schema
	var cfg waitlistConfig
	var holds struct {
		Holds                                 map[string]holdSpec
		TakeOn, CommitOn, ReleaseOn, ReturnOn []string
		Status                                *string
	}
	if json.Unmarshal(ref.Config, &cfg) != nil {
		return ""
	}
	for _, use := range td.TableBehaviors() {
		if use.Name == holdsBehavior {
			if json.Unmarshal(use.Config, &holds) != nil {
				return ""
			}
			break
		}
	}
	// The declaration's requires check and Holds validation handle a missing hold.
	if holds.Holds == nil {
		return ""
	}
	if len(holds.Holds) != 1 {
		return "Holds must take exactly one unit through one link"
	}
	var link string
	for _, hold := range holds.Holds {
		var units float64
		if hold.Link == "" || json.Unmarshal(hold.Quantity, &units) != nil || units != 1 {
			return "Holds must take exactly one unit through one link"
		}
		link = hold.Link
	}
	if !slices.Equal(holds.TakeOn, []string{cfg.Offered}) ||
		!slices.Equal(holds.CommitOn, []string{cfg.Accepted}) ||
		!slices.Equal(holds.ReleaseOn, []string{cfg.Released}) || len(holds.ReturnOn) != 0 {
		return "Holds must take on offered, commit on accepted and release on released, with no returnOn"
	}
	if why := cfg.workflowProblem(td, holds.Status); why != "" {
		return why
	}
	fields := checks.tableFieldsOf(td, uses)
	for _, field := range []string{cfg.Claimant, link + "Id"} {
		class, _, column, fd := fields.classify(field, false)
		if class != fieldOwn || column.List || !slices.Contains(subjectTypes, column.Type) ||
			unread(column, fd) != "" || (fd != nil && (fd.TypeRef.IsArray || fd.TypeRef.IsMap)) {
			return fmt.Sprintf("%q must be a readable own field of type %s", field, subjectTypesNamed())
		}
	}
	if cfg.Claimant == link+"Id" {
		return "claimant must differ from the linked resource key"
	}
	relation := fieldNamedIn(td, link)
	if relation == nil || relation.TypeRef.IsArray || !sqlutil.IsTableRelation(schema, relation) {
		return fmt.Sprintf("Holds link %q must name a to-one Stock relation", link)
	}
	if target := schema.Types[relation.TypeRef.Name]; target != nil {
		for _, use := range target.TableBehaviors() {
			if use.Name != stockBehavior {
				continue
			}
			var stock struct{ Backorder bool }
			if len(use.Config) > 0 && json.Unmarshal(use.Config, &stock) != nil {
				return ""
			}
			if stock.Backorder {
				return fmt.Sprintf("%s must disable Stock backorders to guarantee a physical unit", target.Name)
			}
			return ""
		}
	}
	return fmt.Sprintf("Holds link %q must target a table implementing Stock", link)
}

// In particular the deadline worker must be able to release an expired
// offer without the permissions or identity of the original claimant.
func (cfg waitlistConfig) workflowProblem(td *ir.TypeDef, status *string) string {
	workflow, why := flowOf(td, status)
	if why != "" {
		return why
	}
	phases := []string{workflow.initial, cfg.Offered, cfg.Accepted, cfg.Released}
	for i, state := range phases {
		if len(workflow.states) != 4 || !workflow.has(state) || slices.Contains(phases[:i], state) {
			return "Workflow must have four distinct states for initial, offered, accepted and released"
		}
	}
	for _, pair := range [][2]string{
		{workflow.initial, cfg.Offered}, {workflow.initial, cfg.Released},
		{cfg.Offered, cfg.Accepted}, {cfg.Offered, cfg.Released},
	} {
		if !workflow.leads(pair[0], pair[1]) {
			return fmt.Sprintf("Workflow needs a transition from %q to %q", pair[0], pair[1])
		}
	}
	if len(workflow.transitions) != 4 {
		return "Workflow must have only the four waitlist transitions"
	}
	for _, use := range td.TableBehaviors() {
		if use.Name != workflowBehavior || use.UseID() != workflow.id {
			continue
		}
		var wf struct {
			Named       json.RawMessage
			Transitions []struct {
				To         string
				Permission string
				By         []string
			}
		}
		if json.Unmarshal(use.Config, &wf) != nil {
			return ""
		}
		if len(wf.Named) > 0 {
			return "Waitlist requires a Workflow without named states"
		}
		for _, edge := range wf.Transitions {
			if edge.To == cfg.Released && (edge.Permission != "" || len(edge.By) > 0) {
				return "Workflow release transitions must allow automatic expiry without permission or by"
			}
		}
	}
	return ""
}
