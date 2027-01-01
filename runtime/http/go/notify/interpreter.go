package notify

import (
	"context"
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
)

// A reply interpreter other than keywords (#602, #607, D153, D158), matching
// TypeScript's reply-interpreter.ts. Keywords stay the default: a reply whose
// first word is ack, undo or a verb a reply action takes runs as before. One
// whose words name none, from a user's verified identity, about a notice of a
// record, goes to an agent run when Options.InterpretAgent and Options.Agents
// are set:
//
//   - The reply row is written as outcome "interpreting", interpreter
//     "agent:<name>", and a trigger "reply" run request is enqueued in the
//     same transaction, acting for the reply's sender about the notice's
//     record alone.
//   - The run answers through agents.ReplyTool -> ExecuteReplyTool, which
//     checks that the reply is still interpreting and ActingFor matches the
//     user sender, narrows permissions to the channel's trust, executes ack
//     or the matching ReplyAction in the run's transaction, and echoes the
//     outcome with UNDO <reference>. Refusals are returned as tool results
//     (not Go errors) so SQLite commits the refused update.
//   - When a reply run ends without acting (done, failed, paused, budget,
//     cancelled), agents calls ReplyRunEnded to end the reply refused and
//     inform the sender on the reply's channel.

// interpretError is a hard refusal of ExecuteReplyTool whose HTTP status
// agents.statusOf reads without notify importing agents.
type interpretError struct {
	status  int
	message string
}

func (e *interpretError) Error() string   { return e.message }
func (e *interpretError) HTTPStatus() int { return e.status }

// ReplyToolInput is what ExecuteReplyTool takes from an interpreting agent
// run's tool call (agents.ReplyTool): the run's transaction and host, the
// run's principal and narrowed permissions, the reply row id from the run's
// input, and the tool call's arguments.
type ReplyToolInput struct {
	Ctx         context.Context
	Tx          any
	Host        notifications.Host
	Principal   access.Principal
	Permissions []string
	ReplyID     string
	Verb        string
	Args        []string
}

func (n *Notifier) canInterpret(identity ChannelIdentity, recipient RecipientRef) bool {
	return n.opts.InterpretAgent != "" && n.agentsOf() != nil && n.reply != nil && identity.Trust == "verified" && recipient.Kind == "user"
}

func (n *Notifier) canInterpretNotice(identity ChannelIdentity, recipient RecipientRef, notice Notice) bool {
	return n.canInterpret(identity, recipient) && notice.SubjectTable != "" && notice.SubjectKey != ""
}

// handToInterpreter records the reply as interpreting and enqueues its
// trigger "reply" run request in one transaction.
func (n *Notifier) handToInterpreter(ctx context.Context, r *replying, notice Notice, text string) (ReplyOutcome, error) {
	var id string
	err := n.host.Transaction(ctx, func(h notifications.Host) error {
		var err error
		id, err = n.record(ctx, h, r.values(map[string]any{
			"interpreter": "agent:" + n.opts.InterpretAgent,
			"notice":      notice.ID,
			"reference":   notice.Reference,
			"outcome":     ReplyInterpreting,
		}))
		if err != nil {
			return err
		}
		return n.agentsOf().ReplyRequest(ctx, h, ReplyAgentRequest{
			Agent:        n.opts.InterpretAgent,
			SubjectTable: notice.SubjectTable,
			SubjectKey:   notice.SubjectKey,
			SenderKind:   r.recipient.Kind,
			SenderID:     r.recipient.ID,
			Task:         text,
			Reply:        id,
			Notice:       notice.ID,
			Reference:    notice.Reference,
			Channel:      r.input.Channel,
		})
	})
	if err != nil {
		return ReplyOutcome{}, err
	}
	recipient := r.recipient
	return ReplyOutcome{Outcome: ReplyInterpreting, Reply: id, Notice: notice.ID, Principal: &recipient}, nil
}

func replyInputFromRow(r row) ReplyInput {
	return ReplyInput{
		Channel: r.str("channelKind"),
		Slot:    r.str("slot"),
		From:    r.str("address"),
		Body:    r.str("body"),
	}
}

// ExecuteReplyTool runs one verb (ack or a ReplyAction) for the reply an
// interpreting agent run owns, inside the run's transaction (#602).
// Refusals are returned as a result map rather than a Go error so the
// enclosing transaction commits the refused reply update on SQLite.
func (n *Notifier) ExecuteReplyTool(input ReplyToolInput) (any, error) {
	if n.reply == nil {
		return nil, &interpretError{status: 400, message: "the database keeps no replies"}
	}
	ctx := input.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	h := input.Host
	if h == nil {
		h = n.host
	}
	sys := h.System(ctx)

	var replyRow row
	if input.ReplyID != "" {
		var err error
		replyRow, err = n.byID(sys, h, *n.reply, input.ReplyID)
		if err != nil {
			return nil, err
		}
	}
	if replyRow == nil {
		return nil, &interpretError{status: 404, message: "the run interprets no reply"}
	}
	if replyRow.str("outcome") != ReplyInterpreting {
		return nil, &interpretError{status: 409, message: "the reply was answered already"}
	}
	// The run acts for the reply's sender and for no one else.
	actingFor := input.Principal.ActingFor
	if actingFor == nil || actingFor.Kind != access.KindUser || SameID(actingFor.Subject) != SameID(replyRow.str("principal")) {
		return nil, &interpretError{status: 403, message: "the run does not act for the reply's sender"}
	}

	replyInput := replyInputFromRow(replyRow)
	address := replyRow.str("address")
	senderID := replyRow.str("principal")
	tell := func(text string) {
		n.echoOn(sys, h, replyInput, address, text, senderID)
	}
	refuseReply := func(detail string) (any, error) {
		if err := n.update(sys, h, *n.reply, replyRow.str("id"), map[string]any{"outcome": ReplyRefused, "detail": detail}); err != nil {
			return nil, err
		}
		tell(detail)
		return map[string]any{"outcome": ReplyRefused, "detail": detail}, nil
	}

	noticeRow, err := n.byID(sys, h, n.inbox, replyRow.str("notice"))
	if err != nil {
		return nil, err
	}
	if noticeRow == nil {
		return refuseReply("The notice is gone.")
	}
	notice := noticeOf(noticeRow)

	verb := strings.ToLower(strings.TrimSpace(input.Verb))
	args := input.Args
	if args == nil {
		args = []string{}
	}
	channel := replyRow.str("channelKind")
	level, limit, err := n.trustOfOn(sys, h, channel)
	if err != nil {
		return nil, err
	}
	identityTrust := ""
	if n.identities != nil && replyRow.str("identity") != "" {
		idRow, err := n.byID(sys, h, *n.identities, replyRow.str("identity"))
		if err != nil {
			return nil, err
		}
		if idRow != nil {
			identityTrust = idRow.str("trust")
		}
	}
	// As a keyword reply is: an identity entered by hand acknowledges and
	// runs nothing else.
	if identityTrust == "entered" {
		limit = []string{}
	}
	// The run's permissions are the agent's role narrowed to the sender's (D158).
	held := input.Permissions
	permissions := NarrowedPermissions(held, limit)

	if verb == "ack" || verb == "acknowledge" {
		if notice.closed() {
			return refuseReply(fmt.Sprintf("%d is acknowledged already.", notice.Reference))
		}
		if err := n.acknowledgeIn(sys, h, notice, channel); err != nil {
			return nil, err
		}
		if err := n.update(sys, h, *n.reply, replyRow.str("id"), map[string]any{"verb": "ack", "outcome": ReplyDone, "undo": map[string]any{"previous": notice.State}}); err != nil {
			return nil, err
		}
		said := fmt.Sprintf("Acknowledged %d: %s. Reply UNDO %d to undo.", notice.Reference, notice.Title, notice.Reference)
		tell(said)
		return map[string]any{"verb": "ack", "reference": notice.Reference, "echo": said}, nil
	}

	action, ok := n.actionOf(notice.EventKind, verb)
	if !ok || action.Run == nil {
		return refuseReply(fmt.Sprintf("%q is no reply %d takes.", verb, notice.Reference))
	}
	if action.Permission != "" && !ReplyAllows(held, limit, action.Permission) {
		detail := fmt.Sprintf("You may not %s %d.", verb, notice.Reference)
		if coversAny(held, action.Permission) {
			trust := level
			if identityTrust == "entered" {
				trust = "entered by hand"
			}
			detail = fmt.Sprintf("A reply by %s may not %s: its trust is %s. Use the app.", channel, verb, trust)
		}
		return refuseReply(detail)
	}

	rc := ReplyContext{
		Ctx:         h.Acting(notifications.WithChannel(ctx, channel), input.Principal, permissions),
		Tx:          input.Tx,
		Host:        h,
		Notice:      notice,
		Principal:   input.Principal,
		Permissions: permissions,
		Args:        args,
		Channel:     channel,
		Now:         n.now(),
	}
	data, err := action.Run(rc)
	if err != nil {
		return nil, err
	}
	values := map[string]any{"state": "done", "acknowledgedVia": channel}
	if notice.AcknowledgedAt == nil {
		values["acknowledgedAt"] = n.now()
	}
	if err := n.update(sys, h, n.inbox, notice.ID, values); err != nil {
		return nil, err
	}
	if err := n.endDeliveries(sys, h, notice.ID, func(state string) bool { return !ended(state) }); err != nil {
		return nil, err
	}
	var undo any
	if action.Undo != nil {
		undo = map[string]any{"data": data, "previous": notice.State}
	}
	if err := n.update(sys, h, *n.reply, replyRow.str("id"), map[string]any{"verb": verb, "outcome": ReplyDone, "undo": undo}); err != nil {
		return nil, err
	}
	describe := action.Describe
	if describe == "" {
		describe = "Done: " + verb
	}
	said := fmt.Sprintf("%s %d: %s.", describe, notice.Reference, notice.Title)
	if action.Undo != nil {
		said += fmt.Sprintf(" Reply UNDO %d to undo.", notice.Reference)
	} else {
		said += " This cannot be undone here."
	}
	tell(said)
	return map[string]any{"verb": verb, "reference": notice.Reference, "echo": said}, nil
}

// ReplyRunEnded ends a reply whose interpreting agent run finished without
// acting (#602): if the reply row is still interpreting, it is marked
// refused and its sender is told on the reply's channel.
func (n *Notifier) ReplyRunEnded(ctx context.Context, replyID, outcome, detail string) error {
	if n.reply == nil || replyID == "" {
		return nil
	}
	sys := n.system(ctx)
	replyRow, err := n.byID(sys, n.host, *n.reply, replyID)
	if err != nil || replyRow == nil || replyRow.str("outcome") != ReplyInterpreting {
		return err
	}
	why := "the interpreter did not act on it"
	if outcome != "done" {
		why = "the interpreter's run ended " + outcome
		if detail != "" {
			why += ": " + detail
		}
	}
	if err := n.update(sys, n.host, *n.reply, replyRow.str("id"), map[string]any{"outcome": ReplyRefused, "detail": why}); err != nil {
		return err
	}
	refPart := ""
	if noticeID := replyRow.str("notice"); noticeID != "" {
		noticeRow, err := n.byID(sys, n.host, n.inbox, noticeID)
		if err != nil {
			return err
		}
		if noticeRow != nil {
			refPart = fmt.Sprintf(" (%d)", noticeRow.int("reference"))
		}
	}
	n.echo(sys, replyInputFromRow(replyRow), replyRow.str("address"), fmt.Sprintf("Your reply was not acted on%s. Reply with a word it takes, or use the app.", refPart), replyRow.str("principal"))
	return nil
}
