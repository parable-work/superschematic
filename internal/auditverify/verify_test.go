package auditverify

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// The verifier re-canonicalizes every payload it checks, so it must write
// the shared vectors as the audit writers do: a float the writers put in
// fixed notation, such as 1234567.5 or 1e-7, read back the same.
func TestCanonicalJSONBytesMatchesSharedVectors(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "audit_vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		CanonicalJSON []struct {
			Input    json.RawMessage `json:"input"`
			Expected string          `json:"expected"`
		} `json:"canonicalJson"`
		EntryHashes []struct {
			ScopeID         string          `json:"scopeId"`
			Seq             int64           `json:"seq"`
			PrevHash        string          `json:"prevHash"`
			CreatedAtMicros int64           `json:"createdAtMicros"`
			Payload         json.RawMessage `json:"payload"`
			EntryHash       string          `json:"entryHash"`
		} `json:"entryHashes"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	for i, c := range doc.CanonicalJSON {
		got, err := CanonicalJSONBytes(c.Input)
		if err != nil {
			t.Fatalf("canonicalJson[%d]: %v", i, err)
		}
		if got != c.Expected {
			t.Errorf("canonicalJson[%d] = %s, want %s", i, got, c.Expected)
		}
	}
	for i, c := range doc.EntryHashes {
		got, err := ComputeEntryHashRaw(c.ScopeID, c.Seq, c.PrevHash, c.CreatedAtMicros, c.Payload)
		if err != nil {
			t.Fatalf("entryHashes[%d]: %v", i, err)
		}
		if got != c.EntryHash {
			t.Errorf("entryHashes[%d] = %s, want %s", i, got, c.EntryHash)
		}
	}
}
