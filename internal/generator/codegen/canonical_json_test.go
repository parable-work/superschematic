package codegen

import (
	"encoding/json"
	"testing"
)

// TestCanonicalJSON: every object's keys sorted, at every depth, whatever
// order a struct or a raw document gives them in; two spaces of
// indentation; one trailing newline; no HTML escapes; and a number as it
// was written.
func TestCanonicalJSON(t *testing.T) {
	const want = `{
  "a": {
    "m": [
      {
        "x": 1,
        "y": 2
      }
    ],
    "z": "<b> & </b>"
  },
  "big": 12345678901234567890,
  "exact": 1.50,
  "list": [],
  "none": null
}
`
	raw := `{"none":null,"list":[],"exact":1.50,"big":12345678901234567890,"a":{"z":"<b> & </b>","m":[{"y":2,"x":1}]}}`
	type inner struct {
		Z string           `json:"z"`
		M []map[string]int `json:"m"`
	}
	typed := struct {
		None  any             `json:"none"`
		List  []string        `json:"list"`
		Exact json.RawMessage `json:"exact"`
		Big   json.Number     `json:"big"`
		A     inner           `json:"a"`
	}{List: []string{}, Exact: json.RawMessage("1.50"), Big: "12345678901234567890", A: inner{Z: "<b> & </b>", M: []map[string]int{{"y": 2, "x": 1}}}}
	for name, value := range map[string]any{"a raw message": json.RawMessage(raw), "bytes": []byte(raw), "a struct": typed} {
		got, err := CanonicalJSON(value)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if string(got) != want {
			t.Errorf("%s:\n%s\nwant:\n%s", name, got, want)
		}
		again, err := CanonicalJSON(got)
		if err != nil || string(again) != want {
			t.Errorf("%s: canonical JSON is not its own canonical form: %v\n%s", name, err, again)
		}
	}
	for name, bad := range map[string][]byte{"no JSON": []byte("{"), "two values": []byte("{} {}")} {
		if _, err := CanonicalJSON(bad); err == nil {
			t.Errorf("%s was encoded", name)
		}
	}
}
