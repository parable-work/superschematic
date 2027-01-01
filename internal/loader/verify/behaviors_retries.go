package verify

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/behaviorconfig"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// limitsTypes are the scalars Retries' limitsField may be of, an object
// field (D104): the core's superschematic_rules_behaviors::retries::LIMITS_TYPES,
// which TestLimitsTypesAreTheCores holds them to. A @jsonField class of the
// row's caps is the other type it may have (#1260, capsProblem).
var limitsTypes = []string{"Generic.JSON"}

// capTypes are the types of a cap in a limitsField's class (#1260).
var capTypes = []string{"Generic.Int64", "number"}

// totalCap is the member of a limitsField's value that caps every class's
// failures together, beside one for each capped class.
const totalCap = "totalAttempts"

// retriesClass is one class of a Retries config as the build reads it: a
// capped class's backoff, or nothing for "terminal".
type retriesClass struct {
	Backoff *struct {
		FirstMs int64 `json:"firstMs"`
		MaxMs   int64 `json:"maxMs"`
	} `json:"backoff"`
}

// checkRetriesConfig holds the config of a Retries use a table implements
// to the table (D104), in the core's words where the core sees the problem
// (superschematic_rules_behaviors::retries): limitsField an own object
// field, a class of the row's caps held to the config's (capsProblem);
// resultField an own field; the Workflow its states are of, the one
// its status names or the table's one, with exhaustedState and from its
// states, from leading to exhaustedState; keyField an own scalar field;
// each backoff's maxMs at least its firstMs; retryInto's states and then's
// move held to the Workflow; something waiting for each wait (a backoff for
// then, a backoff or a window for retryInto, a retryInto, a then or Lease
// for a backoff, a retryInto or Lease for a window). What only the IR shows
// is the build's: a limitsField, resultField or keyField a behavior owns, a
// relation by its name, an audit field, a list or a map (for limitsField and
// keyField) and a field encrypted at rest. Each problem is `type <T>:
// behavior Retries config: <reason>`, and like the core it reports the
// first, in the core's order (classes in the canonical config's). A config
// the configSchema refuses is reported by checkTypeBehaviors and left alone
// here.
func (checks *behaviorChecks) checkRetriesConfig(td *ir.TypeDef, ref ir.BehaviorRef, uses map[string]registry.Behavior, r *Result) {
	config, read := behaviorconfig.Read[behaviorconfig.Retries](ref)
	if len(ref.Config) == 0 || !read {
		return
	}
	fail := func(format string, args ...any) {
		r.errorf(td.Owner, "type %s: behavior %s config: %s", td.Name, ref.Name, fmt.Sprintf(format, args...))
	}
	fields := checks.tableFieldsOf(td, uses)
	if config.LimitsField != nil {
		rule := fieldRule{at: "limitsField", member: "limitsField", names: "the table's own field", holds: "one object of caps",
			types: func(t string) bool {
				return slices.Contains(limitsTypes, t) || sqlutil.IsJSONFieldType(checks.schema, t)
			}, wrong: "is not an object field"}
		why := fieldProblem(fields, rule, *config.LimitsField)
		if why == "" {
			why = capsProblem(checks.schema, td, *config.LimitsField, config.Classes)
		}
		if why != "" {
			fail("%s", why)
			return
		}
	}
	if config.ResultField != nil {
		name := *config.ResultField
		class, owner, _, fd := fields.classify(name, false)
		switch class {
		case fieldOwned:
			fail("resultField %q is a field %s owns: resultField names the table's own field", name, owner)
			return
		case fieldRelation:
			fail("resultField %q is a relation: name the field that holds its key, %sId", name, name)
			return
		case fieldAudit:
			fail("resultField %q is an audit field the writes stamp: resultField names the table's own field", name)
			return
		case fieldMissing:
			fail("resultField %q is not a field of %s (its fields: %s)", name, td.Name, fields.names())
			return
		}
		if fd != nil && fd.EncryptedAtRest {
			fail("resultField %q is encrypted at rest: the core reads no value of it", name)
			return
		}
	}
	workflow, why := flowOf(td, config.Status)
	if why != "" {
		fail("%s", why)
		return
	}
	states := strings.Join(workflow.states, ", ")
	to := config.ExhaustedState
	if !workflow.has(to) {
		fail("exhaustedState %q is not a state of the type's Workflow (%s)", to, states)
		return
	}
	for _, from := range config.From {
		switch {
		case !workflow.has(from):
			fail("from names %q, which is not a state of the type's Workflow (%s)", from, states)
			return
		case from == to:
			fail("from names exhaustedState %q, which exhaustion cannot move the status from", to)
			return
		case workflow.states != nil && !workflow.leads(from, to):
			fail("from: no transition of the type's Workflow leads from %q to %q", from, to)
			return
		}
	}
	if config.KeyField != nil {
		rule := fieldRule{at: "keyField", member: "keyField", names: "the table's own field", holds: "one scalar",
			types: func(t string) bool { return t != "Generic.JSON" }, wrong: "is a Generic.JSON field"}
		if why := fieldProblem(fields, rule, *config.KeyField); why != "" {
			if strings.HasSuffix(why, "is a Generic.JSON field of "+td.Name) {
				why += ": the value that keys the counts is one scalar"
			}
			fail("%s", why)
			return
		}
	}
	var backoff string
	for _, name := range slices.Sorted(maps.Keys(config.Classes)) {
		var class retriesClass
		if json.Unmarshal(config.Classes[name], &class) != nil || class.Backoff == nil {
			continue
		}
		if class.Backoff.MaxMs < class.Backoff.FirstMs {
			fail("classes.%s.backoff: maxMs (%d) is shorter than firstMs (%d)", name, class.Backoff.MaxMs, class.Backoff.FirstMs)
			return
		}
		if backoff == "" {
			backoff = name
		}
	}
	for _, state := range config.RetryInto {
		if !workflow.has(state) {
			fail("retryInto names %q, which is not a state of the type's Workflow (%s)", state, states)
			return
		}
		if state == to {
			fail("retryInto names exhaustedState %q, which an exhausted row moves to and stays in", state)
			return
		}
	}
	if config.Then != nil {
		if why := moveProblem(workflow, "then", *config.Then); why != "" {
			fail("%s", why)
			return
		}
	}
	window := config.Window != nil
	leased := implementsLease(td)
	switch {
	case config.Then != nil && backoff == "":
		fail("then moves the row when its backoff ends, and no class sets a backoff")
		return
	case len(config.RetryInto) > 0 && backoff == "" && !window:
		fail("retryInto names the states an attempt starts in, which wait for a backoff or the window, and the config sets neither")
		return
	case backoff != "" && len(config.RetryInto) == 0 && config.Then == nil && !leased:
		fail("classes.%s.backoff sets when the row runs again (retryAt), which a move into retryInto, then and Lease's acquire wait for: the config names no retryInto and no then, and the type has no Lease", backoff)
		return
	case window && len(config.RetryInto) == 0 && !leased:
		fail("window caps the attempts that start, a move into retryInto or Lease's acquire: the config names no retryInto, and the type has no Lease")
		return
	}
}

// capsProblem is why the class a limitsField holds cannot say a row's caps,
// or "" (#1260): each of its fields is totalAttempts or a capped class of
// the config, and a whole number, so a misspelled cap is refused where the
// core would read past it. A field of Generic.JSON has no class to hold.
func capsProblem(schema *ir.Schema, td *ir.TypeDef, name string, classes map[string]json.RawMessage) string {
	fd := sqlutil.FieldNamed(td, name)
	if fd == nil || !sqlutil.IsJSONFieldType(schema, fd.TypeRef.Name) {
		return ""
	}
	caps := schema.Types[fd.TypeRef.Name]
	at := fmt.Sprintf("limitsField %q holds %s", name, caps.Name)
	known := []string{totalCap}
	for _, class := range slices.Sorted(maps.Keys(classes)) {
		if !isTerminalClass(classes[class]) {
			known = append(known, class)
		}
	}
	if len(caps.Fields) == 0 {
		return fmt.Sprintf("%s, which has no fields: it gives the row's own caps (%s)", at, strings.Join(known, ", "))
	}
	for _, f := range caps.Fields {
		member := codegen.JSONKey(f)
		switch _, class := classes[member]; {
		case class && !slices.Contains(known, member):
			return fmt.Sprintf("%s, whose field %q names a terminal class, which takes no cap", at, member)
		case !slices.Contains(known, member):
			return fmt.Sprintf("%s, whose field %q is no cap of the config (its caps: %s)", at, member, strings.Join(known, ", "))
		case f.TypeRef.IsArray || f.TypeRef.IsMap || !slices.Contains(capTypes, f.TypeRef.Name):
			return fmt.Sprintf("%s, whose field %q is not a whole number: a cap is a %s", at, member, strings.Join(capTypes, " or a "))
		}
	}
	return ""
}

// isTerminalClass reports whether a class of a Retries config is "terminal",
// whose first failure exhausts the row.
func isTerminalClass(class json.RawMessage) bool {
	var text string
	return json.Unmarshal(class, &text) == nil
}
