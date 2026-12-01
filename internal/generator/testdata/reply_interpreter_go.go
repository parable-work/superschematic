// A reply interpreter other than keywords (#602, #607, D153, D158) end to end
// on fixture-agent-runs-db in Go, run by TestGoReplyInterpreterOnSQLite:
// a reply on a verified user channel that no keyword reads goes to an agent
// run acting for its sender, answers through agents.ReplyTool, and echoes the
// action with UNDO <reference>. Each case runs on SQLite and, when
// AGENTS_TEST_DATABASE_URL is set, on Postgres too, asserting answer parity.
package orm_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
	_ "modernc.org/sqlite"

	"github.com/parable-work/superschematic/runtime/http/go/agents"
	"github.com/parable-work/superschematic/runtime/http/go/notify"
	"github.com/parable-work/superschematic/runtime/http/go/providers"
	"github.com/parable-work/superschematic/runtime/http/go/worker"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
	"github.com/parable-work/superschematic/runtime/schema/go/orchestration"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"

	stubmodel "example.com/runtime-providers/stub-model"

	orm "example.com/schemas/orm/fixture-agent-runs-db"
	types "example.com/schemas/types/go/fixture-agent-runs-db"
)

const (
	phoneBoss     = "+15550100031"
	phoneAnn      = "+15550100032"
	phoneEntered  = "+15550100033"
	phoneCustomer = "+15550100034"
	chatBoss      = "@boss"
)

var system = orm.AsSystem(context.Background())

func must[T any](value T, err error) T {
	if err != nil {
		panic(err)
	}
	return value
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func ptr[T any](v T) *T { return &v }

type channelRelay struct {
	kind string
	mu   sync.Mutex
	sent []struct{ to, text string }
}

func (r *channelRelay) Kind() string { return r.kind }

func (r *channelRelay) Send(_ context.Context, m providers.OutboundMessage) (providers.SendResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = append(r.sent, struct{ to, text string }{m.To, m.Body})
	return providers.SendResult{ProviderMessageID: fmt.Sprintf("%s-%d", r.kind, len(r.sent)), State: providers.DeliveryQueued}, nil
}

func (r *channelRelay) Health(context.Context) (providers.ChannelHealth, error) {
	return providers.ChannelHealth{OK: true}, nil
}

func (r *channelRelay) to(address string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, m := range r.sent {
		if m.to == address {
			out = append(out, m.text)
		}
	}
	return out
}

type instance struct {
	cancel    context.CancelFunc
	done      chan struct{}
	started   time.Time
	ended     time.Time
	cancelled bool
}

type sandbox struct {
	mu        sync.Mutex
	instances map[string]*instance
	ofRun     map[string]string
}

func (s *sandbox) Start(_ context.Context, spec providers.SandboxSpec) (providers.SandboxInstance, error) {
	options := providers.AgentInstanceOptions{Env: spec.Env, Secrets: spec.Secrets, Poll: 50 * time.Millisecond, ApprovalWait: 1500 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	in := &instance{cancel: cancel, done: make(chan struct{}), started: time.Now()}
	id := fmt.Sprintf("%s-%d", spec.RunID, time.Now().UnixNano())
	s.mu.Lock()
	s.instances[id] = in
	s.ofRun[spec.RunID] = id
	s.mu.Unlock()
	go func() {
		defer close(in.done)
		_, _ = providers.RunAgentInstance(ctx, options)
		s.mu.Lock()
		in.ended = time.Now()
		s.mu.Unlock()
	}()
	return providers.SandboxInstance{ID: id, StartedAt: in.started}, nil
}

func (s *sandbox) Cancel(_ context.Context, id string) error {
	s.mu.Lock()
	in, ok := s.instances[id]
	if !ok {
		s.mu.Unlock()
		return errors.New("no such instance")
	}
	select {
	case <-in.done:
		s.mu.Unlock()
		return nil
	default:
	}
	in.cancelled = true
	s.mu.Unlock()
	in.cancel()
	<-in.done
	return nil
}

func (s *sandbox) Status(_ context.Context, id string) (providers.SandboxStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	in, ok := s.instances[id]
	if !ok {
		return providers.SandboxStatus{}, errors.New("no such instance")
	}
	state := providers.SandboxRunning
	select {
	case <-in.done:
		state = providers.SandboxSucceeded
	default:
	}
	if in.cancelled {
		state = providers.SandboxCancelled
	}
	return providers.SandboxStatus{ID: id, State: state}, nil
}

func (s *sandbox) Cost(_ context.Context, id string) (providers.SandboxCost, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	in, ok := s.instances[id]
	if !ok {
		return providers.SandboxCost{}, errors.New("no such instance")
	}
	end := in.ended
	if end.IsZero() {
		end = time.Now()
	}
	return providers.SandboxCost{ID: id, WallSeconds: end.Sub(in.started).Seconds()}, nil
}

func (s *sandbox) allDone() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, in := range s.instances {
		select {
		case <-in.done:
		default:
			return false
		}
	}
	return true
}

func (s *sandbox) stopAll() {
	s.mu.Lock()
	var all []*instance
	for _, in := range s.instances {
		all = append(all, in)
	}
	s.mu.Unlock()
	for _, in := range all {
		in.cancel()
		<-in.done
	}
}

type database interface {
	orm.DatabaseInterface
	Orchestration() orchestration.Host
}

type dialect struct {
	name string
	db   database
	exec func(ctx context.Context, sql string, args ...any) error
}

var arrayLiteral = regexp.MustCompile(`'\{([^}']*)\}'`)

func sqliteWords(text string, args []any) (string, []any) {
	text = strings.ReplaceAll(text, "now()", "strftime('%Y-%m-%dT%H:%M:%fZ', 'now')")
	text = strings.ReplaceAll(text, "::jsonb", "")
	text = arrayLiteral.ReplaceAllStringFunc(text, func(literal string) string {
		inner := strings.Trim(literal, "'{}")
		if inner == "" {
			return "'[]'"
		}
		parts := strings.Split(inner, ",")
		quoted := make([]string, len(parts))
		for i, p := range parts {
			quoted[i] = `"` + p + `"`
		}
		return "'[" + strings.Join(quoted, ",") + "]'"
	})
	for i := 9; i >= 1; i-- {
		text = strings.ReplaceAll(text, fmt.Sprintf("$%d", i), fmt.Sprintf("?%d", i))
	}
	out := make([]any, len(args))
	for i, arg := range args {
		if at, ok := arg.(time.Time); ok {
			out[i] = at.UTC().Format("2006-01-02T15:04:05.000Z")
			continue
		}
		out[i] = arg
	}
	return text, out
}

func openSQLite(t *testing.T) dialect {
	t.Helper()
	ctx := context.Background()
	raw := must(sql.Open("sqlite", orm.SQLiteDSN(filepath.Join(t.TempDir(), "replies.sqlite"))))
	if _, err := raw.ExecContext(ctx, string(must(os.ReadFile("testdata/sqlite.sql")))); err != nil {
		t.Fatalf("apply the SQLite DDL: %v", err)
	}
	db := must(orm.OpenSQLite(ctx, raw))
	t.Cleanup(db.Close)
	return dialect{
		name: "sqlite",
		db:   db,
		exec: func(ctx context.Context, text string, args ...any) error {
			text, args = sqliteWords(text, args)
			_, err := raw.ExecContext(ctx, text, args...)
			return err
		},
	}
}

func openPostgres(t *testing.T) dialect {
	t.Helper()
	target := os.Getenv("AGENTS_TEST_DATABASE_URL")
	ctx := context.Background()
	admin := must(pgxpool.New(ctx, target))
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("reply_interp_%d", time.Now().UnixNano())
	must(admin.Exec(ctx, "CREATE SCHEMA "+schema))
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	cfg := must(pgxpool.ParseConfig(target))
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool := must(pgxpool.NewWithConfig(ctx, cfg))
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, string(must(os.ReadFile("testdata/create.sql")))); err != nil {
		t.Fatalf("apply create.sql: %v", err)
	}
	db := must(orm.ConnectWithPool(pool))
	return dialect{
		name: "postgres",
		db:   db,
		exec: func(ctx context.Context, text string, args ...any) error {
			_, err := pool.Exec(ctx, text, args...)
			return err
		},
	}
}

type world struct {
	t        *testing.T
	d        dialect
	db       database
	host     orchestration.Host
	agents   *agents.Agents
	notifier *notify.Notifier
	sandbox  *sandbox
	sms      *channelRelay
	chat     *channelRelay
	boss     orchestration.Principal
	runs     orchestration.Table
	ids      struct{ a, b, boss, ann, entered, customer string }
}

func newWorld(t *testing.T, open func(*testing.T) dialect) *world {
	t.Helper()
	ctx := context.Background()
	d := open(t)
	db := d.db
	host := db.Orchestration()

	sms := &channelRelay{kind: "sms"}
	chat := &channelRelay{kind: "chat"}
	box := &sandbox{instances: map[string]*instance{}, ofRun: map[string]string{}}
	t.Cleanup(box.stopAll)
	stub := must(stubmodel.Definition().Create(ctx, providers.NewSettings("MODEL", map[string]providers.ConfigValue{}), providers.Context{Slot: "MODEL", Provider: "stub-model", Logger: zap.NewNop()}))
	define := func(name string, iface providers.Interface, value any) providers.Definition {
		return providers.MustDefine(providers.Definition{Name: name, Implements: iface, Create: func(context.Context, providers.Settings, providers.Context) (any, error) { return value, nil }})
	}
	p := must(providers.From(providers.Options{
		Slots:  map[string]providers.Interface{"SANDBOX": providers.Sandbox, "MODEL": providers.Model, "SMS": providers.Channel, "CHAT": providers.Channel},
		Config: map[string]providers.ConfigValue{"SANDBOX": providers.Text("local-sandbox"), "MODEL": providers.Text("stub-model"), "SMS": providers.Text("sms-relay"), "CHAT": providers.Text("chat-relay")},
		Definitions: []providers.Definition{
			define("local-sandbox", providers.Sandbox, box),
			define("stub-model", providers.Model, stub.(providers.ModelProvider)),
			define("sms-relay", providers.Channel, sms),
			define("chat-relay", providers.Channel, chat),
		},
	}))

	// The reply a review's notice takes: close the task, which undo opens again.
	closeAction := notify.ReplyAction{
		Permission: "tasks.write",
		Describe:   "Closed",
		Run: func(rc notify.ReplyContext) (any, error) {
			tx := rc.Tx.(orm.TxInterface)
			id := must(types.ParseIdentityUUID(rc.Notice.SubjectKey))
			before, err := tx.GetTaskRepository().GetOne(rc.Ctx, id, nil)
			if err != nil {
				return nil, err
			}
			closed := "closed"
			if _, err := tx.GetTaskRepository().UpdateOne(rc.Ctx, id, &orm.TaskUpdate{State: &closed}); err != nil {
				return nil, err
			}
			return map[string]any{"state": before.State}, nil
		},
		Undo: func(rc notify.ReplyContext, data json.RawMessage) error {
			var saved struct {
				State string `json:"state"`
			}
			if err := json.Unmarshal(data, &saved); err != nil {
				return err
			}
			tx := rc.Tx.(orm.TxInterface)
			id := must(types.ParseIdentityUUID(rc.Notice.SubjectKey))
			_, err := tx.GetTaskRepository().UpdateOne(rc.Ctx, id, &orm.TaskUpdate{State: &saved.State})
			return err
		},
	}

	n := must(notify.New(host, notify.Options{
		Providers:      p,
		Replies:        map[string]map[string]notify.ReplyAction{"schedules.run": {"close": closeAction}},
		InterpretAgent: "reader",
	}))

	noteTask := agents.Tool{
		Description: "Writes a task's details.",
		InputSchema: map[string]any{"type": "object", "required": []string{"key", "details"}, "properties": map[string]any{"key": map[string]any{"type": "string"}, "details": map[string]any{"type": "string"}}},
		Class:       agents.InternalWrite,
		Run: func(tc agents.ToolContext) (any, error) {
			id := must(types.ParseIdentityUUID(fmt.Sprint(tc.Args["key"])))
			details := fmt.Sprint(tc.Args["details"])
			row, err := tc.Tx.(orm.TxInterface).GetTaskRepository().UpdateOne(tc.Ctx, id, &orm.TaskUpdate{Details: &details})
			if err != nil {
				return nil, err
			}
			return map[string]any{"id": row.Id.String(), "details": row.Details}, nil
		},
	}

	var handler http.Handler = http.NotFoundHandler()
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler.ServeHTTP(w, r) }))
	t.Cleanup(app.Close)
	dispatcher := must(agents.New(host, agents.Options{
		Endpoint:     app.URL + "/api/agents",
		Providers:    p,
		Notifier:     n,
		Tools:        map[string]agents.Tool{"note_task": noteTask, "reply": agents.ReplyTool(n)},
		WatchSeconds: 3600,
	}))
	n.SetAgents(dispatcher)
	handler = dispatcher.Routes(agents.RoutesOptions{})

	defs := host.Orchestration()
	w := &world{
		t: t, d: d, db: db, host: host, agents: dispatcher, notifier: n, sandbox: box, sms: sms, chat: chat,
		runs: orchestration.Table{Part: defs.Parts["runs"]},
	}

	boss := must(db.GetAccountRepository().CreateOne(system, &types.Account{Email: "boss@example.test"})).Id
	ann := must(db.GetAccountRepository().CreateOne(system, &types.Account{Email: "ann@example.test"})).Id
	entered := must(db.GetAccountRepository().CreateOne(system, &types.Account{Email: "temp@example.test"})).Id
	customer := must(db.GetCustomerRepository().CreateOne(system, &types.Customer{Name: "A customer"})).Id
	role := func(name string, permissions, reaches []string) *types.Role {
		return must(db.GetRoleRepository().CreateOne(system, &types.Role{Name: types.IdentitySlug(name), Permissions: permissions, Reaches: reaches}))
	}
	manager := role("manager", []string{"tasks", "agents"}, nil)
	approver := role("approver", []string{"agents.approve"}, nil)
	role("reader-agent", []string{"tasks.read", "tasks.write"}, []string{"TaskNote:task"})
	role("customer", []string{"tasks.read"}, nil)
	for _, g := range []struct {
		user types.IdentityUUID
		role *types.Role
	}{{*boss, manager}, {*entered, manager}, {*ann, approver}} {
		must(db.GetUserRoleGrantRepository().CreateOne(system, &types.UserRoleGrant{User: types.Account{Id: ptr(g.user)}, Role: types.Role{Id: g.role.Id}, GrantedAt: types.TemporalDateTime(time.Now())}))
	}

	w.exec(`INSERT INTO channel_identity (kind, address, principal_kind, principal, trust, verified_at) VALUES ('phone', $1, 'user', $2, 'verified', now())`, phoneBoss, rowrefs.UUIDToDB(boss.String()))
	w.exec(`INSERT INTO channel_identity (kind, address, principal_kind, principal, trust, verified_at) VALUES ('phone', $1, 'user', $2, 'verified', now())`, phoneAnn, rowrefs.UUIDToDB(ann.String()))
	w.exec(`INSERT INTO channel_identity (kind, address, principal_kind, principal, trust, verified_at) VALUES ('phone', $1, 'user', $2, 'entered', now())`, phoneEntered, rowrefs.UUIDToDB(entered.String()))
	w.exec(`INSERT INTO channel_identity (kind, address, principal_kind, principal_table, principal, trust, verified_at) VALUES ('phone', $1, 'party', 'Customer', $2, 'verified', now())`, phoneCustomer, rowrefs.UUIDToDB(customer.String()))
	w.exec(`INSERT INTO channel_identity (kind, address, principal_kind, principal, trust, verified_at) VALUES ('handle', $1, 'user', $2, 'verified', now())`, chatBoss, rowrefs.UUIDToDB(boss.String()))
	w.exec(`INSERT INTO notice_preference (principal, event_kind, urgency, channels) VALUES (NULL, '*', '*', '{sms}')`)
	w.exec(`INSERT INTO channel_trust (channel_kind, level, permissions) VALUES ('sms', 'standard', '{tasks.write}')`)

	recipients := must(json.Marshal([]any{
		map[string]any{"principal": boss.String()},
		map[string]any{"principal": ann.String()},
		map[string]any{"principal": entered.String()},
		map[string]any{"party": map[string]any{"table": "Customer", "key": customer.String()}},
	}))
	w.exec(`INSERT INTO notice_route (name, event_kind, subject_table, recipients) VALUES ('A task review reaches its people', 'schedules.run', 'Task', $1::jsonb)`, string(recipients))

	limit := types.GenericInt64(100000)
	total := must(db.GetAgentBudgetRepository().CreateOne(system, &orm.AgentBudgetCreate{Name: "every agent", BudgetLimit: &limit}))
	must(db.GetAgentControlRepository().CreateOne(system, &orm.AgentControlCreate{Total: &types.AgentBudget{Id: total.Id}, WarnAt: 80}))

	w.boss = orchestration.Principal{Principal: access.Principal{Subject: boss.String(), Kind: access.KindUser}, Permissions: []string{"tasks", "agents"}}
	must(dispatcher.Define(ctx, w.boss, map[string]any{"name": "reader", "role": "reader-agent", "tools": []string{"reply", "note_task"}}))

	a := must(db.GetTaskRepository().CreateOne(system, &orm.TaskCreate{Title: "Pump overhaul", Details: "replace the pump seal", State: "open"})).Id.String()
	b := must(db.GetTaskRepository().CreateOne(system, &orm.TaskCreate{Title: "Pump spare", Details: "a pump in storage", State: "open"})).Id.String()
	// Grant customer read access to task a so customer receives task a's notice.
	_, _, err := host.IssueGrant(system, access.IssueGrantInput{Holder: customer.String(), HolderKind: "party", Role: "customer", TargetType: "Task", TargetID: a})
	check(t, err)

	w.ids.a, w.ids.b, w.ids.boss, w.ids.ann, w.ids.entered, w.ids.customer = a, b, boss.String(), ann.String(), entered.String(), customer.String()
	return w
}

func (w *world) exec(sql string, args ...any) {
	w.t.Helper()
	if err := w.d.exec(context.Background(), sql, args...); err != nil {
		w.t.Fatalf("%s on %s: %v", sql, w.d.name, err)
	}
}

func (w *world) drain() {
	w.t.Helper()
	ctx := context.Background()
	for round := 0; round < 50; round++ {
		handled := 0
		for _, queue := range []worker.Queue{w.notifier.WorkerQueue(), w.agents.WorkerQueue()} {
			claims := must(queue.Claim(ctx, 20, time.Minute))
			for _, claim := range claims {
				if err := claim.Handle(ctx); err != nil {
					w.t.Fatalf("the %s queue's message %s: %v", queue.Name, claim.ID, err)
				}
				check(w.t, queue.Complete(ctx, claim.ID, claim.Token))
				handled++
			}
		}
		if handled == 0 {
			return
		}
	}
	w.t.Fatal("the queues did not drain")
}

func (w *world) until(cond func() bool) {
	w.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			w.t.Fatal("timed out")
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func (w *world) review(taskKey string) map[string]int64 {
	w.t.Helper()
	ctx := context.Background()
	check(w.t, w.host.Transaction(ctx, func(h notifications.Host) error {
		_, err := w.notifier.FromBehaviorEvent(ctx, h, "Task", "schedules", notify.BehaviorEvent{Kind: "run", Key: taskKey, Payload: map[string]any{}})
		return err
	}))
	w.drain()
	out := map[string]int64{}
	for who, id := range map[string]string{"boss": w.ids.boss, "ann": w.ids.ann, "entered": w.ids.entered, "customer": w.ids.customer} {
		notices := must(w.notifier.Inbox(ctx, notify.RecipientRef{Kind: "user", ID: id}, nil, 50))
		for _, n := range notices {
			if n.SubjectKey == taskKey {
				out[who] = n.Reference
			}
		}
	}
	return out
}

func (w *world) replyRow(id string) *types.Reply {
	w.t.Helper()
	return must(w.db.GetReplyRepository().GetOne(system, must(types.ParseIdentityUUID(id)), nil))
}

func (w *world) noticeRow(id string) *types.Notice {
	w.t.Helper()
	return must(w.db.GetNoticeRepository().GetOne(system, must(types.ParseIdentityUUID(id)), nil))
}

func (w *world) taskRow(id string) *types.Task {
	w.t.Helper()
	return must(w.db.GetTaskRepository().GetOne(system, must(types.ParseIdentityUUID(id)), nil))
}

func (w *world) replyRuns() []orchestration.Row {
	return must(orchestration.Find(context.Background(), w.host, w.runs.Where().Eq("trigger", agents.TriggerReply), w.runs.C("createdAt"), 100))
}

func (w *world) answered(replyID string) {
	w.t.Helper()
	w.drain()
	w.until(func() bool {
		for _, r := range w.replyRuns() {
			if r.Object("input")["reply"] == replyID {
				return true
			}
		}
		return false
	})
	w.until(w.sandbox.allDone)
	w.exec(`UPDATE agent_run_request_queue SET due_at = now() WHERE step = 'watch' AND state = 'ready'`)
	w.drain()
	w.until(func() bool { return w.replyRow(replyID).Outcome != "interpreting" })
}

func replyInterpreterCases(t *testing.T, open func(*testing.T) dialect) map[string]any {
	ctx := context.Background()
	answers := map[string]any{}

	t.Run("a reply no keyword reads is read by an agent run that acts for its sender, and its action is repeated back with an undo", func(t *testing.T) {
		w := newWorld(t, open)
		refs := w.review(w.ids.a)
		outcome := must(w.notifier.Reply(ctx, notify.ReplyInput{Channel: "sms", From: phoneBoss, Body: `call reply {"verb":"close"}`}))
		if outcome.Outcome != "interpreting" || outcome.Principal == nil || outcome.Principal.Kind != "user" || outcome.Principal.ID != w.ids.boss {
			t.Fatalf("unexpected outcome: %+v", outcome)
		}
		initial := w.replyRow(outcome.Reply)
		if initial.ChannelKind != "sms" || initial.Interpreter != "agent:reader" || initial.Outcome != "interpreting" || initial.Reference == nil || int64(*initial.Reference) != refs["boss"] {
			t.Fatalf("unexpected initial reply row: %+v", initial)
		}
		w.answered(outcome.Reply)
		runs := w.replyRuns()
		if len(runs) != 1 {
			t.Fatalf("expected 1 reply run, got %d", len(runs))
		}
		run := runs[0]
		if run.Str("trigger") != agents.TriggerReply || run.Str("triggerTable") != "Task" || run.Str("triggerKey") != w.ids.a || run.Str("actingForKind") != "user" || run.Str("actingFor") != w.ids.boss || run.Str("status") != "done" {
			t.Fatalf("unexpected run row: %+v", run)
		}
		if got := run.Object("input")["reply"]; got != outcome.Reply {
			t.Fatalf("run.input.reply = %v, want %s", got, outcome.Reply)
		}
		if state := w.taskRow(w.ids.a).State; state != "closed" {
			t.Fatalf("task state = %q, want closed", state)
		}
		notice := w.noticeRow(outcome.Notice)
		if notice.State != "done" {
			t.Fatalf("notice state = %q, want done", notice.State)
		}
		done := w.replyRow(outcome.Reply)
		if done.Interpreter != "agent:reader" || done.Verb != "close" || done.Outcome != "done" {
			t.Fatalf("unexpected done reply row: %+v", done)
		}
		wantEcho := fmt.Sprintf("Closed %d: %s. Reply UNDO %d to undo.", refs["boss"], notice.Title, refs["boss"])
		if !slices.Contains(w.sms.to(phoneBoss), wantEcho) {
			t.Fatalf("expected echo %q in %v", wantEcho, w.sms.to(phoneBoss))
		}
		undone := must(w.notifier.Reply(ctx, notify.ReplyInput{Channel: "sms", From: phoneBoss, Body: fmt.Sprintf("undo %d", refs["boss"])}))
		if undone.Outcome != "done" || undone.Verb != "undo" {
			t.Fatalf("undo outcome = %+v", undone)
		}
		if state := w.taskRow(w.ids.a).State; state != "open" {
			t.Fatalf("task state after undo = %q, want open", state)
		}
		answers["interpret"] = map[string]any{
			"initial": []any{initial.ChannelKind, initial.Interpreter, initial.Outcome},
			"run":     []any{run.Str("trigger"), run.Str("triggerTable"), run.Str("actingForKind"), run.Str("status")},
			"done":    []any{done.Interpreter, done.Verb, done.Outcome, notice.State},
			"undone":  []any{undone.Outcome, undone.Verb, w.taskRow(w.ids.a).State},
		}
	})

	t.Run("an inline reference selects its notice when multiple notices wait, and ack works through the reply tool", func(t *testing.T) {
		w := newWorld(t, open)
		refsA := w.review(w.ids.a)
		refsB := w.review(w.ids.b)
		ambig := must(w.notifier.Reply(ctx, notify.ReplyInput{Channel: "sms", From: phoneBoss, Body: `call reply {"verb":"ack"}`}))
		if ambig.Outcome != "ambiguous" {
			t.Fatalf("expected ambiguous without #ref, got %+v", ambig)
		}
		// Inline #ref selects notice B among multiple waiting notices.
		body := fmt.Sprintf(`call reply {"verb":"ack","note":"please handle #%d."}`, refsB["boss"])
		outcome := must(w.notifier.Reply(ctx, notify.ReplyInput{Channel: "sms", From: phoneBoss, Body: body}))
		if outcome.Outcome != "interpreting" {
			t.Fatalf("expected interpreting with #%d, got %+v", refsB["boss"], outcome)
		}
		w.answered(outcome.Reply)
		noticeB := w.noticeRow(outcome.Notice)
		if int64(noticeB.Reference) != refsB["boss"] || noticeB.State != "acknowledged" {
			t.Fatalf("unexpected noticeB: ref=%d state=%s", noticeB.Reference, noticeB.State)
		}
		done := w.replyRow(outcome.Reply)
		if done.Verb != "ack" || done.Outcome != "done" {
			t.Fatalf("unexpected ack reply: %+v", done)
		}
		wantEcho := fmt.Sprintf("Acknowledged %d: %s. Reply UNDO %d to undo.", refsB["boss"], noticeB.Title, refsB["boss"])
		if !slices.Contains(w.sms.to(phoneBoss), wantEcho) {
			t.Fatalf("expected echo %q in %v", wantEcho, w.sms.to(phoneBoss))
		}
		undone := must(w.notifier.Reply(ctx, notify.ReplyInput{Channel: "sms", From: phoneBoss, Body: fmt.Sprintf("undo %d", refsB["boss"])}))
		if undone.Outcome != "done" || undone.Verb != "undo" {
			t.Fatalf("undo ack outcome = %+v", undone)
		}
		answers["inline_ref"] = map[string]any{
			"refs":      []int64{refsA["boss"], refsB["boss"]},
			"ambiguous": ambig.Outcome,
			"ack":       []any{done.Verb, done.Outcome, noticeB.State},
			"afterUndo": w.noticeRow(outcome.Notice).State,
		}
	})

	t.Run("keywords stay the default, and an entered or non-user sender is not interpreted", func(t *testing.T) {
		w := newWorld(t, open)
		refs := w.review(w.ids.a)
		keyword := must(w.notifier.Reply(ctx, notify.ReplyInput{Channel: "sms", From: phoneBoss, Body: fmt.Sprintf("close %d", refs["boss"])}))
		if keyword.Outcome != "done" || keyword.Verb != "close" || w.replyRow(keyword.Reply).Interpreter != "keyword" {
			t.Fatalf("keyword reply = %+v", keyword)
		}
		entered := must(w.notifier.Reply(ctx, notify.ReplyInput{Channel: "sms", From: phoneEntered, Body: "please shut it"}))
		if entered.Outcome != "refused" || w.replyRow(entered.Reply).Interpreter != "keyword" {
			t.Fatalf("entered reply = %+v", entered)
		}
		party := must(w.notifier.Reply(ctx, notify.ReplyInput{Channel: "sms", From: phoneCustomer, Body: "please shut it"}))
		if party.Outcome != "refused" || w.replyRow(party.Reply).Interpreter != "keyword" {
			t.Fatalf("party reply = %+v", party)
		}
		if len(w.replyRuns()) != 0 {
			t.Fatalf("expected 0 reply runs, got %d", len(w.replyRuns()))
		}
		answers["guards"] = map[string]any{
			"keyword": []string{keyword.Outcome, w.replyRow(keyword.Reply).Interpreter},
			"entered": []string{entered.Outcome, w.replyRow(entered.Reply).Interpreter},
			"party":   []string{party.Outcome, w.replyRow(party.Reply).Interpreter},
			"runs":    len(w.replyRuns()),
		}
	})

	t.Run("the run holds its sender's permissions, respects channel trust, and ends refused when it does not act", func(t *testing.T) {
		w := newWorld(t, open)
		refs := w.review(w.ids.a)

		// Ann lacks tasks.write: reply tool refuses and commits refusal on SQLite.
		ann := must(w.notifier.Reply(ctx, notify.ReplyInput{Channel: "sms", From: phoneAnn, Body: `call reply {"verb":"close"}`}))
		w.answered(ann.Reply)
		annRow := w.replyRow(ann.Reply)
		wantAnnDetail := fmt.Sprintf("You may not close %d.", refs["ann"])
		if annRow.Outcome != "refused" || annRow.Detail != wantAnnDetail {
			t.Fatalf("ann reply = %+v, want refused %q", annRow, wantAnnDetail)
		}
		if w.taskRow(w.ids.a).State != "open" {
			t.Fatal("task a closed despite Ann lacking permission")
		}
		if !slices.Contains(w.sms.to(phoneAnn), wantAnnDetail) {
			t.Fatalf("Ann not echoed %q: %v", wantAnnDetail, w.sms.to(phoneAnn))
		}

		// Boss on low-trust channel (chat has no channel_trust row -> low): refused by channel trust.
		lowTrustBody := fmt.Sprintf(`call reply {"verb":"close","note":"for #%d."}`, refs["boss"])
		lowTrust := must(w.notifier.Reply(ctx, notify.ReplyInput{Channel: "chat", From: chatBoss, Body: lowTrustBody}))
		w.answered(lowTrust.Reply)
		lowRow := w.replyRow(lowTrust.Reply)
		wantLowDetail := "A reply by chat may not close: its trust is low. Use the app."
		if lowRow.Outcome != "refused" || lowRow.Detail != wantLowDetail {
			t.Fatalf("low-trust reply = %+v, want refused %q", lowRow, wantLowDetail)
		}
		if !slices.Contains(w.chat.to(chatBoss), wantLowDetail) {
			t.Fatalf("chat not echoed %q: %v", wantLowDetail, w.chat.to(chatBoss))
		}

		// Boss's run attempts to write out-of-scope task b and never calls reply:
		// finish -> ReplyRunEnded marks reply refused and tells Boss.
		wide := must(w.notifier.Reply(ctx, notify.ReplyInput{Channel: "sms", From: phoneBoss, Body: fmt.Sprintf(`call note_task {"key":"%s","details":"moved"}`, w.ids.b)}))
		w.answered(wide.Reply)
		if details := w.taskRow(w.ids.b).Details; details != "a pump in storage" {
			t.Fatalf("task b mutated out of scope: %q", details)
		}
		wideRow := w.replyRow(wide.Reply)
		if wideRow.Outcome != "refused" || wideRow.Detail != "the interpreter did not act on it" {
			t.Fatalf("wide reply = %+v", wideRow)
		}
		wantUnacted := fmt.Sprintf("Your reply was not acted on (%d). Reply with a word it takes, or use the app.", refs["boss"])
		bossTexts := w.sms.to(phoneBoss)
		if len(bossTexts) == 0 || bossTexts[len(bossTexts)-1] != wantUnacted {
			t.Fatalf("last boss SMS = %v, want %q", bossTexts, wantUnacted)
		}

		// Paused interpreter agent: refuseRun -> ReplyRunEnded marks reply refused.
		check(t, w.agents.Pause(ctx, w.boss, "reader", "maintenance"))
		paused := must(w.notifier.Reply(ctx, notify.ReplyInput{Channel: "sms", From: phoneBoss, Body: `call reply {"verb":"close"}`}))
		w.drain()
		pausedRow := w.replyRow(paused.Reply)
		if pausedRow.Outcome != "refused" || !strings.HasPrefix(pausedRow.Detail, "the interpreter's run ended paused") {
			t.Fatalf("paused reply = %+v", pausedRow)
		}

		answers["refusals"] = map[string]any{
			"ann":      []string{annRow.Outcome, annRow.Detail},
			"lowTrust": []string{lowRow.Outcome, lowRow.Detail},
			"wide":     []string{wideRow.Outcome, wideRow.Detail, w.taskRow(w.ids.b).Details},
			"paused":   []string{pausedRow.Outcome, pausedRow.Detail},
		}
	})

	return answers
}

func TestReplyInterpreterOnSQLite(t *testing.T) {
	var answers [2]map[string]any
	t.Run("sqlite", func(t *testing.T) { answers[0] = replyInterpreterCases(t, openSQLite) })
	if os.Getenv("AGENTS_TEST_DATABASE_URL") == "" {
		t.Log("set AGENTS_TEST_DATABASE_URL to run the same cases on Postgres")
		return
	}
	t.Run("postgres", func(t *testing.T) { answers[1] = replyInterpreterCases(t, openPostgres) })
	names := make([]string, 0, len(answers[0]))
	for name := range answers[0] {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		sqliteJSON, _ := json.MarshalIndent(answers[0][name], "", " ")
		postgresJSON, _ := json.MarshalIndent(answers[1][name], "", " ")
		if string(sqliteJSON) != string(postgresJSON) {
			t.Errorf("%s: SQLite and Postgres differ\nsqlite:   %s\npostgres: %s", name, sqliteJSON, postgresJSON)
		}
	}
	if !t.Failed() {
		t.Logf("SQLite and Postgres answered %d cases alike", len(names))
	}
}
