package rules_test

import (
	"encoding/json"
	"testing"

	rules "github.com/parable-work/superschematic/runtime/rules/go"
)

func TestOptionalPreservesAbsentNullAndValue(t *testing.T) {
	type params struct {
		TimeZone rules.Optional[string] `json:"timeZone,omitzero"`
		Rank     rules.Optional[int64]  `json:"rank,omitzero"`
	}

	// Absent omits both keys.
	raw, err := json.Marshal(params{})
	if err != nil {
		t.Fatalf("marshal empty: %v", err)
	}
	if string(raw) != `{}` {
		t.Fatalf("empty = %s, want {}", raw)
	}

	// Explicit null emits null while omitted stays absent.
	raw, err = json.Marshal(params{Rank: rules.Null[int64]()})
	if err != nil {
		t.Fatalf("marshal null: %v", err)
	}
	if string(raw) != `{"rank":null}` {
		t.Fatalf("null = %s, want {\"rank\":null}", raw)
	}

	// Present value emits the value alongside explicit null.
	raw, err = json.Marshal(params{
		TimeZone: rules.Null[string](),
		Rank:     rules.Some[int64](0),
	})
	if err != nil {
		t.Fatalf("marshal mixed: %v", err)
	}
	if string(raw) != `{"timeZone":null,"rank":0}` {
		t.Fatalf("mixed = %s, want {\"timeZone\":null,\"rank\":0}", raw)
	}

	// Round-trip distinguishes absent, null, and zero value.
	var decoded params
	if err := json.Unmarshal([]byte(`{"rank":null}`), &decoded); err != nil {
		t.Fatalf("unmarshal null: %v", err)
	}
	if decoded.TimeZone.Set || decoded.TimeZone.Null {
		t.Fatalf("TimeZone = %+v, want unset", decoded.TimeZone)
	}
	if !decoded.Rank.Set || !decoded.Rank.Null {
		t.Fatalf("Rank = %+v, want Set+Null", decoded.Rank)
	}

	var decodedVal params
	if err := json.Unmarshal([]byte(`{"timeZone":"UTC","rank":0}`), &decodedVal); err != nil {
		t.Fatalf("unmarshal value: %v", err)
	}
	if !decodedVal.TimeZone.Set || decodedVal.TimeZone.Null || decodedVal.TimeZone.Value != "UTC" {
		t.Fatalf("TimeZone = %+v, want Some(UTC)", decodedVal.TimeZone)
	}
	if !decodedVal.Rank.Set || decodedVal.Rank.Null || decodedVal.Rank.Value != 0 {
		t.Fatalf("Rank = %+v, want Some(0)", decodedVal.Rank)
	}
}
