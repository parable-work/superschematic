package canonical

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

var (
	integerPattern = regexp.MustCompile(`^-?(0|[1-9][0-9]*)$`)
	numberPattern  = regexp.MustCompile(`^(-?)(0|[1-9][0-9]*)(?:\.([0-9]+))?(?:[eE]([+-]?[0-9]+))?$`)
	decimalPattern = regexp.MustCompile(`^([+-]?)([0-9]+)(?:\.([0-9]+))?$`)
)

// integerRule keeps an integer's digits exactly, however wide: an optional
// minus and no leading zeros, with -0 written 0. A fraction or an exponent is
// refused.
func integerRule(value any) (string, error) {
	n, ok := value.(json.Number)
	if !ok || !integerPattern.MatchString(n.String()) {
		return "", fmt.Errorf("%s is not an integer", describe(value))
	}
	if n.String() == "-0" {
		return "0", nil
	}
	return n.String(), nil
}

// numberRule writes a number's exact decimal value in the layout
// ECMAScript's Number::toString uses: plain digits while the decimal point
// falls within 21 digits of the first and no more than 6 zeros follow it,
// else one digit, a fraction and an exponent with its sign (1e+21, 1.5e-7).
// For a value a double holds with its shortest digits, that is the text
// JSON.stringify and Go's encoding/json write. Trailing zeros go (1.50 is
// 1.5), and -0 is 0; the digits are never rounded.
func numberRule(value any) (string, error) {
	n, ok := value.(json.Number)
	if !ok {
		return "", fmt.Errorf("%s is not a number", describe(value))
	}
	m := numberPattern.FindStringSubmatch(n.String())
	if m == nil {
		return "", fmt.Errorf("%q is not a JSON number", n.String())
	}
	negative, whole, fraction, exponentText := m[1] == "-", m[2], m[3], m[4]
	exponent := int64(0)
	if exponentText != "" {
		e, err := strconv.ParseInt(exponentText, 10, 32)
		if err != nil {
			return "", fmt.Errorf("the exponent of %s is out of range", n.String())
		}
		exponent = e
	}
	// The value is 0.digits * 10^point.
	digits := whole + fraction
	point := int64(len(whole)) + exponent
	trimmed := strings.TrimLeft(digits, "0")
	point -= int64(len(digits) - len(trimmed))
	digits = strings.TrimRight(trimmed, "0")
	if digits == "" {
		return "0", nil
	}
	sign := ""
	if negative {
		sign = "-"
	}
	k := int64(len(digits))
	switch {
	case k <= point && point <= 21:
		return sign + digits + strings.Repeat("0", int(point-k)), nil
	case 0 < point && point <= 21:
		return sign + digits[:point] + "." + digits[point:], nil
	case -6 < point && point <= 0:
		return sign + "0." + strings.Repeat("0", int(-point)) + digits, nil
	}
	e := point - 1
	exponentSign := "+"
	if e < 0 {
		exponentSign = "-"
		e = -e
	}
	mantissa := digits[:1]
	if k > 1 {
		mantissa += "." + digits[1:]
	}
	return sign + mantissa + "e" + exponentSign + strconv.FormatInt(e, 10), nil
}

// maxDecimalExponent bounds the exponent of a number the decimal rule writes
// out: the digits a NUMERIC holds before its point, more than it holds after.
const maxDecimalExponent = 131072

// decimalRule writes an exact decimal in plain notation as a JSON string: an
// optional minus (never +, never -0), no leading zeros except a single 0, and
// no trailing fraction zeros. It reads a JSON string (the schema runtime's
// form) in plain notation, or a JSON number: to_jsonb of NUMERIC, which has no
// exponent, or the constant of an epoch step, which may have one (#1254).
func decimalRule(value any) (string, error) {
	var text string
	var m []string
	switch v := value.(type) {
	case string:
		text, m = v, decimalPattern.FindStringSubmatch(v)
	case json.Number:
		text, m = v.String(), numberPattern.FindStringSubmatch(v.String())
	default:
		return "", fmt.Errorf("%s is not a decimal", describe(value))
	}
	if m == nil {
		return "", fmt.Errorf("%q is not a decimal", text)
	}
	negative, whole, frac := m[1] == "-", m[2], m[3]
	if len(m) > 4 && m[4] != "" {
		e, err := strconv.ParseInt(m[4], 10, 32)
		if err != nil || e < -maxDecimalExponent || e > maxDecimalExponent {
			return "", fmt.Errorf("the exponent of %s is out of range", text)
		}
		whole, frac = movePoint(whole, frac, int(e))
	}
	whole = strings.TrimLeft(whole, "0")
	if whole == "" {
		whole = "0"
	}
	frac = strings.TrimRight(frac, "0")
	if whole == "0" && frac == "" {
		return `"0"`, nil
	}
	sign := ""
	if negative {
		sign = "-"
	}
	if frac == "" {
		return `"` + sign + whole + `"`, nil
	}
	return `"` + sign + whole + "." + frac + `"`, nil
}

// movePoint moves the point of whole.frac by places digits, to the right when
// places is positive, writing a 0 where the digits run out.
func movePoint(whole, frac string, places int) (string, string) {
	if places >= 0 {
		frac += strings.Repeat("0", max(0, places-len(frac)))
		return whole + frac[:places], frac[places:]
	}
	whole = strings.Repeat("0", max(0, -places-len(whole))) + whole
	return whole[:len(whole)+places], whole[len(whole)+places:] + frac
}

// vectorRule writes a vector of finite numbers in the schema runtime's JSON
// array form ([0.5,-1,2]), each element formatted by numberRule. It reads a
// JSON array of numbers or pgvector's text string ("[0.5,-1,2]").
func vectorRule(value any) (string, error) {
	var items []any
	switch v := value.(type) {
	case []any:
		items = v
	case string:
		decoded, err := decode(json.RawMessage(v))
		if err != nil {
			return "", fmt.Errorf("%q is not a vector", v)
		}
		list, ok := decoded.([]any)
		if !ok {
			return "", fmt.Errorf("%q is not a vector", v)
		}
		items = list
	default:
		return "", fmt.Errorf("%s is not a vector", describe(value))
	}
	var buf strings.Builder
	buf.WriteByte('[')
	for i, item := range items {
		if i > 0 {
			buf.WriteByte(',')
		}
		num, err := numberRule(item)
		if err != nil {
			return "", fmt.Errorf("element %d: %w", i, err)
		}
		buf.WriteString(num)
	}
	buf.WriteByte(']')
	return buf.String(), nil
}
