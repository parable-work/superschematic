package agents

import (
	"errors"
	"testing"
)

func TestReplyToolMetadataAndNilNotifier(t *testing.T) {
	if TriggerReply != "reply" {
		t.Fatalf("TriggerReply = %q, want %q", TriggerReply, "reply")
	}
	tool := ReplyTool(nil)
	if tool.Class != InternalWrite {
		t.Fatalf("ReplyTool.Class = %q, want %q", tool.Class, InternalWrite)
	}
	if tool.Description == "" {
		t.Fatal("ReplyTool.Description is empty")
	}
	props, ok := tool.InputSchema["properties"].(map[string]any)
	if !ok || props["verb"] == nil || props["args"] == nil {
		t.Fatalf("unexpected InputSchema: %#v", tool.InputSchema)
	}
	_, err := tool.Run(ToolContext{})
	var refusal *Error
	if !errors.As(err, &refusal) || refusal.Status != 400 {
		t.Fatalf("ReplyTool(nil).Run() err = %v, want 400 *Error", err)
	}
}

func TestWantsStream(t *testing.T) {
	yes, no := true, false
	cases := []struct {
		name   string
		accept string
		stream *bool
		want   bool
	}{
		{name: "explicit true", accept: "application/json", stream: &yes, want: true},
		{name: "explicit false overrides sse accept", accept: "text/event-stream", stream: &no, want: false},
		{name: "sse only", accept: "text/event-stream", want: true},
		{name: "json and sse (RunAgentInstance)", accept: "application/json, text/event-stream", want: false},
		{name: "json only", accept: "application/json", want: false},
		{name: "empty", accept: "", want: false},
	}
	for _, tc := range cases {
		if got := wantsStream(tc.accept, tc.stream); got != tc.want {
			t.Fatalf("%s: wantsStream(%q, %v) = %v, want %v", tc.name, tc.accept, tc.stream, got, tc.want)
		}
	}
}
