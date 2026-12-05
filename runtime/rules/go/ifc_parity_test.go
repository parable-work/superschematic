package rules_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/runtime/rules/go"
)

func TestIFCParityVectors(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "http", "testdata", "ifc_parity.json"))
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
	if len(doc.Cases) == 0 {
		t.Fatal("expected parity cases")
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
			outBytes, err := rules.IFCJSON(inBytes)
			if err != nil {
				t.Fatalf("IFCJSON error: %v", err)
			}
			var got any
			if err := json.Unmarshal(outBytes, &got); err != nil {
				t.Fatalf("unmarshal output: %v", err)
			}
			wantBytes, _ := json.Marshal(tc.Expect)
			gotBytes, _ := json.Marshal(got)
			if string(gotBytes) != string(wantBytes) {
				t.Fatalf("mismatch:\n got: %s\nwant: %s", gotBytes, wantBytes)
			}
		})
	}
}
