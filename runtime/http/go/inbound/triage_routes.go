package inbound

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/apperror"
	"github.com/parable-work/superschematic/runtime/http/go/paging"
	"github.com/parable-work/superschematic/runtime/schema/go/orchestration"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"
)

// The handlers of a generated router's triage operations (#746, D157): the
// routes the loader adds for an API's @triageOperations set, which run the
// inbound path's triage (Triage, Message, AttachmentsOf, Settle and
// SettleOnto) with no implementation method. They mirror
// runtime/http/typescript/src/triage-routes.ts:
//   - a missing caller is 401;
//   - a bad or negative offset cursor is 400 (paging.RefusedCursor);
//   - a message never held in triage (or unknown) is 404;
//   - a settle or dismiss of a message no longer held is 409;
//   - a permission refusal is 403, an unreadable party is 404, and any other
//     inbound refusal (such as an address held by a user) is 422 (code refused).

// TriageAttachment is a held message's file as the triage routes answer it.
type TriageAttachment struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	MediaType string `json:"mediaType"`
	Size      int64  `json:"size"`
}

// TriageMessage is a held message as the triage routes answer it, with its
// ready attachments.
type TriageMessage struct {
	ID          string             `json:"id"`
	Channel     string             `json:"channel"`
	Slot        *string            `json:"slot,omitempty"`
	FromAddress string             `json:"fromAddress"`
	ToAddress   *string            `json:"toAddress,omitempty"`
	Subject     *string            `json:"subject,omitempty"`
	Body        string             `json:"body"`
	At          *time.Time         `json:"at,omitempty"`
	State       string             `json:"state"`
	Disposition *string            `json:"disposition,omitempty"`
	Detail      *string            `json:"detail,omitempty"`
	PartyTable  *string            `json:"partyTable,omitempty"`
	Party       *string            `json:"party,omitempty"`
	Trust       *string            `json:"trust,omitempty"`
	ClosedBy    *string            `json:"closedBy,omitempty"`
	ClosedAt    *time.Time         `json:"closedAt,omitempty"`
	Attachments []TriageAttachment `json:"attachments"`
}

// TriageSettled is what settling a held message onto a party answers.
type TriageSettled struct {
	Outcome string  `json:"outcome"`
	Message string  `json:"message"`
	Party   string  `json:"party"`
	Grant   *string `json:"grant,omitempty"`
}

// triageCursor holds the offset carried in a triage page cursor.
type triageCursor struct {
	Offset *int `json:"offset"`
}

type triageNextCursor struct {
	Offset int `json:"offset"`
}

var triagePermissionPattern = regexp.MustCompile(` may not .*: it takes `)

// TriageProblem maps a refusal of the inbound path into the HTTP AppError a
// triage route answers (#746).
func TriageProblem(err error) error {
	if err == nil {
		return nil
	}
	var appErr *apperror.AppError
	if errors.As(err, &appErr) {
		return err
	}
	var refusal *Error
	if !errors.As(err, &refusal) {
		return err
	}
	msg := refusal.Message
	switch {
	case triagePermissionPattern.MatchString(msg):
		return &apperror.AppError{Code: apperror.ErrCodeForbidden, Message: msg, Err: err}
	case strings.HasPrefix(msg, "no party "):
		return &apperror.AppError{Code: apperror.ErrCodeNotFound, Message: msg, Err: err}
	case strings.Contains(msg, "is not held in triage"):
		return &apperror.AppError{Code: apperror.ErrCodeConflict, Message: msg, Err: err}
	default:
		return (&apperror.AppError{Code: apperror.ErrCodeUnprocessable, Message: msg, Err: err}).WithCode("refused")
	}
}

// DecodeTriageOffset reads the non-negative integer offset from a triage page
// cursor, returning 0 for an empty cursor and paging.RefusedCursor for any
// malformed or negative cursor.
func DecodeTriageOffset(cursor string) (int, error) {
	if cursor == "" {
		return 0, nil
	}
	var parsed triageCursor
	if err := paging.DecodeCursor(cursor, &parsed); err != nil {
		return 0, err
	}
	if parsed.Offset == nil || *parsed.Offset < 0 {
		return 0, paging.RefusedCursor()
	}
	return *parsed.Offset, nil
}

// EncodeTriageOffset encodes a non-negative offset into a triage page cursor.
func EncodeTriageOffset(offset int) (string, error) {
	return paging.EncodeCursor(triageNextCursor{Offset: offset})
}

// MapTriageMessage converts a message row and its attachments into the
// TriageMessage wire representation.
func MapTriageMessage(row orchestration.Row, files []rowrefs.Attachment) TriageMessage {
	state := "closed"
	if row.Str("triage") == "open" {
		state = "open"
	}
	out := TriageMessage{
		ID:          row.Str("id"),
		Channel:     row.Str("via"),
		Slot:        optRowString(row, "slot"),
		FromAddress: row.Str("fromAddress"),
		ToAddress:   optRowString(row, "toAddress"),
		Subject:     optRowString(row, "subject"),
		Body:        row.Str("body"),
		At:          optRowTime(row, "at"),
		State:       state,
		Disposition: optRowString(row, "disposition"),
		Detail:      optRowString(row, "detail"),
		PartyTable:  optRowString(row, "partyTable"),
		Party:       optRowString(row, "party"),
		Trust:       optRowString(row, "trust"),
		ClosedBy:    optRowString(row, "triageClosedBy"),
		ClosedAt:    optRowTime(row, "triageClosedAt"),
		Attachments: make([]TriageAttachment, 0, len(files)),
	}
	for _, f := range files {
		out.Attachments = append(out.Attachments, TriageAttachment{
			ID:        f.ID,
			Name:      f.Name,
			MediaType: f.MediaType,
			Size:      f.Size,
		})
	}
	return out
}

func optRowString(row orchestration.Row, field string) *string {
	if row.IsNull(field) {
		return nil
	}
	v := row.Str(field)
	return &v
}

func optRowTime(row orchestration.Row, field string) *time.Time {
	t := row.Time(field)
	if t == nil {
		return nil
	}
	utc := t.UTC()
	return &utc
}

func requireTriageCaller(as orchestration.Principal) error {
	if as.Subject == "" {
		return &apperror.AppError{Code: apperror.ErrCodeUnauthorized, Message: "triage takes a caller"}
	}
	return nil
}

func (in *Inbound) heldTriageMessage(ctx context.Context, id string) (orchestration.Row, error) {
	row, err := in.Message(ctx, id)
	if err != nil {
		return nil, err
	}
	if row == nil || row.Str("direction") != "inbound" || (row.Str("triage") != "open" && row.Str("triage") != "closed") {
		return nil, &apperror.AppError{
			Code:    apperror.ErrCodeNotFound,
			Message: fmt.Sprintf("no message %s was held in triage", id),
		}
	}
	return row, nil
}

func (in *Inbound) openTriageMessage(ctx context.Context, id string) (orchestration.Row, error) {
	row, err := in.heldTriageMessage(ctx, id)
	if err != nil {
		return nil, err
	}
	if row.Str("triage") != "open" {
		return nil, &apperror.AppError{
			Code:    apperror.ErrCodeConflict,
			Message: fmt.Sprintf("message %s is no longer held in triage", row.Str("id")),
		}
	}
	return row, nil
}

func (in *Inbound) readTriageMessage(ctx context.Context, as orchestration.Principal, row orchestration.Row) (TriageMessage, error) {
	files, err := in.AttachmentsOf(ctx, as, row.Str("id"))
	if err != nil {
		return TriageMessage{}, err
	}
	return MapTriageMessage(row, files), nil
}

// TriagePage lists a page of held messages, newest first, optionally filtered
// by channel kind (#746).
func (in *Inbound) TriagePage(ctx context.Context, as orchestration.Principal, page paging.Request, channel string) (paging.Page[TriageMessage], error) {
	if err := requireTriageCaller(as); err != nil {
		return paging.Page[TriageMessage]{}, err
	}
	offset, err := DecodeTriageOffset(page.Cursor)
	if err != nil {
		return paging.Page[TriageMessage]{}, err
	}
	limit := page.Limit
	if limit <= 0 {
		limit = 20
	}
	rows, err := in.Triage(ctx, as, TriageOptions{
		Limit:   limit + 1,
		Offset:  offset,
		Channel: channel,
	})
	if err != nil {
		return paging.Page[TriageMessage]{}, TriageProblem(err)
	}
	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}
	items := make([]TriageMessage, 0, len(rows))
	for _, row := range rows {
		item, err := in.readTriageMessage(ctx, as, row)
		if err != nil {
			return paging.Page[TriageMessage]{}, TriageProblem(err)
		}
		items = append(items, item)
	}
	if !hasMore {
		return paging.Last(items), nil
	}
	next, err := EncodeTriageOffset(offset + limit)
	if err != nil {
		return paging.Page[TriageMessage]{}, err
	}
	return paging.More(items, next), nil
}

// TriageMessageByID reads one message that was held in triage (open or
// closed), with its ready attachments (#746).
func (in *Inbound) TriageMessageByID(ctx context.Context, as orchestration.Principal, id string) (TriageMessage, error) {
	if err := requireTriageCaller(as); err != nil {
		return TriageMessage{}, err
	}
	row, err := in.heldTriageMessage(ctx, id)
	if err != nil {
		return TriageMessage{}, TriageProblem(err)
	}
	msg, err := in.readTriageMessage(ctx, as, row)
	if err != nil {
		return TriageMessage{}, TriageProblem(err)
	}
	return msg, nil
}

// TriageSettleOnto settles an open held message onto a party row (#746).
func (in *Inbound) TriageSettleOnto(ctx context.Context, as orchestration.Principal, id, partyTable, partyKey, trust string) (TriageSettled, error) {
	if err := requireTriageCaller(as); err != nil {
		return TriageSettled{}, err
	}
	row, err := in.openTriageMessage(ctx, id)
	if err != nil {
		return TriageSettled{}, TriageProblem(err)
	}
	normalizedTrust := "entered"
	if trust == "verified" {
		normalizedTrust = "verified"
	}
	outcome, err := in.SettleOnto(ctx, as, row.Str("id"), SettleOntoInput{
		Party: orchestration.PartyRef{Table: partyTable, Key: partyKey},
		Trust: normalizedTrust,
	})
	if err != nil {
		return TriageSettled{}, TriageProblem(err)
	}
	msgID := outcome.Message
	if msgID == "" {
		msgID = row.Str("id")
	}
	out := TriageSettled{
		Outcome: outcome.Outcome,
		Message: msgID,
		Party:   partyKey,
	}
	if outcome.Grant != "" {
		grant := outcome.Grant
		out.Grant = &grant
	}
	return out, nil
}

// TriageDismiss closes an open held message's triage without filing it and
// returns the updated TriageMessage (#746).
func (in *Inbound) TriageDismiss(ctx context.Context, as orchestration.Principal, id string) (TriageMessage, error) {
	if err := requireTriageCaller(as); err != nil {
		return TriageMessage{}, err
	}
	row, err := in.openTriageMessage(ctx, id)
	if err != nil {
		return TriageMessage{}, TriageProblem(err)
	}
	if err := in.Settle(ctx, as, row.Str("id")); err != nil {
		return TriageMessage{}, TriageProblem(err)
	}
	updated, err := in.Message(ctx, row.Str("id"))
	if err != nil {
		return TriageMessage{}, TriageProblem(err)
	}
	if updated == nil {
		updated = row
	}
	msg, err := in.readTriageMessage(ctx, as, updated)
	if err != nil {
		return TriageMessage{}, TriageProblem(err)
	}
	return msg, nil
}
