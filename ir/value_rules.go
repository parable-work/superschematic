package ir

import "strings"

// ValueRules are the Validate<T, C> rules a field or an argument declares on
// its own value (D12, amended; D84): min and max bound a number, minLength and
// maxLength a text's length in code points, pattern is a regular expression
// a text matches, listMin and listMax bound a list's item count (the outer
// list of T[][]), precision and scale bound a Generic.Decimal's digits, and
// dimensions bounds an Embedding.Vector's length. The length, pattern, range,
// digit and dimension rules apply to a single value and to every element of a
// list. in names the members of its enum that one value may hold.
//
// FieldDef and ArgumentDef embed it, so its keys sit flat beside theirs in
// the IR's JSON and YAML; the generators' parameter models embed it too, so
// the rules and what is derived from them are written once.
type ValueRules struct {
	// ValidateMin is the minimum numeric value allowed (@validateMin). Nil
	// means no minimum.
	ValidateMin *float64 `json:"validateMin,omitempty" yaml:"validateMin,omitempty"`

	// ValidateMax is the maximum numeric value allowed (@validateMax). Nil
	// means no maximum.
	ValidateMax *float64 `json:"validateMax,omitempty" yaml:"validateMax,omitempty"`

	// ValidateMinLength is the minimum character length for string-like
	// values (@validateMinLength). Nil means no minimum.
	ValidateMinLength *int `json:"validateMinLength,omitempty" yaml:"validateMinLength,omitempty"`

	// ValidateMaxLength is the maximum character length for string-like
	// values (@validateMaxLength). Nil means no maximum.
	ValidateMaxLength *int `json:"validateMaxLength,omitempty" yaml:"validateMaxLength,omitempty"`

	// ValidateListMin is the minimum list cardinality (item count)
	// (@validateListMin). Nil means no minimum.
	ValidateListMin *int `json:"validateListMin,omitempty" yaml:"validateListMin,omitempty"`

	// ValidateListMax is the maximum list cardinality (item count)
	// (@validateListMax). Nil means no maximum.
	ValidateListMax *int `json:"validateListMax,omitempty" yaml:"validateListMax,omitempty"`

	// ValidatePattern is the regex pattern a text value matches
	// (@validatePattern). Empty string means no pattern.
	ValidatePattern string `json:"validatePattern,omitempty" yaml:"validatePattern,omitempty"`

	// ValidatePrecision and ValidateScale bound a Generic.Decimal value
	// (Validate<Generic.Decimal, { precision, scale }>, D84): its value has at
	// most ValidateScale digits after the point and at most precision minus
	// scale before it, and a DB column of it is NUMERIC(p,s). The scale is 0
	// unless set, and needs a precision. Nil means unbounded.
	ValidatePrecision *int `json:"validatePrecision,omitempty" yaml:"validatePrecision,omitempty"`
	ValidateScale     *int `json:"validateScale,omitempty" yaml:"validateScale,omitempty"`

	// ValidateDimensions is the length of every value of an Embedding.Vector
	// (Validate<Embedding.Vector, { dimensions }>, D84), and a DB column of it
	// is vector(n). Nil means any length.
	ValidateDimensions *int `json:"validateDimensions,omitempty" yaml:"validateDimensions,omitempty"`

	// ValidateIn are the members of the value's enum that it may hold, by
	// their serialized values, in the order the author lists them
	// (Validate<Kind, { in: [Kind.Album, Kind.Photo] }>). The generated types
	// stay the whole enum. Nil means any member.
	ValidateIn []string `json:"validateIn,omitempty" yaml:"validateIn,omitempty" jsonschema:"minItems=1,uniqueItems=true"`
}

// Any reports whether any of the rules is set.
func (r ValueRules) Any() bool {
	return r.HasRange() || r.HasText() || r.HasList() || r.HasDecimal() || r.HasDimensions() || r.HasIn()
}

// HasRange reports whether min or max bounds a number.
func (r ValueRules) HasRange() bool {
	return r.ValidateMin != nil || r.ValidateMax != nil
}

// HasText reports whether a length or pattern rule checks a text.
func (r ValueRules) HasText() bool {
	return r.ValidateMinLength != nil || r.ValidateMaxLength != nil || r.ValidatePattern != ""
}

// HasLength reports whether minLength or maxLength bounds a text.
func (r ValueRules) HasLength() bool {
	return r.ValidateMinLength != nil || r.ValidateMaxLength != nil
}

// HasList reports whether listMin or listMax bounds a list.
func (r ValueRules) HasList() bool {
	return r.ValidateListMin != nil || r.ValidateListMax != nil
}

// HasDecimal reports whether precision or scale bounds a Generic.Decimal.
func (r ValueRules) HasDecimal() bool {
	return r.ValidatePrecision != nil || r.ValidateScale != nil
}

// HasDimensions reports whether dimensions bounds an Embedding.Vector.
func (r ValueRules) HasDimensions() bool {
	return r.ValidateDimensions != nil
}

// HasIn reports whether in names a part of an enum.
func (r ValueRules) HasIn() bool {
	return r.ValidateIn != nil
}

// InMessage says which members in allows, as every validator does.
func (r ValueRules) InMessage() string {
	return "must be one of: " + strings.Join(r.ValidateIn, ", ")
}

// DecimalScale is the scale of a value with a precision: its ValidateScale,
// or 0, as NUMERIC(p) means NUMERIC(p,0).
func (r ValueRules) DecimalScale() int {
	if r.ValidateScale != nil {
		return *r.ValidateScale
	}
	return 0
}

// DecimalIntegerDigits is the maximum number of digits before the decimal
// point (precision minus scale), or 0 when ValidatePrecision is nil.
func (r ValueRules) DecimalIntegerDigits() int {
	if r.ValidatePrecision == nil {
		return 0
	}
	return *r.ValidatePrecision - r.DecimalScale()
}

// HasValue reports whether a rule checks a single value, or each element
// of a list: a range, length, pattern, decimal-digit or dimension rule, or
// the members in allows.
func (r ValueRules) HasValue() bool {
	return r.HasRange() || r.HasText() || r.HasDecimal() || r.HasDimensions() || r.HasIn()
}

// Element is the rules an element of a list takes: the value rules, without
// the list bounds, which bound the list itself.
func (r ValueRules) Element() ValueRules {
	r.ValidateListMin, r.ValidateListMax = nil, nil
	return r
}

// Names names the rules that are set, in the order Validate's config lists
// them: min, max, minLength, maxLength, listMin, listMax, pattern,
// precision, scale, dimensions, in.
func (r ValueRules) Names() []string {
	var names []string
	for _, rule := range []struct {
		name string
		set  bool
	}{
		{"min", r.ValidateMin != nil},
		{"max", r.ValidateMax != nil},
		{"minLength", r.ValidateMinLength != nil},
		{"maxLength", r.ValidateMaxLength != nil},
		{"listMin", r.ValidateListMin != nil},
		{"listMax", r.ValidateListMax != nil},
		{"pattern", r.ValidatePattern != ""},
		{"precision", r.ValidatePrecision != nil},
		{"scale", r.ValidateScale != nil},
		{"dimensions", r.ValidateDimensions != nil},
		{"in", r.HasIn()},
	} {
		if rule.set {
			names = append(names, rule.name)
		}
	}
	return names
}
