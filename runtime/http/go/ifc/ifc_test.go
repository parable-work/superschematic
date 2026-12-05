package ifc_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/runtime/http/go/ifc"
)

func TestGoIFCParityVectors(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "ifc_parity.json"))
	if err != nil {
		t.Fatalf("read ifc_parity.json: %v", err)
	}
	var doc struct {
		Policies json.RawMessage `json:"policies"`
		Cases    []struct {
			Name    string         `json:"name"`
			Command map[string]any `json:"command"`
			Expect  map[string]any `json:"expect"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse ifc_parity.json: %v", err)
	}
	var policies any
	if err := json.Unmarshal(doc.Policies, &policies); err != nil {
		t.Fatalf("parse policies: %v", err)
	}
	for _, tc := range doc.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			cmd := make(map[string]any, len(tc.Command)+1)
			for k, v := range tc.Command {
				cmd[k] = v
			}
			if _, ok := cmd["policies"]; !ok && cmd["op"] != "eligible_approvers" {
				cmd["policies"] = policies
			}
			inBytes, err := json.Marshal(cmd)
			if err != nil {
				t.Fatalf("marshal command: %v", err)
			}
			outBytes, err := ifc.EvaluateCommandJSON(inBytes)
			if err != nil {
				t.Fatalf("EvaluateCommandJSON error: %v", err)
			}
			var got any
			if err := json.Unmarshal(outBytes, &got); err != nil {
				t.Fatalf("unmarshal output: %v", err)
			}
			gotCanon, _ := json.Marshal(got)
			wantCanon, _ := json.Marshal(tc.Expect)
			if string(gotCanon) != string(wantCanon) {
				t.Fatalf("mismatch:\n got: %s\nwant: %s", gotCanon, wantCanon)
			}
		})
	}
}
