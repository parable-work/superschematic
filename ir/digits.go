package ir

import "fmt"

// The scalars Validate's digit and length rules bound (D84): a decimal's
// precision and scale, and a vector's dimensions.
const (
	DecimalScalarName = "Generic.Decimal"
	VectorScalarName  = "Embedding.Vector"
)

// The bounds the rules may take: Postgres's NUMERIC holds at most 1000
// digits, and pgvector's vector type at most 16000 dimensions.
const (
	MaxDecimalPrecision = 1000
	MaxVectorDimensions = 16000
)

// validateDigitRules checks Validate's precision, scale and dimensions on a
// field (D84).
func validateDigitRules(owner string, f *FieldDef) []error {
	return validateDigitRulesOn(owner+"."+f.Name, f.TypeRef, f.ValueRules)
}

// validateArgDigitRules checks Validate's precision, scale and dimensions on
// an argument (D84).
func validateArgDigitRules(where string, arg *ArgumentDef) []error {
	return validateDigitRulesOn(where, arg.TypeRef, arg.ValueRules)
}

// validateDigitRulesOn checks Validate's precision, scale and dimensions on a
// field or argument (D84): precision and scale on a Generic.Decimal alone,
// dimensions on an Embedding.Vector alone, each a whole number in range, a
// scale with a precision no smaller than it, and neither on a map or a list of
// lists.
func validateDigitRulesOn(where string, ref TypeRef, rules ValueRules) []error {
	if rules.ValidatePrecision == nil && rules.ValidateScale == nil && rules.ValidateDimensions == nil {
		return nil
	}
	var errs []error
	if ref.IsMap || ref.IsArrayOfArrays {
		errs = append(errs, fmt.Errorf("%s: Validate's precision, scale and dimensions bound a single value or a list of them, not a map or a list of lists; support follows", where))
	}
	if rules.ValidatePrecision != nil || rules.ValidateScale != nil {
		switch {
		case ref.Name != DecimalScalarName:
			errs = append(errs, fmt.Errorf("%s: Validate's precision and scale bound a %s, not %s; declare it Validate<Generic.Decimal, { precision, scale }>", where, DecimalScalarName, ref.Name))
		case rules.ValidatePrecision == nil:
			errs = append(errs, fmt.Errorf("%s: Validate's scale needs a precision, the digits in all: Validate<Generic.Decimal, { precision: 12, scale: %d }>", where, *rules.ValidateScale))
		case *rules.ValidatePrecision < 1 || *rules.ValidatePrecision > MaxDecimalPrecision:
			errs = append(errs, fmt.Errorf("%s: Validate's precision is %d; it must be from 1 to %d", where, *rules.ValidatePrecision, MaxDecimalPrecision))
		case rules.ValidateScale != nil && *rules.ValidateScale < 0:
			errs = append(errs, fmt.Errorf("%s: Validate's scale is %d; it must be 0 or more", where, *rules.ValidateScale))
		case rules.ValidateScale != nil && *rules.ValidateScale > *rules.ValidatePrecision:
			errs = append(errs, fmt.Errorf("%s: Validate's scale %d is more than its precision %d; the scale counts the digits after the point among the precision's", where, *rules.ValidateScale, *rules.ValidatePrecision))
		}
	}
	if rules.ValidateDimensions != nil {
		switch {
		case ref.Name != VectorScalarName:
			errs = append(errs, fmt.Errorf("%s: Validate's dimensions bound an %s, not %s; declare it Validate<Embedding.Vector, { dimensions: %d }>", where, VectorScalarName, ref.Name, *rules.ValidateDimensions))
		case *rules.ValidateDimensions < 1 || *rules.ValidateDimensions > MaxVectorDimensions:
			errs = append(errs, fmt.Errorf("%s: Validate's dimensions is %d; it must be from 1 to %d", where, *rules.ValidateDimensions, MaxVectorDimensions))
		}
	}
	return errs
}
