package apigen

import (
	"fmt"
	"regexp"
	"strconv"

	"github.com/parable-work/superschematic/internal/generator/goutil"
)

// textOf is a template value's text: a string, or the string a *string
// points to ("" for nil), as the template prints it.
func textOf(v any) string {
	switch v := v.(type) {
	case string:
		return v
	case *string:
		if v != nil {
			return *v
		}
	}
	return ""
}

// goQuote is a template value's text (textOf) as a Go string literal.
func goQuote(v any) string { return goutil.Quote(textOf(v)) }

// commentText is a template value's text (textOf) for the rest of one
// line of a // comment (goutil.CommentText).
func commentText(v any) string { return goutil.CommentText(textOf(v)) }

// goDecimal matches a decimal number as Go source writes it: an optional
// sign, digits with an optional fraction, and an optional exponent.
var goDecimal = regexp.MustCompile(`^[-+]?([0-9]+(\.[0-9]*)?|\.[0-9]+)([eE][-+]?[0-9]+)?$`)

// goDefaultLiteral is a query parameter's default, the schema's text, as
// the Go literal of its kind: "int", "float" or "bool". A default its kind
// does not read is refused rather than written into the route as code
// (#1223); a string default is written with %q instead.
func goDefaultLiteral(kind string, defaultValue *string) (string, error) {
	value := textOf(defaultValue)
	switch kind {
	case "int":
		if _, err := strconv.ParseInt(value, 10, 64); err == nil && goDecimal.MatchString(value) {
			return value, nil
		}
	case "float":
		if _, err := strconv.ParseFloat(value, 64); err == nil && goDecimal.MatchString(value) {
			return value, nil
		}
	case "bool":
		if value == "true" || value == "false" {
			return value, nil
		}
	default:
		return "", fmt.Errorf("apigen: no Go literal of kind %q", kind)
	}
	return "", fmt.Errorf("apigen: the query parameter default %q is no %s", value, kind)
}
