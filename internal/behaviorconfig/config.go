// Package behaviorconfig shares the declared shapes of core behavior
// configs across the loader, layout and schema writers.
package behaviorconfig

import (
	"bytes"
	"encoding/json"
	"fmt"

	validator "github.com/santhosh-tekuri/jsonschema/v6"

	ir "github.com/parable-work/superschematic/ir"
)

// Each use owns a snapshot of the schema it was checked against, the
// complete JSON instance and any generated projection.
type prepared struct {
	schema                             *validator.Schema
	instance, typed                    any
	decodeErr, typedErr, validationErr error
}

func cached(ref ir.BehaviorRef) *prepared {
	c, _ := ref.CachedConfig().(*prepared)
	return c
}

// Prepare is called while assembling the IR. Check the declaration once,
// keeping the complete instance (including extension and open members) as
// well as the typed view. A projection is never a substitute for validation.
func Prepare(ref *ir.BehaviorRef, schema *validator.Schema) error {
	if c := cached(*ref); c != nil && c.schema == schema {
		return c.validationErr
	}
	c := &prepared{schema: schema}
	c.instance, c.decodeErr = decode(ref.Config)
	c.validationErr = validate(c.instance, c.decodeErr, schema, "behavior "+ref.Name, "config")
	if c.decodeErr == nil {
		if dest := newConfig(ref.Name); dest != nil {
			if len(ref.Config) > 0 {
				c.typedErr = json.Unmarshal(ref.Config, dest)
			}
			if c.typedErr == nil {
				c.typed = dest
			}
		}
	}
	ref.CacheConfig(c)
	return c.validationErr
}

// Valid reports whether the use passed its declaration check in Prepare.
// Semantic checks run only after the loader has prepared every known use.
func Valid(ref ir.BehaviorRef) bool {
	c := cached(ref)
	return c != nil && c.validationErr == nil
}

// Validate checks a standalone config or bundle without retaining a view.
func Validate(schema *validator.Schema, raw json.RawMessage, owner, what string) error {
	instance, err := decode(raw)
	return validate(instance, err, schema, owner, what)
}

func decode(raw json.RawMessage) (any, error) {
	if len(raw) == 0 {
		return map[string]any{}, nil
	}
	return validator.UnmarshalJSON(bytes.NewReader(raw))
}

func validate(instance any, err error, schema *validator.Schema, owner, what string) error {
	if err != nil {
		return fmt.Errorf("%s %s: %w", owner, what, err)
	}
	if schema == nil {
		if m, ok := instance.(map[string]any); ok && len(m) == 0 {
			return nil
		}
		return fmt.Errorf("%s takes no %s", owner, what)
	}
	if err := schema.Validate(instance); err != nil {
		return fmt.Errorf("%s %s: %w", owner, what, err)
	}
	return nil
}

// Read returns a read-only typed config. Empty configs are empty objects.
// Generators can also be called directly on hand-built or deserialized IR:
// decode those uses locally, without mutating a shared input.
func Read[T any](ref ir.BehaviorRef) (T, bool) {
	value, err := Decode[T](ref)
	return value, err == nil
}

// Decode is Read for callers that report malformed config data.
func Decode[T any](ref ir.BehaviorRef) (T, error) {
	var zero T
	if c := cached(ref); c != nil {
		if c.decodeErr != nil {
			return zero, c.decodeErr
		}
		if c.typedErr != nil {
			return zero, c.typedErr
		}
		v, ok := c.typed.(*T)
		if !ok {
			return zero, fmt.Errorf("behavior %s has no %T config", ref.Name, zero)
		}
		return *v, nil
	}
	var value T
	if len(ref.Config) > 0 {
		if err := json.Unmarshal(ref.Config, &value); err != nil {
			return zero, err
		}
	}
	return value, nil
}

// Value is the original read-only JSON value, including undeclared fields.
// The registry checks number literals with json.Number, preserving precision.
func Value(ref ir.BehaviorRef) (any, error) {
	if c := cached(ref); c != nil {
		return c.instance, c.decodeErr
	}
	return decode(ref.Config)
}

// Object is the read-only config for a generic declaration, or nil if the
// config is malformed or not an object.
func Object(ref ir.BehaviorRef) map[string]any {
	value, _ := Value(ref)
	object, _ := value.(map[string]any)
	return object
}

// OrZero reads an optional scalar at sites where omission means its zero value.
func OrZero[T any](p *T) T {
	if p != nil {
		return *p
	}
	var zero T
	return zero
}
