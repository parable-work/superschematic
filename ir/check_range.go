package ir

import (
	"math/big"
	"slices"
	"strconv"
)

// OneRange reports whether the check says what min and max of Validate say
// of one field, and nothing more: it reads that field alone, a number, and
// allows it from low to high, "" for no such end, and to have no value when
// nullable says that it may. It asks the check for its answer, so every way
// of writing the same rule is found. Kinds must name the field.
func (c *CheckDef) OneRange(nullable map[string]bool) (field, low, high string, alone bool) {
	reads := c.Reads()
	if len(reads) != 1 {
		return "", "", "", false
	}
	field = reads[0]
	kind := c.Kinds[field]
	if kind != CheckWhole && kind != CheckDecimal && kind != CheckFloat {
		return "", "", "", false
	}
	if nullable[field] && !c.Holds(func(string) (any, bool) { return nil, false }) {
		return "", "", "", false
	}
	numbers := c.numbersAround(kind == CheckWhole)
	first, last := -1, -1
	for i, number := range numbers {
		if !c.Holds(func(string) (any, bool) { return checkRational(number.at), true }) {
			continue
		}
		if first < 0 {
			first = i
		} else if last != i-1 {
			return "", "", "", false // Two ranges.
		}
		last = i
	}
	if first < 0 || first == 0 && last == len(numbers)-1 {
		return "", "", "", false // No number, or every one.
	}
	end := func(i int) (string, bool) {
		text := checkRational(numbers[i].at)
		// Validate holds a bound as a float64, and takes it with its end.
		float, err := strconv.ParseFloat(text, 64)
		return text, numbers[i].end && err == nil && strconv.FormatFloat(float, 'f', -1, 64) == text
	}
	alone = true
	if first > 0 {
		low, alone = end(first)
	}
	if last < len(numbers)-1 && alone {
		high, alone = end(last)
	}
	if !alone {
		return "", "", "", false
	}
	return field, low, high, true
}

// OnePart returns the members that the check allows when it says what in of
// Validate says of one field, and nothing more: it reads that field alone,
// one of an enum with these members, allows some of them, and allows it to
// have no value when nullable says that it may.
func (c *CheckDef) OnePart(nullable map[string]bool, members []string) (allowed []string, alone bool) {
	reads := c.Reads()
	if len(reads) != 1 || c.Kinds[reads[0]] != CheckText {
		return nil, false
	}
	if nullable[reads[0]] && !c.Holds(func(string) (any, bool) { return nil, false }) {
		return nil, false
	}
	for _, member := range members {
		if c.Holds(func(string) (any, bool) { return member, true }) {
			allowed = append(allowed, member)
		}
	}
	return allowed, len(allowed) > 0 && len(allowed) < len(members)
}

// checkNumberAt is a number that a check is asked about. end says that a
// range can end with it.
type checkNumberAt struct {
	at  *big.Rat
	end bool
}

// numbersAround returns, sorted, the numbers that the check compares with
// and one on each side of each: between two of them the answer never
// changes. Beside a whole number stands the next one, which ends a range as
// well.
func (c *CheckDef) numbersAround(whole bool) []checkNumberAt {
	var named []*big.Rat
	c.Tests(func(_ string, test *CheckTest) {
		literals := slices.Concat(test.In, test.NotIn)
		for _, operand := range test.Operands() {
			literals = append(literals, operand.Literal)
		}
		for _, literal := range literals {
			if number, ok := new(big.Rat).SetString(checkText(literal)); ok {
				named = append(named, number)
			}
		}
	})
	slices.SortFunc(named, (*big.Rat).Cmp)
	one, half := big.NewRat(1, 1), big.NewRat(1, 2)
	var numbers []checkNumberAt
	add := func(at *big.Rat, end bool) {
		if len(numbers) == 0 || numbers[len(numbers)-1].at.Cmp(at) < 0 {
			numbers = append(numbers, checkNumberAt{at, end})
		}
	}
	for i, number := range named {
		switch {
		case whole || i == 0:
			add(new(big.Rat).Sub(number, one), whole)
		default:
			middle := new(big.Rat).Add(named[i-1], number)
			add(middle.Mul(middle, half), false)
		}
		add(number, true)
		if whole || i == len(named)-1 {
			add(new(big.Rat).Add(number, one), whole)
		}
	}
	return numbers
}
