package rules

import (
	"bytes"
	"encoding/json"
)

// Optional holds an optional, nullable behavior operation parameter whose JSON
// encoding distinguishes three states: absent (the zero value, omitted by
// encoding/json when tagged `,omitzero`), explicit null (Null[T]()), and a
// present value (Some(v)).
type Optional[T any] struct {
	Value T
	Set   bool
	Null  bool
}

// Some returns an Optional holding a present non-null value.
func Some[T any](value T) Optional[T] {
	return Optional[T]{Value: value, Set: true}
}

// Null returns an Optional holding an explicit JSON null.
func Null[T any]() Optional[T] {
	return Optional[T]{Set: true, Null: true}
}

// IsZero reports whether the optional parameter was omitted.
// encoding/json's omitzero struct tag calls IsZero so absent fields are left
// out while explicit nulls (Set: true, Null: true) serialize as `null`.
func (o Optional[T]) IsZero() bool {
	return !o.Set
}

// MarshalJSON encodes explicit null as `null` and a present value with
// encoding/json. Enclosing struct fields use `,omitzero` so absent values are
// omitted rather than marshaled.
func (o Optional[T]) MarshalJSON() ([]byte, error) {
	if !o.Set || o.Null {
		return []byte("null"), nil
	}
	return json.Marshal(o.Value)
}

// UnmarshalJSON decodes a present JSON `null` as Set: true, Null: true and any
// other JSON value as Set: true, Null: false with Value populated. When a JSON
// object omits the key, encoding/json leaves Set false.
func (o *Optional[T]) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		var zero T
		o.Value = zero
		o.Set = true
		o.Null = true
		return nil
	}
	var value T
	if err := json.Unmarshal(trimmed, &value); err != nil {
		return err
	}
	o.Value = value
	o.Set = true
	o.Null = false
	return nil
}
