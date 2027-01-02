package notify

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
)

const digestBatchSize = 200

// A notice's digestedAt is null both while it waits and when it went
// out immediately, without a digest schedule. Keep the batch on the work
// itself so only a queued digest can absorb another notice.
func (n *Notifier) scheduleDigest(ctx context.Context, h notifications.Host, recipient, notice string, at time.Time) error {
	if part, ok := n.defs.Parts["dispatch"]; ok {
		joined, err := joinDigest(ctx, h, table{Part: part, part: "dispatch"}, recipient, notice)
		if err != nil || joined {
			return err
		}
	}
	// A host generated before the queue metadata was added can still
	// schedule a notice individually, without losing it to an old null.
	batch, err := json.Marshal([]string{notice})
	if err != nil {
		return err
	}
	return h.Enqueue(ctx, notifications.Work{Step: "digest", Recipient: recipient, Event: batch}, time.Duration(n.secondsUntil(at))*time.Second)
}

// Append only to an unclaimed batch with room. Recheck the predicates
// on the update so a concurrent claim or append cannot lose a notice.
func joinDigest(ctx context.Context, h notifications.Host, q table, recipient, notice string) (bool, error) {
	tenant, err := q.tenant(ctx)
	if err != nil {
		return false, err
	}
	if q.Tenant != "" && tenant == "" {
		return false, fmt.Errorf("notify: the dispatch queue %s requires a tenant", q.Type)
	}
	sqlite := notifications.OnSQLite(h)
	w := q.where().eq("step", "digest").eq("recipient", recipient)
	w.cond("state = 'ready'")
	if tenant != "" {
		w.cond(q.Tenant + " = " + w.arg(tenant))
	}
	event := q.c("event")
	id := w.arg(notice)
	var add string
	if sqlite {
		w.cond(fmt.Sprintf("json_type(%s) = 'array' AND json_array_length(%s) < %d", event, event, digestBatchSize))
		add = "json_insert(" + event + ", '$[#]', " + id + ")"
	} else {
		w.cond(fmt.Sprintf("CASE WHEN jsonb_typeof(%s) = 'array' THEN jsonb_array_length(%s) END < %d", event, event, digestBatchSize))
		add = event + " || jsonb_build_array(" + id + "::text)"
	}
	filter := w.sql(sqlite)
	sql := fmt.Sprintf("UPDATE %s SET %s = %s%s AND id = (SELECT id FROM %s%s ORDER BY due_at, id LIMIT 1)", q.Table, event, add, filter, q.Table, filter)
	sql, args := notifications.Statement(h, sql, w.args)
	count, err := h.Exec(ctx, sql, args...)
	if err != nil {
		return false, fmt.Errorf("notify: add to digest: %w", err)
	}
	return count != 0, nil
}

// claimDigest marks exactly the still-waiting rows. A retry or overlapping
// worker cannot send a second copy. The caller queues delivery in this
// same transaction.
func (n *Notifier) claimDigest(ctx context.Context, h notifications.Host, recipient string, ids []string) ([]Notice, error) {
	tenant, err := n.inbox.tenant(ctx)
	if err != nil {
		return nil, err
	}
	w := n.inbox.where().eq("recipient", recipient).eq("urgency", Digest).null("digestedAt").in("id", ids...)
	if tenant != "" {
		w.cond(n.inbox.Tenant + " = " + w.arg(tenant))
	}
	sqlite := notifications.OnSQLite(h)
	at := w.arg(n.inbox.arg("digestedAt", n.now(), sqlite))
	sql := fmt.Sprintf("UPDATE %s SET %s = %s%s RETURNING %s", n.inbox.Table, n.inbox.c("digestedAt"), at, w.sql(sqlite), n.inbox.selectList())
	sql, args := notifications.Statement(h, sql, w.args)
	rows, err := h.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("notify: claim digest notices: %w", err)
	}
	waiting := make([]Notice, len(rows))
	for i, r := range rows {
		waiting[i] = noticeOf(n.inbox.clean(r, sqlite))
	}
	slices.SortFunc(waiting, func(a, b Notice) int { return cmp.Compare(a.Reference, b.Reference) })
	return waiting, nil
}

func (n *Notifier) digest(ctx context.Context, work notifications.Work) error {
	return n.host.Transaction(ctx, func(h notifications.Host) error {
		var ids []string
		if len(work.Event) == 0 {
			// Older dispatch messages named just the recipient. Finish them in
			// bounded pages, even when there is no outward channel.
			rows, err := n.find(ctx, h, n.inbox.where().eq("recipient", work.Recipient).eq("urgency", Digest).null("digestedAt"), n.inbox.c("reference"), digestBatchSize+1)
			if err != nil || len(rows) == 0 {
				return err
			}
			if len(rows) > digestBatchSize {
				if err := h.Enqueue(ctx, work, 0); err != nil {
					return err
				}
				rows = rows[:digestBatchSize]
			}
			for _, r := range rows {
				ids = append(ids, r.str("id"))
			}
		} else if err := json.Unmarshal(work.Event, &ids); err != nil || len(ids) == 0 || len(ids) > digestBatchSize {
			return refused("the digest step holds an invalid notice batch")
		}
		waiting, err := n.claimDigest(ctx, h, work.Recipient, ids)
		if err != nil || len(waiting) == 0 {
			return err
		}
		recipient := waiting[0].recipient()
		p, err := n.preferenceOf(ctx, h, recipient, "*", Digest)
		if err != nil {
			return err
		}
		list := outward(p.channels)
		if len(list) == 0 {
			return nil
		}
		lines := make([]string, len(waiting))
		for i, notice := range waiting {
			lines[i] = fmt.Sprintf("#%d %s", notice.Reference, notice.Title)
		}
		delivery, err := n.insert(ctx, h, n.deliveries, map[string]any{"purpose": "digest", "recipient": recipient.ID, "channelKind": list[0], "attempt": 1, "state": "queued", "detail": "Your digest\n" + strings.Join(lines, "\n")})
		if err != nil {
			return err
		}
		return h.Enqueue(ctx, notifications.Work{Step: "deliver", Delivery: delivery.str("id")}, 0)
	})
}
