package notify

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
)

func TestOnlyReadyDigestBatchesOfTheTenantCanGrow(t *testing.T) {
	h := newSQLiteWakeHost(t)
	ctx := tenancy.WithContext(t.Context(), tenancy.NewForTest("home", ""))
	q := notifications.Part{Type: "Dispatch", Table: "work", Tenant: "tenant_id"}
	h.defs.Parts["dispatch"] = q
	n, err := New(h, Options{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.db.Exec(`CREATE TABLE work (id INTEGER PRIMARY KEY, tenant_id TEXT, recipient TEXT, state TEXT, step TEXT, due_at TEXT, event TEXT);
 INSERT INTO work (tenant_id,recipient,state,step,event) VALUES
 ('away','person','ready','digest','["other tenant"]'),
 ('home','person','claimed','digest','["already claimed"]'),
 ('home','other','ready','digest','["other recipient"]'),
 ('home','person','ready','digest',NULL),
 ('home','person','ready','digest','["first"]')`)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(time.Hour)
	if err := n.scheduleDigest(t.Context(), h, "person", "no tenant", at); err == nil {
		t.Fatal("joined a batch without a tenant")
	}
	for i := 1; i <= digestBatchSize; i++ {
		if err := n.scheduleDigest(ctx, h, "person", fmt.Sprint(i), at); err != nil {
			t.Fatal(err)
		}
	}
	if len(h.enqueued) != 1 || h.enqueued[0].work.Recipient != "person" || string(h.enqueued[0].work.Event) != `["200"]` {
		t.Fatalf("overflow = %+v", h.enqueued)
	}
	var batch string
	if err := h.db.QueryRow(`SELECT event FROM work WHERE id=5`).Scan(&batch); err != nil {
		t.Fatal(err)
	}
	var ids []string
	if err := json.Unmarshal([]byte(batch), &ids); err != nil || len(ids) != digestBatchSize || ids[0] != "first" || ids[199] != "199" {
		t.Fatalf("batch = %s, %v", batch, err)
	}
}

func TestDigestClaimsExactlyTheScheduledNoticesOnce(t *testing.T) {
	h := newSQLiteWakeHost(t)
	ctx := tenancy.WithContext(t.Context(), tenancy.NewForTest("home", ""))
	inbox := h.defs.Parts["inbox"]
	inbox.Tenant = "tenant_id"
	h.defs.Parts["inbox"] = inbox
	_, err := h.db.Exec(`ALTER TABLE notice ADD COLUMN tenant_id TEXT;
 INSERT INTO notice (id,tenant_id,recipient,reference,event_id,event_kind,urgency,title,state) VALUES
 ('one','home','person',1,'a','summary','digest','Immediate','unread'),
 ('two','home','person',2,'b','summary','digest','Second','unread'),
 ('three','home','person',3,'c','summary','digest','Third','unread'),
 ('four','away','person',4,'d','summary','digest','Other tenant','unread'),
 ('five','home','other',5,'e','summary','digest','Other recipient','unread'),
 ('six','home','person',6,'f','urgent','urgent','Other urgency','unread')`)
	if err != nil {
		t.Fatal(err)
	}
	n, err := New(h, Options{DefaultChannels: []string{"email"}})
	if err != nil {
		t.Fatal(err)
	}
	work := notifications.Work{Step: "digest", Recipient: "person", Event: json.RawMessage(`["three","two","four","five","six"]`)}
	for range 2 {
		if err := n.Handle(ctx, work); err != nil {
			t.Fatal(err)
		}
	}
	if len(h.enqueued) != 1 || h.enqueued[0].work.Step != "deliver" {
		t.Fatalf("deliveries = %+v", h.enqueued)
	}
	var text string
	if err := h.db.QueryRow("SELECT detail FROM delivery").Scan(&text); err != nil || text != "Your digest\n#2 Second\n#3 Third" {
		t.Fatalf("digest = %q, %v", text, err)
	}
}

func TestLegacyDigestContinuesPastOnePage(t *testing.T) {
	h := newSQLiteWakeHost(t)
	n, err := New(h, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i <= digestBatchSize; i++ {
		if _, err := h.db.Exec(`INSERT INTO notice (id,recipient,reference,event_id,event_kind,urgency,title,state) VALUES (?1,'person',?1,?1,'summary','digest','summary','unread')`, i); err != nil {
			t.Fatal(err)
		}
	}
	work := notifications.Work{Step: "digest", Recipient: "person"}
	if err := n.Handle(t.Context(), work); err != nil {
		t.Fatal(err)
	}
	if len(h.enqueued) != 1 || h.enqueued[0].work.Step != "digest" || h.enqueued[0].work.Recipient != "person" {
		t.Fatalf("no continuation: %+v", h.enqueued)
	}
	if err := n.Handle(t.Context(), h.enqueued[0].work); err != nil {
		t.Fatal(err)
	}
	var waiting int
	if err := h.db.QueryRow("SELECT count(*) FROM notice WHERE digested_at IS NULL").Scan(&waiting); err != nil || waiting != 0 || len(h.enqueued) != 1 {
		t.Fatalf("waiting = %d, jobs = %d, %v", waiting, len(h.enqueued), err)
	}
}
