package ir

import (
	"math"
	"reflect"
	"testing"
)

func TestEnvText(t *testing.T) {
	for _, tc := range []struct{ value, want any }{
		{"hello", "hello"}, {true, "true"}, {5.25, "5.25"}, {4, "4"}, {nil, "null"},
		{[]any{"a", 3}, `["a",3]`},
	} {
		if got, err := EnvText(tc.value); err != nil || got != tc.want {
			t.Errorf("EnvText(%#v) = %#v, %v, want %q", tc.value, got, err, tc.want)
		}
	}
	for _, ref := range []any{Parameter("pr"), Config("sidecar"), Output{Resource: "db", Name: "url"}, Concat{"pr-", Parameter("pr")}} {
		if got, err := EnvText(ref); err != nil || !reflect.DeepEqual(got, ref) {
			t.Errorf("EnvText(%#v) = %#v, %v, want the reference intact", ref, got, err)
		}
	}
	if _, err := EnvText(math.Inf(1)); err == nil {
		t.Error("non-JSON number accepted")
	}
}
