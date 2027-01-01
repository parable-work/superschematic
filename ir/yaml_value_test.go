package ir

import (
	"reflect"
	"testing"

	"go.yaml.in/yaml/v3"
)

// TestYAMLValueKeepsANullInAList: a null in a list keeps its place, beside
// the values that follow it, as a decoder into any reads it.
func TestYAMLValueKeepsANullInAList(t *testing.T) {
	const text = `{pairs: [[null, rest], [a, null, b], [null]], none: null}`
	var value YAMLValue
	if err := yaml.Unmarshal([]byte(text), &value); err != nil {
		t.Fatal(err)
	}
	var want any
	if err := yaml.Unmarshal([]byte(text), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(value.Value, want) {
		t.Errorf("YAMLValue = %v, want %v", value.Value, want)
	}
}
