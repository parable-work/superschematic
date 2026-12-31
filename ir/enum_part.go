package ir

import "fmt"

// validateEnumPart checks Validate's in on a field or an argument for what
// the declaration alone decides: it names members, each once, and bounds one
// value. That the value is of an enum with these members is the loader's
// verification pass's to check, which knows a dependency's enums too.
func validateEnumPart(where string, ref TypeRef, rules ValueRules) []error {
	if !rules.HasIn() {
		return nil
	}
	var errs []error
	if ref.IsArray || ref.IsMap {
		errs = append(errs, fmt.Errorf("%s: Validate's in names the members one value may hold, not the elements of a list or a map; support follows", where))
	}
	if len(rules.ValidateIn) == 0 {
		errs = append(errs, fmt.Errorf("%s: Validate's in is empty, and no value could be set; name the members that are allowed, or leave in out", where))
	}
	seen := map[string]bool{}
	for _, value := range rules.ValidateIn {
		if seen[value] {
			errs = append(errs, fmt.Errorf("%s: Validate's in names %q twice; keep one", where, value))
		}
		seen[value] = true
	}
	return errs
}
