package ir

// partTable returns the first matching class in schema map key order, even
// before verification has rejected duplicate part declarations. The key may
// be service-qualified, so comparing TypeDef.Name would lose that ordering.
func (s *Schema) partTable(match func(*TypeDef) bool) *TypeDef {
	if s == nil {
		return nil
	}
	var first string
	var found *TypeDef
	for name, td := range s.Types {
		if td != nil && (found == nil || name < first) && match(td) {
			first, found = name, td
		}
	}
	return found
}
