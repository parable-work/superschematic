package rules

// SignalRow is the row a signal is about as a subscription notice names it
// (#1078, #1169): its type's table, unquoted, and its key as the key
// column's text, a UUID key hyphenated, as a stream's watch compares it and
// the TypeScript ORM's signalKey gives it. ok is false for a signal about no
// row, and for a type the layout lacks.
func (l *Layout) SignalRow(signal Signal) (table, key string, ok bool) {
	if l == nil || signal.Row.Key == nil {
		return "", "", false
	}
	t := l.Types[signal.Row.Type]
	if t == nil {
		return "", "", false
	}
	key = *signal.Row.Key
	if uuidTypes[t.Key.Type] {
		if n, isUUID := uuidValue(key); isUUID {
			key = hyphenated(n)
		}
	}
	return t.Table, key, true
}
