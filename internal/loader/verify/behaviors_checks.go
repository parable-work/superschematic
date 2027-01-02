package verify

import (
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// A tableUse carries the verification context for one semantic check.
// Lookup is by name only: the table still drives the order of diagnostics.
type tableUse struct {
	*behaviorChecks
	td   *ir.TypeDef
	ref  ir.BehaviorRef
	uses map[string]registry.Behavior
	reg  *registry.Registry
	r    *Result
}

var fieldChecks = map[string]func(tableUse){
	workflowBehavior:  func(c tableUse) { c.checkWorkflowConfig(c.td, c.ref, c.r) },
	reconcileBehavior: func(c tableUse) { checkReconcileConfig(c.td, c.ref, c.r) },
	numberingBehavior: func(c tableUse) { checkNumberingConfig(c.schema, c.td, c.ref, c.r) },
	orderedBehavior:   func(c tableUse) { c.checkOrderedConfig(c.td, c.ref, c.r) },
}

var implementedChecks = map[string]func(tableUse){
	"Waitlist": func(c tableUse) {
		if why := c.waitlistProblem(c.td, c.ref, c.uses); why != "" {
			c.r.errorf(c.td.Owner, "type %s: behavior Waitlist config: %s", c.td.Name, why)
		}
	},
	timersBehavior:        func(c tableUse) { checkTimersConfig(c.td, c.ref, c.r) },
	reactionsBehavior:     func(c tableUse) { c.checkReactionsConfig(c.td, c.ref, c.reg, c.r) },
	rollupsBehavior:       func(c tableUse) { c.checkRollupsConfig(c.td, c.ref, c.r) },
	dependenciesBehavior:  func(c tableUse) { checkDependenciesConfig(c.schema, c.td, c.ref, c.r) },
	blueprintBehavior:     func(c tableUse) { c.checkBlueprintConfig(c.td, c.ref, c.r) },
	treeBehavior:          func(c tableUse) { checkTreeConfig(c.schema, c.td, c.ref, c.r) },
	commentsBehavior:      func(c tableUse) { checkCommentsConfig(c.td, c.ref, c.r) },
	derivedBehavior:       func(c tableUse) { c.checkDerivedConfig(c.td, c.ref, c.r) },
	formulasBehavior:      func(c tableUse) { c.checkFormulasConfig(c.td, c.ref, c.r) },
	collaborativeBehavior: func(c tableUse) { checkCollaborativeConfig(c.schema, c.td, c.ref, c.r) },
	provenanceBehavior:    func(c tableUse) { c.checkProvenanceConfig(c.td, c.ref, c.r) },
	"Evidence":            func(c tableUse) { checkEvidenceConfig(c.schema, c.td, c.ref, c.r) },
	"ServiceClock":        func(c tableUse) { checkServiceClock(c.td, c.ref, c.r) },
	schedulesBehavior:     func(c tableUse) { checkSchedulesConfig(c.schema, c.td, c.ref, c.uses, c.r) },
	recurrenceBehavior:    func(c tableUse) { checkRecurrenceConfig(c.schema, c.td, c.ref, c.uses, c.r) },
	constantsBehavior:     func(c tableUse) { c.checkConstantsConfig(c.td, c.ref, c.uses, c.r) },
	stateRulesBehavior:    func(c tableUse) { c.checkStateRulesConfig(c.td, c.ref, c.uses, c.r) },
	approvalsBehavior:     func(c tableUse) { c.checkApprovalsConfig(c.td, c.ref, c.uses, c.r) },
	leaseBehavior:         func(c tableUse) { c.checkLeaseConfig(c.td, c.ref, c.uses, c.r) },
	retriesBehavior:       func(c tableUse) { c.checkRetriesConfig(c.td, c.ref, c.uses, c.r) },
	presenceBehavior:      func(c tableUse) { c.checkPresenceConfig(c.td, c.ref, c.uses, c.r) },
	budgetBehavior:        func(c tableUse) { c.checkBudgetConfig(c.td, c.ref, c.uses, c.r) },
	seatsBehavior:         func(c tableUse) { c.checkSeatsConfig(c.td, c.ref, c.uses, c.r) },
	poolBehavior:          func(c tableUse) { c.checkPoolConfig(c.td, c.ref, c.uses, c.r) },
	"Checklist":           func(c tableUse) { c.checkChecklistConfig(c.td, c.ref, c.uses, c.r) },
}

var afterTableChecks = map[string]func(tableUse){
	holdsBehavior:    func(c tableUse) { checkHoldsConfig(c.schema, c.td, c.ref, c.reg, c.r) },
	paymentsBehavior: func(c tableUse) { checkPaymentsConfig(c.schema, c.td, c.ref, c.r) },
}
