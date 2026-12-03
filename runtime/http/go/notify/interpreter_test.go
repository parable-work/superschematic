package notify

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
)

func TestReferenceInTextEdgeCases(t *testing.T) {
	cases := []struct {
		text string
		want int64
		ok   bool
	}{
		{"#142", 142, true},
		{"please close #142.", 142, true},
		{"\t#7,\nnext", 7, true},
		{"about #19: done", 19, true},
		{"check #3; thanks", 3, true},
		{"done #8?", 8, true},
		{"yes #4!", 4, true},
		{"\u00a0#55\u00a0", 55, true},
		{"skip foo#1 and #2x then #33.", 33, true},
		{"no match (#142)", 0, false},
		{"no match #", 0, false},
		{"no match 142", 0, false},
		{"", 0, false},
	}
	for _, tc := range cases {
		got, ok := ReferenceInText(tc.text)
		if ok != tc.ok || got != tc.want {
			t.Errorf("ReferenceInText(%q) = (%d, %v), want (%d, %v)", tc.text, got, ok, tc.want, tc.ok)
		}
	}
}

func TestQuietDelayAtSubsecondCeiling(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	// Spring-forward night 2027-03-14: 01:00 to 02:30 ends at jump 07:00:00Z.
	atExact := time.Date(2027, 3, 14, 6, 59, 59, 0, time.UTC)
	if got := QuietDelayAt(atExact, loc, "01:00", "02:30"); got != 1 {
		t.Fatalf("atExact: got %d, want 1", got)
	}
	atFrac := time.Date(2027, 3, 14, 6, 59, 59, 500_000_000, time.UTC)
	if got := QuietDelayAt(atFrac, loc, "01:00", "02:30"); got != 1 {
		t.Fatalf("atFrac: got %d, want 1", got)
	}
	atJump := time.Date(2027, 3, 14, 7, 0, 0, 0, time.UTC)
	if got := QuietDelayAt(atJump, loc, "01:00", "02:30"); got != 0 {
		t.Fatalf("atJump: got %d, want 0", got)
	}
}

// stubReplyHost is a minimal notifications.Host for unit-testing
// ExecuteReplyTool's validation guards without a database.
type stubReplyHost struct {
	defs *notifications.Definitions
	rows []notifications.Row
}

func (h *stubReplyHost) Query(_ context.Context, _ string, _ ...any) ([]notifications.Row, error) {
	return h.rows, nil
}
func (h *stubReplyHost) Exec(_ context.Context, _ string, _ ...any) (int64, error) { return 0, nil }
func (h *stubReplyHost) Transaction(_ context.Context, fn func(notifications.Host) error) error {
	return fn(h)
}
func (h *stubReplyHost) In(_ any) (notifications.Host, error)                       { return h, nil }
func (h *stubReplyHost) Tx() any                                                    { return nil }
func (h *stubReplyHost) System(ctx context.Context) context.Context                 { return ctx }
func (h *stubReplyHost) As(ctx context.Context, _ access.Principal) context.Context { return ctx }
func (h *stubReplyHost) Acting(ctx context.Context, _ access.Principal, _ []string) context.Context {
	return ctx
}
func (h *stubReplyHost) Definitions() *notifications.Definitions { return h.defs }
func (h *stubReplyHost) Record(_ context.Context, _, _ string) (map[string]any, bool, error) {
	return nil, false, nil
}
func (h *stubReplyHost) Find(_ context.Context, _ string, _ json.RawMessage, _ int) ([]map[string]any, error) {
	return nil, nil
}
func (h *stubReplyHost) Update(_ context.Context, _, _ string, _ json.RawMessage) error { return nil }
func (h *stubReplyHost) Permissions(_ context.Context, _ string) ([]string, error) {
	return nil, nil
}
func (h *stubReplyHost) RoleHolders(_ context.Context, _ string) ([]string, error) { return nil, nil }
func (h *stubReplyHost) Seated(_ context.Context, _, _, _ string) ([]string, bool, error) {
	return nil, false, nil
}
func (h *stubReplyHost) ActiveGrants(_ context.Context, _ string, _ time.Time) ([]access.GrantReach, error) {
	return nil, nil
}
func (h *stubReplyHost) Enqueue(_ context.Context, _ notifications.Work, _ time.Duration) error {
	return nil
}
func (h *stubReplyHost) Dispatch() notifications.Queue { return nil }

func minimalDefs(withReplies bool) *notifications.Definitions {
	part := func(typ string) notifications.Part {
		return notifications.Part{
			Type:  typ,
			Table: typ,
			Columns: map[string]notifications.Column{
				"id": {Name: "id", UUID: true},
			},
		}
	}
	parts := map[string]notifications.Part{
		"inbox":      part("Notice"),
		"deliveries": part("Delivery"),
		"routes":     part("Route"),
	}
	if withReplies {
		parts["replies"] = notifications.Part{
			Type:  "Reply",
			Table: "reply",
			Columns: map[string]notifications.Column{
				"id":        {Name: "id", UUID: true},
				"outcome":   {Name: "outcome"},
				"principal": {Name: "principal", UUID: true},
			},
		}
	}
	return &notifications.Definitions{Parts: parts}
}

func assertHTTPStatus(t *testing.T, err error, want int) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error with status %d, got nil", want)
	}
	var status interface{ HTTPStatus() int }
	if !errors.As(err, &status) {
		t.Fatalf("expected error with HTTPStatus(), got %T (%v)", err, err)
	}
	if got := status.HTTPStatus(); got != want {
		t.Fatalf("HTTPStatus() = %d, want %d (err: %v)", got, want, err)
	}
}

func TestExecuteReplyToolValidationGuards(t *testing.T) {
	// 400 when database has no replies table.
	noRepliesHost := &stubReplyHost{defs: minimalDefs(false)}
	nNoReplies, err := New(noRepliesHost, Options{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = nNoReplies.ExecuteReplyTool(ReplyToolInput{Ctx: context.Background(), Host: noRepliesHost})
	assertHTTPStatus(t, err, 400)

	// 404 when reply id is empty or missing.
	replyID := "0f8b6c4e-1b2a-4c3d-9e8f-123456789abc"
	senderID := "1f8b6c4e-1b2a-4c3d-9e8f-123456789abc"
	otherID := "2f8b6c4e-1b2a-4c3d-9e8f-123456789abc"
	host := &stubReplyHost{defs: minimalDefs(true)}
	n, err := New(host, Options{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = n.ExecuteReplyTool(ReplyToolInput{Ctx: context.Background(), Host: host, ReplyID: replyID})
	assertHTTPStatus(t, err, 404)

	// 409 when reply was already answered.
	host.rows = []notifications.Row{{"id": replyID, "outcome": "done", "principal": senderID}}
	_, err = n.ExecuteReplyTool(ReplyToolInput{Ctx: context.Background(), Host: host, ReplyID: replyID})
	assertHTTPStatus(t, err, 409)

	// 403 when ActingFor is nil, party, or another user.
	host.rows = []notifications.Row{{"id": replyID, "outcome": "interpreting", "principal": senderID}}
	_, err = n.ExecuteReplyTool(ReplyToolInput{
		Ctx:       context.Background(),
		Host:      host,
		ReplyID:   replyID,
		Principal: access.Principal{Subject: "run-1", Kind: access.KindAgent},
	})
	assertHTTPStatus(t, err, 403)

	_, err = n.ExecuteReplyTool(ReplyToolInput{
		Ctx:     context.Background(),
		Host:    host,
		ReplyID: replyID,
		Principal: access.Principal{
			Subject:   "run-1",
			Kind:      access.KindAgent,
			ActingFor: &access.ActingFor{Kind: access.KindParty, Subject: senderID},
		},
	})
	assertHTTPStatus(t, err, 403)

	_, err = n.ExecuteReplyTool(ReplyToolInput{
		Ctx:     context.Background(),
		Host:    host,
		ReplyID: replyID,
		Principal: access.Principal{
			Subject:   "run-1",
			Kind:      access.KindAgent,
			ActingFor: &access.ActingFor{Kind: access.KindUser, Subject: otherID},
		},
	})
	assertHTTPStatus(t, err, 403)
}
