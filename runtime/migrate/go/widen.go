package migrate

import "fmt"

// The hazard classes the compiler writes on a step (D27, and raw-sql of
// D83): the names of internal/sqlmigrate's HazardClasses, which the runner
// mirrors as it mirrors the plan, since it does not import the compiler.
const (
	HazardDestructive   = "destructive"
	HazardBlocking      = "blocking"
	HazardCompat        = "compat"
	HazardDataDependent = "data-dependent"
	HazardCopyTable     = "copy-table"
	HazardAPIBreaking   = "api-breaking"
	HazardHistory       = "history"
	HazardRawSQL        = "raw-sql"
)

// WidenOnlyError is the refusal of a plan a widen-only run does not take:
// the plan's first step that is a contract step, or that carries a hazard
// of a class other than blocking, whatever phase was asked for. It is a
// refusal: errors.Is(err, ErrRefused) holds.
type WidenOnlyError struct {
	// Plan is the plan's hash.
	Plan string
	// Index and Subject name the step, and Phase is its phase.
	Index   int
	Subject string
	Phase   Phase
	// Hazard is the hazard the step is refused for. It is nil when the
	// step is refused for its phase.
	Hazard *Hazard
}

func (e *WidenOnlyError) Error() string {
	return fmt.Sprintf("widen-only refuses plan %s: step %d (%s) is %s; a widen-only run takes expand steps with no hazard but %s",
		e.Plan, e.Index, e.Subject, e.why(), HazardBlocking)
}

// why says what the step is refused for: its phase, or its hazard's class.
func (e *WidenOnlyError) why() string {
	switch {
	case e.Hazard == nil:
		return "a " + string(e.Phase) + " step"
	case e.Hazard.Class == "":
		return "an " + string(e.Phase) + " step that carries a hazard of no class"
	}
	return "an " + string(e.Phase) + " step that carries the hazard " + e.Hazard.Class
}

// Is reports that a WidenOnlyError is a refusal.
func (e *WidenOnlyError) Is(target error) bool { return target == ErrRefused }

// narrowing returns the first step of plan that a widen-only run refuses,
// as the error that names it, or nil when every step widens: an expand
// step whose hazards, when it has any, are all blocking. It reads the
// whole plan, not the steps of the phase asked for and not the steps
// still to run: it is a statement about the plan, so a plan with a
// contract step is refused when only its expand phase is asked for, which
// would leave a plan the run can never finish, and it is refused the same
// way when an earlier apply already ran some of its steps. A class the
// runner does not know is refused with the classes it does, so a plan of
// a newer compiler fails closed.
func narrowing(plan *Plan) *WidenOnlyError {
	for _, step := range plan.Steps {
		refused := &WidenOnlyError{Plan: plan.Hash, Index: step.Index, Subject: step.Subject, Phase: step.Phase}
		if step.Phase != Expand {
			return refused
		}
		for _, hazard := range step.Hazards {
			if hazard == nil {
				hazard = &Hazard{}
			}
			if hazard.Class != HazardBlocking {
				refused.Hazard = hazard
				return refused
			}
		}
	}
	return nil
}

// checkWidenOnly is the widen-only guard of Apply, made before any SQL
// runs. Without WidenOnly it refuses nothing, but AllowCompensatingReverse
// alone, which excepts from a policy that is not on. With it, a plan whose
// steps all widen passes, whatever phase is asked for. Any other plan is
// refused, unless AllowCompensatingReverse admits it as a planned reverse:
// a plan from an applied model, which a plan from an empty database is
// not.
func (r *Runner) checkWidenOnly(plan *Plan) error {
	if !r.WidenOnly {
		if r.AllowCompensatingReverse {
			return refusef("a compensating reverse is the exception to a widen-only run: AllowCompensatingReverse needs WidenOnly")
		}
		return nil
	}
	refused := narrowing(plan)
	switch {
	case refused == nil:
		return nil
	case !r.AllowCompensatingReverse:
		return refused
	case plan.From == "":
		return &compensatesNothing{refused}
	}
	r.logf("plan %s runs as a compensating reverse: step %d (%s) is %s, which a widen-only run refuses",
		plan.Hash, refused.Index, refused.Subject, refused.why())
	return nil
}

// compensatesNothing is the refusal of a plan from an empty database that
// AllowCompensatingReverse was asked to let through. It wraps the
// WidenOnlyError the plan is refused with.
type compensatesNothing struct{ refused *WidenOnlyError }

func (e *compensatesNothing) Error() string {
	return fmt.Sprintf("%v; the plan starts from an empty database, so it reverses nothing and is no compensating reverse", e.refused)
}

func (e *compensatesNothing) Unwrap() error { return e.refused }
