package verify

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/behaviorconfig"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// holdTypes are the IR types Lease's maxHoldField may have, an integer
// field (D104): the core's superschematic_rules_behaviors::lease::HOLD_TYPES,
// which TestHoldTypesAreTheCores holds them to.
var holdTypes = []string{"Generic.Int64"}

// leaseDefaultTTL is how long a lease lasts when the config gives no ttlMs,
// as the core and the engine default it.
const leaseDefaultTTL = 60000

// checkLeaseConfig holds the config of a Lease use a table implements to
// the table (D104), in the core's words where the core sees the problem
// (superschematic_rules_behaviors::lease): heartbeatMs at most half of
// ttlMs; maxHoldField an own integer field; the Workflow onExpiry and
// escalate move, the one its status names or the table's one, each move
// held to it; escalate given with maxExpiries; each exempt entry another
// behavior's operation the table lists; each exemptCallers entry another
// use of the table; and directOn and sweepMs, which a table's Lease does
// not take. What only the IR and the registry show is the build's: a
// maxHoldField a behavior owns, a relation by its name, an audit field, a
// list or a map and a field encrypted at rest, and an exemptCallers use
// whose behavior, or whose config, arms no deadline. Each problem is `type
// <T>: behavior Lease config: <reason>`, and like the core it reports the
// first, in the core's order. A config the configSchema refuses is
// reported by checkTypeBehaviors and left alone here.
func (checks *behaviorChecks) checkLeaseConfig(td *ir.TypeDef, ref ir.BehaviorRef, uses map[string]registry.Behavior, r *Result) {
	config, read := behaviorconfig.Read[behaviorconfig.Lease](ref)
	if len(ref.Config) == 0 || !read {
		return
	}
	if why := checks.leaseProblem(td, config.TTLMs, config.HeartbeatMs, config.MaxHoldField, config.Status, config.OnExpiry, config.Escalate,
		config.MaxExpiries, config.Exempt, config.ExemptCallers, config.DirectOn != nil, config.SweepMs != nil, uses); why != "" {
		r.errorf(td.Owner, "type %s: behavior %s config: %s", td.Name, ref.Name, why)
	}
}

// leaseProblem is the first problem of a table's Lease config, in the
// core's order, or "".
func (checks *behaviorChecks) leaseProblem(td *ir.TypeDef, ttlMs, heartbeatMs *json.Number, maxHoldField, status *string, onExpiry, escalate *statusMove,
	maxExpiries *json.Number, exempt, exemptCallers []string, directOn, sweepMs bool, uses map[string]registry.Behavior) string {
	var err error
	ttl := int64(leaseDefaultTTL)
	if ttlMs != nil {
		ttl, err = ttlMs.Int64()
		if err != nil {
			return ""
		}
	}
	heartbeat := ttl / 3
	if heartbeatMs != nil {
		heartbeat, err = heartbeatMs.Int64()
		if err != nil {
			return ""
		}
	}
	if heartbeat*2 > ttl {
		return fmt.Sprintf("heartbeatMs (%d) is more than half of ttlMs (%d): one late heartbeat would lose the lease", heartbeat, ttl)
	}
	if maxHoldField != nil {
		rule := fieldRule{at: "maxHoldField", member: "maxHoldField", names: "the table's own field", holds: "one integer",
			types: func(t string) bool { return slices.Contains(holdTypes, t) }, wrong: "is not an integer field"}
		if why := fieldProblem(checks.tableFieldsOf(td, uses), rule, *maxHoldField); why != "" {
			return why
		}
	}
	workflow, found, why := flowFor(td, status)
	if why != "" {
		return why
	}
	for _, move := range []struct {
		at   string
		rule *statusMove
	}{{"onExpiry", onExpiry}, {"escalate", escalate}} {
		if move.rule == nil {
			continue
		}
		if !found {
			return noWorkflow(move.at)
		}
		if why := moveProblem(workflow, move.at, *move.rule); why != "" {
			return why
		}
	}
	if escalate != nil && maxExpiries == nil {
		return "escalate applies at the expiry that reaches maxExpiries, which the config does not give"
	}
	var behaviors []string
	for _, use := range td.TableBehaviors() {
		if !slices.Contains(behaviors, use.Name) {
			behaviors = append(behaviors, use.Name)
		}
	}
	for _, entry := range exempt {
		behavior := entry
		if i := strings.LastIndex(entry, "."); i >= 0 {
			behavior = entry[:i]
		}
		if behavior == leaseBehavior {
			return fmt.Sprintf("exempt names %s: Lease's own operations check their callers themselves", entry)
		}
		if !slices.Contains(behaviors, behavior) {
			return fmt.Sprintf("exempt names %s, but the type does not list %s (it lists %s)", entry, behavior, strings.Join(behaviors, ", "))
		}
	}
	for _, caller := range exemptCallers {
		if why := exemptCallerProblem(td, caller, uses); why != "" {
			return why
		}
	}
	if directOn {
		return "directOn sends a directive when a link's target gains a revision or a release, which the core does not hear on a table: a release is a @versioned table's since Branches folded into @versioned (D103), and the core reads no version graph"
	}
	if sweepMs {
		return "sweepMs is how often a sweep found the lapsed leases: a table's lease expires at its own deadline, which the API's behavior worker runs when it falls due (D103), so a table's Lease takes no sweepMs"
	}
	return ""
}

// deadlineMembers are the behaviors whose use arms the deadline
// exemptCallers names it for only when its config holds a member, each with
// the member: Retries' retry moves the row by then, and Reconcile's stale
// falls due after staleAfterMs (#1260). registry.TableArmsDeadlines answers
// true for either without it, since the table keeps its deadline queue and
// a worker all the same.
var deadlineMembers = map[string]string{"Reconcile": "staleAfterMs", "Retries": "then"}

// exemptCallerProblem is why an exemptCallers entry, the id of a use whose
// own deadlines pass an active lease, is none of td's, or "": Lease itself,
// whose operations check their callers, and a use td lacks, in the core's
// words; and a use that arms no deadline, as the registry says of its
// behavior or its config shows (deadlineMembers), which the entry would say
// nothing of.
func exemptCallerProblem(td *ir.TypeDef, caller string, uses map[string]registry.Behavior) string {
	if caller == leaseBehavior {
		return "exemptCallers names Lease: Lease's own operations check their callers themselves"
	}
	var ids []string
	for _, use := range td.TableBehaviors() {
		if use.UseID() != caller {
			ids = append(ids, use.UseID())
			continue
		}
		if behavior, ok := uses[caller]; ok && !registry.TableArmsDeadlines(use.Name, behavior.ArmsDeadlines, use.Config) {
			return fmt.Sprintf("exemptCallers names %s, which arms no deadline: it lets through the calls a use's own deadline makes", caller)
		}
		if member := deadlineMembers[use.Name]; member != "" {
			var config map[string]json.RawMessage
			if json.Unmarshal(use.Config, &config) == nil && config[member] == nil {
				return fmt.Sprintf("exemptCallers names %s, which arms no deadline without %s: it lets through the calls a use's own deadline makes", caller, member)
			}
		}
		return ""
	}
	return fmt.Sprintf("exemptCallers names %s, which is not a use of %s (its uses: %s)", caller, td.Name, strings.Join(ids, ", "))
}
