package postgres

import (
	"encoding/json"
	"testing"
)

func TestInputValueDecimalAndVector(t *testing.T) {
	for _, tc := range []struct {
		class string
		value string
		want  string
	}{
		{"decimal", `"19.90"`, `"19.9"`},
		{"decimal", `19.90`, `"19.9"`},
		{"decimal[]", `["19.90", "0.00"]`, `["19.9","0"]`},
		{"decimal[][]", `[["19.90"]]`, `[["19.9"]]`},
		{"decimal", `null`, `null`},
		{"vector", `[0.5, -1, 2.50]`, `"[0.5,-1,2.5]"`},
		{"vector", `"[0.5,-1,2.50]"`, `"[0.5,-1,2.5]"`},
		{"vector[]", `[[0.5, -1], [1, 2.5]]`, `["[0.5,-1]","[1,2.5]"]`},
		{"vector[][]", `[[[0.5, -1]]]`, `[[[0.5,-1]]]`},
		{"vector", `null`, `null`},
	} {
		got, err := inputValue(tc.class, json.RawMessage(tc.value))
		if err != nil {
			t.Fatalf("inputValue(%s, %s): %v", tc.class, tc.value, err)
		}
		if string(got) != tc.want {
			t.Errorf("inputValue(%s, %s) = %s, want %s", tc.class, tc.value, got, tc.want)
		}
	}
}
