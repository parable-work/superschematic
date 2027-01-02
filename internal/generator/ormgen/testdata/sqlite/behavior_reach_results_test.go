package orm

// The Go repositories of fixture-audience-behaviors-db on a SQLite file,
// whose @audience tables compose behaviors (D156, D103, D201): each
// behavior operation of a row is held to its caller's reach before the
// behaviors' core runs, as on Postgres (behavior_reach_test.go, ormgen's
// TestBehaviorOperationsKeepToTheCallerOnPostgres), and a table
// operation's answer names no row the caller does not see.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	types "example.com/schemas/types/go/fixture-audience-behaviors-db"
	"github.com/google/uuid"
	rules "github.com/parable-work/superschematic/runtime/rules/go"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	_ "modernc.org/sqlite"
)

func TestBehaviorOperationsKeepToTheCallerOnSQLite(t *testing.T) {
	background := context.Background()
	sqliteDDL, err := os.ReadFile("testdata/sqlite.sql")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "reach.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(background, string(sqliteDDL)); err != nil {
		t.Fatalf("the SQLite DDL: %v", err)
	}
	db, err := OpenSQLite(background, raw)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tasks := db.GetTaskRepository()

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
	task := func(t *testing.T, title, audience, agents string, named ...uuid.UUID) types.IdentityUUID {
		t.Helper()
		input := &TaskCreate{Title: title, Owner: id(t, alice), Audience: audience, AgentAccess: agents}
		for _, who := range named {
			input.AudienceNamed = append(input.AudienceNamed, id(t, who))
		}
		row, err := tasks.CreateOne(setup, input)
		if err != nil {
			t.Fatalf("create the task %s: %v", title, err)
		}
		return *row.Id
	}
	status := func(t *testing.T, key types.IdentityUUID) string {
		t.Helper()
		var state string
		if err := raw.QueryRowContext(background, "SELECT status FROM task WHERE id = ?1", key.ToUUID().String()).Scan(&state); err != nil {
			t.Fatalf("read the status: %v", err)
		}
		return state
	}
	// The number of a row's messages, read past the repositories.
	messages := func(t *testing.T, key types.IdentityUUID) int {
		t.Helper()
		var n int
		if err := raw.QueryRowContext(background, "SELECT count(*) FROM task_comments_messages WHERE task_id = ?1", key.ToUUID().String()).Scan(&n); err != nil {
			t.Fatalf("read the messages: %v", err)
		}
		return n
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
	refused := func(t *testing.T, ctx context.Context, key types.IdentityUUID, message int64) {
		t.Helper()
		_, err := tasks.Status().Transition(ctx, key, TaskStatusTransitionParams{To: TaskStatusStateDone})
		notFound(t, "transition", err)
		_, err = tasks.Comments().Post(ctx, key, TaskCommentsPostParams{Body: "Can I see this?"})
		notFound(t, "post", err)
		body := "Mine now"
		_, err = tasks.Comments().Edit(ctx, key, TaskCommentsEditParams{Message: message, Body: &body})
		notFound(t, "edit", err)
		_, err = tasks.Comments().DeleteMessage(ctx, key, TaskCommentsDeleteMessageParams{Message: message})
		notFound(t, "delete a message", err)
		_, err = tasks.Comments().ListMessages(ctx, key, TaskCommentsListMessagesParams{})
		notFound(t, "list the messages", err)
		title := "Mine now"
		if _, err := tasks.UpdateOne(ctx, key, &TaskUpdate{Title: &title}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("update: %v, want ErrNotFound", err)
		}
		if err := tasks.DeleteOne(ctx, key); !errors.Is(err, ErrNotFound) {
			t.Fatalf("delete: %v, want ErrNotFound", err)
		}
	}
	answers := func(t *testing.T, ctx context.Context, key types.IdentityUUID, author string) {
		t.Helper()
		moved, err := tasks.Status().Transition(ctx, key, TaskStatusTransitionParams{To: TaskStatusStateDone})
		if err != nil {
			t.Fatalf("transition: %v", err)
		}
		if moved.From != TaskStatusStateOpen || moved.To != TaskStatusStateDone {
			t.Fatalf("transition moved %s to %s", moved.From, moved.To)
		}
		posted, err := tasks.Comments().Post(ctx, key, TaskCommentsPostParams{Body: "Done on Tuesday."})
		if err != nil {
			t.Fatalf("post: %v", err)
		}
		if posted.Author != author {
			t.Fatalf("the message's author is %q, want %q", posted.Author, author)
		}
		body := "Done on Wednesday."
		if _, err := tasks.Comments().Edit(ctx, key, TaskCommentsEditParams{Message: posted.Id, Body: &body}); err != nil {
			t.Fatalf("edit: %v", err)
		}
		page, err := tasks.Comments().ListMessages(ctx, key, TaskCommentsListMessagesParams{})
		if err != nil {
			t.Fatalf("list the messages: %v", err)
		}
		if len(page.Items) != 1 || page.Items[0].Id != posted.Id || page.Items[0].Body != body {
			t.Fatalf("the conversation lists %+v", page.Items)
		}
		if _, err := tasks.Comments().DeleteMessage(ctx, key, TaskCommentsDeleteMessageParams{Message: posted.Id}); err != nil {
			t.Fatalf("delete the message: %v", err)
		}
	}
	post := func(t *testing.T, key types.IdentityUUID) int64 {
		t.Helper()
		posted, err := tasks.Comments().Post(setup, key, TaskCommentsPostParams{Body: "First."})
		if err != nil {
			t.Fatalf("post the first message: %v", err)
		}
		return posted.Id
	}

	t.Run("a private row's and a named row's behaviors are not found for a user outside their audience, and write nothing", func(t *testing.T) {
		mine := task(t, "Renew passport", "private", "followRole")
		bobs := task(t, "Book flights", "named", "followRole", bob)
		for _, key := range []types.IdentityUUID{mine, bobs} {
			refused(t, asUser(carol), key, 1)
			if status(t, key) != "open" {
				t.Fatal("a transition the caller may not make moved the row")
			}
			if messages(t, key) != 0 {
				t.Fatal("a post the caller may not make wrote")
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
		key := task(t, "Book flights", "named", "followRole", bob)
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
		if status(t, other) != "open" || messages(t, other) != 1 {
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
		page, err := tasks.Comments().ListMessages(asAgent, key, TaskCommentsListMessagesParams{})
		if err != nil {
			t.Fatalf("list the messages: %v", err)
		}
		if len(page.Items) != 1 || page.Items[0].Id != message {
			t.Fatalf("the conversation lists %+v", page.Items)
		}
		_, err = tasks.Status().Transition(asAgent, key, TaskStatusTransitionParams{To: TaskStatusStateDone})
		notFound(t, "transition", err)
		_, err = tasks.Comments().Post(asAgent, key, TaskCommentsPostParams{Body: "On it."})
		notFound(t, "post", err)
		if status(t, key) != "open" || messages(t, key) != 1 {
			t.Fatal("a write the agent run may not make wrote")
		}
	})

	t.Run("pick answers a user no runner it does not see", func(t *testing.T) {
		runner, err := db.GetRunnerRepository().CreateOne(setup, &RunnerCreate{Owner: id(t, alice), Rank: 1})
		if err != nil {
			t.Fatalf("create a private runner: %v", err)
		}
		pick := func(t *testing.T, ctx context.Context) *RunnerPoolPickMember {
			t.Helper()
			picked, err := db.GetRunnerRepository().Pool().Pick(ctx, RunnerPoolPickParams{})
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
			row, err := db.GetRunnerRepository().CreateOne(setup, input)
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
			rows, _, err := db.GetRunnerRepository().FindMany(c.ctx, nil, &RunnerFindOptions{Fields: RunnerFields{}.All()})
			if err != nil {
				t.Fatalf("list the runners under %s: %v", c.who, err)
			}
			if len(rows) != c.sees {
				t.Errorf("a read under %s lists %d runners, want %d", c.who, len(rows), c.sees)
			}
			picked, err := db.GetRunnerRepository().Pool().Pick(c.ctx, RunnerPoolPickParams{})
			if err != nil {
				t.Fatalf("pick under %s: %v", c.who, err)
			}
			if picked.Member == nil || picked.Member.Order == nil || int(*picked.Member.Order) != c.picks {
				t.Errorf("pick under %s = %+v, want the runner of rank %d", c.who, picked.Member, c.picks)
			}
		}
		for _, key := range keys {
			if err := db.GetRunnerRepository().DeleteOne(setup, key); err != nil {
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
			row, err := db.GetRunnerRepository().CreateOne(setup, input)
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
			picked, err := db.GetRunnerRepository().Pool().Pick(ctx, RunnerPoolPickParams{})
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
			if _, err := db.GetRunnerRepository().Pool().MarkOut(setup, key, RunnerPoolMarkOutParams{Reason: "quota", Until: &until}); err != nil {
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
			_, err := tasks.Comments().Post(ctx, open, TaskCommentsPostParams{Body: "See this.", Blocks: []json.RawMessage{json.RawMessage(block)}})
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
		if _, err := tasks.GetOne(asUser(carol), kept, nil); !errors.Is(err, ErrNotFound) {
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
		if messages(t, open) != 1 {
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
