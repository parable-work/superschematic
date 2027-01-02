package canonicaljson

import (
	"encoding/json"
	"errors"
	"math"
	"testing"
	"time"
)

func TestJS(t *testing.T) {
	for _, c := range []struct {
		json, want string
	}{
		// Integers are written digit for digit, past 2^53 too, as the Rust
		// runtime writes them; any other number as JavaScript writes it.
		{`[9007199254740993,-9223372036854775808,18446744073709551615]`, `[9007199254740993,-9223372036854775808,18446744073709551615]`},
		{`[1.0,1e2,-0,1e21,1e-7,0.000001,123456789012345678901234567890]`, `[1,100,0,1e+21,1e-7,0.000001,1.2345678901234568e+29]`},
		{`[1e400,-1e400]`, `[null,null]`},
		{"{\"\ue000\":1,\"\U0001F600\":2,\"b\":{\"z\":1,\"a\":[]}}", "{\"b\":{\"a\":[],\"z\":1},\"\U0001F600\":2,\"\ue000\":1}"},
		{"\"\u2028<>&\\u0001\"", "\"\u2028<>&\\u0001\""},
	} {
		if got := JS(json.RawMessage(c.json)); got != c.want {
			t.Errorf("JS(%s) = %s, want %s", c.json, got, c.want)
		}
	}
	type row struct {
		At   time.Time `json:"at"`
		Size float64   `json:"size"`
	}
	at := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	if got, want := JS(map[string]any{"r": row{At: at, Size: 3}}), `{"r":{"at":"2026-12-13T00:00:00Z","size":3}}`; got != want {
		t.Errorf("JS(struct) = %s, want %s", got, want)
	}
	if _, err := JSChecked(map[string]any{"c": make(chan int)}); err == nil {
		t.Error("JSChecked of a channel: no error")
	}
	if got := JSNumber(math.Inf(1)); got != "null" {
		t.Errorf("JSNumber(+Inf) = %s, want null", got)
	}
}

func TestField(t *testing.T) {
	input := json.RawMessage(`{"\ud83d\ude00":1,"\ue000":[1.25e+2,-0,1e-7,123456789012345678901234567890,1e400,"\u2028\u2029"]}`)
	want := "{\"\ue000\":[125,0,1e-7,123456789012345678901234567890,1e400,\"\u2028\u2029\"],\"\U0001F600\":1}"
	if got, err := Field(input); err != nil || got != want {
		t.Errorf("Field = %q, %v, want %q", got, err, want)
	}
	for _, invalid := range []any{math.Inf(1), []any{math.NaN()}, json.Number("malformed"), make(chan int)} {
		if _, err := Field(invalid); err == nil {
			t.Errorf("Field(%T) should fail", invalid)
		}
	}
}

func TestAudit(t *testing.T) {
	for _, c := range []struct {
		value any
		want  string
	}{
		{json.RawMessage(`{"b":1234567.5,"a":1e-5,"c":1e21}`), `{"a":0.00001,"b":1234567.5,"c":1000000000000000000000}`},
		{json.RawMessage("{\"\U0001F600\":2,\"\ue000\":1}"), "{\"\ue000\":1,\"\U0001F600\":2}"},
		{map[string]any{"i": int64(math.MaxInt64), "u": uint64(math.MaxUint64), "f": 2.5}, `{"f":2.5,"i":9223372036854775807,"u":18446744073709551615}`},
		{json.RawMessage(nil), `null`},
	} {
		got, err := Audit(c.value)
		if err != nil {
			t.Fatalf("Audit(%v): %v", c.value, err)
		}
		if got != c.want {
			t.Errorf("Audit(%v) = %s, want %s", c.value, got, c.want)
		}
	}
	for _, value := range []any{math.NaN(), math.Inf(-1), json.RawMessage(`1e400`)} {
		if _, err := Audit(value); !errors.Is(err, ErrNonFinite) {
			t.Errorf("Audit(%v) error = %v, want ErrNonFinite", value, err)
		}
	}
}
