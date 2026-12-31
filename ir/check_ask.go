package ir

import (
	"maps"
	"slices"
)

// AsksAbout returns the fields about which a check does not say what an
// empty one means, sorted: one with no value decides whether a value of the
// type is allowed, and only through a comparison. "It ends after it starts"
// says nothing of what has not ended yet, and SQL, JavaScript and a person
// would each answer in their own way. So the build stops and asks: must the
// field have a value, or does the check not apply without one?
//
// It goes through every case a value can be to the check (checkCase), with
// each field that nullable names once with no value. In each it answers a
// comparison with such a field both ways, and reports the field when the
// check's answer changes. An isNull elsewhere in the check does not hide
// it. The result follows from the check alone, so no later version of the
// compiler asks about a check this one accepts.
//
// sure is false for a check with more cases than checkCaseLimit, which it
// does not go through.
func (c *CheckDef) AsksAbout(nullable map[string]bool) (fields []string, sure bool) {
	if c == nil || c.Require == nil || !c.Require.opens(nullable) {
		return nil, true
	}
	of, axes := c.cases(nullable)
	count := 1
	for _, axis := range axes {
		if count *= axis.places; count > checkCaseLimit {
			return nil, false
		}
	}
	found := map[string]bool{}
	for n := range count {
		for _, axis := range axes {
			axis.set(n % axis.places)
			n /= axis.places
		}
		c.askIn(of, found)
	}
	return slices.Sorted(maps.Keys(found)), true
}

// checkCaseLimit bounds the cases a check may have. One over six fields
// that may be empty, each compared with two numbers, has 46,656.
const checkCaseLimit = 1 << 18

// askIn adds the fields that a check asks about in one case.
func (c *CheckDef) askIn(of *checkCase, found map[string]bool) {
	judge := checkJudge{facts: of}
	if c.When != nil && !judge.condition(c.When) {
		return
	}
	open := judge.openComparisons(c.Require, nil)
	empties := map[string]bool{}
	for _, comparison := range open {
		for _, field := range comparison.empty {
			empties[field] = true
		}
	}
	names := slices.Sorted(maps.Keys(empties))
	groups := make([][]string, 0, len(names)+1)
	for _, name := range names {
		groups = append(groups, []string{name})
	}
	// Two empty fields may only decide together.
	if len(names) > 1 {
		groups = append(groups, names)
	}
	for _, group := range groups {
		if slices.ContainsFunc(group, func(name string) bool { return found[name] }) {
			continue
		}
		answers := map[bool]bool{}
		for _, truth := range []bool{true, false} {
			forced := judge
			forced.answer = func(operand *CheckOperand) (bool, bool) {
				for _, comparison := range open {
					if comparison.operand == operand {
						return truth, slices.ContainsFunc(comparison.empty, func(name string) bool { return slices.Contains(group, name) })
					}
				}
				return false, false
			}
			answers[truth] = forced.condition(c.Require)
		}
		if answers[true] != answers[false] {
			for _, name := range group {
				found[name] = true
			}
		}
	}
}

// openComparison is a comparison that an empty field answers where the
// author could have meant something else.
type openComparison struct {
	operand *CheckOperand
	empty   []string
}

// openComparisons collects the comparisons of a condition that have no
// value on one side and whose answer is a choice: an order with nothing,
// and two empty fields that are, or are not, the same. That an empty field
// is not a certain value, and is another one than a field that has a value,
// is no choice.
func (j checkJudge) openComparisons(c *CheckCondition, open []openComparison) []openComparison {
	for _, name := range c.CheckFieldNames() {
		for _, comparison := range c.Fields[name].Comparisons() {
			left, right, other := j.facts.has(name), true, comparison.Operand.Field
			if other != "" {
				right = j.facts.has(other)
			}
			if (!comparison.ordered() || left && right) && (other == "" || left || right) {
				continue
			}
			var empty []string
			if !left {
				empty = append(empty, name)
			}
			if !right {
				empty = append(empty, other)
			}
			open = append(open, openComparison{comparison.Operand, empty})
		}
	}
	for _, part := range slices.Concat(c.AllOf, c.AnyOf) {
		open = j.openComparisons(part, open)
	}
	return open
}

// opens reports whether a comparison of the condition can be open at all.
func (c *CheckCondition) opens(nullable map[string]bool) bool {
	for name, test := range c.Fields {
		for _, comparison := range test.Comparisons() {
			other := comparison.Operand.Field
			if nullable[name] && nullable[other] || comparison.ordered() && (nullable[name] || nullable[other]) {
				return true
			}
		}
	}
	return slices.ContainsFunc(slices.Concat(c.AllOf, c.AnyOf), func(part *CheckCondition) bool { return part.opens(nullable) })
}

func (c CheckComparison) ordered() bool { return c.Word != "eq" && c.Word != "ne" }

// checkCase is what one value is to a check: which of its fields are empty,
// where each value stands among the literals the check compares it with,
// and how the two fields of each comparison stand to one another. The check
// gives two values of one case the same answer.
type checkCase struct {
	literals map[string][]any
	kinds    map[string]CheckKind
	// place is a field's place: checkEmptyPlace for no value. A value of a
	// kind with an order stands at 2i+1 when it is literal i, and at 2i
	// just below it. One of another kind stands at i when it is literal i,
	// and behind them all when it is none.
	place map[string]int
	// pair is how the first field, by name, stands to the second.
	pair map[[2]string]int
}

const checkEmptyPlace = -1

func (c *checkCase) has(field string) bool { return c.place[field] != checkEmptyPlace }

func (c *checkCase) toLiteral(field string, literal any) int {
	at := slices.IndexFunc(c.literals[field], func(one any) bool { return compareCheckValues(c.kinds[field], one, literal) == 0 })
	if c.kinds[field].Ordered() {
		at = 2*at + 1
	}
	return c.place[field] - at
}

func (c *checkCase) toField(field, other string) int {
	if field < other {
		return c.pair[[2]string{field, other}]
	}
	return -c.pair[[2]string{other, field}]
}

// checkAxis is one thing in which cases differ, and its places.
type checkAxis struct {
	places int
	set    func(place int)
}

// cases returns a case of the check and the axes that make every one of it.
func (c *CheckDef) cases(nullable map[string]bool) (*checkCase, []checkAxis) {
	of := &checkCase{literals: map[string][]any{}, kinds: c.Kinds, place: map[string]int{}, pair: map[[2]string]int{}}
	var axes []checkAxis
	c.Tests(func(name string, test *CheckTest) {
		literals := slices.Concat(test.In, test.NotIn)
		for _, comparison := range test.Comparisons() {
			other := comparison.Operand.Field
			if other == "" {
				literals = append(literals, comparison.Operand.Literal)
				continue
			}
			pair := [2]string{min(name, other), max(name, other)}
			if _, known := of.pair[pair]; known {
				continue
			}
			of.pair[pair] = 0
			places := 2
			if c.Kinds[name].Ordered() {
				places = 3
			}
			axes = append(axes, checkAxis{places, func(place int) { of.pair[pair] = place - places + 2 }})
		}
		for _, literal := range literals {
			if !slices.ContainsFunc(of.literals[name], func(one any) bool { return compareCheckValues(c.Kinds[name], one, literal) == 0 }) {
				of.literals[name] = append(of.literals[name], literal)
			}
		}
	})
	for _, name := range c.Reads() {
		places := len(of.literals[name]) + 1
		if c.Kinds[name].Ordered() {
			slices.SortFunc(of.literals[name], func(a, b any) int { return compareCheckValues(c.Kinds[name], a, b) })
			places = 2*len(of.literals[name]) + 1
		} else if c.Kinds[name] == CheckBool && places > 2 {
			places = 2 // There is no third value.
		}
		first := 0
		if nullable[name] {
			places, first = places+1, checkEmptyPlace
		}
		axes = append(axes, checkAxis{places, func(place int) { of.place[name] = place + first }})
	}
	return of, axes
}
