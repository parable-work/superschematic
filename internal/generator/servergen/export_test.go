package servergen

// RulesPrebuiltKey is rulesPrebuiltKey, for the external tests that pin a
// prebuilt rules family in a checkout of their own.
func RulesPrebuiltKey(checkout string) (string, bool) { return rulesPrebuiltKey(checkout) }
