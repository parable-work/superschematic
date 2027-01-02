package ormgen

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/testpaths"
)

// behaviorReachFixture is the DB service whose @audience table composes
// behaviors (D156, D103): a Task its owner keeps private or shows to the
// principals it names, whose status is a Workflow and which holds a
// conversation, as tsgen's TestAudienceBehaviorsEndToEnd runs it.
const behaviorReachFixture = "fixture-audience-behaviors-db"

// behaviorReachORMCases are the cases behaviorReachORMTest runs over
// fixture-audience-behaviors-db, by name: tsgen's audience_behaviors.test.ts
// holds the TypeScript repositories to the first three and the last four,
// and the Rust repositories' audience_rules.rs runs them all.
var behaviorReachORMCases = []string{
	"a private row's and a named row's behaviors are not found for a user outside their audience, and write nothing",
	"a private row's behaviors answer its owner",
	"a named row's behaviors answer the principals it names",
	"a party whose grant reaches the row runs its behaviors, and one whose grant reaches another row finds it not there",
	"an agent run reads a read-only row's conversation, and its moves and posts are not found",
	"pick answers a user no runner it does not see",
	"a pick keeps to whom its reads keep to, and a behavior caller alone keeps the pick to the runners it sees",
	"pick chooses among the runners its caller sees",
	"a ref block names a row its caller reads, and none it is kept from",
}

// TestBehaviorOperationsKeepToTheCallerOnPostgres holds the generated Go
// ORM's behavior operations on a held table to the caller's reach (D156,
// D180), as #554 holds the TypeScript repositories': under WithPrincipal,
// a Workflow transition and a Comments post, edit, delete and list of a
// row the caller does not see, or for one that writes may not write, is
// ErrNotFound before the core runs, wrapping the core's not_found of a row
// no live row holds, which a route answers 404, and writes nothing, as
// UpdateOne and DeleteOne are. A private row answers its owner, a named
// row the principals it names, a party the row its grant names, and an
// agent run with read-only access its conversation's reads alone. Pool's
// pick, an operation of the table as a whole, chooses among the runners
// its caller sees, by audience, team and grant, and is told of no other
// (#1260). It loads
// fixture-audience-behaviors-db with the core's registry, generates its Go
// types, ORM and DDL into a temporary tree, and runs behaviorReachORMTest
// on the Postgres at SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL; every case
// must pass. The module links the core's static archive, which
// scripts/rules-archive.sh stages; the test skips without it, without the
// database and in -short mode.
func TestBehaviorOperationsKeepToTheCallerOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated ORM's behavior operations under per-record access in -short mode")
	}
	dsn := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run the generated ORM's behavior operations under per-record access against Postgres")
	}
	paths := testpaths.Local(t)
	archive := filepath.Join(paths.RulesGo, "lib", runtime.GOOS+"_"+runtime.GOARCH, "libsuperschematic_rules.a")
	if _, err := os.Stat(archive); err != nil {
		t.Skipf("the behaviors' core's archive is not staged at %s: run scripts/rules-archive.sh (make rules-archive)", archive)
	}
	ormDir := generateBehaviorORMModule(t, paths, behaviorReachFixture)
	if err := os.WriteFile(filepath.Join(ormDir, "behavior_reach_test.go"), []byte(behaviorReachORMTest), 0o644); err != nil {
		t.Fatalf("write the reach test: %v", err)
	}
	out := runORMModule(t, ormDir)
	for _, name := range behaviorReachORMCases {
		if want := "--- PASS: TestBehaviorOperationsKeepToTheCaller/" + strings.ReplaceAll(name, " ", "_"); !strings.Contains(out, want) {
			t.Errorf("the generated module's test did not pass %q:\n%s", name, out)
		}
	}
}

// behaviorReachORMTest is the generated module's test: tasks written with
// no principal, which reads and writes every row, a named row's audience
// set with SQL, then each behavior called under a principal, with the rows
// read back past the repositories with SQL.
const behaviorReachORMTest = `package orm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	types "example.com/schemas/types/go/fixture-audience-behaviors-db"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	rules "github.com/parable-work/superschematic/runtime/rules/go"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
)

func TestBehaviorOperationsKeepToTheCaller(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run the behavior operations against Postgres")
	}
	createSQL, err := os.ReadFile("testdata/create.sql")
	if err != nil {
		t.Fatalf("read create.sql: %v", err)
	}
	background := context.Background()
	base, err := pgxpool.New(background, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer base.Close()
	schema := fmt.Sprintf("ormgen_behavior_reach_%d", time.Now().UnixNano())
	if _, err := base.Exec(background, "CREATE SCHEMA "+schema); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	defer func() { _, _ = base.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") }()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse database URL: %v", err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(background, cfg)
	if err != nil {
		t.Fatalf("connect schema pool: %v", err)
	}
	if _, err := pool.Exec(background, string(createSQL)); err != nil {
		pool.Close()
		t.Fatalf("apply create.sql: %v", err)
	}
	db, err := ConnectWithPool(pool)
	if err != nil {
		pool.Close()
		t.Fatalf("connect generated orm: %v", err)
	}
	defer db.Close()

	id := func(t *testing.T, u uuid.UUID) types.IdentityUUID {
		t.Helper()
		parsed, err := types.ParseIdentityUUID(u.String())
		if err != nil {
			t.Fatalf("an id: %v", err)
		}
		return parsed
	}
	alice, bob, carol := uuid.New(), uuid.New(), uuid.New()
	// No principal: the writes that set the rows up read and write every
	// row, as a job's do.
	setup := WithUserID(background, id(t, alice))
	as := func(principal access.Principal) context.Context {
		return WithPrincipal(background, principal)
	}
	asUser := func(who uuid.UUID) context.Context {
		return as(access.Principal{Subject: who.String(), Kind: access.KindUser})
	}
	task := func(t *testing.T, title, audience, agents string) types.IdentityUUID {
		t.Helper()
		row, err := db.Task.CreateOne(setup, &TaskCreate{Title: title, Owner: id(t, alice), Audience: audience, AgentAccess: agents})
		if err != nil {
			t.Fatalf("create the task %s: %v", title, err)
		}
		return *row.Id
	}
	// A named row's audience is set past the repositories, so the rows a
	// case reaches need no list written through the core.
	named := func(t *testing.T, title string, who uuid.UUID) types.IdentityUUID {
		t.Helper()
		key := task(t, title, "private", "followRole")
		if _, err := pool.Exec(background, "UPDATE task SET audience = 'named', audience_named = ARRAY[$1::uuid] WHERE id = $2", who, key.ToUUID()); err != nil {
			t.Fatalf("name %s on %s: %v", who, title, err)
		}
		return key
	}
	status := func(t *testing.T, key types.IdentityUUID) string {
		t.Helper()
		var state string
		if err := pool.QueryRow(background, "SELECT status FROM task WHERE id = $1", key.ToUUID()).Scan(&state); err != nil {
			t.Fatalf("read the status: %v", err)
		}
		return state
	}
	// The bodies of a row's messages, read past the repositories.
	bodies := func(t *testing.T, key types.IdentityUUID) []string {
		t.Helper()
		rows, err := pool.Query(background, "SELECT coalesce(body, '') FROM task_comments_messages WHERE task_id = $1 ORDER BY created_at, message", key.ToUUID())
		if err != nil {
			t.Fatalf("read the messages: %v", err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var body string
			if err := rows.Scan(&body); err != nil {
				t.Fatal(err)
			}
			out = append(out, body)
		}
		return out
	}
	// The core's not_found of a row no live row holds, wrapped in
	// ErrNotFound, which a route answers 404.
	notFound := func(t *testing.T, what string, err error) {
		t.Helper()
		refusal, ok := rules.AsRefusal(err)
		if !errors.Is(err, ErrNotFound) || !ok || refusal.Code != rules.CodeNotFound || refusal.Status != 404 {
			t.Fatalf("%s: %v, want ErrNotFound and the core's not_found", what, err)
		}
	}
	// Every behavior call of key as ctx's caller, a list of the
	// conversation among them, and an update and a delete, is not found,
	// message the id of a message on it.
	refused := func(t *testing.T, ctx context.Context, key types.IdentityUUID, message int64) {
		t.Helper()
		_, err := db.Task.Status().Transition(ctx, key, TaskStatusTransitionParams{To: TaskStatusStateDone})
		notFound(t, "transition", err)
		_, err = db.Task.Comments().Post(ctx, key, TaskCommentsPostParams{Body: "Can I see this?"})
		notFound(t, "post", err)
		body := "Mine now"
		_, err = db.Task.Comments().Edit(ctx, key, TaskCommentsEditParams{Message: message, Body: &body})
		notFound(t, "edit", err)
		_, err = db.Task.Comments().DeleteMessage(ctx, key, TaskCommentsDeleteMessageParams{Message: message})
		notFound(t, "delete a message", err)
		_, err = db.Task.Comments().ListMessages(ctx, key, TaskCommentsListMessagesParams{})
		notFound(t, "list the messages", err)
		title := "Mine now"
		if _, err := db.Task.UpdateOne(ctx, key, &TaskUpdate{Title: &title}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("update: %v, want ErrNotFound", err)
		}
		if err := db.Task.DeleteOne(ctx, key); !errors.Is(err, ErrNotFound) {
			t.Fatalf("delete: %v, want ErrNotFound", err)
		}
	}
	// A transition, a post, an edit and a delete of the message posted,
	// and a list, of key as ctx's caller, author, which the row answers.
	answers := func(t *testing.T, ctx context.Context, key types.IdentityUUID, author string) {
		t.Helper()
		moved, err := db.Task.Status().Transition(ctx, key, TaskStatusTransitionParams{To: TaskStatusStateDone})
		if err != nil {
			t.Fatalf("transition: %v", err)
		}
		if moved.From != TaskStatusStateOpen || moved.To != TaskStatusStateDone {
			t.Fatalf("transition moved %s to %s", moved.From, moved.To)
		}
		posted, err := db.Task.Comments().Post(ctx, key, TaskCommentsPostParams{Body: "Done on Tuesday."})
		if err != nil {
			t.Fatalf("post: %v", err)
		}
		if posted.Author != author {
			t.Fatalf("the message's author is %q, want %q", posted.Author, author)
		}
		body := "Done on Wednesday."
		if _, err := db.Task.Comments().Edit(ctx, key, TaskCommentsEditParams{Message: posted.Id, Body: &body}); err != nil {
			t.Fatalf("edit: %v", err)
		}
		page, err := db.Task.Comments().ListMessages(ctx, key, TaskCommentsListMessagesParams{})
		if err != nil {
			t.Fatalf("list the messages: %v", err)
		}
		if len(page.Items) != 1 || page.Items[0].Id != posted.Id || page.Items[0].Body != body {
			t.Fatalf("the conversation lists %+v", page.Items)
		}
		if _, err := db.Task.Comments().DeleteMessage(ctx, key, TaskCommentsDeleteMessageParams{Message: posted.Id}); err != nil {
			t.Fatalf("delete the message: %v", err)
		}
	}
	// A message the setup posts, as the row's owner, which no reach holds.
	post := func(t *testing.T, key types.IdentityUUID) int64 {
		t.Helper()
		posted, err := db.Task.Comments().Post(setup, key, TaskCommentsPostParams{Body: "First."})
		if err != nil {
			t.Fatalf("post the first message: %v", err)
		}
		return posted.Id
	}

	t.Run("a private row's and a named row's behaviors are not found for a user outside their audience, and write nothing", func(t *testing.T) {
		mine := task(t, "Renew passport", "private", "followRole")
		bobs := named(t, "Book flights", bob)
		for _, key := range []types.IdentityUUID{mine, bobs} {
			// The first message a post would hold: the reach is checked
			// before the core reads the conversation.
			refused(t, asUser(carol), key, 1)
			if status(t, key) != "open" {
				t.Fatal("a transition the caller may not make moved the row")
			}
			if got := bodies(t, key); len(got) != 0 {
				t.Fatalf("a post the caller may not make wrote: %v", got)
			}
		}
	})

	t.Run("a private row's behaviors answer its owner", func(t *testing.T) {
		key := task(t, "Renew passport", "private", "followRole")
		answers(t, asUser(alice), key, fmt.Sprint(id(t, alice)))
		if status(t, key) != "done" {
			t.Fatal("the owner's transition did not move the row")
		}
	})

	t.Run("a named row's behaviors answer the principals it names", func(t *testing.T) {
		key := named(t, "Book flights", bob)
		answers(t, asUser(bob), key, fmt.Sprint(id(t, bob)))
		if status(t, key) != "done" {
			t.Fatal("the named principal's transition did not move the row")
		}
	})

	t.Run("a party whose grant reaches the row runs its behaviors, and one whose grant reaches another row finds it not there", func(t *testing.T) {
		reached, other := task(t, "Fix the gate", "everyone", "followRole"), task(t, "Paint the fence", "everyone", "followRole")
		message := post(t, other)
		party := uuid.New()
		asParty := as(access.Principal{
			Subject: party.String(),
			Kind:    access.KindParty,
			Grants:  []access.GrantReach{{ID: "g1", TargetType: "Task", TargetID: reached.String()}},
		})
		answers(t, asParty, reached, fmt.Sprint(id(t, party)))
		refused(t, asParty, other, message)
		if status(t, other) != "open" || len(bodies(t, other)) != 1 {
			t.Fatal("a call the party's grant does not reach wrote")
		}
	})

	t.Run("an agent run reads a read-only row's conversation, and its moves and posts are not found", func(t *testing.T) {
		key := task(t, "Water the plants", "everyone", "readOnly")
		message := post(t, key)
		asAgent := as(access.Principal{
			Subject:   uuid.New().String(),
			Kind:      access.KindAgent,
			ActingFor: &access.ActingFor{Kind: access.KindUser, Subject: alice.String()},
		})
		page, err := db.Task.Comments().ListMessages(asAgent, key, TaskCommentsListMessagesParams{})
		if err != nil {
			t.Fatalf("list the messages: %v", err)
		}
		if len(page.Items) != 1 || page.Items[0].Id != message {
			t.Fatalf("the conversation lists %+v", page.Items)
		}
		_, err = db.Task.Status().Transition(asAgent, key, TaskStatusTransitionParams{To: TaskStatusStateDone})
		notFound(t, "transition", err)
		_, err = db.Task.Comments().Post(asAgent, key, TaskCommentsPostParams{Body: "On it."})
		notFound(t, "post", err)
		if status(t, key) != "open" || len(bodies(t, key)) != 1 {
			t.Fatal("a write the agent run may not make wrote")
		}
	})

	t.Run("pick answers a user no runner it does not see", func(t *testing.T) {
		runner, err := db.Runner.CreateOne(setup, &RunnerCreate{Owner: id(t, alice), Rank: 1})
		if err != nil {
			t.Fatalf("create a private runner: %v", err)
		}
		pick := func(t *testing.T, ctx context.Context) *RunnerPoolPickMember {
			t.Helper()
			picked, err := db.Runner.Pool().Pick(ctx, RunnerPoolPickParams{})
			if err != nil {
				t.Fatalf("pick: %v", err)
			}
			return picked.Member
		}
		if member := pick(t, asUser(bob)); member != nil {
			t.Fatalf("pick for a user outside the runner's audience = %+v, want no member", member)
		}
		for _, ctx := range []context.Context{asUser(alice), setup} {
			if member := pick(t, ctx); member == nil || member.Key != runner.Id.String() {
				t.Fatalf("pick = %+v, want the runner %s", member, runner.Id)
			}
		}
	})

	t.Run("a pick keeps to whom its reads keep to, and a behavior caller alone keeps the pick to the runners it sees", func(t *testing.T) {
		// The private runner of rank 1, then one a team is named on, one
		// everyone but an agent run sees and one everyone sees. A pick answers
		// the best of those its caller sees (#1260): the principal the reads
		// keep to, or with none whom the behaviors run as, whose reads still
		// list every runner.
		team := uuid.New()
		var keys []types.IdentityUUID
		for rank := int64(2); rank <= 4; rank++ {
			input := &RunnerCreate{Owner: id(t, alice), Rank: types.GenericInt64(rank), Audience: "everyone"}
			if rank == 2 {
				input.Audience, input.AudienceNamed = "named", []types.IdentityUUID{id(t, team)}
			}
			if rank == 3 {
				input.AgentAccess = "none"
			}
			row, err := db.Runner.CreateOne(setup, input)
			if err != nil {
				t.Fatalf("create the runner of rank %d: %v", rank, err)
			}
			keys = append(keys, *row.Id)
		}
		named := func(ctx context.Context, caller rules.Caller) context.Context { return WithBehaviorCaller(ctx, caller) }
		user := rules.Caller{Subject: fmt.Sprint(id(t, bob))}
		member := rules.Caller{Subject: fmt.Sprint(id(t, bob)), Teams: []string{team.String()}}
		for _, c := range []struct {
			who         string
			ctx         context.Context
			sees, picks int
		}{
			{"no caller", background, 4, 1},
			{"the system actor", AsSystem(background), 4, 1},
			{"a behavior caller that names no one", named(background, rules.Caller{Permissions: []string{"runners"}}), 4, 1},
			{"a behavior caller alone", named(background, user), 4, 3},
			{"a behavior caller on the system actor's repositories", named(AsSystem(background), user), 4, 3},
			{"a behavior caller named as the system actor", named(background, rules.Caller{Subject: fmt.Sprint(SystemActorID)}), 4, 3},
			{"a behavior caller in the team", named(background, member), 4, 2},
			{"an agent run that acts for the owner", named(background, rules.Caller{Subject: uuid.New().String(), Kind: "agent", ActingFor: alice.String(), ActingForKind: "user"}), 4, 1},
			{"an agent run that acts for a user", named(background, rules.Caller{Subject: uuid.New().String(), Kind: "agent", ActingFor: bob.String()}), 4, 4},
			{"a user id alone", WithUserID(background, id(t, bob)), 4, 3},
			{"the principal", asUser(bob), 2, 3},
			{"the principal and the owner as the behavior caller", named(asUser(bob), rules.Caller{Subject: alice.String()}), 2, 3},
			{"the principal and a behavior caller in the team", named(asUser(bob), member), 2, 3},
		} {
			rows, _, err := db.Runner.FindMany(c.ctx, nil, &RunnerFindOptions{Fields: RunnerFields{}.All()})
			if err != nil {
				t.Fatalf("list the runners under %s: %v", c.who, err)
			}
			if len(rows) != c.sees {
				t.Errorf("a read under %s lists %d runners, want %d", c.who, len(rows), c.sees)
			}
			picked, err := db.Runner.Pool().Pick(c.ctx, RunnerPoolPickParams{})
			if err != nil {
				t.Fatalf("pick under %s: %v", c.who, err)
			}
			if picked.Member == nil || picked.Member.Order == nil || int(*picked.Member.Order) != c.picks {
				t.Errorf("pick under %s = %+v, want the runner of rank %d", c.who, picked.Member, c.picks)
			}
		}
		for _, key := range keys {
			if err := db.Runner.DeleteOne(setup, key); err != nil {
				t.Fatalf("delete the runner %s: %v", key, err)
			}
		}
	})

	t.Run("pick chooses among the runners its caller sees", func(t *testing.T) {
		// Beside the private runner of rank 1: one a team is named on, then
		// one everyone sees, then another.
		team := uuid.New()
		runner := func(rank int64, audience string, named ...uuid.UUID) types.IdentityUUID {
			t.Helper()
			input := &RunnerCreate{Owner: id(t, alice), Rank: types.GenericInt64(rank), Audience: audience}
			for _, who := range named {
				input.AudienceNamed = append(input.AudienceNamed, id(t, who))
			}
			row, err := db.Runner.CreateOne(setup, input)
			if err != nil {
				t.Fatalf("create the runner of rank %d: %v", rank, err)
			}
			return *row.Id
		}
		shared, open, last := runner(2, "named", team), runner(3, "everyone"), runner(4, "everyone")
		member := as(access.Principal{Subject: carol.String(), Kind: access.KindUser, Teams: []string{team.String()}})
		party := as(access.Principal{
			Subject: uuid.New().String(),
			Kind:    access.KindParty,
			Grants:  []access.GrantReach{{ID: "g1", TargetType: "Runner", TargetID: last.String()}},
		})
		pick := func(t *testing.T, ctx context.Context) *RunnerPoolPickResult {
			t.Helper()
			picked, err := db.Runner.Pool().Pick(ctx, RunnerPoolPickParams{})
			if err != nil {
				t.Fatalf("pick: %v", err)
			}
			return picked
		}
		for _, c := range []struct {
			who    string
			ctx    context.Context
			runner types.IdentityUUID
		}{
			{"a user", asUser(bob), open},
			{"a member of the team", member, shared},
			{"a party its grant lets reach the last one", party, last},
		} {
			if picked := pick(t, c.ctx); picked.Member == nil || picked.Member.Key != c.runner.String() {
				t.Fatalf("pick for %s = %+v, want the runner %s", c.who, picked.Member, c.runner)
			}
		}

		// With every one out, each caller is told the soonest time of the
		// runners it sees: the private one's, the soonest of all, for its
		// owner and for no caller alone.
		now := time.Now().UnixMilli()
		private := pick(t, setup).Member
		if private == nil || private.Order == nil || *private.Order != 1 {
			t.Fatalf("pick for no caller = %+v, want the private runner", private)
		}
		privateID, err := types.ParseIdentityUUID(private.Key)
		if err != nil {
			t.Fatal(err)
		}
		for minutes, key := range []types.IdentityUUID{privateID, shared, open, last} {
			until := now + int64(minutes+10)*60_000
			if _, err := db.Runner.Pool().MarkOut(setup, key, RunnerPoolMarkOutParams{Reason: "quota", Until: &until}); err != nil {
				t.Fatalf("mark %s out: %v", key, err)
			}
		}
		for _, c := range []struct {
			who     string
			ctx     context.Context
			minutes int64
		}{
			{"no caller", setup, 10},
			{"the owner", asUser(alice), 10},
			{"a member of the team", member, 11},
			{"a user", asUser(bob), 12},
			{"a party its grant lets reach the last one", party, 13},
		} {
			picked := pick(t, c.ctx)
			if picked.Member != nil || picked.Until == nil || *picked.Until != now+c.minutes*60_000 {
				t.Fatalf("pick for %s with every runner out = %+v, until %v, want the time %d minutes on", c.who, picked.Member, picked.Until, c.minutes)
			}
		}
	})

	t.Run("a ref block names a row its caller reads, and none it is kept from", func(t *testing.T) {
		open := task(t, "Plan the trip", "everyone", "followRole")
		kept := task(t, "Renew passport", "private", "followRole")
		nowhere := id(t, uuid.New())
		post := func(ctx context.Context, key types.IdentityUUID) error {
			block := fmt.Sprintf("{\"kind\":\"ref\",\"schema\":\"Task\",\"id\":%q}", key.String())
			_, err := db.Task.Comments().Post(ctx, open, TaskCommentsPostParams{Body: "See this.", Blocks: []json.RawMessage{json.RawMessage(block)}})
			return err
		}
		// The veto of a ref block that names key, with key written as <key>.
		vetoed := func(t *testing.T, what string, key types.IdentityUUID, err error) string {
			t.Helper()
			refusal, ok := rules.AsRefusal(err)
			if !ok || refusal.Code != rules.CodeVetoed || !strings.Contains(string(refusal.Details), "\"vetoCode\":\"ref_not_found\"") {
				t.Fatalf("%s: %v, want the veto ref_not_found", what, err)
			}
			return strings.ReplaceAll(refusal.Message+" "+string(refusal.Details), key.String(), "<key>")
		}
		// Carol reads the open task, and posts in it; the kept one is not
		// hers to read.
		if _, err := db.Task.GetOne(asUser(carol), kept, nil); !errors.Is(err, ErrNotFound) {
			t.Fatalf("carol's read of the kept task: %v, want ErrNotFound", err)
		}
		if err := post(asUser(carol), open); err != nil {
			t.Fatalf("carol's ref block to a task she reads: %v", err)
		}
		missing := vetoed(t, "a ref block to a key no row holds", nowhere, post(asUser(carol), nowhere))
		held := vetoed(t, "a ref block to a row kept from its caller", kept, post(asUser(carol), kept))
		if held != missing {
			t.Fatalf("a row kept from its caller is refused as %s, and a key no row holds as %s", held, missing)
		}
		if len(bodies(t, open)) != 1 {
			t.Fatal("a refused post wrote")
		}
		// Its owner names it, and so does a write with no principal.
		for _, ctx := range []context.Context{asUser(alice), setup} {
			if err := post(ctx, kept); err != nil {
				t.Fatalf("a ref block to a row its caller reads: %v", err)
			}
		}
	})
}
`
