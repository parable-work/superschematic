package inbound

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/runtime/schema/go/orchestration"
)

func TestRunRequestChannelJSON(t *testing.T) {
	req := RunRequest{
		Trigger: "inbound",
		Party:   orchestration.PartyRef{Table: "Party", Key: "party-1"},
		Message: "msg-1",
		Grant:   "grant-1",
		Channel: "sms",
	}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"channel":"sms"`) {
		t.Fatalf("encoded RunRequest = %s, want channel sms", raw)
	}
	var decoded RunRequest
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Channel != "sms" {
		t.Fatalf("decoded Channel = %q, want sms", decoded.Channel)
	}

	req.Channel = ""
	rawEmpty, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawEmpty), `"channel"`) {
		t.Fatalf("empty Channel should be omitted, got %s", rawEmpty)
	}
}
