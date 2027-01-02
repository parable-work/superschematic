package registry

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// ExtensionTable decodes [extension.<Name>] into an extension's own config.
// Register the fields in the order to list them in diagnostics, then call
// Decode. Missing keys leave their destinations at the extension's defaults.
type ExtensionTable struct {
	Name string
	// Unknown can supply an extension-specific unknown-key error.
	Unknown func(key string) error

	keys   []string
	fields map[string]func(any) error
}

// Decode checks each supplied field in lexical order. Discard the partially
// decoded config on error.
func (t *ExtensionTable) Decode(table map[string]any) error {
	for _, key := range slices.Sorted(maps.Keys(table)) {
		read, ok := t.fields[key]
		if !ok {
			if t.Unknown != nil {
				return t.Unknown(key)
			}
			return fmt.Errorf("[extension.%s] unknown key %q (known: %s)", t.Name, key, strings.Join(t.keys, ", "))
		}
		if err := read(table[key]); err != nil {
			return err
		}
	}
	return nil
}

// Field registers an extension-specific value decoder, e.g. for a nested table.
func (t *ExtensionTable) Field(key string, read func(any) error) {
	if t.fields == nil {
		t.fields = make(map[string]func(any) error)
	}
	t.keys = append(t.keys, key)
	t.fields[key] = read
}

// Bool registers a boolean.
func (t *ExtensionTable) Bool(key string, dst *bool) {
	t.Field(key, func(val any) error {
		b, ok := val.(bool)
		if !ok {
			return fmt.Errorf("[extension.%s] %s must be a boolean, got %T", t.Name, key, val)
		}
		*dst = b
		return nil
	})
}

// String registers a string, preserving whitespace.
func (t *ExtensionTable) String(key string, dst *string, checks ...func(string) error) {
	t.stringField(key, dst, false, checks)
}

// TrimmedString strips surrounding whitespace before validation and assignment.
func (t *ExtensionTable) TrimmedString(key string, dst *string, checks ...func(string) error) {
	t.stringField(key, dst, true, checks)
}

func (t *ExtensionTable) stringField(key string, dst *string, trim bool, checks []func(string) error) {
	t.Field(key, func(val any) error {
		s, ok := val.(string)
		if !ok {
			return fmt.Errorf("[extension.%s] %s must be a string, got %T", t.Name, key, val)
		}
		if trim {
			s = strings.TrimSpace(s)
		}
		for _, check := range checks {
			if err := check(s); err != nil {
				return err
			}
		}
		*dst = s
		return nil
	})
}

// Strings registers an array of strings. The decoded slice belongs to the config.
func (t *ExtensionTable) Strings(key string, dst *[]string, checks ...func([]string) error) {
	t.Field(key, func(val any) error {
		var out []string
		switch list := val.(type) {
		case []string:
			out = slices.Clone(list)
		case []any:
			out = make([]string, len(list))
			for i, item := range list {
				s, ok := item.(string)
				if !ok {
					return fmt.Errorf("[extension.%s] %s[%d] must be a string, got %T", t.Name, key, i, item)
				}
				out[i] = s
			}
		default:
			return fmt.Errorf("[extension.%s] %s must be an array of strings, got %T", t.Name, key, val)
		}
		for _, check := range checks {
			if err := check(out); err != nil {
				return err
			}
		}
		*dst = out
		return nil
	})
}

// PositiveInt registers an integer greater than zero.
func (t *ExtensionTable) PositiveInt(key string, dst *int) { t.integer(key, dst, false) }

// NonNegativeInt registers an integer greater than or equal to zero.
func (t *ExtensionTable) NonNegativeInt(key string, dst *int) { t.integer(key, dst, true) }

func (t *ExtensionTable) integer(key string, dst *int, allowZero bool) {
	t.Field(key, func(val any) error {
		// Integer diagnostics historically qualify nested keys from the root table.
		name, nested, _ := strings.Cut(t.Name, ".")
		field := key
		if nested != "" {
			field = nested + "." + key
		}
		var n int64
		switch v := val.(type) {
		case int:
			n = int64(v)
		case int64:
			n = v
		case float64:
			if float64(int64(v)) != v {
				return fmt.Errorf("[extension.%s] %s must be an integer, got %v", name, field, v)
			}
			n = int64(v)
		default:
			return fmt.Errorf("[extension.%s] %s must be an integer, got %T", name, field, val)
		}
		if !allowZero && n <= 0 {
			return fmt.Errorf("[extension.%s] %s must be positive, got %d", name, field, n)
		}
		if n < 0 {
			return fmt.Errorf("[extension.%s] %s must be non-negative, got %d", name, field, n)
		}
		*dst = int(n)
		return nil
	})
}
