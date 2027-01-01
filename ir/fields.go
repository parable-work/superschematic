package ir

// Field returns the first declared field whose name is exactly name, or nil.
// It looks only at td.Fields and ignores JSON tags. Like the key lookups it
// accepts a nil type and skips nil fields in a partially built schema.
func (td *TypeDef) Field(name string) *FieldDef {
	return td.field(name, false)
}

// References also accept JSON tags, in the same declaration order as names.
func (td *TypeDef) field(name string, matchJSONTag bool) *FieldDef {
	if td == nil {
		return nil
	}
	for _, f := range td.Fields {
		if f != nil && (f.Name == name || matchJSONTag && f.JSONTag != "" && f.JSONTag == name) {
			return f
		}
	}
	return nil
}

// OneKey returns the sole explicit @key field, or nil when there are none
// or several. An unmarked id does not count.
func (td *TypeDef) OneKey() *FieldDef {
	if td == nil {
		return nil
	}
	var key *FieldDef
	for _, f := range td.Fields {
		if f == nil || !f.Key {
			continue
		}
		if key != nil {
			return nil
		}
		key = f
	}
	return key
}

// FirstKey returns the first explicit @key in declaration order, or nil.
// Use [TypeDef.OneKey] when several keys would be ambiguous.
func (td *TypeDef) FirstKey() *FieldDef {
	if td == nil {
		return nil
	}
	for _, f := range td.Fields {
		if f != nil && f.Key {
			return f
		}
	}
	return nil
}

// KeyOrID returns the first explicit @key, falling back to the first field
// named id only when there are no explicit keys. It returns nil if neither
// is declared, even when a storage backend would synthesize an id.
func (td *TypeDef) KeyOrID() *FieldDef {
	if key := td.FirstKey(); key != nil {
		return key
	}
	return td.Field("id")
}
