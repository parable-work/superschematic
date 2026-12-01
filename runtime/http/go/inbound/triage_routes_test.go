package inbound

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/apperror"
	"github.com/parable-work/superschematic/runtime/http/go/paging"
	"github.com/parable-work/superschematic/runtime/schema/go/orchestration"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"
)

func TestDecodeTriageOffset(t *testing.T) {
	offset, err := DecodeTriageOffset("")
	if err != nil || offset != 0 {
		t.Fatalf("empty cursor = (%d, %v), want (0, nil)", offset, err)
	}

	cursor, err := EncodeTriageOffset(20)
	if err != nil {
		t.Fatalf("EncodeTriageOffset(20): %v", err)
	}
	offset, err = DecodeTriageOffset(cursor)
	if err != nil || offset != 20 {
		t.Fatalf("DecodeTriageOffset(%q) = (%d, %v), want (20, nil)", cursor, offset, err)
	}

	badNeg, err := paging.EncodeCursor(map[string]any{"offset": -1})
	if err != nil {
		t.Fatalf("EncodeCursor negative: %v", err)
	}
	badFloat, err := paging.EncodeCursor(map[string]any{"offset": 1.5})
	if err != nil {
		t.Fatalf("EncodeCursor float: %v", err)
	}
	badMissing, err := paging.EncodeCursor(map[string]any{"other": 2})
	if err != nil {
		t.Fatalf("EncodeCursor missing: %v", err)
	}

	for _, tc := range []struct {
		name   string
		cursor string
	}{
		{"invalid-base64", "!!!"},
		{"negative", badNeg},
		{"float", badFloat},
		{"missing-offset", badMissing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := DecodeTriageOffset(tc.cursor); err == nil {
				t.Fatalf("expected error for %s cursor", tc.name)
			} else {
				var appErr *apperror.AppError
				if !errors.As(err, &appErr) || appErr.HTTPStatus() != http.StatusBadRequest {
					t.Fatalf("got err %v, want 400 AppError", err)
				}
			}
		})
	}
}

func TestTriageProblemMapping(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{
			name:       "permission",
			err:        refused("ann may not settle triage: it takes parties.triage"),
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "no-party",
			err:        refused("no party Contact c-1"),
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "not-held",
			err:        refused("message m-1 is not held in triage"),
			wantStatus: http.StatusConflict,
		},
		{
			name:       "user-address",
			err:        refused("the address is a user's: it is no party's"),
			wantStatus: http.StatusUnprocessableEntity,
			wantCode:   "refused",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mapped := TriageProblem(tc.err)
			var appErr *apperror.AppError
			if !errors.As(mapped, &appErr) {
				t.Fatalf("TriageProblem(%v) = %T, want *apperror.AppError", tc.err, mapped)
			}
			if appErr.HTTPStatus() != tc.wantStatus {
				t.Fatalf("status = %d, want %d", appErr.HTTPStatus(), tc.wantStatus)
			}
			if appErr.ErrorCode != tc.wantCode {
				t.Fatalf("error code = %q, want %q", appErr.ErrorCode, tc.wantCode)
			}
		})
	}
}

func TestMapTriageMessage(t *testing.T) {
	at := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	closedAt := time.Date(2026, 5, 1, 13, 0, 0, 0, time.UTC)
	row := orchestration.Row{
		"id":             "msg-1",
		"via":            "sms",
		"slot":           "SMS",
		"fromAddress":    "+15550100099",
		"body":           "hello",
		"at":             at,
		"triage":         "closed",
		"disposition":    "unknown",
		"detail":         "no verified identity holds the address",
		"triageClosedBy": "ann",
		"triageClosedAt": closedAt,
	}
	got := MapTriageMessage(row, []rowrefs.Attachment{{ID: "att-1", Name: "photo.jpg", MediaType: "image/jpeg", Size: 12}})
	if got.ID != "msg-1" || got.Channel != "sms" || got.State != "closed" {
		t.Fatalf("unexpected mapped message: %+v", got)
	}
	if got.Slot == nil || *got.Slot != "SMS" || got.ClosedBy == nil || *got.ClosedBy != "ann" {
		t.Fatalf("unexpected optional fields: %+v", got)
	}
	if got.At == nil || !got.At.Equal(at) || got.ClosedAt == nil || !got.ClosedAt.Equal(closedAt) {
		t.Fatalf("unexpected timestamps: %+v", got)
	}
	if len(got.Attachments) != 1 || got.Attachments[0].ID != "att-1" || got.Attachments[0].Size != 12 {
		t.Fatalf("unexpected attachments: %+v", got.Attachments)
	}
}
