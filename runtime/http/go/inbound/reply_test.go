package inbound

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/notify"
	"github.com/parable-work/superschematic/runtime/http/go/providers"
	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
)

// replyHost feeds Receive and the notifier their reads in order.
type replyHost struct {
	notifications.Host
	reads []notifications.Row
}

func (h *replyHost) Definitions() *notifications.Definitions {
	return &notifications.Definitions{Parts: map[string]notifications.Part{
		"channelIdentities": {Table: "identity"},
		"inbox":             {Table: "notice"},
		"deliveries":        {Table: "delivery"},
		"routes":            {Table: "route"},
	}}
}

func (h *replyHost) Query(_ context.Context, sql string, _ ...any) ([]notifications.Row, error) {
	if len(h.reads) == 0 {
		return nil, fmt.Errorf("unexpected query: %s", sql)
	}
	row := h.reads[0]
	h.reads = h.reads[1:]
	if row == nil {
		return nil, nil
	}
	return []notifications.Row{row}, nil
}

func (h *replyHost) Exec(context.Context, string, ...any) (int64, error) { return 1, nil }
func (h *replyHost) Transaction(_ context.Context, fn func(notifications.Host) error) error {
	return fn(h)
}
func (h *replyHost) Permissions(context.Context, string) ([]string, error) { return nil, nil }

func TestReceiveUserReplySteering(t *testing.T) {
	user := notifications.Row{"id": "identity", "principalKind": "user", "principal": "ann", "trust": "verified"}
	notice := notifications.Row{"id": "notice", "reference": int64(7), "state": "unread"}
	pending := notifications.Row{
		"id": "identity", "principal": "ann", "codePurpose": "verify",
		"codeHash": notify.CodeHash("123456"), "codeExpiresAt": time.Now().Add(time.Hour),
	}
	for _, tc := range []struct {
		body, reply, disposition string
		reads                    []notifications.Row
	}{
		{"ACK 7", "done", Reply, []notifications.Row{user, user, notice, nil}},
		// The identity needs verification by the time the notifier reads it again.
		{"123456", "verified", Reply, []notifications.Row{user, nil, pending}},
		{"later 7", "refused", Steered, []notifications.Row{user, user, notice}},
	} {
		t.Run(tc.reply, func(t *testing.T) {
			n, err := notify.New(&replyHost{reads: tc.reads}, notify.Options{})
			if err != nil {
				t.Fatal(err)
			}
			in := &Inbound{opts: Options{Notifier: n}}
			in.SetSteerRun(func(context.Context, SteerRunInput) (*SteerRunOutcome, error) {
				if tc.disposition != Steered {
					t.Errorf("SteerRun called after %s", tc.reply)
				}
				return &SteerRunOutcome{Steered: true, RunID: "run"}, nil
			})
			got, err := in.Receive(t.Context(), ReceivedMessage{
				Channel: "sms", InboundMessage: providers.InboundMessage{From: "+15550100099", Body: tc.body},
			})
			if err != nil {
				t.Fatal(err)
			}
			if got.Reply == nil || got.Reply.Outcome != tc.reply || got.Outcome != tc.disposition {
				t.Errorf("Receive = %+v, reply %+v, want %s and %s", got, got.Reply, tc.disposition, tc.reply)
			}
		})
	}
}
