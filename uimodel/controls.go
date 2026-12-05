package uimodel

import (
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// Control is the control a form gives a single value. Its names are the
// HTML input types where one fits.
type Control string

const (
	// ControlText is a one-line text input.
	ControlText Control = "text"
	// ControlLongText is text of several lines, a textarea: from a
	// maxLength of LongText or more, or a multiline hint.
	ControlLongText Control = "longtext"
	ControlEmail    Control = "email"
	ControlURL      Control = "url"
	ControlTel      Control = "tel"
	ControlNumber   Control = "number"
	// ControlCheckbox is a boolean's. A checkbox is sent only when
	// checked, so it is never required.
	ControlCheckbox Control = "checkbox"
	// ControlSelect is an enum's, one of its members.
	ControlSelect Control = "select"
	// ControlPassword is a secret's.
	ControlPassword Control = "password"
	ControlDate     Control = "date"
	ControlTime     Control = "time"
	// ControlDateTime is a date-time's, read as UTC.
	ControlDateTime Control = "datetime-local"
	// ControlJSON is a textarea of the value's JSON text, for a value no
	// other control holds.
	ControlJSON Control = "textarea"
)

// Read is how a form reads a control's text as the value's JSON.
type Read string

const (
	ReadText    Read = "text"
	ReadInteger Read = "integer"
	ReadNumber  Read = "number"
	ReadBoolean Read = "boolean"
	// ReadDateTime reads a datetime-local control's text, which has no
	// zone, as UTC.
	ReadDateTime Read = "date_time"
	// ReadJSONText parses the control's text as JSON.
	ReadJSONText Read = "json_text"
	// ReadMinorAmount reads an amount whose currency is a field as digits
	// alone, its minor units (D44, amended).
	ReadMinorAmount Read = "minor_amount"
	// ReadMoney reads an amount in a literal currency, written as a decimal,
	// as the currency's minor units (D44, amended): the field's Currency,
	// and Signed when its bounds take a negative amount.
	ReadMoney Read = "money"
)

// LongText is the maxLength from which a text field or argument is long
// text, a textarea rather than a one-line input: a reason or a review's
// body (500, 5000), not a name or a title (120, 200, 255). A field's
// multiline hint overrides it either way; an argument, which has no
// display, keeps it.
const LongText = 500

// MaxRows is the most rows a form holds of a list without a listMax, or
// with one above it.
const MaxRows = 1000

// Rules are the bounds a control states itself, as its HTML attributes
// would; the form's parse still checks every rule.
type Rules struct {
	MinLength *int
	MaxLength *int
	// Pattern is the field's pattern rule when a browser reads it as the
	// server does (HTMLPattern), on a text or a password input; empty
	// otherwise.
	Pattern string
	// Step is a number input's: "1" for an integer, "any" for a number.
	Step string
	Min  *float64
	Max  *float64
	// Placeholder is the field's, on a control that shows one.
	Placeholder string
}

// ValueControl is the control a field of one value gets, by its type, its
// rules and its multiline hint.
type ValueControl struct {
	Control Control
	Read    Read
	Rules   Rules
	// Choosable reports whether the app's choices for the field turn the
	// control into a select.
	Choosable bool
	// LabelSuffix is what the field's label says of how the control reads
	// it: " (UTC)" for a date-time.
	LabelSuffix string
}

// ValueControlOf is the control of a single value of field's type: text,
// long text, an email, URL or phone number input, a password for a
// secret, a date, a time or a date-time input, a number, or a checkbox.
// It is false for a type no control holds but JSON text: an object, an
// enum, a union, any JSON value.
func (s Schemas) ValueControlOf(field *ir.FieldDef) (ValueControl, bool) {
	ref := field.TypeRef
	scalar := s.Scalar(ref.Name)
	var c ValueControl
	switch s.Leaf(ref.Name) {
	case LeafString:
		c.Read = ReadText
		c.Control = TextControl(scalar)
		switch {
		case field.Secret:
			c.Control = ControlPassword
		case TemporalControl(scalar) != "":
			// A date or a time input takes no length or pattern.
			c.Control = TemporalControl(scalar)
			if c.Control == ControlDateTime {
				c.Read, c.LabelSuffix = ReadDateTime, " (UTC)"
			}
			return c, true
		}
		minLength, maxLength := field.ValidateMinLength, field.ValidateMaxLength
		if scalar != nil {
			minLength = orInt(minLength, scalar.MinLength)
			maxLength = orInt(maxLength, scalar.MaxLength)
		}
		c.Rules.MinLength, c.Rules.MaxLength = minLength, maxLength
		// Long text is a textarea, which takes the lengths but no pattern:
		// its pattern is checked when the form is parsed. A field's
		// multiline hint says so either way, whatever its maxLength (D48,
		// amended); without one, a maxLength of LongText makes text long.
		long := maxLength != nil && *maxLength >= LongText
		if multiline := Multiline(field); multiline != nil {
			long = *multiline
		}
		if c.Control == ControlText && long {
			c.Control = ControlLongText
		}
		pattern := field.ValidatePattern
		if pattern == "" && scalar != nil {
			pattern = scalar.Pattern
		}
		// An email or URL input checks its own syntax; the scalar's pattern
		// is checked when the form is parsed.
		if html, ok := HTMLPattern(pattern); ok && (c.Control == ControlText || c.Control == ControlPassword) {
			c.Rules.Pattern = html
		}
	case LeafInteger, LeafNumber:
		c.Control, c.Read, c.Rules.Step = ControlNumber, ReadNumber, "any"
		if s.Leaf(ref.Name) == LeafInteger {
			c.Read, c.Rules.Step = ReadInteger, "1"
		}
		minimum, maximum := field.ValidateMin, field.ValidateMax
		if scalar != nil {
			minimum = orFloat(minimum, scalar.Minimum)
			maximum = orFloat(maximum, scalar.Maximum)
		}
		c.Rules.Min, c.Rules.Max = minimum, maximum
	case LeafBoolean:
		c.Control, c.Read = ControlCheckbox, ReadBoolean
		return c, true
	default:
		return ValueControl{}, false
	}
	switch c.Control {
	case ControlText, ControlLongText, ControlEmail, ControlURL, ControlTel, ControlNumber:
		c.Choosable = true
	}
	c.Rules.Placeholder = field.Placeholder
	return c, true
}

// ControlNoun names a control that is not text for the build log: an
// email input.
func ControlNoun(control Control) string {
	switch control {
	case ControlEmail:
		return "an email input"
	case ControlURL:
		return "a URL input"
	case ControlTel:
		return "a phone number input"
	case ControlDateTime:
		return "a date-time input"
	case ControlCheckbox:
		return "a checkbox"
	}
	return "a " + string(control) + " input"
}

// Multiline is a field's multiline hint, from its @display (D48,
// amended): true for several lines, false for one, nil for neither.
func Multiline(field *ir.FieldDef) *bool {
	if field.Display == nil {
		return nil
	}
	return field.Display.Multiline
}

// TextControl is the input type of a string scalar: email or url by its
// format, or else its name, tel for a phone number, text otherwise.
func TextControl(scalar *ir.ScalarDef) Control {
	if scalar == nil {
		return ControlText
	}
	switch strings.ToLower(scalar.Format) {
	case "email":
		return ControlEmail
	case "uri", "url":
		return ControlURL
	}
	name := scalar.Name
	if i := strings.LastIndex(name, "."); i >= 0 {
		name = name[i+1:]
	}
	switch strings.ToLower(name) {
	case "email":
		return ControlEmail
	case "url", "uri":
		return ControlURL
	case "phonenumber", "phone":
		return ControlTel
	}
	return ControlText
}

// TemporalControl is the input type of a date, a time or a date-time
// scalar, by its format or its name, or empty for any other scalar. A
// display component shows a value of the same scalars as a date, a time
// or a date-time.
func TemporalControl(scalar *ir.ScalarDef) Control {
	if scalar == nil {
		return ""
	}
	switch strings.ToLower(scalar.Format) {
	case "date":
		return ControlDate
	case "time":
		return ControlTime
	case "date-time":
		return ControlDateTime
	}
	switch scalar.Name {
	case "Temporal.Date":
		return ControlDate
	case "Temporal.Time":
		return ControlTime
	case ir.CanonicalDateTimeScalarName, ir.LegacyDateTimeScalarName:
		return ControlDateTime
	}
	return ""
}

// HTMLPattern is a pattern rule as the pattern attribute of an input, which
// a browser reads anchored and with the v flag, and ok only when the browser
// reads it as the server does: no group syntax, no escape the v flag
// refuses outside a class, and in a class no character the v flag reserves
// unescaped nor a `-` that is not a range. Any other pattern is checked
// only when the form is parsed.
func HTMLPattern(pattern string) (string, bool) {
	if pattern == "" || strings.Contains(pattern, "(?") {
		return "", false
	}
	const outsideEscapes = `dDwWsSbBntrfv0\/^$.*+?()[]{}|`
	const classEscapes = `dDwWsSntrfv\^$.*+?()[]{}|/-&!#%,:;<=>@` + "`~"
	inClass, classStart := false, false
	runes := []rune(pattern)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if r == '\\' {
			if i+1 >= len(runes) {
				return "", false
			}
			next := runes[i+1]
			allowed := outsideEscapes
			if inClass {
				allowed = classEscapes
			}
			if !strings.ContainsRune(allowed, next) {
				return "", false
			}
			i++
			classStart = false
			continue
		}
		if !inClass {
			if r == '[' {
				inClass, classStart = true, true
				if i+1 < len(runes) && runes[i+1] == '^' {
					i++
				}
			}
			continue
		}
		switch {
		case r == ']' && !classStart:
			inClass = false
			continue
		case strings.ContainsRune("()[{}/|", r):
			return "", false
		case r == '-':
			// A range needs a character on each side.
			if classStart || i+1 >= len(runes) || runes[i+1] == ']' {
				return "", false
			}
		case i+1 < len(runes) && runes[i+1] == r && strings.ContainsRune("&!#$%*+,.:;<=>?@^`~", r):
			return "", false
		}
		classStart = false
	}
	if inClass {
		return "", false
	}
	return pattern, true
}

func orInt(field *int, scalar int) *int {
	if field != nil || scalar <= 0 {
		return field
	}
	return &scalar
}

func orFloat(field *float64, scalar *int64) *float64 {
	if field != nil || scalar == nil {
		return field
	}
	value := float64(*scalar)
	return &value
}
